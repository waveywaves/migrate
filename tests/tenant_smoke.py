"""Real two-tenant cutover, including a failed route publication. No Wiza access."""
import json
import os
import secrets
import shutil
import socket
import subprocess
import tempfile
import threading
from contextlib import ExitStack
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib.error import HTTPError
from urllib.request import Request, urlopen

from convex_postgres_smoke import BACKEND, command, wait

ROOT = Path(__file__).resolve().parents[1]
LS = "localstack/localstack@sha256:3ebc37595918b8accb852f8048fef2aff047d465167edd655528065b07bc364a"


def port():
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


def main():
    context = command("docker", "context", "show")
    docker = ["docker", "--context", context]
    if os.getenv("DOCKER_HOST") or not command(*docker, "context", "inspect", context, "--format", "{{.Endpoints.docker.Host}}").startswith("unix://"):
        raise RuntimeError("local Docker required")
    with tempfile.TemporaryDirectory() as tmp, ExitStack() as cleanup:
        root = Path(tmp)
        shutil.copytree(ROOT/"examples/tenant/convex", root/"convex")
        shutil.copyfile(ROOT/"tests/tenant_fixture.js", root/"convex/fixture.js")
        (root/"package.json").write_text('{"type":"module","dependencies":{"convex":"1.41.0"}}')
        command("npm","install","--no-fund","--no-audit",cwd=root)
        env = {"HOME":tmp,"CI":"1","PATH":str(root/"node_modules/.bin")+":"+os.environ["PATH"],
               "DOCKER_CONFIG":os.environ.get("DOCKER_CONFIG",str(Path.home()/".docker")),"DOCKER_CONTEXT":context}
        src_port, dst_port, site_port = port(), port(), port()
        src = f"http://127.0.0.1:{src_port}"
        dst = f"http://127.0.0.1:{dst_port}"
        tag = "tenant-smoke-"+secrets.token_hex(5)
        cid = command(*docker,"run","-d","-p",f"127.0.0.1:{src_port}:3210","-e",f"CONVEX_CLOUD_ORIGIN={src}",
                      "-e",f"CONVEX_SITE_ORIGIN={src}","-e","DISABLE_BEACON=1",BACKEND)
        cleanup.callback(command,*docker,"rm","-fv",cid)
        state = root/".migrate/localstack"
        state.mkdir(parents=True)
        config = (ROOT/"cmd/migrate/local-compose.yaml").read_text()
        for k,v in {"STACK_NAME":tag,"EMULATOR_IMAGE":LS,"API_PORT":str(dst_port),"SITE_PORT":str(site_port)}.items():
            config = config.replace(k,v)
        file = state/"compose.yaml"
        file.write_text(config)
        (state/".env").write_text("PG_PASSWORD="+secrets.token_hex(24))
        compose = [*docker,"compose","-f",file]
        cleanup.callback(command,*compose,"down","-v")
        command(*compose,"up","-d","--wait","pg","aws")
        aws = [*compose,"exec","-T","aws","aws","--endpoint-url=http://127.0.0.1:4566","s3api"]
        for bucket in ("exports","imports","modules","files","search"):
            command(*aws,"create-bucket","--bucket","migrate-"+bucket)
        command(*compose,"up","-d","--wait","backend")
        sk = command(*docker,"exec",cid,"./generate_admin_key.sh")
        dk = command(*compose,"exec","-T","backend","./generate_admin_key.sh")

        # Drop only publication, after target activation, to exercise safe retry.
        class Fault(BaseHTTPRequestHandler):
            armed = True
            def log_message(self,*args): pass
            def do_POST(self):
                payload = self.rfile.read(int(self.headers["Content-Length"]))
                if self.path!="/api/function": self.send_error(404); return
                if type(self).armed and json.loads(payload)["path"]=="tenantMove:publish":
                    type(self).armed=False; self.send_error(503); return
                req=Request(src+self.path,payload,{"Content-Type":"application/json","Authorization":self.headers["Authorization"]})
                try:
                    response=urlopen(req,timeout=20)
                except HTTPError as exc:
                    response=exc
                with response:
                    self.send_response(response.status); self.end_headers(); self.wfile.write(response.read())
        proxy=ThreadingHTTPServer(("127.0.0.1",0),Fault)
        threading.Thread(target=proxy.serve_forever,daemon=True).start()
        cleanup.callback(proxy.server_close); cleanup.callback(proxy.shutdown)
        source=f"http://127.0.0.1:{proxy.server_port}"
        for endpoint,key,role,peer in [(src,sk,"source",dst),(dst,dk,"target",source)]:
            ce={**env,"CONVEX_SELF_HOSTED_URL":endpoint,"CONVEX_SELF_HOSTED_ADMIN_KEY":key}
            for k,v in [("TENANT_MOVE_ROLE",role),("TENANT_MOVE_PEER",peer)]:
                command("convex","env","set",k,v,env=ce,cwd=root)
            command("convex","deploy","--yes","--typecheck","disable","--codegen","disable",env=ce,cwd=root)
        def call(origin, key, fn, args, ok=True):
            req=Request(origin+"/api/function",json.dumps({"path":fn,"format":"convex_encoded_json","args":args}).encode(),
                        {"Content-Type":"application/json","Authorization":"Convex "+key})
            try: res=urlopen(req,timeout=10)
            except HTTPError as exc: res=exc
            with res: reply=json.load(res)
            assert (reply["status"]=="success")==ok,(fn, reply.get("errorMessage"))
            return reply.get("value")
        def at_src(fn,**kw): return call(src,sk,fn,kw)
        def at_dst(fn,**kw): return call(dst,dk,fn,kw)
        def move(phase,ok=True):
            flags=[] if phase=="status" else ["--apply"]
            p=subprocess.run([ROOT/"migrate","convex","--from",source,"--to","localstack","--tenant","a",
                              "--phase",phase,*flags],env={**env,"MIGRATE_SOURCE_KEY":sk},cwd=root,
                             text=True,capture_output=True,timeout=90)
            assert (p.returncode==0)==ok,(p.stdout,p.stderr)
            print((p.stdout+p.stderr).strip(),flush=True)
            return p.stdout+p.stderr
        at_src("fixture:seedCatalog",revision="v1")
        at_dst("fixture:seedCatalog",revision="wrong")
        aid=at_src("fixture:add",tenant="a",text="before")
        deleted=at_src("fixture:add",tenant="a",text="delete me")
        bid=at_src("fixture:add",tenant="b",text="untouched")
        before=at_src("fixture:get",id=aid)
        assert "shared dependency differs" in move("prepare",False)
        at_dst("fixture:seedCatalog",revision="v1")
        move("prepare")
        call(dst,dk,"fixture:add",{"tenant":"a","text":"early"},False)
        at_src("fixture:edit",id=aid,text="after stage")
        at_src("fixture:remove",id=deleted)
        late=at_src("fixture:add",tenant="a",text="late insert")
        interrupted=move("cutover",False)
        assert "publish" in interrupted and "1 inserted, 1 updated, 1 deleted" in interrupted
        assert at_src("tenantMove:route",tenant="a")["state"]=="paused"
        call(src,sk,"fixture:edit",{"id":aid,"text":"stale"},False)
        assert at_dst("fixture:get",id=aid)=={**before,"text":"after stage"}
        assert at_dst("fixture:get",id=late)["text"]=="late insert"
        assert at_dst("fixture:get",id=deleted) is None
        at_dst("fixture:edit",id=aid,text="target owns this")
        at_src("fixture:edit",id=bid,text="b still live")
        move("cutover")
        assert "already moved" in move("cutover")
        status=move("status")
        assert "source=moved destination=active" in status and "rows verified at activation=2" in status
        def bootstrap(tenant):
            # Convex CLI's admin impersonation exercises signed identity claims
            # without provisioning an external OIDC service for this fixture.
            return json.loads(command("convex","run","tenantMove:bootstrap","{}","--identity",
                              json.dumps({"subject":"fixture-user","issuer":"https://fixture.invalid","org_id":tenant}),
                              env={**env,"CONVEX_SELF_HOSTED_URL":src,"CONVEX_SELF_HOSTED_ADMIN_KEY":sk},cwd=root))
        for _ in range(2):
            assert bootstrap("a")=={"state":"target","url":dst}
            assert bootstrap("b")=={"state":"source","url":src}
        call(src,sk,"tenantMove:bootstrap",{},False)
        assert at_dst("fixture:get",id=aid)["text"]=="target owns this"
        assert at_src("fixture:get",id=bid)["text"]=="b still live"
        assert at_dst("fixture:get",id=bid) is None
        # A stale source worker must fail even after publication. A trusted
        # dispatcher can then resolve the durable tenant route before enqueue.
        job=at_src("fixture:schedule",id=aid,text="old worker")
        wait(lambda: at_src("fixture:jobState",id=job)=="failed")
        for tenant, row_id, text in [("a",aid,"new worker"),("b",bid,"unchanged owner")]:
            route=at_src("tenantMove:route",tenant=tenant)
            if route["state"]=="paused": raise RuntimeError("retain job for retry")
            selected={src:at_src,dst:at_dst}[route["url"]]
            job=selected("fixture:schedule",id=row_id,text=text)
            wait(lambda: selected("fixture:jobState",id=job)=="success")
        assert at_dst("fixture:get",id=aid)["text"]=="new worker"
        assert at_src("fixture:get",id=bid)["text"]=="unchanged owner"
        count=json.loads(command(*aws,"list-objects-v2","--bucket","migrate-modules"))["Contents"]
        assert count
        print("PASS: LocalStack modules; dependency gate, post-stage insert/update/delete, IDs, one writer, "
              "paused handoff recovery, stable two-tenant routes and scheduled-job fences.")

if __name__=="__main__": main()
