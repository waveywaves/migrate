"""Export a real Convex deployment and verify its data through a PostgreSQL-backed one."""

import json
import os
import secrets
import socket
import subprocess
import tempfile
import time
from contextlib import ExitStack
from pathlib import Path
from urllib.request import urlopen


ROOT = Path(__file__).resolve().parents[1]
BACKEND = "ghcr.io/convex/convex-backend@sha256:2b4141b902e6557e4f238f0dd40d2cd5ab77f5094995d4d0339570a186549bf4"
PG = "postgres@sha256:a902560563d3a5661228585f53474c5065e7f273b21ffd77e555a8b5682c5690"
NOTES = """
import { mutationGeneric as mutation, queryGeneric as query } from "convex/server";
import { v } from "convex/values";
export const create = mutation({args:{}, handler: ctx => ctx.db.insert("notes",{text:"original"})});
export const get = query({args:{id:v.id("notes")}, handler: (ctx,{id}) => ctx.db.get(id)});
export const change = mutation({args:{id:v.id("notes"),text:v.string()}, handler: (ctx,{id,text}) => ctx.db.patch(id,{text})});
"""


def command(*args, env=None, cwd=None):
    p = subprocess.run(args, env=env, cwd=cwd, text=True, capture_output=True, timeout=180)
    if p.returncode:
        raise RuntimeError(f"{Path(args[0]).name}: {p.stderr[-2000:]}")
    return p.stdout.strip()


def wait(check):
    for _ in range(90):
        try:
            if check():
                return
        except (OSError, RuntimeError):
            pass
        time.sleep(1)
    raise RuntimeError("local backend/database did not become ready")


def main():
    context = command("docker", "context", "show")
    endpoint = command("docker", "context", "inspect", context, "--format", "{{.Endpoints.docker.Host}}")
    if not endpoint.startswith("unix://") or os.getenv("DOCKER_HOST"):
        raise RuntimeError("select a local Unix-socket Docker context and unset DOCKER_HOST")
    docker = ["docker", "--context", context]
    with tempfile.TemporaryDirectory() as temp, ExitStack() as cleanup:
        root = Path(temp)
        (root / "convex").mkdir()
        (root / "convex/notes.js").write_text(NOTES)
        (root / "package.json").write_text('{"type":"module","dependencies":{"convex":"1.41.0"}}')
        command("npm", "install", "--no-audit", "--no-fund", cwd=root)
        env = {"PATH": str(root / "node_modules/.bin") + ":" + os.environ["PATH"], "HOME": temp, "CI": "1"}
        net = "migrate-test-" + secrets.token_hex(5)
        # Docker does not publish host ports on an internal-only bridge.
        # Only Convex's API ports are published, and only on loopback.
        command(*docker, "network", "create", net)
        cleanup.callback(command, *docker, "network", "rm", net)

        def start(name, *args):
            cid = command(*docker, "run", "-d", "--network", net, "--network-alias", name, *args)
            cleanup.callback(command, *docker, "rm", "-f", "-v", cid)
            return cid

        password = secrets.token_hex(16)
        pg = start("pg", "-e", f"POSTGRES_PASSWORD={password}", "-e", "POSTGRES_DB=convex_self_hosted", PG)
        wait(lambda: command(*docker, "exec", pg, "pg_isready", "-h", "127.0.0.1", "-U", "postgres"))

        def backend(name, *options):
            with socket.socket() as s:
                s.bind(("127.0.0.1", 0))
                port = s.getsockname()[1]
            url = f"http://127.0.0.1:{port}"
            cid = start(name, "-p", f"127.0.0.1:{port}:3210", "-e", f"CONVEX_CLOUD_ORIGIN={url}",
                        "-e", f"CONVEX_SITE_ORIGIN={url}", "-e", "DISABLE_BEACON=1", *options, BACKEND)
            def ready():
                with urlopen(url + "/version", timeout=2) as response:
                    return response.status == 200
            wait(ready)
            print(f"{name}: real Convex backend ready on loopback", flush=True)
            key = command(*docker, "exec", cid, "./generate_admin_key.sh")
            selected = {**env, "CONVEX_SELF_HOSTED_URL": url, "CONVEX_SELF_HOSTED_ADMIN_KEY": key}
            command("convex", "deploy", "--yes", "--typecheck", "disable", "--codegen", "disable", env=selected, cwd=root)
            return cid, selected, ready

        _, src, _ = backend("src")
        target, dst, ready = backend("dst", "-e", f"POSTGRES_URL=postgresql://postgres:{password}@pg:5432",
                                     "-e", "DO_NOT_REQUIRE_SSL=1")
        def call(selected, name, args):
            return json.loads(command("convex", "run", "notes:" + name, json.dumps(args),
                                      env=selected, cwd=root) or "null")

        doc_id = call(src, "create", {})
        args = {"id": doc_id}
        original = call(src, "get", args)
        assert original["_id"] == doc_id and original["text"] == "original"
        endpoint_args = [ROOT / "migrate", "convex", "--from", src["CONVEX_SELF_HOSTED_URL"],
                         "--to", dst["CONVEX_SELF_HOSTED_URL"]]
        keys = {**env, "MIGRATE_SOURCE_KEY": src["CONVEX_SELF_HOSTED_ADMIN_KEY"],
                "MIGRATE_TARGET_KEY": dst["CONVEX_SELF_HOSTED_ADMIN_KEY"]}
        print(command(*endpoint_args, "--apply", env=keys, cwd=root), flush=True)
        assert call(dst, "get", args) == original
        marker = "postgres-proof-" + secrets.token_hex(12)
        call(dst, "change", {**args, "text": marker})
        assert call(src, "get", args) == original
        # Only this tiny synthetic database is dumped. PostgreSQL bytea COPY
        # fields represent the Convex document bytes in hex.
        dump = command(*docker, "exec", pg, "pg_dump", "-U", "postgres", "--data-only", "convex_self_hosted")
        assert marker.encode().hex() in dump or marker in dump, "mutation absent from PostgreSQL"
        command(*docker, "restart", target)
        wait(ready)
        assert call(dst, "get", args) == {**original, "text": marker}
        # A second import of the old snapshot must not overwrite the target mutation.
        retry = subprocess.run([*endpoint_args, "--apply"], cwd=root, env=keys, capture_output=True, timeout=180)
        assert retry.returncode != 0 and b"destination import failed" in retry.stderr
        assert call(dst, "get", args)["text"] == marker
        print("PASS: ID and creation time preserved; unique target mutation found directly in PostgreSQL "
              "and read back after restart; source unchanged; nonempty reimport refused.")


if __name__ == "__main__":
    main()
