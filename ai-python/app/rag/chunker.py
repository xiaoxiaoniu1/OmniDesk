"""Markdown frontmatter parser and structure-aware parent/child chunker."""
from __future__ import annotations

import hashlib
import re
from collections.abc import Iterator
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

import yaml

# Structured child chunks now repeat table headers and code fences.
PARENT_CHILD_VERSION = "markdown-parent-child-v5"

_FRONTMATTER_RE = re.compile(r"\A---\n(.*?)\n---\n", re.DOTALL)
_HEADING_RE = re.compile(r"^(#{1,6})\s+(.+?)(?:\s+#+)?$")
_TABLE_SEP_RE = re.compile(r"^\s*\|?\s*:?-{3,}:?\s*(?:\|\s*:?-{3,}:?\s*)+\|?\s*$")
_EXPANDED_BLOCK_RE = re.compile(r"^(?:表格第|表格表头第|代码第)", re.DOTALL)
_FENCE_RE = re.compile(r"^(`{3,}|~{3,})")
_SENTENCE_BREAKS = frozenset({"。", "！", "？", "\n", "；"})


def sha256_hex(data: bytes | str) -> str:
    """Compute lowercase hexadecimal SHA-256 digest of bytes or UTF-8 string."""
    raw = data.encode("utf-8") if isinstance(data, str) else data
    return hashlib.sha256(raw).hexdigest()


def normalize_markdown_newlines(text: str) -> str:
    """Normalize CRLF/CR line endings to LF."""
    return (text or "").replace("\r\n", "\n").replace("\r", "\n")


@dataclass(slots=True)
class ChildChunk:
    """Fine-grained child chunk for dense + sparse hybrid recall."""

    child_id: str
    parent_id: str
    child_index: int
    heading_path: str
    content: str


@dataclass(slots=True)
class ParentChunk:
    """Section-level parent chunk preserving full semantic/table context for rerank & generation."""

    parent_id: str
    parent_index: int
    heading_path: str
    content: str
    children: list[ChildChunk] = field(default_factory=list)


@dataclass(slots=True)
class ParsedMarkdownDocument:
    """Validated Markdown knowledge document with extracted frontmatter metadata and body SHA-256."""

    key: str
    doc_id: str
    app_name: str
    product: str
    title: str
    source_url: str
    language: str
    ingest_status: str
    content_sha256: str
    body: str
    raw_frontmatter: str = ""
    metadata: dict[str, Any] = field(default_factory=dict)


def build_index_signature(
    embedding_fingerprint: str,
    *,
    parent_target: int = 1000,
    parent_max: int = 1400,
    child_target: int = 300,
    child_max: int = 400,
    child_overlap: int = 50,
) -> str:
    """Construct deterministic index signature over embedding fingerprint and chunking parameters."""
    return (
        f"{embedding_fingerprint}/{PARENT_CHILD_VERSION}"
        f"/{parent_target}/{parent_max}/{child_target}/{child_max}/{child_overlap}"
    )


def _frontmatter(text: str) -> tuple[dict[str, Any], str, str]:
    normalized = normalize_markdown_newlines(text)
    match = _FRONTMATTER_RE.match(normalized)
    if not match:
        return {}, "", normalized.lstrip("\n")
    try:
        metadata = yaml.safe_load(match[1])
    except yaml.YAMLError as exc:
        raise ValueError("Invalid Markdown frontmatter") from exc
    if metadata is not None and not isinstance(metadata, dict):
        raise ValueError("Markdown frontmatter must be a YAML mapping")
    return metadata or {}, match[0], normalized[match.end():].lstrip("\n")


def _app_from_key(key: str) -> str:
    parts = Path(key).parts
    if "zh-CN" not in parts or not (pos := parts.index("zh-CN")):
        return ""
    return re.sub(r"[^a-z0-9_]", "_", parts[pos - 1].lower()).strip("_")


def _first_heading(body: str) -> str:
    fence = ""
    for line in body.splitlines():
        text = line.strip()
        if fence:
            if text.startswith(fence) and not text.strip(fence[0]):
                fence = ""
        elif marker := _FENCE_RE.match(text):
            fence = marker[1]
        elif (heading := _HEADING_RE.match(text)) and heading[1] == "#":
            return heading[2].strip()
    return ""


