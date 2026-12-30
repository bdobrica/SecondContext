"""Digital PDF, DOCX and EPUB extraction. Called only by the bounded subprocess."""

import re
from io import BytesIO
from pathlib import PurePosixPath
from urllib.parse import unquote
from zipfile import ZIP_DEFLATED, ZIP_STORED, BadZipFile, ZipFile

from defusedxml.common import DefusedXmlException
from defusedxml.ElementTree import fromstring as xml_fromstring
from defusedxml.ElementTree import iterparse
from docx import Document
from docx.oxml.ns import qn
from docx.table import Table
from docx.text.paragraph import Paragraph
from lxml import etree as lxml_etree
from lxml import html as lxml_html
from pypdf import PdfReader, apply_configuration
from pypdf.errors import LimitReachedError

from knowledge_bootstrap.config import Settings
from knowledge_bootstrap.parsers import Block, ParsedDocument, ParseError, validate_document


def _clean_text(text: str) -> str:
    text = text.replace("\r\n", "\n").replace("\r", "\n")
    if any((ord(c) < 32 and c not in "\n\t") or 127 <= ord(c) < 160 for c in text):
        raise ParseError("invalid_extracted_text", "Extracted text contains unsupported controls")
    return "\n".join(line.rstrip() for line in text.split("\n")).strip()


def _pdf(data: bytes, settings: Settings) -> ParsedDocument:
    stream_limit = settings.max_pdf_stream_bytes
    with apply_configuration(
        maximum_declared_stream_length=stream_limit,
        array_based_stream_maximum_output_length=stream_limit,
        zlib_maximum_output_length=stream_limit,
        lzw_maximum_output_length=stream_limit,
        run_length_maximum_output_length=stream_limit,
        flate_maximum_row_length=stream_limit,
        image_maximum_buffer_size=stream_limit,
        page_tree_maximum_entries=settings.max_document_objects,
        page_tree_maximum_depth=settings.max_parse_depth,
        xform_maximum_invocations_per_extraction=settings.max_document_objects,
        jbig2dec_binary=None,
    ):
        reader = PdfReader(BytesIO(data), strict=True)
        if reader.is_encrypted:
            raise ParseError(
                "pdf_encrypted", "Encrypted PDFs are unsupported; upload a decrypted copy"
            )
        objects = sum(len(entries) for entries in reader.xref.values()) + len(reader.xref_objStm)
        if objects > settings.max_document_objects:
            raise ParseError("pdf_resource_limit", "PDF exceeds the object limit")
        count = len(reader.pages)
        if count > settings.max_pdf_pages:
            raise ParseError("pdf_resource_limit", "PDF exceeds the page limit")
        blocks, pages, low_text = [], [], []
        decompressed = 0
        text_bytes = 0
        for number, page in enumerate(reader.pages, start=1):
            contents = page.get_contents()
            if contents is not None:
                size = len(contents.get_data())
                decompressed += size
                if size > stream_limit or decompressed > settings.max_decompressed_bytes:
                    raise ParseError("pdf_resource_limit", "PDF exceeds the decoded content limit")
            text = _clean_text(
                page.extract_text(extraction_mode="layout", layout_mode_strip_rotated=False)
                if contents is not None
                else ""
            )
            text_bytes += len(text.encode())
            if text_bytes > settings.max_normalized_bytes:
                raise ParseError(
                    "normalized_too_large", "Extracted PDF exceeds the output byte limit"
                )
            if sum(c.isalnum() for c in text) < settings.min_pdf_text_chars:
                low_text.append(number)
            # Layout extraction retains vertical gaps; a gap is a paragraph boundary.
            for paragraph in re.split(r"\n[ \t]*\n+", text):
                if paragraph.strip():
                    blocks.append(
                        Block("paragraph", paragraph.strip(), page_start=number, page_end=number)
                    )
            if len(blocks) > settings.max_parse_nodes:
                raise ParseError("structure_too_large", "PDF exceeds the block limit")
            pages.append(text)
        text = "\n\n".join(page for page in pages if page)
        if sum(c.isalnum() for c in text) < settings.min_pdf_text_chars or len(low_text) == count:
            raise ParseError(
                "pdf_text_unavailable",
                "PDF has insufficient digital text; scanned/image-only or empty PDFs need OCR, "
                "which is unsupported",
            )
        return ParsedDocument(
            "pdf",
            text,
            blocks,
            extra_metadata={"page_count": count, "pages_with_low_text": low_text},
        )


