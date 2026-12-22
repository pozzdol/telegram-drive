package models

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"regexp"
)

// s3Schema: objects stored through the S3 API (see app/controllers/s3). They live apart from
// files and folders: keys are unique, nothing done in the web UI can touch a backup, and an
// access key can never reach anyone's drive. BINARY is the byte-order collation S3 lists in
// ("C" in PostgreSQL). The same for both databases otherwise.
const s3Schema = `
CREATE TABLE IF NOT EXISTS s3_buckets (
	name       text PRIMARY KEY,
	created_at bigint NOT NULL
);
CREATE TABLE IF NOT EXISTS s3_keys (
	id         text PRIMARY KEY, -- the access key id; the secret is derived from it (S3Secret)
	bucket     text NOT NULL REFERENCES s3_buckets(name),
	created_at bigint NOT NULL
);
CREATE TABLE IF NOT EXISTS s3_objects (
	bucket     text NOT NULL REFERENCES s3_buckets(name),
	key        text COLLATE BINARY NOT NULL,
	size       bigint NOT NULL,
	etag       text NOT NULL,   -- md5 of the content, or the md5 of the part md5s (multipart)
	mime       text NOT NULL,
	meta       text NOT NULL,   -- JSON object: x-amz-meta-* and the other headers to send back
	msg_id     bigint NOT NULL, -- 0 = empty, no Telegram message; copies share one message
	modified   bigint NOT NULL,
	missing_at bigint,          -- the message was found deleted in Telegram: hidden, so the client sends it again
	PRIMARY KEY (bucket, key)
);
CREATE INDEX IF NOT EXISTS s3_objects_msg ON s3_objects(msg_id);
CREATE TABLE IF NOT EXISTS s3_uploads (
	id         text PRIMARY KEY,
	bucket     text NOT NULL REFERENCES s3_buckets(name),
	key        text NOT NULL,
	mime       text NOT NULL,
	meta       text NOT NULL,
	created_at bigint NOT NULL,
	etag       text -- set once completed, so a client that lost the answer can ask again
);
CREATE TABLE IF NOT EXISTS s3_parts (
	upload_id text NOT NULL REFERENCES s3_uploads(id) ON DELETE CASCADE,
	n         bigint NOT NULL,
	size      bigint NOT NULL,
	md5       text NOT NULL,
	PRIMARY KEY (upload_id, n)
);
-- Messages of overwritten and deleted objects, removed from Telegram a while later.
CREATE TABLE IF NOT EXISTS s3_garbage (
	msg_id bigint PRIMARY KEY,
	at     bigint NOT NULL
);
`

// LoadS3Master reads the key all S3 secrets are derived from, making it on first use. It stays
// in data/, out of the database: a copy of the database alone cannot sign requests.
func LoadS3Master(path string) ([]byte, error) {
	b := make([]byte, 32)
	rand.Read(b)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err == nil {
		_, err = f.Write(b)
		return b, errors.Join(err, f.Close())
	}
	if !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	if b, err = os.ReadFile(path); err == nil && len(b) != 32 {
		err = fmt.Errorf("%s: want 32 bytes, found %d", path, len(b))
	}
	return b, err
}

// S3Secret is the secret access key belonging to an access key id.
func S3Secret(master []byte, id string) string {
	m := hmac.New(sha256.New, master)
	m.Write([]byte("s3-secret:" + id))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

var bucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$`)

// AddS3Key makes an access key for a bucket, creating the bucket if it is new.
func AddS3Key(db *sql.DB, bucket string) (id string, err error) {
	if !bucketName.MatchString(bucket) {
		return "", errors.New("bucket name: 3-63 characters, a-z 0-9 and -, starting and ending with a letter or digit")
	}
	if _, err := db.Exec(`INSERT INTO s3_buckets (name, created_at) VALUES ($1, extract(epoch FROM now())::bigint) ON CONFLICT (name) DO NOTHING`, bucket); err != nil {
		return "", err
	}
	id = "TD" + rand.Text()[:18]
	_, err = db.Exec(`INSERT INTO s3_keys (id, bucket, created_at) VALUES ($1, $2, extract(epoch FROM now())::bigint)`, id, bucket)
	return id, err
}