def parse_markdown_document(
    raw_text: str,
    *,
    key: str = "",
    fallback_doc_id: str = "",
    fallback_product: str = "",
    strict_hash: bool = False,
) -> ParsedMarkdownDocument | None:
    """Parse Markdown frontmatter + body.

    Returns `None` if the document is marked `needs_review` or non-Chinese (`language != 'zh-CN'`).
    Raises `ValueError` if `strict_hash=True` and `content_sha256` mismatches the body digest.
    """
    metadata, raw_header, body = _frontmatter(raw_text)
    language = str(metadata.get("language") or "zh-CN").strip()
    if language != "zh-CN":
        return None

    ingest_status = str(metadata.get("ingest_status") or "ready").strip()
    if ingest_status == "needs_review":
        return None
    if strict_hash and ingest_status != "ready":
        raise ValueError(f"Invalid ingest_status={ingest_status!r}")

    issues = metadata.get("issues")
    if strict_hash and issues is not None and (not isinstance(issues, list) or len(issues) > 0):
        raise ValueError("Document has unresolved ingest issues")

    computed_hash = sha256_hex(body)
    declared_hash = str(metadata.get("content_sha256") or "").strip()
    if strict_hash and declared_hash and declared_hash != computed_hash:
        raise ValueError(f"content_sha256 mismatch: declared={declared_hash} actual={computed_hash}")

    title = str(metadata.get("title") or "").strip() or _first_heading(body)
    title = title or (Path(key).stem if key else fallback_doc_id or "Untitled")
    app_name = str(metadata.get("app_name") or "").strip() or _app_from_key(key) or "general"
    product = str(metadata.get("app_display_name") or metadata.get("product") or fallback_product).strip() or app_name

    doc_id = str(metadata.get("doc_id") or fallback_doc_id or "").strip()
    if not doc_id:
        doc_id = Path(key).stem if key else sha256_hex(f"{product}:{title}")[:16]

    source_url = str(metadata.get("source_url") or "").strip()

    return ParsedMarkdownDocument(
        key=key,
        doc_id=doc_id,
        app_name=app_name,
        product=product,
        title=title,
        source_url=source_url,
        language=language,
        ingest_status=ingest_status,
        content_sha256=computed_hash,
        body=body,
        raw_frontmatter=raw_header,
        metadata=metadata,
    )


def render_markdown_with_frontmatter(
    body: str,
    *,
    existing_raw: str | None = None,
    key: str = "",
    doc_id: str = "",
    title: str = "",
    product: str = "",
    app_name: str = "",
    source_url: str = "",
) -> str:
    """Update or synthesize clean YAML frontmatter with fresh `content_sha256` for document save."""
    inline, _, clean_body = _frontmatter(normalize_markdown_newlines(body).lstrip("\n"))
    meta, header, _ = _frontmatter(existing_raw or "")
    if not header:
        app = app_name or str(inline.get("app_name") or "").strip() or _app_from_key(key)
        if not re.fullmatch(r"[a-z][a-z0-9_]{0,63}", app):
            app = "feishu_docs"
        default_title = Path(key).stem if key else "知识文档"
        title = title or str(inline.get("title") or default_title).strip()
        doc_id = doc_id or str(inline.get("doc_id") or "").strip() or (Path(key).stem if key else sha256_hex(title)[:16])
        meta = {
            "doc_id": doc_id,
            "app_name": app,
            "app_display_name": str(inline.get("app_display_name") or inline.get("product") or app).strip(),
            "title": title,
            "source_url": str(inline.get("source_url") or f"https://www.feishu.cn/hc/zh-CN/articles/{doc_id}").strip(),
        }
    # An edit may change display metadata, never the identity of an existing document.
    if title:
        meta["title"] = title
    if product:
        meta["app_display_name"] = product
    if source_url:
        meta["source_url"] = source_url
    meta.setdefault("language", "zh-CN")
    meta.setdefault("ingest_status", "ready")
    meta.setdefault("issues", [])
    meta["content_sha256"] = sha256_hex(clean_body)
    yaml_str = yaml.safe_dump(meta, allow_unicode=True, sort_keys=False).strip()
    return f"---\n{yaml_str}\n---\n\n{clean_body}"


