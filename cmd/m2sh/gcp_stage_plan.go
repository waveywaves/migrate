package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/waveywaves/migrate-to-selfhost/infra"
)

type gcpOptions struct {
	Zone   string `json:"zone"`
	Domain string `json:"domain"`
}

var gcpDomain = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)

func (g stageGCP) options(app string) (*gcpOptions, error) {
	var cfg gcpOptions
	data, err := os.ReadFile(filepath.Join(app, "m2sh."+g.stage+".gcp.json"))
	if err == nil {
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		if !json.Valid(data) || !bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) || dec.Decode(&cfg) != nil {
			return nil, errors.New("expected GCP stage JSON object with optional zone and domain")
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if (cfg.Zone != "" && !regexp.MustCompile("^"+regexp.QuoteMeta(g.region)+"-[a-z]$").MatchString(cfg.Zone)) ||
		(cfg.Domain != "" && (!gcpDomain.MatchString(cfg.Domain) || len(cfg.Domain) > 247)) {
		return nil, errors.New("invalid GCP domain or zone outside selected region")
	}
	return &cfg, nil
}

func (g stageGCP) apply(ctx context.Context, app string) (*gcpOptions, error) {
	cfg, err := g.options(app)
	if err != nil {
		return nil, err
	}
	entries, err := infra.GCP.ReadDir("gcp")
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		data, err := infra.GCP.ReadFile("gcp/" + entry.Name())
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(g.dir, entry.Name()), data, 0o600); err != nil {
			return nil, err
		}
	}
	if _, err := g.tofu(ctx, "", "init", "-input=false", "-lockfile=readonly"); err != nil {
		return nil, err
	}
	token, err := g.run(ctx, "auth", "print-access-token")
	if err != nil {
		return nil, err
	}
	if token == "" {
		return nil, errors.New("empty gcloud token")
	}
	tmp, err := os.MkdirTemp(g.dir, "plan-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)
	plan := filepath.Join(tmp, "stage.tfplan")
	if _, err := g.tofu(ctx, token, "plan", "-input=false", "-out="+plan,
		"-var=project_id="+g.project, "-var=region="+g.region, "-var=stage="+g.stage,
		"-var=zone="+cfg.Zone, "-var=domain="+cfg.Domain); err != nil {
		return nil, err
	}
	saved, err := os.ReadFile(plan)
	if err != nil {
		return nil, err
	}
	raw, err := g.tofu(ctx, "", "show", "-json", plan)
	if err != nil {
		return nil, err
	}
	// Never render provider attributes, startup scripts or sensitive values.
	var view struct {
		Resources []struct {
			Address string
			Change  struct{ Actions []string }
		} `json:"resource_changes"`
	}
	if json.Unmarshal(raw, &view) != nil || len(view.Resources) == 0 {
		return nil, errors.New("invalid GCP plan")
	}
	fmt.Printf("plan sha256=%x zone=%s domain=%q app=%q\n", sha256.Sum256(saved), cfg.Zone, cfg.Domain, app)
	for _, r := range view.Resources {
		fmt.Printf("%s %s\n", strings.Join(r.Change.Actions, "/"), r.Address)
	}
	if err := stageApprove(g.project + "/" + g.region + "/" + g.stage); err != nil {
		return nil, err
	}
	current, err := os.ReadFile(plan)
	if err != nil || !bytes.Equal(current, saved) {
		return nil, errors.New("saved GCP plan changed during review")
	}
	if _, err := g.tofu(ctx, token, "apply", "-input=false", plan); err != nil {
		return nil, err
	}
	return cfg, nil
}
