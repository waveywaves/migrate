# migrate

`migrate convex` copies a snapshot from the Convex deployment you specify to a local destination (`localstack` or `ministack`) or an existing self-hosted Convex URL. For example:

```sh
./migrate convex --from https://YOUR-DEPLOYMENT.convex.cloud --to localstack --apply
```

The intended AWS layout is **Convex Cloud → Convex on EC2 → RDS for PostgreSQL**. Import goes through Convex, not SQL: the backend owns the PostgreSQL tables. A separate file-only S3 mode is available. Neither mode routes traffic.

### Where Envoy fits

```text
Snapshot path (implemented):
  Convex source -> migrate CLI -> self-hosted Convex -> PostgreSQL (documents)
                                                      -> S3 (files/modules)

Traffic path (the proxy command; not deployed to Wiza):
  Wiza client -> stable WSS hostname / TLS -> Envoy -> hosted Convex (source)
                                                    -> Convex on EC2 (target)
```

The CLI is not on the traffic path. Envoy forwards a WebSocket to **one** backend for its lifetime; it does not copy records, relay live changes between databases, or decide whether a write is safe. In AWS the self-hosted runtime, not Envoy, connects to private RDS. Use TLS with certificate and hostname verification to both backends; send the correct origin Host/SNI to Convex Cloud. Keep the Envoy administration endpoint private.

**Use Envoy in place of an ALB.** Build `./migrate` and install the `envoy` executable on the proxy host's `PATH` (tested with 1.40.2). Start the foreground process with the two actual origin URLs:

```sh
./migrate convex proxy --from "$SOURCE_CONVEX_URL" --to "$TARGET_CONVEX_URL" --target-percent 5
```

Point a local test client's **deployment URL at `http://127.0.0.1:8080`**, not at either origin. Envoy now forwards its HTTP requests and WebSocket upgrades; `migrate` just starts and supervises Envoy. `--to localstack` and `--to ministack` select the existing local Convex backends in the proxy's network namespace. This command does not create those deployments, run an import, read admin keys, or change any client automatically. Omit `--target-percent` for source-only routing. Stop with Ctrl-C.

For an actual HTTPS/WSS front door, use `--listen 0.0.0.0:8443 --tls-cert /path/fullchain.pem --tls-key /path/private.pem`. Use a certificate for the **client-facing DNS name**; point clients at that HTTPS URL only when ready. A non-loopback listener requires TLS. Envoy rewrites the upstream Host to the selected origin and verifies HTTPS origins against a CA bundle and their DNS name or IP SAN. `--ca-bundle /path/roots.pem` overrides the system bundle. Keep origin URLs out of public control and put no credentials in them.

This implements the **weighted `forward` action** of an ALB with target-group stickiness off, not an AWS-managed ALB, multi-AZ fleet, WAF, ACME or synchronization service. Envoy health-checks both Convex origins with `GET /version`, even at zero weight. A new request gets one weighted choice; an open WebSocket stays on its backend; another request from the same user can choose differently. There is no cross-group fallback or mirroring. A healthy origin is reachable, not necessarily caught up.

**Live weights and observability:** optionally start with `--admin-socket "$PRIVATE_DIR/envoy.sock"` (create a private `0700` directory first). The admin API is not exposed on TCP. To set or roll back weights without restarting Envoy, update both values together; startup weights return on restart.

```sh
curl --unix-socket "$PRIVATE_DIR/envoy.sock" -X POST 'http://localhost/runtime_modify?rollout.source=95&rollout.target=5'
curl --unix-socket "$PRIVATE_DIR/envoy.sock" 'http://localhost/stats?filter=upstream_rq_total'
curl --unix-socket "$PRIVATE_DIR/envoy.sock" -X POST 'http://localhost/runtime_modify?rollout.source=100&rollout.target=0'
```

Run `sh examples/envoy/smoke.sh` to exercise the real CLI and pinned Envoy with isolated HTTP, HTTPS and WSS origins. No host ports or Wiza credentials are used.

**Production gate:** Envoy weights are not tenant ownership. For a writable tenant cohort, resolve the authenticated tenant **before** the WebSocket upgrade and use a source-only or target-only endpoint, not a random 95/5 listener. See the tenant handoff below. Returning to 100% source does not drain open target sockets or bring target-only writes back. Proxy connection duration is not mutation latency; instrument functions separately.

