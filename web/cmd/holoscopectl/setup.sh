# 新しいサーバーに、ソースと設定ファイルを用意する。今ある設定は変えない
clone_repo
enter_repo
if [ -e "$settings/holoscope.env" ]; then
  say "設定ファイルはすでにあります: $settings/holoscope.env"
  exit
fi
umask 077
mkdir -p "$settings"
key=$(head -c 32 /dev/urandom | base64)
while IFS= read -r line; do
  if [ "$line" = ENCRYPTION_KEY= ]; then line="ENCRYPTION_KEY=$key"; fi
  printf '%s\n' "$line"
done <deploy_scripts/web/holoscope.env.example >"$settings/holoscope.env"
say "設定ファイルを作りました: $settings/holoscope.env"
say "サーバーで値を書いてから、deploy を実行してください。"
