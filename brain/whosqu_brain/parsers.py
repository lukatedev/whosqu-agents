"""Standard-library parsers, used only by the sandbox worker in production."""

import csv
import io
import json
import re
import zipfile
from html.parser import HTMLParser
from pathlib import PurePath
from xml.etree import ElementTree

from .limits import MAX_BYTES, TooLarge, check_size


class TextHTML(HTMLParser):
    def __init__(self):
        super().__init__()
        self.parts = []
        self.hidden = 0

    def handle_starttag(self, tag, attrs):
        if tag in ("script", "style"):
            self.hidden += 1
        elif tag in ("p", "br", "div", "h1", "h2", "h3", "li", "tr"):
            self.parts.append("\n")

    def handle_endtag(self, tag):
        if tag in ("script", "style") and self.hidden:
            self.hidden -= 1

    def handle_data(self, data):
        if not self.hidden:
            self.parts.append(data)


def _name(element):
    return element.tag.rsplit("}", 1)[-1]


def _xml(archive, name):
    data = archive.read(name)
    check_size(data)
    # Office documents use UTF-8 XML without a DTD. Reject entity declarations
    # before asking the XML parser to build a tree.
    text = data.decode("utf-8-sig")
    if re.search(r"<!\s*(?:DOCTYPE|ENTITY)\b", text, re.IGNORECASE):
        raise ValueError("unsupported XML declaration")
    return ElementTree.fromstring(text)


def _text(element):
    return "".join(node.text or "" for node in element.iter() if _name(node) == "t")


def _office(data, suffix):
    with zipfile.ZipFile(io.BytesIO(data)) as archive:
        entries = archive.infolist()
        if len(entries) > 10000 or sum(i.file_size for i in entries) > MAX_BYTES:
            raise TooLarge("expanded archive exceeds parser limits")
        names = {i.filename for i in entries}
        if len(names) != len(entries):
            raise ValueError("duplicate archive entries")
        for entry in entries:
            name = entry.filename.replace("\\", "/")
            if name.startswith("/") or ".." in name.split("/") or entry.flag_bits & 1:
                raise ValueError("invalid archive entry")
        if suffix == ".docx":
            roots = [_xml(archive, "word/document.xml")]
        elif suffix == ".pptx":
            slides = [name for name in names if re.fullmatch(r"ppt/slides/slide\d+\.xml", name)]
            slides.sort(key=lambda name: int(re.search(r"(\d+)\.xml$", name)[1]))
            roots = (_xml(archive, name) for name in slides)
        else:
            return _spreadsheet(archive, names)
        return "\n".join(_text(el) for root in roots for el in root.iter() if _name(el) == "p")


def _spreadsheet(archive, names):
    shared = []
    if "xl/sharedStrings.xml" in names:
        shared = [_text(el) for el in _xml(archive, "xl/sharedStrings.xml") if _name(el) == "si"]
    output = io.StringIO()
    size = 0
    for name in sorted(names):
        if not re.fullmatch(r"xl/worksheets/sheet\d+\.xml", name):
            continue
        for row in _xml(archive, name).iter():
            if _name(row) != "row":
                continue
            for cell in row:
                if _name(cell) != "c":
                    continue
                value = next((el.text or "" for el in cell if _name(el) == "v"), "")
                if cell.get("t") == "s":
                    index = int(value)
                    if not 0 <= index < len(shared):
                        raise ValueError("invalid shared string index")
                    value = shared[index]
                elif cell.get("t") == "inlineStr":
                    value = _text(cell)
                size += len(value.encode("utf-8")) + 3
                if size > MAX_BYTES:
                    raise TooLarge("spreadsheet output exceeds 10 MiB")
                output.write(value + " | ")
            output.write("\n")
            size += 1
            if size > MAX_BYTES:
                raise TooLarge("spreadsheet output exceeds 10 MiB")
    return output.getvalue()


MAX_PDF_PAGES = 2000


def _pdf(data):
    try:
        import pypdf
    except ImportError as exc:
        raise ValueError("parser dependency not installed") from exc
    reader = pypdf.PdfReader(io.BytesIO(data))
    if reader.is_encrypted:
        raise ValueError("encrypted PDF")
    if len(reader.pages) > MAX_PDF_PAGES:
        raise TooLarge("PDF has too many pages")
    output, size = [], 0
    for page in reader.pages:
        text = page.extract_text() or ""
        size += len(text.encode("utf-8")) + 2
        if size > MAX_BYTES:
            raise TooLarge("PDF text exceeds 10 MiB")
        output.append(text)
    return "\n\n".join(output)


def parse(data: bytes, filename: str, mime: str = "") -> dict:
    check_size(data)
    path = PurePath(filename)
    suffix = path.suffix.lower()
    if suffix == ".pdf" or mime == "application/pdf":
        text = _pdf(data)
    elif suffix in (".docx", ".xlsx", ".pptx"):
        text = _office(data, suffix)
    elif suffix in (".txt", ".md", ".markdown", ".csv", ".json", ".html", ".htm"):
        text = data.decode("utf-8-sig")
        if suffix == ".csv":
            csv.field_size_limit(MAX_BYTES)
            text = "\n".join(" | ".join(row) for row in csv.reader(io.StringIO(text)))
        elif suffix in (".html", ".htm"):
            parser = TextHTML()
            parser.feed(text)
            parser.close()
            text = "".join(parser.parts)
        elif suffix == ".json":
            json.loads(text)
    else:
        raise ValueError("unsupported file type")
    check_size(text)
    return {"title": path.stem, "markdown": text}
