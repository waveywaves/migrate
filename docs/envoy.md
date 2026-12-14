# Route Convex traffic with Envoy

`migrate convex proxy` starts a foreground Envoy process on the machine where you run it. The app connects to Envoy; Envoy connects to one of the two Convex origins. **It does not import data, provision an edge instance, update DNS, or synchronize writes.**

## Start source-only

Build `./migrate` as in the [quickstart](../README.md#quickstart) and put `envoy` on `PATH` (tested with 1.40.2). From the repository root:

```sh
./migrate convex proxy --from "$SOURCE_CONVEX_URL" --to "$TARGET_CONVEX_URL"
```

Point a **local test client** at `http://127.0.0.1:8080`. The default is 100% source. `--to localstack` or `--to ministack` selects an existing local Convex backend reachable from the proxy’s network namespace. Stop the process with Ctrl-C.

For a non-loopback listener, supply `--listen 0.0.0.0:8443 --tls-cert /path/fullchain.pem --tls-key /path/private.pem`. The certificate must cover the **client-facing** DNS name. Envoy rewrites the upstream Host and verifies HTTPS origin certificates and names. To use private roots, pass `--ca-bundle /path/roots.pem`.

## Change a split and observe it

`--target-percent 5` sets a 95/5 split on startup. This models an ALB [weighted forward action](https://docs.aws.amazon.com/elasticloadbalancing/latest/application/rule-action-types.html#forward-actions) without target-group stickiness. Each new HTTP request or WebSocket upgrade gets one selection. An open socket stays on its backend; a reconnect can choose the other one. An unhealthy target does not silently send its requests to the source.

For live changes, start Envoy with `--admin-socket "$PRIVATE_DIR/envoy.sock"`, where `PRIVATE_DIR` is an absolute, private (`0700`) directory. The management interface is not exposed over TCP.

```sh
curl --unix-socket "$PRIVATE_DIR/envoy.sock" -X POST 'http://localhost/runtime_modify?rollout.source=95&rollout.target=5'
curl --unix-socket "$PRIVATE_DIR/envoy.sock" 'http://localhost/stats?filter=upstream_rq_total'
curl --unix-socket "$PRIVATE_DIR/envoy.sock" -X POST 'http://localhost/runtime_modify?rollout.source=100&rollout.target=0'
```

Update both weights together. A process restart restores the startup weights. Compare backend counters, failed handshakes, and reconnects to your baseline. Both origins receive `GET /version` health checks, including at zero weight. Reachability does not establish data parity, and socket duration is not mutation latency.

**Rolling routing back is not rolling data back.** Setting the target weight to zero does not move open sockets or recover target-only writes. For writable customers, use [tenant ownership](tenant-cutover.md), not a random percentage of connections.

**Local test:** `sh examples/envoy/smoke.sh` from the repository root tests HTTPS, WebSockets, live weight changes and certificate rejection with synthetic origins.
