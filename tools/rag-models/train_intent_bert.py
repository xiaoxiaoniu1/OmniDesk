"""中文 BERT 二分类意图路由微调脚本（0=GENERAL 通用/闲聊，1=DOMAIN_KNOWLEDGE 飞书专业知识）。

示例用法：
  uv run python train_intent_bert.py \
      --cases ../../docs/rag-retrieval-cases.jsonl \
      --output ./models/intent-bert-zh \
      --base-model bert-base-chinese \
      --epochs 4

训练完成后设置环境变量 RAG_INTENT_MODEL_PATH=./models/intent-bert-zh 并重启 server.py，
再在 application.yml 中开启 im.agent.orchestration.intent.bert-enabled=true 即可无感切换。
"""

from __future__ import annotations

import argparse
import json
import random
from dataclasses import dataclass
from pathlib import Path

DEFAULT_GENERAL_SAMPLES: list[str] = [
    "你好",
    "在吗",
    "谢谢你的帮助",
    "好的收到",
    "辛苦了",
    "今天天气怎么样",
    "讲个笑话吧",
    "你是谁",
    "你能做什么",
    "早上好",
    "晚上好",
    "太棒了谢谢",
    "哈哈哈哈哈",
    "再见",
    "拜拜",
    "帮我写一首诗",
    "1加1等于几",
    "帮我翻译一下hello",
    "你叫什么名字",
    "嗯嗯知道了",
]


@dataclass
class IntentSample:
    text: str
    previous_question: str
    label: int  # 0=GENERAL, 1=DOMAIN_KNOWLEDGE


def load_samples(cases_path: Path, extra_jsonl: Path | None) -> list[IntentSample]:
    """从现有 RAG 验收集与可选扩展 JSONL 构造二分类微调数据集。"""
    samples: list[IntentSample] = []

    # 1. 从现有 docs/rag-retrieval-cases.jsonl 抽取专业知识正样本
    if cases_path.exists():
        for line in cases_path.read_text(encoding="utf-8").splitlines():
            raw = line.strip()
            if not raw:
                continue
            item = json.loads(raw)
            question = str(item.get("question", "")).strip()
            prev = str(item.get("previous_question", "")).strip()
            behavior = str(item.get("expected_behavior", "ANSWER")).strip().upper()
            if not question:
                continue
            label = 0 if behavior == "OUT_OF_SCOPE" else 1
            samples.append(IntentSample(text=question, previous_question=prev, label=label))

    # 2. 补充基础通用/闲聊负样本，避免冷启动时负样本缺失
    for text in DEFAULT_GENERAL_SAMPLES:
        samples.append(IntentSample(text=text, previous_question="", label=0))

    # 3. 合并外部自定义标注数据（每行 {"text":"...","previous_question":"","label":0|1}）
    if extra_jsonl and extra_jsonl.exists():
        for line in extra_jsonl.read_text(encoding="utf-8").splitlines():
            raw = line.strip()
            if not raw:
                continue
            item = json.loads(raw)
            text = str(item.get("text", "")).strip()
            if not text:
                continue
            label = 1 if int(item.get("label", 1)) == 1 else 0
            samples.append(
                IntentSample(
                    text=text,
                    previous_question=str(item.get("previous_question", "")).strip(),
                    label=label,
                )
            )
    return samples


