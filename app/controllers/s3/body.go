package s3

import (
	"bufio"
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"hash"
	"hash/crc32"
	"hash/crc64"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// Request bodies come plain, or in "aws-chunked" pieces that may each be signed, optionally
// followed by a checksum (a trailer). Whatever the client sent to protect the content is checked.

var checksums = map[string]func() hash.Hash{
	"x-amz-checksum-crc32":     func() hash.Hash { return crc32.NewIEEE() },
	"x-amz-checksum-crc32c":    func() hash.Hash { return crc32.New(crc32.MakeTable(crc32.Castagnoli)) },
	"x-amz-checksum-crc64nvme": func() hash.Hash { return crc64.New(crc64.MakeTable(0x9A6C9329AC4BC9B5)) },
	"x-amz-checksum-sha1":      sha1.New,
	"x-amz-checksum-sha256":    sha256.New,
}

// receive copies the decoded body to w (at most limit bytes), verifying it. On an error what was
// written must be thrown away.
func receive(w io.Writer, r *http.Request, s *signed, limit int64) (size int64, sum []byte, err error) {
	var body io.Reader = r.Body
	var chunks *chunkedBody
	want := r.ContentLength
	if strings.HasPrefix(s.hash, "STREAMING-") {
		switch s.hash {
		case "STREAMING-AWS4-HMAC-SHA256-PAYLOAD", "STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER":
			chunks = &chunkedBody{r: bufio.NewReader(r.Body), s: s, prev: s.sig, h: sha256.New()}
		case "STREAMING-UNSIGNED-PAYLOAD-TRAILER":
			chunks = &chunkedBody{r: bufio.NewReader(r.Body)}
		default:
			return 0, nil, errNotImplemented
		}
		body = chunks
		if want, err = strconv.ParseInt(r.Header.Get("X-Amz-Decoded-Content-Length"), 10, 64); err != nil || want < 0 {
			return 0, nil, errLength
		}
	}
	if want > limit {
		return 0, nil, errTooLarge
	}

	sumMD5, sum256 := md5.New(), sha256.New()
	out := []io.Writer{w, sumMD5, sum256}
	check := map[string]hash.Hash{}
	for name, make := range checksums {
		if r.Header.Get(name) != "" || strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Amz-Trailer")), name) {
			check[name] = make()
			out = append(out, check[name])
		}
	}
	size, err = io.Copy(io.MultiWriter(out...), io.LimitReader(body, limit+1))
	var known *s3Error
	switch {
	case errors.As(err, &known):
		return 0, nil, known
	case err != nil:
		return 0, nil, errIncomplete // the client went away, or our disk failed
	case size > limit:
		return 0, nil, errTooLarge
	case want >= 0 && size != want:
		return 0, nil, errIncomplete
	}

	if chunks == nil && s.hash != "UNSIGNED-PAYLOAD" && s.hash != hex.EncodeToString(sum256.Sum(nil)) {
		return 0, nil, errSHA256
	}
	sum = sumMD5.Sum(nil)
	if v := r.Header.Get("Content-Md5"); v != "" && v != base64.StdEncoding.EncodeToString(sum) {
		return 0, nil, errDigest
	}
	for name, h := range check {
		v := r.Header.Get(name)
		if v == "" && chunks != nil {
			v = chunks.trailer[name]
		}
		if v != base64.StdEncoding.EncodeToString(h.Sum(nil)) {
			return 0, nil, errDigest
		}
	}
	return size, sum, nil
}

// chunkedBody decodes aws-chunked: "<hex size>[;chunk-signature=<sig>]\r\n<data>\r\n", ending
// with a chunk of size 0 and the trailers. With s set, every signature is required and checked;
// each covers the one before, so chunks cannot be changed, dropped or reordered.
type chunkedBody struct {
	r       *bufio.Reader
	s       *signed
	prev    string // the signature before the current chunk
	sig     string // the current chunk's
	h       hash.Hash
	left    int64
	started bool
	trailer map[string]string
	err     error
}

func (b *chunkedBody) Read(p []byte) (int, error) {
	if b.err != nil {
		return 0, b.err
	}
	if b.left == 0 {
		if b.err = b.next(); b.err != nil {
			return 0, b.err
		}
	}
	n, err := b.r.Read(p[:min(int64(len(p)), b.left)])
	b.left -= int64(n)
	if b.h != nil {
		b.h.Write(p[:n])
	}
	if err == io.EOF {
		err = io.ErrUnexpectedEOF
	}
	b.err = err
	return n, err
}

func (b *chunkedBody) line() (string, error) {
	l, err := b.r.ReadSlice('\n') // at most the 4 KiB buffer
	if err != nil {
		return "", errIncomplete
	}
	return strings.TrimRight(string(l), "\r\n"), nil
}

// next finishes the current chunk and reads the header of the following one; io.EOF after the last.
func (b *chunkedBody) next() error {
	if b.started {
		if l, err := b.line(); err != nil || l != "" {
			return errIncomplete
		}
		if err := b.verify(); err != nil {
			return err
		}
	}
	b.started = true
	l, err := b.line()
	if err != nil {
		return err
	}
	size, ext, _ := strings.Cut(l, ";")
	b.sig = strings.TrimPrefix(ext, "chunk-signature=")
	if b.left, err = strconv.ParseInt(size, 16, 64); err != nil || b.left < 0 {
		return errIncomplete
	}
	if b.left > 0 {
		return nil
	}
	if err := b.verify(); err != nil {
		return err
	}
	return b.trailers()
}

func (b *chunkedBody) verify() error {
	if b.s == nil {
		return nil
	}
	want := b.s.sign("AWS4-HMAC-SHA256-PAYLOAD", b.prev, emptySHA256, hex.EncodeToString(b.h.Sum(nil)))
	if !hmac.Equal([]byte(want), []byte(b.sig)) {
		return errSignature
	}
	b.prev = b.sig
	b.h.Reset()
	return nil
}

func (b *chunkedBody) trailers() error {
	b.trailer = map[string]string{}
	var signedLines, sig string
	for range 20 {
		l, err := b.line()
		if err != nil && b.r.Buffered() == 0 {
			l = "" // some clients leave out the last empty line
		} else if err != nil {
			return err
		}
		if l == "" {
			break
		}
		k, v, _ := strings.Cut(l, ":")
		k, v = strings.ToLower(strings.TrimSpace(k)), strings.TrimSpace(v)
		if k == "x-amz-trailer-signature" {
			sig = v
			continue
		}
		b.trailer[k] = v
		signedLines += k + ":" + v + "\n"
	}
	if b.s != nil && strings.HasSuffix(b.s.hash, "-TRAILER") {
		want := b.s.sign("AWS4-HMAC-SHA256-TRAILER", b.prev, hexSHA(signedLines))
		if !hmac.Equal([]byte(want), []byte(sig)) {
			return errSignature
		}
	}
	return io.EOF
}
