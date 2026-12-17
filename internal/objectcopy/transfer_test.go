package objectcopy

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"google.golang.org/api/option"
	gcs "google.golang.org/api/storage/v1"
)

const docKey = "visa/receipt +#?.pdf"

func TestChunkedTransferChecksStoredGzipBytes(t *testing.T) {
	var compressed bytes.Buffer
	writer, err := gzip.NewWriterLevel(&compressed, gzip.NoCompression)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.CopyN(writer, rand.Reader, 8<<20); err != nil {
		t.Fatal(err)
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	body := compressed.Bytes()
	var stored bytes.Buffer
	var meta gcs.Object
	var mu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/source/doc.gz":
			w.Header().Set("Content-Length", fmt.Sprint(len(body)))
			w.Header().Set("Content-Encoding", "gzip")
			w.Header().Set("ETag", `"etag"`)
			w.Write(body)
		case "/storage/v1/b/target/o/doc.gz":
			switch {
			case stored.Len() == 0:
				w.WriteHeader(404)
			case r.URL.Query().Get("alt") == "media":
				w.Header().Set("Content-Encoding", "gzip")
				w.Write(stored.Bytes())
			default:
				json.NewEncoder(w).Encode(meta)
			}
		case "/upload/storage/v1/b/target/o":
			if r.URL.Query().Get("uploadType") != "resumable" || r.URL.Query().Get("ifGenerationMatch") != "0" ||
				json.NewDecoder(r.Body).Decode(&meta) != nil || meta.ContentEncoding != "gzip" {
				t.Error("expected create-only resumable gzip upload")
			}
			w.Header().Set("Location", "http://"+r.Host+"/session")
		case "/session":
			if _, err := io.Copy(&stored, r.Body); err != nil {
				t.Error(err)
			}
			if stored.Len() == 8<<20 {
				w.Header().Set("X-Http-Status-Code-Override", "308")
				return
			}
			if !bytes.Equal(stored.Bytes(), body) {
				t.Error("chunked object differs from compressed source")
			}
			meta.Generation, meta.Metageneration, meta.Size = 1, 1, uint64(len(body))
			json.NewEncoder(w).Encode(meta)
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(400)
		}
	}))
	defer server.Close()
	m := fixtureMigration(t, server, Config{Source: "source", Bucket: "target", Apply: true})
	if err := m.one(t.Context(), object{key: "doc.gz", etag: `"etag"`, size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
}

// Exercise both SDKs over loopback, including request methods, key escaping,
// pagination, conditional headers and the GCS multipart wire format.
func TestCopyResumeAndVerify(t *testing.T) {
	data := map[string]string{docKey: "synthetic", "visa/empty": ""}
	var mu sync.Mutex
	var bucket gcs.Bucket
	meta := map[string]gcs.Object{}
	blobs := map[string]string{}
	creates, uploads := 0, 0
	failAfterWrite := true
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		path, q := r.URL.Path, r.URL.Query()
		switch {
		case strings.HasPrefix(path, "/source"):
			if r.Method != "GET" || !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
				t.Error("expected only signed R2 reads")
				w.WriteHeader(403)
				return
			}
			if q.Get("list-type") == "2" {
				w.Header().Set("Content-Type", "application/xml")
				if q.Get("continuation-token") == "" {
					fmt.Fprintf(w, `<ListBucketResult><IsTruncated>true</IsTruncated><NextContinuationToken>page2</NextContinuationToken><Contents><Key>%s</Key><Size>9</Size><ETag>"v1"</ETag></Contents></ListBucketResult>`, docKey)
				} else {
					fmt.Fprint(w, `<ListBucketResult><IsTruncated>false</IsTruncated><Contents><Key>visa/empty</Key><Size>0</Size><ETag>"v1"</ETag></Contents></ListBucketResult>`)
				}
				return
			}
			key := strings.TrimPrefix(path, "/source/")
			if _, ok := data[key]; !ok || r.Header.Get("If-Match") != `"v1"` {
				t.Error("R2 key changed or read lacked If-Match")
				w.WriteHeader(412)
				return
			}
			w.Header().Set("ETag", `"v1"`)
			w.Header().Set("Content-Type", "application/pdf")
			w.Header().Set("X-Amz-Meta-Version", "v1")
			w.Header().Set("Content-Length", fmt.Sprint(len(data[key])))
			io.WriteString(w, data[key])
		case path == "/storage/v1/b" && r.Method == "POST":
			creates++
			if json.NewDecoder(r.Body).Decode(&bucket) != nil || q.Get("project") != "example-project" {
				t.Error("wrong bucket creation request")
			}
			bucket.ProjectNumber = 123
			json.NewEncoder(w).Encode(bucket)
		case path == "/storage/v1/b/target" && r.Method == "GET":
			if bucket.Name == "" {
				w.WriteHeader(404)
				return
			}
			json.NewEncoder(w).Encode(bucket)
		case path == "/storage/v1/b/target/o" && r.Method == "GET":
			var items []gcs.Object
			for _, obj := range meta {
				items = append(items, obj)
			}
			json.NewEncoder(w).Encode(map[string]any{"items": items})
		case path == "/upload/storage/v1/b/target/o" && r.Method == "POST":
			uploads++
			if q.Get("ifGenerationMatch") != "0" || q.Get("uploadType") != "multipart" {
				t.Error("missing create-only condition")
			}
			_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if err != nil {
				t.Error(err)
				return
			}
			mr := multipart.NewReader(r.Body, params["boundary"])
			part, err := mr.NextPart()
			var obj gcs.Object
			if err != nil || json.NewDecoder(part).Decode(&obj) != nil {
				t.Error("missing upload metadata")
				return
			}
			part, err = mr.NextPart()
			if err != nil {
				t.Error(err)
				return
			}
			body, err := io.ReadAll(part)
			crc := crc32.Checksum(body, crc32.MakeTable(crc32.Castagnoli))
			if err != nil || string(body) != data[obj.Name] || obj.Metadata["version"] != "v1" ||
				obj.ContentType != "application/pdf" || obj.Crc32c != base64.StdEncoding.EncodeToString(binary.BigEndian.AppendUint32(nil, crc)) {
				t.Error("unexpected multipart payload, metadata or checksum")
			}
			if _, ok := meta[obj.Name]; ok {
				t.Error("attempted a second upload to an existing key")
			}
			obj.Size, obj.Generation, obj.Metageneration = uint64(len(body)), 17, 2
			meta[obj.Name], blobs[obj.Name] = obj, string(body)
			if failAfterWrite {
				failAfterWrite = false
				http.Error(w, "sensitive-response-do-not-print", 500)
				return
			}
			json.NewEncoder(w).Encode(obj)
		case strings.HasPrefix(path, "/storage/v1/b/target/o/") && r.Method == "GET":
			key := strings.TrimPrefix(path, "/storage/v1/b/target/o/")
			obj, ok := meta[key]
			if !ok {
				w.WriteHeader(404)
				return
			}
			if q.Get("alt") == "media" {
				if q.Get("ifGenerationMatch") != "17" || q.Get("ifMetagenerationMatch") != "2" {
					t.Error("unpinned GCS verification")
				}
				io.WriteString(w, blobs[key])
				return
			}
			json.NewEncoder(w).Encode(obj)
		default:
			t.Errorf("unexpected operation %s %s", r.Method, path)
			w.WriteHeader(400)
		}
	}))
	defer server.Close()
	cfg := Config{Source: "source", Bucket: "target", Project: "example-project", Region: "us-central1", Stage: "test", Workers: 1}
	run := func(wantErr string) {
		t.Helper()
		m := fixtureMigration(t, server, cfg)
		err := m.run(t.Context())
		if (err == nil) != (wantErr == "") || (err != nil && (!strings.Contains(err.Error(), wantErr) ||
			strings.Contains(err.Error(), docKey) || strings.Contains(err.Error(), "sensitive-response"))) {
			t.Fatalf("expected %q; got %v", wantErr, err)
		}
	}
	run("")
	if creates != 0 || uploads != 0 {
		t.Fatal("dry run wrote to GCS")
	}
	cfg.Verify = true
	run("404")
	cfg.Verify, cfg.Apply = false, true
	run("500")
	cfg.Workers = 2
	run("")
	run("")
	cfg.Apply, cfg.Verify = false, true
	run("")
	if creates != 1 || uploads != 2 || !bucket.Versioning.Enabled || blobs[docKey] != data[docKey] {
		t.Fatal("resumption or bucket creation was not idempotent")
	}
	blobs[docKey] = "different"
	run("SHA-256")
	blobs[docKey] = data[docKey]
	meta[docKey].Metadata["version"] = "different"
	run("metadata mismatch")
	meta[docKey].Metadata["version"] = "v1"
	bucket.ProjectNumber = 456
	run("refusing GCS bucket")
	bucket.ProjectNumber = 123
	bucket.IamConfiguration.PublicAccessPrevention = "inherited"
	run("refusing GCS bucket")
	bucket.IamConfiguration.PublicAccessPrevention = "enforced"
	delete(meta, docKey)
	run("inventory differs")
	cfg.Apply, cfg.Verify = true, false
	cfg.Manifest = filepath.Join(t.TempDir(), "refs.jsonl")
	ref := func(key string, payload string) {
		b, err := json.Marshal(map[string]any{"key": key, "size": 9, "sha256": fmt.Sprintf("%x", sha256.Sum256([]byte(payload)))})
		if err != nil || os.WriteFile(cfg.Manifest, bytes.Repeat(append(b, '\n'), 2), 0600) != nil {
			t.Fatal("cannot prepare reference fixture")
		}
	}
	ref("absent", "synthetic")
	run("missing 1 referenced")
	ref(docKey, "different")
	run("referenced SHA-256")
	if uploads != 2 {
		t.Fatal("verify, unsafe bucket or invalid reference caused a write")
	}
	ref(docKey, "synthetic")
	run("")
	if uploads != 3 {
		t.Fatal("exact references did not deduplicate")
	}
}

func fixtureMigration(t *testing.T, server *httptest.Server, cfg Config) *migration {
	t.Helper()
	t.Setenv("R2_ACCOUNT_ID", strings.Repeat("a", 32))
	t.Setenv("R2_ACCESS_KEY_ID", "fixture")
	t.Setenv("R2_SECRET_ACCESS_KEY", "synthetic")
	r2, err := r2Client()
	if err != nil {
		t.Fatal(err)
	}
	opts := r2.Options()
	opts.BaseEndpoint = aws.String(server.URL)
	client := &http.Client{Transport: rawMedia{server.Client().Transport}}
	target, err := gcs.NewService(t.Context(), option.WithEndpoint(server.URL+"/storage/v1/"), option.WithHTTPClient(client))
	if err != nil {
		t.Fatal(err)
	}
	return &migration{Config: cfg, r2: s3.New(opts), gcs: target, owner: 123}
}
