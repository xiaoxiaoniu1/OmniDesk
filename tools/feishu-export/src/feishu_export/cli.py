from __future__ import annotations

import argparse
import json
import os
import re
import subprocess
import sys
import threading
from collections import Counter, defaultdict
from concurrent.futures import ThreadPoolExecutor, as_completed
from datetime import datetime, timezone
from pathlib import Path
from urllib.parse import unquote, urlsplit, urlunsplit

from pypdf import PdfReader

from .common import read_jsonl, sha256, stable_id, write_json, write_jsonl
from .classify import classify_inventory
from .discover import discover
from .fetch import Fetcher
from .index import build_indexes
from .media import archive_media, omit_media
from .parse import parse_page
from .render import collect_assets, render_markdown, render_pdf, render_source_wiki
from .wiki import compile_wiki

PACKAGE_ROOT = Path(__file__).resolve().parents[2]


def now() -> str:
    return datetime.now(timezone.utc).isoformat()


def source_path(run: Path, row: dict) -> Path:
    return run / "snapshots" / "pages" / row["source"] / row["language"] / f"{stable_id(row['id'])}.html"


def parsed_path(run: Path, row: dict) -> Path:
    return run / "parsed" / row["source"] / row["language"] / f"{stable_id(row['id'])}.json"


def product_dir(run: Path, row: dict) -> Path:
    return run / "delivery" / "products" / row["product"]


def status_path(run: Path) -> Path:
    return run / "work" / "status.jsonl"


def read_status(run: Path) -> dict[str, dict]:
    path = status_path(run)
    return {row["key"]: row for row in read_jsonl(path)} if path.exists() else {}


def save_status(run: Path, status: dict[str, dict]) -> None:
    write_jsonl(status_path(run), list(status.values()))


def ensure_run(run: Path) -> None:
    run.mkdir(parents=True, exist_ok=True)
    metadata = run / "run.json"
    if not metadata.exists():
        write_json(metadata, {"started_at": now(), "status": "in_progress", "purpose": "feishu_help_export"})


def discover_miaoda(run: Path) -> list[dict]:
    output = run / "inventory" / "miaoda-tree.json"
    if not output.exists():
        command = ["node", str(PACKAGE_ROOT / "wiki-tree.cjs"), str(output)]
        result = subprocess.run(command, capture_output=True, text=True, timeout=600)
        if result.returncode not in (0, 2) or not output.exists():
            raise RuntimeError(f"Miaoda tree discovery failed: {result.stderr[-2000:]}")
    tree = json.loads(output.read_text(encoding="utf-8"))
    nodes = tree["nodes"]
    child_map = tree["childMap"]
    root = tree["rootToken"]
    rows = []
    seen = set()

    def walk(token: str, ancestors: list[str]):
        if token in seen or token not in nodes:
            return
        seen.add(token)
        node = nodes[token]
        if node.get("entity_delete_flag"):
            return
        title = node.get("title") or token
        rows.append({
            "key": f"wiki:zh-CN:{token}", "source": "wiki", "language": "zh-CN",
            "id": token, "title": title, "url": node.get("url") or f"https://bytedance.larkoffice.com/wiki/{token}",
            "product": "miaoda", "category_path": ancestors,
            "obj_token": node.get("obj_token"), "obj_type": node.get("obj_type"),
            "discovered_by": ["official_miaoda_wiki_tree"],
        })
        for child in child_map.get(token, []):
            walk(child, ancestors + [title])

    walk(root, [])
    if tree.get("errors"):
        write_json(run / "reports" / "miaoda-discovery-errors.json", tree["errors"])
    return rows


def run_discover(run: Path, fetcher: Fetcher) -> None:
    ensure_run(run)
    rows = discover(fetcher, run)
    rows.extend(discover_miaoda(run))
    rows = list({row["key"]: row for row in rows}.values())
    write_jsonl(run / "inventory" / "discovered.jsonl", rows)
    counts = Counter((row["source"], row["language"], row["product"]) for row in rows)
    write_json(run / "reports" / "discovery-counts.json", {"|".join(key): value for key, value in sorted(counts.items())})
    print(f"Discovered {len(rows)} pages. {dict(counts)}", flush=True)


