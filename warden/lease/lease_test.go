package lease

import (
	"context"
	"log/slog"
	"os"
	"testing"
	"time"
)

// Run with an Azurite blob endpoint:
//
//	WARDEN_TEST_AZURE=<connection string> go test ./lease/
func testClient(t *testing.T, blob string) *Client {
	cs := os.Getenv("WARDEN_TEST_AZURE")
	if cs == "" {
		t.Skip("WARDEN_TEST_AZURE not set")
	}
	c, err := New(cs, Config{Container: "leasetest", Blob: blob, Duration: 15 * time.Second, Break: 15 * time.Second}, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Ensure(context.Background()); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestHandoff(t *testing.T) {
	ctx := context.Background()
	blob := "t/" + NewID()
	a := testClient(t, blob)
	b := testClient(t, blob)

	ha, err := a.Acquire(ctx, NewID(), false, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	// A second acquire without takeover must fail.
	if _, err := b.Acquire(ctx, NewID(), false, time.Second); err == nil {
		t.Fatal("second owner acquired a held lease")
	}

	events := make(chan Event, 1)
	kctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go ha.Keep(kctx, events)

	// A hands over as soon as it sees the break.
	go func() {
		if ev := <-events; ev == HandoffRequested {
			_ = a.WriteHandoff(ctx, Handoff{Owner: "a", Position: "42", At: time.Now(), Clean: true})
			if err := ha.Release(ctx); err != nil {
				t.Errorf("release while breaking: %v", err)
			}
		} else {
			t.Errorf("unexpected event %v", ev)
		}
	}()

	start := time.Now()
	hb, err := b.Acquire(ctx, NewID(), true, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	took := time.Since(start)
	t.Logf("takeover took %s", took)
	if took > 12*time.Second {
		t.Errorf("handoff waited for the break period instead of an early release (%s)", took)
	}
	ho, err := b.ReadHandoff(ctx)
	if err != nil || ho == nil || ho.Position != "42" {
		t.Fatalf("handoff = %+v, %v", ho, err)
	}
	_ = hb.Release(ctx)
}
