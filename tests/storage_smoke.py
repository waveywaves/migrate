"""Exercise the built CLI, OpenTofu and AWS SDK against loopback only."""

import base64
import hashlib
import json
import os
import subprocess
import tempfile
import threading
import zipfile
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
from urllib.parse import urlsplit


def checksum(data: bytes) -> str:
    return base64.b64encode(hashlib.sha256(data).digest()).decode()


class Bucket(BaseHTTPRequestHandler):
    objects: dict[str, bytes] = {}

    def do_PUT(self) -> None:
        key = urlsplit(self.path).path
        body = self.rfile.read(int(self.headers["Content-Length"]))
        if self.headers.get("If-None-Match") != "*" or checksum(body) != self.headers.get("x-amz-checksum-sha256"):
            self.send_error(400)
        elif key in self.objects:
            self.send_response(412)
            self.end_headers()
            self.wfile.write(b"<Error><Code>PreconditionFailed</Code></Error>")
        else:
            self.objects[key] = body
            self.send_response(200)
            self.end_headers()

    def do_HEAD(self) -> None:
        if self.path not in self.objects or self.headers.get("x-amz-checksum-mode") != "ENABLED":
            self.send_error(404)
            return
        body = self.objects[self.path]
        self.send_response(200)
        self.send_header("Content-Type", "text/plain")
        self.send_header("Content-Length", str(len(body)))
        self.send_header("x-amz-checksum-sha256", checksum(body))
        self.end_headers()


def main() -> None:
    binary = Path(__file__).resolve().parents[1] / "migrate"
    with tempfile.TemporaryDirectory() as temp, HTTPServer(("127.0.0.1", 0), Bucket) as server:
        threading.Thread(target=server.serve_forever, daemon=True).start()
        root = Path(temp)
        (root / "main.tf").write_text('output "bucket" { value = "fixture" }\n')
        with zipfile.ZipFile(root / "snapshot.zip", "w") as z:
            z.writestr("_storage/documents.jsonl", json.dumps({
                "_id": "f1", "size": 3, "sha256": checksum(b"abc"), "contentType": "text/plain",
            }))
            z.writestr("_storage/f1.txt", b"abc")
        env = {
            "PATH": os.environ["PATH"], "HOME": temp, "AWS_REGION": "us-east-1",
            "AWS_ACCESS_KEY_ID": "fixture", "AWS_SECRET_ACCESS_KEY": "fixture",
            "AWS_EC2_METADATA_DISABLED": "true",
            "AWS_ENDPOINT_URL": f"http://127.0.0.1:{server.server_port}",
        }

        def run(*flags: str, success: bool = True) -> str:
            p = subprocess.run([binary, "convex", "--infra", ".", *flags, "snapshot.zip"],
                               cwd=root, env=env, input="yes\n", capture_output=True, text=True, timeout=60)
            assert (p.returncode == 0) == success, (p.stdout, p.stderr)
            return p.stdout + p.stderr

        assert "dry run" in run() and not Bucket.objects and not (root / "terraform.tfstate").exists()
        assert "verified 1/1" in run("--apply") and Bucket.objects == {"/fixture/convex/f1": b"abc"}
        assert "already present" in run("--apply")
        assert "storage verified: 1/1" in run("--verify-only")
        Bucket.objects["/fixture/convex/f1"] = b"xyz"
        assert "0/1 verified" in run("--apply", success=False)
        assert Bucket.objects["/fixture/convex/f1"] == b"xyz"
        assert "0/1 verified" in run("--verify-only", success=False)
        server.shutdown()
        print("PASS: dry run, upload, resume, verify-only, conflicting object left untouched")


if __name__ == "__main__":
    main()
