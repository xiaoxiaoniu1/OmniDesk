"""重置本机开发库中一个客户的聊天；默认预览，实际清理前先保存完整备份。"""

from __future__ import annotations

import argparse
import base64
import datetime as dt
import decimal
import json
import re
import socket
import subprocess
import sys
import uuid
from pathlib import Path
from urllib.parse import unquote, urlsplit

ROOT = Path(__file__).resolve().parents[2]
sys.path.insert(0, str(ROOT / "target" / "chat-reset-deps"))


def configuration():
    """读取 backend-go/configs/config.yaml 中的本机 MySQL DSN 配置，不输出凭证。"""
    import os
    import yaml

    cfg_path = ROOT / "backend-go/configs/config.yaml"
    config = yaml.safe_load(cfg_path.read_text(encoding="utf-8"))
    dsn = os.getenv("MYSQL_DSN") or str(config.get("mysql", {}).get("dsn", ""))
    # 解析 Go MySQL DSN: user:pass@tcp(host:port)/dbname?...
    m = re.match(r"^([^:]+):([^@]*)@tcp\(([^:)]+)(?::(\d+))?\)/([^?]+)", dsn)
    if not m:
        raise ValueError("只支持标准本机开发 MySQL DSN 配置")
    user, password, host, port_str, database = m.groups()
    if host not in {"localhost", "127.0.0.1", "::1"}:
        raise ValueError("该脚本仅允许重置本机开发数据库")
    http_port = int(config.get("server", {}).get("http_port", 8091))
    return {
        "host": host,
        "port": int(port_str or 13306),
        "database": unquote(database),
        "user": user,
        "password": password,
        "charset": "utf8mb4",
        "connect_timeout": 5,
        "read_timeout": 15,
        "write_timeout": 15,
        "autocommit": False,
    }, http_port


def json_value(value):
    """备份保留时间、数字和二进制值，正文与私有附件地址只写文件。"""
    if isinstance(value, (dt.datetime, dt.date, dt.time)):
        return {"type": type(value).__name__, "value": value.isoformat()}
    if isinstance(value, decimal.Decimal):
        return {"type": "decimal", "value": str(value)}
    if isinstance(value, bytes):
        return {"type": "bytes", "value": base64.b64encode(value).decode("ascii")}
    raise TypeError(f"不支持的备份字段类型: {type(value).__name__}")


def backend_running(port: int) -> bool:
    """直接检查监听状态；Windows 关闭端口后的连接探测可能超时。"""
    if sys.platform == "win32":
        result = subprocess.run(
            ["netstat", "-ano", "-p", "tcp"], capture_output=True, text=True,
            creationflags=subprocess.CREATE_NO_WINDOW, check=True, timeout=10,
        )
        for line in result.stdout.splitlines():
            fields = line.split()
            if len(fields) >= 4 and fields[0] == "TCP" and fields[3] == "LISTENING":
                if fields[1].rsplit(":", 1)[-1] == str(port):
                    return True
        return False
    with socket.socket() as probe:
        try:
            probe.bind(("127.0.0.1", port))
            return False
        except OSError:
            return True


