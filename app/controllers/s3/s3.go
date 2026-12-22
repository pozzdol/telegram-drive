// Package s3: a small S3-compatible API, so other programs can keep a backup copy here with the
// tools they already have (rclone, restic, aws). It listens on its own port (S3_PORT), because S3
// clients want the whole host, and shares nothing with the web UI: no cookies, no accounts, and
// an access key opens exactly one bucket.
//
// An object is stored as one Telegram document. A write is answered with success only once
// Telegram has the content and the database knows it.
package s3

import (
	"context"
	"database/sql"
	"encoding/xml"
	"errors"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gotd/td/tgerr"

	"telegram-drive/app"
	"telegram-drive/app/utils/tgclient"
)

type Controller struct {
	*app.App
	dir string // part files and bodies being received

	mu      sync.Mutex      // guards changes to objects and uploads: this process is their only writer
	running map[string]*job // multipart uploads being completed

	sends chan struct{} // limits concurrent sends to Telegram
}

const maxSends = 4

// New prepares the API; bodies and parts are kept in UploadDir/s3 until Telegram has them.
func New(a *app.App) (*Controller, error) {
	c := &Controller{App: a, dir: filepath.Join(a.UploadDir, "s3"), running: map[string]*job{}, sends: make(chan struct{}, maxSends)}
	return c, os.MkdirAll(c.dir, 0o700)
}

type s3Error struct {
	status    int
	code, msg string
}

func (e *s3Error) Error() string { return e.code + ": " + e.msg }

var (
	errAccessDenied   = &s3Error{403, "AccessDenied", "Access denied."}
	errAccessKey      = &s3Error{403, "InvalidAccessKeyId", "This access key does not exist."}
	errSignature      = &s3Error{403, "SignatureDoesNotMatch", "The signature does not match. Check the secret key."}
	errSkew           = &s3Error{403, "RequestTimeTooSkewed", "The client's clock is more than 15 minutes off."}
	errAuthHeader     = &s3Error{400, "AuthorizationHeaderMalformed", "Not a valid AWS Signature Version 4 request."}
	errNoBucket       = &s3Error{404, "NoSuchBucket", "The bucket does not exist."}
	errNoKey          = &s3Error{404, "NoSuchKey", "The key does not exist."}
	errNoUpload       = &s3Error{404, "NoSuchUpload", "The multipart upload does not exist."}
	errKey            = &s3Error{400, "InvalidArgument", "Keys are 1-1024 bytes of UTF-8 without NUL."}
	errArgument       = &s3Error{400, "InvalidArgument", "Invalid argument."}
	errXML            = &s3Error{400, "MalformedXML", "The XML body is not valid."}
	errLength         = &s3Error{411, "MissingContentLength", "The content length is required."}
	errTooLarge       = &s3Error{400, "EntityTooLarge", "The object is larger than this server allows (MAX_UPLOAD_MB)."}
	errTooSmall       = &s3Error{400, "EntityTooSmall", "Every part except the last must be at least 5 MiB."}
	errIncomplete     = &s3Error{400, "IncompleteBody", "The body ended early or is malformed."}
	errSHA256         = &s3Error{400, "XAmzContentSHA256Mismatch", "The body does not match x-amz-content-sha256."}
	errDigest         = &s3Error{400, "BadDigest", "The body does not match its checksum."}
	errPart           = &s3Error{400, "InvalidPart", "A part is missing or its ETag does not match."}
	errPartOrder      = &s3Error{400, "InvalidPartOrder", "Parts must be listed in ascending order."}
	errPrecondition   = &s3Error{412, "PreconditionFailed", "The object already exists."}
	errBusy           = &s3Error{409, "OperationAborted", "The upload is being completed."}
	errSlowDown       = &s3Error{503, "SlowDown", "Telegram or this server is busy. Try again later."}
	errInternal       = &s3Error{500, "InternalError", "Internal error. Try again."}
	errNotImplemented = &s3Error{501, "NotImplemented", "This server does not support that."}
)

// notFoundAs turns "no rows" into the given S3 error and leaves other errors alone.
func notFoundAs(err error, as *s3Error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return as
	}
	return err
}

// public is what the client may see of an error; the rest goes to the log.
func public(r *http.Request, err error) *s3Error {
	var e *s3Error
	if errors.As(err, &e) {
		return e
	}
	log.Printf("s3: %s %s: %v", r.Method, r.URL.Path, err)
	return errInternal
}

type xmlError struct {
	XMLName  xml.Name `xml:"Error"`
	Code     string
	Message  string
	Resource string
}

func writeErr(w http.ResponseWriter, r *http.Request, err error) {
	e := public(r, err)
	if e.status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "30")
	}
	writeXML(w, r, e.status, xmlError{Code: e.code, Message: e.msg, Resource: r.URL.Path})
}

func writeXML(w http.ResponseWriter, r *http.Request, status int, v any) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		io.WriteString(w, xml.Header)
		xml.NewEncoder(w).Encode(v)
	}
}

