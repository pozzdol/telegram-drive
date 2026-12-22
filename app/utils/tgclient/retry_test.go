package tgclient

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gotd/td/tgerr"
)

func TestFloodGate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) { // virtual time
		var g floodGate
		start, calls := time.Now(), 0
		err := g.do(t.Context(), func() error {
			if calls++; calls == 1 {
				return tgerr.New(420, "FLOOD_PREMIUM_WAIT_7")
			}
			return nil
		})
		if err != nil || calls != 2 || time.Since(start) != 7*time.Second {
			t.Fatalf("short wait: err=%v calls=%d after %s", err, calls, time.Since(start))
		}

		// Another request holds back while the gate is closed.
		g.until = time.Now().Add(5 * time.Second)
		start = time.Now()
		g.do(t.Context(), func() error { return nil })
		if time.Since(start) != 5*time.Second {
			t.Fatalf("did not wait for the gate: %s", time.Since(start))
		}

		// Too long, or never ending: give the error back in bounded time.
		start = time.Now()
		if err := g.do(t.Context(), func() error { return tgerr.New(420, "FLOOD_WAIT_3600") }); err == nil || time.Since(start) != 0 {
			t.Fatalf("long wait: %v after %s", err, time.Since(start))
		}
		if err := g.do(t.Context(), func() error { return tgerr.New(420, "FLOOD_WAIT_9") }); err == nil || time.Since(start) > maxFloodWait {
			t.Fatalf("endless waits: %v after %s", err, time.Since(start))
		}

		g.until = time.Now().Add(time.Minute)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := g.do(ctx, func() error { return nil }); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("client gone: %v", err)
		}
		g.until = time.Time{}

		// The library's error for requests cut off by a reconnect (it wraps context.Canceled).
		lost := fmt.Errorf("engine forcibly closed: %w", context.Canceled)
		calls = 0
		if err := g.do(t.Context(), func() error {
			if calls++; calls < 3 {
				return lost
			}
			return nil
		}); err != nil || calls != 3 {
			t.Fatalf("connection lost twice: err=%v calls=%d", err, calls)
		}
		calls = 0
		if err := g.do(t.Context(), func() error { calls++; return lost }); err != lost || calls != maxLost+1 {
			t.Fatalf("connection stays lost: err=%v calls=%d", err, calls)
		}
		calls = 0
		if err := g.do(t.Context(), func() error { calls++; return tgerr.New(400, "FILE_ID_INVALID") }); err == nil || calls != 1 {
			t.Fatalf("a refusal must not be repeated: err=%v calls=%d", err, calls)
		}
	})
}