def _looks_like_xml(content: bytes) -> bool:
    sample = content[:64]
    if sample.startswith(b"\xef\xbb\xbf"):
        sample = sample[3:]
    elif sample.startswith((b"\xff\xfe", b"\xfe\xff")):
        try:
            decoded = content[:128].decode("utf-16", errors="ignore").lstrip()
        except Exception:
            return False
        return decoded.startswith("<")
    return sample.lstrip().startswith(b"<")


def _resolve_opc_rel_target(rels_member: str, target: str) -> str | None:
    if "\\" in target:
        raise ParseError("invalid_docx", "DOCX relationship contains an invalid target path")
    if target.startswith("/"):
        resolved = PurePosixPath(target.lstrip("/"))
    else:
        rels_path = PurePosixPath(rels_member)
        if rels_path.parent.name == "_rels":
            base = rels_path.parent.parent
        else:
            base = rels_path.parent
        resolved = base / target
    normalized_parts = []
    for part in resolved.parts:
        if part in {"", "."}:
            continue
        if part == "..":
            if not normalized_parts:
                raise ParseError("invalid_docx", "DOCX relationship escapes package root")
            normalized_parts.pop()
            continue
        normalized_parts.append(part)
    return "/".join(normalized_parts) if normalized_parts else None


def _preflight_xml_part(
    content: bytes, settings: Settings, nodes: int
) -> tuple[int, list[tuple[str, dict[str, str]]]]:
    depth = 0
    records: list[tuple[str, dict[str, str]]] = []
    for event, element in iterparse(BytesIO(content), events=("start", "end"), forbid_dtd=True):
        if event == "start":
            depth += 1
            nodes += 1
            if depth > settings.max_parse_depth or nodes > settings.max_document_objects:
                raise ParseError("docx_resource_limit", "DOCX exceeds XML structure limits")
            # Word grid spans can expand a few XML nodes into huge Python cell lists.
            if element.tag in {qn("w:gridSpan"), qn("w:gridBefore"), qn("w:gridAfter")}:
                value = element.get(qn("w:val"), "1")
                if len(value) > 6 or not value.isdigit() or int(value) > settings.max_parse_nodes:
                    raise ParseError("docx_resource_limit", "DOCX exceeds table grid limits")
            local = element.tag.rsplit("}", 1)[-1]
            if local in {"Default", "Override", "Relationship"}:
                records.append((local, dict(element.attrib)))
        else:
            depth -= 1
            element.clear()
    return nodes, records


