#!/usr/bin/env bash
# サーバー上で実行し、今のソースをビルドして起動し直す。root は不要。初回は設定ファイルを作って終わる
#   deploy.sh             ビルドして入れ替える
#   deploy.sh --build     ビルドして確かめるだけ。動いているものは変えない
#   deploy.sh --rollback  1つ前のイメージに戻す (DB は戻さない)
set -euo pipefail
cd "$(dirname "$0")"

image=localhost/holoscope
# holoscope.container などが %h/.config を参照するため、XDG_CONFIG_HOME には従わない
settings=$HOME/.config/holoscope
units=$HOME/.config/containers/systemd

if [ "${1:-}" = --rollback ]; then
  podman image exists "$image:previous" || { echo "There is no previous image" >&2; exit 1; }
  podman tag "$image:previous" "$image:current"
  systemctl --user restart holoscope
  echo "Rolled back"
  exit
fi

build() {
  podman build --build-arg VERSION="$(git rev-parse --short HEAD)" -t "$image:new" ../../..
  # /healthz では分からない、同期する側の問題を、入れ替える前に見つける
  podman run --rm --network none --entrypoint /app/.venv/bin/python "$image:new" -c 'import web_runner.__main__'
}
if [ "${1:-}" = --build ]; then
  build
  exit
fi

umask 077
mkdir -p "$settings" "$units"
if [ ! -e "$settings/holoscope.env" ]; then
  key=$(openssl rand -base64 32)
  while IFS= read -r line; do
    if [ "$line" = ENCRYPTION_KEY= ]; then line="ENCRYPTION_KEY=$key"; fi
    printf '%s\n' "$line"
  done < ../holoscope.env.example > "$settings/holoscope.env"
  echo "Created $settings/holoscope.env. Fill it in and run this again."
  exit
fi

# トンネルの設定を消したら、公開をすぐに止める
if [ ! -e "$settings/tunnel.env" ] && [ -e "$units/holoscope-tunnel.container" ]; then
  systemctl --user stop holoscope-tunnel
  rm "$units/holoscope-tunnel.container"
  systemctl --user daemon-reload
  echo "Stopped the tunnel"
fi

build
id() { podman image inspect -f '{{.Id}}' "$1" 2>/dev/null || true; }
# 同じ内容でもう一度実行しても、1つ前のイメージを失わないようにする
if [ -n "$(id "$image:current")" ] && [ "$(id "$image:current")" != "$(id "$image:new")" ]; then
  podman tag "$image:current" "$image:previous"
fi
podman tag "$image:new" "$image:current"
podman untag "$image:new" "$image:new"

cp holoscope.container holoscope-data.volume holoscope.network "$units/"
services=(holoscope)
if [ -e "$settings/tunnel.env" ]; then
  cp holoscope-tunnel.container "$units/"
  services+=(holoscope-tunnel)
fi
systemctl --user daemon-reload
# holoscope.service は、/healthz が応答するまで起動完了にならない
if ! systemctl --user restart "${services[@]}"; then
  echo "Could not start. See: journalctl --user -u 'holoscope*' -n 50" >&2
  exit 1
fi
if [ "$(loginctl show-user "$USER" -p Linger --value)" != yes ]; then
  echo "Run 'loginctl enable-linger' to keep it running after you log out" >&2
fi
echo "Running $(git rev-parse --short HEAD)"
