from __future__ import annotations

import html
import io
import json
import re
import sys
from datetime import datetime, timezone
from pathlib import Path
from urllib.parse import urlsplit

from PIL import Image as PILImage

from .common import sha256, stable_id, write_json

try:
    from reportlab.lib import colors
    from reportlab.lib.pagesizes import A4
    from reportlab.lib.styles import ParagraphStyle
    from reportlab.pdfbase import pdfmetrics
    from reportlab.pdfbase.ttfonts import TTFont
    from reportlab.platypus import Image, Paragraph, SimpleDocTemplate, Spacer
except ImportError:
    sys.path.insert(0, r"C:\Users\Lenovo\.cache\codex-runtimes\codex-primary-runtime\dependencies\python\Lib\site-packages")
    from reportlab.lib import colors
    from reportlab.lib.pagesizes import A4
    from reportlab.lib.styles import ParagraphStyle
    from reportlab.pdfbase import pdfmetrics
    from reportlab.pdfbase.ttfonts import TTFont
    from reportlab.platypus import Image, Paragraph, SimpleDocTemplate, Spacer


def iter_blocks(page: dict):
    for variant in page["variants"]:
        yield {"type": "h2", "text": variant["name"]}
        for block in variant["blocks"]:
            yield from _expand(block)
        if variant.get("faqs"):
            yield {"type": "h2", "text": "常见问题"}
        for faq in variant.get("faqs", []):
            yield {"type": "h3", "text": faq["question"]}
            for block in faq["answer"]:
                yield from _expand(block)


def _expand(block: dict):
    if block.get("type") == "callout":
        for child in block.get("children", []):
            for item in _expand(child):
                item = dict(item)
                item["callout"] = True
                yield item
    else:
        yield block


def _asset_name(url: str) -> str:
    suffix = Path(urlsplit(url).path).suffix.lower()
    if suffix not in (".png", ".jpg", ".jpeg", ".gif", ".webp", ".svg", ".mp4", ".webm", ".mov", ".pdf", ".zip"):
        suffix = ".bin"
    return sha256(url.encode())[:20] + suffix


def collect_assets(page: dict, fetcher, product_dir: Path) -> tuple[dict[str, str], list[str]]:
    mapping = {}
    errors = []
    assets = product_dir / "assets"
    def with_cells(block):
        yield block
        if block.get("type") == "table":
            for row in block["rows"]:
                for cell in row:
                    for child in cell:
                        yield from with_cells(child)
        elif block.get("type") == "callout":
            for child in block.get("children", []):
                yield from with_cells(child)

    urls = set()
    for outer in iter_blocks(page):
        for block in with_cells(outer):
            if (block["type"] == "attachment" and block.get("url")
                    and not (block.get("mime_type") or "").startswith("video/")):
                name = _asset_name(block["url"])
                if (assets / name).is_file():
                    mapping[block["url"]] = name
                continue
            if block["type"] != "image":
                continue
            url = block.get("url")
            if not url:
                errors.append("Image block has no URL")
                continue
            urls.add(url)

    def download(url):
        name = _asset_name(url)
        target = assets / name
        try:
            fetcher.download_asset(url, target)
            with PILImage.open(target) as image:
                image.verify()
            return url, name, None
        except Exception as error:
            return url, None, f"{url}: {error}"

    futures = [fetcher.assets_pool.submit(download, url) for url in urls]
    for future in futures:
        url, name, error = future.result()
        if error:
            errors.append(error)
        else:
            mapping[url] = name
    return mapping, errors


def _markdown_block(block: dict, mapping: dict[str, str]) -> str:
    kind = block.get("type")
    text = block.get("text", "")
    if kind.startswith("heading"):
        kind = "h" + kind.removeprefix("heading")
    if kind in ("h1", "h2", "h3", "h4", "h5", "h6"):
        return "#" * min(6, max(2, int(kind[1]) + 1)) + " " + text
    if kind == "image":
        url = block.get("url")
        return f"![{block.get('alt') or '原文图片'}](../../assets/{mapping[url]})" if url in mapping else f"[图片未取得]({url or ''})"
    if kind == "video":
        return f"[官方视频地址]({block['url']})" if block.get("url") else "视频请在官方原文查看"
    if kind == "table_ref":
        return f"[表格数据待解析：{block.get('reference')}]"
    if kind == "table":
        lines = []
        for index, row in enumerate(block["rows"]):
            cells = ["<br>".join(_markdown_block(item, mapping).replace("\n", "<br>") for child in cell for item in _expand(child)).replace("|", "\\|") for cell in row]
            lines.append("| " + " | ".join(cells) + " |")
            if index == 0:
                lines.append("| " + " | ".join("---" for _ in row) + " |")
        return "\n".join(lines)
    if kind == "wiki_catalog":
        return "[知识库目录见产品索引]"
    if kind == "unsupported_wiki_block":
        return f"[未支持的知识库内容块：{block.get('kind')}]"
    if kind == "attachment":
        name = block.get("name") or block.get("token") or "附件"
        if (block.get("mime_type") or "").startswith("video/"):
            return f"[官方视频：{name}]({block['url']})" if block.get("url") else "视频请在官方原文查看"
        if block.get("url") in mapping:
            return f"[附件：{name}](../../assets/{mapping[block['url']]})"
        return f"[附件：{name}]({block.get('url')})" if block.get("url") else f"[附件未归档：{name}]"
    if kind == "divider":
        return "---"
    if kind == "list_item":
        style = block.get("list", {}).get("style", "")
        prefix = "1. " if "number" in style else "- "
        return prefix + text
    return ("> " if block.get("callout") else "") + text


