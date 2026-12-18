"""来源修复使用官方路径，保留文章身份及历史映射；不访问网络。"""

import importlib.util
from pathlib import Path
import unittest


spec = importlib.util.spec_from_file_location("repair_source_urls", Path(__file__).resolve().parents[1] / "repair-source-urls.py")
repairer = importlib.util.module_from_spec(spec)
spec.loader.exec_module(repairer)


class SourceUrlRepairTest(unittest.TestCase):
    def test_repair_uses_public_path_and_is_repeatable(self):
        articles = [
            {"id": "7348004451116597250", "path": "/hc/zh-CN/articles/898935697937"},
            {"id": "navigation", "path": "/hc/zh-CN/search"},
        ]
        original = "'https://www.feishu.cn/hc/zh-CN/articles/7348004451116597250', '7348004451116597250'"
        updated, aliases = repairer.repair(original, articles, {})
        self.assertEqual("'https://www.feishu.cn/hc/zh-CN/articles/898935697937', '7348004451116597250'", updated)
        self.assertEqual({"zh-CN.7348004451116597250": "/hc/zh-CN/articles/898935697937"}, aliases)
        self.assertEqual((updated, aliases), repairer.repair(updated, articles, aliases))
        stale_aliases = {"zh-CN.7348004451116597250": "/hc/zh-CN/articles/111111"}
        self.assertEqual((updated, aliases), repairer.repair(updated, articles, stale_aliases))

    def test_unknown_source_fails_without_guessing_a_url(self):
        with self.assertRaisesRegex(ValueError, "12345"):
            repairer.repair("'https://www.feishu.cn/hc/zh-CN/articles/12345'", [], {})


if __name__ == "__main__":
    unittest.main()