def train(args: argparse.Namespace) -> None:
    import torch
    from torch.utils.data import DataLoader, Dataset
    from transformers import AutoModelForSequenceClassification, AutoTokenizer

    samples = load_samples(Path(args.cases), Path(args.extra) if args.extra else None)
    if len(samples) < 10:
        raise RuntimeError(f"训练样本过少: {len(samples)}")

    rng = random.Random(args.seed)
    rng.shuffle(samples)
    split = max(1, int(len(samples) * 0.8))
    train_samples = samples[:split]
    val_samples = samples[split:] or samples[:split]

    device = "cuda" if torch.cuda.is_available() else ("mps" if torch.backends.mps.is_available() else "cpu")
    tokenizer = AutoTokenizer.from_pretrained(args.base_model)
    model = AutoModelForSequenceClassification.from_pretrained(
        args.base_model,
        num_labels=2,
        id2label={0: "GENERAL", 1: "DOMAIN_KNOWLEDGE"},
        label2id={"GENERAL": 0, "DOMAIN_KNOWLEDGE": 1},
    ).to(device)

    class _Dataset(Dataset):
        def __init__(self, rows: list[IntentSample]) -> None:
            self.rows = rows

        def __len__(self) -> int:
            return len(self.rows)

        def __getitem__(self, idx: int) -> IntentSample:
            return self.rows[idx]

    def collate(batch: list[IntentSample]) -> dict[str, torch.Tensor]:
        # 与 server.py 推理保持逐条严格一致：无上文走单句 [CLS] text [SEP]，有上文走句对 [CLS] prev [SEP] text [SEP]
        encoded_items = []
        for b in batch:
            prev = b.previous_question.strip()
            text = b.text.strip()
            if prev:
                item = tokenizer(prev, text, truncation=True, max_length=args.max_length)
            else:
                item = tokenizer(text, truncation=True, max_length=args.max_length)
            encoded_items.append(item)
        enc = tokenizer.pad(encoded_items, padding=True, return_tensors="pt")
        enc["labels"] = torch.tensor([b.label for b in batch], dtype=torch.long)
        return enc

    train_loader = DataLoader(_Dataset(train_samples), batch_size=args.batch_size, shuffle=True, collate_fn=collate)
    val_loader = DataLoader(_Dataset(val_samples), batch_size=args.batch_size, shuffle=False, collate_fn=collate)
    optimizer = torch.optim.AdamW(model.parameters(), lr=args.lr, weight_decay=0.01)

    for epoch in range(1, args.epochs + 1):
        model.train()
        total_loss = 0.0
        for batch in train_loader:
            batch = {k: v.to(device) for k, v in batch.items()}
            optimizer.zero_grad()
            loss = model(**batch).loss
            loss.backward()
            optimizer.step()
            total_loss += float(loss.item())

        model.eval()
        correct = 0
        total = 0
        with torch.inference_mode():
            for batch in val_loader:
                labels = batch.pop("labels").to(device)
                batch = {k: v.to(device) for k, v in batch.items()}
                preds = model(**batch).logits.argmax(dim=-1)
                correct += int((preds == labels).sum().item())
                total += int(labels.numel())
        acc = correct / max(1, total)
        print(f"[epoch {epoch}/{args.epochs}] loss={total_loss / max(1, len(train_loader)):.4f} val_acc={acc:.4f}")

    output_dir = Path(args.output)
    output_dir.mkdir(parents=True, exist_ok=True)
    model.save_pretrained(output_dir)
    tokenizer.save_pretrained(output_dir)
    print(f"微调权重已导出至: {output_dir.resolve()}")


def main() -> None:
    parser = argparse.ArgumentParser(description="微调中文 BERT 意图二分类模型")
    parser.add_argument("--cases", default="../../docs/rag-retrieval-cases.jsonl", help="现有 RAG 评测用例 JSONL 路径")
    parser.add_argument("--extra", default="", help="可选额外标注 JSONL 路径")
    parser.add_argument("--base-model", default="bert-base-chinese", help="预训练基座模型名或本地目录")
    parser.add_argument("--output", default="./models/intent-bert-zh", help="微调模型输出目录")
    parser.add_argument("--epochs", type=int, default=4)
    parser.add_argument("--batch-size", type=int, default=16)
    parser.add_argument("--max-length", type=int, default=256)
    parser.add_argument("--lr", type=float, default=2e-5)
    parser.add_argument("--seed", type=int, default=42)
    train(parser.parse_args())


if __name__ == "__main__":
    main()
