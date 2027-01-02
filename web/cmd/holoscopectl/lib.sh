# サーバー側で使う共通の処理。各コマンドの前に付けて、ssh で渡す
set -euo pipefail
# 途中で ssh が切れても、止めたままにせず最後まで進める
trap '' HUP PIPE
# 077 だと、取り込んだファイルをコンテナの中から読めなくなる
umask 022
image=localhost/holoscope
settings=$HOME/.config/holoscope
units=$HOME/.config/containers/systemd
repo=$HOME/gitrepo/holoscope
work=$(mktemp -d /var/tmp/holoscopectl.XXXXXX) # 本人だけが読める
trap 'rm -rf "$work"' EXIT
unchanged=10 # サーバーが前と同じ状態だと確かめられた時の終了コード。main.go と合わせる

say() { echo "$*" >&2 || true; }
fail() { say "$*"; exit 1; }

# DB をコンテナの中の Python で扱う。アプリの版に関係なく使える
db() { # <イメージ> <プログラム> [引数]
  podman run --rm -i --pull never --network none --read-only --cap-drop ALL -v holoscope-data:/data \
    --entrypoint /app/.venv/bin/python "$1" -c "${@:2}"
}

# 確かめられなかった時は、データがないことにせず、ここでやめる
has_data() {
  podman volume exists holoscope-data || return 1
  # DB を扱うだけなので、今の版がなければ、ビルドしたばかりの版でもよい
  tool=$(podman image inspect -f '{{.Id}}' "$image:current" 2>/dev/null ||
    podman image inspect -f '{{.Id}}' "$image:new" 2>/dev/null) || fail "イメージがないので、データを確かめられません。"
  local code=0
  db "$tool" 'import os, sys; sys.exit(0 if os.path.exists(os.environ["DATABASE_PATH"]) else 4)' || code=$?
  case $code in 0) return 0 ;; 4) return 1 ;; *) fail "データを確かめられませんでした。" ;; esac
}

# 動いている holoscope のサービス。一時的に足したものも含む
running() {
  local list
  list=$(systemctl --user list-units --plain --no-legend --state=active,activating 'holoscope*.service')
  awk '$1 !~ /-(network|volume)\.service$/ {print $1}' <<<"$list"
}

masked() { [ "$(systemctl --user is-enabled holoscope.service 2>/dev/null || true)" = masked ]; }

enter_repo() {
  [ -d "$repo/.git" ] || fail "$repo がありません。"
  cd "$repo"
  [ "$(git branch --show-current)" = main ] || fail "$repo が main ブランチではありません。"
  [ -z "$(git status --porcelain --untracked-files=no)" ] || fail "$repo に commit していない変更があります。"
}

build() {
  say "ビルドしています"
  # 古い版の deploy.sh は、知らない引数を無視して入れ替えまで進むので、対応しているかを先に見る
  if grep -qF -- '= --build ]' deploy_scripts/web/podman/deploy.sh; then
    deploy_scripts/web/podman/deploy.sh --build
  else # --build がなかったころの版
    podman build --build-arg VERSION="$(git rev-parse --short HEAD)" -t "$image:new" .
  fi >"$work/log" 2>&1 </dev/null || { tail -20 "$work/log" >&2; fail "ビルドできませんでした。"; }
  podman image exists "$image:new" || fail "ビルドしたイメージが見つかりません。"
}

