# Local destinations and S3 file copies

These are two different operations: `--from URL --to localstack` imports a **whole Convex snapshot** into a self-hosted backend, whereas a positional ZIP argument handles **files only**.

## Local destinations

Build the CLI as in the [quickstart](../README.md#quickstart). Install Docker with Compose v2 and put `convex` on `PATH`. Set `MIGRATE_SOURCE_KEY` for your source. No AWS account or target key is needed.

```sh
./migrate convex --from "$SOURCE_CONVEX_URL" --to localstack
./migrate convex --from "$SOURCE_CONVEX_URL" --to localstack --apply
```

The first command is offline. The second downloads documents **and files** from the specified source; use a machine authorized to retain them. After export, `migrate` starts or reuses real Convex and PostgreSQL containers plus an emulator for S3. It does not provision EC2 or RDS.

| `--to` | Local Convex API | Local state directory |
| --- | --- | --- |
| `localstack` | `http://127.0.0.1:13210` | `.migrate/localstack/` |
| `ministack` | `http://127.0.0.1:23210` | `.migrate/ministack/` |

The stack stays up after import, even if import fails. Use the same working directory on subsequent runs. Keep `.migrate/` private; it contains local secrets. PostgreSQL and emulator ports aren’t published. Deploy your application functions and auth configuration separately.

To check the stack, run `docker compose -f .migrate/localstack/compose.yaml ps`. If you need the local deployment’s admin key to deploy your app, run `docker compose -f .migrate/localstack/compose.yaml exec -T backend ./generate_admin_key.sh` privately. Substitute `ministack` for that destination.

**Destructive cleanup:** only when you intend to discard the local copy, run `docker compose -f .migrate/localstack/compose.yaml down -v`. It removes that stack’s containers and volumes, not the source. Emulator storage is not a backup.

For a synthetic test, run `python3 tests/convex_postgres_smoke.py --to localstack` (or `--to ministack`) from the repository root with a built `./migrate`, local Docker, Node.js, and npm. The test creates and removes its own stacks; the named destination’s ports must be free.

## File-only migration to AWS S3

Start with a Convex export ZIP made with `--include-file-storage`. Run from the repository root:

```sh
./migrate convex snapshot.zip
```

This checks each root-component `_storage` metadata row against its file’s size and SHA-256. Missing or unlisted blobs, an empty selection, checksum mismatches, and files over 64 MiB fail preflight. No AWS credentials or OpenTofu are needed to inspect the ZIP.

To copy the files, install OpenTofu 1.9+, select the intended AWS profile and region, and run:

```sh
./migrate convex --apply snapshot.zip
./migrate convex --verify-only snapshot.zip
```

`--apply` uses [`infra/aws`](../infra/aws/main.tf) to provision a dedicated, encrypted, versioned S3 bucket with public access blocked. Review the OpenTofu plan; applying can incur charges. Keep its state private and reuse it on retries. To isolate another migration, copy the module to a fresh directory and pass `--infra <directory>`.

Keys are `convex/<storage-id>`. A retry checks existing objects instead of overwriting them. Verification compares S3’s stored SHA-256, size, and content type against the snapshot. A mismatch exits nonzero with the first failing key and the count verified so far. `--verify-only` does not upload files or apply infrastructure. This check does not cover database rows, newer writes, or application cutover.
