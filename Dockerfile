# 多阶段构建：builder 安装依赖并预编译字节码，runtime 只带运行所需。
# 测试依赖（pytest / pytest-asyncio）不进入运行镜像。
FROM python:3.12-alpine AS builder

WORKDIR /app

COPY requirements.txt /app/requirements.txt
RUN grep -v -E '^(pytest|pytest-asyncio)([<>=!~ ]|$)' /app/requirements.txt > /tmp/requirements-runtime.txt \
 && pip install --no-cache-dir --prefix=/install -r /tmp/requirements-runtime.txt

COPY app /app/app
RUN python3 -m compileall -q /app/app

FROM python:3.12-alpine

LABEL org.opencontainers.image.title="Tesee" \
      org.opencontainers.image.licenses="MIT"

WORKDIR /app

# su-exec 用于入口脚本从 root 降权到 PUID:PGID；tzdata 使 TZ 环境变量生效。
RUN apk add --no-cache su-exec tzdata \
 && addgroup -S -g 1000 tesee \
 && adduser -S -D -H -u 1000 -G tesee tesee \
 && mkdir -p /data /media /media/115 /media/guangya \
 && chown tesee:tesee /data /media /media/115 /media/guangya

COPY --from=builder /install /usr/local
COPY --from=builder /app/app /app/app

# 入口脚本：修正数据目录属主后，以非 root 用户（PUID:PGID，默认
# 1000:1000）运行主进程。媒体目录仅在属主为 root（如由 Docker 自动
# 创建）时修正其顶层属主，不递归改动用户媒体文件；已有媒体目录请
# 将 PUID/PGID 设置为其属主，以保证应用可写入。
RUN printf '%s\n' \
  '#!/bin/sh' \
  'set -e' \
  'PUID="${PUID:-1000}"' \
  'PGID="${PGID:-1000}"' \
  'case "$PUID" in ""|*[!0-9]*) echo "PUID must be a numeric UID" >&2; exit 1;; esac' \
  'case "$PGID" in ""|*[!0-9]*) echo "PGID must be a numeric GID" >&2; exit 1;; esac' \
  'DATA_DIR="${MYMEDIA_DATA_DIR:-/data}"' \
  'if [ "$DATA_DIR" = "/" ]; then echo "MYMEDIA_DATA_DIR must not be /" >&2; exit 1; fi' \
  'if [ "$(id -u)" = "0" ]; then' \
  '  mkdir -p "$DATA_DIR"' \
  '  if [ "$(stat -c %u "$DATA_DIR")" != "$PUID" ] || [ "$(stat -c %g "$DATA_DIR")" != "$PGID" ]; then' \
  '    chown -R "$PUID:$PGID" "$DATA_DIR"' \
  '  fi' \
  '  for dir in /media /media/115 /media/guangya; do' \
  '    if [ -d "$dir" ] && [ "$(stat -c %u "$dir")" = "0" ]; then chown "$PUID:$PGID" "$dir" || true; fi' \
  '  done' \
  '  exec su-exec "$PUID:$PGID" "$@"' \
  'fi' \
  'exec "$@"' \
  > /usr/local/bin/docker-entrypoint.sh \
 && chmod 0755 /usr/local/bin/docker-entrypoint.sh

ENV MYMEDIA_DATA_DIR=/data \
    PUID=1000 \
    PGID=1000 \
    HOME=/tmp \
    PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1

EXPOSE 8120 8131 8140

HEALTHCHECK --interval=60s --timeout=20s --start-period=120s --retries=3 \
  CMD python3 -c "import socket; s=socket.socket(); s.settimeout(5); s.connect(('127.0.0.1',8120)); s.sendall(b'GET /healthz HTTP/1.0\r\n\r\n'); d=s.recv(64); raise SystemExit(0 if b'200' in d else 1)" || exit 1

ENTRYPOINT ["/usr/local/bin/docker-entrypoint.sh"]
CMD ["uvicorn", "app.main:app", "--host", "0.0.0.0", "--port", "8120"]
