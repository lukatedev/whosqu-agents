"""HTTP callbacks to the engine over its configured Unix socket."""

import http.client
import json
import os
import socket
import stat

from .limits import MAX_WIRE_BYTES


class CallbackUnavailable(Exception):
    pass


class UnixConnection(http.client.HTTPConnection):
    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
        self.sock.settimeout(self.timeout)
        self.sock.connect(self.host)


def call(endpoint: str, payload: dict) -> dict:
    path = os.environ.get("WHOSQU_ENGINE_SOCKET")
    if not path or not os.path.isabs(path):
        raise ValueError("engine socket is not configured")
    parent, endpoint_info = os.lstat(os.path.dirname(path)), os.lstat(path)
    if not stat.S_ISDIR(parent.st_mode) or stat.S_IMODE(parent.st_mode) != 0o700:
        raise ValueError("engine callback directory is not private")
    if not stat.S_ISSOCK(endpoint_info.st_mode) or stat.S_IMODE(endpoint_info.st_mode) != 0o600:
        raise ValueError("engine callback socket is not private")
    connection = UnixConnection(path, timeout=120)
    try:
        # The default Host header would be the socket path, which servers reject.
        headers = {"Host": "engine", "Content-Type": "application/json"}
        connection.request("POST", endpoint, json.dumps(payload), headers)
        response = connection.getresponse()
        raw = response.read(MAX_WIRE_BYTES + 1)
        if response.status != 200 or len(raw) > MAX_WIRE_BYTES:
            raise CallbackUnavailable()
        result = json.loads(raw)
        if not isinstance(result, dict):
            raise TypeError("invalid engine response")
        return result
    finally:
        connection.close()
