from __future__ import annotations

import json
from collections import Counter, defaultdict
from pathlib import Path

from .common import read_jsonl, stable_id, write_json

PRODUCT_NAMES = {
    "docs": "飞书云文档", "base": "飞书多维表格", "project": "飞书项目", "miaoda": "飞书妙搭",
    "account": "账号与设置", "admin": "企业管理后台", "ai": "飞书 AI", "app-directory": "应用中心",
    "approval": "审批", "attendance": "假勤", "calendar": "日历", "developer": "开发与集成",
    "events": "活动专区", "getting-started": "新手入门", "help-desk": "服务台", "im": "即时消息",
    "mail": "邮箱", "meeting": "视频会议", "meeting-room": "会议室", "okr": "飞书 OKR",
    "people": "飞书 People", "tasks": "任务", "updates": "产品更新", "workplace": "工作台",
    "best-practices": "先进实践", "resources": "更多资源", "overview": "功能概览",
    "live": "飞书直播", "forms": "飞书问卷", "translation": "翻译", "unclassified": "待确认分类",
}


def build_indexes(run: Path, status: dict[str, dict]) -> None:
    rows = read_jsonl(run / "inventory" / "discovered.jsonl")
    grouped = defaultdict(list)
    for row in rows:
        grouped[(row["product"], row["language"])].append(row)
    delivery = run / "delivery"
    root_lines = [
        "# 飞书帮助内容归档", "",
        "按产品、语言查看官方来源的 Markdown、PDF 和 Wiki 索引。覆盖情况见 [验收报告](reports/coverage.md)和[逐项问题清单](reports/issues.jsonl)。", "",
        "`exported` 表示 MD、PDF 和 Wiki 来源页已生成且程序未发现内容缺项；`needs_review` 表示文件已生成但有媒体、附件或特殊内容块待补；`failed` 表示原页面没有可解析正文或访问失败。",
        "按本次要求不保存视频文件。文章中的视频仅保留官方地址或官方原文入口。",
        "Wiki 主题页是带来源链接的原文摘录索引，跨来源事实综合尚未完成人工复核。", "",
    ]
    overall = Counter()
    for (product, language), items in sorted(grouped.items()):
        directory = delivery / "products" / product
        wiki = directory / "wiki" / language
        wiki.mkdir(parents=True, exist_ok=True)
        display_name = PRODUCT_NAMES.get(product, product)
        index_lines = [f"# {display_name} / {language}", "", f"目录名：`{product}`。以下每项对应一篇官方来源。", ""]
        wiki_lines = [f"# {product} / {language} Wiki", "", "## 来源索引", ""]
        source_map = []
        counts = Counter()
        for row in sorted(items, key=lambda item: (item.get("category_path", []), item.get("title", ""), item["key"])):
            record = status.get(row["key"], {})
            state = record.get("state", "pending")
            counts[state] += 1
            overall[state] += 1
            filename = stable_id(row["source"] + "-" + row["id"])
            md = directory / "markdown" / language / f"{filename}.md"
            pdf = directory / "pdf" / language / f"{filename}.pdf"
            source = wiki / "sources" / f"{filename}.md"
            title = row.get("title", "").replace("[", "\\[").replace("]", "\\]") or row["key"]
            links = [f"[官方]({row['url']})"]
            if md.exists():
                links.append(f"[MD](markdown/{language}/{filename}.md)")
            if pdf.exists():
                links.append(f"[PDF](pdf/{language}/{filename}.pdf)")
            if source.exists():
                links.append(f"[Wiki](wiki/{language}/sources/{filename}.md)")
                wiki_lines.append(f"- [{title}](sources/{filename}.md) ({state})")
            index_lines.append(f"- {title} ({state}): " + " · ".join(links))
            source_map.append({"key": row["key"], "state": state, "title": row.get("title"),
                               "url": row["url"], "markdown": str(md.relative_to(delivery)) if md.exists() else None,
                               "pdf": str(pdf.relative_to(delivery)) if pdf.exists() else None,
                               "wiki_source": str(source.relative_to(delivery)) if source.exists() else None})
        (directory / f"index-{language}.md").write_text("\n".join(index_lines) + "\n", encoding="utf-8")
        if not (wiki / "coverage.json").exists():
            (wiki / "index.md").write_text("\n".join(wiki_lines) + "\n", encoding="utf-8")
        (wiki / "SCHEMA.md").write_text(
            "# Wiki 组织约定\n\n"
            "本目录按产品和语言隔离。`sources/` 是官方文章的可追溯入口；"
            "每个入口链接完整原文 Markdown 和官方 URL。`index.md` 列出本次已发现来源。\n\n"
            "主题索引由确定性程序按小节摘录生成，未进行跨文章事实改写；concepts、tasks、troubleshooting 按主题收录来源摘录，syntheses 收录阅读路径。"
            "遇到相互冲突的版本或权限条件，应核对原文和抓取时间。\n",
            encoding="utf-8",
        )
        if not (wiki / "log.md").exists():
            (wiki / "log.md").write_text(
                f"# 处理日志\n\n- 来源索引生成：{len(items)} 篇；状态：{dict(counts)}。\n", encoding="utf-8")
        write_json(directory / f"manifest-{language}.json", {"product": product, "language": language,
                    "total": len(items), "states": dict(counts), "sources": source_map})
        root_lines.append(f"- [{display_name} / {language}](products/{product}/index-{language}.md)：{len(items)} 篇，已生成且程序未发现缺项 {counts['exported']} 篇，需复核 {counts['needs_review']} 篇。")
    root_lines.extend(["", f"总计 {len(rows)} 个来源；状态：{dict(overall)}。", "未通过的具体原因以验收报告为准。", ""])
    (delivery / "README.md").write_text("\n".join(root_lines), encoding="utf-8")