def _preflight_docx(data: bytes, settings: Settings) -> None:
    """Check declared and actual expansion, CRCs and XML before python-docx loads it.

    No member is extracted to disk. Defused XML forbids DTD/entities/external references,
    even in UTF-16 XML. All XML/relationship parts and OPC-mapped XML targets are checked,
    regardless of filename extension.
    """
    with ZipFile(BytesIO(data)) as archive:
        members = archive.infolist()
        if len(members) > settings.max_archive_members:
            raise ParseError("docx_resource_limit", "DOCX exceeds the ZIP member limit")
        names = [member.filename for member in members]
        if len(names) != len(set(names)) or not {"[Content_Types].xml", "word/document.xml"} <= set(
            names
        ):
            raise ParseError("invalid_docx", "ZIP is not an unambiguous DOCX package")
        declared = 0
        for member in members:
            path = PurePosixPath(member.filename)
            if path.is_absolute() or ".." in path.parts or "\\" in member.filename:
                raise ParseError("invalid_docx", "DOCX contains an invalid member path")
            if member.flag_bits & 1 or member.compress_type not in {ZIP_STORED, ZIP_DEFLATED}:
                raise ParseError("invalid_docx", "Unsupported ZIP encryption or compression")
            if member.filename.lower().endswith("vbaproject.bin"):
                raise ParseError("invalid_docx", "Macro-enabled documents are unsupported")
            declared += member.file_size
            if (
                declared > settings.max_decompressed_bytes
                or member.file_size > max(1, member.compress_size) * settings.max_compression_ratio
            ):
                raise ParseError("docx_resource_limit", "DOCX exceeds ZIP expansion limits")
        expanded, nodes = 0, 0
        contents: dict[str, bytes] = {}
        lower_lookup: dict[str, str] = {}
        for member in members:
            with archive.open(member) as stream:
                content = stream.read(settings.max_decompressed_bytes - expanded + 1)
            expanded += len(content)
            if expanded > settings.max_decompressed_bytes:
                raise ParseError("docx_resource_limit", "DOCX exceeds ZIP expansion limits")
            contents[member.filename] = content
            lower_lookup[member.filename.lower()] = member.filename

        xml_extensions: set[str] = {"xml", "rels"}
        xml_targets: set[str] = set()
        checked: set[str] = set()

        def inspect(member_name: str) -> None:
            nonlocal nodes
            if member_name in checked:
                return
            checked.add(member_name)
            nodes, records = _preflight_xml_part(contents[member_name], settings, nodes)
            for local, attrs in records:
                if local == "Default":
                    ext = attrs.get("Extension", "").strip().lstrip(".").lower()
                    ctype = attrs.get("ContentType", "").lower()
                    if ext and "xml" in ctype:
                        xml_extensions.add(ext)
                elif local == "Override":
                    part = attrs.get("PartName", "").strip().lstrip("/")
                    ctype = attrs.get("ContentType", "").lower()
                    if part and "xml" in ctype:
                        matched = lower_lookup.get(part.lower())
                        if matched is not None:
                            xml_targets.add(matched)
                elif local == "Relationship":
                    if attrs.get("TargetMode", "").strip().lower() == "external":
                        continue
                    target = attrs.get("Target", "").strip()
                    if not target:
                        continue
                    resolved = _resolve_opc_rel_target(member_name, target)
                    if resolved is None:
                        continue
                    matched = lower_lookup.get(resolved.lower())
                    if matched is not None and _looks_like_xml(contents[matched]):
                        xml_targets.add(matched)

        inspect("[Content_Types].xml")
        for name in names:
            ext = name.rsplit(".", 1)[-1].lower() if "." in name else ""
            if ext in xml_extensions or name in xml_targets or _looks_like_xml(contents[name]):
                inspect(name)
        while pending := xml_targets - checked:
            for name in sorted(pending):
                inspect(name)


def _properties(paragraph: Paragraph, settings: Settings):
    if paragraph._p.pPr is not None:
        yield paragraph._p.pPr
    style, seen = paragraph.style, set()
    while style is not None:
        if style.style_id in seen or len(seen) >= settings.max_parse_depth:
            raise ParseError("invalid_docx", "DOCX contains cyclic or excessive style inheritance")
        seen.add(style.style_id)
        if style.element.pPr is not None:
            yield style.element.pPr
        style = style.base_style


def _paragraph_structure(paragraph: Paragraph, settings: Settings):
    outline, numbering = None, None
    for properties in _properties(paragraph, settings):
        if outline is None and (element := properties.find(qn("w:outlineLvl"))) is not None:
            outline = int(element.get(qn("w:val")))
        if numbering is None and (element := properties.find(qn("w:numPr"))) is not None:
            num = element.find(qn("w:numId"))
            level = element.find(qn("w:ilvl"))
            if num is not None:
                numbering = (
                    num.get(qn("w:val")),
                    int(level.get(qn("w:val"))) if level is not None else 0,
                )
    if outline is not None:
        heading = outline + 1 if 0 <= outline <= 8 else None
    else:
        match = re.fullmatch(r"Heading ([1-9])", paragraph.style.name or "", re.IGNORECASE)
        heading = int(match[1]) if match else None
    if numbering and (numbering[0] == "0" or not 0 <= numbering[1] <= 8):
        numbering = None
    return heading, numbering


