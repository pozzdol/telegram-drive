package routes

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"telegram-drive/app"
	"telegram-drive/app/controllers/s3"
	"telegram-drive/app/models"
	"telegram-drive/app/utils/tgclient"
)

// flakyTG is fakeTG with a switch to refuse uploads.
type flakyTG struct {
	fakeTG
	down bool
}

func (f *flakyTG) Upload(ctx context.Context, r io.Reader, n string, s int64, m string, p tgclient.ProgressFunc) (int, error) {
	if f.down {
		return 0, errors.New("telegram is down")
	}
	return f.fakeTG.Upload(ctx, r, n, s, m, p)
}

// s3Client signs requests the way S3 clients do.
type s3Client struct {
	h           http.Handler
	key, secret string
	when        time.Time // zero: now
}

func mac(key []byte, s string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(s))
	return m.Sum(nil)
}

func sha(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// do sends path (already escaped, with a sorted query). A header "x-amz-content-sha256" in hdr
// overrides the hash of the body; tamper changes the request after signing.
func (c s3Client) do(method, path string, body []byte, hdr map[string]string, tamper ...func(*http.Request)) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://s3.test"+path, bytes.NewReader(body))
	at := c.when
	if at.IsZero() {
		at = time.Now()
	}
	date := at.UTC().Format("20060102T150405Z")
	r.Header.Set("X-Amz-Date", date)
	r.Header.Set("X-Amz-Content-Sha256", sha(body))
	names := []string{"host", "x-amz-date"}
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	for k := range r.Header {
		if k = strings.ToLower(k); !slices.Contains(names, k) {
			names = append(names, k)
		}
	}
	slices.Sort(names)
	p, q, _ := strings.Cut(path, "?")
	canon := method + "\n" + p + "\n" + q + "\n"
	for _, n := range names {
		v := r.Header.Get(n)
		if n == "host" {
			v = "s3.test"
		}
		canon += n + ":" + v + "\n"
	}
	canon += "\n" + strings.Join(names, ";") + "\n" + r.Header.Get("X-Amz-Content-Sha256")
	scope := date[:8] + "/auto/s3/aws4_request"
	k := []byte("AWS4" + c.secret)
	for _, s := range strings.Split(scope, "/") {
		k = mac(k, s)
	}
	sig := hex.EncodeToString(mac(k, "AWS4-HMAC-SHA256\n"+date+"\n"+scope+"\n"+sha([]byte(canon))))
	r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+c.key+"/"+scope+", SignedHeaders="+strings.Join(names, ";")+", Signature="+sig)
	for _, f := range tamper {
		f(r)
	}
	rec := httptest.NewRecorder()
	c.h.ServeHTTP(rec, r)
	return rec
}

