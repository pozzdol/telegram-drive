package s3

import (
	"context"
	"encoding/base64"
	"encoding/xml"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"
)

const maxKeys = 1000

type listed struct {
	Key, LastModified, ETag string
	Size                    int64
	StorageClass            string
}

type commonPrefix struct{ Prefix string }

type listResult struct {
	XMLName               xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListBucketResult"`
	Name, Prefix          string
	Delimiter             string  `xml:",omitempty"`
	EncodingType          string  `xml:",omitempty"`
	Marker                *string // version 1
	NextMarker            string  `xml:",omitempty"`
	StartAfter            string  `xml:",omitempty"` // version 2
	ContinuationToken     string  `xml:",omitempty"`
	NextContinuationToken string  `xml:",omitempty"`
	KeyCount              *int
	MaxKeys               int
	IsTruncated           bool
	Contents              []listed
	CommonPrefixes        []commonPrefix
}

// keyEncoder escapes keys when the client asks for it; XML cannot carry every character.
func keyEncoder(q url.Values) func(string) string {
	if q.Get("encoding-type") == "url" {
		return func(s string) string { return escape(s, true) }
	}
	return func(s string) string { return s }
}

func (c *Controller) list(w http.ResponseWriter, r *http.Request, bucket string, q url.Values) error {
	limit := maxKeys
	if v := q.Get("max-keys"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 {
			return errArgument
		}
		limit = min(n, maxKeys)
	}
	prefix, delim := q.Get("prefix"), q.Get("delimiter")
	enc := keyEncoder(q)
	res := listResult{Name: bucket, Prefix: enc(prefix), Delimiter: enc(delim), EncodingType: q.Get("encoding-type"), MaxKeys: limit}

	v2 := q.Get("list-type") == "2"
	after := q.Get("marker")
	if v2 {
		after = q.Get("start-after")
		res.StartAfter = enc(after)
		if tok := q.Get("continuation-token"); tok != "" {
			b, err := base64.RawURLEncoding.DecodeString(tok)
			if err != nil {
				return errArgument
			}
			after, res.ContinuationToken = string(b), tok
		}
	} else {
		m := enc(after)
		res.Marker = &m
	}

	if s := prefix + delim + after; !utf8.ValidString(s) || strings.ContainsRune(s, 0) {
		return errArgument
	}
	last, more, err := c.walk(r.Context(), bucket, prefix, delim, after, limit, func(o object) {
		res.Contents = append(res.Contents, listed{Key: enc(o.key), LastModified: isoTime(o.modified), ETag: `"` + o.etag + `"`, Size: o.size, StorageClass: "STANDARD"})
	}, func(p string) {
		res.CommonPrefixes = append(res.CommonPrefixes, commonPrefix{enc(p)})
	})
	if err != nil {
		return err
	}
	res.IsTruncated = more
	if v2 {
		n := len(res.Contents) + len(res.CommonPrefixes)
		res.KeyCount = &n
		if more {
			res.NextContinuationToken = base64.RawURLEncoding.EncodeToString([]byte(last))
		}
	} else if more {
		res.NextMarker = enc(last)
	}
	writeXML(w, r, http.StatusOK, res)
	return nil
}

// walk visits up to limit keys after the given one, in byte order. Keys that share the part up
// to the delimiter count as one, and are jumped over instead of read one by one.
// last is where the next page starts.
func (c *Controller) walk(ctx context.Context, bucket, prefix, delim, after string, limit int, onKey func(object), onPrefix func(string)) (last string, more bool, err error) {
	// group is the common prefix a key belongs to, "" if none.
	group := func(key string) string {
		if delim != "" && strings.HasPrefix(key, prefix) {
			if i := strings.Index(key[len(prefix):], delim); i >= 0 {
				return key[:len(prefix)+i+len(delim)]
			}
		}
		return ""
	}
	const past = "\U0010FFFF" // sorts after anything that continues a prefix
	seen := ""
	if g := group(after); g != "" && g == after {
		seen, after = g, g+past // the last page ended with this group
	}
	if limit == 0 {
		return "", false, nil
	}
	count := 0
	for {
		page, err := c.page(ctx, bucket, prefix, after)
		if err != nil {
			return "", false, err
		}
		for _, o := range page {
			if !strings.HasPrefix(o.key, prefix) { // sorted: nothing further matches
				return "", false, nil
			}
			g := group(o.key)
			if g != "" && g == seen {
				continue
			}
			if count == limit {
				return last, true, nil
			}
			count++
			if g != "" {
				seen, last = g, g
				onPrefix(g)
			} else {
				last = o.key
				onKey(o)
			}
		}
		if len(page) < maxKeys {
			return "", false, nil
		}
		after = page[len(page)-1].key
		if g := group(after); g != "" {
			after = g + past
		}
	}
}

func (c *Controller) page(ctx context.Context, bucket, prefix, after string) ([]object, error) {
	rows, err := c.DB.QueryContext(ctx, `SELECT key, size, etag, modified FROM s3_objects
		WHERE bucket = $1 AND key > $2 AND key >= $3 AND missing_at IS NULL ORDER BY key LIMIT $4`, bucket, after, prefix, maxKeys)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []object
	for rows.Next() {
		var o object
		if err := rows.Scan(&o.key, &o.size, &o.etag, &o.modified); err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

func (c *Controller) listBuckets(w http.ResponseWriter, r *http.Request, s *signed) error {
	var at int64
	if err := c.DB.QueryRowContext(r.Context(), `SELECT created_at FROM s3_buckets WHERE name = $1`, s.bucket).Scan(&at); err != nil {
		return notFoundAs(err, errNoBucket)
	}
	type bucket struct{ Name, CreationDate string }
	res := struct {
		XMLName xml.Name `xml:"http://s3.amazonaws.com/doc/2006-03-01/ ListAllMyBucketsResult"`
		Owner   struct{ ID, DisplayName string }
		Buckets struct{ Bucket []bucket }
	}{}
	res.Owner.ID, res.Owner.DisplayName = s.bucket, s.bucket
	res.Buckets.Bucket = []bucket{{s.bucket, isoTime(at)}}
	writeXML(w, r, http.StatusOK, res)
	return nil
}
