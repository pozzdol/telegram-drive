package s3

import (
	"encoding/hex"
	"net/http"
	"strings"
	"testing"
)

// The worked examples from the AWS documentation of Signature Version 4 for S3.
func TestSignatureExamples(t *testing.T) {
	s := &signed{date: "20130524T000000Z", scope: "20130524/us-east-1/s3/aws4_request"}
	s.key = []byte("AWS4" + "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY")
	for _, p := range strings.Split(s.scope, "/") {
		s.key = hmacSHA(s.key, p)
	}
	get := func(url string, hdr ...string) *http.Request {
		r, err := http.NewRequest("GET", url, nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("X-Amz-Date", s.date)
		r.Header.Set("X-Amz-Content-Sha256", emptySHA256)
		for i := 0; i < len(hdr); i += 2 {
			r.Header.Set(hdr[i], hdr[i+1])
		}
		return r
	}
	for _, c := range []struct {
		r       *http.Request
		headers string
		want    string
	}{
		{get("https://examplebucket.s3.amazonaws.com/test.txt", "Range", "bytes=0-9"), "host;range;x-amz-content-sha256;x-amz-date",
			"f0e8bdb87c964420e857bd35b5d6ed310bd44f0170aba48dd91039c6036bdb41"},
		{get("https://examplebucket.s3.amazonaws.com/?lifecycle"), "host;x-amz-content-sha256;x-amz-date",
			"fea454ca298b7da1c68078a5d1bdbfbbe0d65c699e0f91ac7a200a0136783543"},
		{get("https://examplebucket.s3.amazonaws.com/?max-keys=2&prefix=J"), "host;x-amz-content-sha256;x-amz-date",
			"34b48302e7b5fa45bde8084f4b7868a86f0a534bc59db6670ed5711ef69dc6f7"},
	} {
		got := s.sign("AWS4-HMAC-SHA256", hexSHA(canonicalRequest(c.r, c.r.URL.Query(), strings.Split(c.headers, ";"), emptySHA256)))
		if got != c.want {
			t.Errorf("%s: got %s", c.r.URL, got)
		}
	}
	// The first chunk (64 KiB of "a") of the streaming upload example.
	got := s.sign("AWS4-HMAC-SHA256-PAYLOAD", "4f232c4386841ef735655705268965c44a0e4690baa4adea153f7db9fa80a0a9", emptySHA256, hexSHA(strings.Repeat("a", 65536)))
	if got != "ad80c730a21e5b8d04586a2213dd63b9a0e99e0e2307b0ade35a65485a288648" {
		t.Errorf("chunk signature: got %s", got)
	}
}

// Check values of the CRC catalogue for "123456789".
func TestChecksums(t *testing.T) {
	for name, want := range map[string]string{
		"x-amz-checksum-crc32":     "cbf43926",
		"x-amz-checksum-crc32c":    "e3069283",
		"x-amz-checksum-crc64nvme": "ae8b14860a799888",
	} {
		h := checksums[name]()
		h.Write([]byte("123456789"))
		if got := hex.EncodeToString(h.Sum(nil)); got != want {
			t.Errorf("%s: got %s, want %s", name, got, want)
		}
	}
}