def run_fetch(run: Path, fetcher: Fetcher, workers: int, limit: int | None) -> None:
    rows = read_jsonl(run / "inventory" / "discovered.jsonl")
    if limit:
        rows = rows[:limit]
    status = read_status(run)
    lock = threading.Lock()
    done = 0

    def process(row: dict) -> tuple[str, dict]:
        html_path = source_path(run, row)
        page_path = parsed_path(run, row)
        base_status = {"key": row["key"], "product": row["product"], "language": row["language"], "source": row["source"]}
        if page_path.exists() and html_path.exists():
            return row["key"], {**base_status, "state": "parsed", "reused": True}
        try:
            response = fetcher.get(row["url"])
            html_bytes = response.content
            html_text = html_bytes.decode("utf-8", errors="replace")
            html_path.parent.mkdir(parents=True, exist_ok=True)
            html_path.write_bytes(html_bytes)
            page = parse_page(html_text, row)
            page["fetched_at"] = now()
            page["raw_hash"] = sha256(html_bytes)
            page["source_url_final"] = response.url
            write_json(page_path, page)
            return row["key"], {**base_status, "state": "parsed", "bytes": len(html_bytes), "variants": len(page["variants"])}
        except Exception as error:
            return row["key"], {**base_status, "state": "failed", "error": str(error)[:800]}

    with ThreadPoolExecutor(max_workers=workers) as pool:
        pending = [row for row in rows if not source_path(run, row).exists()]
        futures = {pool.submit(process, row): row for row in pending}
        print(f"Fetch/parse pending {len(pending)} of {len(rows)}", flush=True)
        for future in as_completed(futures):
            key, result = future.result()
            with lock:
                status[key] = result
                done += 1
                if done % 25 == 0 or done == len(pending):
                    save_status(run, status)
                    print(f"Fetched/parsed {done}/{len(pending)}; failed={sum(x['state'] == 'failed' for x in status.values())}", flush=True)
    save_status(run, status)


def run_reparse(run: Path, workers: int, source_filter: str | None = None, ids: set[str] | None = None) -> None:
    rows = read_jsonl(run / "inventory" / "discovered.jsonl")
    status = read_status(run)
    available = [row for row in rows if source_path(run, row).exists()
                 and (source_filter is None or row["source"] == source_filter)
                 and (ids is None or row["id"] in ids)]
    tree_path = run / "inventory" / "miaoda-tree.json"
    tree = json.loads(tree_path.read_text(encoding="utf-8")) if tree_path.exists() else {}
    wiki_nodes = tree.get("nodes", {})
    wiki_children = tree.get("childMap", {})

    def process(row: dict) -> tuple[str, dict]:
        source = source_path(run, row)
        previous = status.get(row["key"], {})
        base = {"key": row["key"], "product": row["product"], "language": row["language"], "source": row["source"]}
        try:
            raw = source.read_bytes()
            extra = run / "snapshots" / "wiki-pages" / f"{stable_id(row['id'])}.json"
            wiki_data = json.loads(extra.read_text(encoding="utf-8")) if row["source"] == "wiki" and extra.exists() else None
            enriched = dict(row)
            if row["source"] == "wiki":
                enriched["wiki_children"] = [
                    {"title": wiki_nodes[token].get("title") or token,
                     "url": wiki_nodes[token].get("url") or f"https://bytedance.larkoffice.com/wiki/{token}"}
                    for token in wiki_children.get(row["id"], []) if token in wiki_nodes
                ]
            page = parse_page(raw.decode("utf-8", errors="replace"), enriched, wiki_data)
            if row["source"] == "wiki" and parsed_path(run, row).exists():
                old = json.loads(parsed_path(run, row).read_text(encoding="utf-8"))

                def resources(value):
                    if isinstance(value, dict):
                        if value.get("type") in ("image", "attachment") and value.get("token") and value.get("url"):
                            yield value["token"], value["url"]
                        for child in value.values():
                            yield from resources(child)
                    elif isinstance(value, list):
                        for child in value:
                            yield from resources(child)

                saved_urls = dict(resources(old["variants"]))

                def restore(value):
                    if isinstance(value, dict):
                        if value.get("type") in ("image", "attachment") and value.get("token") in saved_urls:
                            value["url"] = saved_urls[value["token"]]
                        for child in value.values():
                            restore(child)
                    elif isinstance(value, list):
                        for child in value:
                            restore(child)

                restore(page["variants"])
            page["fetched_at"] = previous.get("fetched_at") or now()
            page["raw_hash"] = sha256(raw)
            write_json(parsed_path(run, row), page)
            return row["key"], {**previous, **base, "state": "parsed", "bytes": len(raw), "variants": len(page["variants"])}
        except Exception as error:
            parsed_path(run, row).unlink(missing_ok=True)
            return row["key"], {**previous, **base, "state": "failed", "error": str(error)[:800]}

    with ThreadPoolExecutor(max_workers=workers) as pool:
        futures = [pool.submit(process, row) for row in available]
        for index, future in enumerate(as_completed(futures), 1):
            key, result = future.result()
            status[key] = result
            if index % 100 == 0 or index == len(futures):
                save_status(run, status)
                print(f"Reparsed {index}/{len(futures)}", flush=True)


