import assert from "node:assert/strict";
import { execFile } from "node:child_process";
import { promisify } from "node:util";
import { ConvexClient } from "convex/browser";
import { anyApi } from "convex/server";

const { CONVEX_SELF_HOSTED_URL: cloud, M2SH_SITE_URL: site } = process.env;
if (!cloud || !site || !process.env.CONVEX_SELF_HOSTED_ADMIN_KEY) {
  throw Error("Set CONVEX_SELF_HOSTED_URL, M2SH_SITE_URL and CONVEX_SELF_HOSTED_ADMIN_KEY for the rehearsal stage");
}
const run = promisify(execFile);
const call = async (name, args) => {
  const { stdout } = await run("./node_modules/.bin/convex", ["run", `probe:${name}`, JSON.stringify(args)], {timeout: 30000});
  return stdout.trim() ? JSON.parse(stdout) : null;
};
assert.equal(await (await fetch(new URL("/m2sh-probe", site), {signal: AbortSignal.timeout(8000)})).text(), "m2sh site ready");
let [id, file] = process.argv.slice(2);
if (!id && !file) {
  id = await call("create", {});
  file = await call("store", {});
  const client = new ConvexClient(cloud);
  let timer;
  try {
    await new Promise((resolve, reject) => {
      timer = setTimeout(() => reject(Error("subscription timed out")), 30000);
      client.onUpdate(anyApi.probe.read, {id}, value => {
        if (value === "before") call("update", {id}).catch(reject);
        if (value === "after") resolve();
      }, reject);
    });
  } finally {
    clearTimeout(timer);
    await client.close();
  }
}
assert.equal(await call("read", {id}), "after");
assert.equal(await call("readFile", {id: file}), "m2sh rehearsal");
console.log(JSON.stringify({id, file}));
