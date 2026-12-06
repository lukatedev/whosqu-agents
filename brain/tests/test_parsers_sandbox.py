"""Parsers in the real bubblewrap sandbox, bad documents, PDF, stale sockets and idle shutdown."""

import base64
import csv
import io
import json
import os
import socket
import subprocess
import threading
import time
import zipfile
import zlib

import pytest

from tests.test_brain import _token
from whosqu_brain import embed, parsers, sandbox, server
from whosqu_brain.gateway import UnixConnection


def _bwrap_works():
    try:
        return subprocess.run(["bwrap", "--ro-bind", "/", "/", "true"], capture_output=True, timeout=10).returncode == 0
    except (OSError, subprocess.SubprocessError):
        return False


needs_bwrap = pytest.mark.skipif(not _bwrap_works(), reason="bubblewrap is not usable on this host")


def make_pdf(text):
    """A one-page PDF with a text stream, built by hand (no PDF library)."""
    stream = f"BT /F1 18 Tf 72 720 Td ({text}) Tj ET".encode()
    objects = [
        b"<< /Type /Catalog /Pages 2 0 R >>",
        b"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
        b"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R "
        b"/Resources << /Font << /F1 5 0 R >> >> >>",
        b"<< /Length %d >>\nstream\n" % len(stream) + stream + b"\nendstream",
        b"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
    ]
    out, offsets = io.BytesIO(), []
    out.write(b"%PDF-1.4\n")
    for number, body in enumerate(objects, 1):
        offsets.append(out.tell())
        out.write(b"%d 0 obj\n" % number + body + b"\nendobj\n")
    start = out.tell()
    out.write(b"xref\n0 %d\n0000000000 65535 f \n" % (len(objects) + 1))
    for offset in offsets:
        out.write(b"%010d 00000 n \n" % offset)
    out.write(b"trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n" % (len(objects) + 1, start))
    return out.getvalue()


def test_corrupt_deflate_raises_zlib_error_in_the_parser():
    with pytest.raises(zlib.error):
        parsers.parse(_corrupt_docx(), "corrupt.docx")
    with pytest.raises(csv.Error):
        parsers.parse(b'a,b\rc"d\n1,2', "lone-cr.csv")


def test_pdf_text_is_extracted_by_the_parser():
    result = parsers.parse(make_pdf("Synthetic PDF lighthouse"), "sample.pdf")
    assert result["title"] == "sample"
    assert "Synthetic PDF lighthouse" in result["markdown"]


@needs_bwrap
def test_pdf_parses_inside_the_sandbox_and_malformed_pdf_is_a_bad_request():
    assert sandbox.pypdf_directory(), "pypdf must be installed for the PDF route"
    result = sandbox.run("parse", make_pdf("Sandboxed lighthouse"), "sample.pdf", mime="application/pdf")
    assert "Sandboxed lighthouse" in result["markdown"]
    for broken in (b"%PDF-1.4 not really a pdf", b"", make_pdf("x")[:120], b"\x00" * 64):
        with pytest.raises(ValueError):
            sandbox.run("parse", broken, "broken.pdf", mime="application/pdf")


def _corrupt_docx():
    buffer = io.BytesIO()
    with zipfile.ZipFile(buffer, "w", zipfile.ZIP_DEFLATED) as archive:
        archive.writestr("word/document.xml", "<w:document xmlns:w='x'><w:p><w:t>hello</w:t></w:p></w:document>" * 50)
    raw = bytearray(buffer.getvalue())
    start = raw.index(b"PK\x03\x04")
    # An invalid deflate block header, right after the 30-byte header and the file name,
    # makes zipfile raise zlib.error (not BadZipFile) while reading.
    raw[start + 30 + len("word/document.xml")] = 0xFF
    return bytes(raw)


@needs_bwrap
@pytest.mark.parametrize(
    ("name", "data"),
    [
        ("lone-cr.csv", b'a,b\rc"d\n1,2'),
        ("corrupt.docx", _corrupt_docx()),
        ("truncated.docx", _corrupt_docx()[:40]),
        ("deep.json", b"[" * 100_000),
    ],
)
def test_bad_documents_are_400_not_infrastructure_failures(name, data):
    with pytest.raises(ValueError) as caught:
        sandbox.run("parse", data, name)
    assert not isinstance(caught.value, sandbox.Unavailable)


@needs_bwrap
def test_http_maps_bad_document_to_400(tmp_path):
    tmp_path.chmod(0o700)
    path = str(tmp_path / "brain.sock")
    key = bytes(range(32))

    with server.BrainServer(path, key, None) as brain:
        thread = threading.Thread(target=brain.serve_forever, daemon=True)
        thread.start()
        try:
            for name, data in (("a.csv", b'a,b\rc"d\n1,2'), ("b.pdf", b"%PDF-1.4 garbage")):
                raw = json.dumps({"path": name, "data": base64.b64encode(data).decode()}).encode()
                conn = UnixConnection(path, timeout=30)
                try:
                    conn.request("POST", "/v1/parse", raw, {"Authorization": _token("/v1/parse", raw, key)})
                    response = conn.getresponse()
                    assert response.status == 400, response.read()
                finally:
                    conn.close()
        finally:
            brain.shutdown()
            thread.join(timeout=3)


def test_stale_socket_is_removed_but_live_socket_and_files_are_refused(tmp_path):
    tmp_path.chmod(0o700)
    path = str(tmp_path / "brain.sock")
    key = bytes(range(32))
    stale = socket.socket(socket.AF_UNIX)
    stale.bind(path)
    stale.close()  # a killed brain leaves the file without a listener
    assert os.path.exists(path)
    with server.BrainServer(path, key, None):
        assert os.path.exists(path)
        with pytest.raises(ValueError, match="another brain"):
            server.BrainServer(path, key, None)
    assert not os.path.exists(path)
    (tmp_path / "plain").write_text("data")
    with pytest.raises(ValueError, match="occupied"):
        server.BrainServer(str(tmp_path / "plain"), key, None)


def test_key_read_loops_over_short_pipe_reads():
    class Slow:
        def __init__(self):
            self.chunks = [b"a" * 10, b"b" * 10, b"c" * 12, b"x"]

        def read(self, n):
            chunk = self.chunks.pop(0)
            return chunk[:n]

    assert server._read_key(Slow()) == b"a" * 10 + b"b" * 10 + b"c" * 12 + b"x"


class FakeProcess:
    def __init__(self):
        self.alive = True

    def poll(self):
        return None if self.alive else 0

    def terminate(self):
        self.alive = False

    def wait(self, timeout=None):
        return 0

    def kill(self):
        self.alive = False


def test_idle_embeddings_child_is_stopped_and_restarts_on_demand():
    embeddings = embed.LocalEmbeddings("/nonexistent", "", {})
    process = FakeProcess()
    embeddings.process, embeddings.model = process, "embeddinggemma-2"
    embeddings.last_use = time.monotonic()
    assert embeddings.reap_idle(60) is False and process.alive
    embeddings.last_use = time.monotonic() - 61
    assert embeddings.reap_idle(60) is True
    assert not process.alive and embeddings.process is None
    # Nothing to stop: the next embed call starts a new child through _start.
    assert embeddings.reap_idle(0) is False


def test_server_idle_for_is_zero_while_a_request_runs(tmp_path):
    tmp_path.chmod(0o700)
    with server.BrainServer(str(tmp_path / "brain.sock"), bytes(range(32)), None) as brain:
        brain.last_activity = time.monotonic() - 100
        assert brain.idle_for() >= 100
        brain.active = 1
        assert brain.idle_for() == 0.0
