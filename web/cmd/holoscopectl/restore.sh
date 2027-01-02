# 標準入力の控えを戻す。$1 が settings なら設定と秘密情報も、rollback ならアプリの版も、控えのものにする
# 止めるまでは何も変えないので、失敗しても前と同じ状態だと言える
trap 'code=$?; rm -rf "$work"; [ "$code" = 0 ] || exit "$unchanged"' EXIT
mkdir "$work/in"
(umask 077 && tar -C "$work/in" --no-same-owner -xzf -)
enter_repo
[ -s "$work/in/holoscope.db" ] && [ -s "$work/in/holoscope.env" ] || fail "控えの中身が足りません。"
git merge-base --is-ancestor "$(cat "$work/in/commit")" HEAD 2>/dev/null ||
  fail "控えを作った版のほうが新しいので、先に upgrade を実行してください。"
key() { sed -n 's/^ENCRYPTION_KEY=//p' "$1" | tail -1; }
if [ "${1:-}" != settings ]; then
  [ -e "$settings/holoscope.env" ] || fail "サーバーに設定がありません。--settings を付けてください。"
  [ "$(key "$settings/holoscope.env")" = "$(key "$work/in/holoscope.env")" ] ||
    fail "ENCRYPTION_KEY が控えと違うため、戻しても Google との連携が切れます。--settings を付けてください。"
fi
old_commit=$(git rev-parse HEAD)
if [ "${1:-}" = rollback ]; then
  # まだ止めていないので、失敗したらソースだけを戻す
  trap 'rm -rf "$work"; git reset -q --keep "$old_commit"; exit 1' EXIT
  git reset -q --keep "$(cat "$work/in/commit")"
fi
build
stop_safely
if [ "${1:-}" = settings ]; then
  mkdir -p "$settings"
  install -m 600 "$work/in/holoscope.env" "$settings/holoscope.env"
  if [ -e "$work/in/tunnel.env" ]; then
    install -m 600 "$work/in/tunnel.env" "$settings/tunnel.env"
  else
    rm -f "$settings/tunnel.env"
  fi
fi
systemctl --user unmask holoscope.service holoscope-tunnel.service >/dev/null 2>&1 || true
db "$image:new" "$load_db" <"$work/in/holoscope.db"
deploy
rm -f "$settings/moved"
say "データを戻して起動しました: $(git log -1 --format='%h %s')"
