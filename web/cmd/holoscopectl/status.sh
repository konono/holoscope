if [ -d "$repo/.git" ]; then echo "版:       $(git -C "$repo" log -1 --format='%h %s')"; else echo "版:       まだ入っていません"; fi
if masked; then
  echo "動作:     止めたままにしています (引っ越し元なら、start で動かし直せます)"
else
  echo "動作:     $(podman ps --filter name=holoscope --format '{{.Names}} ({{.Status}})' | paste -sd, - | sed 's/,/, /g')"
fi
if podman image exists "$image:current" && has_data; then
  db "$tool" "$info_db"
fi
echo "空き容量: $(df -Ph "$HOME" | awk 'NR == 2 {print $4}')"
