enter_repo
refuse_moved
close_tunnel
old_commit=$(git rev-parse HEAD)
trap 'git reset -q --keep "$old_commit"; rm -rf "$work"' EXIT # まだ止めていないので、ソースだけを戻す
git merge -q --ff-only "$1"
build
stop_safely
deploy
say "更新しました: $(git log -1 --format='%h %s')"
