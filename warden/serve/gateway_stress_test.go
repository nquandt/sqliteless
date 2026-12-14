package serve

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// cursorBackend behaves like quicSQL's Hrana cursor endpoint: it reads the
// whole request body, commits the status line and a prelude, flushes, then
// streams the result in a few flushed pieces, over a real HTTP/1.1 server with
// quicSQL's connection timeouts.
func cursorBackend(t *testing.T) *httptest.Server {
	t.Helper()
	up := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		rc := http.NewResponseController(w)
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		fmt.Fprintf(w, "{\"baton\":\"b\",\"len\":%d}\n", len(body))
		_ = rc.Flush()
		for i := range 4 {
			fmt.Fprintf(w, "{\"type\":\"row\",\"row\":[%d,%q]}\n", i, strings.Repeat("x", 512))
			_ = rc.Flush()
		}
		io.WriteString(w, "{\"type\":\"step_end\"}\n")
	}))
	up.Config.ReadHeaderTimeout = 10 * time.Second
	up.Config.ReadTimeout = 30 * time.Second
	up.Config.WriteTimeout = 60 * time.Second
	up.Config.IdleTimeout = 120 * time.Second
	up.Start()
	t.Cleanup(up.Close)
	return up
}

// TestGatewayConcurrentStreams sends many concurrent POSTs through the gateway
// (a real listener, keep-alive clients) to a streaming backend and checks that
// every response arrives whole. Without full duplex (see Gateway.proxy) a few
// in every 12000 were cut off after the prelude: Go's server closed the
// request body when the proxied response headers were flushed, while the
// outbound transport was still reading that body for its final EOF; the
// transport took the "invalid Read on closed Body" as a write error and closed
// the backend connection mid-response ("ReverseProxy read error during body
// copy: use of closed network connection", "unexpected EOF" at the client).
func TestGatewayConcurrentStreams(t *testing.T) {
	up := cursorBackend(t)
	u, _ := url.Parse(up.URL)
	g := NewGateway(context.Background(), Options{DBName: "app", Open: true}, u, slog.New(slog.NewTextHandler(io.Discard, nil)))
	gw := httptest.NewServer(g)
	defer gw.Close()

	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 64}, Timeout: 30 * time.Second}
	const workers, perWorker = 60, 200
	var mu sync.Mutex
	failures := map[string]int{} // by kind
	var wg sync.WaitGroup
	for w := range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range perWorker {
				size := 100 + (w*perWorker+i)%6000 // small and large Hrana requests
				body := `{"baton":null,"batch":{"steps":[{"stmt":{"sql":"` + strings.Repeat("a", size) + `"}}]}}`
				err := func() error {
					res, err := client.Post(gw.URL+"/v3/cursor", "application/json", strings.NewReader(body))
					if err != nil {
						return err
					}
					defer res.Body.Close()
					b, err := io.ReadAll(res.Body)
					if err != nil {
						return fmt.Errorf("status %d, body read: %w", res.StatusCode, err)
					}
					if res.StatusCode != 200 || !bytes.HasSuffix(b, []byte("{\"type\":\"step_end\"}\n")) ||
						!bytes.Contains(b, []byte(fmt.Sprintf("\"len\":%d", len(body)))) {
						return fmt.Errorf("status %d, incomplete body %.80q", res.StatusCode, b)
					}
					return nil
				}()
				if err != nil {
					mu.Lock()
					failures[failureKind(err)]++
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	n := 0
	for kind, c := range failures {
		n += c
		t.Errorf("%d x %s", c, kind)
	}
	if n > 0 {
		t.Fatalf("%d of %d requests failed through the gateway", n, workers*perWorker)
	}
}

// failureKind drops the per-request detail (ports, sizes) from an error.
func failureKind(err error) string {
	s := err.Error()
	if i := strings.Index(s, "incomplete body"); i >= 0 {
		return s[:i+len("incomplete body")]
	}
	return s
}
