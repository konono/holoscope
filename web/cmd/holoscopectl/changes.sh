enter_repo
git fetch -q origin main
git merge-base --is-ancestor HEAD origin/main || fail "サーバーの main に、GitHub にない commit があります。"
git log --format='%h %s' --first-parent HEAD..origin/main
