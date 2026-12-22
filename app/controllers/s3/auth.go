package s3

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"telegram-drive/app/models"
)

// AWS Signature Version 4, in the Authorization header. Presigned URLs are not supported.

const (
	maxSkew     = 15 * time.Minute
	emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
)

// signed is what a valid signature proves; the body is checked against it while it is read.
type signed struct {
	bucket string // the one bucket this access key may use
	hash   string // x-amz-content-sha256
	// To check the signature of each chunk of a streaming body.
	key              []byte
	date, scope, sig string
}

func hmacSHA(key []byte, s string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(s))
	return m.Sum(nil)
}

func hexSHA(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// escape is AWS's URI encoding: everything but unreserved characters, and "/" when keepSlash.
func escape(s string, keepSlash bool) string {
	const digits = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case 'A' <= c && c <= 'Z', 'a' <= c && c <= 'z', '0' <= c && c <= '9',
			c == '-', c == '_', c == '.', c == '~', c == '/' && keepSlash:
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(digits[c>>4])
			b.WriteByte(digits[c&15])
		}
	}
	return b.String()
}

func canonicalQuery(q url.Values) string {
	var out []string
	for k, vs := range q {
		for _, v := range vs {
			out = append(out, escape(k, false)+"="+escape(v, false))
		}
	}
	slices.Sort(out)
	return strings.Join(out, "&")
}

func canonicalRequest(r *http.Request, q url.Values, headers []string, hash string) string {
	var b strings.Builder
	b.WriteString(r.Method + "\n" + escape(r.URL.Path, true) + "\n" + canonicalQuery(q) + "\n")
	for _, h := range headers {
		var v string
		switch h {
		case "host": // Go moves these two out of the header map
			v = r.Host
		case "content-length":
			v = strconv.FormatInt(r.ContentLength, 10)
		default:
			vs := slices.Clone(r.Header.Values(h))
			for i := range vs {
				vs[i] = strings.Join(strings.Fields(vs[i]), " ")
			}
			v = strings.Join(vs, ",")
		}
		b.WriteString(h + ":" + v + "\n")
	}
	b.WriteString("\n" + strings.Join(headers, ";") + "\n" + hash)
	return b.String()
}

// authenticate checks the request's signature and says which bucket it is for.
func (c *Controller) authenticate(r *http.Request, q url.Values) (*signed, error) {
	rest, ok := strings.CutPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ")
	if !ok {
		return nil, errAccessDenied
	}
	f := map[string]string{}
	for _, p := range strings.Split(rest, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(p), "=")
		f[k] = v
	}
	cred := strings.Split(f["Credential"], "/") // key/20060102/region/s3/aws4_request
	date := r.Header.Get("X-Amz-Date")
	hash := r.Header.Get("X-Amz-Content-Sha256")
	at, err := time.Parse("20060102T150405Z", date)
	if len(cred) != 5 || cred[3] != "s3" || cred[4] != "aws4_request" || err != nil || cred[1] != date[:8] || hash == "" {
		return nil, errAuthHeader
	}
	if d := time.Since(at); d > maxSkew || d < -maxSkew {
		return nil, errSkew
	}
	headers := strings.Split(f["SignedHeaders"], ";")
	if !slices.Contains(headers, "host") || !slices.IsSorted(headers) {
		return nil, errAuthHeader
	}
	// A header that changes what the request does must be covered by the signature.
	for h := range r.Header {
		if h = strings.ToLower(h); strings.HasPrefix(h, "x-amz-") && !slices.Contains(headers, h) {
			return nil, errAccessDenied
		}
	}
	s := &signed{hash: hash, date: date, scope: strings.Join(cred[1:], "/"), sig: f["Signature"]}
	if err := c.DB.QueryRowContext(r.Context(), `SELECT bucket FROM s3_keys WHERE id = $1`, cred[0]).Scan(&s.bucket); err != nil {
		return nil, notFoundAs(err, errAccessKey)
	}
	s.key = []byte("AWS4" + models.S3Secret(c.S3Master, cred[0]))
	for _, p := range cred[1:] {
		s.key = hmacSHA(s.key, p)
	}
	valid := func(r *http.Request) bool {
		want := s.sign("AWS4-HMAC-SHA256", hexSHA(canonicalRequest(r, q, headers, hash)))
		return hmac.Equal([]byte(want), []byte(s.sig))
	}
	if valid(r) {
		return s, nil
	}
	// Proxies such as Cloudflare rewrite Accept-Encoding, which some SDKs sign. Its value does
	// not matter here, so try what those SDKs send.
	if slices.Contains(headers, "accept-encoding") {
		for _, v := range []string{"identity", "gzip"} {
			r2 := &http.Request{Method: r.Method, URL: r.URL, Host: r.Host, ContentLength: r.ContentLength, Header: r.Header.Clone()}
			r2.Header.Set("Accept-Encoding", v)
			if valid(r2) {
				return s, nil
			}
		}
	}
	return nil, errSignature
}

// sign signs a string to sign made of the algorithm, date, scope and the given lines.
func (s *signed) sign(alg string, lines ...string) string {
	return hex.EncodeToString(hmacSHA(s.key, alg+"\n"+s.date+"\n"+s.scope+"\n"+strings.Join(lines, "\n")))
}