# ここから先で失敗したら、版、設定、データを元に戻して起動し直す。old_commit は先に決めておく
stop_safely() {
  services=$(running)
  old_image=$(podman image inspect -f '{{.Id}}' "$image:current" 2>/dev/null || true)
  saved=
  had_data=yes # 確かめる前に失敗したら、まだ何も変えていない
  if masked; then was_masked=yes; else was_masked=; fi
  mkdir "$work/settings"
  cp -p "$settings"/*.env "$work/settings/" 2>/dev/null || true
  trap recover EXIT
  say "止めています"
  # shellcheck disable=SC2086 # 1行に1つのサービス名
  [ -z "$services" ] || systemctl --user stop $services
  if has_data; then
    (umask 077 && db "$tool" "$dump_db" >"$work/before.db")
    saved=yes
  else
    had_data=
  fi
}

# 全部の操作を確かめられた時だけ、$unchanged で終わる。そうでなければ、何が動いているか分からないので1で終わる
recover() {
  trap - EXIT
  set +e
  local ok=yes list fresh=
  # 版かデータがなかったサーバーには、入れた途中のものが残る。前と同じ状態だとは言えない
  if [ -z "$old_image" ] || [ -z "$had_data" ]; then fresh=yes; fi
  say "失敗したので、元に戻します"
  # トンネルがない時も stop は失敗するので、止まったかどうかは一覧で確かめる
  systemctl --user stop holoscope.service holoscope-tunnel.service 2>/dev/null
  if ! list=$(running) || grep -qxE 'holoscope(-tunnel)?\.service' <<<"$list"; then
    say "止められなかったため、元に戻せませんでした。直前のデータと設定は、サーバーの $work に残しています。"
    exit 1
  fi
  if [ -n "$was_masked" ] || [ -n "$fresh" ]; then # 再起動しても動き出さないようにする
    systemctl --user mask holoscope.service holoscope-tunnel.service >/dev/null 2>&1 || ok=
  fi
  git reset -q --keep "$old_commit" || ok=
  if [ -n "$(ls "$work/settings")" ]; then
    rm -f "$settings/holoscope.env" "$settings/tunnel.env" || ok=
    cp -p "$work/settings/"*.env "$settings/" || ok=
  fi
  if [ -n "$saved" ]; then db "$tool" "$load_db" <"$work/before.db" || ok=; fi
  if [ -n "$old_image" ]; then
    podman tag "$old_image" "$image:current" || ok=
    (cd deploy_scripts/web/podman && cp holoscope.container holoscope-data.volume holoscope.network "$units/") || ok=
  fi
  if [ -e "$settings/tunnel.env" ]; then
    cp deploy_scripts/web/podman/holoscope-tunnel.container "$units/" || ok=
  else
    rm -f "$units/holoscope-tunnel.container" || ok=
  fi
  systemctl --user daemon-reload || ok=
  if [ -n "$ok" ] && [ -z "$fresh" ] && [ -n "$services" ]; then
    # shellcheck disable=SC2086
    systemctl --user reset-failed $services 2>/dev/null
    # shellcheck disable=SC2086
    systemctl --user start $services || ok=
  fi
  if [ -z "$ok" ]; then
    say "元に戻せませんでした。直前のデータと設定は、サーバーの $work に残しています。"
    exit 1
  fi
  rm -rf "$work"
  if [ -n "$fresh" ]; then
    say "前の版かデータがないサーバーなので、止めたままにしました。"
    exit 1
  fi
  if [ -n "$services" ]; then say "元の版とデータに戻しました。"; else say "元と同じく、止めたままにしました。"; fi
  exit "$unchanged"
}

deploy() {
  say "起動しています"
  deploy_scripts/web/podman/deploy.sh >"$work/log" 2>&1 </dev/null || { tail -20 "$work/log" >&2; exit 1; }
  # アプリとトンネルは deploy.sh が起動している
  local others
  others=$(awk '$1 && $1 !~ /^holoscope(-tunnel)?\.service$/' <<<"$services")
  # shellcheck disable=SC2086
  [ -z "$others" ] || systemctl --user start $others
  trap 'rm -rf "$work"' EXIT
}

# 引っ越しのために止めたサービスを、動かし直す
revive() {
  [ -e "$settings/moved" ] || return 0
  services=$(cat "$settings/moved")
  # shellcheck disable=SC2086
  systemctl --user unmask $services >/dev/null 2>&1
  systemctl --user daemon-reload
  # shellcheck disable=SC2086
  systemctl --user start $services
  rm "$settings/moved"
  say "引っ越し元を動かし直しました"
}

# 控えを標準出力に書く。$1 は dump_db に渡す日数で、空ならすべてを入れる
archive() {
  mkdir "$work/out"
  (
    umask 077
    # shellcheck disable=SC2086
    db "$tool" "$dump_db" $1 >"$work/out/holoscope.db"
    cp "$settings"/*.env "$work/out/"
    git -C "$repo" rev-parse HEAD >"$work/out/commit"
  )
  tar -C "$work/out" -czf - .
}
