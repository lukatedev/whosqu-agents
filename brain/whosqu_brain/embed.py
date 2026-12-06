"""On-demand embeddings from llama-server on a private Unix socket."""

import atexit
import hashlib
import json
import math
import os
import stat
import subprocess
import sys
import tempfile
import threading
import time
from pathlib import Path

from .gateway import UnixConnection
from .limits import MAX_BYTES, check_size

MODELS = {
    "embeddinggemma-2": (
        "WHOSQU_EMBEDDINGGEMMA_MODEL",
        "2188ac1deca4b77dffefd603c2776a9d76d9d74ec01841392982ebb840b09135",
    ),
    "nomic-v2-moe": (
        "WHOSQU_NOMIC_MODEL",
        "06e7a7e594a26985523c18383aba4aad39fe6e14f08ffc6ab5b554e1ccdc3cff",
    ),
}


class BackendUnavailable(RuntimeError):
    pass


class LocalEmbeddings:
    def __init__(self, runtime, binary, models):
        self.runtime = runtime
        self.binary = binary
        self.models = models
        self.lock = threading.RLock()
        self.process = self.directory = self.path = self.model = None
        self.last_use = time.monotonic()
        atexit.register(self.close)

    def reap_idle(self, timeout):
        """Stop the llama-server child when it has been unused for `timeout` seconds."""
        with self.lock:
            if self.process is not None and time.monotonic() - self.last_use >= timeout:
                self.close()
                return True
        return False

    def close(self):
        with self.lock:
            if self.process is not None and self.process.poll() is None:
                self.process.terminate()
                try:
                    self.process.wait(timeout=5)
                except subprocess.TimeoutExpired:
                    self.process.kill()
                    self.process.wait()
            if self.directory is not None:
                self.directory.cleanup()
            self.process = self.directory = self.path = self.model = None

    def _http(self, method, path, body=None, timeout=90):
        info = os.lstat(self.path)
        if not stat.S_ISSOCK(info.st_mode) or stat.S_IMODE(info.st_mode) != 0o600:
            raise BackendUnavailable("embedding server socket is not private")
        connection = UnixConnection(self.path, timeout=timeout)
        try:
            connection.request(method, path, body, {"Host": "llama", "Content-Type": "application/json"})
            response = connection.getresponse()
            data = response.read(MAX_BYTES + 1)
            if response.status != 200 or len(data) > MAX_BYTES:
                raise BackendUnavailable("local embedding request failed")
            return json.loads(data)
        finally:
            connection.close()

    def _start(self, model):
        if self.process is not None and self.model == model and self.process.poll() is None:
            return
        self.close()
        model_path, expected = self.models.get(model, ("", ""))
        if not os.path.isabs(self.binary) or not os.path.isabs(model_path):
            raise BackendUnavailable("local model is not configured")
        # Hash the opened file and pass that same descriptor to llama-server.
        with open(model_path, "rb") as source:
            digest = hashlib.file_digest(source, "sha256").hexdigest()
            if digest != expected:
                raise BackendUnavailable("model hash mismatch")
            self.directory = tempfile.TemporaryDirectory(prefix="llama-", dir=self.runtime)
            self.path = os.path.join(self.directory.name, "llama.sock")
            launcher = Path(__file__).with_name("llama_exec.py")
            command = [
                sys.executable,
                "-I",
                "-B",
                str(launcher),
                self.binary,
                "-m",
                f"/proc/self/fd/{source.fileno()}",
                "--embedding",
                "--host",
                self.path,
                "--offline",
                "--no-ui",
                "-c",
                "2048",
                "-b",
                "2048",
                "-ub",
                "2048",
                "-np",
                "1",
                "--cache-ram",
                "0",
            ]
            try:
                self.process = subprocess.Popen(
                    command,
                    stdin=subprocess.DEVNULL,
                    stdout=subprocess.DEVNULL,
                    stderr=subprocess.DEVNULL,
                    pass_fds=(source.fileno(),),
                    env={"LANG": "C.UTF-8"},
                )
            except OSError:
                self.close()
                raise
        self.model = model
        deadline = time.monotonic() + 45
        while time.monotonic() < deadline and self.process.poll() is None:
            try:
                self._http("GET", "/health", timeout=0.5)
                return
            except (OSError, BackendUnavailable):
                time.sleep(0.1)
        self.close()
        raise BackendUnavailable("Unix-only embedding server failed to start")

    def embed(self, model, query, texts):
        name = model.removeprefix("local/")
        if (
            name not in self.models
            or type(query) is not bool
            or not isinstance(texts, list)
            or not 1 <= len(texts) <= 32
            or any(not isinstance(t, str) for t in texts)
        ):
            raise ValueError("invalid embedding request")
        check_size("".join(texts))
        if name == "nomic-v2-moe" and any(len(t.encode("utf-8")) > 480 for t in texts):
            raise ValueError("nomic input exceeds conservative token limit")
        if name == "embeddinggemma-2":
            if query:
                inputs = ["task: question answering | query: " + t for t in texts]
            else:
                inputs = []
                for text in texts:
                    title, has_title, body = text.partition("\n")
                    inputs.append(f"title: {title} | text: {body}" if has_title else "title: none | text: " + text)
        else:
            prefix = "search_query: " if query else "search_document: "
            inputs = [prefix + t for t in texts]
        with self.lock:
            self._start(name)
            try:
                result = self._http("POST", "/v1/embeddings", json.dumps({"input": inputs}))
            finally:
                self.last_use = time.monotonic()
        rows = sorted(result["data"], key=lambda row: row["index"])
        if [row["index"] for row in rows] != list(range(len(texts))):
            raise BackendUnavailable("invalid embedding indices")
        vectors = [row["embedding"] for row in rows]
        dim = len(vectors[0])
        normal = []
        for vector in vectors:
            if (
                not dim
                or len(vector) != dim
                or any(type(v) not in (int, float) or not math.isfinite(v) for v in vector)
            ):
                raise BackendUnavailable("invalid embedding vector")
            norm = math.hypot(*vector)
            if not norm or not math.isfinite(norm):
                raise BackendUnavailable("invalid embedding norm")
            normal.append([v / norm for v in vector])
        return {"model": model, "dim": dim, "vectors": normal}
