package main

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Opt in: runs real Convex, Postgres, and the app-local CLI on a local Docker
// daemon. No cloud profile, ambient deploy key or existing volume is used.
func TestStageBackendReplacement(t *testing.T) {
	if os.Getenv("M2SH_RUNTIME_TEST") != "1" {
		t.Skip("set M2SH_RUNTIME_TEST=1 to run the Docker rehearsal")
	}
	app := t.TempDir()
	run := func(env []string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), args[0], args[1:]...)
		cmd.Env, cmd.Dir = env, app
		b, err := cmd.Output()
		if err != nil {
			if e, ok := err.(*exec.ExitError); ok {
				t.Fatalf("%s: %v: %s", args[0], err, e.Stderr)
			}
			t.Fatal(err)
		}
		return strings.TrimSpace(string(b))
	}
	if os.Getenv("DOCKER_HOST") != "" || !strings.HasPrefix(run(nil, "docker", "context", "inspect", "--format", "{{.Endpoints.docker.Host}}"), "unix://") {
		t.Fatal("requires a local Unix-socket Docker context")
	}
	src := "../../examples/stage"
	if err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "node_modules" || d.Name() == "_generated" {
				return filepath.SkipDir
			}
			return os.MkdirAll(filepath.Join(app, rel), 0700)
		}
		if strings.HasPrefix(d.Name(), ".env") || strings.HasPrefix(d.Name(), "m2sh.") {
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(app, rel), b, 0600)
	}); err != nil {
		t.Fatal(err)
	}
	run(nil, "npm", "install", "--ignore-scripts", "--no-package-lock", "--no-audit", "--no-fund")
	run(nil, "git", "init", "-q")
	run(nil, "git", "add", ".")
	run(nil, "git", "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "synthetic app")
	// A common operator mistake: the working copy still points at Cloud.
	if err := os.WriteFile(filepath.Join(app, ".env.local"), []byte("CONVEX_DEPLOYMENT=invalid-cloud-target\n"), 0600); err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("m2sh-proof-%d", time.Now().UnixNano())
	cleanup := func(args ...string) {
		t.Helper()
		t.Cleanup(func() {
			if out, err := exec.Command("docker", args...).CombinedOutput(); err != nil {
				t.Errorf("fixture cleanup: %v: %s", err, out)
			}
		})
	}
	run(nil, "docker", "network", "create", name)
	cleanup("network", "rm", name)
	run(nil, "docker", "volume", "create", name)
	cleanup("volume", "rm", name)
	pg := run(nil, "docker", "run", "-d", "--network", name, "--network-alias", "pg", "-e", "POSTGRES_DB=convex_self_hosted",
		"-e", "POSTGRES_PASSWORD=synthetic", "postgres@sha256:a902560563d3a5661228585f53474c5065e7f273b21ffd77e555a8b5682c5690")
	cleanup("rm", "-fv", pg)
	port := func() string {
		t.Helper()
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer l.Close()
		return l.Addr().String()
	}
	cloudHost, siteHost := port(), port()
	url, site := "http://"+cloudHost, "http://"+siteHost
	start := func() string {
		return run(nil, "docker", "run", "-d", "--network", name, "--restart=on-failure:10", "-v", name+":/convex/data",
			"-p", cloudHost+":3210", "-p", siteHost+":3211", "-e", "CONVEX_CLOUD_ORIGIN="+url, "-e", "CONVEX_SITE_ORIGIN="+site,
			"-e", "DISABLE_BEACON=1", "-e", "POSTGRES_URL=postgresql://postgres:synthetic@pg:5432", "-e", "DO_NOT_REQUIRE_SSL=1",
			"ghcr.io/convex/convex-backend@sha256:2b4141b902e6557e4f238f0dd40d2cd5ab77f5094995d4d0339570a186549bf4")
	}
	backend := start()
	t.Cleanup(func() {
		if backend != "" {
			if err := exec.Command("docker", "rm", "-fv", backend).Run(); err != nil {
				t.Error(err)
			}
		}
	})
	ready := func() {
		for i := 0; i < 90; i++ {
			if stageHealth(t.Context(), url) == nil {
				return
			}
			time.Sleep(time.Second)
		}
		t.Fatal("backend not ready")
	}
	ready()
	key := run(nil, "docker", "exec", backend, "./generate_admin_key.sh")
	if _, err := stageDeploy(t.Context(), app, url, key); err != nil {
		t.Fatal(err)
	}
	env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + app, "CI=1", "CONVEX_SELF_HOSTED_URL=" + url,
		"M2SH_SITE_URL=" + site, "CONVEX_SELF_HOSTED_ADMIN_KEY=" + key}
	// The operator probe uses normal Convex CLI targeting. Remove only the
	// deliberately conflicting fixture file after testing stageDeploy isolation.
	if err := os.Remove(filepath.Join(app, ".env.local")); err != nil {
		t.Fatal(err)
	}
	var ids struct{ ID, File string }
	if err := json.Unmarshal([]byte(run(env, "node", "verify.mjs")), &ids); err != nil || ids.ID == "" || ids.File == "" {
		t.Fatalf("missing probe IDs: %v", err)
	}
	run(nil, "docker", "rm", "-fv", backend)
	backend = ""
	backend = start()
	ready()
	run(env, "node", "verify.mjs", ids.ID, ids.File)
	t.Log("subscription, HTTP action, original admin key, document and stored file verified across backend container replacement")
}