def _list_kind(document, num_id: str, level: int) -> str:
    numbering = document.part.numbering_part.element
    num = next((n for n in numbering.findall(qn("w:num")) if n.get(qn("w:numId")) == num_id), None)
    if num is not None:
        abstract_id = num.find(qn("w:abstractNumId")).get(qn("w:val"))
        for abstract in numbering.findall(qn("w:abstractNum")):
            if abstract.get(qn("w:abstractNumId")) == abstract_id:
                for definition in abstract.findall(qn("w:lvl")):
                    if definition.get(qn("w:ilvl")) == str(level):
                        fmt = definition.find(qn("w:numFmt"))
                        return (
                            "bullet"
                            if fmt is not None and fmt.get(qn("w:val")) == "bullet"
                            else "number"
                        )
    return "number"


def _table_text(table: Table, settings: Settings, depth: int = 1) -> str:
    if depth > settings.max_parse_depth:
        raise ParseError("docx_resource_limit", "DOCX exceeds table nesting limits")
    rows = []
    seen = set()
    cells = 0
    for row in table.rows:
        values = []
        for cell in row.cells:
            cells += 1
            if cells > settings.max_parse_nodes:
                raise ParseError("docx_resource_limit", "DOCX exceeds the table cell limit")
            if cell._tc in seen:
                values.append("")  # Keep grid position without repeating merged-cell text.
                continue
            seen.add(cell._tc)
            parts = [
                item.text if isinstance(item, Paragraph) else _table_text(item, settings, depth + 1)
                for item in cell.iter_inner_content()
            ]
            value = _clean_text("\n".join(parts)).replace("|", "\\|").replace("\n", " / ")
            values.append(value)
        rows.append(" | ".join(values))
    return "\n".join(rows)


def _docx(data: bytes, settings: Settings) -> ParsedDocument:
    _preflight_docx(data, settings)
    document = Document(BytesIO(data))
    blocks, headings, counters = [], [], {}
    title = None
    total = 0
    for item in document.iter_inner_content():
        level, numbering = (
            _paragraph_structure(item, settings) if isinstance(item, Paragraph) else (None, None)
        )
        text = _clean_text(
            item.text if isinstance(item, Paragraph) else _table_text(item, settings)
        )
        if not text:
            continue
        kind = "table" if isinstance(item, Table) else "paragraph"
        if level is not None:
            while headings and headings[-1][0] >= level:
                headings.pop()
            headings.append((level, text))
            title = title or text
            kind = "heading"
        elif numbering:
            num_id, list_level = numbering
            key = (num_id, list_level)
            counters[key] = counters.get(key, 0) + 1
            for deeper in list(counters):
                if deeper[0] == num_id and deeper[1] > list_level:
                    del counters[deeper]
            marker = (
                "-" if _list_kind(document, num_id, list_level) == "bullet" else f"{counters[key]}."
            )
            text = "  " * list_level + marker + " " + text
            kind, level = "list", list_level + 1
        elif isinstance(item, Paragraph) and item.style.name == "Title":
            title = title or text
        total += len(text.encode())
        if total > settings.max_normalized_bytes:
            raise ParseError("normalized_too_large", "Extracted DOCX exceeds the output byte limit")
        blocks.append(Block(kind, text, [label for _, label in headings], level=level))
        if len(blocks) > settings.max_parse_nodes:
            raise ParseError("structure_too_large", "DOCX exceeds the block limit")
    if not blocks:
        raise ParseError("docx_text_unavailable", "DOCX has no supported body text")
    return ParsedDocument("docx", "\n\n".join(block.text for block in blocks), blocks, title)


_EPUB_CHROME = {
    "script",
    "style",
    "noscript",
    "nav",
    "template",
    "svg",
    "canvas",
    "iframe",
    "form",
}
_EPUB_BLOCK_TAGS = {"p", "pre", "li", "table", "blockquote", "h1", "h2", "h3", "h4", "h5", "h6"}


def _safe_epub_member(base_dir: PurePosixPath, href: str) -> str:
    clean_href = unquote(href.split("#", 1)[0].split("?", 1)[0]).strip()
    if not clean_href or "\\" in clean_href or clean_href.startswith("/"):
        raise ParseError("invalid_epub", "EPUB contains an invalid internal path")
    parts: list[str] = []
    for part in (base_dir / PurePosixPath(clean_href)).parts:
        if part in {"", "."}:
            continue
        if part == "..":
            if not parts:
                raise ParseError("invalid_epub", "EPUB path escapes archive root")
            parts.pop()
            continue
        parts.append(part)
    return "/".join(parts)