func TestS3(t *testing.T) {
	db := testDB(t)
	tg := &flakyTG{fakeTG: fakeTG{msgs: map[int][]byte{}}}
	keyFile := filepath.Join(t.TempDir(), "s3.key")
	master, err := models.LoadS3Master(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := models.LoadS3Master(keyFile); err != nil || !bytes.Equal(master, again) {
		t.Fatalf("master key changed between runs: %v", err)
	}
	dir := t.TempDir()
	h, err := s3.New(&app.App{Ctx: context.Background(), DB: db, TG: tg, UploadDir: dir, MaxUpload: 12 << 20, S3Master: master})
	if err != nil {
		t.Fatal(err)
	}
	client := func(bucket string) s3Client {
		id, err := models.AddS3Key(db, bucket)
		if err != nil {
			t.Fatal(err)
		}
		return s3Client{h: h, key: id, secret: models.S3Secret(master, id)}
	}
	if _, err := models.AddS3Key(db, "Not_Valid"); err == nil {
		t.Fatal("invalid bucket name accepted")
	}
	a, b := client("app-a"), client("app-b")

	expect := func(status int, code string, rec *httptest.ResponseRecorder, what string) *httptest.ResponseRecorder {
		t.Helper()
		if rec.Code != status || (code != "" && !strings.Contains(rec.Body.String(), "<Code>"+code+"</Code>")) {
			t.Fatalf("%s: want %d %s, got %d %s", what, status, code, rec.Code, rec.Body)
		}
		return rec
	}
	count := func(table string) (n int) {
		t.Helper()
		if err := db.QueryRow(`SELECT count(*) FROM ` + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	noFiles := func(what string) {
		t.Helper()
		if left, _ := os.ReadDir(filepath.Join(dir, "s3")); len(left) != 0 {
			t.Fatalf("%s: %d file(s) left on disk", what, len(left))
		}
	}
	etag := func(b []byte) string { return fmt.Sprintf(`"%x"`, md5.Sum(b)) }

	// Who gets in.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/app-a/", nil))
	expect(403, "AccessDenied", rec, "no signature")
	bad := a
	bad.secret = "wrong"
	expect(403, "SignatureDoesNotMatch", bad.do("GET", "/app-a/", nil, nil), "wrong secret")
	bad = a
	bad.key = "TDNOSUCHKEY"
	expect(403, "InvalidAccessKeyId", bad.do("GET", "/app-a/", nil, nil), "unknown key")
	bad = a
	bad.when = time.Now().Add(-time.Hour)
	expect(403, "RequestTimeTooSkewed", bad.do("GET", "/app-a/", nil, nil), "old request")
	expect(403, "AccessDenied", b.do("GET", "/app-a/", nil, nil), "another app's bucket")
	expect(403, "AccessDenied", b.do("PUT", "/app-a/x", []byte("x"), nil), "write to another app's bucket")
	expect(403, "SignatureDoesNotMatch", a.do("GET", "/app-a/x", nil, nil, func(r *http.Request) { r.URL.Path = "/app-a/y" }), "changed path")
	expect(403, "SignatureDoesNotMatch", a.do("GET", "/app-a/?prefix=a", nil, nil, func(r *http.Request) { r.URL.RawQuery = "prefix=b" }), "changed query")
	expect(403, "AccessDenied", a.do("PUT", "/app-a/x", []byte("x"), nil, func(r *http.Request) { r.Header.Set("X-Amz-Copy-Source", "/app-a/y") }), "unsigned x-amz header")
	expect(200, "", a.do("GET", "/app-a/", nil, map[string]string{"Accept-Encoding": "identity"}, func(r *http.Request) { r.Header.Set("Accept-Encoding", "gzip, br") }), "proxy changed Accept-Encoding")

	// Store, read back, overwrite.
	hello := []byte("hello backup")
	put := map[string]string{"Content-Type": "text/plain", "x-amz-meta-mtime": "123.5"}
	rec = expect(200, "", a.do("PUT", "/app-a/db/2026%20jan%2Bfeb.sql", hello, put), "put")
	if rec.Header().Get("ETag") != etag(hello) {
		t.Fatalf("etag %s", rec.Header().Get("ETag"))
	}
	rec = expect(200, "", a.do("GET", "/app-a/db/2026%20jan%2Bfeb.sql", nil, nil), "get")
	if rec.Body.String() != string(hello) || rec.Header().Get("ETag") != etag(hello) || rec.Header().Get("Content-Type") != "text/plain" ||
		len(rec.Header()["x-amz-meta-mtime"]) != 1 {
		t.Fatalf("get: %q %v", rec.Body, rec.Header())
	}
	rec = expect(200, "", a.do("HEAD", "/app-a/db/2026%20jan%2Bfeb.sql", nil, nil), "head")
	if rec.Header().Get("Content-Length") != "12" || rec.Body.Len() != 0 {
		t.Fatalf("head: %v", rec.Header())
	}
	rec = expect(206, "", a.do("GET", "/app-a/db/2026%20jan%2Bfeb.sql", nil, map[string]string{"Range": "bytes=6-"}), "range")
	if rec.Body.String() != "backup" {
		t.Fatalf("range: %q", rec.Body)
	}
	expect(404, "NoSuchKey", a.do("GET", "/app-a/none", nil, nil), "missing key")
	expect(501, "NotImplemented", a.do("PUT", "/app-a/db/2026%20jan%2Bfeb.sql?tagging=", []byte("<Tagging/>"), nil), "subresource must not overwrite")
	expect(412, "PreconditionFailed", a.do("PUT", "/app-a/db/2026%20jan%2Bfeb.sql", []byte("x"), map[string]string{"If-None-Match": "*"}), "do not overwrite")
	expect(200, "", a.do("PUT", "/app-a/db/2026%20jan%2Bfeb.sql", []byte("second"), nil), "overwrite")
	if got := a.do("GET", "/app-a/db/2026%20jan%2Bfeb.sql", nil, nil).Body.String(); got != "second" {
		t.Fatalf("after overwrite: %q", got)
	}
	expect(200, "", a.do("PUT", "/app-a/empty", nil, nil), "empty object")
	if got := expect(200, "", a.do("GET", "/app-a/empty", nil, nil), "get empty"); got.Body.Len() != 0 {
		t.Fatal("empty object is not empty")
	}

	// Damaged bodies are refused and leave nothing behind.
	sent := len(tg.msgs)
	expect(400, "XAmzContentSHA256Mismatch", a.do("PUT", "/app-a/bad", hello, map[string]string{"X-Amz-Content-Sha256": sha([]byte("other"))}), "wrong sha256")
	expect(400, "BadDigest", a.do("PUT", "/app-a/bad", hello, map[string]string{"Content-Md5": "AAAAAAAAAAAAAAAAAAAAAA=="}), "wrong md5")
	expect(400, "BadDigest", a.do("PUT", "/app-a/bad", hello, map[string]string{"X-Amz-Checksum-Crc32": "AAAAAA=="}), "wrong crc32")
	expect(400, "IncompleteBody", a.do("PUT", "/app-a/bad", hello, map[string]string{"X-Amz-Content-Sha256": "UNSIGNED-PAYLOAD"}, func(r *http.Request) { r.ContentLength = 99 }), "short body")
	expect(400, "EntityTooLarge", a.do("PUT", "/app-a/bad", make([]byte, 12<<20+1), nil), "too large")

	// aws-chunked with a checksum trailer, as recent AWS SDKs send over HTTPS.
	chunked := func(crc string) *httptest.ResponseRecorder {
		body := "5\r\nhello\r\n7\r\n backup\r\n0\r\nx-amz-checksum-crc32:" + crc + "\r\n\r\n"
		return a.do("PUT", "/app-a/chunked", []byte(body), map[string]string{"X-Amz-Content-Sha256": "STREAMING-UNSIGNED-PAYLOAD-TRAILER",
			"X-Amz-Decoded-Content-Length": "12", "X-Amz-Trailer": "x-amz-checksum-crc32", "Content-Encoding": "aws-chunked"})
	}
	expect(400, "BadDigest", chunked("AAAAAA=="), "wrong trailer")
	if len(tg.msgs) != sent {
		t.Fatal("a refused body reached Telegram")
	}
	sum := crc32.NewIEEE()
	sum.Write(hello)
	expect(200, "", chunked(base64.StdEncoding.EncodeToString(sum.Sum(nil))), "chunked put")
	rec = a.do("GET", "/app-a/chunked", nil, nil)
	if rec.Body.String() != string(hello) || rec.Header().Get("Content-Encoding") != "" {
		t.Fatalf("chunked: %q %v", rec.Body, rec.Header())
	}

	// Success is only ever reported once Telegram has the content.
	tg.down = true
	expect(503, "SlowDown", a.do("PUT", "/app-a/lost", hello, nil), "telegram down")
	tg.down = false
	expect(404, "NoSuchKey", a.do("GET", "/app-a/lost", nil, nil), "failed put is not listed")
	noFiles("after puts")

	// Copies share the message; it goes when the last of them does, after a while.
	expect(200, "", a.do("PUT", "/app-a/copy", nil, map[string]string{"X-Amz-Copy-Source": "/app-a/chunked"}), "copy")
	expect(403, "AccessDenied", b.do("PUT", "/app-b/steal", nil, map[string]string{"X-Amz-Copy-Source": "/app-a/chunked"}), "copy from another bucket")
	expect(204, "", a.do("DELETE", "/app-a/chunked", nil, nil), "delete")
	if err := h.Clean(time.Now().Add(2 * time.Hour)); err != nil {
		t.Fatal(err)
	}
	if got := a.do("GET", "/app-a/copy", nil, nil).Body.String(); got != string(hello) {
		t.Fatalf("copy lost its content: %q", got)
	}
	before := len(tg.msgs)
	expect(204, "", a.do("DELETE", "/app-a/copy", nil, nil), "delete the copy")
	expect(204, "", a.do("DELETE", "/app-a/copy", nil, nil), "delete again")
	h.Clean(time.Now())
	if len(tg.msgs) != before {
		t.Fatal("message deleted at once; a running download would break")
	}
	h.Clean(time.Now().Add(2 * time.Hour))
	if len(tg.msgs) != before-1 || count("s3_garbage") != 0 {
		t.Fatalf("message of a deleted object still in Telegram: %d, was %d", len(tg.msgs), before)
	}

	// Multipart.
	uploadID := regexp.MustCompile(`<UploadId>(.+)</UploadId>`)
	start := func(key string) string {
		t.Helper()
		return uploadID.FindStringSubmatch(expect(200, "", a.do("POST", "/app-a/"+key+"?uploads=", nil, nil), "create upload").Body.String())[1]
	}
	id := start("big")
	p1, p2 := bytes.Repeat([]byte("1"), 5<<20), []byte("the end")
	part := func(key, id string, n int, b []byte) *httptest.ResponseRecorder {
		return a.do("PUT", fmt.Sprintf("/app-a/%s?partNumber=%d&uploadId=%s", key, n, id), b, nil)
	}
	complete := func(key, id string, etags ...string) *httptest.ResponseRecorder {
		body := "<CompleteMultipartUpload>"
		for i, e := range etags {
			body += fmt.Sprintf("<Part><PartNumber>%d</PartNumber><ETag>%s</ETag></Part>", i+1, e)
		}
		return a.do("POST", "/app-a/"+key+"?uploadId="+id, []byte(body+"</CompleteMultipartUpload>"), nil)
	}
	expect(200, "", part("big", id, 2, p2), "part 2 first")
	expect(200, "", part("big", id, 1, []byte("wrong")), "part 1")
	expect(400, "EntityTooSmall", complete("big", id, etag([]byte("wrong")), etag(p2)), "small first part")
	expect(200, "", part("big", id, 1, p1), "part 1 again")
	expect(400, "InvalidPart", complete("big", id, etag([]byte("wrong")), etag(p2)), "etag of the replaced part")
	expect(400, "EntityTooLarge", part("big", id, 3, make([]byte, 8<<20)), "parts over the limit together")
	expect(404, "NoSuchUpload", part("other", id, 1, p1), "upload of another key")
	expect(404, "NoSuchKey", a.do("GET", "/app-a/big", nil, nil), "not visible before completion")

	tg.down = true
	expect(503, "SlowDown", complete("big", id, etag(p1), etag(p2)), "complete while telegram is down")
	tg.down = false
	before = len(tg.msgs)
	var wg sync.WaitGroup
	for range 3 { // a client that retries must not store the object twice
		wg.Go(func() {
			if rec := complete("big", id, etag(p1), etag(p2)); rec.Code != 200 || !strings.Contains(rec.Body.String(), "-2&#34;</ETag>") {
				t.Errorf("complete: %d %s", rec.Code, rec.Body)
			}
		})
	}
	wg.Wait()
	if len(tg.msgs) != before+1 {
		t.Fatalf("completing three times sent %d documents", len(tg.msgs)-before)
	}
	if got := a.do("GET", "/app-a/big", nil, nil).Body.Bytes(); !bytes.Equal(got, append(slices.Clone(p1), p2...)) {
		t.Fatalf("multipart content differs (%d bytes)", len(got))
	}
	id = start("aborted")
	part("aborted", id, 1, p2)
	expect(204, "", a.do("DELETE", "/app-a/aborted?uploadId="+id, nil, nil), "abort")
	expect(404, "NoSuchUpload", part("aborted", id, 1, p2), "part after abort")
	id = start("forgotten")
	part("forgotten", id, 1, p2)
	h.Clean(time.Now().Add(25 * time.Hour))
	if n := count("s3_uploads"); n != 0 {
		t.Fatalf("%d old upload(s) left", n)
	}
	noFiles("after multipart")

	// Listing: byte order, delimiter, and pages that neither skip nor repeat.
	for _, k := range []string{"B", "a", "d/1", "d/2", "d/e/3", "d0", "z&%3C"} {
		expect(200, "", b.do("PUT", "/app-b/"+strings.ReplaceAll(k, "&", "%26"), []byte(k), nil), "put "+k)
	}
	item := regexp.MustCompile(`<(?:Key|CommonPrefixes><Prefix)>(.*?)<`)
	next := regexp.MustCompile(`<NextContinuationToken>(.*?)<`)
	list := func(query string, size int) (out []string) {
		t.Helper()
		token := ""
		for range 20 {
			q := fmt.Sprintf("/app-b/?%s&max-keys=%d", query, size)
			if token != "" {
				q = strings.Replace(q, "?", "?continuation-token="+token+"&", 1)
			}
			body := expect(200, "", b.do("GET", q, nil, nil, func(r *http.Request) {}), "list").Body.String()
			for _, m := range item.FindAllStringSubmatch(body, -1) {
				out = append(out, m[1])
			}
			m := next.FindStringSubmatch(body)
			if m == nil {
				return out
			}
			token = m[1]
		}
		t.Fatal("listing does not end")
		return nil
	}
	for _, size := range []int{1, 2, 3, 1000} {
		if got := list("list-type=2", size); fmt.Sprint(got) != "[B a d/1 d/2 d/e/3 d0 z&amp;&lt;]" {
			t.Errorf("list all, %d per page: %v", size, got)
		}
		got := list("delimiter=%2F&list-type=2", size)
		slices.Sort(got) // keys and prefixes come in separate lists
		if fmt.Sprint(got) != "[B a d/ d0 z&amp;&lt;]" {
			t.Errorf("list with delimiter, %d per page: %v", size, got)
		}
	}
	body := b.do("GET", "/app-b/?delimiter=%2F&encoding-type=url&list-type=2&prefix=d%2F", nil, nil).Body.String()
	if got := fmt.Sprint(item.FindAllStringSubmatch(body, -1)); strings.Count(got, "d/") != 6 || !strings.Contains(body, "<KeyCount>3</KeyCount>") {
		t.Errorf("list one folder: %s", body)
	}
	if body := b.do("GET", "/app-b/", nil, nil).Body.String(); !strings.Contains(body, "z&amp;&lt;") {
		t.Errorf("version 1 list: %s", body)
	}

	// Deleted in Telegram itself: hidden until sent again, so a sync repairs it.
	var msg int
	db.QueryRow(`SELECT msg_id FROM s3_objects WHERE bucket = 'app-b' AND key = 'a'`).Scan(&msg)
	delete(tg.msgs, msg)
	if n, err := h.CheckMissing(); n != 1 || err != nil {
		t.Fatalf("missing check: %d %v", n, err)
	}
	expect(404, "", b.do("HEAD", "/app-b/a", nil, nil), "missing object")
	expect(200, "", b.do("PUT", "/app-b/a", []byte("a"), map[string]string{"If-None-Match": "*"}), "send it again")
	expect(200, "", b.do("GET", "/app-b/a", nil, nil), "repaired")

	expect(200, "", b.do("POST", "/app-b/?delete=", []byte(`<Delete><Object><Key>a</Key></Object><Object><Key>d/1</Key></Object></Delete>`), nil), "delete many")
	if got := list("list-type=2", 1000); fmt.Sprint(got) != "[B d/2 d/e/3 d0 z&amp;&lt;]" {
		t.Errorf("after delete: %v", got)
	}

	db.Exec(`DELETE FROM s3_keys WHERE id = $1`, b.key)
	expect(403, "InvalidAccessKeyId", b.do("GET", "/app-b/", nil, nil), "revoked key")
}
