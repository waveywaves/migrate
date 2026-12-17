# Run a Convex stage

`m2sh convex up` provisions a destination, starts **one real Convex backend**, and deploys your functions and schema. `m2sh convex status` checks that backend. Neither command reads a source deployment, copies data, changes a client URL, or authorizes a tenant cutover.

Use a disposable **preview** first. These commands create billable resources that keep running after the CLI exits. Only deploy an app you trust: its functions, scheduled jobs and HTTP actions can execute on the destination. Configure app auth and secrets separately and disable production integrations for rehearsals.

## Before you start

Build `./m2sh` from the repository root (`go build -o m2sh ./cmd/m2sh`). `--app` points to the **app root** containing a Git-tracked `package.json`, not the `convex/` subdirectory. Install its dependencies first; `up` runs its own `node_modules/.bin/convex`. Start from a clean Git revision; the CLI records that revision only after a successful function deployment. It supplies a private, stage-specific environment file so an app’s old `.env.local` cannot redirect that deployment to Cloud.

## Google Cloud: private rehearsal

Install OpenTofu 1.9+ and the `gcloud` CLI, and sign in. Select a billing-enabled project in which the operator can manage Compute, networks, Cloud SQL, service accounts and IAM bindings, Secret Manager, and service activation. The operator also needs IAP TCP tunnel access and access to the stage’s admin secret. The project ID and region are explicit. No DNS zone is required for the default private stage.

```sh
./m2sh convex up --gcp-project YOUR_PROJECT --region us-central1 \
  --stage preview --app /path/to/your-app
./m2sh convex status --gcp-project YOUR_PROJECT --region us-central1 --stage preview
```

Review the selected account, project, region, and OpenTofu resource changes. Type the requested confirmation **only** if they are correct. `up` applies the reviewed plan, waits for the stage credential, and deploys the app. Closing the prompt does not apply the plan.

The [module](../infra/gcp/main.tf) creates an `e2-standard-2` VM, a Cloud SQL PostgreSQL 16 instance, a 50 GB single-attach disk, a static external address, dedicated network and firewall, service account, and secret. It manages the required project APIs. The external address is for connectivity; **private mode restricts inbound backend ports to Google IAP**, not the public internet. Cloud SQL uses its authenticated proxy; uploaded files, modules, and the instance identity live on the dedicated disk, **not** in Cloud SQL or GCS.

`up` and `status` open private tunnels on `127.0.0.1:3210` (API/WebSockets) and `127.0.0.1:3211` (HTTP actions). Both local ports must be free. The tunnels close when each command exits. For a test client, start these in **two separate terminals** using the instance and zone reported by the CLI:

```sh
gcloud compute start-iap-tunnel INSTANCE_NAME 3210 --project=YOUR_PROJECT --zone=ZONE --local-host-port=127.0.0.1:3210
gcloud compute start-iap-tunnel INSTANCE_NAME 3211 --project=YOUR_PROJECT --zone=ZONE --local-host-port=127.0.0.1:3211
```

Stop those tunnels before invoking `up` or `status` again. For public HTTPS/WSS instead, commit `m2sh.preview.gcp.json` in the app root, for example `{"zone":"us-central1-a","domain":"preview.example.com"}`. Point `cloud.preview.example.com` and `site.preview.example.com` to the static `public_ip` printed by `up`; Caddy needs both DNS records and reachable ports 80/443 to obtain certificates. If DNS wasn’t ready during first deploy, rerun `up` after propagation.

**State and recovery:** preserve the private `~/.m2sh/gcp/<project>/<region>/<stage>/` directory. It holds OpenTofu state and the last local deployment receipt; `status` is not an independent audit of code deployed from other machines. Use a single operator/state owner and never rerun the same project/stage from fresh state. Resource names are project-scoped: use a different stage name for another region. VM replacement incurs downtime. Restore the disk **and** PostgreSQL from coordinated recovery points; Cloud SQL backups alone cannot restore files or identity. Disk snapshots are not scheduled by this preview module.

