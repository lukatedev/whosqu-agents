"""Entrypoint mounted with a fixed set of files by the parser sandbox."""

import json
import resource
import sys

from whosqu_brain import chatimport, parsers
from whosqu_brain.limits import MAX_BYTES, MAX_WIRE_BYTES, TooLarge, check_size


def main():
    resource.setrlimit(resource.RLIMIT_AS, (384 << 20, 384 << 20))
    resource.setrlimit(resource.RLIMIT_CPU, (15, 15))
    resource.setrlimit(resource.RLIMIT_FSIZE, (MAX_WIRE_BYTES, MAX_WIRE_BYTES))
    route, filename, options = sys.argv[1:]
    try:
        data = sys.stdin.buffer.read(MAX_BYTES + 1)
        check_size(data)
        opts = json.loads(options)
        if route == "parse":
            value = parsers.parse(data, filename, **opts)
        elif route == "chat-import":
            value = chatimport.parse(data, filename, **opts)
        else:
            raise ValueError("unsupported parser")
        result = {"result": value}
    except TooLarge:
        result = {"status": 413, "error": "payload exceeds 10 MiB"}
    except Exception:
        # Any other failure while parsing hostile bytes (csv.Error, zlib.error, EOFError,
        # MemoryError under RLIMIT_AS, pypdf errors, ...) is a bad document, not an outage.
        result = {"status": 400, "error": "invalid or unsupported document"}
    json.dump(result, sys.stdout, ensure_ascii=False, allow_nan=False)


if __name__ == "__main__":
    main()