def render_markdown(page: dict, product_dir: Path, mapping: dict[str, str]) -> Path:
    language = page["language"]
    target = product_dir / "markdown" / language / f"{stable_id(page['source'] + '-' + page['id'])}.md"
    target.parent.mkdir(parents=True, exist_ok=True)
    metadata = {
        "title": page["title"], "source": page["source"], "source_id": page["id"],
        "source_url": page["url"], "language": language, "product": page["product"],
        "category_path": page.get("category_path", []),
        "source_updated_at": page.get("source_updated_at"),
        "fetched_at": page.get("fetched_at"), "variants": len(page["variants"]),
        "content_kind": "source", "page_key": page["key"],
    }
    frontmatter = ["---"] + [f"{key}: {json.dumps(value, ensure_ascii=False)}" for key, value in metadata.items()] + ["---", "", "# " + page["title"], "", f"[官方原文]({page['url']})", ""]
    for block in iter_blocks(page):
        frontmatter.extend([_markdown_block(block, mapping), ""])
    temporary = target.with_suffix(".md.tmp")
    temporary.write_text("\n".join(frontmatter).rstrip() + "\n", encoding="utf-8")
    temporary.replace(target)
    return target


def _reportlab_text(value: str) -> str:
    value = html.escape(value)
    value = re.sub(r"\[([^\]]+)\]\((https?[^)]+)\)", r'<link href="\2" color="#1c5ca8">\1</link>', value)
    value = re.sub(r"\*\*(.*?)\*\*", r"<b>\1</b>", value)
    return value.replace("\n", "<br/>")


def _pdf_image(file: Path, max_width: float, max_height: float) -> Image:
    buffer = io.BytesIO()
    with PILImage.open(file) as picture:
        picture.draft("RGB", (1600, 1600))
        picture.thumbnail((1600, 1600))
        if picture.mode in ("RGBA", "LA", "P"):
            background = PILImage.new("RGB", picture.size, "white")
            background.paste(picture.convert("RGBA"), mask=picture.convert("RGBA").getchannel("A"))
            picture = background
        picture.convert("RGB").save(buffer, format="JPEG", quality=82)
        width, height = picture.size
    buffer.seek(0)
    scale = min(max_width / width, max_height / height)
    return Image(buffer, width=width * scale, height=height * scale)


