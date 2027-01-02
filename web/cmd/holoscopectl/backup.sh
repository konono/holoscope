has_data || exit 3
days=$(sed -n 's/^YOUTUBE_STATS_DAYS=//p' "$settings/holoscope.env" | tail -1)
archive "${days:-29}"
