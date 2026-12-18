"""Build a Chinese-first browsing view from the frozen delivery manifests."""

from __future__ import annotations

import json
import os
import re
import sys
from collections import defaultdict
from pathlib import Path
from urllib.parse import quote

from feishu_export.index import PRODUCT_NAMES


MAIN_GROUPS = {
    "docs": "飞书云文档",
    "base": "飞书多维表格",
    "project": "飞书项目",
    "miaoda": "飞书妙搭",
}
ASSET = re.compile(r"\.\./\.\./assets/([A-Za-z0-9_.-]+)")
LOCAL_ASSET = re.compile(r"\(assets/([A-Za-z0-9_.-]+)\)")
INVALID_FILENAME = re.compile(r'[<>:"/\\|?*\x00-\x1f]')


def name_for(row: dict, slug: str) -> str:
    title = INVALID_FILENAME.sub("_", row.get("title") or "文章")
    title = re.sub(r"\s+", "_", title).strip(" ._")[:36] or "文章"
    identity = row["key"].replace(":", "-")
    prefix = "" if slug in MAIN_GROUPS else PRODUCT_NAMES.get(slug, slug) + "_"
    return f"{prefix}{title}__{identity}"


def link(target: Path) -> str:
    return quote(target.as_posix(), safe="/-_.()")


def hardlink(source: Path, target: Path) -> bool:
    target.parent.mkdir(parents=True, exist_ok=True)
    if target.exists():
        if not os.path.samefile(source, target):
            raise ValueError(f"Existing file differs: {target}")
        return False
    os.link(source, target)
    return True


def build(delivery: Path) -> None:
    output = delivery / "中文内容"
    if output.exists():
        raise ValueError(f"Browsing view already exists: {output}")
    manifests = sorted((delivery / "products").glob("*/manifest-zh-CN.json"))
    groups = defaultdict(list)
    asset_links = 0
    pdf_links = 0

    for manifest_path in manifests:
        manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
        slug = manifest["product"]
        group = MAIN_GROUPS.get(slug, "其他飞书功能")
        for row in manifest["sources"]:
            if not row.get("markdown") or not row.get("pdf"):
                continue
            source_md = delivery / row["markdown"].replace("\\", "/")
            source_pdf = delivery / row["pdf"].replace("\\", "/")
            if not source_md.is_file() or not source_pdf.is_file():
                raise FileNotFoundError(f"Missing source files: {row['key']}")
            stem = name_for(row, slug)
            target_md = output / group / "MD" / f"{stem}.md"
            target_pdf = output / group / "PDF" / f"{stem}.pdf"
            target_md.parent.mkdir(parents=True, exist_ok=True)
            content = source_md.read_text(encoding="utf-8")

            def relocate(match: re.Match[str]) -> str:
                nonlocal asset_links
                asset = match.group(1)
                original = source_md.parent.parent.parent / "assets" / asset
                if not original.is_file():
                    raise FileNotFoundError(f"Missing article asset: {original}")
                local = f"{slug}-{asset}"
                if hardlink(original, target_md.parent / "assets" / local):
                    asset_links += 1
                return "assets/" + local

            target_md.write_text(ASSET.sub(relocate, content), encoding="utf-8")
            if hardlink(source_pdf, target_pdf):
                pdf_links += 1
            groups[group].append((slug, row, target_md.name, target_pdf.name))

    names = [*MAIN_GROUPS.values(), "其他飞书功能"]
    root_lines = ["# 飞书帮助中心 · 中文内容", "", "按主要产品查看中文原文。每类直接提供 `MD`、`PDF` 和按标题排列的 `目录.md`；图片保存在对应 `MD/assets` 中。", "", "| 分类 | 文章 | 目录 |", "| --- | ---: | --- |"]
    for group in names:
        items = groups[group]
        root_lines.append(f"| {group} | {len(items)} | [打开]({link(Path(group) / '目录.md')}) |")
        lines = [f"# {group}", "", f"中文 MD/PDF：{len(items)} 篇。", ""]
        if group in MAIN_GROUPS.values():
            slug = next(key for key, value in MAIN_GROUPS.items() if value == group)
            lines.append(f"[知识主题索引](../../products/{slug}/wiki/zh-CN/index.md) · [原始来源索引](../../products/{slug}/index-zh-CN.md)")
            lines.append("")
        current = None
        for slug, row, md_name, pdf_name in sorted(items, key=lambda item: (PRODUCT_NAMES.get(item[0], item[0]), item[1].get("title") or "", item[1]["key"])):
            if group == "其他飞书功能" and slug != current:
                current = slug
                lines.extend([f"## {PRODUCT_NAMES.get(slug, slug)}", ""])
            title = (row.get("title") or row["key"]).replace("[", "\\[").replace("]", "\\]")
            state = "（需复核）" if row["state"] != "exported" else ""
            lines.append(f"- {title}{state}：[MD]({link(Path('MD') / md_name)}) · [PDF]({link(Path('PDF') / pdf_name)})")
        (output / group / "目录.md").write_text("\n".join(lines) + "\n", encoding="utf-8")
    root_lines.extend(["", "其他飞书功能合并了管理后台、即时消息、会议、邮箱、审批等功能主题；这些是帮助中心分类，不代表独立产品数量。", "英文原文和细分分类仍保存在 [完整归档](../README.md)。不可访问和需复核条目见 [验收报告](../reports/coverage.md)。", ""])
    (output / "README.md").write_text("\n".join(root_lines), encoding="utf-8")
    report = {"language": "zh-CN", "groups": {group: len(groups[group]) for group in names},
              "articles": sum(map(len, groups.values())), "pdf_hardlinks": pdf_links, "asset_hardlinks": asset_links}
    (delivery / "reports" / "simple-view.json").write_text(json.dumps(report, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    print(json.dumps(report, ensure_ascii=False), flush=True)


def verify(delivery: Path) -> None:
    output = delivery / "中文内容"
    expected = json.loads((delivery / "reports" / "simple-view.json").read_text(encoding="utf-8"))
    counts = {}
    local_assets = 0
    for group, total in expected["groups"].items():
        directory = output / group
        markdown = list((directory / "MD").glob("*.md"))
        pdf = list((directory / "PDF").glob("*.pdf"))
        if len(markdown) != total or len(pdf) != total or not (directory / "目录.md").is_file():
            raise ValueError(f"Incomplete group: {group} (MD={len(markdown)}, PDF={len(pdf)}, expected={total})")
        for source in markdown:
            content = source.read_text(encoding="utf-8")
            if "视频本地文件" in content or "../../assets/" in content:
                raise ValueError(f"Unconverted source link: {source}")
            if not (directory / "PDF" / (source.stem + ".pdf")).is_file():
                raise FileNotFoundError(f"Missing matching PDF: {source}")
            for name in LOCAL_ASSET.findall(content):
                if not (directory / "MD" / "assets" / name).is_file():
                    raise FileNotFoundError(f"Missing local asset: {source} -> {name}")
                local_assets += 1
        counts[group] = total
    if sum(counts.values()) != expected["articles"]:
        raise ValueError("Article count differs from build report")
    result = {"passed": True, "groups": counts, "articles": sum(counts.values()), "local_asset_references": local_assets}
    (delivery / "reports" / "simple-view-check.json").write_text(json.dumps(result, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    print(json.dumps(result, ensure_ascii=False), flush=True)


if __name__ == "__main__":
    if len(sys.argv) > 2 and sys.argv[2] == "--verify":
        verify(Path(sys.argv[1]).resolve())
    else:
        build(Path(sys.argv[1]).resolve())
