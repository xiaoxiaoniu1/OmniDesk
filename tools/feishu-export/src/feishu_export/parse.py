from __future__ import annotations

import json
import re
from datetime import datetime, timezone
from urllib.parse import urljoin

from bs4 import BeautifulSoup

from .common import load_assigned_json


def _link(attributes: dict) -> str | None:
    value = attributes.get("hyperlink")
    if not value:
        return None
    try:
        return json.loads(value).get("href")
    except (TypeError, ValueError):
        return value if isinstance(value, str) and value.startswith("http") else None


def _inline(text: str, attributes: dict) -> str:
    if not text:
        return ""
    if attributes.get("icon") == "true":
        return f"【{attributes.get('name', '图标')}】"
    value = text.replace("\r", "")
    if attributes.get("bold") == "true":
        value = "**" + value + "**"
    if attributes.get("code") == "true":
        value = "`" + value + "`"
    link = _link(attributes)
    if link:
        value = f"[{value}]({link})"
    return value


def _table(document: dict, reference: str, seen: set[str]) -> dict:
    parts = reference.split()
    if len(parts) != 2 or any(part not in document for part in parts):
        return {"type": "table_ref", "reference": reference}
    row_area, column_area = (document[part] for part in parts)
    rows = [op.get("insert", {}).get("id") for op in row_area.get("ops", [])]
    columns = [op.get("insert", {}).get("id") for op in column_area.get("ops", [])]
    if not rows or not columns or any(not value for value in rows + columns):
        return {"type": "table_ref", "reference": reference}
    cells = []
    for row in rows:
        cells.append([parse_ops(document, f"x{row}x{column}", seen) for column in columns])
    return {"type": "table", "rows": cells, "reference": reference}


def parse_ops(document: dict, zone: str = "0", seen: set[str] | None = None) -> list[dict]:
    seen = set() if seen is None else seen
    if zone in seen:
        return []
    seen.add(zone)
    area = document.get(zone, {})
    if not isinstance(area, dict):
        return []
    blocks: list[dict] = []
    line = ""
    kind = "paragraph"
    pending_list = None

    def flush():
        nonlocal line, kind, pending_list
        if line.strip():
            block = {"type": kind, "text": line.strip()}
            if pending_list:
                block["list"] = pending_list
            blocks.append(block)
        line = ""
        kind = "paragraph"
        pending_list = None

    for op in area.get("ops", []):
        if not isinstance(op, dict):
            continue
        attributes = op.get("attributes", {}) or {}
        insert = op.get("insert", "")
        if attributes.get("zoneType") in ("calloutBlock", "Z") and attributes.get("zoneId") in document:
            flush()
            blocks.append({"type": "callout", "children": parse_ops(document, attributes["zoneId"], seen)})
            continue
        if attributes.get("image") == "true":
            flush()
            blocks.append({"type": "image", "url": attributes.get("src"), "alt": attributes.get("alt", "")})
            continue
        if attributes.get("video") == "true":
            flush()
            iframe = BeautifulSoup(attributes.get("iframeCode") or "", "html.parser").find("iframe")
            iframe_url = iframe.get("src") if iframe else None
            if iframe_url and iframe_url.startswith("//"):
                iframe_url = "https:" + iframe_url
            blocks.append({"type": "video", "url": attributes.get("videoUrl") or iframe_url,
                           "poster": attributes.get("posterUrl"), "text_track": attributes.get("textTrack"),
                           "uuid": attributes.get("uuid")})
            continue
        if attributes.get("aceTable"):
            flush()
            blocks.append(_table(document, attributes["aceTable"], seen))
            continue
        if attributes.get("lmkr") == "1" and insert == "*":
            flush()
            if attributes.get("heading", "").startswith("h"):
                kind = attributes["heading"]
            elif attributes.get("list"):
                kind = "list_item"
                pending_list = {"style": attributes["list"], "start": attributes.get("start")}
            continue
        if not isinstance(insert, str):
            flush()
            blocks.append({"type": "unknown_insert", "raw": op})
            continue
        parts = insert.split("\n")
        for index, part in enumerate(parts):
            if part:
                line += _inline(part, attributes)
            if index < len(parts) - 1:
                flush()
    flush()
    return blocks


