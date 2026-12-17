package main

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const fixtureGoogle = `{"web":{"client_id":"fixture.apps.googleusercontent.com","client_secret":"synthetic","redirect_uris":["https://site.example.org/api/auth/callback/google"]}}`

func TestGoogleCallback(t *testing.T) {
	callback := "https://site.example.org" + googleCallback
	shared := strings.Replace(fixtureGoogle, `"]`, `","https://old.example.org/api/auth/callback/google"]`, 1)
	for _, tc := range []struct {
		raw, mode string
		pass      bool
	}{
		{fixtureGoogle, "separate", true}, {shared, "existing", true}, {shared, "separate", false},
		{strings.Replace(shared, "site.", "cloud.", 1), "existing", false},
		{strings.Replace(shared, callback, callback+"/", 1), "existing", false},
	} {
		if _, err := googleSettings(tc.raw, callback, tc.mode); (err == nil) != tc.pass {
			t.Errorf("mode %s: expected success=%v, got %v", tc.mode, tc.pass, err)
		}
	}
}

type authDocs string

func (keys authDocs) RoundTrip(r *http.Request) (*http.Response, error) {
	body := string(keys)
	switch r.URL.String() {
	case "https://site.example.org/.well-known/openid-configuration":
		body = `{"issuer":"https://site.example.org","jwks_uri":"https://site.example.org/.well-known/jwks.json"}`
	case "https://site.example.org/.well-known/jwks.json":
	default:
		return nil, errors.New("unexpected network call")
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestStageAuth(t *testing.T) {
	for _, provider := range []string{"aws", "gcp"} {
		t.Run(provider, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("HOME", dir)
			t.Setenv("PATH", dir)
			t.Setenv("M2SH_AWS_PROFILE", "")
			t.Setenv("M2SH_GCP_PROJECT", "")
			t.Setenv("M2SH_GCP_REGION", "")
			t.Setenv("AWS_REGION", "us-east-1")
			t.Setenv("CONVEX_DEPLOY_KEY", "wrong-source")
			t.Setenv("MIGRATE_SOURCE_KEY", "wrong-source")
			write := func(name, text string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0700); err != nil {
					t.Fatal(err)
				}
			}
			write("convex", fakeAuthConvex)
			if provider == "aws" {
				t.Setenv("M2SH_AWS_PROFILE", "sandbox")
				t.Setenv("CASE", "status")
				t.Setenv("LOG", filepath.Join(dir, "calls"))
				write("aws", strings.Replace(fakeStageAWS, "get-secret-value) echo", `get-secret-value) if [ "$4" = oauth ]; then echo '{"SecretString":"`+
					strings.ReplaceAll(fixtureGoogle, `"`, `\"`)+`"}'; exit; fi; echo`, 1))
			} else {
				t.Setenv("M2SH_GCP_PROJECT", "demo-project")
				t.Setenv("M2SH_GCP_REGION", "us-central1")
				if err := os.MkdirAll(filepath.Join(dir, ".m2sh/gcp/demo-project/us-central1/dev"), 0700); err != nil {
					t.Fatal(err)
				}
				write("tofu", `#!/bin/sh
test "$1" = output || exit 1
echo '{"zone":{"value":"us-central1-a"},"admin_secret":{"value":"m2sh-dev-admin"},"instance_name":{"value":"m2sh-dev"},"cloud_url":{"value":"https://cloud.example.org"},"site_url":{"value":"https://site.example.org"}}'
`)
				write("gcloud", `#!/bin/sh
case "$*" in
"auth list "*) echo test@example.org;;
"secrets versions access latest --secret=oauth "*) echo '`+fixtureGoogle+`';;
"secrets versions access latest --secret=m2sh-dev-admin "*) echo 'dev|fake';;
*) exit 2;;
esac
`)
			}
			args := []string{"convex", "auth", "configure", "--provider", "google", "--stage", "dev",
				"--frontend-url", "https://web.example.org", "--client", "existing", "--google-secret", "oauth"}
			if err := run(args); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(dir, "writes")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("plan wrote settings")
			}
			args = append(args, "--apply")
			for range 2 {
				if err := run(args); err != nil {
					t.Fatal(err)
				}
			}
			write("JWKS", "invalid")
			if err := run(args); err == nil || !strings.Contains(err.Error(), "refusing to rotate") {
				t.Fatal("damaged key pair not rejected")
			}
			b, err := os.ReadFile(filepath.Join(dir, "writes"))
			if err != nil || string(b) != "set\n" {
				t.Fatal("expected exactly one add-only batch")
			}
		})
	}
}

const fakeAuthConvex = `#!/bin/sh
set -eu
test -z "${CONVEX_DEPLOY_KEY-}${MIGRATE_SOURCE_KEY-}"
test "$CONVEX_SELF_HOSTED_URL" = https://cloud.example.org
test "$CONVEX_SELF_HOSTED_ADMIN_KEY" = 'dev|fake'
test "$1" = env
if [ "$2" = get ]; then
  if test -f "$PATH/$3"; then /bin/cat "$PATH/$3"; fi
  exit 0
fi
test "$2" = set && test "$#" = 2 || exit 1
echo set >> "$PATH/writes"
/usr/bin/awk -v dir="$PATH" '
  /^[A-Z_]+\047?=/ {name=$0; sub(/=.*/, "", name); sub(/^[^=]+=\047/, "")}
  {sub(/\047$/, ""); print > (dir "/" name)}
'
`

func TestStageSession(t *testing.T) {
	private, jwks, err := newSigningPair()
	if err != nil {
		t.Fatal(err)
	}
	block, _ := pem.Decode([]byte(private))
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	site := "https://site.example.org"
	pub, err := signingPublic(private, jwks)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	payload, _ := json.Marshal(map[string]any{"iss": site, "sub": "test", "aud": "convex", "exp": now + 60, "iat": now})
	enc := base64.RawURLEncoding.EncodeToString
	msg := enc([]byte(`{"alg":"RS256"}`)) + "." + enc(payload)
	hash := sha256.Sum256([]byte(msg))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key.(*rsa.PrivateKey), crypto.SHA256, hash[:])
	if err != nil {
		t.Fatal(err)
	}
	token := msg + "." + enc(sig)
	if validSession(token, "https://other.example.org", pub) || validSession(token+"x", site, pub) {
		t.Fatal("foreign or tampered token accepted")
	}
	old := http.DefaultTransport
	defer func() { http.DefaultTransport = old }()
	http.DefaultTransport = authDocs(jwks)
	t.Setenv("M2SH_SESSION_JWT", token)
	o := authOptions{inspect: true, session: true}
	current := map[string]string{"JWT_PRIVATE_KEY": private, "JWKS": jwks, "AUTH_GOOGLE_ID": "fixture",
		"AUTH_GOOGLE_SECRET": "synthetic", "SITE_URL": "https://web.example.org"}
	if err := o.report(t.Context(), site, current, nil); err != nil {
		t.Fatal(err)
	}
	http.DefaultTransport = authDocs(`{"keys":[]}`)
	if err := o.report(t.Context(), site, current, nil); err == nil {
		t.Fatal("missing published signing key accepted")
	}
}
