"""Split Markdown at headings and paragraphs under a conservative byte budget."""

import re

from .limits import check_size


def chunk(markdown: str, strategy: str = "heading", max_tokens: int = 512) -> list[dict]:
    check_size(markdown)
    if strategy not in ("heading", "paragraph") or type(max_tokens) is not int or not 1 <= max_tokens <= 2048:
        raise ValueError("invalid chunk strategy or limit")
    limit = max_tokens * 2
    heading = ""
    result = []
    current = b""

    def emit():
        nonlocal current
        if current.strip():
            result.append(
                {"ordinal": len(result), "text": current.decode("utf-8").strip(), "meta": {"heading": heading}}
            )
        current = b""

    for paragraph in re.split(r"\n\s*\n|(?=^#{1,6}\s)", markdown, flags=re.MULTILINE):
        paragraph = paragraph.strip()
        if not paragraph:
            continue
        if re.match(r"^#{1,6}\s", paragraph):
            if strategy == "heading":
                emit()
            heading = paragraph.splitlines()[0].lstrip("# ").strip()[:128]
        raw = paragraph.encode("utf-8")
        start = 0
        while start < len(raw):
            prefix = b"\n\n" if current else b""
            room = limit - len(current) - len(prefix)
            if len(raw) - start <= room:
                current += prefix + raw[start:]
                break
            # Slice only the next chunk, without re-encoding the whole remainder.
            part = raw[start : start + max(room, 0)].decode("utf-8", errors="ignore")
            if not part:
                if current:
                    emit()
                    continue
                raise ValueError("token limit too small for a UTF-8 character")
            space = max(part.rfind(" "), part.rfind("\n"))
            if space > len(part) // 2:
                part = part[:space]
            encoded = part.encode("utf-8")
            current += prefix + encoded
            start += len(encoded)
            while start < len(raw) and raw[start] in b" \r\t\n":
                start += 1
            emit()
    emit()
    return result
