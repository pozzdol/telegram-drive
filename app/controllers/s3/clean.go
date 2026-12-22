package s3

import (
	"log"
	"os"
	"path/filepath"
	"time"

	"telegram-drive/app/utils/tgclient"
)

// garbageAge is how long the message of a deleted or overwritten object stays in Telegram.
const garbageAge = time.Hour

// Watch does the housekeeping until the server stops.
func (c *Controller) Watch() {
	// Bodies that were being received when the server last stopped.
	for _, pattern := range []string{"put-*", "part-*"} {
		files, _ := filepath.Glob(filepath.Join(c.dir, pattern))
		for _, f := range files {
			os.Remove(f)
		}
	}
	for i := 0; ; i++ {
		select {
		case <-c.Ctx.Done():
			return
		case <-time.After(10 * time.Minute):
		}
		if err := c.Clean(time.Now()); err != nil {
			log.Printf("s3: clean up: %v", err)
		}
		if i%36 == 0 { // every 6 hours, like the drive's own files
			if n, err := c.CheckMissing(); err != nil {
				log.Printf("s3: missing-object check: %v", err)
			} else if n > 0 {
				log.Printf("s3: %d message(s) no longer in Telegram; their objects are hidden so clients send them again", n)
			}
		}
	}
}

func (c *Controller) ids(query string, args ...any) ([]int, error) {
	rows, err := c.DB.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// Clean deletes the messages of objects that are gone, and uploads nobody completed.
func (c *Controller) Clean(now time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	rows, err := c.DB.Query(`SELECT id FROM s3_uploads WHERE created_at < $1`, now.Add(-uploadHours*time.Hour).Unix())
	if err != nil {
		return err
	}
	var old []string
	for rows.Next() {
		var id string
		rows.Scan(&id)
		if c.running[id] == nil {
			old = append(old, id)
		}
	}
	rows.Close()
	for _, id := range old {
		if _, err := c.DB.Exec(`DELETE FROM s3_uploads WHERE id = $1`, id); err != nil {
			return err
		}
		c.dropParts(id)
	}

	// A copy may still use the message; it is queued again when the last one goes.
	if _, err := c.DB.Exec(`DELETE FROM s3_garbage WHERE msg_id IN (SELECT msg_id FROM s3_objects)`); err != nil {
		return err
	}
	for {
		msgs, err := c.ids(`SELECT msg_id FROM s3_garbage WHERE at <= $1 ORDER BY msg_id LIMIT 100`, now.Add(-garbageAge).Unix())
		if err != nil || len(msgs) == 0 {
			return err
		}
		if err := c.TG.Delete(c.Ctx, msgs...); err != nil {
			return err // still queued
		}
		for _, id := range msgs {
			if _, err := c.DB.Exec(`DELETE FROM s3_garbage WHERE msg_id = $1`, id); err != nil {
				return err
			}
		}
	}
}

// CheckMissing asks Telegram about every object's message, 100 per request. An object whose
// message was deleted there is hidden: the client's next backup sees it is not there and sends
// it again, instead of trusting a copy that no longer exists.
func (c *Controller) CheckMissing() (missing int, err error) {
	after := 0
	for {
		msgs, err := c.ids(`SELECT DISTINCT msg_id FROM s3_objects WHERE msg_id > $1 ORDER BY msg_id LIMIT 100`, after)
		if err != nil || len(msgs) == 0 {
			return missing, err
		}
		if after > 0 {
			select {
			case <-c.Ctx.Done():
				return missing, c.Ctx.Err()
			case <-time.After(tgclient.PresentPause):
			}
		}
		after = msgs[len(msgs)-1]
		present, err := c.TG.Present(c.Ctx, msgs)
		if err != nil {
			return missing, err
		}
		var gone, here []int
		for _, id := range msgs {
			if present[id] {
				here = append(here, id)
			} else {
				gone = append(gone, id)
			}
		}
		c.setMissing(gone, true)
		c.setMissing(here, false)
		missing += len(gone)
	}
}

func (c *Controller) setMissing(msgs []int, missing bool) {
	q := `UPDATE s3_objects SET missing_at = NULL WHERE msg_id = $1 AND missing_at IS NOT NULL`
	if missing {
		q = `UPDATE s3_objects SET missing_at = extract(epoch FROM now())::bigint WHERE msg_id = $1 AND missing_at IS NULL`
	}
	for _, id := range msgs {
		if _, err := c.DB.Exec(q, id); err != nil {
			log.Printf("s3: record missing message %d: %v", id, err)
		}
	}
}
