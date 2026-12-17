package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

type stageGCP struct {
	project, region, stage string
	dir, account           string
	auth                   authOptions
}

// runStage already checked the three path components against CLI syntax.
func gcpStage(ctx context.Context, op, project, region, stage, app string, auth authOptions) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	g := stageGCP{project: project, region: region, stage: stage, auth: auth}
	g.dir = filepath.Join(home, ".m2sh", "gcp", project, region, stage)
	if op == "up" {
		if err := os.MkdirAll(g.dir, 0o700); err != nil {
			return err
		}
	}
	info, err := os.Lstat(g.dir)
	if err != nil {
		return fmt.Errorf("local GCP stage: %w", err)
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		return errors.New("expected private 0700 GCP stage directory")
	}
	account, err := g.run(ctx, "auth", "list", "--filter=status:ACTIVE", "--format=value(account)")
	if err != nil {
		return err
	}
	if !regexp.MustCompile(`^[a-zA-Z0-9._+@-]+$`).MatchString(account) {
		return errors.New("expected one active gcloud account")
	}
	g.account = account
	fmt.Printf("project=%s region=%s stage=%s account=%s state=%q\n", project, region, stage, account, g.dir)
	if op == "up" || auth.apply {
		lock := filepath.Join(g.dir, "up.lock")
		if err := os.Mkdir(lock, 0o700); err != nil {
			return fmt.Errorf("cannot lock GCP stage: %w", err)
		}
		defer os.Remove(lock)
	}
	if op == "up" {
		cfg, err := g.apply(ctx, app)
		if err != nil {
			return err
		}
		return g.connect(ctx, app, cfg)
	}
	return g.connect(ctx, "", nil)
}

func (g stageGCP) command(ctx context.Context, args ...string) *exec.Cmd {
	args = append(args, "--project="+g.project, "--quiet")
	if g.account != "" {
		args = append(args, "--account="+g.account)
	}
	cmd := exec.CommandContext(ctx, "gcloud", args...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
	for _, name := range []string{"CLOUDSDK_CONFIG", "CLOUDSDK_ACTIVE_CONFIG_NAME"} {
		if value := os.Getenv(name); value != "" {
			cmd.Env = append(cmd.Env, name+"="+value)
		}
	}
	return cmd
}

func (g stageGCP) run(ctx context.Context, args ...string) (string, error) {
	out, err := g.command(ctx, args...).Output()
	if err != nil {
		return "", fmt.Errorf("gcloud %s %s: %w", args[0], args[1], err)
	}
	return strings.TrimSpace(string(out)), nil
}

func (g stageGCP) tofu(ctx context.Context, token string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "tofu", args...)
	cmd.Dir = g.dir
	// Do not inherit CLI arguments, workspaces, credentials, logs or user rc.
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + g.dir, "TF_IN_AUTOMATION=1"}
	if token != "" {
		cmd.Env = append(cmd.Env, "GOOGLE_OAUTH_ACCESS_TOKEN="+token)
	}
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("tofu %s: %w", args[0], err)
	}
	return out, nil
}

func (g stageGCP) connect(ctx context.Context, app string, cfg *gcpOptions) error {
	data, err := g.tofu(ctx, "", "output", "-json")
	if err != nil {
		return err
	}
	var out map[string]struct{ Value string }
	if json.Unmarshal(data, &out) != nil {
		return errors.New("invalid GCP stage outputs")
	}
	instance, zone := out["instance_name"].Value, out["zone"].Value
	cloud, site := out["cloud_url"].Value, out["site_url"].Value
	secret := out["admin_secret"].Value
	if instance != "m2sh-"+g.stage || secret != instance+"-admin" ||
		!regexp.MustCompile("^"+regexp.QuoteMeta(g.region)+"-[a-z]$").MatchString(zone) {
		return errors.New("unexpected GCP stage target")
	}
	domain := strings.TrimPrefix(cloud, "https://cloud.")
	if cloud == "http://127.0.0.1:3210" && site == "http://127.0.0.1:3211" {
		domain = ""
	} else if !gcpDomain.MatchString(domain) || cloud != "https://cloud."+domain || site != "https://site."+domain {
		return errors.New("unexpected GCP origins")
	}
	if cfg != nil && (domain != cfg.Domain || (cfg.Zone != "" && zone != cfg.Zone)) {
		return errors.New("GCP outputs differ from approved stage")
	}
	fmt.Printf("CloudURL=%s SiteURL=%s instance=%s zone=%s public_ip=%q\n", cloud, site, instance, zone, out["public_ip"].Value)
	if g.auth.configure && domain == "" {
		return errors.New("Google login needs browser-reachable HTTPS cloud and site origins; private IAP loopback cannot be used")
	}
	if domain == "" {
		tunnelCtx, stop, err := g.tunnels(ctx, instance, zone)
		if err != nil {
			return err
		}
		defer stop()
		ctx = tunnelCtx
	}
	path := filepath.Join(g.dir, "revision")
	if cfg == nil && !g.auth.configure {
		rev, err := os.ReadFile(path)
		if err == nil {
			fmt.Printf("last local deployment revision=%q\n", strings.TrimSpace(string(rev)))
		}
		if err := errors.Join(err, stageHealth(ctx, cloud)); err != nil {
			return err
		}
	}
	if cfg == nil {
		return g.auth.check(ctx, cloud, site, secret, func(name string) (string, error) {
			return g.run(ctx, "secrets", "versions", "access", "latest", "--secret="+name)
		})
	}
	key, err := g.adminKey(ctx, secret)
	if err != nil {
		return err
	}
	rev, err := stageDeploy(ctx, app, cloud, key)
	if err != nil {
		return err
	}
	if err := os.WriteFile(path, []byte(rev+"\n"), 0o600); err != nil {
		return fmt.Errorf("app deployed but local revision not recorded: %w", err)
	}
	fmt.Println("deployed revision (local receipt):", rev)
	return nil
}