If startup stops before the key is published, inspect the VM’s startup-script output. Bootstrap checks that the stage IAM database user can create tables in `convex_self_hosted` through the Cloud SQL Auth Proxy. If PostgreSQL rejects schema creation, have the database owner grant `USAGE, CREATE` on the `public` schema **in that database** to the stage IAM database user, then retry startup. Don’t solve a schema grant by opening database ingress.

## AWS: EC2, RDS and S3

Install AWS CLI v2 and configure the named profile with a region. The operator needs CloudFormation, STS, and permissions for the resources in the [stage template](../cmd/m2sh/awsstage/template.yaml), plus permission to read the resulting admin secret and update the revision parameter. Provide an existing VPC, public subnets for the TLS load balancer, private subnets spanning at least two AZs for RDS, outbound HTTPS from the EC2 subnet, and a public Route 53 zone. The two domain names must be distinct and available.

Commit `m2sh.preview.json` in the app root (nonsecret identifiers only):

```json
{
  "account": "111122223333",
  "parameters": {
    "VpcId": "vpc-EXAMPLE",
    "PublicSubnetIds": "subnet-publicA,subnet-publicB",
    "PrivateSubnetIds": "subnet-privateA,subnet-privateB",
    "AvailabilityZone": "us-east-1a",
    "HostedZoneId": "ZEXAMPLE",
    "CloudDomain": "convex-preview.example.com",
    "SiteDomain": "actions-preview.example.com"
  }
}
```

`AvailabilityZone` must match the **first private subnet**. Then run:

```sh
./m2sh convex up --aws-profile my-aws-profile --stage preview --app /path/to/your-app
./m2sh convex status --aws-profile my-aws-profile --stage preview
```

`up` checks STS against the configured account, creates a CloudFormation **change set**, and asks for confirmation before executing it. Declining leaves the change set unexecuted. A no-change infrastructure plan still requires approval before deploying app code. The stage runs one EC2 backend behind TLS and Envoy, with private RDS and five private S3 buckets. Its instance secret survives replacement. A single-attach EBS volume prevents the replacement backend from starting before it can acquire the volume. Never force-detach it from a running host. `status` checks CloudFormation, the recorded revision, and the API without reading the admin key.

## Prove the app works

For a rehearsal without customer data, use [`examples/stage`](../examples/stage/) as the app. It contains a public read of synthetic records, internal-only writes and file operations, and an HTTP action. Install dependencies there with `npm install --no-package-lock`; use Node with WebSocket support for the probe. After `up`, set `CONVEX_SELF_HOSTED_URL` and `M2SH_SITE_URL` to the two stage URLs. Supply `CONVEX_SELF_HOSTED_ADMIN_KEY` privately from the stage’s secret manager; don’t print the value or put it in shell history.

```sh
# Run from the example app directory; no source or migration credentials.
node verify.mjs
# After an operator-controlled replacement, use the two IDs from the first run.
node verify.mjs DOCUMENT_ID FILE_ID
```

The first run creates a synthetic document and file, observes a live subscription update, and calls the site endpoint. The second reads the same IDs without writing. `status` by itself only establishes readiness, not these application-level guarantees. For the Docker-only equivalent, run `M2SH_RUNTIME_TEST=1 go test -v ./cmd/m2sh -run '^TestStageBackendReplacement$'`.

## Stop, recover, or retire

There is intentionally no automatic `down`, restore, traffic switch, or deletion on deployment failure. Fix the reported failure and rerun against the **same state**. If only function deployment failed, the infrastructure still exists and incurs costs. Use the account’s billing and resource inventories to confirm what remains.

Retirement is a separate, destructive operator action: take and test recoverable backups, drain clients and jobs, inspect the provider’s deletion plan, and remove only the intended stage. GCP protects the data disk, secret and database; AWS retains buckets, secrets, and the fencing volume and snapshots the database. Those retained resources can continue to cost money. Do not disable safeguards as part of a rehearsal or assume deleting a VM removes the bill.
