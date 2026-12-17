package infra

import "embed"

//go:embed gcp/main.tf gcp/startup.sh.tftpl gcp/.terraform.lock.hcl
var GCP embed.FS
