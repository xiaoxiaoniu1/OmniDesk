"""Create standalone Markdown documents and local assets for later RAG ingestion."""

from __future__ import annotations

import hashlib
import json
import os
import re
import sys
from collections import Counter
from datetime import datetime, timezone
from pathlib import Path

import yaml
from PIL import Image

sys.path.insert(0, str(Path(__file__).parent / "src"))
from feishu_export.index import PRODUCT_NAMES


APP_NAMES = {
    "docs": "feishu_docs",
    "base": "feishu_bitable",
    "project": "feishu_project",
    "miaoda": "feishu_miaoda",
}
APP_DISPLAY_NAMES = {
    "docs": "飞书云文档",
    "base": "飞书多维表格",
    "project": "飞书项目",
    "miaoda": "飞书妙搭",
}
FRONTMATTER = re.compile(r"\A---\r?\n(.*?)\r?\n---\r?\n", re.S)
LOCAL_ASSET = re.compile(r"(?P<image>!)?\[(?P<label>[^]\n]*)\]\(\.\./\.\./assets/(?P<name>[A-Za-z0-9_.-]+)\)")
IMAGE_LINK = re.compile(r"(?<!`)!\[[^]\n]*\]\(([^)]+)\)")
EXAMPLE_IMAGE = re.compile(r"(?<!`)(!\[[^]\n]*\]\((?:img_key|https://…)\))")
NOISE = (
    re.compile(r'^<a id="block-\d+"></a>$'),
    re.compile(r"^\[官方原文\]\(https?://[^)]+\)$"),
    re.compile(r"^#{2,4} 正文(?: \d+)?$"),
    re.compile(r"^\[官方视频地址\]\(https?://[^)]+\)$"),
    re.compile(r"^视频(?:请在官方原文查看|原址：.*)$"),
)
INCOMPLETE = (
    (re.compile(r"\[图片未取得\]\([^)]*\)"), "missing_image"),
    (re.compile(r"\[表格数据待解析：[^]]+\]"), "unparsed_table"),
    (re.compile(r"\[未支持的知识库内容块：[^]]+\]"), "unsupported_wiki_block"),
    (re.compile(r"\[附件未归档：[^]]+\]"), "missing_attachment"),
    (re.compile(r"\[知识库目录见产品索引\]"), "unresolved_wiki_catalog"),
)
IMAGE_EXTENSIONS = {"JPEG": ".jpg", "PNG": ".png", "GIF": ".gif", "WEBP": ".webp",
                    "BMP": ".bmp", "TIFF": ".tif", "AVIF": ".avif", "ICO": ".ico"}


def source_meta(path: Path) -> tuple[dict, str]:
    text = path.read_text(encoding="utf-8")
    match = FRONTMATTER.match(text)
    if not match:
        raise ValueError(f"Missing YAML FrontMatter: {path}")
    metadata = yaml.safe_load(match.group(1))
    if not isinstance(metadata, dict):
        raise ValueError(f"Invalid YAML FrontMatter: {path}")
    return metadata, text[match.end():].lstrip("\r\n")


def category_names(metadata: dict, tree: dict[str, str]) -> list[str]:
    values = []
    for entry in metadata.get("category_path") or []:
        value = str(entry).strip()
        name = tree.get(value, value)
        if name and not name.isdecimal() and name not in values:
            values.append(name)
    return values


def updated_at(value: object) -> str | None:
    if value in (None, ""):
        return None
    if isinstance(value, (int, float)):
        return datetime.fromtimestamp(value, tz=timezone.utc).isoformat().replace("+00:00", "Z")
    return str(value)


