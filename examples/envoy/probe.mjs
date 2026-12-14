import assert from "node:assert/strict";

// The synthetic origins and client share Envoy's isolated loopback namespace.
function origin(name, i, cert) { return Bun.serve({
  hostname: i === 0 ? "127.0.0.1" : "::", port: 19001 + i,
  tls: cert ? {cert: Bun.file(`/fixture/${cert}.crt`), key: Bun.file(`/fixture/${cert}.key`)} : undefined,
  fetch(req, server) {
    const expected = i === 0 ? "127.0.0.1:19001" : "target.test:19002";
    if (req.headers.get("host") !== expected) return new Response("wrong upstream Host", {status: 421});
    if (new URL(req.url).pathname === "/version") return new Response("fixture");
    if (new URL(req.url).pathname === "/which") return new Response(name);
    if (!server.upgrade(req)) return new Response("WebSocket required", {status: 426});
  },
  websocket: {message(ws) { ws.send(name); }},
}); }
const servers = [origin("source", 0), origin("target", 1, "good")];

async function admin(path, method = "GET") {
  const res = await fetch(`http://localhost/${path}`, {unix: "/control/admin.sock", method, signal: AbortSignal.timeout(3000)});
  assert.equal(res.status, 200, `${method} ${path}`);
  return res;
}
function next(ws, event) {
  return new Promise((resolve, reject) => {
    const timer = setTimeout(() => reject(new Error(`timed out waiting for ${event}`)), 3000);
    ws.addEventListener(event, e => { clearTimeout(timer); resolve(e); }, {once: true});
  });
}
async function open() {
  const ws = new WebSocket("wss://127.0.0.1:10000/sync");
  await next(ws, "open");
  return ws;
}
async function backend(ws) {
  const reply = next(ws, "message");
  ws.send("ping");
  return (await reply).data;
}
async function sample() {
  const ws = await open();
  try { return await backend(ws); } finally { ws.close(); }
}
function weight(target) {
  return admin(`runtime_modify?rollout.source=${100-target}&rollout.target=${target}`, "POST");
}

async function checkCanary(kind, sampleGroup) {
  const n = 4096;
  const seen = {source: 0, target: 0};
  for (let i = 0; i < n; i++) {
    const id = await sampleGroup();
    assert.ok(Object.hasOwn(seen, id));
    seen[id]++;
  }
  // Random selection, not a quota. Allow six binomial standard deviations.
  const tolerance = 6 * Math.sqrt(n * 0.05 * 0.95);
  assert.ok(Math.abs(seen.target - n * 0.05) <= tolerance, `${kind}: ${seen.target}/${n} went to target`);
  console.log(`${kind}: ${seen.source} source, ${seen.target} target (${(100*seen.target/n).toFixed(2)}%); configured 95/5`);
  return seen;
}

const which = () => fetch("https://127.0.0.1:10000/which", {signal: AbortSignal.timeout(3000)});

try {
  for (let attempt = 0; ; attempt++) {
    try {
      await admin("ready");
      const {stats} = await (await admin("stats?format=json&filter=health_check.success")).json();
      if (!["source","target"].every(n => stats.some(s => s.name === `cluster.${n}.health_check.success` && s.value > 0))) {
        throw new Error("waiting for successful checks of both origins");
      }
      break;
    }
    catch (e) { if (attempt === 299) throw e; await Bun.sleep(100); }
  }
  const seen = await checkCanary("WebSocket upgrades", sample);
  await checkCanary("HTTP requests", async () => (await which()).text());

  await weight(100);
  const pinned = await open();
  try {
    assert.equal(await backend(pinned), "target");
    await weight(0);
    assert.equal(await sample(), "source", "new connection after rollback");
    assert.equal(await backend(pinned), "target", "rollback must not move an open socket");
  } finally { pinned.close(); }
  const {stats} = await (await admin("stats?format=json&filter=upstream_rq_total")).json();
  for (const name of Object.keys(seen)) {
    const counter = stats.find(s => s.name === `cluster.${name}.upstream_rq_total`);
    assert.ok(counter?.value >= seen[name], `missing backend telemetry: ${name}`);
  }
  // A failed target group must not send its requests to the source. Force the
  // selection to make the negative control deterministic, then recover explicitly.
  await servers[1].stop(true);
  await weight(100);
  const failed = await which();
  assert.equal(failed.status, 503, "unreachable selected group must not fall back");
  await failed.text();
  servers[1] = origin("target", 1, "wrong");
  const wrongCert = await which();
  assert.equal(wrongCert.status, 503, "wrong upstream certificate SAN must fail closed");
  await wrongCert.text();
  const tlsStats = await (await admin("stats?format=json&filter=fail_verify_san")).json();
  assert.ok(tlsStats.stats.some(s => s.name === "cluster.target.ssl.fail_verify_san" && s.value > 0), "no target SAN validation failure recorded");
  await weight(0);
  assert.equal(await (await which()).text(), "source");
  console.log("PASS: CLI started Envoy, downstream WSS, upstream TLS/Host, wrong-SAN rejection, 95/5 routing, counters and live rollback");
} finally { for (const server of servers) server.stop(true); }
