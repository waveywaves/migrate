# Move one tenant

Use a tenant handoff when one tenant needs to move to self-hosted Convex while others keep using Cloud. **Do not run the whole-deployment import first.** The tenant workflow expects the selected tenant’s serving data to be absent on the destination. It can coexist with other tenants there.

## What your app must provide

The CLI cannot infer which rows, files, or jobs belong to a tenant. The [reference adapter](../examples/tenant/convex/) demonstrates the contract for one indexed `notes` table and one immutable shared `catalog` revision. It accepts ordinary JSON data, up to 100 rows and 128 KiB per tenant bundle. It does **not** cover blobs, components, authentication settings, pending jobs, or arbitrary cross-tenant references.

Before using the workflow:

1. Deploy the matching schema and internal `tenantMove` functions on both deployments. Set `TENANT_MOVE_ROLE` to `source` or `target` and `TENANT_MOVE_PEER` to the exact opposite deployment origin. Preload the shared data and check its revision.
2. Check `assertOwner` **inside the same transaction** as every tenant-owned read or write, including mutations invoked by jobs. This is an ownership check, not user authentication. Derive membership from a verified identity or an existing document. Drain or fence external side effects separately.
3. Before opening a client connection, query `tenantMove:bootstrap` on the source. The example derives the tenant from the authenticated, issuer-controlled `org_id`; it doesn’t take a tenant ID from the browser. Use the returned URL. If the state is `paused`, hold work and retry. Resolve again on reconnect or ownership rejection.
4. Have trusted job dispatchers resolve `tenantMove:route` before enqueueing. Retry stale jobs idempotently on the owning backend. Neither open sockets nor queued jobs move automatically. Keep the source routing directory available until clients use an independent one.

If [Envoy](envoy.md) fronts the deployments, set `TENANT_SOURCE_ENTRYPOINT` and `TENANT_TARGET_ENTRYPOINT` to **distinct, fixed-owner** endpoints. Don’t route writable tenant cohorts through a random 95/5 listener.

## Run the handoff

From the repository root, use an already-running destination with the adapter installed. For a self-hosted URL, set `MIGRATE_SOURCE_KEY` and `MIGRATE_TARGET_KEY` as in the [quickstart](../README.md#quickstart). A named local destination reads its existing `.migrate/<destination>/` Compose project and needs only the source key. Put `convex` on `PATH` for the import.

```sh
./migrate convex --from "$SOURCE_CONVEX_URL" --to "$TARGET_CONVEX_URL" --tenant agency-a --phase prepare --apply
./migrate convex --from "$SOURCE_CONVEX_URL" --to "$TARGET_CONVEX_URL" --tenant agency-a --phase cutover --apply
./migrate convex --from "$SOURCE_CONVEX_URL" --to "$TARGET_CONVEX_URL" --tenant agency-a --phase status
```

| Phase | What happens | Who may write? |
| --- | --- | --- |
| `prepare` | Copies a bounded tenant snapshot to staging and checks shared dependencies. | Source |
| `cutover` | Freezes this tenant, rereads its final rows, imports them with original IDs, and compares all scoped fields and the shared dependency. The destination rechecks them transactionally before activation. | Neither during the freeze; target after activation |
| `status` | Reads both durable phases, the staged row count, and the count verified at activation. | No ownership change |

Omit `--apply` from `prepare` or `cutover` for an offline plan. `status` is a live, read-only check. The cutover is a pause and rescan, not continuous replication: post-stage edits and inserts are included, and post-stage deletions are absent. `source=moved destination=active` means the source has published the route. The verified count is historical, not a live lag measurement.

## Recovery

| What you see | What to do |
| --- | --- |
| `prepare` refused a shared dependency | Correct the reference data and retry preparation. The source still owns writes. |
| Source frozen, destination `loading` | Keep the source fenced. A retry verifies an already-complete import; it will not append twice. If the data differs, confirm the original import is no longer running, reconcile only this tenant’s missing or mismatching rows under supervision, then retry. |
| Source frozen, destination `active` | Rerun `cutover`. It publishes the route without reimporting or overwriting target-only writes. |
| Source `moved`, destination `active` | No repeat import is needed. Check the app’s authenticated bootstrap and job dispatch against the new owner. |

Do not clear the fence, replace an entire table, or point clients back to a source missing writes that the target accepted.

**Test it without hosted accounts:** build `./migrate`, then run `python3 tests/tenant_smoke.py` from the repository root with local Docker, Node.js, and npm. The test uses two synthetic tenants and a disposable LocalStack project on temporary ports.
