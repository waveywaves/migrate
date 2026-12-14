package main

import (
	"bytes"
	"context"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"text/template"
	"time"
)

//go:embed envoy.yaml.tmpl
var proxyTemplate string

type proxyOrigin struct {
	Name, Authority, Host string
	Port, Weight          int
	IP, TLS               bool
}

func runProxy(args []string) error {
	f := flag.NewFlagSet("convex proxy", flag.ContinueOnError)
	source := f.String("from", "", "source Convex origin")
	target := f.String("to", "", "target Convex origin, localstack, or ministack")
	weight := f.Int("target-percent", 0, "target share of new requests/handshakes, from 0 to 100")
	listen := f.String("listen", "127.0.0.1:8080", "listener IP:port; non-loopback requires TLS")
	cert := f.String("tls-cert", "", "listener certificate chain PEM")
	key := f.String("tls-key", "", "listener private key PEM")
	ca := f.String("ca-bundle", "", "trusted PEM roots for HTTPS origins (default: system CA bundle)")
	admin := f.String("admin-socket", "", "optional new admin Unix socket in a private directory")
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 || *weight < 0 || *weight > 100 {
		return errors.New("expected flags only and --target-percent between 0 and 100")
	}
	host, rawPort, err := net.SplitHostPort(*listen)
	port, portErr := strconv.Atoi(rawPort)
	ip := net.ParseIP(host)
	if err != nil || ip == nil || portErr != nil || port < 1 || port > 65535 {
		return errors.New("--listen must be a numeric IP and port 1–65535")
	}
	if (*cert == "") != (*key == "") || (!ip.IsLoopback() && *cert == "") {
		return errors.New("supply both --tls-cert and --tls-key; plaintext listeners must be loopback")
	}
	if *admin != "" {
		dir, err := os.Stat(filepath.Dir(*admin))
		if !filepath.IsAbs(*admin) || err != nil || !dir.IsDir() || dir.Mode().Perm()&0077 != 0 {
			return errors.New("--admin-socket requires an absolute path in a private directory (0700)")
		}
		if _, err := os.Lstat(*admin); !errors.Is(err, os.ErrNotExist) {
			return errors.New("--admin-socket path must not exist")
		}
	}
	if spec, ok := localTargets[*target]; ok {
		*target = fmt.Sprintf("http://127.0.0.1:%d", spec.port)
	}
	var origins []proxyOrigin
	for i, raw := range []string{*source, *target} {
		origin, err := deploymentOrigin(raw)
		if err != nil {
			return err
		}
		u, err := url.Parse(origin)
		if err != nil {
			return err
		}
		tls := u.Scheme == "https"
		p := 80
		if tls {
			p = 443
			if *ca == "" {
				for _, path := range []string{"/etc/ssl/certs/ca-certificates.crt", "/etc/pki/tls/certs/ca-bundle.crt", "/etc/ssl/cert.pem"} {
					if st, err := os.Stat(path); err == nil && st.Mode().IsRegular() {
						*ca = path
						break
					}
				}
				if *ca == "" {
					return errors.New("no system CA bundle found; supply --ca-bundle")
				}
			}
		}
		if u.Port() != "" {
			p, err = strconv.Atoi(u.Port())
			if err != nil || p < 1 || p > 65535 {
				return errors.New("invalid upstream port")
			}
		}
		name, w := "source", 100-*weight
		if i == 1 {
			name, w = "target", *weight
		}
		if i == 1 && origins[0].Authority == u.Host && origins[0].TLS == tls {
			return errors.New("source and target must differ")
		}
		localHost := u.Hostname() == "localhost" || net.ParseIP(u.Hostname()).IsLoopback()
		if p == port && (u.Hostname() == host || ((ip.IsUnspecified() || ip.IsLoopback()) && localHost)) {
			return errors.New("upstream would route back to listener")
		}
		origins = append(origins, proxyOrigin{name, u.Host, u.Hostname(), p, w, net.ParseIP(u.Hostname()) != nil, tls})
	}
	var config bytes.Buffer
	err = template.Must(template.New("envoy").Parse(proxyTemplate)).Execute(&config, map[string]any{
		"Host": host, "Port": port, "Cert": *cert, "Key": *key, "CA": *ca, "Admin": *admin, "Origins": origins,
	})
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cmd := exec.CommandContext(ctx, "envoy", "--config-yaml", config.String(), "--disable-hot-restart")
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 10 * time.Second
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	fmt.Fprintf(os.Stderr, "Starting Envoy on %s: source %d%%, target %d%%. No data replication or DNS changes.\n", *listen, 100-*weight, *weight)
	if err := cmd.Run(); err != nil && ctx.Err() == nil {
		return fmt.Errorf("run Envoy (requires envoy on PATH): %w", err)
	}
	return nil
}