def asset_extension(path: Path, is_image: bool, label: str) -> str | None:
    with path.open("rb") as stream:
        header = stream.read(4096)
    if header.lstrip().startswith(b"<svg") or b"<svg" in header[:512]:
        return ".svg"
    try:
        with Image.open(path) as image:
            extension = IMAGE_EXTENSIONS.get(image.format or "")
            if extension:
                return extension
    except (OSError, ValueError):
        pass
    if is_image:
        return None
    if len(header) >= 8 and header[4:8] == b"ftyp":
        return ".mp4"
    if header.startswith(b"\x1aE\xdf\xa3"):
        return ".webm"
    if header.startswith(b"%PDF"):
        return ".pdf"
    if header.startswith(b"PK\x03\x04"):
        extension = Path(label).suffix.lower()
        return extension if extension in {".zip", ".pptx", ".docx", ".xlsx"} else ".zip"
    extension = Path(label).suffix.lower()
    return extension if re.fullmatch(r"\.[a-z0-9]{1,8}", extension) else ".bin"


def hardlink(source: Path, target: Path) -> None:
    target.parent.mkdir(parents=True, exist_ok=True)
    if target.exists():
        if not os.path.samefile(source, target):
            raise ValueError(f"Asset name collision: {target}")
        return
    os.link(source, target)


def clean_body(body: str) -> tuple[str, list[str]]:
    issues = []
    kept = []
    for line in body.splitlines():
        stripped = line.strip()
        if any(pattern.fullmatch(stripped) for pattern in NOISE):
            continue
        for pattern, issue in INCOMPLETE:
            if pattern.search(line):
                issues.append(issue)
                line = pattern.sub("", line)
        if line.strip():
            kept.append(line.rstrip())
        elif kept and kept[-1] != "":
            kept.append("")
    return "\n".join(kept).strip() + "\n", sorted(set(issues))


