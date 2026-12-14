package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
)

func deploymentOrigin(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", errors.New("expected a Convex deployment origin without credentials, path or query")
	}
	host := strings.ToLower(u.Hostname())
	if u.Scheme != "https" && !(u.Scheme == "http" && (host == "localhost" || net.ParseIP(host).IsLoopback())) {
		return "", errors.New("use HTTPS for non-loopback Convex deployments")
	}
	if (u.Scheme == "https" && u.Port() == "443") || (u.Scheme == "http" && u.Port() == "80") {
		u.Host = strings.TrimSuffix(u.Host, ":"+u.Port())
	}
	return u.Scheme + "://" + strings.ToLower(u.Host), nil
}

func migrateDatabase(source, target string, apply bool) error {
	from, err := deploymentOrigin(source)
	if err != nil {
		return fmt.Errorf("--from: %w", err)
	}
	local, named := localTargets[target]
	to := target
	if named {
		to = fmt.Sprintf("http://127.0.0.1:%d", local.port)
	}
	to, err = deploymentOrigin(to)
	if err != nil {
		return fmt.Errorf("--to: %w", err)
	}
	if from == to {
		return errors.New("source and destination must be different")
	}
	targetURL, _ := url.Parse(to) // deploymentOrigin parsed this origin already.
	if strings.HasSuffix(strings.TrimSuffix(targetURL.Hostname(), "."), ".convex.cloud") {
		return errors.New("destination must be self-hosted, not a Convex Cloud deployment")
	}
	fmt.Printf("Convex snapshot: %s -> %s\n", from, target)
	if named {
		fmt.Printf("local destination: Convex at %s, PostgreSQL, %s S3\n", to, target)
	}
	if !apply {
		fmt.Println("plan only: no connections made; --apply exports then imports into empty tables")
		return nil
	}
	srcKey, dstKey := os.Getenv("MIGRATE_SOURCE_KEY"), os.Getenv("MIGRATE_TARGET_KEY")
	if srcKey == "" {
		return errors.New("set MIGRATE_SOURCE_KEY for --from")
	}
	if !named && dstKey == "" {
		return errors.New("set MIGRATE_TARGET_KEY for the existing self-hosted destination")
	}
	bin, err := exec.LookPath("convex")
	if err != nil {
		return errors.New("convex CLI not on PATH; add your project's node_modules/.bin to PATH")
	}
	bin, err = filepath.Abs(bin)
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("", "migrate-convex-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	// The CLI requires a project manifest. Isolate it from .env.local, login
	// state and ambient deploy keys so they cannot redirect the import.
	if err := os.WriteFile(filepath.Join(tmp, "package.json"), []byte(`{"dependencies":{"convex":"*"}}`), 0600); err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	runCLI := func(endpoint, key string, args ...string) error {
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Dir = tmp
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + tmp,
			"CONVEX_SELF_HOSTED_URL=" + endpoint, "CONVEX_SELF_HOSTED_ADMIN_KEY=" + key,
			"CI=1"}
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		return cmd.Run()
	}
	fmt.Println("exporting source snapshot")
	if err := runCLI(from, srcKey, "export", "--include-file-storage", "--path", "snapshot.zip"); err != nil {
		return fmt.Errorf("source export failed; destination not touched: %w", err)
	}
	if named {
		dstKey, err = startLocal(ctx, target, local)
		if err != nil {
			return fmt.Errorf("prepare %s destination: %w", target, err)
		}
		// A local deployment may be addressed by another loopback alias.
		if srcKey == dstKey {
			return errors.New("refusing to import with the same source and destination key")
		}
	}
	fmt.Println("importing snapshot (no append or replace)")
	if err := runCLI(to, dstKey, "import", "snapshot.zip"); err != nil {
		return fmt.Errorf("destination import failed: %w", err)
	}
	fmt.Println("snapshot imported; verify through the application before cutover; traffic unchanged")
	return nil
}
