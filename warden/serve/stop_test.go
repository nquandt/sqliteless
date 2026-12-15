package serve

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// TestMain doubles as a fake quicSQL: Run starts "quicsql --config <file>"
// from PATH, and the stop tests put this test binary there.
func TestMain(m *testing.M) {
	if os.Getenv("SERVE_TEST_FAKE_QUICSQL") == "1" {
		fakeQuicSQL()
		return
	}
	os.Exit(m.Run())
}

// fakeQuicSQL answers every request after 1 ms, like a quick write, and on
// SIGTERM stops like quicSQL: it closes its listener, lets requests in
// progress finish, and exits.
func fakeQuicSQL() {
	cfg, err := os.ReadFile(os.Args[len(os.Args)-1])
	if err != nil {
		os.Exit(3)
	}
	addr := regexp.MustCompile(`address: "([^"]+)"`).FindSubmatch(cfg)
	if addr == nil {
		os.Exit(3)
	}
	srv := &http.Server{Addr: string(addr[1]), Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		time.Sleep(time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"baton":null,"results":[]}`))
	})}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM)
	go func() {
		<-sig
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	}()
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		os.Exit(4)
	}
}

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// fakeServe returns Options for Run with the fake quicSQL on PATH.
func fakeServe(t *testing.T) Options {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Symlink(self, filepath.Join(dir, "quicsql")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SERVE_TEST_FAKE_QUICSQL", "1")
	t.Setenv("TMPDIR", dir)
	return Options{DBName: "app", DBPath: filepath.Join(dir, "app.db"), Open: true,
		Listen: freeAddr(t), InternalListen: freeAddr(t), Fence: &Fence{}}
}

type result struct {
	sent, done time.Time
	status     int
	retryAfter string
	close      bool // the response said Connection: close
	err        error
}

// writeLoop sends writes one after another on one keep-alive connection, with
// no retry, until stop closes, like the libSQL web client in issue #14.
func writeLoop(base string, stop <-chan struct{}) []result {
	c := &http.Client{Transport: &http.Transport{MaxConnsPerHost: 1, MaxIdleConnsPerHost: 1}}
	defer c.CloseIdleConnections()
	body := `{"baton":null,"requests":[{"type":"execute","stmt":{"sql":"INSERT INTO t VALUES (1)"}},{"type":"close"}]}`
	var out []result
	for {
		select {
		case <-stop:
			return out
		default:
		}
		r := result{sent: time.Now()}
		res, err := c.Post(base+"/v2/pipeline", "application/json", strings.NewReader(body))
		if err == nil {
			_, _ = io.Copy(io.Discard, res.Body)
			res.Body.Close()
			r.status, r.retryAfter, r.close = res.StatusCode, res.Header.Get("Retry-After"), res.Close
		}
		r.err, r.done = err, time.Now()
		out = append(out, r)
	}
}

// TestStopAnswersThenCloses: a stop while clients write in a loop on
// keep-alive connections, as warden serve does it: the fence closes, quicSQL
// stops, the handover finishes, and the gateway stops last. Every request sent
// before the gateway stops gets an answer: 200 before the fence, then 503
// with Retry-After and Connection: close, also once quicSQL is gone. None
// gets a reset, a refused or a closed connection, except a request still
// on its way when the gateway stops (a connection not accepted yet when the
// listener closes); that is the window just before the process exits, and
// it is allowed for requests sent up to inFlight before. The stop stays fast.
func TestStopAnswersThenCloses(t *testing.T) {
	o := fakeServe(t)
	ctx, cancel := context.WithCancel(context.Background())
	s, err := Start(ctx, o, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + o.Listen
	for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if res, err := http.Get(base + "/_health"); err == nil && res.StatusCode == 200 {
			res.Body.Close()
			break
		}
		if time.Now().After(end) {
			t.Fatal("never served")
		}
	}

	stop := make(chan struct{})
	var wg sync.WaitGroup
	results := make([][]result, 4)
	for i := range results {
		wg.Add(1)
		go func() { defer wg.Done(); results[i] = writeLoop(base, stop) }()
	}
	time.Sleep(200 * time.Millisecond)
	fenced := time.Now()
	cancel()
	if err := s.Wait(); err != nil {
		t.Fatalf("wait: %v", err)
	}
	quicsqlGone := time.Now()
	time.Sleep(100 * time.Millisecond) // the handover's last steps
	closing := time.Now()
	s.Close()
	closed := time.Now()
	time.Sleep(20 * time.Millisecond) // the clients keep going, as against a process that is gone
	close(stop)
	wg.Wait()
	if d := closed.Sub(closing); d > 100*time.Millisecond {
		t.Errorf("Close took %v", d)
	}

	const inFlight = 10 * time.Millisecond
	var ok, refused, afterGone, late, cut int
	var cutMax time.Duration
	for _, rs := range results {
		var reused bool // the last answer kept the connection open
		for _, r := range rs {
			switch {
			case !r.sent.Before(closing):
				late++
			case r.err != nil && closing.Sub(r.sent) < inFlight:
				cut++
				cutMax = max(cutMax, closing.Sub(r.sent))
			case r.err != nil:
				t.Errorf("request sent %v before the gateway stopped: %v", closing.Sub(r.sent), r.err)
			case r.status == 200:
				ok++
			case r.status == 503 && r.retryAfter != "" && r.close:
				refused++
				if r.sent.After(quicsqlGone) {
					afterGone++
				}
			case r.status == 503 && reused:
				// sent on a connection kept open by an answer from before the fence
			default:
				t.Errorf("request sent %v after the fence: status %d, Retry-After %q, close %v",
					r.sent.Sub(fenced), r.status, r.retryAfter, r.close)
			}
			reused = r.err == nil && !r.close
		}
	}
	t.Logf("before the gateway stopped: %d ok, %d 503 (%d after quicSQL exited), %d cut off (sent up to %v before); %d sent later",
		ok, refused, afterGone, cut, cutMax, late)
	if ok == 0 || afterGone == 0 {
		t.Fatal("the clients did not write before and after the stop")
	}
}
