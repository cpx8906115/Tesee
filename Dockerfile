# 多阶段构建：builder 装依赖并预编译字节码，runtime 只带运行所需。
# 测试依赖（pytest/pytest-asyncio）不进运行镜像。
FROM python:3.12-alpine AS builder

WORKDIR /app

COPY requirements.txt /app/requirements.txt
RUN grep -v -E '^(pytest|pytest-asyncio)([<>=!~ ]|$)' /app/requirements.txt > /tmp/requirements-runtime.txt \
 && pip install --no-cache-dir --prefix=/install -r /tmp/requirements-runtime.txt

COPY app /app/app
COPY tools/check_static_assets.py /app/tools/check_static_assets.py
# 图标必须是真 PNG：文本渠道分发的 base64 图标先解码还原，再校验
RUN python3 /app/tools/check_static_assets.py --fix /app/app/static
RUN python3 -m compileall -q /app/app

FROM python:3.12-alpine

WORKDIR /app

# ffprobe：媒体流/时长探测（ffmpeg 包含 ffprobe，Alpine 包+libav 依赖
# 合计约 30MB，远小于静态 ffprobe 单文件 76MB）
RUN apk add --no-cache ffmpeg

COPY --from=builder /install /usr/local
COPY --from=builder /app/app /app/app

ENV MYMEDIA_DATA_DIR=/data \
    PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1
EXPOSE 8120

HEALTHCHECK --interval=30s --timeout=10s --start-period=120s --retries=3 \
  CMD python3 -c "import urllib.request; urllib.request.urlopen('http://127.0.0.1:8120/healthz', timeout=4)" || exit 1

CMD ["uvicorn", "app.main:app", "--host", "0.0.0.0", "--port", "8120"]
