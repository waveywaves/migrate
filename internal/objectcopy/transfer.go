package objectcopy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"hash/crc32"
	"io"
	"maps"
	"net/http"
	"os"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"google.golang.org/api/googleapi"
	gcs "google.golang.org/api/storage/v1"
)

// The generated Google client reserves Accept-Encoding for its transport.
// Explicit gzip on media requests prevents both GCS decompressive transcoding
// and Go's automatic decompression. JSON responses keep normal compression.
type rawMedia struct{ http.RoundTripper }

func (t rawMedia) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodGet && req.URL.Query().Get("alt") == "media" {
		req = req.Clone(req.Context())
		req.Header.Set("Accept-Encoding", "gzip")
	}
	return t.RoundTripper.RoundTrip(req)
}

func (m *migration) one(ctx context.Context, o object) error {
	dst, err := m.gcs.Objects.Get(m.Bucket, o.key).Context(ctx).Do()
	missing := hasCode(err, http.StatusNotFound)
	if err != nil && !(m.Apply && missing) {
		return failure("read GCS metadata", err)
	}

	// Only missing objects need scratch space. Hash before publishing so even
	// a bad manifest or truncated R2 response cannot poison a destination key.
	var scratch *os.File
	if missing {
		scratch, err = os.CreateTemp("", "m2sh-object-*")
		if err != nil {
			return errors.New("cannot create private object scratch file")
		}
		defer scratch.Close()
		if err := os.Remove(scratch.Name()); err != nil {
			return errors.New("object scratch filesystem must support unlinking open files")
		}
	}
	src, err := m.r2.GetObject(ctx, &s3.GetObjectInput{Bucket: &m.Source, Key: &o.key, IfMatch: &o.etag})
	if err != nil {
		return failure("read pinned R2 object", err)
	}
	defer src.Body.Close()
	if src.ContentLength == nil || *src.ContentLength != o.size || aws.ToString(src.ETag) != o.etag {
		return errors.New("R2 size or ETag changed after inventory")
	}
	sum := sha256.New()
	crc := crc32.New(crc32.MakeTable(crc32.Castagnoli))
	w := io.MultiWriter(sum, crc)
	if missing {
		w = io.MultiWriter(w, scratch)
	}
	if n, err := io.Copy(w, io.LimitReader(src.Body, o.size+1)); err != nil || n != o.size {
		return errors.New("incomplete R2 read or scratch space exhausted")
	}
	if o.sha != "" && o.sha != hex.EncodeToString(sum.Sum(nil)) {
		return errors.New("R2 content differs from the referenced SHA-256")
	}
	want := &gcs.Object{
		Name:               o.key,
		ContentType:        aws.ToString(src.ContentType),
		ContentEncoding:    aws.ToString(src.ContentEncoding),
		ContentLanguage:    aws.ToString(src.ContentLanguage),
		ContentDisposition: aws.ToString(src.ContentDisposition),
		CacheControl:       aws.ToString(src.CacheControl),
		Metadata:           src.Metadata,
		Crc32c:             base64.StdEncoding.EncodeToString(crc.Sum(nil)),
	}
	if want.ContentType == "" {
		want.ContentType = "application/octet-stream"
	}
	if missing {
		if _, err := scratch.Seek(0, io.SeekStart); err != nil {
			return errors.New("rewind scratch object")
		}
		_, err := m.gcs.Objects.Insert(m.Bucket, want).IfGenerationMatch(0).
			Context(ctx).Media(scratch, googleapi.ChunkSize(8<<20)).Do()
		switch {
		case err == nil:
			m.copied.Add(1)
		case !hasCode(err, http.StatusPreconditionFailed):
			return failure("create GCS object", err)
		}
		// Also verify another worker's result if it won a create race.
		dst, err = m.gcs.Objects.Get(m.Bucket, o.key).Context(ctx).Do()
		if err != nil {
			return failure("read back GCS metadata", err)
		}
	}
	if dst.Name != want.Name || dst.Size != uint64(o.size) || dst.Generation <= 0 || dst.Metageneration <= 0 ||
		dst.ContentType != want.ContentType || dst.ContentEncoding != want.ContentEncoding ||
		dst.ContentDisposition != want.ContentDisposition || dst.ContentLanguage != want.ContentLanguage ||
		(want.CacheControl != "" && dst.CacheControl != want.CacheControl) || !maps.Equal(dst.Metadata, want.Metadata) {
		return errors.New("GCS size or metadata mismatch; no overwrite attempted")
	}
	get := m.gcs.Objects.Get(m.Bucket, o.key).IfGenerationMatch(dst.Generation).
		IfMetagenerationMatch(dst.Metageneration).Context(ctx)
	body, err := get.Download()
	if err != nil {
		return failure("download pinned GCS object", err)
	}
	defer body.Body.Close()
	got := sha256.New()
	n, err := io.Copy(got, io.LimitReader(body.Body, o.size+1))
	if err != nil || n != o.size || !bytes.Equal(got.Sum(nil), sum.Sum(nil)) {
		return errors.New("GCS content failed SHA-256 or size verification; no overwrite attempted")
	}
	return nil
}