def _faq_groups(value: object, tab: int) -> list[dict]:
    if not isinstance(value, list):
        return []
    group = value[tab] if tab < len(value) and isinstance(value[tab], list) else []
    output = []
    seen = set()
    for item in group:
        if not isinstance(item, dict) or "question" not in item:
            continue
        if item.get("id") in seen:
            continue
        seen.add(item.get("id"))
        try:
            answer = parse_ops(json.loads(item["answer_content"]))
        except (ValueError, KeyError, TypeError):
            answer = [{"type": "paragraph", "text": item.get("answer_txt", "")}]
        output.append({"question": item["question"], "answer": answer, "id": str(item.get("id", ""))})
    return output


def parse_helpcenter(html: str, row: dict) -> dict:
    vars_ = load_assigned_json(html, "window.__globalVars__")
    template = load_assigned_json(html, "window._templateValue")
    body_parts = template.get("2siuXCpCP6")
    if not isinstance(body_parts, list) or not body_parts:
        raise ValueError("Article has no recognized body parts")
    variants = []
    for tab, part in enumerate(body_parts):
        try:
            document = json.loads(part["html"]["content"])
        except (TypeError, ValueError, KeyError) as error:
            raise ValueError(f"Invalid article body part {tab}") from error
        blocks = parse_ops(document)
        faqs = _faq_groups(template.get("LrYwMcGIYw"), tab)
        if not blocks and not faqs:
            raise ValueError(f"Empty article body and FAQ part {tab}")
        variants.append({"name": part.get("tabName") or f"正文 {tab + 1}", "index": tab, "blocks": blocks, "faqs": faqs})
    return {
        "key": row["key"], "source": row["source"], "id": row["id"],
        "language": row["language"], "title": template.get("MwtJhWBjrj") or row["title"],
        "product": row["product"], "url": vars_.get("canonicalUrl") or row["url"],
        "content_id": vars_.get("hcArticleContentID") or row.get("content_id"),
        "category_path": vars_.get("categoryLine", []),
        "source_updated_at": vars_.get("hcArticleUpdateTime"), "variants": variants,
    }


def _nested_project_ops(content: object) -> list[dict]:
    output = []

    def walk(value):
        if isinstance(value, dict):
            if value.get("componentType") == "local.component.Text":
                data = value.get("props", {}).get("value", {}).get("t", {})
                output.extend(parse_ops(data))
                return
            for child in value.get("children", []):
                walk(child)
            if "children" not in value:
                for child in value.values():
                    if isinstance(child, (dict, list)):
                        walk(child)
        elif isinstance(value, list):
            for child in value:
                walk(child)

    walk(content)
    return output


def parse_project(html: str, row: dict) -> dict:
    data = load_assigned_json(html, "window._ROUTER_DATA")["loaderData"]["layout"]
    detail = data.get("docDetail")
    if not detail or detail.get("_id") != row["id"]:
        raise ValueError("Project page resolved to a different document")
    blocks = _nested_project_ops(detail.get("content", {}))
    if not blocks:
        raise ValueError("Project page has no recognized content")
    return {
        "key": row["key"], "source": "project", "id": row["id"],
        "language": row["language"], "title": detail.get("title") or row["title"],
        "product": "project", "url": row["url"],
        "category_path": row.get("category_path", []),
        "source_updated_at": detail.get("updated_at"),
        "variants": [{"name": "正文", "index": 0, "blocks": blocks, "faqs": []}],
    }


