package export

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestStoragePreflight(t *testing.T) {
	const meta = `{"_id":"s1","size":3,"sha256":"ungWv48Bz+pBQUDeXa4iI7ADYaOWF3qctBD/YfIAFa0=","contentType":"text/plain"}`
	for _, tc := range []struct {
		name  string
		files map[string]string
		valid bool
	}{
		{"export with extension", map[string]string{"_storage/documents.jsonl": meta, "_storage/s1.txt": "abc", "users/documents.jsonl": "{}"}, true},
		{"export without storage", map[string]string{"users/documents.jsonl": "{}"}, false},
		{"missing blob", map[string]string{"_storage/documents.jsonl": meta}, false},
		{"wrong digest same size", map[string]string{"_storage/documents.jsonl": meta, "_storage/s1": "xyz"}, false},
		{"duplicate metadata", map[string]string{"_storage/documents.jsonl": meta + "\n" + meta, "_storage/s1": "abc"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			z, err := zip.OpenReader(writeExport(t, tc.files))
			if err != nil {
				t.Fatal(err)
			}
			defer z.Close()
			files, err := Files(&z.Reader)
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%v, err=%v", tc.valid, err)
			}
			if tc.valid {
				var buf bytes.Buffer
				if len(files) != 1 || files[0].ID != "s1" || files[0].Copy(&buf) != nil || buf.String() != "abc" {
					t.Fatalf("wrong selected file: %v / %q", files, buf.String())
				}
			}
		})
	}
}

func writeExport(t *testing.T, files map[string]string) string {
	t.Helper()

	filename := filepath.Join(t.TempDir(), "snapshot.zip")
	output, err := os.Create(filename)
	if err != nil {
		t.Fatalf("create export: %v", err)
	}

	writer := zip.NewWriter(output)
	for name, contents := range files {
		entry, createErr := writer.Create(name)
		if createErr != nil {
			t.Fatalf("create %s: %v", name, createErr)
		}
		if _, writeErr := entry.Write([]byte(contents)); writeErr != nil {
			t.Fatalf("write %s: %v", name, writeErr)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("close ZIP writer: %v", err)
	}
	if err := output.Close(); err != nil {
		t.Fatalf("close export: %v", err)
	}
	return filename
}