def _parse_table_cells(line: str) -> list[str]:
    """Split a Markdown table row into cell strings while respecting escaped pipes & inline code backticks."""
    row = line.strip()
    result: list[str] = []
    cell: list[str] = []
    code_fence_len = 0
    idx = 0
    n = len(row)
    while idx < n:
        ch = row[idx]
        if ch == "\\" and idx + 1 < n:
            cell.append(ch)
            cell.append(row[idx + 1])
            idx += 2
        elif ch == "`":
            end = idx + 1
            while end < n and row[end] == "`":
                end += 1
            run_len = end - idx
            if code_fence_len == 0:
                code_fence_len = run_len
            elif code_fence_len == run_len:
                code_fence_len = 0
            cell.append(row[idx:end])
            idx = end
        elif ch == "|" and code_fence_len == 0:
            if idx != 0:
                result.append("".join(cell).strip())
            cell.clear()
            idx += 1
            if idx == n:
                return result
        else:
            cell.append(ch)
            idx += 1
    result.append("".join(cell).strip())
    return result


def _is_table_subheader(header_line: str, row_line: str) -> bool:
    cols = _parse_table_cells(header_line)
    vals = _parse_table_cells(row_line)
    return (
        any(not c for c in cols)
        and len(cols) == len(vals)
        and any(bool(v) for v in vals)
        and all((not v) or bool(re.match(r"^\*\*.+\*\*$", v)) for v in vals)
    )


