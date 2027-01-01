#!/usr/bin/env bash
# Lambda の layer (依存ライブラリ) と function (アプリと設定) を build/ に作る
set -euo pipefail
cd "$(dirname "$0")"
ROOT=../../..

if [ ! -f "$ROOT/config.toml" ]; then
  echo "config.toml was not found" >&2
  exit 1
fi

rm -rf build
mkdir -p build/function build/layer/python

cp "$ROOT/run.py" "$ROOT/config.toml" build/function/
cp -r "$ROOT/holoscope" build/function/

# uv.lock で固定したバージョンを、Lambda の実行環境 (x86_64 / Python 3.13) 向けに取得する
uv export --project "$ROOT" --frozen --no-dev --no-hashes --no-emit-project --quiet -o build/requirements.txt
uv pip install --quiet -r build/requirements.txt --target build/layer/python \
  --python-platform x86_64-manylinux2014 --python-version 3.13 --only-binary :all:

# 使わない Google API の定義 (数百件) を除いて軽くする
find build/layer/python/googleapiclient/discovery_cache/documents -name '*.json' \
  ! -name 'youtube.v3.json' ! -name 'calendar.v3.json' -delete
find build -type d -name __pycache__ -prune -exec rm -rf {} +
# 個人用の設定など、隠しファイルは含めない
find build/function -mindepth 1 -name '.*' -prune -exec rm -rf {} +
du -sh build/function build/layer
