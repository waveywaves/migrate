# Repository guide

- `migrate convex --from ... --to ...` transfers data between deployments. The AWS target is self-hosted Convex on EC2 backed by RDS PostgreSQL. The positional ZIP mode is separate and copies only file storage to S3.
- Keep export parsing in `internal/export` and the OpenTofu module in `infra/aws`.
- Run `go test -race ./...`, `go vet ./...`, and `tofu -chdir=infra/aws fmt -check`.
- Do not commit exports, state, or credentials. Never run a live apply as a test.
- For the database path, use `tests/convex_postgres_smoke.py` with a built `./migrate` and local Docker; no hosted accounts are needed.
