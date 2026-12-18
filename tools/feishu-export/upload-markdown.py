"""批量上传清洗后的 Markdown；默认离线预览，不上传资源或修改原文。"""

from __future__ import annotations

import argparse
from collections import Counter
import hashlib
import json
from pathlib import Path, PurePosixPath
import re
import sys
import time

import yaml


ROOT = Path(__file__).resolve().parents[2]
FRONTMATTER = re.compile(r"\A---\r?\n(.*?)\r?\n---\r?\n", re.S)
SAFE_LOADER = getattr(yaml, "CSafeLoader", yaml.SafeLoader)
INVALID_FILENAME = re.compile(r'[<>:"/\\|?*\x00-\x1f]')


def title_key(metadata: dict, path: Path) -> str:
    """按产品中文名和文章标题命名，保留文档 ID 防止同名文章覆盖。"""
    title = INVALID_FILENAME.sub("_", str(metadata.get("title") or "文章"))
    title = re.sub(r"\s+", "_", title).strip(" ._")[:80] or "文章"
    group = INVALID_FILENAME.sub("_", str(metadata.get("app_display_name") or metadata["app_name"]))
    group = group.strip(" ._") or metadata["app_name"]
    return f"{group}/{metadata['language']}/{title}__{path.stem}.md"


def safe_error(error: Exception, secrets=()) -> str:
    """保留排错信息，但删除凭证和可能带签名的 URL。"""
    detail = str(error)
    for secret in secrets:
        if secret:
            detail = detail.replace(secret, "[redacted]")
    detail = re.sub(r"https?://[^\s\"']+", "[url]", detail)
    return f"{type(error).__name__}: {detail[:500]}"


def plan(source: Path, prefix: str, include_review: bool,
         language: str = "zh-CN", key_style: str = "title") -> tuple[list[dict], Counter]:
    """校验全部正文哈希并选择文档；不遍历 assets，不修改正文或 FrontMatter。"""
    if not source.is_dir():
        raise ValueError(f"文档目录不存在：{source}")
    documents = []
    states = Counter()
    seen = set()
    paths = sorted(source.glob("*/*/*.md" if language == "all" else f"*/{language}/*.md"))
    print(json.dumps({"stage": "validate", "total": len(paths)}, ensure_ascii=False), flush=True)
    keys = set()
    for index, path in enumerate(paths, 1):
        raw = path.read_bytes()
        text = raw.decode("utf-8").replace("\r\n", "\n").replace("\r", "\n")
        match = FRONTMATTER.match(text)
        if not match:
            raise ValueError(f"缺少 FrontMatter：{path}")
        try:
            metadata = yaml.load(match.group(1), Loader=SAFE_LOADER)
        except yaml.YAMLError:
            raise ValueError(f"FrontMatter YAML 无法解析：{path}") from None
        if not isinstance(metadata, dict):
            raise ValueError(f"FrontMatter 格式错误：{path}")
        doc_id = metadata.get("doc_id")
        state = metadata.get("ingest_status")
        if not doc_id or doc_id in seen:
            raise ValueError(f"doc_id 缺失或重复：{path}")
        seen.add(doc_id)
        if state not in {"ready", "needs_review"}:
            raise ValueError(f"未知入库状态：{path}")
        if (metadata.get("app_name"), metadata.get("language")) != (path.parent.parent.name, path.parent.name):
            raise ValueError(f"目录与 FrontMatter 不一致：{path}")
        body = text[match.end():].lstrip("\r\n")
        if hashlib.sha256(body.encode("utf-8")).hexdigest() != metadata.get("content_sha256"):
            raise ValueError(f"正文哈希不一致：{path}")
        if state == "ready" and metadata.get("issues"):
            raise ValueError(f"ready 文档仍含待处理问题：{path}")
        states[state] += 1
        if index % 500 == 0 or index == len(paths):
            print(json.dumps({"stage": "validate", "processed": index, "total": len(paths)}), flush=True)
        if state != "ready" and not include_review:
            continue
        if path.is_symlink() or not path.resolve().is_relative_to(source.resolve()):
            raise ValueError(f"文档路径越过源目录：{path}")
        relative = path.relative_to(source).as_posix()
        object_path = title_key(metadata, path) if key_style == "title" else relative
        key = f"{prefix}/{object_path}"
        if key in keys:
            raise ValueError(f"上传对象 key 重复：{path}")
        keys.add(key)
        documents.append({
            "relative_path": relative,
            "key": key,
            "doc_id": doc_id,
            "title": metadata.get("title"),
            "language": metadata["language"],
            "ingest_status": state,
            "content_sha256": metadata["content_sha256"],
            "file_sha256": hashlib.sha256(raw).hexdigest(),
            "bytes": len(raw),
        })
    if not documents:
        raise ValueError("没有符合条件的 Markdown 文档")
    return documents, states


