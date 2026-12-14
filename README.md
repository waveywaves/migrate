# migrate

`migrate convex` transfers a snapshot from a **running Convex deployment** to an **existing self-hosted Convex backend**. The intended AWS layout is **Convex Cloud → Convex on EC2 → RDS for PostgreSQL**. Import goes through Convex, not SQL: the backend owns the PostgreSQL tables. A separate file-only S3 mode is available. Neither mode routes traffic.

### Database migration

Build with `go build -o migrate ./cmd/migrate`. Install the official Convex CLI (tested with `convex@1.41.0`) and put its executable on `PATH`. Supply `MIGRATE_SOURCE_KEY` (the source deployment's admin/deployment key, not a project or preview-creation key) and `MIGRATE_TARGET_KEY` (self-hosted admin key) through your secret manager, not command arguments.

```sh
./migrate convex --from "$SOURCE_CONVEX_URL" --to "$EC2_CONVEX_URL"
./migrate convex --from "$SOURCE_CONVEX_URL" --to "$EC2_CONVEX_URL" --apply
```

The first command checks the origins offline. `--apply` exports a fresh native ZIP including storage to a private temporary directory, imports it using Convex's default `requireEmpty` mode, and removes the temporary snapshot on normal return. An import that encounters a nonempty destination table fails instead of merging or replacing documents. Do not use this as an incremental sync or rollback.

Before importing, provision the EC2 runtime and RDS database, point the backend's `POSTGRES_URL` at RDS, and deploy the same application code, schema and auth configuration to the destination. Use TLS and private networking for RDS. Convex may also need durable file/module storage on the host or in object storage; RDS alone isn't the whole backend. The current CLI does **not** provision EC2/RDS, check the backing database remotely, deploy functions, copy secrets, drain pending jobs, or replicate writes made after the snapshot. The `infra/aws` module below provisions S3 **only**.

**Local database proof:** with local Docker, Node/npm and a built `./migrate`, run `python3 tests/convex_postgres_smoke.py`. It starts two real Convex backends and a PostgreSQL database, deploys the same synthetic app to both, creates a row through a source mutation, and runs the actual migration CLI. It checks the original ID and creation time, writes a unique value at the destination, finds that value directly in the PostgreSQL data, and reads it through Convex again after restarting the backend. It also checks the source is unchanged and a conflicting reimport fails. No AWS or hosted Convex credentials are needed.

### Optional: file-only migration to S3

From the checkout, build with Go 1.25+ and check a local export. No cloud credentials, OpenTofu, or AWS CLI are needed for this step:

```sh
go build -o migrate ./cmd/migrate
./migrate convex snapshot.zip
```

Use a Convex ZIP exported with `--include-file-storage`. Preflight pairs each `_storage/documents.jsonl` row with its blob and checks the size and SHA-256 before doing anything in AWS. Files larger than 64 MiB, missing blobs, mismatches, and an empty selection fail preflight.

### Copy and verify

Install OpenTofu 1.9+ and select the intended AWS credentials and region (for example, `AWS_PROFILE` and `AWS_REGION`). Run from the checkout:

```sh
./migrate convex --apply snapshot.zip
./migrate convex --verify-only snapshot.zip
```

`--apply` initializes `infra/aws`, shows the OpenTofu plan, and prompts for approval when infrastructure changes. The module creates a dedicated bucket with public access blocked. Keep the OpenTofu state private and reuse it for retries. Applying can incur AWS charges. To isolate another migration, copy the module into a fresh directory and pass `--infra <directory>`; only use trusted configuration.

Each file is stored under `convex/<storage-id>`. Uploads are conditional: a retry will check an existing object rather than overwrite it. After each upload or skip, the CLI asks S3 for the object's stored SHA-256, size, and content type. A mismatch or missing object exits nonzero and names the first failing key and the number verified so far. `--verify-only` performs those destination checks without writing any objects or applying infrastructure.

**S3 verification means every selected file matches the snapshot.** It does not prove that newer writes are present, that a client can still use an old Convex URL, or that reads and writes through an application behave the same. Keep the source serving traffic until application checks and a cutover plan cover those differences.

### Local checks

```sh
go test -race ./...
go vet ./...
go build -o migrate ./cmd/migrate
python3 tests/storage_smoke.py
```

The smoke test uses the built CLI, local OpenTofu state, a loopback S3 test endpoint, and dummy credentials. It does not provision anything in AWS.
