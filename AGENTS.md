# Repository guide

- Keep `migrate convex` scoped to root-component file storage until another path is requested.
- Keep export parsing in `internal/export` and the OpenTofu module in `infra/aws`.
- Run `go test -race ./...`, `go vet ./...`, and `tofu -chdir=infra/aws fmt -check`.
- Do not commit exports, state, or credentials. Never run a live apply as a test.
