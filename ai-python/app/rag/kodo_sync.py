"""Local knowledge cache manager + optional Qiniu Kodo synchronization."""
from __future__ import annotations

import asyncio
import base64
import hashlib
import json
import logging
import os
from collections.abc import Iterator
from contextlib import contextmanager
from dataclasses import dataclass
from datetime import UTC, datetime
from pathlib import Path
from tempfile import NamedTemporaryFile
from threading import Lock
from typing import Any, Required, TypedDict
from urllib.parse import quote

import httpx
import qiniu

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
        tree = hashlib.sha1()
        data = memoryview(raw_bytes)
        for offset in range(0, len(data), _QINIU_BLOCK_SIZE):
            tree.update(hashlib.sha1(data[offset:offset + _QINIU_BLOCK_SIZE]).digest())
        digest = b"\x96" + tree.digest()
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
    return datetime.fromtimestamp(ts, tz=UTC).strftime("%Y-%m-%dT%H:%M:%SZ")


def _validate_relative_key(key: str) -> str:
    cleaned = (key or "").strip().lstrip("/")
    if (
        not cleaned
        or "\\" in cleaned
        or "?" in cleaned
        or "#" in cleaned
        or any(ord(c) < 32 for c in cleaned)
    ):
        raise ValueError("Invalid knowledge document key")
    parts = cleaned.split("/")
    if any(not p or p.startswith(".") for p in parts) or parts[0] == "blobs":
        raise ValueError("Unsafe knowledge document path")
    if not cleaned.endswith(".md"):
        cleaned = f"{cleaned}.md"
    return cleaned


class _ManifestEntry(TypedDict, total=False):
    key: Required[str]
    path: Required[str]
    etag: str
    content_sha256: str
    file_sha256: str


@contextmanager
def _stage(target: Path, data: bytes) -> Iterator[Path]:
    """Stage beside the target so replace is atomic and scans never see partial Markdown."""
    target.parent.mkdir(parents=True, exist_ok=True)
    with NamedTemporaryFile(dir=target.parent, prefix=".staged-", delete=False) as temp:
        path = Path(temp.name)
        try:
            temp.write(data)
            temp.close()
            yield path
        finally:
            path.unlink(missing_ok=True)


def _read_json(path: Path) -> dict[str, Any]:
    payload = json.loads(path.read_bytes())
    if not isinstance(payload, dict):
        raise ValueError("Invalid snapshot manifest")
    return payload


def _read_detail(key: str, path: Path) -> KnowledgeDocDetail:
    with path.open("rb") as source:
        data = source.read()
        modified = os.fstat(source.fileno()).st_mtime
    raw = data.decode("utf-8")
    doc = parse_markdown_document(raw, key=key)
    return KnowledgeDocDetail(
        key=key,
        doc_id=doc.doc_id if doc else path.stem,
        title=doc.title if doc else path.stem,
        product=doc.product if doc else "",
        source_url=doc.source_url if doc else "",
        content=doc.body if doc else raw,
        size=len(data), updated_at=_iso_utc(modified), etag=compute_qiniu_etag(data),
    )


