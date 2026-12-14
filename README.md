# migrate

`migrate convex` copies **root-component file storage from one Convex snapshot to AWS S3**. It never changes Convex or routes application traffic.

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

**Success means every selected file matches the snapshot.** It does not prove that newer writes are present, that a client can still use an old Convex URL, or that reads and writes through an application behave the same. Database tables, component storage, functions, GCP, traffic proxying, and cutover are outside this first migration. Keep Convex serving traffic. A future cutover should account for changes since export, compare reads through the proxy, and retain a route back before switching clients.

### Local checks

```sh
go test -race ./...
go vet ./...
go build -o migrate ./cmd/migrate
python3 tests/storage_smoke.py
```

The smoke test uses the built CLI, local OpenTofu state, a loopback S3 test endpoint, and dummy credentials. It does not provision anything in AWS.