def run_expand(run: Path) -> int:
    inventory_path = run / "inventory" / "discovered.jsonl"
    rows = read_jsonl(inventory_path)
    known = {(row["language"], row["id"]) for row in rows if row["source"] == "helpcenter"}
    candidates: dict[tuple[str, str], dict] = {}
    pattern = re.compile(r"https?://www\.feishu\.cn/hc/(zh-CN|en-US)/articles/(\d+)[^\s\)\]<>\"']*")
    for row in rows:
        page_path = parsed_path(run, row)
        if not page_path.exists():
            continue
        page = json.loads(page_path.read_text(encoding="utf-8"))
        for match in pattern.finditer(json.dumps(page["variants"], ensure_ascii=False)):
            language, article_id = match.group(1, 2)
            key = (language, article_id)
            if key in known:
                continue
            parsed = urlsplit(match.group(0))
            url = urlunsplit((parsed.scheme, parsed.netloc, parsed.path, "", ""))
            candidate = candidates.setdefault(key, {"urls": Counter(), "referrers": set(), "products": set()})
            candidate["urls"][url] += 1
            candidate["referrers"].add(row["key"])
            candidate["products"].add(row["product"])
    additions = []
    for (language, article_id), candidate in sorted(candidates.items()):
        url = candidate["urls"].most_common(1)[0][0]
        title = unquote(url.rsplit("/", 1)[-1].split("-", 1)[-1]) or article_id
        products = candidate["products"] - {"unclassified", "updates", "best-practices", "events", "resources"}
        product = next(iter(products)) if len(products) == 1 else "unclassified"
        additions.append({"key": f"helpcenter:{language}:{article_id}", "source": "helpcenter",
                          "language": language, "id": article_id, "content_id": None,
                          "title": title, "url": url, "category_id": None, "category_name": None,
                          "product": product, "discovered_by": ["body_link"],
                          "linked_from": sorted(candidate["referrers"])})
    if additions:
        write_jsonl(inventory_path, rows + additions)
    write_json(run / "reports" / "body-link-expansion.json", {"known": len(rows), "added": len(additions),
               "ambiguous_product": sum(row["product"] == "unclassified" for row in additions)})
    print(f"Expanded {len(additions)} body-linked pages; inventory={len(rows) + len(additions)}", flush=True)
    return len(additions)


