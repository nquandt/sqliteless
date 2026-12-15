package sqlitetrack

import (
	"context"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nquandt/sqliteless/warden/lease"
)

// Several databases behind one server (warden serve with
// SQLITELESS_DATABASES): a lease break on one database hands over that one
// only. The server keeps running, and the write gate keeps it from writing
// the database it handed over; the other database keeps serving and writing.
func TestSharedServerHandsOverOneDatabase(t *testing.T) {
	mux := http.NewServeMux()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	addr := ln.Addr().String()

	var stops atomic.Int32
	var mu sync.Mutex
	states := map[string]string{}
	mk := func(name string, fl *fakeLease) Config {
		c := runConfig(t, fl)
		c.HealthAddr, c.HealthMux, c.HealthPrefix = "", mux, "/"+name
		c.ExitAfterHandover, c.SharedServer = true, true
		c.StopApp = func() { stops.Add(1) }
		c.OnState = func(s, _ string) { mu.Lock(); states[name] = s; mu.Unlock() }
		return c
	}
	fa, fb := newFakeLease(), newFakeLease()
	ca, cb := mk("a", fa), mk("b", fb)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	doneA, doneB := startRun(ctx, ca), startRun(ctx, cb)
	waitServing(t, addr+"/a")
	waitServing(t, addr+"/b")

	// The server is another process with both databases open.
	appA, appB := startApp(t, ca.DBPath), startApp(t, cb.DBPath)
	if appA.write(t) != "ok" || appB.write(t) != "ok" {
		t.Fatal("writes before the handover failed")
	}

	fa.events <- lease.HandoffRequested
	if err := waitRun(t, doneA, 40*time.Second); err != nil {
		t.Fatalf("Run(a) after a lease break = %v, want nil", err)
	}
	select {
	case <-fa.released:
	default:
		t.Error("a's lease not released")
	}
	fa.mu.Lock()
	if fa.handoff == nil || !fa.handoff.Clean {
		t.Errorf("a's handoff = %+v", fa.handoff)
	}
	fa.mu.Unlock()
	if n := stops.Load(); n != 0 {
		t.Errorf("StopApp called %d times: the server serves b too", n)
	}
	if got := appA.write(t); got == "ok" {
		t.Fatal("the server wrote a after a was handed over")
	} else if !strings.Contains(got, "SQLITE_BUSY") && !strings.Contains(got, "locked") {
		t.Fatalf("write to a after the handover: %s, want SQLITE_BUSY", got)
	}
	// b: untouched.
	if got := appB.write(t); got != "ok" {
		t.Fatalf("write to b after a's handover: %s", got)
	}
	h := waitServing(t, addr+"/b")
	if !h.Writer {
		t.Fatalf("b: %+v", h)
	}
	if h, _ := getHealth(addr + "/a"); h.code == http.StatusOK || h.State != "handed-over" {
		t.Errorf("a's /health after its handover: %+v", h)
	}
	select {
	case err := <-doneB:
		t.Fatalf("Run(b) returned: %v", err)
	default:
	}
	mu.Lock()
	if states["a"] != "handed-over" || states["b"] != "serving" {
		t.Errorf("states %v", states)
	}
	mu.Unlock()

	// The stop: b hands over and stops the server.
	cancel()
	appA.stop(t)
	appB.stop(t)
	if err := waitRun(t, doneB, 40*time.Second); err != nil {
		t.Fatalf("Run(b) = %v", err)
	}
	if stops.Load() != 1 {
		t.Errorf("StopApp calls: %d, want 1", stops.Load())
	}
	fb.mu.Lock()
	if fb.handoff == nil || !fb.handoff.Clean {
		t.Errorf("b's handoff = %+v", fb.handoff)
	}
	fb.mu.Unlock()
}
