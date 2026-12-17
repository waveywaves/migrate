package main

import (
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

//go:embed awsstage/template.yaml
var awsStageTemplate string

type stageAWS struct {
	profile, region, account, stack string
	auth                            authOptions
}

var missingStage = errors.New("CloudFormation stack does not exist")

func (a stageAWS) run(ctx context.Context, dst any, args ...string) error {
	flags := []string{"--profile", a.profile, "--output", "json"}
	if a.region != "" {
		flags = append(flags, "--region", a.region)
	}
	cmd := exec.CommandContext(ctx, "aws", append(flags, args...)...)
	for _, v := range os.Environ() {
		if !strings.HasPrefix(v, "AWS_") || strings.HasPrefix(v, "AWS_CONFIG_FILE=") || strings.HasPrefix(v, "AWS_SHARED_CREDENTIALS_FILE=") {
			cmd.Env = append(cmd.Env, v)
		}
	}
	cmd.Env = append(cmd.Env, "AWS_PAGER=", "AWS_CLI_AUTO_PROMPT=off", "AWS_IGNORE_CONFIGURED_ENDPOINT_URLS=true")
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if args[1] == "describe-stacks" && errors.As(err, &exit) &&
			strings.Contains(string(exit.Stderr), "(ValidationError)") &&
			strings.Contains(string(exit.Stderr), "Stack with id "+a.stack+" does not exist") {
			return missingStage
		}
		// Neither CLI stderr nor the argument list is safe to print.
		return fmt.Errorf("aws %s %s: %w", args[0], args[1], err)
	}
	if text, ok := dst.(*string); ok {
		*text = strings.TrimSpace(string(out))
	} else if dst != nil && json.Unmarshal(out, dst) != nil {
		return fmt.Errorf("invalid aws %s %s response", args[0], args[1])
	}
	return nil
}

func awsStage(ctx context.Context, op, profile, stage, app string, auth authOptions) error {
	a := stageAWS{profile: profile, region: os.Getenv("AWS_REGION"), stack: "m2sh-" + stage, auth: auth}
	if a.region == "" {
		if err := a.run(ctx, &a.region, "configure", "get", "region"); err != nil {
			return fmt.Errorf("set AWS_REGION or configure a profile region: %w", err)
		}
	}
	if profile == "" || !regexp.MustCompile(`^[a-z0-9-]+-\d+$`).MatchString(a.region) {
		return errors.New("explicit AWS profile and valid region required")
	}
	var identity struct{ Account string }
	if err := a.run(ctx, &identity, "sts", "get-caller-identity"); err != nil {
		return err
	}
	a.account = identity.Account
	if !regexp.MustCompile(`^\d{12}$`).MatchString(a.account) {
		return errors.New("invalid STS account")
	}
	fmt.Printf("profile=%q region=%s account=%s stack=%s\n", profile, a.region, a.account, a.stack)
	var cfg struct {
		Account    string
		Parameters map[string]string
	}
	if op == "up" {
		data, err := os.ReadFile(filepath.Join(app, "m2sh."+stage+".json"))
		if err != nil {
			return err
		}
		if err := json.Unmarshal(data, &cfg); err != nil {
			return fmt.Errorf("stage configuration: %w", err)
		}
		if cfg.Account != a.account {
			return errors.New("STS account does not match stage configuration")
		}
	}
	return a.apply(ctx, op, app, cfg.Parameters)
}

type stageStack struct {
	StackId, StackStatus string
	Tags                 []struct{ Key, Value string }
	Outputs              []struct{ OutputKey, OutputValue string }
}

func (a stageAWS) describe(ctx context.Context, id string) (stageStack, error) {
	var result struct{ Stacks []stageStack }
	if err := a.run(ctx, &result, "cloudformation", "describe-stacks", "--stack-name", id); err != nil {
		return stageStack{}, err
	}
	if len(result.Stacks) != 1 || result.Stacks[0].StackId == "" {
		return stageStack{}, errors.New("expected exactly one stack with an ID")
	}
	s := result.Stacks[0]
	fmt.Println("stack status:", s.StackStatus)
	for _, tag := range s.Tags {
		if tag.Key == "m2sh:stage" && tag.Value == a.stack {
			return s, nil
		}
	}
	return stageStack{}, errors.New("refusing stack without matching m2sh:stage tag")
}

