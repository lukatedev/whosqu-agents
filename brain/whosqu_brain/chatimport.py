"""Read bounded pages of WhatsApp export lines without storing cursors."""

import hashlib
import re

from .limits import check_size

STAMP = r"^\[?\d{1,4}[/.\-]\d{1,2}[/.\-]\d{1,4},?\s+\d{1,2}:\d{2}(?::\d{2})?(?:\s?[AaPp]\.?\s?[Mm]\.?)?\]?\s*(?:-\s*)?"
# A line with a timestamp but no "sender:" is a system notice.
TIMESTAMP = re.compile(STAMP)
HEADER = re.compile(STAMP + r"([^:]+):\s(.*)$")
INVISIBLE = re.compile("[\u200b-\u200f\u202a-\u202e\u2066-\u2069\ufeff]")
MEDIA = re.compile(
    r"^<[^>]*(omitid|omitted|adjunt|attached)[^>]*>$"
    r"|^(imagen|video|audio|sticker|gif|documento|image|document) (omitid[oa]|omitted)$"
    r"|\((archivo adjunto|file attached)\)$",
    re.IGNORECASE,
)
# Longer lines are pasted documents or encoded data, not conversation.
MAX_LINE = 2000


def parse(
    data: bytes, filename: str, cursor: dict | None = None, max_lines: int = 300
) -> dict:
    if not filename.lower().endswith(".txt") or not 1 <= max_lines <= 3000:
        raise ValueError("invalid import")
    check_size(data)
    digest = hashlib.sha256(data).hexdigest()
    cursor = cursor or {"sha256": digest, "line": 0}
    if cursor.get("sha256") != digest or type(cursor.get("line")) is not int:
        raise ValueError("cursor does not match export")
    lines = data.decode("utf-8-sig").split("\n")
    if lines[-1] == "":
        lines.pop()
    start = cursor["line"]
    if not 0 <= start <= len(lines):
        raise ValueError("invalid cursor")
    end = min(start + max_lines, len(lines))
    messages = []
    active = None  # the message that continuation lines belong to
    for i, raw in enumerate(lines[:end]):
        line = INVISIBLE.sub("", raw).rstrip("\r")
        if TIMESTAMP.match(line):
            active = None
            match = HEADER.match(line)
            if (
                not match
                or len(line) > MAX_LINE
                or MEDIA.search(match.group(2).strip())
            ):
                continue
            active = {"line": i + 1, "sender": match.group(1), "text": match.group(2)}
            if i >= start:
                messages.append(active)
        elif active is not None and i >= start:
            if len(line) > MAX_LINE or MEDIA.search(line.strip()):
                continue
            if not messages or messages[-1] is not active:
                # The message began on an earlier page.
                active = {"line": i + 1, "sender": active["sender"], "text": line}
                messages.append(active)
            else:
                active["text"] += "\n" + line
    return {
        "sha256": digest,
        "cursor": {"sha256": digest, "line": end},
        "total_lines": len(lines),
        "messages": messages,
    }
