package main

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type awsHealthStub int

func (code awsHealthStub) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.String() != "https://cloud.example.org/version" {
		return nil, os.ErrInvalid
	}
	return &http.Response{StatusCode: int(code), Body: http.NoBody}, nil
}

func TestAWSStage(t *testing.T) {
	const inspect = "get-caller-identity describe-stacks "
	const plan = inspect + "create-change-set wait describe-change-set "
	const deploy = plan + "execute-change-set wait describe-stacks get-secret-value "
	for _, tc := range []struct {
		name, op, calls, failure string
	}{
		{"wrong-account", "up", "get-caller-identity ", "STS account"},
		{"foreign", "up", inspect, "matching m2sh:stage"},
		{"declined", "up", plan, "not approved"},
		{"declined-empty", "up", plan, "not approved"},
		{"empty", "up", plan + "describe-stacks get-secret-value put-parameter ", ""},
		{"create", "up", deploy + "put-parameter ", ""},
		{"deploy-failed", "up", deploy, "deployment failed"},
		{"status", "status", inspect + "get-parameter ", ""},
		{"unhealthy", "status", inspect + "get-parameter ", "/version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			write := func(name, data string) {
				t.Helper()
				path := filepath.Join(dir, name)
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(data), 0700); err != nil {
					t.Fatal(err)
				}
			}
			t.Setenv("PATH", dir)
			t.Setenv("CASE", tc.name)
			t.Setenv("LOG", filepath.Join(dir, "calls"))
			t.Setenv("AWS_REGION", "")
			t.Setenv("AWS_PROFILE", "ambient")
			t.Setenv("AWS_ACCESS_KEY_ID", "ambient")
			write("aws", fakeStageAWS)
			write("git", "#!/bin/sh\nif [ \"$3\" = rev-parse ]; then echo abc123; fi\n")
			write("node_modules/.bin/convex", "#!/bin/sh\nexit 0\n")
			if tc.name == "deploy-failed" {
				write("node_modules/.bin/convex", "#!/bin/sh\nexit 1\n")
			}
			write("m2sh.dev.json", `{"account":"123456789012","parameters":{"CloudDomain":"cloud.example.org","SiteDomain":"site.example.org"}}`)
			oldIn, oldTransport := os.Stdin, http.DefaultTransport
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			defer func() { os.Stdin, http.DefaultTransport = oldIn, oldTransport }()
			os.Stdin, http.DefaultTransport = r, awsHealthStub(200)
			if tc.name == "unhealthy" {
				http.DefaultTransport = awsHealthStub(503)
			}
			if !strings.HasPrefix(tc.name, "declined") {
				if _, err := io.WriteString(w, "123456789012/m2sh-dev\n"); err != nil {
					t.Fatal(err)
				}
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			err = awsStage(t.Context(), tc.op, "sandbox", "dev", dir, authOptions{})
			if (err != nil) != (tc.failure != "") || (err != nil && !strings.Contains(err.Error(), tc.failure)) {
				t.Fatalf("want failure %q, got %v", tc.failure, err)
			}
			got, err := os.ReadFile(os.Getenv("LOG"))
			if err != nil || string(got) != tc.calls {
				t.Fatalf("AWS calls %q (%v), want %q", got, err, tc.calls)
			}
		})
	}
}

const fakeStageAWS = `#!/bin/sh
set -eu
[ -z "${AWS_PROFILE-}${AWS_ACCESS_KEY_ID-}" ]
[ "$1 $2 $3 $4" = "--profile sandbox --output json" ]
shift 4
if [ "$1" = configure ]; then echo us-east-1; exit; fi
[ "$1 $2" = "--region us-east-1" ]
shift 2
printf '%s ' "$2" >> "$LOG"
case "$2" in
get-caller-identity)
  id=123456789012
  if [ "$CASE" = wrong-account ]; then id=987654321098; fi
  echo "{\"Account\":\"$id\"}";;
describe-stacks)
  if [ "$CASE" = create ] && [ "$4" = m2sh-dev ]; then
    echo '(ValidationError) Stack with id m2sh-dev does not exist' >&2; exit 1
  fi
  tag=m2sh-dev
  if [ "$CASE" = foreign ]; then tag=other; fi
  echo '{"Stacks":[{"StackId":"stack-id","StackStatus":"CREATE_COMPLETE","Tags":[{"Key":"m2sh:stage","Value":"'"$tag"'"}],"Outputs":[
    {"OutputKey":"CloudURL","OutputValue":"https://cloud.example.org"},
    {"OutputKey":"SiteURL","OutputValue":"https://site.example.org"},
    {"OutputKey":"AdminKeySecretArn","OutputValue":"arn:aws:secretsmanager:us-east-1:123456789012:secret:key"},
    {"OutputKey":"RevisionParameter","OutputValue":"/m2sh/m2sh-dev/revision"}]}]}';;
create-change-set)
  if [ "$CASE" = create ]; then [ "$6" = CREATE ]; else [ "$6" = UPDATE ]; fi
  echo '{"Id":"plan-id","StackId":"stack-id"}';;
wait)
  case "$CASE" in *empty) exit 1;; esac;;
describe-change-set)
  case "$CASE" in
    *empty) echo '{"Status":"FAILED","StatusReason":"No updates are to be performed."}';;
    *) echo '{"Status":"CREATE_COMPLETE","ExecutionStatus":"AVAILABLE","Changes":[{"Type":"Resource"}]}';;
  esac;;
execute-change-set) [ "$4" = plan-id ];;
get-secret-value) echo '{"SecretString":"dev|fake"}';;
put-parameter) [ "$4" = /m2sh/m2sh-dev/revision ] && [ "$9" = abc123 ];;
get-parameter) echo '{"Parameter":{"Value":"abc123"}}';;
*) exit 2;;
esac
`
