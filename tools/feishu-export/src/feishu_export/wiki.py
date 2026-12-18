from __future__ import annotations

import json
import re
from collections import defaultdict
from datetime import datetime, timezone
from pathlib import Path

from .common import read_jsonl, sha256, stable_id, write_json
from .render import iter_blocks


def compile_wiki(run: Path, status: dict[str, dict]) -> None:
    groups = defaultdict(list)
    excluded = []
    for row in read_jsonl(run / "inventory/discovered.jsonl"):
        record = status.get(row["key"], {})
        if record.get("state") != "exported" or row["product"] == "unclassified":
            excluded.append({"key": row["key"], "reason": record.get("state", "pending")})
            continue
        path = run / "parsed" / row["source"] / row["language"] / f"{row['id']}.json"
        if not path.exists():
            continue
        page = json.loads(path.read_text(encoding="utf-8"))
        groups[(row["product"], row["language"])].append((row, page))
    report = {"products": [], "excluded_sources": excluded, "mode": "extractive-topic-index", "manual_review_required": True}
    for (product, language), pages in sorted(groups.items()):
        directory = run / "delivery/products" / product
        wiki = directory / "wiki" / language
        category_names = {}
        category_path = run / "snapshots" / f"category-tree-{language}.json"
        if category_path.exists():
            category_names = {str(item["id"]): item["name"] for item in json.loads(category_path.read_text(encoding="utf-8"))["data"]["category_list"]}
        topics = defaultdict(list)
        coverage = []
        for row, page in pages:
            category = row.get("category_name") or next((str(item) for item in reversed(page.get("category_path", [])) if item), product)
            category = category_names.get(category, category)
            filename = stable_id(page["source"] + "-" + page["id"])
            raw_path = directory / "markdown" / language / f"{filename}.md"
            # Stable anchors make every excerpt traceable to an exact archived block.
            raw = raw_path.read_text(encoding="utf-8")
            if '<a id="block-' not in raw:
                blocks = list(iter_blocks(page))
                cursor = 0
                for block_index, block in enumerate(blocks, 1):
                    value = block.get("text")
                    if not value:
                        continue
                    position = raw.find(value, max(cursor, raw.find("\n---\n") + 5))
                    if position < 0:
                        continue
                    line_start = raw.rfind("\n", 0, position) + 1
                    anchor = f'<a id="block-{block_index:05d}"></a>\n\n'
                    raw = raw[:line_start] + anchor + raw[line_start:]
                    cursor = position + len(anchor) + len(value)
                raw_path.write_text(raw, encoding="utf-8")
            section = "简介"
            paragraphs = []
            start_index = None

            def save_section():
                if not paragraphs:
                    return
                identity = page["title"] + " " + section
                kind = "troubleshooting" if re.search(r"问题|失败|无法|报错|故障|FAQ|troubleshoot|error|cannot|can't", identity, re.I) else "tasks" if re.search(r"如何|使用|创建|设置|管理|配置|操作|how to|create|configure|manage|set up", identity, re.I) else "concepts"
                excerpt = paragraphs[0]
                if len(excerpt) > 700:
                    excerpt = excerpt[:700] + "…（完整内容见原文小节）"
                topics[(kind, category)].append({"title": page["title"], "section": section, "excerpt": excerpt,
                    "source": page["key"], "filename": filename, "block": start_index,
                    "raw_hash": page.get("raw_hash"), "source_updated_at": page.get("source_updated_at")})
                coverage.append({"source": page["key"], "section": section, "block": start_index, "topic": [kind, category],
                                 "mode": "indexed_with_excerpt", "source_hash": page.get("raw_hash")})

            for block_index, block in enumerate(iter_blocks(page), 1):
                kind = block.get("type", "")
                if kind.startswith("heading") or re.fullmatch(r"h[1-6]", kind):
                    save_section()
                    section = block.get("text", "正文")
                    paragraphs = []
                    start_index = None
                elif block.get("text"):
                    if start_index is None:
                        start_index = block_index
                    paragraphs.append(block["text"])
            save_section()
        index = [f"# {product} / {language} Wiki", "", "按概念、操作和问题整理的来源主题索引。主题页保留原文摘录及具体来源块链接；未做跨来源事实改写，自动分类与摘录需要人工复核。", "", "## 主题入口", ""]
        synthesis = [f"# {product} 主题与阅读路径", "", "本页汇集各主题的来源入口，供检索与后续知识综合使用。不同版本、套餐或设备的条件以各篇官方原文为准。", ""]
        for (kind, category), entries in sorted(topics.items()):
            topic_id = sha256(category.encode("utf-8"))[:12]
            target = wiki / kind / f"{topic_id}.md"
            target.parent.mkdir(parents=True, exist_ok=True)
            lines = ["---", f"title: {json.dumps(category, ensure_ascii=False)}", f"product: {json.dumps(product)}",
                f"language: {json.dumps(language)}", f"page_type: {json.dumps(kind)}", 'generator: "deterministic-excerpts-v1"',
                'review_status: "needs_human_review"', "---", "", f"# {category}", "", "摘录保持原文表述，点击证据可回到完整来源段落。", ""]
            for entry in entries:
                anchor = f"#block-{entry['block']:05d}" if entry["block"] else ""
                source = f"../../../markdown/{language}/{entry['filename']}.md{anchor}"
                lines.extend([f"## {entry['title']} / {entry['section']}", "", entry["excerpt"], "",
                    f"证据：[{entry['title']} · {entry['section']}]({source})；[来源页](../sources/{entry['filename']}.md)", ""])
            target.write_text("\n".join(lines), encoding="utf-8")
            index.append(f"- [{category} / {kind}]({kind}/{topic_id}.md)：{len(entries)} 个来源小节")
            synthesis.append(f"- [{category} / {kind}](../{kind}/{topic_id}.md)：从这些来源小节进入该主题。")
        synth_path = wiki / "syntheses" / "reading-map.md"
        synth_path.parent.mkdir(parents=True, exist_ok=True)
        synth_path.write_text("\n".join(synthesis) + "\n", encoding="utf-8")
        index.extend(["", "## 综合入口", "", "- [主题与阅读路径](syntheses/reading-map.md)", "", "## 全部可用来源", ""])
        for row, page in pages:
            filename = stable_id(page["source"] + "-" + page["id"])
            index.append(f"- [{page['title']}](sources/{filename}.md)")
        (wiki / "index.md").write_text("\n".join(index) + "\n", encoding="utf-8")
        write_json(wiki / "coverage.json", {"source_pages": len(pages), "sections": coverage,
            "note": "Coverage means source sections indexed, not that all assertions have undergone semantic review."})
        with (wiki / "log.md").open("a", encoding="utf-8") as output:
            output.write(f"\n- {datetime.now(timezone.utc).isoformat()} topic ingest: {len(pages)} 来源，{len(coverage)} 小节，{len(topics)} 主题。模式为原文摘录索引，待人工复核。\n")
        report["products"].append({"product": product, "language": language, "sources": len(pages), "sections": len(coverage), "topics": len(topics)})
    write_json(run / "delivery/reports/wiki-build.json", report)
    print(f"Wiki topic groups={len(report['products'])}; sources excluded={len(excluded)}", flush=True)
