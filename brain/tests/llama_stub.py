"""Test-only llama-server stand-in run by the production Unix-only launcher."""

import argparse
import errno
import json
import socket
import socketserver
import stat
from http.server import BaseHTTPRequestHandler
from pathlib import Path


class Handler(BaseHTTPRequestHandler):
    def log_message(self, *_args):
        pass

    def reply(self, result):
        payload = json.dumps(result).encode()
        self.send_response(200)
        self.send_header("Content-Length", str(len(payload)))
        self.end_headers()
        self.wfile.write(payload)

    def do_GET(self):
        assert self.path == "/health"
        self.reply({"status": "ok"})

    def do_POST(self):
        assert self.path == "/v1/embeddings"
        inputs = json.loads(self.rfile.read(int(self.headers["Content-Length"])))["input"]
        self.reply({"data": [{"index": i, "embedding": [3, 4]} for i, _ in enumerate(inputs)]})


def check_socket_policy():
    # No TCP socket can be opened by the launched process, in either IP family.
    for family in (socket.AF_INET, socket.AF_INET6):
        try:
            with socket.socket(family, socket.SOCK_STREAM):
                raise AssertionError(f"TCP socket opened in family {family}")
        except OSError as exc:
            if exc.errno != errno.EPERM:
                raise
    with socket.socket(socket.AF_UNIX, socket.SOCK_STREAM):
        pass


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("--check-socket-policy", action="store_true")
    parser.add_argument("--host")
    config, _ = parser.parse_known_args()
    check_socket_policy()
    if config.check_socket_policy:
        return
    with socketserver.UnixStreamServer(config.host, Handler) as server:
        assert stat.S_IMODE(Path(config.host).stat().st_mode) == 0o600
        server.serve_forever()


if __name__ == "__main__":
    main()