def _format_heading_prefix(heading_path: str, max_chars: int) -> str:
    parts = heading_path.split(" / ")
    budget = min(100, max(16, max_chars // 3))
    while len(parts) > 2 and len(" / ".join(parts)) > budget:
        parts.pop(1)
    if len(parts) == 2:
        parts[0] = parts[0][:max(0, budget - len(parts[1]) - 3)]
    clipped = " / ".join(parts).strip()[:budget]
    return f"# {clipped}\n\n"


def _windows(text: str, width: int, overlap: int = 0) -> Iterator[str]:
    """Prefer a sentence break in the latter half. Always advance, even at maximum overlap."""
    if width <= 0:
        raise ValueError("Structure exceeds chunk budget")
    overlap = min(max(0, overlap), width // 2)
    start = 0
    while start < len(text):
        end = min(start + width, len(text))
        if end < len(text):
            half = start + width // 2
            end = next((i + 1 for i in range(end - 1, half - 1, -1) if text[i] in _SENTENCE_BREAKS), end)
        if part := text[start:end].strip():
            yield part
        if end == len(text):
            break
        start = max(start + 1, end - overlap)
        if not overlap:
            while start < len(text) and text[start].isspace():
                start += 1


class _MarkdownBlockSplitter:
    """Structure-aware Markdown block splitter matching `KnowledgeChunkerBO`."""

    def __init__(self, max_chars: int, target_chars: int) -> None:
        self.max_chars = max_chars
        self.target_chars = min(target_chars, max_chars) if target_chars > 0 else max_chars

    def split(self, title: str, body: str) -> list[tuple[str, str]]:
        """Return list of `(chunk_text, heading_path)` fragments packed within `max_chars`."""
        raw_fragments: list[tuple[str, str]] = []
        lines = normalize_markdown_newlines(body).splitlines()
        sections: list[str | None] = [None] * 6
        idx = 0
        n = len(lines)

        while idx < n:
            line = lines[idx]
            stripped = line.strip()
            if not stripped:
                idx += 1
                continue

            m_heading = _HEADING_RE.match(stripped)
            if m_heading:
                level = len(m_heading.group(1)) - 1
                sections[level] = m_heading.group(2).strip()
                sections[level + 1:] = [None] * (5 - level)
                idx += 1
                continue

            heading_path = " / ".join([title, *(sec for sec in sections if sec and sec != title)])
            prefix = _format_heading_prefix(heading_path, self.max_chars)

            # 1. Fenced code block: keep together or repeat fences across chunks
            if fence := _FENCE_RE.match(stripped):
                close_fence = fence[1]
                idx += 1
                code_lines: list[str] = []
                while idx < n:
                    cand = lines[idx]
                    idx += 1
                    if cand.strip().startswith(close_fence) and not cand.strip().strip(close_fence[0]):
                        break
                    code_lines.append(cand)
                self._emit_structured(
                    raw_fragments,
                    prefix=prefix,
                    heading_path=heading_path,
                    open_str=stripped + "\n",
                    rows=code_lines,
                    close_str="\n" + close_fence,
                )
                continue

            # 2. Markdown table: repeat table header on splits; expand oversized single rows by column
            if idx + 1 < n and "|" in line and _TABLE_SEP_RE.match(lines[idx + 1]):
                header_str = line + "\n" + lines[idx + 1] + "\n"
                idx += 2
                table_rows: list[str] = []
                while idx < n and lines[idx].strip() and "|" in lines[idx]:
                    table_rows.append(lines[idx])
                    idx += 1
                if table_rows and _is_table_subheader(line, table_rows[0]):
                    header_str += table_rows.pop(0) + "\n"
                self._emit_structured(
                    raw_fragments,
                    prefix=prefix,
                    heading_path=heading_path,
                    open_str=header_str,
                    rows=table_rows,
                    close_str="",
                )
                continue

            # 3. Consecutive plain paragraphs under the same heading
            para_lines: list[str] = []
            while idx < n:
                nxt = lines[idx].strip()
                if para_lines and (
                    _HEADING_RE.match(nxt)
                    or nxt.startswith("```")
                    or nxt.startswith("~~~")
                    or (idx + 1 < n and "|" in nxt and _TABLE_SEP_RE.match(lines[idx + 1]))
                ):
                    break
                para_lines.append(lines[idx])
                idx += 1
            self._emit_plain(raw_fragments, prefix, heading_path, "\n".join(para_lines))

        return self._pack(raw_fragments)

    def _pack(self, fragments: list[tuple[str, str]]) -> list[tuple[str, str]]:
        packed: list[tuple[str, str]] = []
        for text, heading_path in fragments:
            if packed:
                prev_text, prev_heading = packed[-1]
                if prev_heading == heading_path:
                    prefix = _format_heading_prefix(heading_path, self.max_chars)
                    cur_body = text[len(prefix) :] if text.startswith(prefix) else text
                    prev_body = prev_text[len(prefix) :] if prev_text.startswith(prefix) else prev_text
                    joined = f"{prev_text}\n\n{cur_body}"
                    is_expanded = bool(_EXPANDED_BLOCK_RE.match(cur_body) or _EXPANDED_BLOCK_RE.match(prev_body))
                    if not is_expanded and len(joined) <= self.max_chars:
                        packed[-1] = (joined, heading_path)
                        continue
            packed.append((text, heading_path))
        return packed

    def _emit_plain(
        self, out: list[tuple[str, str]], prefix: str, heading_path: str, text: str,
    ) -> None:
        width = min(self.target_chars, self.max_chars - len(prefix))
        out.extend((prefix + part, heading_path) for part in _windows(text.strip(), width))

    def _emit_structured(
        self,
        out: list[tuple[str, str]],
        *,
        prefix: str,
        heading_path: str,
        open_str: str,
        rows: list[str],
        close_str: str,
    ) -> None:
        capacity = self.max_chars - len(prefix) - len(open_str) - len(close_str)
        if not rows:
            if capacity >= 0:
                out.append((prefix + open_str + close_str, heading_path))
            elif close_str:
                raise ValueError("Code fence exceeds chunk budget")
            else:
                for i, col in enumerate(_parse_table_cells(open_str.splitlines()[0]), 1):
                    self._emit_plain(out, f"{prefix}表格表头第 {i} 列\n\n", heading_path, col)
            return

        start = used = 0
        for idx, row in enumerate(rows):
            if used + len(row) > capacity:
                if start < idx:
                    out.append((prefix + open_str + "\n".join(rows[start:idx]) + close_str, heading_path))
                start, used = idx, 0
            if len(row) > capacity:
                if close_str:
                    self._emit_oversized_code_line(out, prefix, heading_path, open_str, row, close_str, idx + 1)
                else:
                    self._emit_oversized_table_row(out, prefix, heading_path, open_str, row, idx + 1)
                start = idx + 1
            else:
                used += len(row) + 1
        if start < len(rows):
            out.append((prefix + open_str + "\n".join(rows[start:]) + close_str, heading_path))

    def _emit_oversized_table_row(
        self,
        out: list[tuple[str, str]],
        prefix: str,
        heading_path: str,
        header_str: str,
        row: str,
        row_number: int,
    ) -> None:
        header_lines = header_str.splitlines()
        columns = _parse_table_cells(header_lines[0]) if header_lines else []
        if len(header_lines) > 2 and _is_table_subheader(header_lines[0], header_lines[2]):
            subs = _parse_table_cells(header_lines[2])
            group = ""
            for i in range(len(columns)):
                if columns[i]:
                    group = columns[i]
                columns[i] = f"{group} / {subs[i]}"
        values = _parse_table_cells(row)
        if len(columns) != len(values):
            # Fallback to plain row splitting if malformed table row has mismatched columns
            self._emit_plain(out, f"{prefix}表格第 {row_number} 行\n\n", heading_path, row)
            return
        for col_idx, col_name in enumerate(columns):
            location = f"{prefix}表格第 {row_number} 行，第 {col_idx + 1} 列\n"
            if col_idx > 0 and values[0] and len(values[0]) <= min(40, self.max_chars - len(location) - 16):
                location += f"行标识：{values[0]}\n"
            label = f"列名：{col_name}\n\n"
            content = values[col_idx] if values[col_idx] else "（空单元格）"
            if len(location) + len(label) <= self.max_chars - 16:
                self._emit_plain(out, location + label, heading_path, content)
            else:
                self._emit_plain(out, location + "\n", heading_path, f"{label}单元格内容：{content}")

    def _emit_oversized_code_line(
        self,
        out: list[tuple[str, str]],
        prefix: str,
        heading_path: str,
        open_str: str,
        row: str,
        close_str: str,
        line_number: int,
    ) -> None:
        ctx_prefix = f"{prefix}代码第 {line_number} 行片段（按顺序拼接还原原行）\n\n{open_str}"
        if len(ctx_prefix) + len(close_str) >= self.max_chars:
            ctx_prefix = prefix + open_str
        width = min(self.target_chars, self.max_chars - len(ctx_prefix) - len(close_str))
        if width <= 0:
            raise ValueError("Code fence exceeds chunk budget")
        for start in range(0, len(row), width):
            out.append((ctx_prefix + row[start:start + width] + close_str, heading_path))


def _split_children_from_parent(
    parent_id: str,
    heading_path: str,
    parent_text: str,
    *,
    child_target: int,
    child_max: int,
    child_overlap: int,
) -> list[ChildChunk]:
    """Slice a parent chunk into overlapping child chunks while retaining heading context."""
    if len(parent_text) <= child_max:
        parts = [parent_text]
    else:
        _, _, body = parent_text.partition("\n\n")
        prefix = _format_heading_prefix(heading_path, child_max)
        width = min(child_max - len(prefix), max(40, child_target - len(prefix)))
        structured = any(
            _FENCE_RE.match(line.strip()) or _TABLE_SEP_RE.match(line) for line in body.splitlines()
        )
        if structured:
            splitter = _MarkdownBlockSplitter(child_max, child_target)
            parts = [text for text, _ in splitter.split(heading_path, body)]
        else:
            parts = [prefix + part for part in _windows(body.strip(), width, child_overlap)]

    return [
        ChildChunk(f"{parent_id}#c{idx}", parent_id, idx, heading_path, text)
        for idx, text in enumerate(parts)
    ]


def split_parent_child(
    doc_id: str,
    title: str,
    body: str,
    *,
    parent_target: int = 1000,
    parent_max: int = 1400,
    child_target: int = 300,
    child_max: int = 400,
    child_overlap: int = 50,
) -> list[ParentChunk]:
    """Split a Markdown document body into two-level `ParentChunk` and `ChildChunk` hierarchy."""
    if not doc_id or not doc_id.strip():
        raise ValueError("doc_id must not be empty")
    eff_title = (title or doc_id).strip()
    splitter = _MarkdownBlockSplitter(max_chars=parent_max, target_chars=parent_target)
    parent_fragments = splitter.split(eff_title, body or "")

    parents: list[ParentChunk] = []
    for p_idx, (p_text, heading_path) in enumerate(parent_fragments):
        parent_id = f"{doc_id}#p{p_idx}"
        children = _split_children_from_parent(
            parent_id,
            heading_path,
            p_text,
            child_target=child_target,
            child_max=child_max,
            child_overlap=child_overlap,
        )
        parents.append(
            ParentChunk(
                parent_id=parent_id,
                parent_index=p_idx,
                heading_path=heading_path,
                content=p_text,
                children=children,
            )
        )
    return parents
