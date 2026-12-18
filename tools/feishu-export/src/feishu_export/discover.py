from __future__ import annotations

import json
import re
from collections import defaultdict
from urllib.parse import unquote
from xml.etree import ElementTree

from .common import load_assigned_json, write_json, write_jsonl

HELP_BASE = "https://www.feishu.cn"
PROJECT_BASE = "https://project.feishu.cn/b/helpcenter"
PRODUCTS = {
    "6933474571605508097": "docs",
    "6933474572494716956": "base",
    "7101257884301901825": "project",
}
SLUGS = {
    "账号与设置": "account", "飞书 AI": "ai", "即时消息": "im", "视频会议": "meeting",
    "会议室": "meeting-room", "云文档": "docs", "多维表格": "base", "邮箱": "mail",
    "审批": "approval", "假勤": "attendance", "工作台": "workplace", "企业管理后台": "admin",
    "更多资源": "resources", "新手引导": "getting-started", "功能概览": "overview",
    "产品更新": "updates", "先进实践": "best-practices", "开发与集成": "developer",
    "活动专区": "events", "新手入门": "getting-started", "应用中心": "app-directory",
    "任务": "tasks", "日历": "calendar", "飞书OKR": "okr", "飞书People": "people",
    "服务台": "help-desk", "账号与设置": "account",
    "More Resources": "resources", "Using Feishu": "overview", "Getting Started": "getting-started",
    "Feishu Developer": "developer", "Feishu Activities": "events", "Feishu Solutions": "best-practices",
    "What's New": "updates", "Help Desk": "help-desk", "Admin Console": "admin",
    "App Directory": "app-directory", "Feishu AI": "ai", "Feishu People": "people",
    "Feishu OKR": "okr", "Meetings": "meeting", "Account and Settings": "account",
    "Attendance": "attendance", "Base": "base", "Approval": "approval", "Docs": "docs",
    "Meeting Room": "meeting-room", "Workplace": "workplace", "Email": "mail",
    "Calendar": "calendar", "Tasks": "tasks", "Messenger": "im", "Getting started": "getting-started",
    "Meego": "project",
}


def sitemap_urls(fetcher, url: str, snapshots) -> list[str]:
    response = fetcher.get(url)
    snapshots.mkdir(parents=True, exist_ok=True)
    (snapshots / "help-sitemap.xml").write_bytes(response.content)
    root = ElementTree.fromstring(response.content)
    if root.tag.endswith("sitemapindex"):
        result = []
        for entry in root:
            link = next((node.text for node in entry if node.tag.endswith("loc")), None)
            if link and link.startswith("https://www.feishu.cn/hc/sitemap/"):
                result.extend(sitemap_urls(fetcher, link, snapshots))
        return result
    return [child.text for entry in root for child in entry if child.tag.endswith("loc") and child.text]


def discover_helpcenter(fetcher, run):
    snapshots = run / "snapshots"
    categories_by_language = {}
    articles_by_language = {}
    for language in ("zh-CN", "en-US"):
        response = fetcher.get(f"{HELP_BASE}/hc/api/categoryTree?language={language}")
        data = response.json()
        if data.get("code") != 0:
            raise ValueError(f"categoryTree rejected {language}: {data.get('code')}")
        write_json(snapshots / f"category-tree-{language}.json", data)
        categories_by_language[language] = data["data"]["category_list"]
        articles_by_language[language] = data["data"]["article_list"]

    sitemap = sitemap_urls(fetcher, f"{HELP_BASE}/hc/sitemap/sitemap1.xml", snapshots)
    sitemap_by_key: dict[tuple[str, str], str] = {}
    for url in sitemap:
        match = re.search(r"/hc/(zh-CN|en-US)/articles/(\d+)", url)
        if match:
            sitemap_by_key[(match[1], match[2])] = url

    categories = categories_by_language["zh-CN"]
    names_by_language = {language: {str(item["id"]): item["name"] for item in items} for language, items in categories_by_language.items()}
    parents_by_language = {language: {str(item["id"]): str(item.get("parent_id", "")) for item in items} for language, items in categories_by_language.items()}
    top_by_language = {language: {str(item["id"]): SLUGS[item["name"]] for item in items if item["name"] in SLUGS} for language, items in categories_by_language.items()}
    root_id = str(json.loads((snapshots / "category-tree-zh-CN.json").read_text(encoding="utf-8"))["data"]["root_id"])

    def classify(category_id, language):
        parents = parents_by_language[language]
        top = top_by_language[language]
        seen = set()
        while category_id and category_id not in seen:
            if category_id in top:
                return top[category_id]
            seen.add(category_id)
            category_id = parents.get(category_id, "")
        return "unclassified"

    rows_by_key = {}
    for language, articles in articles_by_language.items():
        for item in articles:
            path = item.get("path", "")
            match = re.search(r"/articles/(\d+)", path)
            if not match:
                continue
            public_id = match[1]
            key = (language, public_id)
            category_id = str(item.get("category_id", ""))
            product = classify(category_id, language)
            rows_by_key[key] = {
                "key": f"helpcenter:{language}:{public_id}", "source": "helpcenter",
                "language": language, "id": public_id, "content_id": str(item["id"]),
                "title": item.get("title", ""), "url": sitemap_by_key.get(key, HELP_BASE + path),
                "category_id": category_id, "category_name": names_by_language[language].get(category_id, ""),
                "product": product, "discovered_by": ["category_tree"],
            }
    for key, url in sitemap_by_key.items():
        if key in rows_by_key:
            rows_by_key[key]["discovered_by"].append("sitemap")
        else:
            language, public_id = key
            rows_by_key[key] = {
                "key": f"helpcenter:{language}:{public_id}", "source": "helpcenter",
                "language": language, "id": public_id, "content_id": None,
                "title": unquote(url.rsplit("/", 1)[-1].split("-", 1)[-1]), "url": url,
                "category_id": None, "category_name": None,
                "product": "unclassified", "discovered_by": ["sitemap"],
            }
    write_json(run / "inventory" / "helpcenter-summary.json", {
        "category_counts": {language: len(items) for language, items in categories_by_language.items()},
        "article_counts": {language: len(items) for language, items in articles_by_language.items()},
        "sitemap_urls": len(sitemap), "sitemap_articles": len(sitemap_by_key),
        "unique_articles": len(rows_by_key), "root_id": root_id,
    })
    write_json(run / "inventory" / "categories-zh-CN.json", categories)
    return list(rows_by_key.values())


