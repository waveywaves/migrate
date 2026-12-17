package objectcopy

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"google.golang.org/api/cloudresourcemanager/v3"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	gcs "google.golang.org/api/storage/v1"
	gtransport "google.golang.org/api/transport/http"
)

type migration struct {
	Config
	r2      *s3.Client
	gcs     *gcs.Service
	owner   uint64
	copied  atomic.Int64
	checked atomic.Int64
}

// Provider errors can include signed upload URLs, credentials or document paths.
func failure(operation string, err error) error {
	var google *googleapi.Error
	var aws interface{ HTTPStatusCode() int }
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("%s interrupted", operation)
	case errors.As(err, &google):
		return fmt.Errorf("%s failed (HTTP %d)", operation, google.Code)
	case errors.As(err, &aws):
		return fmt.Errorf("%s failed (HTTP %d)", operation, aws.HTTPStatusCode())
	default:
		return fmt.Errorf("%s failed; check credentials, permissions and connectivity", operation)
	}
}

func Run(ctx context.Context, c Config) error {
	r2, err := r2Client()
	if err != nil {
		return err
	}
	setup, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	projects, err := cloudresourcemanager.NewService(setup)
	if err != nil {
		return failure("Google Application Default Credentials", err)
	}
	project, err := projects.Projects.Get("projects/" + c.Project).Context(setup).Do()
	if err != nil {
		return failure("resolve destination project", err)
	}
	owner, err := strconv.ParseUint(strings.TrimPrefix(project.Name, "projects/"), 10, 64)
	if err != nil || owner == 0 || project.ProjectId != c.Project || project.State != "ACTIVE" {
		return errors.New("Google returned an unexpected or inactive project")
	}
	client, _, err := gtransport.NewClient(ctx, option.WithScopes(gcs.CloudPlatformScope))
	if err != nil {
		return failure("authorize Cloud Storage", err)
	}
	client.Transport = rawMedia{client.Transport}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	target, err := gcs.NewService(ctx, option.WithHTTPClient(client))
	if err != nil {
		return failure("initialize Cloud Storage", err)
	}
	m := migration{Config: c, r2: r2, gcs: target, owner: owner}
	return m.run(ctx)
}

func hasCode(err error, code int) bool {
	var e *googleapi.Error
	return errors.As(err, &e) && e.Code == code
}

func (m *migration) bucket(ctx context.Context) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	b, err := m.gcs.Buckets.Get(m.Bucket).Context(ctx).Do()
	if hasCode(err, http.StatusNotFound) && !m.Verify {
		if !m.Apply {
			return false, nil
		}
		b, err = m.gcs.Buckets.Insert(m.Project, &gcs.Bucket{
			Name: m.Bucket, Location: m.Region,
			Labels:     map[string]string{"m2sh-stage": m.Stage},
			Versioning: &gcs.BucketVersioning{Enabled: true},
			IamConfiguration: &gcs.BucketIamConfiguration{
				PublicAccessPrevention:   "enforced",
				UniformBucketLevelAccess: &gcs.BucketIamConfigurationUniformBucketLevelAccess{Enabled: true},
			},
		}).Context(ctx).Do()
	}
	if err != nil {
		return false, failure("inspect or create GCS bucket", err)
	}
	iam := b.IamConfiguration
	if b.Name != m.Bucket || b.ProjectNumber != m.owner || !strings.EqualFold(b.Location, m.Region) ||
		b.Labels["m2sh-stage"] != m.Stage || iam == nil || iam.PublicAccessPrevention != "enforced" ||
		iam.UniformBucketLevelAccess == nil || !iam.UniformBucketLevelAccess.Enabled {
		return false, errors.New("refusing GCS bucket: check owner, region, m2sh-stage label, enforced public access prevention and uniform bucket-level access")
	}
	return true, nil
}

func (m *migration) run(ctx context.Context) error {
	if m.Verify && m.Apply || m.Workers < 1 || m.Workers > 16 {
		return errors.New("invalid transfer mode or worker count")
	}
	objects, err := m.inventory(ctx)
	if err != nil {
		return err
	}
	var size int64
	for _, o := range objects {
		size += o.size
	}
	fmt.Printf("stage=%s project=%s region=%s R2=%s GCS=%s objects=%d bytes=%d\n",
		m.Stage, m.Project, m.Region, m.Source, m.Bucket, len(objects), size)
	exists, err := m.bucket(ctx)
	if err != nil {
		return err
	}
	if exists && m.Manifest == "" {
		if err := m.compareScope(ctx, objects); err != nil {
			return err
		}
	}
	if !m.Apply && !m.Verify {
		fmt.Printf("plan only: create private bucket=%t; no writes or content checks\n", !exists)
		return nil
	}
	defer func() {
		fmt.Printf("copied=%d verified=%d/%d\n", m.copied.Load(), m.checked.Load(), len(objects))
	}()
	if err := m.transfer(ctx, objects); err != nil {
		return err
	}
	// A new/deleted key during transfer must not produce a clean rehearsal.
	again, err := m.inventory(ctx)
	if err != nil {
		return err
	}
	if !slices.Equal(objects, again) {
		return errors.New("R2 selection changed during transfer; rerun against a stable source")
	}
	fmt.Println("PASS: selected keys, sizes, SHA-256 and object metadata match; application routing unchanged")
	return nil
}

// Detect keys deleted from R2 since a previous run. A reference manifest,
// unlike a prefix, deliberately describes a subset of a bucket.
func (m *migration) compareScope(ctx context.Context, objects []object) error {
	expected := make(map[string]int64, len(objects))
	for _, o := range objects {
		expected[o.key] = o.size
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	var extra, different int
	err := m.gcs.Objects.List(m.Bucket).Prefix(m.Prefix).Fields("nextPageToken,items(name,size)").
		Pages(ctx, func(page *gcs.Objects) error {
			for _, o := range page.Items {
				size, found := expected[o.Name]
				if !found {
					extra++
				} else if uint64(size) != o.Size {
					different++
				}
				delete(expected, o.Name)
			}
			return nil
		})
	if err != nil {
		return failure("list GCS objects", err)
	}
	fmt.Printf("inventory: missing=%d extra=%d size_conflicts=%d\n", len(expected), extra, different)
	if extra > 0 || different > 0 || (m.Verify && len(expected) > 0) {
		return errors.New("GCS inventory differs; no objects deleted or replaced")
	}
	return nil
}

func (m *migration) transfer(ctx context.Context, objects []object) error {
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	var next atomic.Uint64
	var workers sync.WaitGroup
	for range min(m.Workers, len(objects)) {
		workers.Go(func() {
			for ctx.Err() == nil {
				i := next.Add(1) - 1
				if i >= uint64(len(objects)) {
					return
				}
				o := objects[i]
				call, cancel := context.WithTimeout(ctx, time.Hour)
				err := m.one(call, o)
				cancel()
				if err != nil {
					stop(fmt.Errorf("object %d (key hash %.12x): %w", i+1, sha256.Sum256([]byte(o.key)), err))
					return
				}
				if n := m.checked.Add(1); n%100 == 0 {
					fmt.Printf("verified %d/%d\n", n, len(objects))
				}
			}
		})
	}
	workers.Wait()
	return context.Cause(ctx)
}