def run_freeze(run: Path) -> None:
    inventory = run / "inventory" / "discovered.jsonl"
    rows = read_jsonl(inventory)
    keys = [row["key"] for row in rows]
    if len(keys) != len(set(keys)):
        raise ValueError("Inventory contains duplicate page keys")
    lock = run / "inventory" / "inventory.lock.jsonl"
    if lock.exists() and lock.read_bytes() != inventory.read_bytes():
        raise ValueError("Existing inventory lock differs; create a new run or versioned lock")
    if not lock.exists():
        lock.write_bytes(inventory.read_bytes())
    summary = {"pages": len(rows), "sha256": sha256(lock.read_bytes()), "created_at": now(),
               "sources": dict(Counter(row["source"] for row in rows)),
               "languages": dict(Counter(row["language"] for row in rows)),
               "unclassified": sum(row["product"] == "unclassified" for row in rows)}
    write_json(run / "inventory" / "inventory.lock.json", summary)
    print(json.dumps(summary, ensure_ascii=False), flush=True)


def run_export(run: Path, fetcher: Fetcher, workers: int, limit: int | None, source_filter: str | None = None) -> None:
    rows = read_jsonl(run / "inventory" / "discovered.jsonl")
    if source_filter:
        rows = [row for row in rows if row["source"] == source_filter]
    if limit:
        rows = rows[:limit]
    status = read_status(run)
    lock = threading.Lock()
    done = 0

    def process(row: dict) -> tuple[str, dict]:
        previous = {**status.get(row["key"], {"key": row["key"]}), "product": row["product"]}
        path = parsed_path(run, row)
        if not path.exists():
            return row["key"], previous
        page = json.loads(path.read_text(encoding="utf-8"))
        directory = product_dir(run, row)
        md_target = directory / "markdown" / page["language"] / f"{stable_id(page['source'] + '-' + page['id'])}.md"
        pdf_target = directory / "pdf" / page["language"] / f"{stable_id(page['source'] + '-' + page['id'])}.pdf"
        wiki_target = directory / "wiki" / page["language"] / "sources" / md_target.name
        if (all(target.exists() for target in (md_target, pdf_target, wiki_target))
                and previous.get("state") == "exported"
                and "视频本地文件" not in md_target.read_text(encoding="utf-8")
                and page["source"] != "wiki"):
            return row["key"], previous
        try:
            mapping, asset_errors = collect_assets(page, fetcher, directory)
            markdown = render_markdown(page, directory, mapping)
            pdf = render_pdf(page, directory, mapping)
            wiki = render_source_wiki(page, directory, markdown)
            issues = list(asset_errors)
            def check(block):
                if block["type"] in ("table_ref", "unknown_insert", "unsupported_wiki_block"):
                    issues.append(block["type"] + ": needs structured export")
                elif (block["type"] == "attachment"
                      and not (block.get("mime_type") or "").startswith("video/")
                      and block.get("url") not in mapping):
                    issues.append("attachment: media not archived")
                elif block["type"] == "wiki_catalog":
                    issues.append("wiki_catalog: verify directory against product index")
                elif block["type"] == "table":
                    for row_cells in block["rows"]:
                        for cell in row_cells:
                            for child in cell:
                                check(child)
                elif block["type"] == "callout":
                    for child in block.get("children", []):
                        check(child)

            for variant in page["variants"]:
                for block in variant["blocks"]:
                    check(block)
                for faq in variant.get("faqs", []):
                    for block in faq["answer"]:
                        check(block)
            result = {**previous, "state": "exported" if not issues else "needs_review", "assets": len(mapping), "issues": issues,
                      "markdown": str(markdown.relative_to(run)), "pdf": str(pdf.relative_to(run)), "wiki": str(wiki.relative_to(run))}
            return row["key"], result
        except Exception as error:
            return row["key"], {**previous, "state": "failed", "error": str(error)[:800]}

    with ThreadPoolExecutor(max_workers=workers) as pool:
        pending = [row for row in rows if parsed_path(run, row).exists()]
        futures = {pool.submit(process, row): row for row in pending}
        print(f"Export pending {len(pending)} of {len(rows)}", flush=True)
        for future in as_completed(futures):
            key, result = future.result()
            with lock:
                status[key] = result
                done += 1
                if done % 25 == 0 or done == len(pending):
                    save_status(run, status)
                    print(f"Exported {done}/{len(pending)}", flush=True)
    save_status(run, status)