def discover_project(fetcher, run):
    response = fetcher.get(PROJECT_BASE)
    (run / "snapshots").mkdir(parents=True, exist_ok=True)
    (run / "snapshots" / "project-index.html").write_bytes(response.content)
    data = load_assigned_json(response.content.decode("utf-8"), "window._ROUTER_DATA")["loaderData"]["layout"]
    menus = data["siteDetail"]["header"]["menu"]
    rows = []

    def walk(nodes, ancestors, root_path):
        for node in nodes:
            if not node.get("is_dir") and node.get("status") != 1:
                continue
            path = node.get("path", "")
            title = node.get("title", "")
            lineage = ancestors + [title]
            if not node.get("is_dir") and path:
                lang = {"zh": "zh-CN", "en": "en-US"}.get(node.get("lang"), node.get("lang", "zh-CN"))
                rows.append({
                    "key": f"project:{lang}:{node['_id']}", "source": "project",
                    "language": lang, "id": node["_id"], "title": title,
                    "url": f"{PROJECT_BASE}/{root_path}/{path}", "product": "project",
                    "category_path": lineage[:-1], "discovered_by": ["project_tree"],
                })
            walk(node.get("subs", []), lineage, root_path)

    menu_summary = []
    for menu in menus:
        menu_path = menu.get("path", "").strip("/")
        if not menu_path:
            continue
        root_path = menu_path.split("/")[0]
        if root_path == data["pageDetail"].get("path", "").strip("/").split("/")[0]:
            structure = data["busStructure"]
        else:
            menu_response = fetcher.get(f"{PROJECT_BASE}/{menu_path}")
            menu_data = load_assigned_json(menu_response.content.decode("utf-8"), "window._ROUTER_DATA")["loaderData"]["layout"]
            structure = menu_data["busStructure"]
            (run / "snapshots" / f"project-index-{root_path}.html").write_bytes(menu_response.content)
        write_json(run / "inventory" / f"project-tree-{root_path}.json", structure)
        before = len(rows)
        walk(structure, [menu.get("title", root_path)], root_path)
        menu_summary.append({"root": root_path, "title": menu.get("title"), "pages": len(rows) - before})
    rows = list({row["key"]: row for row in rows}.values())
    write_json(run / "inventory" / "project-summary.json", {
        "menus": menu_summary, "leaf_pages": len(rows),
        "languages": sorted({row["language"] for row in rows}),
    })
    return rows


def discover(fetcher, run):
    rows = discover_helpcenter(fetcher, run) + discover_project(fetcher, run)
    write_jsonl(run / "inventory" / "discovered.jsonl", rows)
    summary = defaultdict(int)
    for row in rows:
        summary[(row["source"], row["language"], row["product"])] += 1
    write_json(run / "inventory" / "counts.json", {"|".join(key): count for key, count in sorted(summary.items())})
    return rows