def build(delivery: Path) -> None:
    output = delivery / "rag-ready"
    if output.exists():
        raise ValueError(f"Output already exists: {output}")
    trees = {}
    for language in ("zh-CN", "en-US"):
        path = delivery.parent / "snapshots" / f"category-tree-{language}.json"
        if path.exists():
            categories = json.loads(path.read_text(encoding="utf-8"))["data"]["category_list"]
            trees[language] = {str(item["id"]): item["name"] for item in categories}
        else:
            trees[language] = {}
    counts = Counter()
    apps = Counter()
    assets = set()
    seen = set()
    failed_sources = 0
    manifests = sorted((delivery / "products").glob("*/manifest-*.json"))
    for manifest_path in manifests:
        manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
        product, language = manifest["product"], manifest["language"]
        app_name = APP_NAMES.get(product, "feishu_other")
        app_display_name = APP_DISPLAY_NAMES.get(product, "其他飞书功能")
        for row in manifest["sources"]:
            if not row.get("markdown"):
                failed_sources += 1
                continue
            source = delivery / row["markdown"].replace("\\", "/")
            metadata, body = source_meta(source)
            doc_id = metadata.get("page_key") or row["key"]
            if doc_id in seen:
                raise ValueError(f"Duplicate document ID: {doc_id}")
            seen.add(doc_id)
            body, issues = clean_body(body)
            if row["state"] != "exported":
                issues.append("source_needs_review")
            folder = output / app_name / language
            target = folder / f"{metadata['source']}-{metadata['source_id']}.md"
            local_assets = set()

            def relocate(match: re.Match[str]) -> str:
                is_image = bool(match.group("image"))
                label = match.group("label")
                name = match.group("name")
                original = source.parent.parent.parent / "assets" / name
                if not original.is_file():
                    issues.append("missing_local_asset")
                    return "" if is_image else label
                extension = asset_extension(original, is_image, label)
                if extension is None:
                    issues.append("unrecognized_image_format")
                    return ""
                if extension in (".mp4", ".mov", ".webm"):
                    return ""
                filename = f"{product}-{Path(name).stem}{'.txt' if extension == '.md' else extension}"
                hardlink(original, folder / "assets" / filename)
                local_assets.add("assets/" + filename)
                assets.add((app_name, language, filename))
                if extension == ".md":
                    attachment = original.read_text(encoding="utf-8-sig").strip()
                    return f"\n\n### {label}\n\n{attachment}\n\n[附件原文](assets/{filename})\n\n"
                return f"{'!' if is_image else ''}[{label}](assets/{filename})"

            body = LOCAL_ASSET.sub(relocate, body)
            body = EXAMPLE_IMAGE.sub(r"`\1`", body)
            body = re.sub(r"\n{3,}", "\n\n", body).strip() + "\n"
            if "../../assets/" in body:
                raise ValueError(f"Unconverted asset reference: {source}")
            for link in IMAGE_LINK.findall(body):
                if not link.startswith("assets/"):
                    issues.append("external_image_link")
            if not body.startswith("# "):
                issues.append("missing_title_heading")
            if len(body.strip()) < 40:
                issues.append("body_too_short")
            issues = sorted(set(issues))
            frontmatter = {
                "schema_version": 1,
                "doc_id": doc_id,
                "app_name": app_name,
                "app_display_name": app_display_name,
                "source_category": product,
                "source_category_name": PRODUCT_NAMES.get(product, product),
                "title": str(metadata["title"]).strip(),
                "language": language,
                "source": metadata["source"],
                "source_id": str(metadata["source_id"]),
                "source_url": metadata["source_url"],
                "category_path": category_names(metadata, trees[language]),
                "source_updated_at": updated_at(metadata.get("source_updated_at")),
                "fetched_at": metadata.get("fetched_at"),
                "content_sha256": hashlib.sha256(body.encode("utf-8")).hexdigest(),
                "ingest_status": "needs_review" if issues else "ready",
                "issues": issues,
                "asset_paths": sorted(local_assets),
            }
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_text("---\n" + yaml.safe_dump(frontmatter, allow_unicode=True, sort_keys=False, width=120) + "---\n\n" + body, encoding="utf-8")
            counts[frontmatter["ingest_status"]] += 1
            apps[app_name] += 1
    summary = ["# 飞书帮助中心 RAG 文档库", "", "本目录只包含已采集的 Markdown 文档与其本地资源。上传七牛云 Kodo 时保留整个目录的相对路径；MD 与同层 `assets/` 的路径关系不得改变。", "", "顶层按四个主要产品和其他飞书功能分为五类。`source_category` 与 `source_category_name` 保留帮助中心原有细分栏目，供检索过滤；`zh-CN` 与 `en-US` 是两种原文语言。", "", "`ingest_status: ready` 可作为首批索引输入；`needs_review` 的页面保留原文与问题字段，人工核对后再入库。PDF 和视频文件不在本目录。", "", f"文档：{sum(counts.values())} 篇；ready：{counts['ready']} 篇；needs_review：{counts['needs_review']} 篇；资源：{len(assets)} 个。另有 {failed_sources} 个来源入口未生成 Markdown，不在本目录。", "", "| 分类 | app_name | 文档数 |", "| --- | --- | ---: |"]
    display_names = {**{APP_NAMES[key]: value for key, value in APP_DISPLAY_NAMES.items()}, "feishu_other": "其他飞书功能"}
    summary += [f"| {display_names[app]} | {app} | {count} |" for app, count in sorted(apps.items())]
    summary += ["", "FrontMatter 包含稳定文档 ID、应用隔离字段、原链接、分类、清洗正文哈希、资源路径和入库状态。图片使用本地相对路径；对象存储上传时需保留目录层级，后续可按实际 CDN 域名批量改写。", ""]
    (output / "README.md").write_text("\n".join(summary), encoding="utf-8")
    print(json.dumps({"documents": sum(counts.values()), "states": dict(counts), "assets": len(assets), "apps": len(apps)}, ensure_ascii=False), flush=True)


