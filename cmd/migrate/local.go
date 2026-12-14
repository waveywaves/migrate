package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

//go:embed local-compose.yaml
var localCompose string

type localTarget struct {
	image string
	port  int
}

var localTargets = map[string]localTarget{
	"localstack": {"localstack/localstack@sha256:3ebc37595918b8accb852f8048fef2aff047d465167edd655528065b07bc364a", 13210},
	"ministack":  {"ministackorg/ministack@sha256:6399e034469c01f0fe18149a79f0de2129dc1b2a40f59d42462ae2b85b2416f0", 23210},
}

func localDocker(ctx context.Context) (func(...string) *exec.Cmd, error) {
	if os.Getenv("DOCKER_HOST") != "" {
		return nil, errors.New("unset DOCKER_HOST and select a local Unix-socket Docker context")
	}
	docker := func(args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, "docker", args...)
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
		for _, k := range []string{"DOCKER_CONFIG", "DOCKER_CONTEXT"} {
			if v := os.Getenv(k); v != "" {
				cmd.Env = append(cmd.Env, k+"="+v)
			}
		}
		cmd.Stderr = os.Stderr
		return cmd
	}
	current, err := docker("context", "show").Output()
	if err != nil {
		return nil, err
	}
	dc := strings.TrimSpace(string(current))
	host, err := docker("context", "inspect", dc, "--format", "{{.Endpoints.docker.Host}}").Output()
	if err != nil || !bytes.HasPrefix(host, []byte("unix://")) {
		return nil, errors.New("named destinations require a local Unix-socket Docker context")
	}
	return func(args ...string) *exec.Cmd { return docker(append([]string{"--context", dc}, args...)...) }, nil
}

func startLocal(ctx context.Context, name string, spec localTarget) (string, error) {
	docker, err := localDocker(ctx)
	if err != nil {
		return "", err
	}
	dir, err := filepath.Abs(filepath.Join(".migrate", name))
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", err
	}
	sum := sha256.Sum256([]byte(dir))
	project := fmt.Sprintf("migrate-%s-%x", name, sum[:6])
	yaml := strings.NewReplacer("STACK_NAME", project, "EMULATOR_IMAGE", spec.image, "API_PORT", strconv.Itoa(spec.port), "SITE_PORT", strconv.Itoa(spec.port+1)).Replace(localCompose)
	file := filepath.Join(dir, "compose.yaml")
	if err := installConfig(file, yaml, true); err != nil {
		return "", err
	}
	var secret [24]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return "", err
	}
	envFile := filepath.Join(dir, ".env")
	if err := installConfig(envFile, fmt.Sprintf("PG_PASSWORD=%x\n", secret), false); err != nil {
		return "", err
	}
	compose := func(args ...string) *exec.Cmd {
		return docker(append([]string{"compose", "--env-file", envFile, "-p", project, "-f", file}, args...)...)
	}
	fmt.Printf("Local stack configuration: %s (kept after import)\n", file)
	if err := compose("up", "-d", "--no-recreate", "--wait", "--wait-timeout", "120", "aws", "pg").Run(); err != nil {
		return "", err
	}
	const buckets = `set -e; for b in migrate-exports migrate-imports migrate-modules migrate-files migrate-search; do
aws --endpoint-url=http://127.0.0.1:4566 s3api head-bucket --bucket "$b" >/dev/null 2>&1 ||
aws --endpoint-url=http://127.0.0.1:4566 s3api create-bucket --bucket "$b" >/dev/null; done`
	if err := compose("exec", "-T", "aws", "sh", "-c", buckets).Run(); err != nil {
		return "", err
	}
	if err := compose("up", "-d", "--no-recreate", "--wait", "--wait-timeout", "120", "backend").Run(); err != nil {
		return "", err
	}
	key, err := compose("exec", "-T", "backend", "./generate_admin_key.sh").Output()
	return strings.TrimSpace(string(key)), err
}

func runningTenantTarget(ctx context.Context, name string) (string, string, error) {
	docker, err := localDocker(ctx)
	if err != nil {
		return "", "", err
	}
	file := filepath.Join(".migrate", name, "compose.yaml")
	// Inspect the existing stack only; never up, recreate or install app code.
	compose := func(args ...string) (string, error) {
		out, err := docker(append([]string{"compose", "-f", file}, args...)...).Output()
		return strings.TrimSpace(string(out)), err
	}
	addr, err := compose("port", "backend", "3210")
	if err != nil || !strings.HasPrefix(addr, "127.0.0.1:") {
		return "", "", errors.New("tenant mode needs a running local destination with its adapter installed")
	}
	to, err := deploymentOrigin("http://" + addr)
	if err != nil {
		return "", "", err
	}
	key, err := compose("exec", "-T", "backend", "./generate_admin_key.sh")
	return to, key, err
}

func installConfig(path, content string, compare bool) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		st, err := os.Lstat(path)
		if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0077 != 0 {
			return fmt.Errorf("refusing non-private or non-regular destination config: %s", path)
		}
		stored, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if compare && string(stored) != content {
			return fmt.Errorf("refusing to overwrite changed destination configuration: %s", path)
		}
		if !compare {
			// Only accept the single password assignment we generated; Compose
			// env files can also contain configuration and interpolation.
			password, ok := strings.CutPrefix(strings.TrimSuffix(string(stored), "\n"), "PG_PASSWORD=")
			decoded, err := hex.DecodeString(password)
			if !ok || err != nil || len(decoded) != 24 {
				return fmt.Errorf("invalid local credential file: %s", path)
			}
		}
		return nil
	}
	if err != nil {
		return err
	}
	_, writeErr := f.WriteString(content)
	return errors.Join(writeErr, f.Close())
}
