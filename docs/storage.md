# Local destinations and object storage

`m2sh convex --from URL --to localstack` imports a **whole Convex snapshot** into a self-hosted backend. A positional ZIP argument handles **Convex files only**. `m2sh storage` is independent: it copies external objects without deploying code, importing database rows or changing traffic.

## Cloudflare R2 to Google Cloud Storage

Run the built CLI on an authorized cloud runner in the intended data region. This command does not require a Convex deployment key or a running `m2sh convex` stage. It reads R2 and writes only to the selected GCS bucket.

1. Inject **bucket-scoped, read-only** `R2_ACCESS_KEY_ID` and `R2_SECRET_ACCESS_KEY` from your secret manager. Provide `R2_ACCOUNT_ID` (32 lowercase hex digits) and `R2_BUCKET`. The client uses the standard `<account>.r2.cloudflarestorage.com` endpoint, never an ambient AWS profile.
2. Give the runner Google Application Default Credentials, preferably an attached service account or workload identity. It needs `resourcemanager.projects.get`, `storage.buckets.get`, and `storage.objects.get` / `storage.objects.list`. For apply add `storage.objects.create` and, for a new bucket, `storage.buckets.create`. No object deletion or replacement permission is needed. Check inherited project IAM before putting sensitive files in the bucket.
3. Set `M2SH_GCP_PROJECT` and `M2SH_GCP_REGION`, or pass `--gcp-project` and `--region`. Choose an explicit selection below. **Omitting both `--prefix` and `--manifest` selects the entire source bucket.**

```sh
export M2SH_GCP_PROJECT=example-project
export M2SH_GCP_REGION=us-central1
export R2_BUCKET=example-source

# Read-only inventory; no bucket creation, object uploads or content checks.
m2sh storage migrate --from r2 --to gcs --stage rehearsal --prefix 'uploads/'

# Review the account, bucket, count, bytes and costs before applying.
m2sh storage migrate --from r2 --to gcs --stage rehearsal --prefix 'uploads/' --apply

# Independently download and hash both sides. Never writes to either service.
m2sh storage verify --stage rehearsal --prefix 'uploads/'
```

The default target is `gs://m2sh-<project>-<stage>-r2`. Use `--bucket NAME` to override it. `--apply` creates a missing bucket with versioning, uniform bucket-level access, enforced public access prevention, and the `m2sh-stage=<stage>` label. Existing buckets must have the expected owner, region, label and access controls. The CLI does not reconfigure existing buckets. Neither service needs a public read policy.

### Copy only referenced objects

For a migration tied to an app snapshot, replace `--prefix 'uploads/'` in **all three commands** with `--manifest /private/refs.jsonl`. Prepare this private input from the app's approved file inventory, not from untrusted client parameters. Each line names an exact R2 key, byte count, and hex SHA-256. For example, the hash below is for an empty object:

```json
{"key":"uploads/example.txt","size":0,"sha256":"e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"}
```

Identical references are deduplicated. Missing objects, inconsistent references, size mismatches, and empty selections fail. Manifest mode lists source metadata but downloads only selected objects. It ignores unrelated destination objects. Whole-bucket and prefix mode reject unexpected keys in the selected destination scope. Keep this manifest and any working data out of Git and CI artifacts.

### Verification and recovery

