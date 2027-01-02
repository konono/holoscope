# 引っ越し先や、新しいサーバーで、止める前に済ませられる準備をする
if [ ! -e "$repo" ]; then
  say "$repo に取得しています"
  mkdir -p "$(dirname "$repo")"
  git clone -q https://github.com/konono/holoscope "$repo"
fi
enter_repo
build