def run_verify(run: Path) -> bool:
    inventory = read_jsonl(run / "inventory" / "discovered.jsonl")
    status = read_status(run)
    global_issues = []
    lock = run / "inventory" / "inventory.lock.jsonl"
    lock_meta = run / "inventory" / "inventory.lock.json"
    if not lock.is_file() or not lock_meta.is_file():
        global_issues.append("inventory_not_frozen")
    elif sha256(lock.read_bytes()) != json.loads(lock_meta.read_text(encoding="utf-8")).get("sha256"):
        global_issues.append("inventory_lock_hash_mismatch")
    elif lock.read_bytes() != (run / "inventory" / "discovered.jsonl").read_bytes():
        global_issues.append("inventory_changed_after_freeze")
    media_report = run / "reports" / "media.json"
    if not media_report.is_file():
        global_issues.append("media_report_missing")
    else:
        media = json.loads(media_report.read_text(encoding="utf-8"))
        if media.get("policy") == "excluded_by_user":
            if any(file["state"] != "excluded_by_user" or file.get("file") for file in media["files"]):
                global_issues.append("media_exclusion_incomplete")
        elif media["finished"] != media["total"] or any(file["state"] != "archived" or not (run / file.get("file", "")).is_file() for file in media["files"]):
            global_issues.append("media_archive_incomplete")
    wiki_report = run / "delivery" / "reports" / "wiki-build.json"
    if not wiki_report.is_file():
        global_issues.append("wiki_build_missing")
    else:
        wiki_build = json.loads(wiki_report.read_text(encoding="utf-8"))
        for group in wiki_build["products"]:
            wiki_dir = run / "delivery" / "products" / group["product"] / "wiki" / group["language"]
            if not all((wiki_dir / name).is_file() for name in ("index.md", "SCHEMA.md", "log.md", "coverage.json")):
                global_issues.append(f"wiki_files_missing:{group['product']}:{group['language']}")
            elif json.loads((wiki_dir / "coverage.json").read_text(encoding="utf-8")).get("source_pages") != group["sources"]:
                global_issues.append(f"wiki_coverage_mismatch:{group['product']}:{group['language']}")
    counts = Counter(status.get(row["key"], {}).get("state", "pending") for row in inventory)
    by_product = defaultdict(Counter)
    issues = []
    for row in inventory:
        record = status.get(row["key"], {})
        by_product[row["product"]][record.get("state", "pending")] += 1
        file_issues = []
        if record.get("state") == "exported":
            for field in ("markdown", "pdf", "wiki"):
                relative = record.get(field)
                if not relative or not (run / relative).is_file():
                    file_issues.append(f"missing_{field}")
            md = run / record["markdown"] if record.get("markdown") else None
            if md and md.is_file():
                content = md.read_text(encoding="utf-8")
                if "source_url:" not in content or "[官方原文](https://" not in content:
                    file_issues.append("missing_source_url")
                for image_link in re.findall(r"!\[[^]]*\]\(([^)]+)\)", content):
                    if image_link.startswith("../") and not (md.parent / image_link).resolve().is_file():
                        file_issues.append("missing_local_asset")
                        break
            pdf = run / record["pdf"] if record.get("pdf") else None
            if pdf and pdf.is_file():
                try:
                    reader = PdfReader(pdf)
                    if not reader.pages or sum(len(page.extract_text() or "") for page in reader.pages) < 20:
                        file_issues.append("pdf_text_missing")
                except Exception as error:
                    file_issues.append(f"pdf_unreadable: {error}")
        if row["product"] == "unclassified" or record.get("state") != "exported" or file_issues:
            issues.append({"key": row["key"], "title": row["title"], "product": row["product"],
                           "state": record.get("state", "pending"), "error": record.get("error"),
                           "issues": record.get("issues", []) + file_issues})
    delivery = run / "delivery"
    build_indexes(run, status)
    write_jsonl(delivery / "reports" / "issues.jsonl", issues)
    blocking_gaps = ["跨来源的 LLM Wiki 知识综合与逐事实引用尚未完成。"]
    passed = bool(inventory) and not issues and not global_issues and not blocking_gaps
    report = {
        "passed": passed, "checked_at": now(), "discovered": len(inventory), "states": dict(counts),
        "products": {product: dict(counter) for product, counter in sorted(by_product.items())},
        "unresolved": len(issues), "global_issues": global_issues,
        "blocking_gaps": blocking_gaps, "known_limitations": [
            "External project and wiki discovery may have inaccessible nodes or unenumerated page variants.",
            "Cross-source wiki synthesis requires further review; videos are excluded by user request.",
        ],
    }
    write_json(delivery / "reports" / "acceptance.json", report)
    lines = ["# 飞书帮助内容导出覆盖报告", "", f"验收通过：{'是' if passed else '否'}", "", f"发现页面：{len(inventory)}", f"未解决项：{len(issues)}", "", "| 产品 | " + " | ".join(sorted(set(counts) | {"total"})) + " |", "| --- | " + " | ".join("---" for _ in sorted(set(counts) | {"total"})) + " |"]
    columns = sorted(set(counts) | {"total"})
    for product, counter in sorted(by_product.items()):
        lines.append("| " + product + " | " + " | ".join(str(sum(counter.values()) if col == "total" else counter.get(col, 0)) for col in columns) + " |")
    lines.extend(["", "详细未解决项见 `issues.jsonl`。当前报告不把失败或需复核页面计入成功。", ""])
    lines.extend("- " + gap for gap in blocking_gaps)
    lines.extend("- " + gap for gap in global_issues)
    (delivery / "reports" / "coverage.md").write_text("\n".join(lines), encoding="utf-8")
    print(json.dumps(report, ensure_ascii=False), flush=True)
    return passed


