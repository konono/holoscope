#!/usr/bin/env bash
# イメージが、本番と同じ制限のもとで起動し、Python 側も動くことを確かめる
#   ENGINE=docker tests/container_smoke.sh <image>
set -euo pipefail
engine=${ENGINE:-podman}
image=$1
name=holoscope-smoke-$$
trap '$engine rm -f -v "$name" >/dev/null 2>&1' EXIT

ENCRYPTION_KEY=$(openssl rand -base64 32)
export ENCRYPTION_KEY
$engine run -d --name "$name" --read-only --tmpfs /tmp --cap-drop ALL --security-opt no-new-privileges \
  -p 127.0.0.1::8080 -e ENCRYPTION_KEY -e BASE_URL=https://example.com -e GOOGLE_CLIENT_ID=x \
  -e GOOGLE_CLIENT_SECRET=x -e YOUTUBE_API_KEY=x -e ALLOWED_EMAILS=a@example.com "$image" >/dev/null

for _ in $(seq 30); do
  if $engine exec "$name" holoscope health 2>/dev/null; then break; fi
  sleep 1
done
$engine exec "$name" holoscope health
url=http://$($engine port "$name" 8080/tcp | head -1)
# grep -q は読み終える前に閉じるため、curl が失敗することがある
curl -fsS "$url/policy" | grep プライバシーポリシー >/dev/null
# shellcheck disable=SC2016 # コンテナの中で展開する
$engine exec "$name" sh -c 'test "$(id -u)" = 10001 && ls /data/backups/*.db && ! touch /app/x 2>/dev/null'
$engine exec "$name" /app/.venv/bin/python -m web_runner --resend
# 起動の設定だけが入っていて、手元の設定 (holoscope.env) は入っていない
test "$($engine exec "$name" sh -c 'cd /deploy && echo * podman/*')" = "holoscope.env.example podman podman/holoscope-data.volume podman/holoscope-tunnel.container podman/holoscope.container podman/holoscope.network"
# 通信せずに、Google カレンダーの定義を読めることを確かめる
$engine exec "$name" /app/.venv/bin/python -c '
import httplib2
from web_runner.pace import Limiter
from web_runner.sync import make_service
make_service(Limiter(60), None, http=httplib2.Http()).events()'
if $engine run --rm --entrypoint sh "$image" -c 'find / -name .env -o -name config.toml -path "/app/*" 2>/dev/null' | grep .; then
  echo "the image contains private files" >&2
  exit 1
fi
$engine stop -t 45 "$name" >/dev/null
test "$($engine inspect -f '{{.State.ExitCode}}' "$name")" = 0
echo "container: ok"
