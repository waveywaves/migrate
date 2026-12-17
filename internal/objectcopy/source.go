// Package objectcopy copies a selected R2 inventory into an isolated GCS bucket.
package objectcopy

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

type Config struct {
	Stage, Project, Region string
	Source, Bucket         string
	Prefix, Manifest       string
	Workers                int
	Apply, Verify          bool
}

type object struct {
	key, etag, sha string
	size           int64
}

func r2Client() (*s3.Client, error) {
	account := os.Getenv("R2_ACCOUNT_ID")
	id, secret := os.Getenv("R2_ACCESS_KEY_ID"), os.Getenv("R2_SECRET_ACCESS_KEY")
	if !regexp.MustCompile(`^[a-f0-9]{32}$`).MatchString(account) || id == "" || secret == "" {
		return nil, errors.New("set R2_ACCOUNT_ID, R2_ACCESS_KEY_ID and R2_SECRET_ACCESS_KEY for read-only R2 access")
	}
	// Do not fall back to a developer's ambient AWS keys, profile or S3 endpoint.
	return s3.New(s3.Options{
		Region: "auto", UsePathStyle: true,
		BaseEndpoint: aws.String("https://" + account + ".r2.cloudflarestorage.com"),
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: id, SecretAccessKey: secret}, nil
		}),
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
		HTTPClient: &http.Client{Transport: &http.Transport{
			DisableCompression: true, ResponseHeaderTimeout: time.Minute,
		}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}), nil
}

func validKey(k string) bool {
	return k != "" && len(k) <= 1024 && utf8.ValidString(k) && !strings.ContainsAny(k, "\r\n\x00") &&
		k != "." && k != ".." && !strings.HasPrefix(k, ".well-known/acme-challenge/")
}

func references(path string) (map[string]object, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("cannot open reference manifest")
	}
	defer f.Close()
	refs := make(map[string]object)
	s := bufio.NewScanner(f)
	for row := 1; s.Scan(); row++ {
		var ref struct {
			Key, SHA256 string
			Size        *int64
		}
		if !utf8.Valid(s.Bytes()) || json.Unmarshal(s.Bytes(), &ref) != nil || !validKey(ref.Key) || ref.Size == nil || *ref.Size < 0 {
			return nil, fmt.Errorf("invalid reference at line %d: expected key, size and sha256", row)
		}
		sum, err := hex.DecodeString(ref.SHA256)
		if err != nil || len(sum) != 32 {
			return nil, fmt.Errorf("invalid SHA-256 hex at line %d", row)
		}
		o := object{key: ref.Key, size: *ref.Size, sha: strings.ToLower(ref.SHA256)}
		if prev, ok := refs[o.key]; ok && prev != o {
			return nil, fmt.Errorf("conflicting references at line %d", row)
		}
		refs[o.key] = o
	}
	if s.Err() != nil || len(refs) == 0 {
		return nil, errors.New("empty or unreadable reference manifest")
	}
	return refs, nil
}

func (m *migration) inventory(ctx context.Context) ([]object, error) {
	var refs map[string]object
	if m.Manifest != "" {
		var err error
		refs, err = references(m.Manifest)
		if err != nil {
			return nil, err
		}
	}
	var objects []object
	q := &s3.ListObjectsV2Input{Bucket: &m.Source, Prefix: &m.Prefix}
	tokens := map[string]bool{}
	seen := map[string]bool{}
	for {
		call, cancel := context.WithTimeout(ctx, 2*time.Minute)
		page, err := m.r2.ListObjectsV2(call, q)
		cancel()
		if err != nil {
			return nil, failure("list R2 objects", err)
		}
		for _, item := range page.Contents {
			key := aws.ToString(item.Key)
			ref, selected := refs[key]
			if refs != nil && !selected {
				continue
			}
			if !validKey(key) || seen[key] || !strings.HasPrefix(key, m.Prefix) || item.Size == nil ||
				*item.Size < 0 || aws.ToString(item.ETag) == "" || (selected && ref.size != *item.Size) {
				return nil, errors.New("invalid, duplicated or size-mismatched R2 inventory entry")
			}
			seen[key] = true
			objects = append(objects, object{key, *item.ETag, ref.sha, *item.Size})
		}
		if page.IsTruncated == nil {
			return nil, errors.New("incomplete R2 listing response")
		}
		if !*page.IsTruncated {
			break
		}
		next := aws.ToString(page.NextContinuationToken)
		if next == "" || tokens[next] {
			return nil, errors.New("invalid R2 continuation token")
		}
		tokens[next] = true
		q.ContinuationToken = page.NextContinuationToken
	}
	if refs != nil && len(objects) != len(refs) {
		return nil, fmt.Errorf("missing %d referenced R2 objects", len(refs)-len(objects))
	}
	if len(objects) == 0 {
		return nil, errors.New("empty R2 selection; refusing to report success")
	}
	return objects, nil
}