def main() -> None:
    parser = argparse.ArgumentParser(prog="feishu-export")
    parser.add_argument("command", choices=("discover", "fetch", "reparse", "expand", "classify", "freeze", "media", "omit-media", "export", "wiki", "index", "verify", "all"))
    parser.add_argument("--run", type=Path, default=PACKAGE_ROOT / "exports" / "full-run")
    parser.add_argument("--workers", type=int, default=4)
    parser.add_argument("--interval", type=float, default=0.2)
    parser.add_argument("--limit", type=int)
    parser.add_argument("--source", choices=("helpcenter", "project", "wiki"))
    parser.add_argument("--id", action="append", dest="ids")
    args = parser.parse_args()
    run = args.run.resolve()
    fetcher = Fetcher(interval=args.interval)
    if args.command in ("discover", "all"):
        run_discover(run, fetcher)
    if args.command in ("fetch", "all"):
        run_fetch(run, fetcher, args.workers, args.limit)
    if args.command == "reparse":
        run_reparse(run, args.workers, args.source, set(args.ids) if args.ids else None)
    if args.command == "expand":
        run_expand(run)
    if args.command == "classify":
        classify_inventory(run)
    if args.command == "freeze":
        run_freeze(run)
    if args.command == "media":
        archive_media(run, min(args.workers, 3))
    if args.command == "omit-media":
        omit_media(run)
    if args.command in ("export", "all"):
        run_export(run, fetcher, args.workers, args.limit, args.source)
    if args.command == "index":
        build_indexes(run, read_status(run))
    if args.command == "wiki":
        compile_wiki(run, read_status(run))
    if args.command in ("verify", "all"):
        if not run_verify(run):
            raise SystemExit(2)


if __name__ == "__main__":
    main()
