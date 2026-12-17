package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type authTarget struct{ cloud, site, key string }

// Use the deployment-scoped CLI in an empty project. No app .env, logged-in
// HOME, source key, or secret-bearing arguments can redirect or leak a write.
func (t authTarget) env(ctx context.Context, dir, input string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "convex", append([]string{"env"}, args...)...)
	cmd.Dir = dir
	cmd.Env = []string{"HOME=" + dir, "CI=1", "PATH=" + os.Getenv("PATH"),
		"CONVEX_SELF_HOSTED_URL=" + t.cloud, "CONVEX_SELF_HOSTED_ADMIN_KEY=" + t.key}
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.Output()
	if err != nil {
		// Never include CLI output; conflict diagnostics can contain values.
		return "", fmt.Errorf("convex env %s failed; check CLI, stage credentials and permissions", args[0])
	}
	return strings.TrimSuffix(string(out), "\n"), nil
}

func (o authOptions) reconcile(ctx context.Context, target authTarget, desired map[string]string) error {
	dir, err := os.MkdirTemp("", "m2sh-auth-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"dependencies":{"convex":"*"}}`), 0600); err != nil {
		return err
	}
	current := map[string]string{}
	for _, name := range []string{"JWT_PRIVATE_KEY", "JWKS", "SITE_URL", "AUTH_GOOGLE_ID", "AUTH_GOOGLE_SECRET",
		"CUSTOM_AUTH_SITE_URL", "RESEND_API_KEY", "EMAIL_OTP_TEST_BYPASS", "MOCK_AUTH_USER_EMAIL"} {
		current[name], err = target.env(ctx, dir, "", "get", name)
		if err != nil {
			return err
		}
	}
	if current["EMAIL_OTP_TEST_BYPASS"] == "true" || current["MOCK_AUTH_USER_EMAIL"] != "" {
		return errors.New("auth not ready: disable test OTP bypass and mock identities on the destination")
	}
	if custom := current["CUSTOM_AUTH_SITE_URL"]; custom != "" && custom != target.site {
		return errors.New("CUSTOM_AUTH_SITE_URL overrides the expected callback; reconcile it manually")
	}
	hasPair := current["JWT_PRIVATE_KEY"] != "" || current["JWKS"] != ""
	if hasPair {
		if _, err := signingPublic(current["JWT_PRIVATE_KEY"], current["JWKS"]); err != nil {
			return err
		}
		fmt.Println("JWT signing keys: matched; preserving existing pair")
	} else if o.configure {
		fmt.Println("JWT signing keys: generate a new stage-only pair")
		if o.apply {
			currentKey, jwks, err := newSigningPair()
			if err != nil {
				return err
			}
			desired["JWT_PRIVATE_KEY"], desired["JWKS"] = currentKey, jwks
		}
	}
	if !o.configure {
		return o.report(ctx, target.site, current, desired)
	}
	var input strings.Builder
	for _, name := range slices.Sorted(maps.Keys(desired)) {
		value := desired[name]
		if current[name] == value {
			continue
		}
		if current[name] != "" {
			return fmt.Errorf("%s already differs; refusing to overwrite existing credentials or redirects", name)
		}
		if strings.ContainsAny(value, "'\r\x00") || (name != "JWT_PRIVATE_KEY" && strings.Contains(value, "\n")) {
			return fmt.Errorf("invalid value for %s", name)
		}
		fmt.Println("add:", name)
		fmt.Fprintf(&input, "%s='%s'\n", name, value)
	}
	if !o.apply {
		fmt.Println("Plan only; no changes. Use --apply after reviewing the destination.")
		return nil
	}
	if input.Len() == 0 {
		fmt.Println("Authentication already configured; no changes")
		return nil
	}
	// A single batch without --force also protects against concurrent edits.
	if _, err := target.env(ctx, dir, input.String(), "set"); err != nil {
		return err
	}
	for name, want := range desired {
		got, err := target.env(ctx, dir, "", "get", name)
		if err != nil || got != want {
			return fmt.Errorf("could not verify %s; inspect destination before retrying", name)
		}
	}
	fmt.Println("Destination auth settings verified; complete a browser sign-in before cutover")
	return nil
}