def verify(delivery: Path) -> None:
    output = delivery / "rag-ready"
    documents = list(output.glob("*/*/*.md"))
    seen = set()
    states = Counter()
    links = 0
    for path in documents:
        metadata, body = source_meta(path)
        doc_id = metadata["doc_id"]
        if doc_id in seen:
            raise ValueError(f"Duplicate document ID: {doc_id}")
        seen.add(doc_id)
        if metadata["app_name"] != path.parent.parent.name or metadata["language"] != path.parent.name:
            raise ValueError(f"Path/FrontMatter mismatch: {path}")
        if hashlib.sha256(body.encode("utf-8")).hexdigest() != metadata["content_sha256"]:
            raise ValueError(f"Content hash mismatch: {path}")
        if not str(metadata["source_url"]).startswith("https://"):
            raise ValueError(f"Invalid source URL: {path}")
        for asset in metadata["asset_paths"]:
            if not (path.parent / asset).is_file():
                raise FileNotFoundError(f"Missing asset: {path} -> {asset}")
        for asset in re.findall(r"\]\((assets/[^)]+)\)", body):
            if asset not in metadata["asset_paths"] or not (path.parent / asset).is_file():
                raise FileNotFoundError(f"Undeclared asset: {path} -> {asset}")
            links += 1
        if any(token in body for token in ('<a id="block-', "../../assets/", "[官方原文]")):
            raise ValueError(f"Collector artifact remains: {path}")
        if metadata["ingest_status"] == "ready" and metadata["issues"]:
            raise ValueError(f"Ready document has issues: {path}")
        states[metadata["ingest_status"]] += 1
    print(json.dumps({"verified": len(documents), "states": dict(states), "asset_references": links}, ensure_ascii=False), flush=True)


def repair(delivery: Path) -> None:
    output = delivery / "rag-ready"
    changed = 0
    states = Counter()
    for path in output.glob("*/*/*.md"):
        metadata, body = source_meta(path)
        original_body = body
        body = EXAMPLE_IMAGE.sub(r"`\1`", body)
        for asset in list(metadata["asset_paths"]):
            if not asset.endswith(".md"):
                continue
            pattern = re.compile(r"\[([^]\n]*)\]\(" + re.escape(asset) + r"\)")
            if len(pattern.findall(body)) != 1:
                raise ValueError(f"Attachment reference mismatch: {path} -> {asset}")
            original = path.parent / asset
            renamed = original.with_suffix(".txt")
            original.rename(renamed)
            attachment = renamed.read_text(encoding="utf-8-sig").strip()
            new_asset = str(Path(asset).with_suffix(".txt")).replace("\\", "/")
            body = pattern.sub(lambda match: f"\n\n### {match.group(1)}\n\n{attachment}\n\n[附件原文]({new_asset})\n\n", body)
            metadata["asset_paths"].remove(asset)
            metadata["asset_paths"].append(new_asset)
        if body != original_body:
            body = re.sub(r"\n{3,}", "\n\n", body).strip() + "\n"
            metadata["asset_paths"].sort()
            metadata["issues"] = [issue for issue in metadata["issues"] if issue != "external_image_link"]
            if any(not link.startswith("assets/") for link in IMAGE_LINK.findall(body)):
                metadata["issues"].append("external_image_link")
            metadata["issues"] = sorted(set(metadata["issues"]))
            metadata["ingest_status"] = "needs_review" if metadata["issues"] else "ready"
            metadata["content_sha256"] = hashlib.sha256(body.encode("utf-8")).hexdigest()
            path.write_text("---\n" + yaml.safe_dump(metadata, allow_unicode=True, sort_keys=False, width=120) + "---\n\n" + body, encoding="utf-8")
            changed += 1
        states[metadata["ingest_status"]] += 1
    readme = output / "README.md"
    summary = readme.read_text(encoding="utf-8")
    summary = re.sub(r"文档：\d+ 篇；ready：\d+ 篇；needs_review：\d+ 篇；", f"文档：{sum(states.values())} 篇；ready：{states['ready']} 篇；needs_review：{states['needs_review']} 篇；", summary)
    readme.write_text(summary, encoding="utf-8")
    print(json.dumps({"repaired": changed, "states": dict(states)}, ensure_ascii=False), flush=True)


if __name__ == "__main__":
    location = Path(sys.argv[1]).resolve()
    if len(sys.argv) > 2 and sys.argv[2] == "--verify":
        verify(location)
    elif len(sys.argv) > 2 and sys.argv[2] == "--repair":
        repair(location)
    else:
        build(location)
