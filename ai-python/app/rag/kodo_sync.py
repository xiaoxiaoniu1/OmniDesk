"""Local knowledge cache manager + optional Qiniu Kodo synchronization."""
from __future__ import annotations

import asyncio
import base64
from dataclasses import dataclass
from datetime import datetime, timezone
import hashlib
import json
import logging
from pathlib import Path
from typing import Any
from urllib.parse import quote
import uuid

import httpx

from app.config import AppConfig
from app.rag.chunker import (
    ParsedMarkdownDocument,
    parse_markdown_document,
    render_markdown_with_frontmatter,
    sha256_hex,
)

logger = logging.getLogger("omnidesk.rag.kodo_sync")


@dataclass(slots=True)
class KnowledgeDocSummary:
    """Summary item backing `KnowledgeDocumentSummary` protobuf message."""

    key: str
    doc_id: str
    title: str
    product: str
    size: int
    updated_at: str
    etag: str


class KnowledgeETagMismatchError(Exception):
    """Raised when optimistic concurrency ETag check fails during knowledge document save."""


_QINIU_BLOCK_SIZE = 4 * 1024 * 1024


def compute_qiniu_etag(raw_bytes: bytes) -> str:
    """Compute Qiniu Kodo compatible ETag (0x16 + SHA-1 for <=4MiB; 0x96 + block SHA-1 tree for >4MiB)."""
    if len(raw_bytes) <= _QINIU_BLOCK_SIZE:
        digest = b"\x16" + hashlib.sha1(raw_bytes).digest()
    else:
        block_digests = [
            hashlib.sha1(raw_bytes[offset : offset + _QINIU_BLOCK_SIZE]).digest()
            for offset in range(0, len(raw_bytes), _QINIU_BLOCK_SIZE)
        ]
        digest = b"\x96" + hashlib.sha1(b"".join(block_digests)).digest()
    return base64.urlsafe_b64encode(digest).decode("ascii")


@dataclass(slots=True)
class KnowledgeDocDetail:
    """Full document detail backing `KnowledgeDocumentDetail` protobuf message."""

    key: str
    doc_id: str
    title: str
    product: str
    source_url: str
    content: str
    size: int
    updated_at: str
    etag: str = ""


