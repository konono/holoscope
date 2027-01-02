# Web 版 (web/ と web_runner/) を1つのコンテナで動かす。Podman でも Docker でもビルドできる
FROM --platform=$BUILDPLATFORM docker.io/library/golang:1.27-trixie@sha256:9e90ede802d84ae4c908cea5ebd9751386bd5c925d94e51c45b38844341e4e50 AS source
WORKDIR /src
COPY web/go.mod web/go.sum ./
RUN go mod download
COPY web/ ./

# サーバーを操作するコマンド。配布するものは .goreleaser.yml で作る。リリースを始める前の holoscopectl の upgrade がここを使う
#   podman build --target ctl -o ~/.local/bin .
FROM --platform=$BUILDPLATFORM source AS ctl-build
ARG TARGETOS TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w" -o /holoscopectl ./cmd/holoscopectl
FROM scratch AS ctl
COPY --from=ctl-build /holoscopectl /

FROM --platform=$BUILDPLATFORM source AS web
ARG TARGETOS TARGETARCH VERSION=
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w -X main.version=$VERSION" -o /holoscope .

FROM ghcr.io/astral-sh/uv:0.14.0@sha256:63f073253f2826c7776cfd6072c08003422c4ada0ed87c7edc734ad2358f2c7f AS uv

FROM docker.io/library/python:3.13-slim-trixie@sha256:8ecf205d1da0963036b80808e1d91b2a92c6eb305ecf9e663b5b4934e33d0f1f AS python
COPY --from=uv /uv /usr/local/bin/uv
WORKDIR /app
COPY pyproject.toml uv.lock ./
# Google API の定義は全サービス分で約100MBあるため、使う2つだけを残す
RUN UV_PYTHON_DOWNLOADS=never UV_LINK_MODE=copy uv sync --locked --no-dev --no-cache --compile-bytecode \
    && find .venv -path '*/discovery_cache/documents/*' ! -name calendar.v3.json ! -name youtube.v3.json -delete
COPY holoscope/ holoscope/
COPY web_runner/ web_runner/
# ビルドする環境で所有者しか読めないファイルでも、実行する利用者が読めるようにする
RUN chmod -R a+rX holoscope web_runner && .venv/bin/python -m compileall -q holoscope web_runner

FROM docker.io/library/python:3.13-slim-trixie@sha256:8ecf205d1da0963036b80808e1d91b2a92c6eb305ecf9e663b5b4934e33d0f1f
WORKDIR /app
RUN mkdir -m 700 /data && chown 10001:10001 /data
COPY --from=python /app /app
COPY --from=web /holoscope /usr/local/bin/holoscope
# holoscopectl が、アプリと同じバージョンの起動の設定を取り出す
COPY --chmod=755 deploy_scripts/web/ /deploy/
ENV LISTEN=0.0.0.0:8080 \
    DATABASE_PATH=/data/holoscope.db \
    MEMBERS_FILE=/app/holoscope/members.toml \
    RUNNER_DIR=/app \
    RUNNER_COMMAND="/app/.venv/bin/python -m web_runner" \
    PYTHONDONTWRITEBYTECODE=1
USER 10001:10001
VOLUME /data
EXPOSE 8080
ARG VERSION=
LABEL org.opencontainers.image.source=https://github.com/konono/holoscope \
      org.opencontainers.image.version=$VERSION
CMD ["holoscope"]
