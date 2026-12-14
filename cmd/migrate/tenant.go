package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
)

type tenantStatus struct {
	Role, Phase, ID          string
	StagedRows, VerifiedRows float64 // Convex encodes even integral counts as JSON floats.
}
type tenantBundle struct {
	Table  string            `json:"table"`
	Rows   []json.RawMessage `json:"rows"`
	Shared json.RawMessage   `json:"shared"`
}

var tenantTable = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*$`)

func tenantMove(source, target, tenant, phase string, apply bool) error {
	if strings.TrimSpace(tenant) == "" || len(tenant) > 128 || (phase != "prepare" && phase != "cutover" && phase != "status") || (phase == "status" && apply) {
		return errors.New("specify a tenant and --phase prepare|cutover|status; status is read-only")
	}
	from, err := deploymentOrigin(source)
	if err != nil {
		return err
	}
	_, named := localTargets[target]
	to := target
	if !named {
		to, err = deploymentOrigin(target)
		if err != nil {
			return err
		}
		u, _ := url.Parse(to)
		if from == to || strings.HasSuffix(strings.TrimSuffix(u.Hostname(), "."), ".convex.cloud") {
			return errors.New("expected a separate self-hosted destination")
		}
	}
	if phase != "status" && !apply {
		fmt.Printf("plan only: %s tenant %q from %s to %s; no connections or changes\n", phase, tenant, from, to)
		return nil
	}
	srcKey, dstKey := os.Getenv("MIGRATE_SOURCE_KEY"), os.Getenv("MIGRATE_TARGET_KEY")
	if srcKey == "" {
		return errors.New("set MIGRATE_SOURCE_KEY")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if named {
		to, dstKey, err = runningTenantTarget(ctx, target)
		if err != nil {
			return err
		}
	}
	if dstKey == "" || from == to || srcKey == dstKey {
		return errors.New("distinct deployments and target credentials are required")
	}
	src, dst := tenantEndpoint{from, srcKey, to, tenant}, tenantEndpoint{to, dstKey, from, tenant}
	var s, d tenantStatus
	if err := src.call(ctx, "status", nil, &s); err != nil {
		return err
	}
	if err := dst.call(ctx, "status", nil, &d); err != nil {
		return err
	}
	fmt.Printf("tenant %q: source=%s destination=%s\n", tenant, s.Phase, d.Phase)
	if s.Role != "source" || d.Role != "target" {
		return errors.New("adapter role mismatch")
	}
	if phase == "status" {
		fmt.Printf("staged rows=%.0f; rows verified at activation=%.0f (not live lag)\n", d.StagedRows, d.VerifiedRows)
		return nil
	}
	if phase == "cutover" && s.Phase == "moved" && d.Phase == "active" && s.ID != "" && s.ID == d.ID {
		fmt.Println("already moved")
		return nil
	}
	id := d.ID
	if phase == "prepare" && s.Phase == "source" && (d.Phase == "standby" || d.Phase == "staged") {
		if id == "" {
			id = rand.Text()
		}
		b, err := src.snapshot(ctx)
		if err != nil {
			return err
		}
		if err := dst.call(ctx, "stage", map[string]any{"id": id, "bundle": b}, nil); err != nil {
			return err
		}
		fmt.Printf("staged %d rows; source remains writer\n", len(b.Rows))
		return nil
	}
	if phase != "cutover" || id == "" || (s.Phase != "source" && s.Phase != "frozen") ||
		(s.Phase == "frozen" && s.ID != id) || (s.Phase == "source" && d.Phase != "staged") ||
		(d.Phase != "staged" && d.Phase != "loading" && d.Phase != "active") {
		return errors.New("incompatible handoff states; prepare first or inspect status")
	}
	operation := map[string]any{"id": id}
	if d.Phase != "active" {
		bin, err := exec.LookPath("convex")
		if err != nil {
			return errors.New("convex CLI required for ID-preserving tenant import")
		}
		if err := src.call(ctx, "freeze", operation, nil); err != nil {
			return err
		}
		fmt.Println("selected tenant frozen; catching up from the fenced source")
		b, err := src.snapshot(ctx)
		if err != nil {
			return err
		}
		var plan struct {
			ImportOwner               bool
			Inserts, Updates, Deletes float64
		}
		if err := dst.call(ctx, "begin", map[string]any{"id": id, "bundle": b}, &plan); err != nil {
			return err
		}
		if plan.ImportOwner {
			fmt.Printf("changes since staging: %.0f inserted, %.0f updated, %.0f deleted\n", plan.Inserts, plan.Updates, plan.Deletes)
			if len(b.Rows) > 0 {
				if err := dst.importRows(ctx, bin, b); err != nil {
					return fmt.Errorf("source remains frozen; inspect loading state: %w", err)
				}
			}
		}
		// Only the transaction that first entered loading can start an import.
		// A retry may verify a completed import; it must not append twice.
		copy, err := dst.snapshot(ctx)
		if err != nil {
			return err
		}
		equal, err := equalTenantBundles(b, copy)
		if err != nil || !equal {
			return errors.New("destination content mismatch: source frozen, target not enabled; inspect loading state")
		}
		if err := dst.call(ctx, "activate", operation, nil); err != nil {
			return fmt.Errorf("target not confirmed active; do not unfreeze source: %w", err)
		}
		fmt.Printf("verified %d final rows; target enabled\n", len(b.Rows))
	}
	if err := src.call(ctx, "publish", operation, nil); err != nil {
		return fmt.Errorf("source remains fenced; rerun cutover to publish: %w", err)
	}
	fmt.Println("moved: target owns this tenant; source bootstrap points to target")
	return nil
}

func (e tenantEndpoint) snapshot(ctx context.Context) (tenantBundle, error) {
	var b tenantBundle
	err := e.call(ctx, "snapshot", nil, &b)
	if err != nil {
		return b, err
	}
	if !tenantTable.MatchString(b.Table) || b.Rows == nil || len(b.Rows) > 100 || len(b.Shared) == 0 {
		return b, errors.New("invalid or oversized tenant snapshot")
	}
	seen := map[string]bool{}
	for _, row := range b.Rows {
		var r struct {
			ID      string   `json:"_id"`
			Tenant  string   `json:"tenantId"`
			Created *float64 `json:"_creationTime"`
		}
		if json.Unmarshal(row, &r) != nil || r.ID == "" || r.Created == nil || r.Tenant != e.tenant || seen[r.ID] {
			return b, errors.New("snapshot contains invalid, duplicate or cross-tenant row")
		}
		seen[r.ID] = true
	}
	return b, nil
}

func equalTenantBundles(a, b tenantBundle) (bool, error) {
	// Compare all fields (including IDs and timestamps), not just row counts.
	// Preserve JSON numbers exactly; maps need not have the same key order.
	decode := func(b tenantBundle) (any, error) {
		raw, err := json.Marshal(b)
		if err != nil {
			return nil, err
		}
		d := json.NewDecoder(bytes.NewReader(raw))
		d.UseNumber()
		var v any
		err = d.Decode(&v)
		return v, err
	}
	left, err := decode(a)
	if err != nil {
		return false, err
	}
	right, err := decode(b)
	return reflect.DeepEqual(left, right), err
}

func (e tenantEndpoint) importRows(ctx context.Context, bin string, b tenantBundle) error {
	bin, err := filepath.Abs(bin)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "migrate-tenant-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	data, err := json.Marshal(b.Rows)
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "rows.json"), data, 0600); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"dependencies":{"convex":"*"}}`), 0600); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, bin, "import", "--append", "--table", b.Table, "rows.json")
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "CI=1", "CONVEX_SELF_HOSTED_URL=" + e.origin, "CONVEX_SELF_HOSTED_ADMIN_KEY=" + e.key}
	return cmd.Run() // Never log tenant documents or raw import diagnostics.
}
