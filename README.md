<div align="center">
  <h1>m2sh</h1>
  <p>Move your data from Convex Cloud to self-hosted Convex.</p>
  <!-- readme-gen:start:badges -->
  <a href="./go.mod"><img alt="Go 1.25 or newer" src="https://img.shields.io/badge/Go-1.25%2B-00ADD8?style=flat-square"></a>
  <!-- readme-gen:end:badges -->
</div>

`m2sh` can run your Convex app on AWS or Google Cloud and, separately, copy documents and stored files from an existing deployment. Your app keeps using Convex. The migration destination is a **Convex backend URL**, not a PostgreSQL connection string.

<!-- readme-gen:start:architecture -->
```mermaid
flowchart LR
    cloud["Convex Cloud"] -->|export snapshot| cli["m2sh"]
    cli -->|import snapshot| target["Self-hosted Convex"]
    target --> db[("PostgreSQL")]
    target --> files[("File storage")]
```
<!-- readme-gen:end:architecture -->

## Quickstart

**Need a destination first?** Use `m2sh convex up` to provision a stage and deploy the app, or `m2sh convex status` to check it. See [Run Convex on Google Cloud or AWS](docs/run-a-stage.md) for the required credentials, cost-bearing resources, and first-run checks. Neither command imports data or switches clients.

**Using Convex Auth?** [Configure Google sign-in](docs/auth.md) with `m2sh convex auth configure`. You can reuse a Google web client during cutover or supply a separate rehearsal client. `m2sh convex status --auth` checks the destination's issuer and signing keys.

Use this path for a **whole-deployment copy into empty destination tables**. If you want to move one tenant while the rest stay on Cloud, start with the [tenant cutover guide](docs/tenant-cutover.md) **instead**.

### 1. Build the CLI and preview the move

You need Git and Go 1.25 or newer. From a terminal:

```sh
git clone https://github.com/waveywaves/migrate-to-selfhost.git
cd migrate-to-selfhost
go build -o m2sh ./cmd/m2sh

# Replace these examples with your deployment origins.
export SOURCE_CONVEX_URL=https://example.convex.cloud
export TARGET_CONVEX_URL=https://convex.example.com
./m2sh convex --from "$SOURCE_CONVEX_URL" --to "$TARGET_CONVEX_URL"
```

Without `--apply`, the command prints `plan only` and makes **no connections**. It checks the URL arguments, not your credentials or the destination’s readiness.

### 2. Prepare the destination

- Start your [self-hosted Convex backend](https://docs.convex.dev/self-hosting) and deploy the matching app functions and schema. Configure authentication, secrets, and durable storage separately; they aren't installed by the snapshot.
- Put the official `convex` executable on `PATH` (tested with `convex@1.41.0`). If it’s installed in your app, add that app’s `node_modules/.bin` directory to `PATH`.
- Supply both keys through your environment or secret manager. Don't put them in URLs or commit them.

| Variable | Credential |
| --- | --- |
| `MIGRATE_SOURCE_KEY` | Deployment key for the specific Convex Cloud source, not a project-wide or preview-creation key |
| `MIGRATE_TARGET_KEY` | Admin key for the self-hosted Convex destination |

On AWS, the stage runs Convex on EC2 with RDS PostgreSQL and S3. On Google Cloud, it runs on Compute Engine with Cloud SQL PostgreSQL and a persistent disk. The snapshot command itself does not provision either destination.

### 3. Copy and verify

```sh
./m2sh convex --from "$SOURCE_CONVEX_URL" --to "$TARGET_CONVEX_URL" --apply
```

The CLI exports a fresh snapshot, including file storage, then imports it without appending to or replacing nonempty tables. On success it prints:

```text
snapshot imported; verify through the application before cutover; traffic unchanged
```

Point a **test client** at the destination. Read a known document by its original Convex ID and retrieve a known file by its storage ID; compare the document fields and file contents with the source. A successful import does **not** switch clients or copy writes made after the snapshot. Before a writable cutover, pause source writes for the final copy or use the tenant workflow.

## Other workflows

| I want to… | Start here |
| --- | --- |
| Move one tenant and know which backend may accept writes | [Tenant preparation, cutover, and status](docs/tenant-cutover.md) · [Recovery](docs/tenant-cutover.md#recovery) |
| Put one HTTP/WebSocket endpoint in front of two deployments | [Envoy routing, metrics, and weight rollback](docs/envoy.md) |
| Rehearse locally with LocalStack or MiniStack, without an AWS account | [Local destinations](docs/storage.md#local-destinations) |
| Copy files held outside Convex from Cloudflare R2 to Google Cloud Storage | [Plan, migrate, and verify R2 objects](docs/storage.md#cloudflare-r2-to-google-cloud-storage) |
| Copy only files from an existing ZIP to an AWS S3 bucket | [File-only migration](docs/storage.md#file-only-migration-to-aws-s3) |

For a credential-free end-to-end check with synthetic data, build the binary above and run `python3 tests/convex_postgres_smoke.py` with local Docker, Node.js, and npm installed. It tests a real Convex export and import, then checks that a destination mutation survives a backend restart.
