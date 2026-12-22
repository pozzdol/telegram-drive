package s3

import (
	"crypto/md5"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Multipart uploads: the parts wait on this server's disk; completing the upload sends them to
// Telegram as one document.

const (
	minPart     = 5 << 20
	maxParts    = 10000
	maxOpen     = 8                // unfinished uploads per bucket: each can hold MAX_UPLOAD_MB on disk
	uploadHours = 24               // an upload not completed by then is dropped
	keepAlive   = 10 * time.Second // while completing; Cloudflare gives up after 100 s of silence
)

// job is one upload being completed; requests for the same upload share it.
type job struct {
	done chan struct{}
	etag string
	err  error
}

func (c *Controller) partPath(upload string, n int) string {
	return filepath.Join(c.dir, upload+"."+strconv.Itoa(n))
}

func (c *Controller) createUpload(w http.ResponseWriter, r *http.Request, bucket, key string) error {
	mime, meta, err := describe(r)
	if err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	var open int
	if err := c.DB.QueryRow(`SELECT count(*) FROM s3_uploads WHERE bucket = $1 AND etag IS NULL`, bucket).Scan(&open); err != nil {
		return err
	}
	if open >= maxOpen {
		return errSlowDown
	}
	id := rand.Text()
	if _, err := c.DB.Exec(`INSERT INTO s3_uploads (id, bucket, key, mime, meta, created_at) VALUES ($1, $2, $3, $4, $5, $6)`,
		id, bucket, key, mime, meta, time.Now().Unix()); err != nil {
		return err
	}
	writeXML(w, r, http.StatusOK, struct {
		XMLName               xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ InitiateMultipartUploadResult"`
		Bucket, Key, UploadId string
	}{Bucket: bucket, Key: key, UploadId: id})
	return nil
}

// openUpload finds an upload; etag is set if it was completed already.
func (c *Controller) openUpload(bucket, key, id string) (o object, etag string, err error) {
	o = object{bucket: bucket, key: key}
	var done sql.NullString
	err = c.DB.QueryRow(`SELECT mime, meta, etag FROM s3_uploads WHERE id = $1 AND bucket = $2 AND key = $3`, id, bucket, key).
		Scan(&o.mime, &o.meta, &done)
	return o, done.String, notFoundAs(err, errNoUpload)
}

func (c *Controller) putPart(w http.ResponseWriter, r *http.Request, s *signed, key, id, number string) error {
	n, err := strconv.Atoi(number)
	if err != nil || n < 1 || n > maxParts {
		return errArgument
	}
	if r.Header.Get("X-Amz-Copy-Source") != "" {
		return errNotImplemented
	}
	if _, etag, err := c.openUpload(s.bucket, key, id); err != nil {
		return err
	} else if etag != "" {
		return errNoUpload
	}
	f, err := os.CreateTemp(c.dir, "part-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name()) // gone already once renamed
	size, sum, err := receive(f, r, s, c.MaxUpload)
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.running[id] != nil {
		return errBusy
	}
	if _, etag, err := c.openUpload(s.bucket, key, id); err != nil { // aborted meanwhile?
		return err
	} else if etag != "" {
		return errNoUpload
	}
	var others int64
	if err := c.DB.QueryRow(`SELECT coalesce(sum(size), 0)::bigint FROM s3_parts WHERE upload_id = $1 AND n <> $2`, id, n).Scan(&others); err != nil {
		return err
	}
	if others+size > c.MaxUpload {
		return errTooLarge
	}
	if err := os.Rename(f.Name(), c.partPath(id, n)); err != nil {
		return err
	}
	etag := hex.EncodeToString(sum)
	if _, err := c.DB.Exec(`INSERT INTO s3_parts (upload_id, n, size, md5) VALUES ($1, $2, $3, $4)
		ON CONFLICT (upload_id, n) DO UPDATE SET size = EXCLUDED.size, md5 = EXCLUDED.md5`, id, n, size, etag); err != nil {
		return err
	}
	w.Header().Set("ETag", `"`+etag+`"`)
	w.WriteHeader(http.StatusOK)
	return nil
}

type part struct {
	n    int
	size int64
	md5  string
}

func (c *Controller) parts(id string) ([]part, error) {
	rows, err := c.DB.Query(`SELECT n, size, md5 FROM s3_parts WHERE upload_id = $1 ORDER BY n`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []part
	for rows.Next() {
		var p part
		if err := rows.Scan(&p.n, &p.size, &p.md5); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// dropParts deletes the part files of an upload.
func (c *Controller) dropParts(id string) {
	files, _ := filepath.Glob(filepath.Join(c.dir, id+".*"))
	for _, f := range files {
		os.Remove(f)
	}
}

func (c *Controller) complete(w http.ResponseWriter, r *http.Request, s *signed, key, id string) error {
	onlyNew, err := ifNoneMatch(r)
	if err != nil {
		return err
	}
	var req struct {
		Part []struct {
			PartNumber int
			ETag       string
		}
	}
	if err := readXML(r, s, &req); err != nil {
		return err
	}
	if len(req.Part) == 0 || len(req.Part) > maxParts {
		return errXML
	}

	c.mu.Lock()
	j := c.running[id]
	o, etag, err := c.openUpload(s.bucket, key, id)
	switch {
	case err != nil:
		c.mu.Unlock()
		return err
	case etag != "": // completed before, but the client did not get the answer
		j = &job{done: make(chan struct{}), etag: etag}
		close(j.done)
	case j == nil:
		have, err := c.parts(id)
		if err != nil {
			c.mu.Unlock()
			return err
		}
		stored := map[int]part{}
		for _, p := range have {
			stored[p.n] = p
		}
		var use []part
		sums := md5.New()
		for i, p := range req.Part {
			got, ok := stored[p.PartNumber]
			switch {
			case i > 0 && p.PartNumber <= req.Part[i-1].PartNumber:
				err = errPartOrder
			case !ok || strings.Trim(p.ETag, `"`) != got.md5:
				err = errPart
			case i < len(req.Part)-1 && got.size < minPart:
				err = errTooSmall
			}
			if err != nil {
				c.mu.Unlock()
				return err
			}
			b, _ := hex.DecodeString(got.md5)
			sums.Write(b)
			o.size += got.size
			use = append(use, got)
		}
		o.etag = fmt.Sprintf("%x-%d", sums.Sum(nil), len(use))
		j = &job{done: make(chan struct{})}
		c.running[id] = j
		go c.finish(j, id, o, use, onlyNew)
	}
	c.mu.Unlock()

	// A big object takes longer to reach Telegram than proxies and clients wait for an answer.
	// S3 itself does the same: 200 at once, spaces while working, then the result or an error.
	select {
	case <-j.done:
		if j.err != nil {
			return j.err
		}
	case <-time.After(keepAlive):
	}
	w.Header().Set("Content-Type", "application/xml")
	io.WriteString(w, xml.Header)
	tick := time.NewTicker(keepAlive)
	defer tick.Stop()
	for waiting := true; waiting; {
		select {
		case <-j.done:
			waiting = false
		case <-r.Context().Done():
			return nil // finish carries on; the client's retry joins it
		case <-tick.C:
			io.WriteString(w, " ")
			http.NewResponseController(w).Flush()
		}
	}
	if j.err != nil {
		e := public(r, j.err)
		return ignore(xml.NewEncoder(w).Encode(xmlError{Code: e.code, Message: e.msg, Resource: r.URL.Path}))
	}
	return ignore(xml.NewEncoder(w).Encode(struct {
		XMLName                     xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ CompleteMultipartUploadResult"`
		Location, Bucket, Key, ETag string
	}{Location: "/" + s.bucket + "/" + key, Bucket: s.bucket, Key: key, ETag: `"` + j.etag + `"`}))
}

// ignore: once the answer has started, an error can no longer be reported in it.
func ignore(error) error { return nil }

// finish sends the parts to Telegram and records the object. After a failure the upload stays,
// so the client can complete it again.
func (c *Controller) finish(j *job, id string, o object, use []part, onlyNew bool) {
	o.msg, j.err = c.send(func() (io.ReadCloser, error) {
		return &partReader{c: c, id: id, parts: use}, nil
	}, o.key, o.size, o.mime)
	c.mu.Lock()
	defer c.mu.Unlock()
	if j.err == nil {
		o.modified = time.Now().Unix()
		j.err = c.save(o, onlyNew, func(tx *sql.Tx) error {
			if _, err := tx.Exec(`DELETE FROM s3_parts WHERE upload_id = $1`, id); err != nil {
				return err
			}
			_, err := tx.Exec(`UPDATE s3_uploads SET etag = $1 WHERE id = $2`, o.etag, id)
			return err
		})
		if j.err != nil {
			c.drop(o.msg)
		} else {
			j.etag = o.etag
			c.dropParts(id)
		}
	}
	if j.err != nil {
		log.Printf("s3: complete %s/%s: %v", o.bucket, o.key, j.err)
	}
	delete(c.running, id)
	close(j.done)
}

// partReader reads the part files one after the other, with one open at a time.
type partReader struct {
	c     *Controller
	id    string
	parts []part
	f     *os.File
}

func (p *partReader) Read(b []byte) (int, error) {
	for {
		if p.f == nil {
			if len(p.parts) == 0 {
				return 0, io.EOF
			}
			f, err := os.Open(p.c.partPath(p.id, p.parts[0].n))
			if err != nil {
				return 0, err
			}
			p.f, p.parts = f, p.parts[1:]
		}
		n, err := p.f.Read(b)
		if n > 0 || (err != nil && err != io.EOF) {
			return n, err
		}
		if err == io.EOF {
			p.Close()
		}
	}
}

func (p *partReader) Close() error {
	if p.f == nil {
		return nil
	}
	f := p.f
	p.f = nil
	return f.Close()
}

func (c *Controller) abort(w http.ResponseWriter, bucket, key, id string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.running[id] != nil {
		return errBusy
	}
	res, err := c.DB.Exec(`DELETE FROM s3_uploads WHERE id = $1 AND bucket = $2 AND key = $3`, id, bucket, key)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return errNoUpload
	}
	c.dropParts(id)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

// listUploads lists unfinished uploads, for clients that clean up after themselves. There are
// never more than maxOpen, so it needs no pages.
func (c *Controller) listUploads(w http.ResponseWriter, r *http.Request, bucket string, q url.Values) error {
	rows, err := c.DB.QueryContext(r.Context(), `SELECT key, id, created_at FROM s3_uploads WHERE bucket = $1 AND etag IS NULL ORDER BY key, id`, bucket)
	if err != nil {
		return err
	}
	defer rows.Close()
	type upload struct{ Key, UploadId, Initiated string }
	res := struct {
		XMLName        xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListMultipartUploadsResult"`
		Bucket, Prefix string
		EncodingType   string `xml:",omitempty"`
		MaxUploads     int
		IsTruncated    bool
		Upload         []upload
	}{Bucket: bucket, EncodingType: q.Get("encoding-type"), MaxUploads: 1000}
	enc := keyEncoder(q)
	res.Prefix = enc(q.Get("prefix"))
	for rows.Next() {
		var u upload
		var at int64
		if err := rows.Scan(&u.Key, &u.UploadId, &at); err != nil {
			return err
		}
		if strings.HasPrefix(u.Key, q.Get("prefix")) {
			u.Key, u.Initiated = enc(u.Key), isoTime(at)
			res.Upload = append(res.Upload, u)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	writeXML(w, r, http.StatusOK, res)
	return nil
}