def parse_wiki(html: str, row: dict, wiki_data: dict | None = None) -> dict:
    if wiki_data is None:
        match = re.search(r"clientVars:\s*Object\(", html)
        if not match:
            raise ValueError("Wiki has no public clientVars")
        client, _ = json.JSONDecoder().raw_decode(html[match.end():])
        data = client["data"]
    else:
        data = wiki_data
    if data.get("has_more"):
        raise ValueError("Wiki block sequence is paginated")
    meta = data.get("meta_map", {})
    block_map = data["block_map"]
    visited = set()
    missing_children = set()

    def walk(block_id: str) -> list[dict]:
        if block_id not in block_map:
            missing_children.add(block_id)
            return []
        if block_id in visited:
            return []
        visited.add(block_id)
        entry = block_map[block_id]["data"]
        kind = entry.get("type")
        children = entry.get("children", [])
        if kind == "table":
            cells = entry.get("cell_set", {})
            rows = []
            for row_id in entry.get("rows_id", []):
                row_cells = []
                for column_id in entry.get("columns_id", []):
                    cell_id = cells.get(row_id + column_id, {}).get("block_id")
                    row_cells.append(walk(cell_id) if cell_id else [])
                rows.append(row_cells)
            return [{"type": "table", "rows": rows, "source_block_id": block_id}]
        if kind in ("page", "grid", "grid_column", "table_cell", "view", "quote_container"):
            return [block for child in children for block in walk(child)]
        if kind == "callout":
            return [{"type": "callout", "children": [block for child in children for block in walk(child)]}]
        text = entry.get("text", {}).get("initialAttributedTexts", {}).get("text", {})
        value = "".join(text.values()) if isinstance(text, dict) else ""
        if value:
            block_type = kind if kind.startswith("heading") else "list_item" if kind in ("bullet", "ordered", "todo") else "paragraph"
            result = [{"type": block_type, "text": value, "source_block_id": block_id}]
        elif kind == "image":
            image = entry.get("image", {})
            result = [{"type": "image", "url": image.get("url") or image.get("src"), "token": image.get("token"), "source_block_id": block_id}]
        elif kind == "file":
            file = entry.get("file", {})
            result = [{"type": "attachment", "token": file.get("token"), "name": file.get("name"),
                       "mime_type": file.get("mimeType"), "source_block_id": block_id}]
        elif kind == "wiki_catalog":
            catalog_children = row.get("wiki_children", [])
            result = ([{"type": "h2", "text": "目录"}] +
                      [{"type": "list_item", "text": f"[{child['title']}]({child['url']})"} for child in catalog_children]) if catalog_children else [
                          {"type": "wiki_catalog", "wiki_token": entry.get("wiki_token"), "source_block_id": block_id}]
        elif kind == "folder_manager" and row.get("wiki_children"):
            result = [{"type": "h2", "text": "目录"}] + [
                {"type": "list_item", "text": f"[{child['title']}]({child['url']})"}
                for child in row["wiki_children"]]
        elif kind == "bookmark":
            bookmark = entry.get("bookmark", {})
            result = [{"type": "paragraph", "text": f"[{bookmark.get('title') or bookmark.get('url')}]({bookmark.get('url')})"}]
        elif kind == "divider":
            result = [{"type": "divider"}]
        elif kind in ("text", "bullet", "ordered", "todo") or kind.startswith("heading"):
            result = []
        else:
            result = [{"type": "unsupported_wiki_block", "kind": kind, "source_block_id": block_id}]
        return result + [block for child in children for block in walk(child)]

    blocks = walk(data["block_sequence"][0]) if data.get("block_sequence") else []
    if missing_children:
        raise ValueError(f"Wiki has {len(missing_children)} missing child blocks")
    missing = set(data.get("block_sequence", [])) - visited
    if missing:
        blocks.extend({"type": "unsupported_wiki_block", "kind": "unreachable", "source_block_id": block_id}
                      for block_id in sorted(missing))
    if not blocks and row.get("wiki_children"):
        blocks = [{"type": "h2", "text": "目录"}] + [
            {"type": "list_item", "text": f"[{child['title']}]({child['url']})"}
            for child in row["wiki_children"]]
    if not blocks:
        raise ValueError("Wiki page has no blocks")
    return {
        "key": row["key"], "source": "wiki", "id": row["id"],
        "language": row["language"], "title": row["title"],
        "product": row["product"], "url": row["url"],
        "category_path": row.get("category_path", []),
        "source_updated_at": next(iter(meta.values()), {}).get("update_time"),
        "variants": [{"name": "正文", "index": 0, "blocks": blocks, "faqs": []}],
    }


def parse_page(html: str, row: dict, wiki_data: dict | None = None) -> dict:
    if row["source"] == "helpcenter":
        return parse_helpcenter(html, row)
    if row["source"] == "project":
        return parse_project(html, row)
    if row["source"] == "wiki":
        return parse_wiki(html, row, wiki_data)
    raise ValueError(f"Unknown source: {row['source']}")
