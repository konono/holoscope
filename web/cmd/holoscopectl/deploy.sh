# 今の版をビルドし直して起動する。設定を変えた時と、最初に起動する時に使う
enter_repo
refuse_moved
[ -e "$settings/holoscope.env" ] || fail "設定ファイルがありません。先に setup を実行してください。"
close_tunnel
old_commit=$(git rev-parse HEAD)
build
stop_safely
deploy
say "起動しました: $(git log -1 --format='%h %s')"