// ServeHTTP routes by hand: ServeMux would redirect keys such as "a//b", which are valid.
func (c *Controller) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if err := c.route(w, r); err != nil {
		writeErr(w, r, err)
	}
}

// Parts of S3 that need no support but would be dangerous to mistake for a plain request:
// PUT /bucket/key?tagging must not overwrite the object.
var subresources = []string{"accelerate", "acl", "analytics", "attributes", "cors", "encryption", "intelligent-tiering",
	"inventory", "legal-hold", "lifecycle", "logging", "metrics", "notification", "object-lock", "ownershipControls",
	"policy", "policyStatus", "publicAccessBlock", "renameObject", "replication", "requestPayment", "restore", "retention", "select",
	"tagging", "torrent", "versionId", "versions", "website"}

func (c *Controller) route(w http.ResponseWriter, r *http.Request) error {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		return errArgument
	}
	s, err := c.authenticate(r, q)
	if err != nil {
		return err
	}
	for _, sub := range subresources {
		if q.Has(sub) {
			return errNotImplemented
		}
	}
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if bucket == "" {
		if r.Method != http.MethodGet {
			return errNotImplemented
		}
		return c.listBuckets(w, r, s)
	}
	if bucket != s.bucket {
		return errAccessDenied
	}
	if key == "" {
		return c.routeBucket(w, r, s, q)
	}
	if len(key) > 1024 || !utf8.ValidString(key) || strings.ContainsRune(key, 0) {
		return errKey
	}
	upload := q.Get("uploadId")
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		if q.Has("uploadId") {
			return errNotImplemented // ListParts
		}
		return c.get(w, r, bucket, key)
	case http.MethodPut:
		switch {
		case q.Has("uploadId"):
			return c.putPart(w, r, s, key, upload, q.Get("partNumber"))
		case r.Header.Get("X-Amz-Copy-Source") != "":
			return c.copy(w, r, s, key)
		}
		return c.put(w, r, s, key)
	case http.MethodPost:
		switch {
		case q.Has("uploads"):
			return c.createUpload(w, r, bucket, key)
		case q.Has("uploadId"):
			return c.complete(w, r, s, key, upload)
		}
	case http.MethodDelete:
		if q.Has("uploadId") {
			return c.abort(w, bucket, key, upload)
		}
		if err := c.remove(r.Context(), bucket, key); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
	return errNotImplemented
}

func (c *Controller) routeBucket(w http.ResponseWriter, r *http.Request, s *signed, q url.Values) error {
	switch r.Method {
	case http.MethodHead, http.MethodPut: // tools "create" the bucket before using it; it exists
		w.WriteHeader(http.StatusOK)
		return nil
	case http.MethodPost:
		if q.Has("delete") {
			return c.removeMany(w, r, s)
		}
	case http.MethodGet:
		switch {
		case q.Has("location"):
			writeXML(w, r, http.StatusOK, struct {
				XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ LocationConstraint"`
			}{})
			return nil
		case q.Has("versioning"):
			writeXML(w, r, http.StatusOK, struct {
				XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ VersioningConfiguration"`
			}{})
			return nil
		case q.Has("uploads"):
			return c.listUploads(w, r, s.bucket, q)
		}
		return c.list(w, r, s.bucket, q)
	}
	return errNotImplemented
}

// send stores content as a Telegram document and returns its message id. open gives the content
// from the start, again for every attempt. It outlives the request: a client that gives up while
// Telegram is receiving must not leave a message nobody knows about.
func (c *Controller) send(open func() (io.ReadCloser, error), key string, size int64, mime string) (int, error) {
	if size == 0 {
		return 0, nil
	}
	c.sends <- struct{}{}
	defer func() { <-c.sends }()
	name := path.Base(key)
	for len(name) > 200 { // Telegram's file name limit, cut between characters
		_, n := utf8.DecodeRuneInString(name)
		name = name[n:]
	}
	var err error
	for attempt := range 3 {
		var f io.ReadCloser
		if f, err = open(); err != nil {
			return 0, err
		}
		var msg int
		msg, err = c.TG.Upload(c.Ctx, f, name, size, mime, tgclient.ProgressFunc(func(int64) {}))
		f.Close()
		if err == nil {
			return msg, nil
		}
		wait := time.Duration(attempt+1) * 2 * time.Second
		if d, ok := tgerr.AsFloodWait(err); ok {
			wait = d
		}
		log.Printf("s3: send to Telegram, attempt %d: %v", attempt+1, err)
		if wait > 30*time.Second || attempt == 2 {
			break // longer than a client waits; it retries on its own
		}
		select {
		case <-time.After(wait):
		case <-c.Ctx.Done():
			return 0, errSlowDown
		}
	}
	return 0, errSlowDown
}

// drop removes a message that was sent but could not be recorded.
func (c *Controller) drop(msg int) {
	if msg != 0 {
		if err := c.TG.Delete(context.Background(), msg); err != nil {
			log.Printf("s3: message %d is not used but could not be deleted: %v", msg, err)
		}
	}
}
