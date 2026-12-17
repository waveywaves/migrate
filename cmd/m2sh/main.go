package main

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
	"github.com/waveywaves/migrate-to-selfhost/internal/export"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, "failed:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	const usage = `usage: m2sh convex up (--aws-profile PROFILE | --gcp-project PROJECT --region REGION) --stage STAGE --app DIR
   or: m2sh convex auth configure (--aws-profile PROFILE | --gcp-project PROJECT --region REGION) --stage STAGE --provider google [--apply]
   or: m2sh convex status (--aws-profile PROFILE | --gcp-project PROJECT --region REGION) --stage STAGE [--auth]
   or: m2sh convex --from SOURCE_URL --to localstack|ministack|SELF_HOSTED_URL [--apply]
   or: m2sh convex --from SOURCE_URL --to TARGET --tenant ID --phase prepare|cutover|status [--apply]
   or: m2sh convex proxy --from SOURCE_URL --to TARGET [--target-percent 5]
   or: m2sh convex [--apply | --verify-only] [--infra infra/aws] snapshot.zip
   or: m2sh storage migrate --from r2 --to gcs --stage STAGE [--apply]
   or: m2sh storage verify --stage STAGE`
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Println(usage)
		return nil
	}
	if len(args) > 0 && args[0] == "storage" {
		return runStorage(args[1:])
	}
	if len(args) == 0 || args[0] != "convex" {
		return errors.New(usage)
	}
	if len(args) > 1 && args[1] == "proxy" {
		return runProxy(args[2:])
	}
	if len(args) > 1 && args[1] == "auth" {
		if len(args) < 3 || args[2] != "configure" {
			return errors.New("usage: m2sh convex auth configure --help")
		}
		return runStage("auth configure", args[3:])
	}
	if len(args) > 1 && (args[1] == "up" || args[1] == "status") {
		return runStage(args[1], args[2:])
	}
	fs := flag.NewFlagSet("convex", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprintln(os.Stderr, usage); fs.PrintDefaults() }
	apply := fs.Bool("apply", false, "execute the selected migration")
	from := fs.String("from", "", "source Convex deployment origin")
	to := fs.String("to", "", "localstack, ministack, or an existing self-hosted Convex origin")
	tenant := fs.String("tenant", "", "move only this tenant using the installed tenantMove adapter")
	phase := fs.String("phase", "", "tenant operation: prepare, cutover, or status")
	verify := fs.Bool("verify-only", false, "check destination without writing")
	infra := fs.String("infra", "infra/aws", "trusted OpenTofu working directory and state")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	tenantMode := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "tenant" || f.Name == "phase" {
			tenantMode = true
		}
	})
	if tenantMode {
		if fs.NArg() != 0 || *verify || *infra != "infra/aws" {
			return errors.New("tenant mode needs --from, --to, --tenant and --phase")
		}
		return tenantMove(*from, *to, *tenant, *phase, *apply)
	}
	if *from != "" || *to != "" {
		if fs.NArg() != 0 || *verify || *infra != "infra/aws" {
			return errors.New(usage)
		}
		return migrateDatabase(*from, *to, *apply)
	}
	if fs.NArg() != 1 || (*apply && *verify) {
		return errors.New(usage)
	}
	z, err := zip.OpenReader(fs.Arg(0))
	if err != nil {
		return err
	}
	defer z.Close()
	files, err := export.Files(&z.Reader)
	if err != nil {
		return err
	}
	fmt.Printf("preflight: %d source files validated\n", len(files))
	if !*apply && !*verify {
		fmt.Println("dry run: no destination checked or changed")
		return nil
	}
	dir := "-chdir=" + *infra
	if *apply {
		for _, op := range []string{"init", "apply"} {
			cmd := exec.Command("tofu", dir, op)
			cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stderr, os.Stderr
			if err := cmd.Run(); err != nil {
				return fmt.Errorf("tofu %s: %w", op, err)
			}
		}
	}
	out, err := exec.Command("tofu", dir, "output", "-raw", "bucket").Output()
	if err != nil {
		return fmt.Errorf("read bucket from OpenTofu state: %w", err)
	}
	bucket := strings.TrimSpace(string(out))
	if bucket == "" {
		return errors.New("empty bucket in OpenTofu state")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		return err
	}
	client := s3.NewFromConfig(cfg)
	for i, f := range files {
		key := "convex/" + f.ID
		fileCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		err := transfer(fileCtx, client, bucket, f, *apply)
		cancel()
		if err != nil {
			return fmt.Errorf("%d/%d verified; s3://%s/%s: %w", i, len(files), bucket, key, err)
		}
		fmt.Printf("verified %d/%d s3://%s/%s\n", i+1, len(files), bucket, key)
	}
	fmt.Printf("storage verified: %d/%d; traffic unchanged\n", len(files), len(files))
	return nil
}

func transfer(ctx context.Context, client *s3.Client, bucket string, f export.File, apply bool) error {
	key := "convex/" + f.ID
	contentType := f.ContentType
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	if apply {
		var body bytes.Buffer
		if err := f.Copy(&body); err != nil {
			return err
		}
		_, err := client.PutObject(ctx, &s3.PutObjectInput{
			Bucket: &bucket, Key: &key, Body: bytes.NewReader(body.Bytes()),
			IfNoneMatch: aws.String("*"), ChecksumSHA256: &f.SHA256, ContentType: &contentType,
		})
		if err == nil {
			fmt.Printf("copied %s; checking destination\n", f.ID)
		} else {
			var apiErr smithy.APIError
			if !errors.As(err, &apiErr) || apiErr.ErrorCode() != "PreconditionFailed" {
				return fmt.Errorf("upload: %w", err)
			}
			fmt.Printf("already present %s; checking destination\n", f.ID)
		}
	}
	remote, err := client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: &bucket, Key: &key, ChecksumMode: types.ChecksumModeEnabled,
	})
	if err != nil {
		return fmt.Errorf("verify: %w", err)
	}
	if aws.ToString(remote.ChecksumSHA256) != f.SHA256 || remote.ContentLength == nil || *remote.ContentLength != *f.Size || aws.ToString(remote.ContentType) != contentType {
		return errors.New("destination checksum, size, or content type differs; object not overwritten")
	}
	return nil
}