def _iso_utc(ts: float) -> str:
    return datetime.fromtimestamp(ts, tz=timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ")


def _validate_relative_key(key: str) -> str:
    cleaned = (key or "").strip().lstrip("/")
    if (
        not cleaned
        or "\\" in cleaned
        or "?" in cleaned
        or "#" in cleaned
        or any(ord(c) < 32 for c in cleaned)
    ):
        raise ValueError(f"Invalid knowledge document key: {key!r}")
    parts = cleaned.split("/")
    if any(not p or p in (".", "..") for p in parts):
        raise ValueError(f"Unsafe path segments in knowledge document key: {key!r}")
    if not cleaned.endswith(".md"):
        cleaned = f"{cleaned}.md"
    return cleaned


class KodoSyncManager:
    """Manages local Markdown files in `KNOWLEDGE_SOURCE_DIR` with optional Qiniu Kodo sync."""

    def __init__(self, config: AppConfig) -> None:
        self.config = config
        self.root_dir = Path(config.knowledge_source_dir).resolve()
        self.object_prefix = config.knowledge_object_prefix.strip()
        if self.object_prefix and not self.object_prefix.endswith("/"):
            self.object_prefix += "/"

    @property
    def kodo_configured(self) -> bool:
        return bool(
            self.config.qiniu_kodo_enabled
            and self.config.qiniu_kodo_access_key
            and self.config.qiniu_kodo_secret_key
            and self.config.qiniu_kodo_bucket
        )

    def _ensure_root(self) -> Path:
        self.root_dir.mkdir(parents=True, exist_ok=True)
        return self.root_dir.resolve()

    def _safe_resolve_under_root(self, rel_path: str | Path) -> Path:
        root = self._ensure_root()
        candidate = (root / rel_path).resolve()
        if not candidate.is_relative_to(root):
            raise ValueError(f"Document path escapes knowledge source directory: {rel_path}")
        return candidate

    def _read_snapshot_manifest(self) -> tuple[Path | None, dict[str, dict[str, Any]]]:
        """Read `current.json` snapshot manifest if present in the local knowledge cache root."""
        root = self._ensure_root()
        pointer = root / "current.json"
        if not pointer.is_file():
            return None, {}
        try:
            data = json.loads(pointer.read_text(encoding="utf-8"))
            if not isinstance(data, dict):
                return None, {}
            run_name = str(data.get("directory") or "").strip()
            if not run_name:
                return None, {}
            snapshot_dir = (root / run_name).resolve()
            if not snapshot_dir.is_relative_to(root) or not snapshot_dir.is_dir():
                return None, {}
            docs = data.get("documents")
            if not isinstance(docs, list):
                manifest_file = snapshot_dir / "manifest.json"
                if manifest_file.is_file():
                    m_data = json.loads(manifest_file.read_text(encoding="utf-8"))
                    docs = m_data.get("documents") if isinstance(m_data, dict) else []
            entries: dict[str, dict[str, Any]] = {}
            if isinstance(docs, list):
                for row in docs:
                    if isinstance(row, dict) and row.get("key") and row.get("path"):
                        entries[str(row["key"])] = dict(row)
            return snapshot_dir, entries
        except Exception as exc:
            logger.warning("Failed to parse current.json manifest errorType=%s", type(exc).__name__)
            return None, {}

    def _discover_local_files(self) -> dict[str, tuple[Path, str]]:
        """Return ordered mapping `key -> (file_path, etag)` combining snapshot manifest and direct `.md` files."""
        root = self._ensure_root()
        snapshot_dir, manifest_map = self._read_snapshot_manifest()
        discovered: dict[str, tuple[Path, str]] = {}
        claimed_paths: set[Path] = set()

        if snapshot_dir is not None:
            for key, row in manifest_map.items():
                rel = str(row.get("path") or "")
                if not rel:
                    continue
                file_path = (snapshot_dir / rel).resolve()
                if file_path.is_relative_to(root) and file_path.is_file():
                    etag = str(row.get("etag") or row.get("file_sha256") or "")
                    discovered[key] = (file_path, etag)
                    claimed_paths.add(file_path)

        # Also scan direct `.md` files stored inside root_dir (excluding internal run-*/blobs/.history dirs)
        for md_file in sorted(root.rglob("*.md")):
            resolved = md_file.resolve()
            if resolved in claimed_paths or not resolved.is_relative_to(root):
                continue
            rel_parts = resolved.relative_to(root).parts
            if not rel_parts:
                continue
            top = rel_parts[0]
            if top == "blobs" or top.startswith(".") or (top.startswith("run-") and len(top) == 36):
                continue
            rel_key = "/".join(rel_parts)
            if rel_key not in discovered:
                discovered[rel_key] = (resolved, "")

        return dict(sorted(discovered.items(), key=lambda item: item[0]))

    def _resolve_existing_file(self, key: str) -> tuple[str, Path, str]:
        norm_key = _validate_relative_key(key)
        catalog = self._discover_local_files()
        if norm_key in catalog:
            path, etag = catalog[norm_key]
            return norm_key, path, etag
        # Also allow looking up with or without object_prefix
        if self.object_prefix and not norm_key.startswith(self.object_prefix):
            prefixed = self.object_prefix + norm_key
            if prefixed in catalog:
                path, etag = catalog[prefixed]
                return prefixed, path, etag
        direct_path = self._safe_resolve_under_root(norm_key)
        if direct_path.is_file():
            return norm_key, direct_path, ""
        raise FileNotFoundError(f"Knowledge document not found: {norm_key}")

    def list_documents(
        self,
        *,
        marker: str = "",
        limit: int = 20,
        prefix: str = "",
    ) -> tuple[list[KnowledgeDocSummary], str, bool]:
        """List local knowledge documents with cursor/offset pagination and prefix/keyword filtering."""
        eff_limit = max(1, min(200, int(limit or 20)))
        catalog = self._discover_local_files()
        filter_str = (prefix or "").strip().lower()
        terms = [t for t in filter_str.split() if t]

        summaries: list[KnowledgeDocSummary] = []
        for key, (file_path, etag) in catalog.items():
            try:
                raw_bytes = file_path.read_bytes()
                raw = raw_bytes.decode("utf-8")
                stat = file_path.stat()
                parsed = parse_markdown_document(raw, key=key, strict_hash=False)
                doc_id = parsed.doc_id if parsed else file_path.stem
                title = parsed.title if parsed else file_path.stem
                product = parsed.product if parsed else ""
                eff_etag = etag or compute_qiniu_etag(raw_bytes)
                if terms:
                    haystack = f"{key} {doc_id} {title} {product}".lower()
                    if not all(term in haystack for term in terms):
                        continue
                summaries.append(
                    KnowledgeDocSummary(
                        key=key,
                        doc_id=doc_id,
                        title=title,
                        product=product,
                        size=stat.st_size,
                        updated_at=_iso_utc(stat.st_mtime),
                        etag=eff_etag,
                    )
                )
            except Exception as exc:
                logger.warning("Skipping unreadable markdown file path=%s errorType=%s", file_path.name, type(exc).__name__)

        start_idx = 0
        clean_marker = (marker or "").strip()
        if clean_marker:
            if clean_marker.startswith("offset:"):
                try:
                    start_idx = max(0, int(clean_marker.split(":", 1)[1]))
                except ValueError:
                    start_idx = 0
            else:
                for idx, item in enumerate(summaries):
                    if item.key > clean_marker:
                        start_idx = idx
                        break
                else:
                    start_idx = len(summaries)

        page = summaries[start_idx : start_idx + eff_limit]
        has_more = (start_idx + eff_limit) < len(summaries)
        next_marker = page[-1].key if (has_more and page) else ""
        return page, next_marker, has_more

    def get_document(self, key: str) -> KnowledgeDocDetail:
        """Read a single knowledge document's metadata, body, and canonical ETag."""
        resolved_key, file_path, manifest_etag = self._resolve_existing_file(key)
        raw_bytes = file_path.read_bytes()
        raw = raw_bytes.decode("utf-8")
        stat = file_path.stat()
        parsed = parse_markdown_document(raw, key=resolved_key, strict_hash=False)
        eff_etag = manifest_etag or compute_qiniu_etag(raw_bytes)
        return KnowledgeDocDetail(
            key=resolved_key,
            doc_id=parsed.doc_id if parsed else file_path.stem,
            title=parsed.title if parsed else file_path.stem,
            product=parsed.product if parsed else "",
            source_url=parsed.source_url if parsed else "",
            content=parsed.body if parsed else raw,
            size=stat.st_size,
            updated_at=_iso_utc(stat.st_mtime),
            etag=eff_etag,
        )

    def _history_backup_rel_key(self, norm_key: str, old_etag: str) -> str:
        safe_etag = (old_etag or "prev").replace("/", "_").replace("\\", "_")
        key_hash = sha256_hex(norm_key)
        if self.object_prefix:
            prefix_base = self.object_prefix.rstrip("/")
            return f"{prefix_base}.history/{key_hash}/{safe_etag}.md"
        return f".history/{key_hash}/{safe_etag}.md"

    def _archive_local_history(self, norm_key: str, old_etag: str, old_bytes: bytes) -> Path:
        root = self._ensure_root()
        safe_etag = (old_etag or "prev").replace("/", "_").replace("\\", "_")
        backup_path = (root / ".history" / sha256_hex(norm_key) / f"{safe_etag}.md").resolve()
        if not backup_path.is_relative_to(root):
            raise ValueError("Unsafe history backup path")
        backup_path.parent.mkdir(parents=True, exist_ok=True)
        if not backup_path.exists():
            backup_path.write_bytes(old_bytes)
        return backup_path

    async def save_document(
        self,
        *,
        key: str,
        content: str,
        title: str = "",
        product: str = "",
        expected_etag: str = "",
    ) -> KnowledgeDocDetail:
        """Save or update a Markdown document with optional ETag CAS check and `.history/` backup."""
        norm_key = _validate_relative_key(key)
        if not content or not content.strip():
            raise ValueError("Document content must not be empty")
        if len(content.encode("utf-8")) > 2 * 1024 * 1024:
            raise ValueError("Document content exceeds 2 MiB limit")

        existing_bytes: bytes | None = None
        existing_raw: str | None = None
        current_etag = ""
        target_path: Path
        snapshot_dir, manifest_map = self._read_snapshot_manifest()
        if snapshot_dir is not None and norm_key in manifest_map:
            rel = str(manifest_map[norm_key]["path"])
            target_path = (snapshot_dir / rel).resolve()
            if not target_path.is_relative_to(self._ensure_root()):
                raise ValueError("Unsafe manifest path")
            if target_path.is_file():
                existing_bytes = target_path.read_bytes()
                existing_raw = existing_bytes.decode("utf-8")
                current_etag = str(manifest_map[norm_key].get("etag") or "") or compute_qiniu_etag(existing_bytes)
        else:
            target_path = self._safe_resolve_under_root(norm_key)
            if target_path.is_file():
                existing_bytes = target_path.read_bytes()
                existing_raw = existing_bytes.decode("utf-8")
                current_etag = compute_qiniu_etag(existing_bytes)

        clean_expected = (expected_etag or "").strip()
        if clean_expected:
            if existing_bytes is None or current_etag != clean_expected:
                raise KnowledgeETagMismatchError("文档已被其他人更新，请刷新加载最新版本后再保存")
            if self.kodo_configured:
                remote_etag = await asyncio.to_thread(self._stat_kodo_etag_sync, norm_key)
                if remote_etag and remote_etag != clean_expected:
                    raise KnowledgeETagMismatchError("云端文档版本已变更，请刷新加载最新版本后再保存")

        rendered = render_markdown_with_frontmatter(
            content,
            existing_raw=existing_raw,
            key=norm_key,
            title=title,
            product=product,
        )
        parsed = parse_markdown_document(rendered, key=norm_key, strict_hash=True)
        if parsed is None:
            raise ValueError("Saved document failed zh-CN ready validation")

        # 覆盖旧文档前，自动将上一版完整 Markdown 备份至 .history/<sha256(key)>/<old_etag>.md
        if existing_bytes is not None:
            backup_file = self._archive_local_history(norm_key, current_etag, existing_bytes)
            if self.kodo_configured:
                backup_remote_key = self._history_backup_rel_key(norm_key, current_etag)
                await asyncio.to_thread(self._upload_to_kodo_sync, backup_file, backup_remote_key)

        rendered_bytes = rendered.encode("utf-8")
        new_etag = compute_qiniu_etag(rendered_bytes)

        target_path.parent.mkdir(parents=True, exist_ok=True)
        tmp_path = target_path.parent / f".tmp-{uuid.uuid4().hex}.md"
        try:
            tmp_path.write_bytes(rendered_bytes)
            tmp_path.replace(target_path)
        finally:
            if tmp_path.exists():
                tmp_path.unlink(missing_ok=True)

        # Update snapshot manifest hashes & ETag if managed by current.json
        if snapshot_dir is not None and norm_key in manifest_map:
            file_hash = sha256_hex(rendered_bytes)
            manifest_map[norm_key]["etag"] = new_etag
            manifest_map[norm_key]["content_sha256"] = parsed.content_sha256
            manifest_map[norm_key]["file_sha256"] = file_hash
            self._rewrite_snapshot_manifest(snapshot_dir, list(manifest_map.values()))

        if self.kodo_configured:
            await asyncio.to_thread(self._upload_to_kodo_sync, target_path, norm_key)

        stat = target_path.stat()
        return KnowledgeDocDetail(
            key=norm_key,
            doc_id=parsed.doc_id,
            title=parsed.title,
            product=parsed.product,
            source_url=parsed.source_url,
            content=parsed.body,
            size=stat.st_size,
            updated_at=_iso_utc(stat.st_mtime),
            etag=new_etag,
        )

    def _rewrite_snapshot_manifest(self, snapshot_dir: Path, docs: list[dict[str, Any]]) -> None:
        root = self._ensure_root()
        pointer = root / "current.json"
        if not pointer.is_file():
            return
        try:
            payload = json.loads(pointer.read_text(encoding="utf-8"))
            if not isinstance(payload, dict):
                return
            payload["documents"] = docs
            encoded = json.dumps(payload, ensure_ascii=False, indent=2)
            (snapshot_dir / "manifest.json").write_text(encoded, encoding="utf-8")
            tmp_ptr = root / f".current-{uuid.uuid4().hex}.tmp"
            tmp_ptr.write_text(encoded, encoding="utf-8")
            tmp_ptr.replace(pointer)
        except Exception as exc:
            logger.warning("Failed updating current.json after save errorType=%s", type(exc).__name__)

    def iter_indexable_documents(self, single_key: str = "") -> list[ParsedMarkdownDocument]:
        """Load and validate indexable Chinese `ready` Markdown documents from local storage."""
        if single_key and single_key.strip():
            resolved_key, file_path, _ = self._resolve_existing_file(single_key)
            raw = file_path.read_text(encoding="utf-8")
            parsed = parse_markdown_document(raw, key=resolved_key, strict_hash=False)
            return [parsed] if parsed is not None else []

        catalog = self._discover_local_files()
        docs: list[ParsedMarkdownDocument] = []
        seen_doc_ids: set[str] = set()
        for key, (file_path, _) in catalog.items():
            try:
                raw = file_path.read_text(encoding="utf-8")
                parsed = parse_markdown_document(raw, key=key, strict_hash=False)
                if parsed is None or not parsed.body.strip():
                    continue
                if parsed.doc_id in seen_doc_ids:
                    logger.warning("Duplicate doc_id=%s skipped key=%s", parsed.doc_id, key)
                    continue
                seen_doc_ids.add(parsed.doc_id)
                docs.append(parsed)
            except Exception as exc:
                logger.warning("Skipping invalid markdown file key=%s errorType=%s", key, type(exc).__name__)
        return docs

    async def sync_from_kodo(self, single_key: str = "") -> int:
        """Download new or updated Markdown files from Qiniu Kodo when Kodo credentials are enabled."""
        if not self.kodo_configured:
            return 0
        return await asyncio.to_thread(self._sync_from_kodo_sync, single_key)

    def _stat_kodo_etag_sync(self, key: str) -> str:
        import qiniu

        auth = qiniu.Auth(self.config.qiniu_kodo_access_key, self.config.qiniu_kodo_secret_key)
        bucket_mgr = qiniu.BucketManager(auth)
        ret, info = bucket_mgr.stat(self.config.qiniu_kodo_bucket, key)
        if info.status_code == 200 and isinstance(ret, dict):
            return str(ret.get("hash") or "")
        return ""

    def _upload_to_kodo_sync(self, local_file: Path, key: str) -> None:
        import qiniu

        auth = qiniu.Auth(self.config.qiniu_kodo_access_key, self.config.qiniu_kodo_secret_key)
        token = auth.upload_token(self.config.qiniu_kodo_bucket, key, 600)
        ret, info = qiniu.put_file(token, key, str(local_file), mime_type="text/markdown; charset=utf-8")
        if info.status_code != 200 or ret is None:
            raise RuntimeError(f"Qiniu Kodo upload failed status={info.status_code}")
        logger.info("Uploaded knowledge document to Qiniu Kodo key=%s", key)

    def _sync_from_kodo_sync(self, single_key: str = "") -> int:
        import qiniu

        if not self.config.qiniu_kodo_domain:
            logger.warning("Qiniu Kodo domain not configured; skipping remote download sync")
            return 0

        auth = qiniu.Auth(self.config.qiniu_kodo_access_key, self.config.qiniu_kodo_secret_key)
        bucket_mgr = qiniu.BucketManager(auth)
        bucket = self.config.qiniu_kodo_bucket
        domain = self.config.qiniu_kodo_domain.rstrip("/")

        objects: list[tuple[str, str, int]] = []
        if single_key and single_key.strip():
            norm_key = _validate_relative_key(single_key)
            ret, info = bucket_mgr.stat(bucket, norm_key)
            if info.status_code == 200 and ret:
                objects.append((norm_key, str(ret.get("hash") or ""), int(ret.get("fsize") or 0)))
        else:
            marker: str | None = None
            prefix = self.object_prefix or None
            while True:
                ret, eof, info = bucket_mgr.list(bucket, prefix=prefix, marker=marker, limit=500)
                if info.status_code != 200 or not isinstance(ret, dict):
                    logger.warning("Qiniu Kodo list failed status=%s", getattr(info, "status_code", -1))
                    break
                for item in ret.get("items") or []:
                    k = str(item.get("key") or "")
                    if k.endswith(".md") and "/zh-CN/" in k:
                        objects.append((k, str(item.get("hash") or ""), int(item.get("fsize") or 0)))
                marker = ret.get("marker")
                if eof or not marker:
                    break

        downloaded = 0
        with httpx.Client(timeout=30.0) as client:
            for obj_key, remote_etag, remote_size in objects:
                try:
                    dest = self._safe_resolve_under_root(obj_key)
                    if dest.is_file() and remote_size > 0 and dest.stat().st_size == remote_size:
                        if not remote_etag or qiniu.etag(str(dest)) == remote_etag:
                            continue
                    encoded_key = "/".join(quote(seg, safe="") for seg in obj_key.split("/"))
                    private_url = auth.private_download_url(f"{domain}/{encoded_key}", expires=180)
                    resp = client.get(private_url)
                    if resp.status_code != 200:
                        logger.warning("Qiniu Kodo download failed key=%s status=%d", obj_key, resp.status_code)
                        continue
                    dest.parent.mkdir(parents=True, exist_ok=True)
                    tmp = dest.parent / f".kodo-{uuid.uuid4().hex}.part"
                    tmp.write_bytes(resp.content)
                    tmp.replace(dest)
                    downloaded += 1
                except Exception as exc:
                    logger.warning("Qiniu Kodo sync item failed key=%s errorType=%s", obj_key, type(exc).__name__)
        logger.info("Qiniu Kodo sync completed downloaded=%d totalCandidates=%d", downloaded, len(objects))
        return downloaded
