package tgclient

import (
	"context"
	"log"
	"sync"
	"time"

	"github.com/gotd/td/tgerr"
)

// maxFloodWait is how long one request may be held up in total before it fails after all:
// less than the 100 s after which Cloudflare gives up on a silent download.
const maxFloodWait = 60 * time.Second

// maxLost is how many times in a row a read is asked again after losing the connection.
const maxLost = 5

// floodGate sends reads, which are safe to repeat, until they are answered.
//
// When the connection to Telegram drops, the library reconnects but fails the requests that
// were under way, because it cannot know which are safe to send twice. Without asking again, one
// short drop would cut off every download in progress.
//
// It also makes requests wait when Telegram says "not for another N seconds" (FLOOD_WAIT, or
// FLOOD_PREMIUM_WAIT for accounts without Premium). Everyone waits, not only the request that
// was refused: asking again meanwhile only makes the wait longer.
type floodGate struct {
	mu    sync.Mutex
	until time.Time
}

func (g *floodGate) do(ctx context.Context, request func() error) error {
	start, lost := time.Now(), 0
	for {
		g.mu.Lock()
		wait := time.Until(g.until)
		g.mu.Unlock()
		if wait > 0 {
			select {
			case <-time.After(wait):
				continue // it may have been extended
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		err := request()
		if err == nil || ctx.Err() != nil {
			return err
		}
		if _, answered := tgerr.As(err); !answered { // no answer from Telegram: the connection was lost
			if lost++; lost > maxLost {
				return err
			}
			select {
			case <-time.After(time.Duration(lost) * 500 * time.Millisecond): // reconnecting takes a moment
				continue
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		lost = 0
		d, ok := tgerr.AsFloodWait(err)
		if !ok {
			return err
		}
		if time.Since(start)+d > maxFloodWait {
			return err
		}
		g.mu.Lock()
		if t := time.Now().Add(max(d, time.Second)); t.After(g.until) {
			g.until = t
			log.Printf("telegram: %v; downloads wait %s", err, d)
		}
		g.mu.Unlock()
	}
}
