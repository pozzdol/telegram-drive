package s3

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"telegram-drive/app/utils/tgclient"
)

type object struct {
	bucket, key string
	size        int64
	etag, mime  string
	meta        string // JSON
	msg         int
	modified    int64
}

const (
	timeFormat = "2006-01-02T15:04:05.000Z"
	maxMeta    = 8 << 10
)

func isoTime(unix int64) string { return time.Unix(unix, 0).UTC().Format(timeFormat) }

// describe reads the content type and the headers to give back with the object.
func describe(r *http.Request) (mimeType, meta string, err error) {
	m := map[string]string{}
	n := 0
	for k, v := range r.Header {
		val := strings.Join(v, ",")
		switch k {
		case "Content-Encoding":
			var enc []string // aws-chunked describes the request, not the object
			for _, e := range strings.Split(val, ",") {
				if e = strings.TrimSpace(e); e != "" && e != "aws-chunked" {
					enc = append(enc, e)
				}
			}
			if val = strings.Join(enc, ","); val == "" {
				continue
			}
		case "Cache-Control", "Content-Disposition", "Content-Language", "Expires":
		default:
			if !strings.HasPrefix(k, "X-Amz-Meta-") {
				continue
			}
			k = strings.ToLower(k) // as S3 sends them back
		}
		m[k] = val
		n += len(k) + len(val)
	}
	if n > maxMeta {
		return "", "", &s3Error{400, "MetadataTooLarge", "Metadata is limited to 8 KiB."}
	}
	b, err := json.Marshal(m)
	mimeType = r.Header.Get("Content-Type")
	if _, _, bad := mime.ParseMediaType(mimeType); bad != nil {
		mimeType = "application/octet-stream"
	}
	return mimeType, string(b), err
}

func (c *Controller) find(ctx context.Context, bucket, key string) (o object, err error) {
	o = object{bucket: bucket, key: key}
	err = c.DB.QueryRowContext(ctx, `SELECT size, etag, mime, meta, msg_id, modified FROM s3_objects
		WHERE bucket = $1 AND key = $2 AND missing_at IS NULL`, bucket, key).
		Scan(&o.size, &o.etag, &o.mime, &o.meta, &o.msg, &o.modified)
	return o, notFoundAs(err, errNoKey)
}

// discard queues the message of an object that is about to be replaced or deleted. It stays in
// Telegram a while: a download may be reading it, and a copy may share it (see clean).
func discard(tx *sql.Tx, bucket, key string, keep int) error {
	_, err := tx.Exec(`INSERT INTO s3_garbage (msg_id, at) SELECT msg_id, $3 FROM s3_objects
		WHERE bucket = $1 AND key = $2 AND msg_id <> 0 AND msg_id <> $4 ON CONFLICT (msg_id) DO NOTHING`,
		bucket, key, time.Now().Unix(), keep)
	return err
}