def reset(customer_id: str, apply: bool):
    """按客户唯一大会话定位，备份成功后才在同一事务删除关联记录。"""
    import pymysql

    settings, port = configuration()
    if apply and backend_running(port):
        raise ValueError(f"请先停止 {port} 端口的后端，再执行清空；页面轮询和后台任务会写入会话")
    with pymysql.connect(**settings, cursorclass=pymysql.cursors.DictCursor) as connection:
        try:
            connection.begin()
            with connection.cursor() as cursor:
                cursor.execute(
                    "SELECT * FROM im_conversation WHERE customer_id = %s" + (" FOR UPDATE" if apply else ""),
                    (customer_id,),
                )
                conversations = cursor.fetchall()
                if len(conversations) > 1:
                    raise ValueError("客户出现多条大会话，已停止操作")
                if not conversations:
                    print("该客户当前没有聊天会话，无需清空。")
                    connection.rollback()
                    return
                conversation_id = conversations[0]["conversation_id"]
                # 1. 表名与条件由脚本固定，用户输入仅作为预编译参数；反馈必须先于消息删除。
                plan = [
                    ("faq_feedback", "message_id IN (SELECT message_id FROM im_message WHERE conversation_id = %s)"),
                    ("faq_query_log", "conversation_id = %s"),
                    ("im_outbox", "aggregate_id = %s"),
                    ("im_assign_task", "conversation_id = %s"),
                    ("im_staff_note", "conversation_id = %s"),
                    ("im_attachment", "conversation_id = %s"),
                    ("im_message", "conversation_id = %s"),
                    ("im_conversation_member", "conversation_id = %s"),
                    ("im_session", "conversation_id = %s"),
                    ("im_conversation", "conversation_id = %s"),
                ]
                tables = {}
                for table, condition in plan:
                    cursor.execute(f"SELECT * FROM `{table}` WHERE {condition}", (conversation_id,))
                    tables[table] = cursor.fetchall()
                print(f"customer_id={customer_id} conversation_id={conversation_id}")
                for table, rows in tables.items():
                    print(f"{table}: {len(rows)}")
                if not apply:
                    connection.rollback()
                    print("预览完成，尚未修改数据。加 --apply 才会备份并清空。")
                    return
                # 2. 完整备份先落盘；任何备份或删除失败都会回滚数据库事务。
                directory = ROOT / "target" / "chat-reset-backups"
                directory.mkdir(parents=True, exist_ok=True)
                backup = directory / f"{dt.datetime.now():%Y%m%d-%H%M%S}-{customer_id}-{uuid.uuid4().hex[:8]}.json"
                with backup.open("x", encoding="utf-8") as output:
                    json.dump({
                        "format": "customer-chat-reset-v1",
                        "created_at": dt.datetime.now().isoformat(),
                        "customer_id": customer_id,
                        "conversation_id": conversation_id,
                        "tables": tables,
                    }, output, ensure_ascii=False, indent=2, default=json_value)
                    output.flush()
                    import os
                    os.fsync(output.fileno())
                for table, condition in plan:
                    cursor.execute(f"DELETE FROM `{table}` WHERE {condition}", (conversation_id,))
                    if cursor.rowcount != len(tables[table]):
                        raise ValueError(f"{table} 在操作期间发生变化，清空已回滚")
                cursor.execute("SELECT COUNT(*) AS remaining FROM im_conversation WHERE customer_id = %s", (customer_id,))
                if cursor.fetchone()["remaining"]:
                    raise ValueError("会话仍存在，清空已回滚")
            connection.commit()
            print(f"已清空。备份：{backup}")
            print("重新启动后端并刷新客户端，将自动创建首次进入的助手会话。")
        except BaseException:
            connection.rollback()
            raise


def main():
    if hasattr(sys.stdout, "reconfigure"):
        sys.stdout.reconfigure(encoding="utf-8")
        sys.stderr.reconfigure(encoding="utf-8")
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--customer-id", required=True, help="要重置的客户 ID，32 位十六进制字符串")
    parser.add_argument("--apply", action="store_true", help="后端停止时执行备份与清空；默认仅预览")
    args = parser.parse_args()
    if not re.fullmatch(r"[0-9a-fA-F]{32}", args.customer_id):
        parser.error("customer-id 必须是 32 位十六进制 ID")
    try:
        reset(args.customer_id, args.apply)
    except ImportError:
        print("请先运行：python -m pip install --target target/chat-reset-deps -r tools/im/requirements.txt", file=sys.stderr)
        return 1
    except Exception as error:
        # 不打印数据库异常详情，避免驱动错误回显连接账号或配置。
        print(str(error) if isinstance(error, (ValueError, OSError)) else f"操作失败，事务未完成：{type(error).__name__}", file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
