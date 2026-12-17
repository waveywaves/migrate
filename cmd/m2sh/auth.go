package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
)

type authOptions struct {
	configure, inspect, apply, session bool
	provider, client, frontend         string
	googleSecret, resendSecret         string
}

func (o *authOptions) flags(f *flag.FlagSet, op string) {
	o.configure = op == "auth configure"
	if op == "up" {
		return
	}
	f.StringVar(&o.googleSecret, "google-secret", "", "stage secret name containing Google's Web application client JSON, never its value")
	f.StringVar(&o.frontend, "frontend-url", "", "expected HTTPS frontend origin (SITE_URL)")
	if o.configure {
		f.StringVar(&o.provider, "provider", "google", "OAuth provider: google")
		f.StringVar(&o.client, "client", "", "separate, existing, or skip (interactive if omitted)")
		f.StringVar(&o.resendSecret, "resend-secret", "", "optional stage secret name for a Resend API key")
		f.BoolVar(&o.apply, "apply", false, "add missing destination settings; default is a read-only plan")
	} else {
		f.BoolVar(&o.inspect, "auth", false, "inspect destination auth using its admin credential")
		f.BoolVar(&o.session, "verify-session", false, "check M2SH_SESSION_JWT against the stage issuer and public key (requires --auth)")
	}
}

func (o *authOptions) validate() error {
	if !o.configure {
		if !o.inspect && (o.session || o.googleSecret != "" || o.frontend != "") {
			return errors.New("use --auth for credentialed status checks")
		}
	} else if o.provider != "google" {
		return errors.New("only --provider google is supported")
	}
	if o.configure && o.client == "" {
		reader := bufio.NewReader(os.Stdin)
		ask := func(prompt string) string {
			fmt.Fprint(os.Stderr, prompt)
			line, _ := reader.ReadString('\n')
			return strings.TrimSpace(line)
		}
		o.client = ask("Google OAuth client [separate / existing / skip]: ")
		if o.client == "separate" || o.client == "existing" {
			if o.frontend == "" {
				o.frontend = ask("Frontend HTTPS origin: ")
			}
			if o.googleSecret == "" {
				o.googleSecret = ask("Google client JSON secret name (not its value; blank to show callback only): ")
			}
		}
	}
	if o.configure && !slices.Contains([]string{"separate", "existing", "skip"}, o.client) {
		return errors.New("choose --client separate, existing or skip")
	}
	if o.client == "skip" && (o.apply || o.resendSecret != "" || o.googleSecret != "") {
		return errors.New("skip cannot be combined with --apply or secret references")
	}
	if o.apply && (o.frontend == "" || o.googleSecret == "") {
		return errors.New("--apply requires --frontend-url and --google-secret")
	}
	if o.frontend != "" {
		origin, err := deploymentOrigin(o.frontend)
		if err != nil || !browserOrigin(origin) {
			return errors.New("--frontend-url must be a browser-reachable HTTPS origin without a path")
		}
		o.frontend = origin
	}
	for _, name := range []string{o.googleSecret, o.resendSecret} {
		if name != "" && !regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_./-]{0,254}$`).MatchString(name) {
			return errors.New("expected a secret name, not a value or URL")
		}
	}
	return nil
}

func browserOrigin(s string) bool {
	origin, err := deploymentOrigin(s)
	if err != nil || origin != s || !strings.HasPrefix(s, "https://") {
		return false
	}
	u, _ := url.Parse(s)
	h := strings.TrimSuffix(u.Hostname(), ".")
	return strings.Contains(h, ".") && net.ParseIP(h) == nil && !strings.HasSuffix(h, ".localhost") &&
		!strings.HasSuffix(h, ".convex.cloud") && !strings.HasSuffix(h, ".convex.site")
}

const googleCallback = "/api/auth/callback/google"

func googleSettings(raw, callback, mode string) (map[string]string, error) {
	var cfg struct {
		Web struct {
			ID        string   `json:"client_id"`
			Secret    string   `json:"client_secret"`
			Redirects []string `json:"redirect_uris"`
		} `json:"web"`
	}
	if json.Unmarshal([]byte(raw), &cfg) != nil ||
		!regexp.MustCompile(`^[a-zA-Z0-9_-]+\.apps\.googleusercontent\.com$`).MatchString(cfg.Web.ID) ||
		!regexp.MustCompile(`^[a-zA-Z0-9_-]+$`).MatchString(cfg.Web.Secret) {
		return nil, errors.New("expected Google Web application JSON with client_id and client_secret")
	}
	if !slices.Contains(cfg.Web.Redirects, callback) {
		return nil, errors.New("exact callback missing in Google client JSON; register it in Google and refresh the secret")
	}
	if mode == "separate" && len(cfg.Web.Redirects) != 1 {
		return nil, errors.New("a separate client must list only this stage callback; use existing for a shared client")
	}
	return map[string]string{"AUTH_GOOGLE_ID": cfg.Web.ID, "AUTH_GOOGLE_SECRET": cfg.Web.Secret}, nil
}

func (o authOptions) check(ctx context.Context, cloud, site, admin string, secret func(string) (string, error)) error {
	if !browserOrigin(cloud) || !browserOrigin(site) || cloud == site {
		fmt.Println("auth: not ready; browser login requires distinct HTTPS API and site origins")
		if o.inspect || o.configure {
			return errors.New("configure the stage HTTPS origins first")
		}
		return nil
	}
	callback := site + googleCallback
	fmt.Println("Google redirect URI:", callback)
	if !o.configure && !o.inspect {
		fmt.Println("auth: not inspected (use --auth)")
		return nil
	}
	if o.configure && o.googleSecret == "" {
		fmt.Println("Callback only; supply --google-secret and --frontend-url to plan. No changes.")
		return nil
	}
	desired := map[string]string{}
	if o.googleSecret != "" {
		raw, err := secret(o.googleSecret)
		if err != nil {
			return errors.New("cannot read the Google client secret reference")
		}
		desired, err = googleSettings(raw, callback, o.client)
		if err != nil {
			return err
		}
		fmt.Println("Callback matches supplied Google client JSON (not a live Google check)")
	}
	if o.frontend != "" {
		if o.frontend == cloud || o.frontend == site {
			return errors.New("frontend origin must be distinct from both backend origins")
		}
		desired["SITE_URL"] = o.frontend
	} else if o.configure {
		return errors.New("supply --frontend-url for the destination")
	}
	if o.resendSecret != "" {
		key, err := secret(o.resendSecret)
		if err != nil || !regexp.MustCompile(`^re_[a-zA-Z0-9_-]+$`).MatchString(key) {
			return errors.New("invalid or unavailable Resend key")
		}
		desired["RESEND_API_KEY"] = key
	}
	key, err := secret(admin)
	if err != nil || key == "" {
		return errors.New("cannot read stage admin key")
	}
	return o.reconcile(ctx, authTarget{cloud, site, key}, desired)
}
