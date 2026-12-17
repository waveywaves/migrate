package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGCPStage(t *testing.T) {
	for _, tc := range []struct{ name, failure string }{
		{"private", ""},
		{"decline", "not approved"},
		{"tamper", "changed during review"},
		{"occupied", "free loopback ports"},
		{"foreign", "unexpected GCP stage target"},
		{"bad-zone", "outside selected region"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("HOME", dir)
			t.Setenv("PATH", dir)
			t.Setenv("TF_CLI_ARGS_apply", "-destroy")
			t.Setenv("TF_WORKSPACE", "foreign")
			t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "ambient")
			t.Setenv("CLOUDSDK_CORE_PROJECT", "ambient")
			write := func(name, data string) {
				t.Helper()
				path := filepath.Join(dir, name)
				if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(data), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			write("gcloud", fakeStageGcloud)
			self, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(self, filepath.Join(dir, "iap-fixture")); err != nil {
				t.Fatal(err)
			}
			write("tofu", fakeStageTofu)
			write("git", "#!/bin/sh\nif [ \"$3\" = rev-parse ]; then echo abc123; fi\n")
			write("node_modules/.bin/convex", `#!/bin/sh
set -eu
test "$1 $2" = "deploy --env-file"
{ read -r url; read -r key; } < "$3"
test "$url" = CONVEX_SELF_HOSTED_URL=http://127.0.0.1:3210
test "$key" = 'CONVEX_SELF_HOSTED_ADMIN_KEY=dev|fake'
echo ok > deployed
`)
			write(tc.name, "")
			if tc.name == "bad-zone" {
				write("m2sh.dev.gcp.json", `{"zone":"us-west1-b"}`)
			}
			if tc.name == "occupied" {
				l, err := net.Listen("tcp4", "127.0.0.1:3211")
				if err != nil {
					t.Fatal(err)
				}
				defer l.Close()
			}
			approval := "demo-project/us-central1/dev\n"
			if tc.name == "decline" {
				approval = "yes\n"
			}
			write("approval", approval)
			in, err := os.Open(filepath.Join(dir, "approval"))
			if err != nil {
				t.Fatal(err)
			}
			defer in.Close()
			old := os.Stdin
			os.Stdin = in
			defer func() { os.Stdin = old }()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			err = gcpStage(ctx, "up", "demo-project", "us-central1", "dev", dir, authOptions{})
			stage := filepath.Join(dir, ".m2sh/gcp/demo-project/us-central1/dev")
			if tc.failure != "" {
				if err == nil || !strings.Contains(err.Error(), tc.failure) {
					t.Fatalf("expected %q, got %v", tc.failure, err)
				}
				for _, name := range []string{"secret-read", "deployed"} {
					if _, err := os.Stat(filepath.Join(dir, name)); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("unexpected %s", name)
					}
				}
				if tc.name == "decline" || tc.name == "tamper" {
					if _, err := os.Stat(filepath.Join(stage, "applied")); !errors.Is(err, os.ErrNotExist) {
						t.Fatal("applied unapproved plan")
					}
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			rev, err := os.ReadFile(filepath.Join(stage, "revision"))
			if err != nil || string(rev) != "abc123\n" {
				t.Fatalf("receipt %q: %v", rev, err)
			}
			write("readonly", "")
			if err := gcpStage(ctx, "status", "demo-project", "us-central1", "dev", "", authOptions{}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

const fakeStageGcloud = `#!/bin/sh
set -eu
test -z "${CLOUDSDK_CORE_PROJECT-}"
case "$*" in
  "auth list "*"--project=demo-project --quiet") echo operator@example.org; exit;;
  *"--project=demo-project --quiet --account=operator@example.org") ;;
  *) exit 2;;
esac
case "$*" in
  "auth print-access-token "*) test ! -f "$HOME/readonly"; echo short-token;;
  "secrets versions access latest --secret=m2sh-dev-admin "*)
    test ! -f "$HOME/readonly"
    echo read > "$HOME/secret-read"
    echo 'dev|fake';;
  "compute start-iap-tunnel m2sh-dev 321"[01]" --zone=us-central1-b --local-host-port=127.0.0.1:"*)
    test "$6" = "--local-host-port=127.0.0.1:$4"
    test "$PYTHONUNBUFFERED" = 1
    exec "$HOME/iap-fixture" -test.run='^TestIAPListenerHelper$' -- "$4";;
  *) exit 4;;
esac
`

func TestIAPListenerHelper(t *testing.T) {
	if filepath.Base(os.Args[0]) != "iap-fixture" {
		return
	}
	port := os.Args[len(os.Args)-1]
	l, err := net.Listen("tcp4", "127.0.0.1:"+port)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Printf("Listening on port [%s].\n", port)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /version", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	t.Fatal(http.Serve(l, mux))
}

const fakeStageTofu = `#!/bin/sh
set -eu
test -z "${TF_CLI_ARGS_apply-}${TF_WORKSPACE-}${GOOGLE_APPLICATION_CREDENTIALS-}"
case "$*" in *short-token*) exit 2;; esac
if test -f "$PATH/readonly"; then test "$1" = output; fi
case "$1" in
  init) test -s main.tf && test -s startup.sh.tftpl && test -s .terraform.lock.hcl;;
  plan)
    test "$GOOGLE_OAUTH_ACCESS_TOKEN" = short-token
    test "$4 $5 $6" = "-var=project_id=demo-project -var=region=us-central1 -var=stage=dev"
    echo saved > "${3#-out=}";;
  show)
    read -r plan < "$3"
    test "$plan" = saved
    if test -f "$PATH/tamper"; then echo changed > "$3"; fi
    echo '{"resource_changes":[{"address":"google_compute_instance.convex","change":{"actions":["no-op"]}}]}';;
  apply)
    test "$GOOGLE_OAUTH_ACCESS_TOKEN" = short-token
    read -r plan < "$3"
    test "$plan" = saved
    echo ok > applied;;
  output)
    test -f applied
    zone=us-central1-b
    if test -f "$PATH/foreign"; then zone=us-west1-a; fi
    echo '{"instance_name":{"value":"m2sh-dev"},"zone":{"value":"'"$zone"'"},"admin_secret":{"value":"m2sh-dev-admin"},
      "cloud_url":{"value":"http://127.0.0.1:3210"},"site_url":{"value":"http://127.0.0.1:3211"}}';;
  *) exit 3;;
esac
`