### Move one tenant, keeping Convex on both sides

This is an opt-in **application adapter** protocol. Convex does not know which rows, shared references, or jobs belong to an agency. Do not point the reference adapter at a real application and assume it covers its schema. `examples/tenant/convex/` is a working example for **one indexed `notes` table**, ordinary JSON values, and one immutable shared `catalog` revision. The example refuses more than 100 rows or a bundle over 128 KiB. It does not migrate blobs, components, authentication configuration, pending jobs, external side effects, or arbitrary cross-tenant relationships.

1. Deploy the matching schema and internal `tenantMove` functions on both deployments. Set `TENANT_MOVE_ROLE` to `source` or `target` and `TENANT_MOVE_PEER` to the exact opposite origin. Preload and validate shared reference data. Start with an **empty destination for the tenant**: this path does not merge a previously imported whole-deployment snapshot.
2. Integrate `assertOwner` **inside every transaction** that reads or mutates tenant-owned data, including mutations invoked by jobs. Derive tenant identity from authenticated membership or the existing document, not from untrusted request parameters. Default source ownership is open; default destination ownership is closed. Fence or drain actions and external side effects separately; an ownership check before an external call is not an atomic fence.
3. A trusted client bootstrap queries `tenantMove:bootstrap` on the source using its authenticated identity. The reference uses an issuer-controlled `org_id` claim and takes no tenant argument. Use the returned URL for the tenant's Convex client; on `paused`, hold work and retry. Re-resolve on reconnect or an ownership rejection. Trusted job dispatchers can call the *internal* `tenantMove:route`; stale jobs must re-resolve and be retried idempotently, not run against both deployments. Existing sockets and queued jobs are **not** automatically redirected or replayed. Keep the source route directory available until clients use an independent directory.
4. To use Envoy, configure `TENANT_SOURCE_ENTRYPOINT` and `TENANT_TARGET_ENTRYPOINT` on the source to **different, fixed-owner** front doors (100% source and 100% target). Otherwise bootstrap returns the deployment URLs. Do not send both cohorts through the same weighted listener.

```sh
# Use an already-running, adapter-equipped destination; no automatic app deployment.
./migrate convex --from "$SOURCE_CONVEX_URL" --to localstack --tenant agency-a --phase prepare --apply
./migrate convex --from "$SOURCE_CONVEX_URL" --to localstack --tenant agency-a --phase cutover --apply
./migrate convex --from "$SOURCE_CONVEX_URL" --to localstack --tenant agency-a --phase status
```

`prepare` copies a bounded tenant snapshot into **staging**, not serving tables. Source writes continue. `cutover` freezes that tenant transactionally, rereads the full tenant, and uses its **final** contents for the native ID-preserving import. This is a brief write pause and rescan, not continuous CDC. Rows deleted since staging are absent; later inserts and edits are included. Other tenants are neither imported nor frozen. The CLI reads the destination back and compares all scoped row fields and the shared dependency. The target adapter rechecks in the same transaction that enables writes. Only then does the source publish the new route.

`status` is read-only; it shows both durable phases, staged row count and the count verified **at activation**, not present-day lag. Omitting `--apply` from `prepare` or `cutover` gives an offline plan. For a named local target the CLI reads its existing Compose project in `.migrate/`; for a URL target set `MIGRATE_TARGET_KEY`. Both require `MIGRATE_SOURCE_KEY`. Only the CLI machine needs the native `convex` executable for import; use the same constraints as database migration below.

**Recovery:** a failed dependency check during preparation leaves the source writable. Once frozen, failures leave the source closed rather than guessing which backend should own writes. If the target is active but route publication failed, rerun `cutover`: it publishes the route without importing again. An ambiguous or partial native append leaves `loading`; a retry verifies already-complete data but never launches a second append. If it does not match, confirm the original import is no longer running and reconcile only the missing/mismatching tenant records under operator supervision before retrying. Do not clear fences, reset a whole table, or point clients back at a source that lacks target-only writes.

**Proof:** `go build -o migrate ./cmd/migrate && python3 tests/tenant_smoke.py` runs two real Convex deployments, PostgreSQL, and an isolated LocalStack S3 service on temporary ports. It exercises post-stage inserts/updates/deletes, a shared-reference mismatch, authenticated bootstrap, background-job fencing, an interrupted publication, and a second tenant remaining on the source. It does not access your normal local destination or a hosted account.

