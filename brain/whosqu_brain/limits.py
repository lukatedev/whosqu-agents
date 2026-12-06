"""Shared logical payload limit and bounded JSON envelope."""

MAX_BYTES = 10 << 20
MAX_WIRE_BYTES = 6 * MAX_BYTES + (2 << 20)


class TooLarge(ValueError):
    pass


def check_size(data):
    length = len(data.encode("utf-8")) if isinstance(data, str) else len(data)
    if length > MAX_BYTES:
        raise TooLarge("payload exceeds 10 MiB")