func (a stageAWS) change(ctx context.Context, s stageStack, params map[string]string) (string, error) {
	mode, target := "UPDATE", s.StackId
	switch s.StackStatus {
	case "", "REVIEW_IN_PROGRESS":
		mode, target = "CREATE", a.stack
	case "CREATE_COMPLETE", "UPDATE_COMPLETE", "UPDATE_ROLLBACK_COMPLETE":
	default:
		return "", fmt.Errorf("cannot update stack in %s", s.StackStatus)
	}
	if len(params) == 0 {
		return "", errors.New("stage parameters required")
	}
	var inputs []struct{ ParameterKey, ParameterValue string }
	for k, v := range params {
		inputs = append(inputs, struct{ ParameterKey, ParameterValue string }{k, v})
	}
	data, err := json.Marshal(inputs)
	if err != nil {
		return "", err
	}
	var change struct{ Id, StackId string }
	args := []string{"cloudformation", "create-change-set", "--stack-name", target,
		"--change-set-type", mode, "--change-set-name", "m2sh-" + rand.Text(),
		"--capabilities", "CAPABILITY_IAM", "--template-body", awsStageTemplate,
		"--parameters", string(data)}
	// Omit tags on UPDATE to preserve operator-added tags.
	if mode == "CREATE" {
		args = append(args, "--tags", "Key=m2sh:stage,Value="+a.stack)
	}
	if err := a.run(ctx, &change, args...); err != nil {
		return "", err
	}
	if change.Id == "" || change.StackId == "" || (s.StackId != "" && s.StackId != change.StackId) {
		return "", errors.New("missing or unexpected CloudFormation change set identity")
	}
	// The waiter also fails for an empty UPDATE. Inspect this exact plan in both cases.
	wait := a.run(ctx, nil, "cloudformation", "wait", "change-set-create-complete", "--change-set-name", change.Id)
	var plan struct {
		Status, StatusReason, ExecutionStatus string
		Changes                               json.RawMessage
	}
	if err := a.run(ctx, &plan, "cloudformation", "describe-change-set", "--change-set-name", change.Id); err != nil {
		return "", err
	}
	fmt.Printf("change set %s (%s): %s\n", change.Id, mode, plan.Changes)
	empty := mode == "UPDATE" && plan.Status == "FAILED" &&
		(strings.Contains(plan.StatusReason, "didn't contain changes") || strings.Contains(plan.StatusReason, "No updates are to be performed"))
	switch {
	case empty:
		fmt.Println("no infrastructure changes; deploying app only")
	case wait != nil:
		return "", fmt.Errorf("inspect change set %s: %w", change.Id, wait)
	case plan.Status != "CREATE_COMPLETE" || plan.ExecutionStatus != "AVAILABLE" || len(plan.Changes) == 0:
		return "", fmt.Errorf("change set not executable: %s/%s", plan.Status, plan.ExecutionStatus)
	}
	if err := stageApprove(a.account + "/" + a.stack); err != nil {
		return "", err
	}
	if empty {
		return change.StackId, nil
	}
	if err := a.run(ctx, nil, "cloudformation", "execute-change-set", "--change-set-name", change.Id); err != nil {
		return "", err
	}
	return change.StackId, a.run(ctx, nil, "cloudformation", "wait", "stack-"+strings.ToLower(mode)+"-complete", "--stack-name", change.StackId)
}

func (a stageAWS) apply(ctx context.Context, op, app string, params map[string]string) error {
	s, err := a.describe(ctx, a.stack)
	if err != nil && !(op == "up" && errors.Is(err, missingStage)) {
		return err
	}
	if op == "up" {
		id, err := a.change(ctx, s, params)
		if err != nil {
			return err
		}
		s, err = a.describe(ctx, id)
		if err != nil {
			return err
		}
	}
	if s.StackStatus != "CREATE_COMPLETE" && s.StackStatus != "UPDATE_COMPLETE" {
		return fmt.Errorf("stack not ready: %s", s.StackStatus)
	}
	out := make(map[string]string)
	for _, o := range s.Outputs {
		out[o.OutputKey] = o.OutputValue
	}
	cloud, site := out["CloudURL"], out["SiteURL"]
	secret, parameter := out["AdminKeySecretArn"], out["RevisionParameter"]
	origin := regexp.MustCompile(`^https://[a-z0-9.-]+\.[a-z]+$`)
	if !origin.MatchString(cloud) || !origin.MatchString(site) || cloud == site ||
		!regexp.MustCompile(`^arn:aws[a-z-]*:secretsmanager:`+a.region+`:`+a.account+`:secret:[\w/+=.@-]+$`).MatchString(secret) ||
		parameter != "/m2sh/"+a.stack+"/revision" {
		return errors.New("missing or invalid stage outputs")
	}
	fmt.Printf("CloudURL=%s SiteURL=%s\n", cloud, site)
	if op == "status" {
		if err := a.status(ctx, cloud, parameter); err != nil {
			return err
		}
	}
	if op != "up" {
		return a.auth.check(ctx, cloud, site, secret, func(name string) (string, error) {
			var value struct{ SecretString string }
			err := a.run(ctx, &value, "secretsmanager", "get-secret-value", "--secret-id", name)
			return value.SecretString, err
		})
	}
	if cloud != "https://"+params["CloudDomain"] || site != "https://"+params["SiteDomain"] {
		return errors.New("stack origins differ from approved stage")
	}
	var key struct{ SecretString string }
	if err := a.run(ctx, &key, "secretsmanager", "get-secret-value", "--secret-id", secret); err != nil {
		return err
	}
	if strings.TrimSpace(key.SecretString) == "" {
		return errors.New("empty stage admin key")
	}
	revision, err := stageDeploy(ctx, app, cloud, key.SecretString)
	if err != nil {
		return err
	}
	if strings.TrimSpace(revision) == "" {
		return errors.New("deployment returned no revision")
	}
	if err := a.run(ctx, nil, "ssm", "put-parameter", "--name", parameter, "--type", "String", "--overwrite", "--value", revision); err != nil {
		return fmt.Errorf("app deployed but revision not recorded: %w", err)
	}
	fmt.Println("deployed revision:", revision)
	return nil
}

func (a stageAWS) status(ctx context.Context, cloud, parameter string) error {
	var result struct{ Parameter struct{ Value string } }
	err := a.run(ctx, &result, "ssm", "get-parameter", "--name", parameter)
	if err == nil {
		fmt.Printf("revision=%q\n", result.Parameter.Value)
		if strings.TrimSpace(result.Parameter.Value) == "" || result.Parameter.Value == "undeployed" {
			err = errors.New("no confirmed deployment")
		}
	}
	return errors.Join(err, stageHealth(ctx, cloud))
}