### Database migration

Build with `go build -o migrate ./cmd/migrate`. Install the official Convex CLI (tested with `convex@1.41.0`) and put its executable on `PATH`. Supply `MIGRATE_SOURCE_KEY` (the source deployment's admin/deployment key, not a project or preview-creation key) and `MIGRATE_TARGET_KEY` (self-hosted admin key) through your secret manager, not command arguments.

```sh
./migrate convex --from "$SOURCE_CONVEX_URL" --to "$EC2_CONVEX_URL"
./migrate convex --from "$SOURCE_CONVEX_URL" --to "$EC2_CONVEX_URL" --apply
```

The first command checks the origins offline. `--apply` exports a fresh native ZIP including storage to a private temporary directory, imports it using Convex's default `requireEmpty` mode, and removes the temporary snapshot on normal return. An import that encounters a nonempty destination table fails instead of merging or replacing documents. Do not use this as an incremental sync or rollback.

Before importing, provision the EC2 runtime and RDS database, point the backend's `POSTGRES_URL` at RDS, and deploy the same application code, schema and auth configuration to the destination. Use TLS and private networking for RDS. Convex may also need durable file/module storage on the host or in object storage; RDS alone isn't the whole backend. The current CLI does **not** provision EC2/RDS, check the backing database remotely, deploy functions, copy secrets, drain pending jobs, or replicate writes made after the snapshot. The `infra/aws` module below provisions S3 **only**.

**Local database proof:** with local Docker, Node/npm and a built `./migrate`, run `python3 tests/convex_postgres_smoke.py`. It starts two real Convex backends and a PostgreSQL database, deploys the same synthetic app to both, creates a row through a source mutation, and runs the actual migration CLI. It checks the original ID and creation time, writes a unique value at the destination, finds that value directly in the PostgreSQL data, and reads it through Convex again after restarting the backend. It also checks the source is unchanged and a conflicting reimport fails. No AWS or hosted Convex credentials are needed.

### Copy your Convex deployment to LocalStack or MiniStack

```sh
./migrate convex --from https://YOUR-DEPLOYMENT.convex.cloud --to localstack         # offline plan
./migrate convex --from https://YOUR-DEPLOYMENT.convex.cloud --to localstack --apply
# Or choose a different local destination:
./migrate convex --from https://YOUR-DEPLOYMENT.convex.cloud --to ministack --apply
```

`--from` is the deployment you actually want to export, **not a fixture**. For `--apply`, put `convex` on `PATH`, set **only `MIGRATE_SOURCE_KEY`** for that deployment, and use local Docker with Compose v2. The source key is used only for export. No AWS account or `MIGRATE_TARGET_KEY` is needed. An export may contain sensitive customer files: run this only on a machine authorized to keep a copy.

After a successful source export, the CLI starts or reuses a local stack: real self-hosted Convex, PostgreSQL for documents, and the chosen emulator for S3 file/module storage. It obtains the target key locally and imports without replacing nonempty tables. **The stack stays up after the command exits**, including on an import failure. LocalStack's Convex API is `http://127.0.0.1:13210`; MiniStack's is `http://127.0.0.1:23210`. The emulator and PostgreSQL ports are not published. This does not provision EC2 or RDS.

Configuration and local secrets live under `.migrate/<destination>/` in the directory where you ran the command. Keep this directory private and run repeat commands there. The snapshot contains data, not application code. To use your app with the local data, deploy the matching Convex functions/schema separately, explicitly selecting the local URL and its admin key. To obtain the latter privately, use `docker compose -f .migrate/localstack/compose.yaml exec -T backend ./generate_admin_key.sh` (substitute `ministack` as needed); don't paste it into logs or commit it.

To inspect the stack, run `docker compose -f .migrate/localstack/compose.yaml ps`. When you are finished and **want to discard the local copy**, `docker compose -f .migrate/localstack/compose.yaml down -v` removes its containers and volumes. The original source is unaffected. Treat emulator storage as test data, not a backup: don't count on its blobs surviving destruction or recreation of the emulator. For an isolated regression run, `python3 tests/convex_postgres_smoke.py --to localstack` (or `--to ministack`) creates a real source with synthetic data, exercises the same CLI, checks the result, then removes its test stacks.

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
