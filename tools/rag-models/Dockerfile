FROM python:3.12-slim

ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    UV_SYSTEM_PYTHON=1 \
    RAG_HOST=0.0.0.0 \
    RAG_PORT=18080 \
    HF_HOME=/root/.cache/huggingface \
    HF_ENDPOINT=https://hf-mirror.com

WORKDIR /app

# 使用 uv 安装依赖；Linux x86_64 下 PyPI 的 torch 默认已带 CUDA 支持，无 GPU 时自动回退 CPU
RUN pip install --no-cache-dir uv

COPY pyproject.toml ./
RUN uv pip install --no-cache \
    "fastapi>=0.115.0" \
    "uvicorn[standard]>=0.32.0" \
    "pydantic>=2.9.0" \
    "FlagEmbedding>=1.3.3" \
    "torch>=2.4.0" \
    "transformers>=4.44.0,<5.0.0"

COPY server.py ./

EXPOSE 18080

HEALTHCHECK --interval=15s --timeout=5s --retries=10 --start-period=60s \
  CMD python -c "import urllib.request; urllib.request.urlopen('http://127.0.0.1:18080/health', timeout=3)"

CMD ["python", "server.py"]
