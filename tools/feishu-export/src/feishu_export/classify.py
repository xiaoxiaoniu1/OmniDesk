from __future__ import annotations

import json
import re
from collections import Counter
from pathlib import Path

from .common import read_jsonl, write_json, write_jsonl
from .discover import SLUGS

RULES = [
    ("ai", r"飞书[- ]?ai|AI 生产力|ai-productivity|每日工作总结|daily-work-summary|在表格中使用[- ]?ai|use-ai-in-sheets"),
    ("admin", r"风险洞察|策略中心代码块|code-block-grammar|risk-response|风险处置|数据立方|data cube|vault-content-search|automatic-document-access-for-departments"),
    ("docs", r"文档分享|document-sharing|document access|访问授权|access-to-a-document|表格中使用同步|synchroni[sz].*sheet|了解仪表盘|dashboard"),
    ("im", r"置顶功能|pin-a-message|在会话中编辑|edit.*in.chat"),
    ("meeting", r"网络研讨会|webinar|录音中使用个人笔记|my-jots-during-recording"),
    ("help-desk", r"多机器人服务|custom-bots-in-help-desk"),
    ("ai", r"智能伙伴|AI Companion|每日工作总结|Daily Work Summary|豆包|Doubao"),
    ("forms", r"飞书问卷|Feishu Forms"),
    ("translation", r"自动翻译|Languages Feishu can translate"),
    ("resources", r"飞书帮助中心|Feishu Help Center|欢迎来到飞书"),
    ("admin", r"Google Cloud|工号规则|staff ID|一线专业版|Frontline|安全中心|Security Center|主密钥|高级管理能力|信息保护须知|information protection notice"),
    ("mail", r"Exchange Online|attachments-in-emails"),
    ("meeting-room", r"Castbox"),
    ("miaoda", r"妙搭|\bmiaoda\b"), ("base", r"多维表格|\bbase\b|\bbitable\b"),
    ("project", r"飞书项目|\bmeego\b"), ("live", r"直播|\blivestream|\blive streaming"),
    ("mail", r"邮箱|邮件|\bemail\b|\bmail\b"), ("calendar", r"日历|日程|\bcalendar\b"),
    ("tasks", r"任务助手|\btasks?\b"), ("admin", r"管理员|企业管理|企业安全|\badmin\b"),
    ("attendance", r"考勤|假勤|\battendance\b"), ("approval", r"审批|\bapproval\b"),
    ("docs", r"云文档|知识库|文档|电子表格|\bdocs?\b|\bwiki\b|\bsheets?\b"),
    ("meeting-room", r"会议室|meeting rooms?"), ("meeting", r"视频会议|妙记|\bmeetings?\b|minutes"),
    ("im", r"消息|群聊|联系人|通讯录|\bmessenger\b|\bchats?\b|contacts"),
    ("workplace", r"工作台|\bworkplace\b"), ("okr", r"\bokr\b"),
    ("account", r"登录|账号|帐号|密码|实名认证|\blogin\b|\baccounts?\b|password"),
]


def classify_inventory(run: Path) -> None:
    rows = read_jsonl(run / "inventory" / "discovered.jsonl")
    report_path = run / "reports" / "classification.json"
    previous_changes = json.loads(report_path.read_text(encoding="utf-8")).get("changes", []) if report_path.exists() else []
    maps = {}
    for language in ("zh-CN", "en-US"):
        path = run / "snapshots" / f"category-tree-{language}.json"
        categories = json.loads(path.read_text(encoding="utf-8"))["data"]["category_list"]
        maps[language] = {str(item["id"]): item for item in categories}
    generic = {"resources", "overview", "getting-started", "updates", "best-practices", "events"}
    changes = []
    for row in rows:
        if row["source"] != "helpcenter":
            continue
        parsed_path = run / "parsed" / row["source"] / row["language"] / f"{row['id']}.json"
        page = json.loads(parsed_path.read_text(encoding="utf-8")) if parsed_path.exists() else None
        if page:
            row["title"] = page["title"]
        categories = maps[row["language"]]
        chain = []
        category_id = str(row.get("category_id") or "")
        seen = set()
        while category_id in categories and category_id not in seen:
            seen.add(category_id)
            category = categories[category_id]
            chain.append(category)
            category_id = str(category.get("parent_id", ""))
        if not chain and page:
            chain = [categories[str(item)] for item in reversed(page.get("category_path", [])) if str(item) in categories]
        specific = [SLUGS[item["name"]] for item in chain if item["name"] in SLUGS and SLUGS[item["name"]] not in generic]
        old = row["product"]
        evidence = None
        if specific:
            row["product"] = specific[0]
            evidence = {"method": "official_category_ancestry", "categories": [item["name"] for item in chain]}
        elif row["product"] == "unclassified":
            for product, pattern in RULES:
                if re.search(pattern, row["title"], re.I):
                    row["product"] = product
                    evidence = {"method": "title_rule", "pattern": pattern, "title": row["title"], "review": "inferred"}
                    break
        if evidence:
            row["classification"] = evidence
        if page and page["product"] != row["product"]:
            page["product"] = row["product"]
            write_json(parsed_path, page)
        if old != row["product"]:
            changes.append({"key": row["key"], "from": old, "to": row["product"], "evidence": evidence})
    write_jsonl(run / "inventory" / "discovered.jsonl", rows)
    write_json(report_path, {"changes": previous_changes + changes,
               "counts": dict(Counter(row["product"] for row in rows)),
               "unclassified": [{"key": row["key"], "title": row["title"]} for row in rows if row["product"] == "unclassified"]})
    print(f"Classification changed={len(changes)} unclassified={sum(row['product'] == 'unclassified' for row in rows)}", flush=True)