def upload_one(path: Path, row: dict, config: dict, auth, manager) -> str:
    """用七牛完整文件哈希跳过相同对象，上传后校验响应哈希；失败可重跑。"""
    from qiniu import Region, etag, put_file_v2

    if hashlib.sha256(path.read_bytes()).hexdigest() != row["file_sha256"]:
        raise ValueError("文件在生成清单后发生变化")
    expected = etag(str(path))
    # 显式传入带 HTTPS 上传端点的区域。空 Zone 会关闭 SDK 自动发现却没有上传端点。
    regions = [Region.from_region_id(config["region"], preferred_scheme="https")]
    last_failure = "请求失败"
    for attempt in range(3):
        token = None
        try:
            existing, info = manager.stat(config["bucket"], row["key"])
            if info.status_code == 200:
                if existing.get("hash") == expected and existing.get("fsize") == row["bytes"]:
                    return "unchanged"
            elif info.status_code != 612:
                raise OSError(f"查询 HTTP {info.status_code}")
            token = auth.upload_token(config["bucket"], row["key"], 3600)
            result, info = put_file_v2(token, row["key"], str(path),
                                      mime_type="text/markdown; charset=utf-8", check_crc=True,
                                      regions=regions, bucket_name=config["bucket"])
            if info.status_code != 200 or not result or result.get("hash") != expected:
                raise OSError(f"上传或哈希验证失败，HTTP {info.status_code}")
            return "uploaded"
        except Exception as error:
            last_failure = safe_error(error, (config.get("access-key"), config.get("secret-key"), token))
            if attempt < 2:
                time.sleep(attempt + 1)
    raise OSError(last_failure)


def main() -> int:
    """默认只生成本地清单；指定 --upload 才读取密钥并连接七牛云。"""
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--source", type=Path,
                        default=ROOT / "tools/feishu-export/exports/full-run/delivery/rag-ready")
    parser.add_argument("--prefix", default="knowledge/feishu/v1")
    parser.add_argument("--language", choices=("zh-CN", "en-US", "all"), default="zh-CN",
                        help="默认只上传中文文档；all 包含中英文")
    parser.add_argument("--key-style", choices=("title", "id"), default="title",
                        help="默认按产品中文名和文章标题命名；id 保留原相对路径")
    parser.add_argument("--config", type=Path, default=ROOT / "qiniu-local.yml")
    parser.add_argument("--report", type=Path, default=ROOT / "tools/feishu-export/work/kodo-markdown.jsonl")
    parser.add_argument("--include-review", action="store_true", help="同时归档待复核文档，不改变其入库状态")
    parser.add_argument("--limit", type=int, help="仅选择前 N 篇，可用于小批联调")
    parser.add_argument("--upload", action="store_true", help="实际上传；同 key 内容改变时更新，相同则跳过")
    args = parser.parse_args()
    prefix = args.prefix.strip("/")
    if not prefix or "\\" in prefix or any(part in {"", ".", ".."} for part in prefix.split("/")):
        parser.error("prefix 必须是非空的对象目录，不能含空段、反斜杠、. 或 ..")
    if args.limit is not None and args.limit < 1:
        parser.error("limit 必须大于 0")
    source = args.source.resolve()
    documents, states = plan(source, PurePosixPath(prefix).as_posix(), args.include_review,
                             args.language, args.key_style)
    if args.limit:
        documents = documents[:args.limit]
    report = args.report.resolve()
    if report.is_relative_to(source) or report == args.config.resolve():
        parser.error("report 不能写入源文档目录或覆盖配置文件")
    print(json.dumps({"mode": "upload" if args.upload else "preview", "language": args.language,
                      "key_style": args.key_style, "source_states": dict(states),
                      "selected": len(documents), "bytes": sum(row["bytes"] for row in documents),
                      "first_key": documents[0]["key"], "report": str(report)}, ensure_ascii=False), flush=True)
    if args.upload:
        from qiniu import Auth, BucketManager, config as qiniu_config

        config = yaml.safe_load(args.config.read_text(encoding="utf-8"))["app"]["knowledge"]["kodo"]
        if config.get("enabled") is not True or not all(config.get(k) for k in ("access-key", "secret-key", "bucket", "region")):
            raise ValueError("配置必须启用 Kodo 并填写 AK、SK、Bucket 和区域")
        if config["region"] not in {"z0", "z1", "z2", "na0", "as0", "cn-east-2"}:
            raise ValueError("配置了不支持的七牛区域")
        qiniu_config.set_default(connection_timeout=10, connection_retries=1)
        auth = Auth(config["access-key"], config["secret-key"])
        manager = BucketManager(auth, preferred_scheme="https")
    report.parent.mkdir(parents=True, exist_ok=True)
    totals = Counter()
    consecutive_failures = 0
    with report.open("w", encoding="utf-8") as stream:
        for index, row in enumerate(documents, 1):
            status = "planned"
            if args.upload:
                try:
                    status = upload_one(source / row["relative_path"], row, config, auth, manager)
                except Exception as error:
                    status = "failed"
                    row["error"] = str(error) if type(error) in {OSError, ValueError} else type(error).__name__
            totals[status] += 1
            consecutive_failures = consecutive_failures + 1 if status == "failed" else 0
            stream.write(json.dumps({**row, "status": status}, ensure_ascii=False) + "\n")
            stream.flush()
            if args.upload and (index <= 3 or index % 100 == 0 or status == "failed"):
                progress = {"processed": index, "total": len(documents), **totals}
                if status == "failed":
                    progress.update(key=row["key"], error=row["error"])
                print(json.dumps(progress, ensure_ascii=False), flush=True)
            if consecutive_failures >= 3:
                print(json.dumps({"aborted": "连续 3 篇失败，停止上传以便排查", "remaining": len(documents) - index}, ensure_ascii=False), flush=True)
                break
    print(json.dumps(dict(totals)), flush=True)
    return 1 if totals["failed"] else 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except KeyboardInterrupt:
        print("已手动中断；可以重跑相同命令，相同内容会跳过。", file=sys.stderr)
        sys.exit(130)
    except Exception as error:
        # 配置解析等异常只展示类型，避免 YAML 错误上下文泄露密钥。
        detail = str(error) if type(error) is ValueError else type(error).__name__
        print(f"执行失败：{detail}", file=sys.stderr)
        sys.exit(1)
