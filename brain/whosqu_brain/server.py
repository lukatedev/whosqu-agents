"""Signed JSON requests over one private Unix socket."""

import argparse
import base64
import hashlib
import hmac
import json
import os
import re
import signal
import socket
import socketserver
import stat
import time
from http.server import BaseHTTPRequestHandler
from pathlib import PurePath
from threading import BoundedSemaphore, Lock

from . import chunk, embed, eval, extract, ragsetup, sandbox
from .limits import MAX_BYTES, MAX_WIRE_BYTES, TooLarge, check_size

ROUTES = frozenset({
    "/v1/parse", "/v1/chunk", "/v1/chat-import", "/v1/embed",
    "/v1/extract", "/v1/setup", "/v1/eval",
})
_TOKEN = re.compile(
    r"v1\.([0-9]{1,13})\.([a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?)"
    r"\.([A-Za-z2-7]{26})\.([0-9a-f]{64})\.([0-9a-f]{64})",
    re.ASCII,
)


class Unauthorized(ValueError):
    pass


class Forbidden(ValueError):
    pass


class Auth:
    """Authenticate method, route, tenant, request hash, expiry and nonce."""

    def __init__(self, key):
        if len(key) != 32:
            raise ValueError("expected 32-byte brain key")
        self.key = key
        self.seen = {}
        self.lock = Lock()

    def verify(self, route, authorization):
        prefix = "Bearer "
        if not authorization.startswith(prefix):
            raise Unauthorized()
        token = authorization[len(prefix):]
        match = _TOKEN.fullmatch(token)
        if not match:
            raise Unauthorized()
        issued, tenant, nonce, digest, signature = match.groups()
        claims = token.rsplit(".", 1)[0]
        expected = hmac.digest(self.key, f"POST\n{route}\n{claims}".encode("ascii"), "sha256").hex()
        now = time.time()
        issued = int(issued)
        if not hmac.compare_digest(signature, expected) or not now - 60 <= issued <= now + 5:
            raise Unauthorized()
        return tenant, nonce, digest, issued + 60

    def body(self, claim, raw):
        tenant, nonce, digest, expires = claim
        if not hmac.compare_digest(digest, hashlib.sha256(raw).hexdigest()):
            raise Unauthorized()
        now = time.time()
        with self.lock:
            if (tenant, nonce) in self.seen or expires < now:
                raise Unauthorized()
            if len(self.seen) >= 4096:
                self.seen = {key: until for key, until in self.seen.items() if until >= now}
            if len(self.seen) >= 4096:
                raise Unauthorized()
            self.seen[tenant, nonce] = expires
        data = json.loads(raw, object_pairs_hook=_unique)
        if not isinstance(data, dict):
            raise ValueError("expected JSON object")
        # The engine's file boundary is byte-only. The authorized root is empty,
        # and any client attempt to supply filesystem authority is rejected.
        if data.get("allowed_root", "") != "" or data.get("tenant", tenant) != tenant:
            raise Forbidden()
        return data


