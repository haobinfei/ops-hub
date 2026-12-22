FROM python:3.13-slim

COPY --from=ghcr.io/astral-sh/uv:latest /uv /usr/local/bin/uv

WORKDIR /app
COPY pyproject.toml uv.lock ./
RUN uv sync --no-dev --no-install-project

COPY app ./app

# 非 root 运行（与 helm 的 runAsNonRoot: true / runAsUser: 10001 对齐）。
# 容器根文件系统只读，uvicorn 直接跑 venv 里的可执行文件（uv run 会尝试写缓存）。
RUN useradd --uid 10001 --user-group --no-create-home --shell /usr/sbin/nologin appuser \
    && chown -R appuser:appuser /app
USER 10001
ENV PYTHONDONTWRITEBYTECODE=1 \
    PYTHONUNBUFFERED=1 \
    HOME=/tmp

EXPOSE 8090
CMD ["/app/.venv/bin/uvicorn", "app.main:app", "--host", "0.0.0.0", "--port", "8090"]