class KodoSyncManager:
    """Manages local Markdown files in `KNOWLEDGE_SOURCE_DIR` with optional Qiniu Kodo sync."""

    def __init__(self, config: AppConfig) -> None:
        self.config = config
        # Mutations run in worker threads. Cancellation of the waiter cannot release
        # the writer lock while a synchronous SDK upload is still in progress.
        self._writer = Lock()
        self._write_queue = asyncio.Lock()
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
            raise ValueError("Document path escapes knowledge source directory")
        return candidate

    def _read_snapshot_manifest(self) -> tuple[Path | None, dict[str, _ManifestEntry]]:
        pointer = self._safe_resolve_under_root("current.json")
        if not pointer.is_file():
            return None, {}
        data = _read_json(pointer)
        directory = data.get("directory")
        if not isinstance(directory, str) or not directory:
            raise ValueError("Missing snapshot directory")
        snapshot = self._safe_resolve_under_root(directory)
        docs = data.get("documents")
        if docs is None:
            manifest = self._safe_resolve_under_root(snapshot / "manifest.json")
            docs = _read_json(manifest).get("documents", [])
        if not isinstance(docs, list):
            raise ValueError("Invalid snapshot document list")
        entries: dict[str, _ManifestEntry] = {}
        for row in docs:
            if isinstance(row, dict) and isinstance(row.get("key"), str) and isinstance(row.get("path"), str):
                entries[row["key"]] = row
        return snapshot, entries

    def _discover_local_files(self) -> dict[str, Path]:
        root = self._ensure_root()
        snapshot, manifest = self._read_snapshot_manifest()
        files: dict[str, Path] = {}
        if snapshot is not None:
            for key, row in manifest.items():
                path = self._safe_resolve_under_root(snapshot / row["path"])
                if path.is_file() and ".history" not in path.relative_to(root).parts:
                    files[key] = path
        claimed = set(files.values())
        for directory, dirs, names in os.walk(root):
            parent = Path(directory)
            dirs[:] = [
                name for name in dirs
                if not name.startswith(".") and name != "blobs" and parent / name != snapshot
                and not (name.startswith("run-") and len(name) == 36)
            ]
            for name in names:
                path = parent / name
                if name.endswith(".md") and not name.startswith(".") and not path.is_symlink() and path not in claimed:
                    files.setdefault(path.relative_to(root).as_posix(), path)
        return dict(sorted(files.items()))

    def _target(self, key: str) -> tuple[str, Path]:
        """Resolve aliases consistently for reads, optimistic writes and refresh."""
        key = _validate_relative_key(key)
        snapshot, manifest = self._read_snapshot_manifest()
        candidates = [key]
        if self.object_prefix and not key.startswith(self.object_prefix):
            candidates.append(self.object_prefix + key)
        for candidate in candidates:
            if snapshot is not None and candidate in manifest:
                return candidate, self._safe_resolve_under_root(snapshot / manifest[candidate]["path"])
            path = self._safe_resolve_under_root(candidate)
            if path.is_file():
                return candidate, path
        return key, self._safe_resolve_under_root(key)

    def list_documents(
        self,
        *,
        marker: str = "",
        limit: int = 20,
        prefix: str = "",
    ) -> tuple[list[KnowledgeDocSummary], str, bool]:
        limit = min(200, max(1, limit or 20))
        marker = marker.strip()
        offset = 0
        if marker.startswith("offset:"):
            value = marker.removeprefix("offset:")
            offset = int(value) if value.isdecimal() else 0
            marker = ""
        terms = prefix.casefold().split()
        page: list[KnowledgeDocSummary] = []
        for key, path in self._discover_local_files().items():
            if key <= marker:
                continue
            try:
                doc = _read_detail(key, path)
            except (OSError, ValueError) as exc:
                logger.warning("Unreadable knowledge document", extra={"error_type": type(exc).__name__})
                continue
            searchable = f"{key} {doc.doc_id} {doc.title} {doc.product}".casefold()
            if not all(term in searchable for term in terms):
                continue
            if offset:
                offset -= 1
                continue
            if len(page) == limit:
                return page, page[-1].key, True
            page.append(KnowledgeDocSummary(key, doc.doc_id, doc.title, doc.product, doc.size, doc.updated_at, doc.etag))
        return page, "", False

    def get_document(self, key: str) -> KnowledgeDocDetail:
        return _read_detail(*self._target(key))

    def _history_backup_rel_key(self, norm_key: str, old_etag: str) -> str:
        return f"{self.object_prefix.rstrip('/')}.history/{sha256_hex(norm_key)}/{old_etag}.md"

    async def save_document(
        self,
        *,
        key: str,
        content: str,
        title: str = "",
        product: str = "",
        expected_etag: str = "",
    ) -> KnowledgeDocDetail:
        if not content.strip() or len(content.encode("utf-8")) > 2 * 1024 * 1024:
            raise ValueError("Document must contain 1 byte to 2 MiB of UTF-8 text")
        async with self._write_queue:
            return await asyncio.to_thread(self._save, key, content, title, product, expected_etag.strip())

    def _save(
        self, key: str, content: str, title: str, product: str, expected: str,
    ) -> KnowledgeDocDetail:
        with self._writer:
            key, target = self._target(key)
            old = target.read_bytes() if target.is_file() else None
            etag = compute_qiniu_etag(old) if old is not None else ""
            if expected and expected != etag:
                raise KnowledgeETagMismatchError("Local document version changed")
            if expected and self.kodo_configured:
                self._check_remote(key, expected)

            rendered = render_markdown_with_frontmatter(
                content, existing_raw=old.decode("utf-8") if old is not None else None,
                key=key, title=title, product=product,
            )
            doc = parse_markdown_document(rendered, key=key, strict_hash=True)
            if doc is None or not doc.body.strip():
                raise ValueError("Saved document failed zh-CN ready validation")

            if old is not None:
                backup = self._safe_resolve_under_root(f".history/{sha256_hex(key)}/{etag}.md")
                if not backup.exists():
                    with _stage(backup, old) as staged:
                        staged.replace(backup)
                elif backup.read_bytes() != old:
                    raise RuntimeError("History backup content mismatch")
                if self.kodo_configured:
                    self._upload_to_kodo_sync(backup, self._history_backup_rel_key(key, etag))

            data = rendered.encode("utf-8")
            with _stage(target, data) as staged:
                if self.kodo_configured:
                    # Go holds its write lease. Recheck after archiving, before publishing.
                    if expected:
                        self._check_remote(key, expected)
                    self._upload_to_kodo_sync(staged, key)
                staged.replace(target)
            self._update_manifest(key, data, doc.content_sha256)
            return _read_detail(key, target)

    def _update_manifest(self, key: str, data: bytes, body_hash: str) -> None:
        snapshot, entries = self._read_snapshot_manifest()
        if snapshot is None or key not in entries:
            return
        entries[key].update(etag=compute_qiniu_etag(data), content_sha256=body_hash, file_sha256=sha256_hex(data))
        pointer = self._safe_resolve_under_root("current.json")
        manifest = self._safe_resolve_under_root(snapshot / "manifest.json")
        for path in (manifest, pointer):
            payload = _read_json(path) if path.is_file() else _read_json(pointer)
            payload["documents"] = list(entries.values())
            encoded = json.dumps(payload, ensure_ascii=False, indent=2).encode("utf-8")
            with _stage(path, encoded) as staged:
                staged.replace(path)

    def iter_indexable_documents(self, single_key: str = "") -> list[ParsedMarkdownDocument]:
        if single_key.strip():
            key, path = self._target(single_key)
            files = {key: path}
        else:
            files = self._discover_local_files()
        docs: dict[str, ParsedMarkdownDocument] = {}
        for key, path in files.items():
            try:
                parsed = parse_markdown_document(path.read_text(encoding="utf-8"), key=key)
            except (ValueError, OSError) as exc:
                if single_key:
                    raise
                logger.warning("Invalid knowledge document", extra={"error_type": type(exc).__name__})
                continue
            if parsed is not None and parsed.ingest_status == "ready" and parsed.body.strip():
                if parsed.doc_id in docs:
                    logger.warning("Duplicate document ID skipped")
                else:
                    docs[parsed.doc_id] = parsed
        return list(docs.values())

    def _auth(self) -> qiniu.Auth:
        return qiniu.Auth(self.config.qiniu_kodo_access_key, self.config.qiniu_kodo_secret_key)

    def _stat_kodo_etag_sync(self, key: str) -> str:
        result, info = qiniu.BucketManager(self._auth()).stat(self.config.qiniu_kodo_bucket, key)
        if info.status_code in (404, 612):
            return ""
        if info.status_code != 200 or not isinstance(result, dict) or not result.get("hash"):
            raise RuntimeError("Unable to verify remote document version")
        return result["hash"]

    def _check_remote(self, key: str, expected: str) -> None:
        if self._stat_kodo_etag_sync(key) != expected:
            raise KnowledgeETagMismatchError("Remote document version changed")

    def _upload_to_kodo_sync(self, local_file: Path, key: str) -> None:
        policy = {"insertOnly": 1} if ".history/" in key else None
        token = self._auth().upload_token(self.config.qiniu_kodo_bucket, key, 600, policy=policy)
        result, info = qiniu.put_file(token, key, str(local_file), mime_type="text/markdown; charset=utf-8")
        if info.status_code != 200 or not isinstance(result, dict):
            raise RuntimeError("Kodo upload failed")
        if result.get("hash") != compute_qiniu_etag(local_file.read_bytes()):
            raise RuntimeError("Kodo upload checksum mismatch")

    def _remote_documents(self, single_key: str) -> dict[str, str]:
        if single_key.strip():
            key, _ = self._target(single_key)
            etag = self._stat_kodo_etag_sync(key)
            if not etag:
                raise FileNotFoundError("Remote document not found")
            return {key: etag}

        manager = qiniu.BucketManager(self._auth())
        objects: dict[str, str] = {}
        marker = None
        while True:
            page, eof, info = manager.list(
                self.config.qiniu_kodo_bucket, prefix=self.object_prefix or None, marker=marker, limit=500,
            )
            if info.status_code != 200 or not isinstance(page, dict):
                raise RuntimeError("Kodo listing failed")
            items = page.get("items", [])
            if not isinstance(items, list):
                raise RuntimeError("Invalid Kodo listing")
            for item in items:
                if not isinstance(item, dict) or not isinstance(item.get("key"), str):
                    raise RuntimeError("Invalid Kodo object")
                key = item["key"]
                if key.endswith(".md") and "/zh-CN/" in key and ".history/" not in key:
                    if not isinstance(item.get("hash"), str) or not item["hash"]:
                        raise RuntimeError("Missing remote document version")
                    objects[_validate_relative_key(key)] = item["hash"]
            if not eof and marker and marker == page.get("marker"):
                raise RuntimeError("Repeated Kodo cursor")
            marker = page.get("marker")
            if eof or not marker:
                return objects

    def _cached_etag(self, key: str) -> str:
        _, path = self._target(key)
        return compute_qiniu_etag(path.read_bytes()) if path.is_file() else ""

    def _install_download(self, key: str, data: bytes, before: str, expected: str) -> None:
        if not expected or compute_qiniu_etag(data) != expected:
            raise RuntimeError("Downloaded document checksum mismatch")
        doc = parse_markdown_document(data.decode("utf-8"), key=key)
        with self._writer:
            if self._cached_etag(key) != before:
                raise KnowledgeETagMismatchError("Document changed during synchronization")
            _, target = self._target(key)
            with _stage(target, data) as staged:
                staged.replace(target)
            self._update_manifest(key, data, doc.content_sha256 if doc else "")

    async def sync_from_kodo(self, single_key: str = "") -> int:
        domain = self.config.qiniu_kodo_domain.rstrip("/")
        if not self.kodo_configured or not domain:
            return 0
        if not domain.startswith("https://") and not (self.config.qiniu_kodo_allow_http and domain.startswith("http://")):
            raise ValueError("Invalid Kodo download domain")
        objects = await asyncio.to_thread(self._remote_documents, single_key)
        auth = self._auth()
        downloaded = 0
        async with httpx.AsyncClient(timeout=30.0) as client:
            for key, etag in objects.items():
                before = await asyncio.to_thread(self._cached_etag, key)
                if before == etag:
                    continue
                url = auth.private_download_url(f"{domain}/{quote(key, safe='/')}", expires=180)
                response = await client.get(url)
                response.raise_for_status()
                await asyncio.to_thread(self._install_download, key, response.content, before, etag)
                downloaded += 1
        return downloaded