def _unique(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError("duplicate JSON field")
        result[key] = value
    return result


def _file(payload):
    filename = payload["path"]
    if not isinstance(filename, str) or filename in ("", ".", "..") or any(c in filename for c in "/\\\x00"):
        raise Forbidden()
    encoded = payload["data"]
    if not isinstance(encoded, str):
        raise ValueError("invalid file payload")
    if len(encoded) > 4 * ((MAX_BYTES + 2) // 3):
        raise TooLarge("file exceeds 10 MiB")
    data = base64.b64decode(encoded, validate=True)
    check_size(data)
    return data, filename


def dispatch(route, p, embeddings):
    if route == "/v1/parse":
        data, filename = _file(p)
        mime = p.get("mime", "")
        if not isinstance(mime, str) or len(mime) > 256:
            raise ValueError("invalid MIME type")
        if PurePath(filename).suffix.lower() == ".pdf" or mime == "application/pdf":
            # TODO: enable once a PDF parser dependency is approved.
            raise ValueError("parser dependency not installed")
        result = sandbox.run("parse", data, filename, mime=mime)
        check_size(result["markdown"])
        return result
    if route == "/v1/chat-import":
        data, filename = _file(p)
        cursor, lines = p.get("cursor"), p.get("max_lines", 300)
        if cursor is not None and (
            not isinstance(cursor, dict) or type(cursor.get("line")) is not int
            or not isinstance(cursor.get("sha256"), str) or len(cursor["sha256"]) != 64
        ):
            raise ValueError("invalid cursor")
        if type(lines) is not int:
            raise ValueError("invalid page size")
        return sandbox.run("chat-import", data, filename, cursor=cursor, max_lines=lines)
    if route == "/v1/chunk":
        return {"chunks": chunk.chunk(p["markdown"], p["strategy"], p["max_tokens"])}
    if route == "/v1/embed":
        return embeddings.embed(p["model"], p["query"], p["texts"])
    if route == "/v1/extract":
        return extract.extract(p["callback_token"], p["messages"] or [], p["existing"] or [])
    if route == "/v1/setup":
        return ragsetup.setup(p["callback_token"], p["markdown"], p["max_tokens"])
    if route == "/v1/eval":
        return eval.evaluate(p["cases"], p["results"])
    raise ValueError("unknown brain route")


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def do_POST(self):
        if self.path not in ROUTES:
            self.reply(404, {"error": "unknown brain route"})
            return
        try:
            if len(self.headers.get_all("Authorization", [])) != 1:
                raise Unauthorized()
            claim = self.server.auth.verify(self.path, self.headers["Authorization"])
            lengths = self.headers.get_all("Content-Length", [])
            if self.headers.get("Transfer-Encoding") or len(lengths) != 1 or not re.fullmatch(r"[0-9]{1,9}", lengths[0]):
                raise ValueError("invalid body length")
            length = int(lengths[0])
            if length > MAX_WIRE_BYTES:
                raise TooLarge("request exceeds wire limit")
            raw = self.rfile.read(length)
            if len(raw) != length:
                raise ValueError("incomplete body")
            payload = self.server.auth.body(claim, raw)
            result = dispatch(self.path, payload, self.server.embeddings)
            self.reply(200, result)
        except Unauthorized:
            self.reply(401, {"error": "invalid call token"})
        except Forbidden:
            self.reply(403, {"error": "unbound root or tenant"})
        except TooLarge as exc:
            self.reply(413, {"error": str(exc)})
        except (sandbox.Unavailable, embed.BackendUnavailable) as exc:
            self.reply(503, {"error": str(exc)})
        except (ValueError, TypeError, KeyError, AttributeError, RecursionError, OverflowError) as exc:
            reason = "parser dependency not installed" if str(exc) == "parser dependency not installed" else "invalid brain request or response"
            self.reply(400, {"error": reason})
        except OSError:
            self.reply(503, {"error": "brain backend unavailable"})

    def reply(self, status, value):
        data = json.dumps(value, ensure_ascii=False, allow_nan=False).encode("utf-8")
        if len(data) > MAX_WIRE_BYTES:
            status, data = 413, b'{"error":"response exceeds wire limit"}'
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        try:
            self.wfile.write(data)
        except OSError:
            pass


class BrainServer(socketserver.ThreadingMixIn, socketserver.UnixStreamServer):
    daemon_threads = True

    def __init__(self, path, key, embeddings):
        parent = os.lstat(os.path.dirname(path))
        if not os.path.isabs(path) or not stat.S_ISDIR(parent.st_mode) or stat.S_IMODE(parent.st_mode) != 0o700 or parent.st_uid != os.getuid():
            raise ValueError("brain socket needs an owned 0700 parent directory")
        self.auth = Auth(key)
        self.embeddings = embeddings
        self.slots = BoundedSemaphore(4)
        super().__init__(path, Handler, bind_and_activate=False)
        try:
            self.server_bind()
        except BaseException:
            super().server_close()
            raise
        try:
            os.chmod(path, 0o600)
            self.server_activate()
        except BaseException:
            self.server_close()
            raise

    def get_request(self):
        conn, address = super().get_request()
        conn.settimeout(10)
        return conn, address

    def process_request(self, request, address):
        if not self.slots.acquire(blocking=False):
            self.shutdown_request(request)
            return
        try:
            super().process_request(request, address)
        except BaseException:
            self.slots.release()
            raise

    def process_request_thread(self, request, address):
        try:
            super().process_request_thread(request, address)
        finally:
            self.slots.release()

    def server_close(self):
        super().server_close()
        os.unlink(self.server_address)


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--socket", required=True)
    parser.add_argument("--key-fd", type=int, required=True)
    config = parser.parse_args()
    with os.fdopen(config.key_fd, "rb") as descriptor:
        key = descriptor.read(33)
    models = {name: (os.environ.get(variable, ""), digest) for name, (variable, digest) in embed.MODELS.items()}
    embeddings = embed.LocalEmbeddings(
        os.path.dirname(config.socket), os.environ.get("WHOSQU_LLAMA_SERVER", ""), models,
    )

    def stop(*_):
        raise SystemExit(0)

    signal.signal(signal.SIGTERM, stop)
    with BrainServer(config.socket, key, embeddings) as server:
        server.serve_forever()


if __name__ == "__main__":
    main()
