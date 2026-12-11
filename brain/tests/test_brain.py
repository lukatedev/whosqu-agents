import base64
import hashlib
import hmac
import io
import json
import os
import stat
import subprocess
import sys
import threading
import time
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import Mock

import pytest

from whosqu_brain import chunk, extract, gateway, parsers, sandbox, server
from whosqu_brain.gateway import UnixConnection
from whosqu_brain.limits import MAX_BYTES, TooLarge


@pytest.fixture
def contract():
    return json.loads(Path(__file__).with_name("contract.json").read_text(encoding="utf-8"))


def test_brain_module_help():
    result = subprocess.run(
        [sys.executable, "-m", "whosqu_brain", "--help"],
        cwd=Path(__file__).resolve().parents[1],
        capture_output=True,
        text=True,
        timeout=10,
    )
    assert result.returncode == 0, result.stderr
    assert "--key-fd" in result.stdout


def test_chunk_multibyte_small_room(contract):
    example = contract["chunk"]
    assert server.dispatch("/v1/chunk", example["request"], None) == example["response"]
    assert [c["text"] for c in chunk.chunk("x\n\né🙂", "paragraph", 2)] == ["x", "é", "🙂"]


def test_parse_chunk_unified_10mib_limit(contract, monkeypatch):
    assert MAX_BYTES == contract["max_bytes"] == 10 * (1 << 20)
    example = contract["parse"]
    assert parsers.parse(base64.b64decode(example["request"]["data"]), "sample.md") == example["response"]

    def worker(route, data, filename, **options):
        assert route == "parse"
        return parsers.parse(data, filename, **options)

    # Unit-test the route boundary; production worker launch is checked separately.
    monkeypatch.setattr(sandbox, "run", worker)
    assert server.dispatch("/v1/parse", example["request"], None) == example["response"]
    text = "é" * (MAX_BYTES // 2)
    request = {"path": "boundary.txt", "data": base64.b64encode(text.encode()).decode()}
    parsed = server.dispatch("/v1/parse", request, None)
    assert parsed["markdown"] == text
    chunks = server.dispatch(
        "/v1/chunk",
        {
            "markdown": parsed["markdown"],
            "strategy": "paragraph",
            "max_tokens": 2048,
        },
        None,
    )
    assert "".join(c["text"] for c in chunks["chunks"]) == text

    oversized = text + "a"
    request["data"] = base64.b64encode(oversized.encode()).decode()
    with pytest.raises(TooLarge):
        server.dispatch("/v1/parse", request, None)
    with pytest.raises(TooLarge):
        parsers.parse(oversized.encode(), "boundary.txt")
    with pytest.raises(TooLarge):
        server.dispatch("/v1/chunk", {"markdown": oversized, "strategy": "paragraph", "max_tokens": 2048}, None)
    monkeypatch.setattr(sandbox, "run", lambda *_args, **_kw: {"markdown": oversized})
    with pytest.raises(TooLarge):
        server.dispatch("/v1/parse", example["request"], None)


def test_parser_routes_fail_closed(monkeypatch, contract):
    monkeypatch.setattr(sandbox.shutil, "which", lambda *_args, **_kw: None)
    monkeypatch.setattr(
        sandbox.subprocess, "run", lambda *_args, **_kw: pytest.fail("worker started without bubblewrap")
    )
    for route in ("/v1/parse", "/v1/chat-import"):
        with pytest.raises(sandbox.Unavailable):
            server.dispatch(route, contract["parse"]["request"], None)
    request = dict(contract["parse"]["request"], path="sample.pdf")
    # PDFs also go through the sandbox: without bubblewrap they fail closed too.
    with pytest.raises(sandbox.Unavailable):
        server.dispatch("/v1/parse", request, None)
    # Without the pypdf package the route refuses before starting any worker.
    monkeypatch.setattr(sandbox, "pypdf_directory", lambda: None)
    with pytest.raises(ValueError, match="parser dependency not installed"):
        server.dispatch("/v1/parse", request, None)


def test_eval_counts_empty_go_results_as_misses():
    result = server.dispatch(
        "/v1/eval",
        {
            "cases": [
                {"question": "Find the locker", "expected_ordinal": 1},
                {"question": "Unsupported question", "expected_ordinal": -1},
            ],
            "results": [None, None],
        },
        None,
    )
    assert result == {"recall": 0, "rejection": 1, "passed": False, "status": "draft"}


@pytest.mark.parametrize(
    "invalid_fields",
    [
        {"title": ["invalid"], "tags": [{"invalid": True}]},
        {"content": "\ud800"},
    ],
)
def test_extract_drops_single_bad_op(contract, monkeypatch, invalid_fields):
    example = contract["extract"]
    valid = dict(example["response"]["ops"][0], scope="public", provenance="system")
    bad = dict(valid, **invalid_fields)
    following = dict(valid, title="Door", content="Green door")

    def generate(route, payload):
        assert route == "/v1/generate"
        assert payload["call_token"] == "test-callback"
        return {"text": json.dumps({"episode": example["response"]["episode"], "ops": [valid, bad, following]})}

    monkeypatch.setattr(extract.gateway, "call", generate)
    result = extract.extract("test-callback", **example["request"])
    expected = example["response"]["ops"][0]
    # Empty target IDs are legal on the wire and omitted by Go on re-encoding.
    assert result == {
        "episode": example["response"]["episode"],
        "ops": [dict(expected, target_id=""), dict(expected, target_id="", title="Door", content="Green door")],
    }


def _token(route, raw, key, tenant="synthetic", issued=None):
    digest = hashlib.sha256(raw).hexdigest()
    nonce = base64.b32encode(os.urandom(16)).decode().rstrip("=")
    claims = f"v1.{int(time.time()) if issued is None else issued}.{tenant}.{nonce}.{digest}"
    mac = hmac.digest(key, f"POST\n{route}\n{claims}".encode(), "sha256").hex()
    return f"Bearer {claims}.{mac}"


@pytest.mark.parametrize("status, oversized", [(500, False), (200, True)])
def test_engine_callback_failure_returns_generic_503(monkeypatch, status, oversized):
    monkeypatch.setenv("WHOSQU_ENGINE_SOCKET", "/engine/callback.sock")
    monkeypatch.setattr(
        gateway,
        "os",
        SimpleNamespace(
            environ=os.environ,
            path=os.path,
            lstat=lambda path: SimpleNamespace(
                st_mode=stat.S_IFDIR | 0o700 if path == "/engine" else stat.S_IFSOCK | 0o600
            ),
        ),
    )
    monkeypatch.setattr(gateway, "MAX_WIRE_BYTES", 32)
    callback = Mock()
    callback.getresponse.return_value = SimpleNamespace(
        status=status, read=io.BytesIO(b"private callback body" + b"x" * (32 if oversized else 0)).read
    )
    monkeypatch.setattr(gateway, "UnixConnection", lambda *_args, **_kwargs: callback)

    route = "/v1/setup"
    key = bytes(range(32))
    raw = b'{"markdown":"test","callback_token":"test","max_tokens":64}'
    headers = f"POST {route} HTTP/1.1\r\nAuthorization: {_token(route, raw, key)}\r\n"
    request = Mock()
    request.makefile.return_value = io.BytesIO(headers.encode() + f"Content-Length: {len(raw)}\r\n\r\n".encode() + raw)
    server.Handler(request, "test", SimpleNamespace(auth=server.Auth(key), embeddings=None))
    reply = b"".join(call.args[0] for call in request.sendall.call_args_list)
    head, body = reply.split(b"\r\n\r\n", 1)
    assert head.splitlines()[0].split()[1] == b"503", reply
    assert json.loads(body) == {"error": "brain backend unavailable"}


def test_server_rejects_unauthenticated_and_foreign_root(tmp_path, monkeypatch, contract):
    socket_path = str(tmp_path / "brain.sock")
    tmp_path.chmod(0o700)
    key = bytes(range(32))
    dispatch = server.dispatch
    monkeypatch.setattr(server, "dispatch", lambda *_args: pytest.fail("denied request reached dispatch"))
    with server.BrainServer(socket_path, key, None) as brain:
        thread = threading.Thread(target=brain.serve_forever, daemon=True)
        thread.start()

        def post(route, raw, authorization=None):
            conn = UnixConnection(socket_path, timeout=2)
            try:
                headers = {} if authorization is None else {"Authorization": authorization}
                conn.request("POST", route, raw, headers)
                response = conn.getresponse()
                return response.status, json.loads(response.read())
            finally:
                conn.close()

        try:
            raw = b"{}"
            for route in sorted(server.ROUTES):
                assert post(route, raw)[0] == 401
                assert post(route, raw, "Bearer arbitrary")[0] == 401
                assert post(route, raw, _token(route, raw, b"x" * 32))[0] == 401
                assert post(route, raw, _token(route, raw, key, issued=int(time.time()) - 61))[0] == 401
                for body in (b'{"allowed_root":"/"}', b'{"allowed_root":"../foreign"}', b'{"tenant":"foreign"}'):
                    assert post(route, body, _token(route, body, key))[0] == 403
                assert post(route, b'{"changed":true}', _token(route, raw, key))[0] == 401

            monkeypatch.setattr(server, "dispatch", dispatch)
            example = contract["chunk"]
            raw = json.dumps(example["request"], ensure_ascii=False).encode()
            token = _token("/v1/chunk", raw, key)
            assert post("/v1/chunk", raw, token) == (200, example["response"])
            assert post("/v1/chunk", raw, token)[0] == 401
        finally:
            brain.shutdown()
            thread.join(timeout=3)
