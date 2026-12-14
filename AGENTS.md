# Repository guide

- `migrate convex --from ... --to ...` always uses the specified source deployment. The destination is `localstack`, `ministack`, or an existing self-hosted Convex URL. The AWS target is self-hosted Convex on EC2 backed by RDS PostgreSQL. The separate positional ZIP mode copies only file storage to S3.
- Keep export parsing in `internal/export` and the OpenTofu module in `infra/aws`.
- Run `go test -race ./...`, `go vet ./...`, and `tofu -chdir=infra/aws fmt -check`.
- Do not commit exports, state, or credentials. Never run a live apply as a test.
- For the database path, use `tests/convex_postgres_smoke.py` with a built `./migrate` and local Docker; no hosted accounts are needed.
- Tenant handoff is opt-in. Never fall back from a tenant request to a whole-deployment snapshot or random proxy weights. Test with `python3 tests/tenant_smoke.py`, which leaves any existing Wiza/LocalStack stack alone.
