"""上传脚本的区域端点、重跑和完整性回归测试；不访问网络。"""

import hashlib
import importlib.util
from pathlib import Path
import tempfile
from types import SimpleNamespace
import unittest
from unittest.mock import Mock, patch

from qiniu import etag
from qiniu.http.region import ServiceName
import yaml


spec = importlib.util.spec_from_file_location("upload_markdown", Path(__file__).resolve().parents[1] / "upload-markdown.py")
uploader = importlib.util.module_from_spec(spec)
spec.loader.exec_module(uploader)


class MarkdownUploadTest(unittest.TestCase):
    """确保上传传入实际 HTTPS 端点，且正文及资源选择符合约定。"""

    def setUp(self):
        self.folder = tempfile.TemporaryDirectory()
        self.addCleanup(self.folder.cleanup)
        self.source = Path(self.folder.name)
        self.path = self.source / "app/zh-CN/ready.md"
        self.path.parent.mkdir(parents=True)
        body = "# 标题\n\n![示例](assets/image.png)\n"
        self.meta = {"doc_id": "ready", "app_name": "app", "language": "zh-CN", "ingest_status": "ready",
                     "issues": [], "content_sha256": hashlib.sha256(body.encode()).hexdigest()}
        self.write_doc(self.path, self.meta, body)
        self.rows, _ = uploader.plan(self.source, "knowledge/test/v1", False)
        self.config = {"bucket": "test", "region": "z2", "access-key": "example-ak", "secret-key": "example-sk"}
        self.auth = Mock()
        self.auth.upload_token.return_value = "example-token"
        self.manager = Mock()
        self.manager.stat.return_value = (None, SimpleNamespace(status_code=612))

    @staticmethod
    def write_doc(path, metadata, body):
        path.write_text("---\n" + yaml.safe_dump(metadata, allow_unicode=True) + "---\n\n" + body, encoding="utf-8")

    def test_upload_has_real_https_endpoints(self):
        digest = etag(str(self.path))
        with patch("qiniu.put_file_v2", return_value=({"hash": digest}, SimpleNamespace(status_code=200))) as put:
            self.assertEqual("uploaded", uploader.upload_one(self.path, self.rows[0], self.config, self.auth, self.manager))
            endpoints = put.call_args.kwargs["regions"][0].services[ServiceName.UP]
            self.assertTrue(endpoints)
            self.assertTrue(all(endpoint.get_value().startswith("https://") for endpoint in endpoints))
            self.assertTrue(put.call_args.kwargs["check_crc"])

    def test_unchanged_skips_upload(self):
        self.manager.stat.return_value = ({"hash": etag(str(self.path)), "fsize": self.path.stat().st_size}, SimpleNamespace(status_code=200))
        with patch("qiniu.put_file_v2") as put:
            self.assertEqual("unchanged", uploader.upload_one(self.path, self.rows[0], self.config, self.auth, self.manager))
            put.assert_not_called()

    def test_wrong_hash_retries_and_fails(self):
        with patch("qiniu.put_file_v2", return_value=({"hash": "wrong"}, SimpleNamespace(status_code=200))) as put, patch.object(uploader.time, "sleep"):
            with self.assertRaises(OSError):
                uploader.upload_one(self.path, self.rows[0], self.config, self.auth, self.manager)
            self.assertEqual(3, put.call_count)

    def test_plan_excludes_resources_and_review_without_modifying_bytes(self):
        original = self.path.read_bytes()
        self.write_doc(self.path.with_name("review.md"), {**self.meta, "doc_id": "review", "ingest_status": "needs_review", "issues": ["review"]}, "# 标题\n\n![示例](assets/image.png)\n")
        assets = self.path.parent / "assets"
        assets.mkdir()
        (assets / "attachment.md").write_text("excluded")
        (assets / "image.png").write_bytes(b"excluded")
        (self.source / "README.md").write_text("excluded")
        rows, states = uploader.plan(self.source, "knowledge/test/v1", False)
        self.assertEqual(1, len(rows))
        self.assertEqual({"ready": 1, "needs_review": 1}, states)
        self.assertEqual(2, len(uploader.plan(self.source, "knowledge/test/v1", True)[0]))
        self.assertEqual(original, self.path.read_bytes())

    def test_changed_file_rejected_before_upload(self):
        self.path.write_text("changed")
        with patch("qiniu.put_file_v2") as put:
            with self.assertRaises(ValueError):
                uploader.upload_one(self.path, self.rows[0], self.config, self.auth, self.manager)
            put.assert_not_called()

    def test_error_redacts_credentials_and_urls(self):
        message = uploader.safe_error(RuntimeError("example-ak example-sk example-token https://host/path?token=other"), ("example-ak", "example-sk", "example-token"))
        for secret in ("example-ak", "example-sk", "example-token", "https://host"):
            self.assertNotIn(secret, message)

    def test_default_selects_chinese_and_uses_title_keys(self):
        english = self.source / "app/en-US/english.md"
        english.parent.mkdir()
        body = "# 标题\n\n![示例](assets/image.png)\n"
        self.write_doc(english, {**self.meta, "doc_id": "english", "language": "en-US"}, body)
        self.write_doc(self.path, {**self.meta, "app_display_name": "飞书云文档", "title": "如何创建文档？"}, body)
        rows, _ = uploader.plan(self.source, "knowledge/test/v1", False)
        self.assertEqual(1, len(rows))
        self.assertEqual("knowledge/test/v1/飞书云文档/zh-CN/如何创建文档？__ready.md", rows[0]["key"])
        self.assertEqual("app/zh-CN/ready.md", rows[0]["relative_path"])
        self.assertEqual(2, len(uploader.plan(self.source, "knowledge/test/v1", False, "all")[0]))
        legacy, _ = uploader.plan(self.source, "knowledge/test/v1", False, "all", "id")
        self.assertTrue(all(row["key"] == "knowledge/test/v1/" + row["relative_path"] for row in legacy))

    def test_duplicate_titles_have_distinct_keys(self):
        meta = {**self.meta, "app_display_name": "飞书云文档", "title": "相同/标题"}
        first = uploader.title_key(meta, Path("helpcenter-1.md"))
        second = uploader.title_key(meta, Path("helpcenter-2.md"))
        self.assertNotEqual(first, second)
        self.assertIn("相同_标题", first)


if __name__ == "__main__":
    unittest.main()
