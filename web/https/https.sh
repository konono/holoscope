#!/bin/bash
# ローカルのアプリを、公開後と同じ https://holosco.pe で開く (macOS 用)
#
# 専用の Chrome のウィンドウの中だけで holosco.pe をローカルのアプリにつなぐ。管理者の権限は使わず、
# Mac の設定、ふだんの Chrome、ほかのアプリには影響しない。作ったものはすべて web/data/https/ に置く
set -euo pipefail

DOMAIN=holosco.pe
COMMIT=fa00ce006e5689934de12f0c6f9269560f7eb8a5 # v0.0.3
PORT=8443
here=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
web=$(dirname "$here")
# git とコンテナのイメージのどちらにも入らない場所
dir=$web/data/https
chrome=${CHROME:-/Applications/Google Chrome.app/Contents/MacOS/Google Chrome}

fail() { echo "$*" >&2; exit 1; }

[ -x "$chrome" ] || fail "Google Chrome が見つかりません。"
if nc -z 127.0.0.1 8080 2>/dev/null; then fail "ポート 8080 が使われています。mise run web を止めてから実行してください。"; fi
if nc -z 127.0.0.1 "$PORT" 2>/dev/null; then fail "ポート $PORT が使われています。"; fi
umask 077
mkdir -p "$dir/ca" "$dir/certs"

if [ ! -x "$dir/sptth" ]; then
  echo "HTTPS の中継に使う sptth をビルドします (最初の1回だけ)。"
  rm -rf "$dir/src"
  git init -q "$dir/src"
  cd "$dir/src"
  git fetch -q --depth 1 https://github.com/Jxck/sptth.git "$COMMIT"
  git checkout -q FETCH_HEAD
  git apply "$here/redirect.patch"
  # 入っている Rust をそのまま使い、別のバージョンを入れない。CARGO_HOME は変えない (mise が Rust を入れ直してしまう)
  rm rust-toolchain.toml
  cargo build --quiet --release --locked
  cp target/release/sptth "$dir/sptth"
  rm -rf "$dir/src"
fi

# 鍵と証明書のどちらかがないと、sptth が自分で作って Mac 全体に信頼させようとする
if [ ! -s "$dir/ca/rootCA-key.pem" ] || [ ! -s "$dir/ca/rootCA.pem" ]; then
  rm -rf "$dir/ca" "$dir/certs"
  mkdir "$dir/ca" "$dir/certs"
  /usr/bin/openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -pkeyopt ec_param_enc:named_curve \
    -out "$dir/ca/rootCA-key.pem" 2>/dev/null
  /usr/bin/openssl req -x509 -new -sha256 -key "$dir/ca/rootCA-key.pem" -subj "/CN=holoscope local" -days 3650 \
    -out "$dir/ca/rootCA.pem"
fi
cat > "$dir/sptth.toml" <<EOF
[dns]
listen = "127.0.0.1:15353"
upstream = ["127.0.0.1:9"]

[[record]]
domain = "$DOMAIN"
A = ["127.0.0.1"]

[tls]
ca_dir = "$dir/ca"
cert_dir = "$dir/certs"

[[proxy]]
domain = "$DOMAIN"
listen = "127.0.0.1:$PORT"
upstream = "127.0.0.1:8080"
EOF

cd "$web"
go build -o "$dir/holoscope" .
pids=()
stop() {
  trap '' INT TERM
  kill "${pids[@]}" 2>/dev/null || true
  wait
}
trap stop EXIT
trap 'exit 0' INT TERM

"$dir/sptth" "$dir/sptth.toml" > "$dir/sptth.log" 2>&1 &
pids+=($!)
(
  set -a
  # shellcheck source=/dev/null
  . ./.env
  set +a
  export BASE_URL=https://$DOMAIN LISTEN=127.0.0.1:8080
  exec "$dir/holoscope"
) &
pids+=($!)
for _ in $(seq 50); do
  if nc -z 127.0.0.1 8080 2>/dev/null && nc -z 127.0.0.1 "$PORT" 2>/dev/null; then break; fi
  kill -0 "${pids[@]}" 2>/dev/null || fail "起動できませんでした。$dir/sptth.log を確かめてください。"
  sleep 0.2
done

# この証明書だけを、このウィンドウだけで受け入れる。Mac のキーチェーンは使わせない
key=$(/usr/bin/openssl x509 -in "$dir/certs/$DOMAIN.pem" -noout -pubkey |
  /usr/bin/openssl pkey -pubin -outform der | /usr/bin/openssl dgst -sha256 -binary | base64)
"$chrome" --user-data-dir="$dir/chrome" --no-first-run --no-default-browser-check --use-mock-keychain \
  --host-resolver-rules="MAP $DOMAIN:443 127.0.0.1:$PORT" --ignore-certificate-errors-spki-list="$key" \
  "https://$DOMAIN/" > "$dir/chrome.log" 2>&1 &
pids+=($!)
echo "専用の Chrome で https://$DOMAIN を開きました。止めるには、ここで Ctrl+C を押します。"
wait "${pids[2]}" || true
