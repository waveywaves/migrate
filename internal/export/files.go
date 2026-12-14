// Package export reads only the root component's file storage in a Convex ZIP.
package export

import (
	"archive/zip"
	"bufio"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"
)

const maxSize = 64 << 20 // Small-snapshot MVP: single-part S3 uploads.

type File struct {
	ID          string `json:"_id"`
	Size        *int64 `json:"size"`
	SHA256      string `json:"sha256"`
	ContentType string `json:"contentType"`
	blob        *zip.File
}

var filename = regexp.MustCompile(`^([A-Za-z0-9_-]+)(?:\.[A-Za-z0-9]+)?$`)

func Files(z *zip.Reader) ([]File, error) {
	var manifest *zip.File
	blobs := map[string]*zip.File{}
	for _, f := range z.File {
		name, ok := strings.CutPrefix(f.Name, "_storage/")
		if !ok || f.FileInfo().IsDir() {
			continue
		}
		if name == "documents.jsonl" {
			if manifest != nil {
				return nil, fmt.Errorf("duplicate storage manifest")
			}
			manifest = f
			continue
		}
		m := filename.FindStringSubmatch(name)
		if m == nil || blobs[m[1]] != nil {
			return nil, fmt.Errorf("unexpected or duplicate storage entry %q", name)
		}
		blobs[m[1]] = f
	}
	if manifest == nil {
		return nil, fmt.Errorf("missing _storage/documents.jsonl; export with --include-file-storage")
	}
	r, err := manifest.Open()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	var files []File
	scan := bufio.NewScanner(r)
	for scan.Scan() {
		var f File
		if err := json.Unmarshal(scan.Bytes(), &f); err != nil {
			return nil, fmt.Errorf("storage manifest row %d: %w", len(files)+1, err)
		}
		f.blob = blobs[f.ID]
		if f.blob == nil || f.Size == nil || *f.Size < 0 || *f.Size > maxSize || f.blob.UncompressedSize64 != uint64(*f.Size) {
			return nil, fmt.Errorf("%q: missing/duplicate file, invalid size, or file exceeds 64 MiB", f.ID)
		}
		if err := f.Copy(io.Discard); err != nil {
			return nil, err
		}
		delete(blobs, f.ID)
		files = append(files, f)
	}
	if err := scan.Err(); err != nil {
		return nil, err
	}
	if len(blobs) != 0 || len(files) == 0 {
		return nil, fmt.Errorf("storage selection is empty or contains unlisted blobs")
	}
	return files, nil
}

func (f File) Copy(w io.Writer) error {
	r, err := f.blob.Open()
	if err != nil {
		return err
	}
	defer r.Close()
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(w, h), io.LimitReader(r, *f.Size+1))
	if err != nil {
		return fmt.Errorf("%s: %w", f.ID, err)
	}
	if n != *f.Size || base64.StdEncoding.EncodeToString(h.Sum(nil)) != f.SHA256 {
		return fmt.Errorf("%s: source checksum/size mismatch", f.ID)
	}
	return nil
}