- Keys are preserved, including the prefix. Reads are conditional on the listed R2 ETag; it is **not** treated as a content hash. Each missing object is SHA-256 checked against any manifest before upload. The CLI supplies CRC32C on upload and reads back the pinned GCS generation for a byte-count and SHA-256 comparison. It also compares content type (default `application/octet-stream`), encoding, language, disposition, explicit cache control and user metadata. It does not copy ACLs, object version history, lifecycle rules or signed URLs.
- Uploads are create-only. On interruption, rerun the **same command and selection**. Completed objects are verified, not overwritten. An unfinished object may restart from byte zero. On a conflict, investigate the reported key hash privately or use a fresh destination; never delete production files to force a pass. The CLI re-lists R2 after transfer to detect drift; it does not freeze writers or synchronize later changes.
- `--workers` defaults to 4 (1–16). Each active upload needs encrypted scratch space in `TMPDIR` for one full object. The temporary file is unlinked immediately after opening; use a Unix runner. Large objects use 8 MiB upload chunks. Inventory memory scales with object count. Each object has a one-hour timeout. Verification downloads the selected bytes again and can incur request, storage and network charges.
- A pass proves the selected **object copy**, not application behavior. If an app binds references to an R2 bucket or deployment, configure its destination-only storage adapter separately. Verify original IDs, authorization, signed downloads, uploads and tenant isolation before switching any client. Never give a rehearsal app production R2 write credentials.

## Local destinations

Build the CLI as in the [quickstart](../README.md#quickstart). Install Docker with Compose v2 and put `convex` on `PATH`. Set `MIGRATE_SOURCE_KEY` for your source. No AWS account or target key is needed.

```sh
./m2sh convex --from "$SOURCE_CONVEX_URL" --to localstack
./m2sh convex --from "$SOURCE_CONVEX_URL" --to localstack --apply
```

The first command is offline. The second downloads documents **and files** from the specified source; use a machine authorized to retain them. After export, `m2sh` starts or reuses real Convex and PostgreSQL containers plus an emulator for S3. It does not provision EC2 or RDS.

| `--to` | Local Convex API | Local state directory |
| --- | --- | --- |
| `localstack` | `http://127.0.0.1:13210` | `.migrate/localstack/` |
| `ministack` | `http://127.0.0.1:23210` | `.migrate/ministack/` |

The stack stays up after import, even if import fails. Use the same working directory on subsequent runs. Keep `.migrate/` private; it contains local secrets. PostgreSQL and emulator ports aren’t published. Deploy your application functions and auth configuration separately.

To check the stack, run `docker compose -f .migrate/localstack/compose.yaml ps`. If you need the local deployment’s admin key to deploy your app, run `docker compose -f .migrate/localstack/compose.yaml exec -T backend ./generate_admin_key.sh` privately. Substitute `ministack` for that destination.

**Destructive cleanup:** only when you intend to discard the local copy, run `docker compose -f .migrate/localstack/compose.yaml down -v`. It removes that stack’s containers and volumes, not the source. Emulator storage is not a backup.

For a synthetic test, run `python3 tests/convex_postgres_smoke.py --to localstack` (or `--to ministack`) from the repository root with a built `./m2sh`, local Docker, Node.js, and npm. The test creates and removes its own stacks; the named destination’s ports must be free.

## File-only migration to AWS S3

Start with a Convex export ZIP made with `--include-file-storage`. Run from the repository root:

```sh
./m2sh convex snapshot.zip
```

This checks each root-component `_storage` metadata row against its file’s size and SHA-256. Missing or unlisted blobs, an empty selection, checksum mismatches, and files over 64 MiB fail preflight. No AWS credentials or OpenTofu are needed to inspect the ZIP.

To copy the files, install OpenTofu 1.9+, select the intended AWS profile and region, and run:

```sh
./m2sh convex --apply snapshot.zip
./m2sh convex --verify-only snapshot.zip
```

`--apply` uses [`infra/aws`](../infra/aws/main.tf) to provision a dedicated, encrypted, versioned S3 bucket with public access blocked. Review the OpenTofu plan; applying can incur charges. Keep its state private and reuse it on retries. To isolate another migration, copy the module to a fresh directory and pass `--infra <directory>`.

Keys are `convex/<storage-id>`. A retry checks existing objects instead of overwriting them. Verification compares S3’s stored SHA-256, size, and content type against the snapshot. A mismatch exits nonzero with the first failing key and the count verified so far. `--verify-only` does not upload files or apply infrastructure. This check does not cover database rows, newer writes, or application cutover.