def _epub_element_text(element) -> str:
    return re.sub(r"\s+", " ", " ".join(element.itertext())).strip()


def _epub_table_text(table) -> str:
    rows = []
    for tr in table.xpath(".//tr"):
        cells = [_epub_element_text(cell).replace("|", "\\|") for cell in tr.xpath("./th|./td")]
        if any(cells):
            rows.append(" | ".join(cells))
    return "\n".join(rows)


def _epub(data: bytes, settings: Settings) -> ParsedDocument:
    with ZipFile(BytesIO(data)) as archive:
        infos = archive.infolist()
        if len(infos) > settings.max_archive_members:
            raise ParseError("epub_resource_limit", "EPUB exceeds the archive member limit")
        total_uncompressed = 0
        members: dict[str, object] = {}
        for info in infos:
            name = info.filename
            if (
                name.startswith("/")
                or "\\" in name
                or ".." in PurePosixPath(name).parts
                or (info.flag_bits & 0x1)
            ):
                raise ParseError(
                    "invalid_epub", "EPUB contains unsafe or encrypted archive entries"
                )
            if info.compress_type not in {ZIP_STORED, ZIP_DEFLATED}:
                raise ParseError("invalid_epub", "EPUB uses an unsupported compression method")
            total_uncompressed += info.file_size
            if total_uncompressed > settings.max_decompressed_bytes:
                raise ParseError("epub_resource_limit", "EPUB exceeds the decompressed size limit")
            if (
                info.compress_size > 0
                and info.file_size / info.compress_size > settings.max_compression_ratio
            ):
                raise ParseError("epub_resource_limit", "EPUB exceeds the compression ratio limit")
            members[name] = info

        if "mimetype" in members:
            mimetype = archive.read("mimetype").decode("utf-8", errors="ignore").strip()
            if mimetype != "application/epub+zip":
                raise ParseError("invalid_epub", "EPUB mimetype entry is invalid")
        if "META-INF/container.xml" not in members:
            raise ParseError("invalid_epub", "EPUB is missing META-INF/container.xml")

        container = xml_fromstring(archive.read("META-INF/container.xml"))
        rootfile_path = None
        for elem in container.iter():
            if elem.tag.endswith("rootfile") and elem.attrib.get("full-path"):
                rootfile_path = elem.attrib["full-path"]
                break
        if not rootfile_path:
            raise ParseError("invalid_epub", "EPUB container has no OPF rootfile")
        opf_member = _safe_epub_member(PurePosixPath("."), rootfile_path)
        if opf_member not in members:
            raise ParseError("invalid_epub", "EPUB OPF package is missing from archive")

        opf = xml_fromstring(archive.read(opf_member))
        opf_dir = PurePosixPath(opf_member).parent
        title = None
        authors: list[str] = []
        language = None
        manifest: dict[str, tuple[str, str]] = {}
        spine_ids: list[str] = []
        for elem in opf.iter():
            tag = elem.tag.rsplit("}", 1)[-1].lower()
            if tag == "title" and not title and elem.text and elem.text.strip():
                title = _clean_text(elem.text)[:500]
            elif tag == "creator" and elem.text and elem.text.strip():
                author = _clean_text(elem.text)[:200]
                if author and author not in authors and len(authors) < 16:
                    authors.append(author)
            elif tag == "language" and not language and elem.text and elem.text.strip():
                language = elem.text.strip()[:32]
            elif tag == "item" and elem.attrib.get("id") and elem.attrib.get("href"):
                manifest[elem.attrib["id"]] = (
                    elem.attrib["href"],
                    elem.attrib.get("media-type", "").lower(),
                )
            elif tag == "itemref" and elem.attrib.get("idref"):
                spine_ids.append(elem.attrib["idref"])

        if not spine_ids:
            raise ParseError("invalid_epub", "EPUB spine contains no readable items")

        blocks: list[Block] = []
        headings: list[tuple[int, str]] = []
        total_bytes = 0
        chapters_parsed = 0
        seen_members: set[str] = set()
        for item_id in spine_ids:
            entry = manifest.get(item_id)
            if not entry:
                continue
            href, media_type = entry
            if media_type and media_type not in {
                "application/xhtml+xml",
                "text/html",
                "application/x-dtbook+xml",
            }:
                continue
            chapter_member = _safe_epub_member(opf_dir, href)
            if chapter_member in seen_members or chapter_member not in members:
                continue
            seen_members.add(chapter_member)
            raw_chapter = archive.read(chapter_member)
            if not raw_chapter.strip():
                continue
            try:
                parser = lxml_html.HTMLParser(no_network=True, huge_tree=False, recover=True)
                root = lxml_html.document_fromstring(raw_chapter, parser=parser)
            except (lxml_etree.LxmlError, ValueError):
                continue
            for elem in list(root.iter()):
                if (
                    isinstance(elem.tag, str)
                    and elem.tag.lower() in _EPUB_CHROME
                    and elem.getparent() is not None
                ):
                    elem.drop_tree()
            bodies = root.xpath("//body")
            body = bodies[0] if bodies else root
            chapter_added = False
            for elem in body.iter():
                if not isinstance(elem.tag, str):
                    continue
                tag = elem.tag.lower()
                if tag not in _EPUB_BLOCK_TAGS:
                    continue
                # Avoid duplicating nested block elements already captured by an ancestor table/pre.
                if any(
                    isinstance(anc.tag, str) and anc.tag.lower() in {"table", "pre"}
                    for anc in elem.iterancestors()
                ):
                    continue
                if tag == "table":
                    text = _clean_text(_epub_table_text(elem))
                    kind, level = "table", None
                elif tag == "pre":
                    text = _clean_text("".join(elem.itertext()))
                    kind, level = "code", None
                elif tag in {"h1", "h2", "h3", "h4", "h5", "h6"}:
                    text = _clean_text(_epub_element_text(elem))
                    kind, level = "heading", int(tag[1])
                elif tag == "li":
                    text = _clean_text(_epub_element_text(elem))
                    kind, level = "list", 1
                else:
                    text = _clean_text(_epub_element_text(elem))
                    kind, level = "paragraph", None
                if not text:
                    continue
                if kind == "heading" and level is not None:
                    while headings and headings[-1][0] >= level:
                        headings.pop()
                    headings.append((level, text))
                    title = title or text
                total_bytes += len(text.encode())
                if total_bytes > settings.max_normalized_bytes:
                    raise ParseError(
                        "normalized_too_large", "Extracted EPUB exceeds the output byte limit"
                    )
                blocks.append(Block(kind, text, [label for _, label in headings], level=level))
                if len(blocks) > settings.max_parse_nodes:
                    raise ParseError("structure_too_large", "EPUB exceeds the block limit")
                chapter_added = True
            if chapter_added:
                chapters_parsed += 1

    if not blocks:
        raise ParseError("epub_text_unavailable", "EPUB has no readable text content")
    extra: dict[str, object] = {"chapter_count": chapters_parsed}
    if authors:
        extra["authors"] = authors
    if language:
        extra["language"] = language
    return ParsedDocument(
        "epub",
        "\n\n".join(block.text for block in blocks),
        blocks,
        title=title,
        extra_metadata=extra,
    )


def parse_file(data: bytes, fmt: str, settings: Settings) -> ParsedDocument:
    # Quiet third-party diagnostics: malformed content must not leak into logs/results.
    try:
        if fmt == "pdf":
            document = _pdf(data, settings)
        elif fmt == "docx":
            document = _docx(data, settings)
        elif fmt == "epub":
            document = _epub(data, settings)
        else:
            raise ParseError(
                "unsupported_format", "Supported binary formats are PDF, DOCX and EPUB"
            )
        return validate_document(document, settings)
    except ParseError:
        raise
    except LimitReachedError:
        raise ParseError("pdf_resource_limit", "PDF exceeds parser resource limits") from None
    except (BadZipFile, DefusedXmlException):
        code = "invalid_epub" if fmt == "epub" else "invalid_docx"
        label = "EPUB" if fmt == "epub" else "DOCX"
        raise ParseError(code, f"Malformed or unsafe {label} package") from None
    except MemoryError:
        raise
    except Exception:
        raise ParseError("invalid_" + fmt, "Malformed or unsupported file") from None
