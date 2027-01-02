# 引っ越し元を止めて、控えを標準出力に書く。サーバーを再起動しても動き出さないようにする
has_data || fail "引っ越すデータがありません。"
services=$(running)
[ -n "$services" ] || fail "引っ越し元で holoscope が動いていません。"
echo "$services" >"$settings/moved" # 動かし直す時に使う
trap 'rm -rf "$work"; revive' EXIT
say "引っ越し元を止めています"
# shellcheck disable=SC2086
systemctl --user stop $services
# shellcheck disable=SC2086
systemctl --user mask $services >/dev/null 2>&1
archive ""
trap 'rm -rf "$work"' EXIT
