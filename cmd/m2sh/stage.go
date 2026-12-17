package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

func runStage(op string, args []string) error {
	f := flag.NewFlagSet("convex "+op, flag.ContinueOnError)
	profile := f.String("aws-profile", "", "AWS CLI profile (select exactly one provider)")
	project := f.String("gcp-project", "", "Google Cloud project ID")
	region := f.String("region", "", "Google Cloud region (AWS uses the profile region)")
	stage := f.String("stage", "", "stage name: 1–20 lowercase letters, digits and internal hyphens")
	var app string
	var auth authOptions
	auth.flags(f, op)
	if op == "up" {
		f.StringVar(&app, "app", "", "trusted Git app directory with installed Convex dependencies")
	}
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 || !regexp.MustCompile(`^[a-z]([a-z0-9-]{0,18}[a-z0-9])?$`).MatchString(*stage) {
		return errors.New("provide --stage with a valid name and no positional arguments")
	}
	if op != "up" && *profile == "" && *project == "" && *region == "" {
		*profile = os.Getenv("M2SH_AWS_PROFILE")
		*project = os.Getenv("M2SH_GCP_PROJECT")
		*region = os.Getenv("M2SH_GCP_REGION")
	}
	if (*profile == "") == (*project == "") || (*project == "") != (*region == "") {
		return errors.New("select --aws-profile PROFILE or --gcp-project PROJECT --region REGION")
	}
	if *project != "" && (!regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`).MatchString(*project) ||
		!regexp.MustCompile(`^[a-z]+-[a-z]+[0-9]+$`).MatchString(*region)) {
		return errors.New("invalid Google Cloud project ID or region")
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := auth.validate(); err != nil {
		return err
	}
	if auth.client == "skip" {
		fmt.Println("Authentication skipped; no changes")
		return nil
	}
	if op == "up" {
		if app == "" {
			return errors.New("up requires --app DIR")
		}
		var err error
		app, err = filepath.Abs(app)
		if err != nil {
			return err
		}
		revision, err := stageRevision(ctx, app)
		if err != nil {
			return err
		}
		fmt.Printf("app=%q revision=%s\n", app, revision)
	}
	if *profile != "" {
		return awsStage(ctx, op, *profile, *stage, app, auth)
	}
	return gcpStage(ctx, op, *project, *region, *stage, app, auth)
}

func stageRevision(ctx context.Context, app string) (string, error) {
	cli := filepath.Join(app, "node_modules", ".bin", "convex")
	if _, err := exec.LookPath(cli); err != nil {
		return "", fmt.Errorf("install this app's convex dependency first: %w", err)
	}
	if err := exec.CommandContext(ctx, "git", "-C", app, "ls-files", "--error-unmatch", "package.json").Run(); err != nil {
		return "", errors.New("--app must contain a Git-tracked package.json")
	}
	status, err := exec.CommandContext(ctx, "git", "-C", app, "status", "--porcelain", "--untracked-files=all", "--", ".").Output()
	if err != nil || len(status) != 0 {
		return "", errors.New("app has uncommitted files or Git status failed; deploy a clean app revision")
	}
	head, err := exec.CommandContext(ctx, "git", "-C", app, "rev-parse", "--verify", "HEAD").Output()
	return strings.TrimSpace(string(head)), err
}

func stageApprove(target string) error {
	fmt.Fprintf(os.Stderr, "To apply this plan and deploy the app, type %s: ", target)
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != target {
		return errors.New("not approved; no apply or app deployment performed")
	}
	return nil
}

func stageHealth(ctx context.Context, raw string) error {
	origin, err := deploymentOrigin(raw)
	if err != nil {
		return err
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, origin+"/version", nil)
	if err != nil {
		return err
	}
	client := &http.Client{
		Timeout:       8 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	if request.URL.Scheme == "http" {
		// Plain HTTP is loopback-only; a new IAP tunnel may own that address.
		client.Transport = &http.Transport{DisableKeepAlives: true}
	}
	resp, err := client.Do(request)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Convex /version returned %s", resp.Status)
	}
	return nil
}

func stageDeploy(ctx context.Context, app, raw, key string) (string, error) {
	origin, err := deploymentOrigin(raw)
	if err != nil {
		return "", err
	}
	u, err := url.Parse(origin)
	if err != nil || strings.HasSuffix(strings.TrimSuffix(u.Hostname(), "."), ".convex.cloud") || !regexp.MustCompile(`^[a-zA-Z0-9_|:-]+$`).MatchString(key) {
		return "", errors.New("expected a self-hosted destination and its admin key")
	}
	rev, err := stageRevision(ctx, app)
	if err != nil {
		return "", err
	}
	if err := stageHealth(ctx, origin); err != nil {
		return "", fmt.Errorf("destination not ready: %w", err)
	}
	home, err := os.MkdirTemp("", "m2sh-deploy-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(home)
	envFile := filepath.Join(home, "target.env")
	if err := os.WriteFile(envFile, []byte("CONVEX_SELF_HOSTED_URL="+origin+"\nCONVEX_SELF_HOSTED_ADMIN_KEY="+key+"\n"), 0600); err != nil {
		return "", err
	}
	// Explicit env-file overrides the project's .env.local. Don't inherit Cloud
	// deploy keys, operator AWS/GCP credentials or a logged-in Convex HOME.
	cmd := exec.CommandContext(ctx, filepath.Join(app, "node_modules", ".bin", "convex"),
		"deploy", "--env-file", envFile, "--codegen", "disable", "--message", "m2sh "+rev)
	cmd.Dir = app
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "CI=1"}
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("Convex function deployment failed; infrastructure retained: %w", err)
	}
	return rev, nil
}