def render_pdf(page: dict, product_dir: Path, mapping: dict[str, str]) -> Path:
    target = product_dir / "pdf" / page["language"] / f"{stable_id(page['source'] + '-' + page['id'])}.pdf"
    target.parent.mkdir(parents=True, exist_ok=True)
    if "FeishuCN" not in pdfmetrics.getRegisteredFontNames():
        pdfmetrics.registerFont(TTFont("FeishuCN", r"C:\Windows\Fonts\simsun.ttc", subfontIndex=0))
        pdfmetrics.registerFontFamily("FeishuCN", normal="FeishuCN", bold="FeishuCN", italic="FeishuCN", boldItalic="FeishuCN")
    body = ParagraphStyle("body", fontName="FeishuCN", fontSize=9.5, leading=15, spaceAfter=6, wordWrap="CJK")
    styles = {
        "h2": ParagraphStyle("h2", parent=body, fontSize=14, leading=21, spaceBefore=12, keepWithNext=True),
        "h3": ParagraphStyle("h3", parent=body, fontSize=11, leading=18, spaceBefore=9, keepWithNext=True),
        "note": ParagraphStyle("note", parent=body, leftIndent=10, rightIndent=10, backColor=colors.HexColor("#eef3f7"), borderPadding=6),
        "list": ParagraphStyle("list", parent=body, leftIndent=13, firstLineIndent=-10),
    }
    story = [
        Paragraph(_reportlab_text(page["title"]), ParagraphStyle("title", parent=body, fontSize=20, leading=28, spaceAfter=10)),
        Paragraph(f'<link href="{html.escape(page["url"])}" color="#1c5ca8">官方原文</link> · {html.escape(page["language"])} · {html.escape(page["product"])}', body),
        Spacer(1, 8),
    ]
    for block in iter_blocks(page):
        kind = block.get("type", "paragraph")
        if kind.startswith("heading"):
            kind = "h" + kind.removeprefix("heading")
        if kind == "image":
            url = block.get("url")
            if url in mapping:
                file = product_dir / "assets" / mapping[url]
                try:
                    story.extend([_pdf_image(file, 480, 260), Spacer(1, 8)])
                except Exception:
                    story.append(Paragraph("[图片无法在 PDF 中渲染]", body))
            continue
        if kind == "table":
            story.append(Paragraph("表格", styles["h3"]))
            for row_index, row in enumerate(block["rows"], 1):
                story.append(Paragraph(f"第 {row_index} 行", styles["note"]))
                for column_index, cell in enumerate(row, 1):
                    story.append(Paragraph(f"第 {column_index} 列", styles["list"]))
                    for child in (item for entry in cell for item in _expand(entry)):
                        if child.get("type") == "image" and child.get("url") in mapping:
                            file = product_dir / "assets" / mapping[child["url"]]
                            try:
                                story.append(_pdf_image(file, 440, 220))
                            except Exception:
                                story.append(Paragraph("[图片无法渲染]", body))
                        else:
                            story.append(Paragraph(_reportlab_text(_markdown_block(child, mapping)), body))
                story.append(Spacer(1, 8))
            continue
        value = _markdown_block(block, mapping)
        value = re.sub(r"^#{1,6} ", "", value)
        style = styles["h2"] if kind in ("h1", "h2") else styles["h3"] if kind in ("h3", "h4") else styles["list"] if kind == "list_item" else styles["note"] if block.get("callout") else body
        if kind == "list_item":
            value = "• " + re.sub(r"^(?:- |1\. )", "", value)
        story.append(Paragraph(_reportlab_text(value), style))

    def footer(canvas, document):
        canvas.saveState()
        canvas.setFont("FeishuCN", 8)
        canvas.setFillColor(colors.HexColor("#69747e"))
        canvas.drawString(45, 28, page["source"] + " / " + page["id"])
        canvas.drawRightString(A4[0] - 45, 28, str(document.page))
        canvas.restoreState()

    temporary = target.with_suffix(".pdf.tmp")
    SimpleDocTemplate(str(temporary), pagesize=A4, leftMargin=45, rightMargin=45, topMargin=42, bottomMargin=52).build(story, onFirstPage=footer, onLaterPages=footer)
    temporary.replace(target)
    return target


def render_source_wiki(page: dict, product_dir: Path, md: Path) -> Path:
    target = product_dir / "wiki" / page["language"] / "sources" / md.name
    target.parent.mkdir(parents=True, exist_ok=True)
    rel = f"../../../markdown/{page['language']}/{md.name}"
    headings = [block["text"] for block in iter_blocks(page) if block.get("type") in ("h2", "h3", "heading1", "heading2", "heading3")]
    overview = []
    for variant in page["variants"]:
        for block in variant["blocks"]:
            if block.get("type") == "paragraph" and block.get("text"):
                overview.append(block["text"])
            if len(overview) >= 2:
                break
        if len(overview) >= 2:
            break
    lines = [
        "---", f"title: {json.dumps(page['title'], ensure_ascii=False)}", "content_kind: wiki-source",
        f"page_key: {json.dumps(page['key'])}", f"product: {json.dumps(page['product'])}",
        f"language: {json.dumps(page['language'])}",
        f"source_hash: {json.dumps(page.get('raw_hash'))}",
        f"source_updated_at: {json.dumps(page.get('source_updated_at'))}",
        "---", "",
        "# " + page["title"], "", f"原文：[{page['title']}]({rel})", "",
        "## 摘要摘录", "",
    ]
    lines.extend(overview or ["本页无可直接摘录的段落；请阅读完整原文。"])
    lines.extend(["", "## 内容分支", ""])
    for variant in page["variants"]:
        lines.append(f"- {variant['name']}：{len(variant['blocks'])} 个正文块，{len(variant.get('faqs', []))} 个问答")
    lines.extend(["", "## 内容导航", ""])
    lines.extend("- " + item for item in headings)
    if not headings:
        lines.append("- 请查看完整原文")
    lines.extend(["", "## 来源", "", f"[飞书官方页面]({page['url']})", ""])
    target.write_text("\n".join(lines), encoding="utf-8")
    return target
