from __future__ import annotations

import json
import shutil
import time
from concurrent.futures import ThreadPoolExecutor, as_completed
from pathlib import Path

from .common import read_jsonl, write_json
from .fetch import Fetcher
from .render import _asset_name, iter_blocks


def archive_media(run: Path, workers: int = 3) -> None:
    jobs = {}

    def visit(block):
        yield block
        if block.get("type") == "table":
            for row in block["rows"]:
                for cell in row:
                    for child in cell:
                        yield from visit(child)
        elif block.get("type") == "callout":
            for child in block.get("children", []):
                yield from visit(child)

    for row in read_jsonl(run / "inventory/discovered.jsonl"):
        path = run / "parsed" / row["source"] / row["language"] / f"{row['id']}.json"
        if not path.exists():
            continue
        page = json.loads(path.read_text(encoding="utf-8"))
        for outer in iter_blocks(page):
            for block in visit(outer):
                if block.get("type") != "video" or not (block.get("url") or "").startswith("https://"):
                    continue
                url = block["url"]
                product = row["product"]
                job = jobs.setdefault((product, url), {"url": url, "product": product, "pages": []})
                job["pages"].append(row["key"])
    fetcher = Fetcher(interval=0.3)

    def download(job):
        target = run / "delivery/products" / job["product"] / "assets" / _asset_name(job["url"])
        if target.exists() and target.stat().st_size > 1000:
            return {**job, "state": "archived", "bytes": target.stat().st_size, "file": str(target.relative_to(run))}
        error = None
        for attempt in range(3):
            try:
                response = fetcher._session().get(job["url"], timeout=(15, 60), stream=True)
                response.raise_for_status()
                content_type = response.headers.get("Content-Type", "")
                if not any(item in content_type for item in ("video", "octet-stream", "audio")):
                    raise ValueError(f"Unexpected media content type: {content_type}")
                expected = int(response.headers.get("Content-Length") or 0)
                if shutil.disk_usage(run).free < max(expected * 2, 4 * 1024**3):
                    raise ValueError("Insufficient free disk space; retain at least 4 GiB")
                target.parent.mkdir(parents=True, exist_ok=True)
                temporary = target.with_suffix(".download")
                size = 0
                with temporary.open("wb") as output:
                    for chunk in response.iter_content(1024 * 1024):
                        if chunk:
                            output.write(chunk)
                            size += len(chunk)
                response.close()
                if expected and expected != size:
                    raise ValueError(f"Incomplete media: {size}/{expected}")
                temporary.replace(target)
                return {**job, "state": "archived", "bytes": size, "file": str(target.relative_to(run))}
            except Exception as exc:
                error = str(exc)
                if "Insufficient" in error or "404" in error or "403" in error:
                    break
                time.sleep(2 ** attempt)
        return {**job, "state": "failed", "error": error}

    results = []
    print(f"Media files pending/check={len(jobs)}", flush=True)
    with ThreadPoolExecutor(max_workers=workers) as pool:
        futures = [pool.submit(download, job) for job in jobs.values()]
        for index, future in enumerate(as_completed(futures), 1):
            results.append(future.result())
            write_json(run / "reports/media.json", {"total": len(jobs), "finished": len(results), "files": results})
            if index % 10 == 0 or index == len(futures):
                print(f"Media {index}/{len(futures)}; bytes={sum(item.get('bytes', 0) for item in results)}; failed={sum(item['state'] == 'failed' for item in results)}", flush=True)


def omit_media(run: Path) -> None:
    report_path = run / "reports/media.json"
    report = json.loads(report_path.read_text(encoding="utf-8"))
    root = (run / "delivery/products").resolve()
    removed = 0
    for item in report["files"]:
        relative = item.get("file")
        if relative:
            target = (run / relative).resolve()
            if not target.is_relative_to(root):
                raise ValueError(f"Media path is outside delivery products: {relative}")
            if target.is_file():
                target.unlink()
                removed += 1
        item.pop("file", None)
        item.pop("bytes", None)
        item.pop("error", None)
        item["state"] = "excluded_by_user"
    attachments = set()

    def visit(value):
        if isinstance(value, dict):
            if (value.get("type") == "attachment"
                    and (value.get("mime_type") or "").startswith("video/")
                    and value.get("url")):
                yield value["url"]
            for child in value.values():
                yield from visit(child)
        elif isinstance(value, list):
            for child in value:
                yield from visit(child)

    for source in (run / "parsed/wiki").rglob("*.json"):
        page = json.loads(source.read_text(encoding="utf-8"))
        for url in visit(page["variants"]):
            attachments.add((page["product"], url))
    removed_attachments = 0
    for product, url in attachments:
        target = (root / product / "assets" / _asset_name(url)).resolve()
        if not target.is_relative_to(root):
            raise ValueError(f"Attachment path is outside delivery products: {target}")
        if target.is_file():
            target.unlink()
            removed_attachments += 1
    report["policy"] = "excluded_by_user"
    report["finished"] = report["total"]
    report["video_attachments"] = {"identified": len(attachments), "removed": removed_attachments}
    write_json(report_path, report)
    print(f"Excluded {len(report['files'])} media entries; removed {removed} videos and {removed_attachments} video attachments", flush=True)