// save records an object, replacing the one with the same key. onlyNew refuses to replace.
// also runs in the same transaction. The caller holds c.mu.
func (c *Controller) save(o object, onlyNew bool, also func(*sql.Tx) error) error {
	tx, err := c.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if onlyNew {
		var n int
		if err := tx.QueryRow(`SELECT count(*) FROM s3_objects WHERE bucket = $1 AND key = $2 AND missing_at IS NULL`, o.bucket, o.key).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return errPrecondition
		}
	}
	if err := discard(tx, o.bucket, o.key, o.msg); err != nil {
		return err
	}
	if _, err := tx.Exec(`INSERT INTO s3_objects (bucket, key, size, etag, mime, meta, msg_id, modified) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (bucket, key) DO UPDATE SET size = EXCLUDED.size, etag = EXCLUDED.etag, mime = EXCLUDED.mime, meta = EXCLUDED.meta,
			msg_id = EXCLUDED.msg_id, modified = EXCLUDED.modified, missing_at = NULL`,
		o.bucket, o.key, o.size, o.etag, o.mime, o.meta, o.msg, o.modified); err != nil {
		return err
	}
	if also != nil {
		if err := also(tx); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ifNoneMatch reads the only write condition supported, "do not overwrite".
func ifNoneMatch(r *http.Request) (onlyNew bool, err error) {
	v := r.Header.Get("If-None-Match")
	if r.Header.Get("If-Match") != "" || (v != "" && v != "*") {
		return false, errNotImplemented
	}
	return v == "*", nil
}

func (c *Controller) put(w http.ResponseWriter, r *http.Request, s *signed, key string) error {
	onlyNew, err := ifNoneMatch(r)
	if err != nil {
		return err
	}
	o := object{bucket: s.bucket, key: key}
	if o.mime, o.meta, err = describe(r); err != nil {
		return err
	}
	if onlyNew { // checked again when saving; this saves sending the content for nothing
		if _, err := c.find(r.Context(), s.bucket, key); err == nil {
			return errPrecondition
		} else if !errors.Is(err, errNoKey) {
			return err
		}
	}
	f, err := os.CreateTemp(c.dir, "put-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	size, sum, err := receive(f, r, s, c.MaxUpload)
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	o.size, o.etag = size, hex.EncodeToString(sum)
	if o.msg, err = c.send(func() (io.ReadCloser, error) { return os.Open(f.Name()) }, key, size, o.mime); err != nil {
		return err
	}
	c.mu.Lock()
	o.modified = time.Now().Unix()
	err = c.save(o, onlyNew, nil)
	c.mu.Unlock()
	if err != nil {
		c.drop(o.msg)
		return err
	}
	w.Header().Set("ETag", `"`+o.etag+`"`)
	w.WriteHeader(http.StatusOK)
	return nil
}

func (c *Controller) get(w http.ResponseWriter, r *http.Request, bucket, key string) error {
	o, err := c.find(r.Context(), bucket, key)
	if err != nil {
		return err
	}
	var content io.ReadSeeker = bytes.NewReader(nil)
	if r.Method == http.MethodHead {
		content = io.NewSectionReader(nil, 0, o.size) // only its size is used
	} else if o.msg != 0 {
		if content, err = c.TG.Open(r.Context(), o.msg, 8); errors.Is(err, tgclient.ErrMissing) {
			c.setMissing([]int{o.msg}, true)
			return errNoKey
		} else if err != nil {
			return err
		}
	}
	h := w.Header()
	var meta map[string]string
	if err := json.Unmarshal([]byte(o.meta), &meta); err != nil {
		return err
	}
	for k, v := range meta {
		h[k] = []string{v} // not Set: keep x-amz-meta-* in lower case
	}
	h.Set("Content-Type", o.mime)
	h.Set("ETag", `"`+o.etag+`"`)
	h.Set("X-Content-Type-Options", "nosniff")
	if h.Get("Cache-Control") == "" {
		h.Set("Cache-Control", "no-transform") // a proxy that compresses would change the ETag
	}
	if h.Get("Content-Encoding") != "" && r.Header.Get("Range") == "" {
		h.Set("Content-Length", strconv.FormatInt(o.size, 10)) // ServeContent leaves it out
	}
	http.ServeContent(w, r, "", time.Unix(o.modified, 0), &logged{content, r})
	return nil
}

// logged records why reading from Telegram failed. By then the answer has started, so all the
// client sees is a body that ends early.
type logged struct {
	io.ReadSeeker
	r *http.Request
}

func (l *logged) Read(p []byte) (int, error) {
	n, err := l.ReadSeeker.Read(p)
	if err != nil && err != io.EOF && l.r.Context().Err() == nil {
		log.Printf("s3: read %s from Telegram: %v", l.r.URL.Path, err)
	}
	return n, err
}

func (c *Controller) remove(ctx context.Context, bucket string, keys ...string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	tx, err := c.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, k := range keys {
		if err := discard(tx, bucket, k, 0); err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM s3_objects WHERE bucket = $1 AND key = $2`, bucket, k); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// readXML reads a small, signed XML body.
func readXML(r *http.Request, s *signed, v any) error {
	var b bytes.Buffer
	if _, _, err := receive(&b, r, s, 4<<20); err != nil {
		return err
	}
	if xml.Unmarshal(b.Bytes(), v) != nil {
		return errXML
	}
	return nil
}

func (c *Controller) removeMany(w http.ResponseWriter, r *http.Request, s *signed) error {
	var req struct {
		Quiet  bool
		Object []struct{ Key, VersionId string }
	}
	if err := readXML(r, s, &req); err != nil {
		return err
	}
	if n := len(req.Object); n == 0 || n > 1000 {
		return errXML
	}
	type deleted struct{ Key string }
	res := struct {
		XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ DeleteResult"`
		Deleted []deleted
	}{}
	var keys []string
	for _, o := range req.Object {
		if o.VersionId != "" && o.VersionId != "null" {
			return errNotImplemented
		}
		keys = append(keys, o.Key)
		if !req.Quiet {
			res.Deleted = append(res.Deleted, deleted{o.Key})
		}
	}
	if err := c.remove(r.Context(), s.bucket, keys...); err != nil {
		return err
	}
	writeXML(w, r, http.StatusOK, res)
	return nil
}

// copy makes another key for the same Telegram message, or changes an object's own metadata.
func (c *Controller) copy(w http.ResponseWriter, r *http.Request, s *signed, key string) error {
	src, err := url.PathUnescape(r.Header.Get("X-Amz-Copy-Source"))
	if err != nil || strings.Contains(r.Header.Get("X-Amz-Copy-Source"), "?") {
		return errArgument
	}
	for h := range r.Header {
		if strings.HasPrefix(h, "X-Amz-Copy-Source-If-") {
			return errNotImplemented
		}
	}
	onlyNew, err := ifNoneMatch(r)
	if err != nil {
		return err
	}
	bucket, from, _ := strings.Cut(strings.TrimPrefix(src, "/"), "/")
	if bucket != s.bucket {
		return errAccessDenied
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	o, err := c.find(r.Context(), bucket, from)
	if err != nil {
		return err
	}
	if strings.EqualFold(r.Header.Get("X-Amz-Metadata-Directive"), "REPLACE") {
		if o.mime, o.meta, err = describe(r); err != nil {
			return err
		}
	}
	o.key, o.modified = key, time.Now().Unix()
	if err := c.save(o, onlyNew, nil); err != nil {
		return err
	}
	writeXML(w, r, http.StatusOK, struct {
		XMLName            xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ CopyObjectResult"`
		ETag, LastModified string
	}{ETag: `"` + o.etag + `"`, LastModified: isoTime(o.modified)})
	return nil
}
