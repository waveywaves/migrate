package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"regexp"
	"syscall"

	"github.com/waveywaves/migrate-to-selfhost/internal/objectcopy"
)

func runStorage(args []string) error {
	const usage = `usage: m2sh storage migrate --from r2 --to gcs --stage STAGE [--apply]
   or: m2sh storage verify --stage STAGE
Use --help after the operation for bucket, scope and project options.`
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Println(usage)
		return nil
	}
	if len(args) == 0 || (args[0] != "migrate" && args[0] != "verify") {
		return errors.New(usage)
	}
	c := objectcopy.Config{Verify: args[0] == "verify"}
	f := flag.NewFlagSet("storage "+args[0], flag.ContinueOnError)
	from, to := "r2", "gcs"
	if !c.Verify {
		from, to = "", ""
		f.BoolVar(&c.Apply, "apply", false, "create the private bucket if absent and copy missing objects; default is a read-only inventory")
	}
	f.StringVar(&from, "from", from, "source provider: r2")
	f.StringVar(&to, "to", to, "destination provider: gcs")
	f.StringVar(&c.Stage, "stage", "", "required destination stage")
	f.StringVar(&c.Project, "gcp-project", os.Getenv("M2SH_GCP_PROJECT"), "Google Cloud project ID")
	f.StringVar(&c.Region, "region", os.Getenv("M2SH_GCP_REGION"), "GCS bucket region")
	f.StringVar(&c.Source, "source-bucket", os.Getenv("R2_BUCKET"), "R2 bucket (default R2_BUCKET)")
	f.StringVar(&c.Bucket, "bucket", "", "destination bucket (default m2sh-PROJECT-STAGE-r2)")
	f.StringVar(&c.Prefix, "prefix", "", "select keys with this exact prefix; it is not stripped")
	f.StringVar(&c.Manifest, "manifest", "", "private JSONL file of exact key, size and sha256 references")
	f.IntVar(&c.Workers, "workers", 4, "parallel object transfers (1-16)")
	if err := f.Parse(args[1:]); err != nil {
		return err
	}
	if f.NArg() != 0 || from != "r2" || to != "gcs" {
		return errors.New(usage)
	}
	// An unset shell variable must not widen a scoped copy to the whole bucket.
	var emptyScope bool
	f.Visit(func(arg *flag.Flag) {
		if (arg.Name == "prefix" || arg.Name == "manifest" || arg.Name == "bucket") && arg.Value.String() == "" {
			emptyScope = true
		}
	})
	if emptyScope {
		return errors.New("empty storage scope or bucket; omit an option rather than passing an empty value")
	}
	if !regexp.MustCompile(`^[a-z]([a-z0-9-]{0,18}[a-z0-9])?$`).MatchString(c.Stage) ||
		!regexp.MustCompile(`^[a-z][a-z0-9-]{4,28}[a-z0-9]$`).MatchString(c.Project) ||
		!regexp.MustCompile(`^[a-z]+-[a-z]+[0-9]+$`).MatchString(c.Region) {
		return errors.New("provide a valid --stage, --gcp-project and --region (or M2SH_GCP_PROJECT and M2SH_GCP_REGION)")
	}
	if c.Bucket == "" {
		c.Bucket = "m2sh-" + c.Project + "-" + c.Stage + "-r2"
	}
	for _, name := range []string{c.Source, c.Bucket} {
		if !regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$`).MatchString(name) {
			return errors.New("expected bucket names of 3-63 lowercase letters, digits or internal hyphens")
		}
	}
	if c.Workers < 1 || c.Workers > 16 || (c.Manifest != "" && c.Prefix != "") {
		return errors.New("use 1-16 workers and at most one of --prefix or --manifest")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return objectcopy.Run(ctx, c)
}
