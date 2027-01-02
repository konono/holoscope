package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeSync は web_runner の代わりに、結果だけを DB に書く
func (a *app) fakeSync(status string) *[][]int64 {
	var calls [][]int64
	a.server.runner.exec = func(_ context.Context, ids []int64, _ bool) error {
		calls = append(calls, ids)
		for _, id := range ids {
			if _, err := a.store.db.Exec("UPDATE users SET sync_status = ?, synced_at = ? WHERE id = ?", status, time.Now().Unix(), id); err != nil {
				return err
			}
		}
		return nil
	}
	return &calls
}

func (a *app) choose(b *browser) {
	b.do("POST", "/oshi", url.Values{"channel": {a.server.members[0].ChannelID}})
}

func TestSavingFavoritesStartsSync(t *testing.T) {
	a, b, _ := memberApp(t)
	calls := a.fakeSync("ok")
	a.choose(b)
	_, body := b.do("GET", "/", nil)
	check(t, strings.Contains(body, "カレンダーに入れています") && strings.Contains(body, `http-equiv="refresh"`) && !strings.Contains(body, "今すぐカレンダー同期"), body)

	a.server.runner.runPending(t.Context())
	a.store.db.Exec("INSERT INTO streams (user_id, video_id, title, start_at, live) VALUES (1, 'live0000000', '<b>Live</b>', 1, 1), (1, 'next0000000', 'Next', 4102484400, 0)")
	_, body = b.do("GET", "/", nil)
	check(t, len(*calls) == 1 && strings.Contains(body, "に更新しました") && strings.Contains(body, "次は") && !strings.Contains(body, `http-equiv="refresh"`), body)
	check(t, strings.Contains(body, "配信中") && strings.Contains(body, "&lt;b&gt;Live") && strings.Contains(body, "1月1日（金）</h3>") && strings.Contains(body, ">20:00<"), body)
	check(t, strings.Index(body, "Live&lt;") < strings.Index(body, ">Next<"), "live streams come first")
}

func TestStreamsShowWhoAppears(t *testing.T) {
	a, b, _ := memberApp(t)
	a.fakeSync("ok")
	a.choose(b)
	a.server.runner.runPending(t.Context())
	host, guest := a.server.members[0], a.server.members[1]
	insert := func(id, channel, title, host, members string) {
		if _, err := a.store.db.Exec("INSERT INTO streams VALUES (1, ?, ?, 4102484400, 0, ?, ?, ?, 0, 0, 0, 0)", id, title, host, members, channel); err != nil {
			t.Fatal(err)
		}
	}
	insert("own00000000", "Own Ch.", "【歌枠】A: うたう", host.ChannelID, host.ChannelID)
	_, body := b.do("GET", "/", nil)
	check(t, strings.Contains(body, host.Name) && strings.Contains(body, "自枠") && !strings.Contains(body, "コラボ") && !strings.Contains(body, "Own Ch."), body)
	check(t, strings.Contains(body, `src="https://i.ytimg.com/vi/own00000000/mqdefault.jpg"`), body)
	check(t, strings.Contains(body, `<span class="badge">歌枠</span>`) && strings.Contains(body, "https://x.com/search?f=live&amp;q=%23"), body)

	a.store.db.Exec("DELETE FROM streams")
	insert("guest000000", "Other Ch.", "雑談", "UCunknown", guest.ChannelID)
	_, body = b.do("GET", "/", nil)
	check(t, strings.Contains(body, "Other Ch.の枠に") && strings.Contains(body, guest.Name) && strings.Contains(body, "コラボ") && !strings.Contains(body, "自枠") && !strings.Contains(body, "x.com"), body)
}

func TestPastStreamsSinceYesterday(t *testing.T) {
	a, b, _ := memberApp(t)
	a.fakeSync("ok")
	a.choose(b)
	a.server.runner.runPending(t.Context())
	now := time.Now().In(jst)
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, jst)
	insert := func(id string, at time.Time, ended bool) {
		a.store.db.Exec("INSERT INTO streams (user_id, video_id, title, start_at, live, ended) VALUES (1, ?, ?, ?, 0, ?)", id, "T-"+id, at.Unix(), ended)
	}
	insert("old", midnight.AddDate(0, 0, -1).Add(-time.Minute), true)
	insert("early", midnight.AddDate(0, 0, -1), true)
	insert("late", midnight.Add(-time.Minute), true)
	insert("next", now.Add(time.Hour), false)
	// 予定ではなく、実際に始まった時刻で決める
	insert("delayed", midnight.AddDate(0, 0, -1).Add(-5*time.Minute), true)
	insert("hasty", midnight.AddDate(0, 0, -1), true)
	a.store.db.Exec("UPDATE streams SET started_at = ? WHERE video_id = 'delayed'", midnight.AddDate(0, 0, -1).Add(5*time.Minute).Unix())
	a.store.db.Exec("UPDATE streams SET started_at = ? WHERE video_id = 'hasty'", midnight.AddDate(0, 0, -1).Add(-5*time.Minute).Unix())
	_, body := b.do("GET", "/", nil)
	at := func(text string) int { return strings.Index(body, text) }
	check(t, at("T-old") < 0 && at("T-next") > 0 && at("T-next") < at("最近の配信") && at("最近の配信") < at("昨日 ") && at("昨日 ") < at("T-late") && at("T-late") < at("T-early"), body)
	check(t, at("T-early") < at("<h2>推し</h2>"), "on phones, recent streams should come before the favorites")
	check(t, at("T-hasty") < 0 && at("T-late") < at("T-delayed") && at("T-delayed") < at("T-early") && strings.Contains(body, ">00:05<"), body)
}

// 遅れ、中止、時刻の変更を、消さずに理由と一緒に出す
func TestStreamsShowWhatChanged(t *testing.T) {
	a, b, _ := memberApp(t)
	a.fakeSync("ok")
	a.choose(b)
	a.server.runner.runPending(t.Context())
	now := time.Now()
	insert := func(id string, start, movedFrom time.Duration, canceled bool) {
		from := int64(0)
		if movedFrom != 0 {
			from = now.Add(movedFrom).Unix()
		}
		if _, err := a.store.db.Exec("INSERT INTO streams (user_id, video_id, title, start_at, live, moved_from, canceled) VALUES (1, ?, ?, ?, 0, ?, ?)",
			id, "T-"+id, now.Add(start).Unix(), from, canceled); err != nil {
			t.Fatal(err)
		}
	}
	insert("never", -4*time.Hour, 0, false)
	insert("gone-past", -time.Minute, 0, true)
	insert("delayed", -time.Hour, 0, false)
	insert("just", -2*time.Minute, 0, false)
	insert("moved", time.Hour, -24*time.Hour, false)
	insert("gone", 2*time.Hour, 0, true)
	a.store.db.Exec("UPDATE users SET streams_at = ?", now.Unix())
	_, body := b.do("GET", "/", nil)
	// 一覧の順番と、それぞれに付く表示
	for _, want := range []string{
		"T-delayed", "の時点で、まだ始まっていません", "T-just", "次のカレンダー同期で分かります",
		"T-moved", now.Add(-24*time.Hour).In(jst).Format("1月2日 15:04") + " から変わりました", "T-gone", "非公開になりました",
		"最近の配信", "T-gone-past", "非公開になりました", "T-never", "配信が始まりませんでした",
	} {
		_, rest, found := strings.Cut(body, want)
		if !found {
			t.Fatalf("missing or out of order: %s\n%s", want, body)
		}
		body = rest
	}
}

func TestStreamStates(t *testing.T) {
	start := time.Date(2027, 1, 2, 17, 0, 0, 0, jst)
	for _, tt := range []struct {
		now, checked time.Duration
		want         string
	}{
		{-time.Minute, -time.Minute, ""},
		{time.Minute, 3 * time.Second, "開始を確認中"},
		{16 * time.Minute, 15 * time.Minute, "遅延中"},
		{3 * time.Hour, 3 * time.Hour, "始まりませんでした"},
	} {
		got := ""
		for _, state := range (Stream{StartAt: start, CheckedAt: start.Add(tt.checked)}).States(start.Add(tt.now)) {
			got += state.Label
		}
		check(t, got == tt.want, got+" != "+tt.want)
	}
	moved := Stream{StartAt: start, MovedFrom: start.Add(-time.Hour)}
	check(t, strings.HasPrefix(moved.States(start.Add(-time.Hour))[0].Note, "16:00 から"), "the day is left out when it is the same")
	moved.Live = true
	check(t, moved.States(start) == nil, "a live stream needs no note")
}

// 推しに選べなくなったメンバーを、前に選んだままの人には、名前を補って出す
func TestStreamsOfUnlistedMembers(t *testing.T) {
	a, b, _ := memberApp(t)
	a.fakeSync("ok")
	a.choose(b)
	a.server.runner.runPending(t.Context())
	a.server.names["UCformer"] = "前のメンバー"
	a.store.db.Exec(`INSERT INTO streams VALUES (1, 'own00000000', 'A', 4102484400, 0, 'UCformer', 'UCformer', 'Former Ch.', 0, 0, 0, 0),
		(1, 'guest000000', 'B', 4102484400, 0, 'UCother', 'UCformer', 'Other Ch.', 0, 0, 0, 0),
		(1, 'unknown0000', 'C', 4102484400, 0, 'UCunknown', 'UCunknown', 'Unknown Ch.', 0, 0, 0, 0)`)
	_, body := b.do("GET", "/", nil)
	check(t, strings.Count(body, ">前のメンバー</span>") == 2 && strings.Contains(body, "Other Ch.の枠に"), body)
	check(t, strings.Contains(body, ">Unknown Ch.</span>"), "the channel title is used when the name is unknown")
}

func TestStreamMarks(t *testing.T) {
	for title, want := range map[string]string{
		"【3D LIVE】誕生日ライブ":      "記念 3D",
		"【新衣装】お披露目":            "新衣装",
		"【 #歌枠 】登録者耐久 KARAOKE": "歌枠 耐久",
		"【凸待ち】":                "凸待ち",
		"【参加型】スプラ":             "参加型",
		"3Dゲームを遊ぶ":             "",
		"朝活":                   "",
	} {
		var got []string
		for _, mark := range (Stream{Title: title}).Marks() {
			got = append(got, mark.Label)
		}
		check(t, strings.Join(got, " ") == want, fmt.Sprintf("%s: %v", title, got))
	}
}

func TestManualSync(t *testing.T) {
	a, b, _ := memberApp(t)
	calls := a.fakeSync("ok")
	b.do("POST", "/sync", nil)
	b.do("POST", "/sync", nil)
	a.server.runner.runPending(t.Context())
	check(t, len(*calls) == 1, "repeated requests should be merged")
	resp, _ := b.do("POST", "/sync", nil)
	check(t, resp.Header.Get("Location") == "/?done=recent" && !a.server.runner.Busy(1), "should wait after a recent sync")
	a.store.db.Exec("UPDATE users SET synced_at = 1")
	b.do("POST", "/sync", nil)
	check(t, a.server.runner.Busy(1), "should sync again later")
	resp, _ = a.browser().do("POST", "/sync", nil)
	check(t, resp.Header.Get("Location") == "/", "needs a login")
}

func TestRunnerFailureIsShown(t *testing.T) {
	a, b, _ := memberApp(t)
	a.server.runner.exec = func(context.Context, []int64, bool) error { return errors.New("crashed") }
	a.choose(b)
	a.server.runner.runPending(t.Context())
	_, body := b.do("GET", "/", nil)
	check(t, strings.Contains(body, "の同期ではカレンダーを更新できませんでした") && strings.Contains(body, "今すぐカレンダー同期"), body)
}

func TestRequestDuringSyncRunsAgain(t *testing.T) {
	a, _, _ := memberApp(t)
	r := a.server.runner
	r.exec = func(context.Context, []int64, bool) error {
		check(t, r.Busy(1), "should be busy while running")
		r.Request(1)
		return nil
	}
	r.Request(1)
	r.runPending(t.Context())
	check(t, r.Busy(1), "a request during a sync must not be lost")
}

func TestReconnectResumesSync(t *testing.T) {
	a, b, _ := memberApp(t)
	a.fakeSync("disconnected")
	a.choose(b)
	a.server.runner.runPending(t.Context())
	_, body := b.do("GET", "/", nil)
	check(t, strings.Contains(body, "Googleでログインし直す") && !strings.Contains(body, "今すぐカレンダー同期"), body)
	b.login()
	check(t, a.server.runner.Busy(1) && len(a.google.calendars) == 1, "should sync again with the same calendar")
}

func TestDeletedCalendarCanBeRecreated(t *testing.T) {
	a, b, _ := memberApp(t)
	a.fakeSync("calendar_missing")
	a.choose(b)
	a.server.runner.runPending(t.Context())
	_, body := b.do("GET", "/", nil)
	check(t, strings.Contains(body, "新しいカレンダーを作成"), body)
	a.fakeSync("ok")
	var before, after string
	a.store.db.QueryRow("SELECT calendar_id FROM users").Scan(&before)
	b.do("POST", "/calendar", nil)
	b.do("POST", "/calendar", nil)
	a.store.db.QueryRow("SELECT calendar_id FROM users").Scan(&after)
	check(t, before != after && len(a.google.calendars) == 2, "exactly one new calendar should be created")
	a.server.runner.runPending(t.Context())
	_, body = b.do("GET", "/", nil)
	check(t, strings.Contains(body, "に更新しました"), body)
}

func TestSyncTargets(t *testing.T) {
	a := newApp(t)
	for i, email := range []string{"friend@example.com", "other@example.com", "stranger@example.com"} {
		u, _ := a.store.SaveLogin(t.Context(), email, email, "r")
		a.store.SetCalendarID(t.Context(), u.ID, "", "c")
		if i == 1 {
			a.store.db.Exec("UPDATE users SET sync_status = 'disconnected' WHERE id = ?", u.ID)
		}
	}
	ids, err := a.store.SyncTargets(t.Context(), a.config.Allowed)
	check(t, err == nil && slices.Equal(ids, []int64{1}), "only invited and connected users should be synced")
}

func TestNextSync(t *testing.T) {
	at := time.Date(2027, 1, 1, 20, 15, 0, 0, jst)
	check(t, nextSync(at).Equal(at.Add(15*time.Minute)) && nextSync(at.Add(-time.Second)).Equal(at), "should run at 0, 15, 30 and 45")
}

// 実際に子プロセスを起動し、引数と環境変数の渡し方を確かめる
func TestRunnerCommand(t *testing.T) {
	a := newApp(t)
	a.config.DatabasePath = "/tmp/x.db"
	a.config.RunnerDir = t.TempDir()
	a.config.RunnerCommand = []string{"sh", "-c", `test "$*" = "--fresh 3 5" && test "$DATABASE_PATH" = /tmp/x.db`, "sh"}
	check(t, a.server.runner.command(t.Context(), []int64{3, 5}, true) == nil, "the command should receive the user IDs")
	check(t, a.server.runner.command(t.Context(), []int64{1}, false) != nil, "a failure should be reported")
}

func TestRequestsAreLimitedPerUser(t *testing.T) {
	a, b, _ := memberApp(t)
	calls := a.fakeSync("ok")
	r := a.server.runner
	for range requestLimit {
		a.choose(b)
		a.choose(b) // 待機中の依頼は数えない
		r.runPending(t.Context())
	}
	check(t, len(*calls) == requestLimit, "requests below the limit should run")
	resp, _ := b.do("POST", "/oshi", url.Values{"channel": {a.server.members[1].ChannelID}})
	check(t, resp.Header.Get("Location") == "/?done=later" && !r.Busy(1), "saving should not start a sync over the limit")
	settings, _ := a.store.Settings(t.Context(), 1)
	check(t, settings.Favorites[a.server.members[1].ChannelID], "favorites must still be saved")
	a.store.db.Exec("UPDATE users SET synced_at = 1")
	resp, _ = b.do("POST", "/sync", nil)
	check(t, resp.Header.Get("Location") == "/?done=limited" && !r.Busy(1), "manual sync should be limited")
	check(t, r.RequestLimited(2), "other users should not be affected")
	for i := range r.recent[1] {
		r.recent[1][i] = time.Now().Add(-requestWindow)
	}
	check(t, r.RequestLimited(1), "should work again after the window")
}

// 定期の同期が長引いていても、手動の同期はすぐに始まる
func TestManualSyncRunsDuringScheduledSync(t *testing.T) {
	a, _, _ := memberApp(t)
	r := a.server.runner
	started, finish, manual := make(chan bool), make(chan bool), make(chan bool, 1)
	r.exec = func(_ context.Context, _ []int64, fresh bool) error {
		if fresh {
			started <- true
			<-finish
		} else {
			manual <- true
		}
		return nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan bool)
	go func() { r.Loop(ctx); done <- true }()
	go func() { r.runScheduled(ctx); done <- true }()
	<-started
	check(t, !r.Busy(1), "a scheduled sync should not look like a manual one")
	r.Request(1)
	select {
	case <-manual:
	case <-time.After(5 * time.Second):
		t.Error("the manual sync had to wait")
	}
	finish <- true
	cancel()
	<-done
	<-done
}

func TestDeletedWebhookIsShown(t *testing.T) {
	a, b, _ := memberApp(t)
	u := &User{ID: 1, GoogleSub: "x"}
	a.store.AddDestination(t.Context(), u, "友だち", "https://discord.com/api/webhooks/1/x")
	a.store.db.Exec("UPDATE webhooks SET failed = 1")
	_, body := b.do("GET", "/", nil)
	check(t, strings.Contains(body, "「友だち」がDiscordで削除されたため、通知を止めています") && !strings.Contains(body, "利用中"), body)
	_, body = b.do("GET", "/notifications", nil)
	check(t, strings.Contains(body, "使えません") && !strings.Contains(body, "/notifications/1/test"), "a deleted destination can only be removed")
	a.store.RemoveDestination(t.Context(), 1, 1)
	_, body = b.do("GET", "/", nil)
	check(t, !strings.Contains(body, "通知を止めています"), "removing it should clear the warning")
}

func TestUnsentNoticesAreResentUntilTheStreamStarts(t *testing.T) {
	a, _, _ := memberApp(t)
	a.store.AddDestination(t.Context(), &User{ID: 1}, "", testWebhook)
	r, calls := a.server.runner, 0
	r.resend = func(context.Context) error { calls++; return nil }
	now := time.Now().Unix()
	for _, c := range []struct {
		name             string
		startAt, retryAt int64
		want             int
	}{
		{"sent", now + 300, 0, 0}, {"being sent", now + 300, now + 100, 0},
		{"failed", now + 300, 1, 1}, {"interrupted", now + 300, now - 1, 1}, {"already started", now - 1, 1, 0},
	} {
		calls = 0
		a.store.db.Exec("DELETE FROM soon_sent")
		a.store.db.Exec("INSERT INTO soon_sent (webhook_id, video_id, start_at, retry_at) VALUES (1, 'v', ?, ?)", c.startAt, c.retryAt)
		r.resendNotices(t.Context())
		check(t, calls == c.want, c.name)
	}
}

func TestResendCommand(t *testing.T) {
	a := newApp(t)
	a.config.RunnerDir = t.TempDir()
	a.config.RunnerCommand = []string{"sh", "-c", `test "$*" = "--resend"`, "sh"}
	check(t, a.server.runner.resend(t.Context()) == nil, "should start web_runner with --resend")
}

func TestStreamsAreGroupedByDay(t *testing.T) {
	now := time.Now()
	s := streamList{{Title: "A", StartAt: now, Live: true}, {Title: "x", StartAt: now},
		{Title: "y", StartAt: now}, {Title: "z", StartAt: now.AddDate(0, 0, 1)}}
	days := s.Days()
	check(t, len(days) == 3 && days[0].Label == "配信中" && days[0].Live && len(days[1].Streams) == 2, "live, today, tomorrow")
	at := time.Date(2027, 1, 1, 15, 30, 0, 0, time.UTC) // 日本時間では翌日の0時30分
	check(t, dayLabel(at, at.Add(-time.Hour)) == "明日 1月2日（土）" && dayLabel(at, at) == "今日 1月2日（土）" &&
		dayLabel(at, at.AddDate(0, 0, -3)) == "1月2日（土）", "labels use Japan time")
}

// 推しや配信が増えても、スマホで下のボタンが遠くならない
func TestHomeFoldsLongLists(t *testing.T) {
	a, b, _ := memberApp(t)
	var ids []string
	for _, g := range a.server.groups[:3] {
		for _, m := range g.Members {
			ids = append(ids, m.ChannelID)
		}
	}
	a.store.SaveFavorites(t.Context(), 1, ids)
	a.store.db.Exec("UPDATE users SET sync_status = 'ok', synced_at = unixepoch()")
	add := func(from, to int) string {
		for i := from; i < to; i++ {
			a.store.db.Exec("INSERT INTO streams (user_id, video_id, title, start_at, live) VALUES (1, ?, 'T', ?, 0)", i, time.Now().Add(time.Hour).Unix()+int64(i))
		}
		_, body := b.do("GET", "/", nil)
		return body
	}
	body := add(0, 3)
	check(t, !strings.Contains(body, "件を見る") && !strings.Contains(body, `class="stream folded"`), body)
	body = add(3, 10)
	check(t, strings.Contains(body, `class="fold"`) && !strings.Contains(body, "folded-wide"), "ten streams fit on a wide screen")
	body = add(10, 12)
	check(t, strings.Contains(body, `さらに<b class="lg:hidden">9</b><b class="max-lg:hidden">2</b>件を見る`) && strings.Count(body, `class="stream folded"`) == 7 && strings.Count(body, `class="stream folded folded-wide"`) == 2, body)
	shown := oshi(a.server.groups, map[string]bool{ids[0]: true})
	check(t, shown.Folded() == 0, "folded a single member")
	shown = oshi(a.server.groups, func() map[string]bool {
		v, err := a.store.Settings(t.Context(), 1)
		if err != nil {
			t.Fatal(err)
		}
		return v.Favorites
	}())
	check(t, !shown[0].Folded && shown[len(shown)-1].Folded && strings.Contains(body, fmt.Sprintf("ほか%d人を見る", shown.Folded())), body)
	order := regexp.MustCompile(`(?s)これからの配信.*<h2>推し<.*今すぐカレンダー同期.*Discord通知<.*したいことから選ぶ`)
	check(t, order.MatchString(body), "the guide comes last")
}

func TestHomeDoesNotClaimNoStreamsAfterAProblem(t *testing.T) {
	a, b, _ := memberApp(t)
	a.store.SaveFavorites(t.Context(), 1, []string{a.server.members[0].ChannelID})
	for status, none := range map[string]bool{"ok": true, "partial": false, "error": false} {
		a.store.db.Exec("UPDATE users SET sync_status = ?, synced_at = ?", status, time.Now().Unix())
		_, body := b.do("GET", "/", nil)
		check(t, strings.Contains(body, "配信予定はまだありません") == none, status)
		check(t, strings.Contains(body, "配信予定を表示できません") != none, status)
	}
}

func TestGuidesPointToExistingPlaces(t *testing.T) {
	a, b, _ := memberApp(t)
	_, home := b.do("GET", "/", nil)
	check(t, strings.Contains(home, "はじめかた") && !strings.Contains(home, "したいことから選ぶ"), "show the steps first")
	a.store.SaveFavorites(t.Context(), 1, []string{a.server.members[0].ChannelID})
	_, home = b.do("GET", "/", nil)
	check(t, !strings.Contains(home, "はじめかた") && strings.Contains(home, "したいことから選ぶ"), "then show what can be done")
	_, notifications := b.do("GET", "/notifications", nil)
	resp, help := b.do("GET", "/help", nil)
	check(t, resp.StatusCode == http.StatusOK, "help")
	links := regexp.MustCompile(`href="(?:/help)?#([a-z]+)"`)
	for _, link := range links.FindAllStringSubmatch(home+notifications+strings.ReplaceAll(help, `"#main"`, ""), -1) {
		check(t, link[1] == "main" || strings.Contains(help, `id="`+link[1]+`"`), "missing section: "+link[1])
	}
}

func TestHowLongAStreamHasBeenLive(t *testing.T) {
	now := time.Now()
	for ago, want := range map[time.Duration]string{
		20 * time.Second: "はじまったばかり", 59*time.Minute + 50*time.Second: "配信開始から59分",
		time.Hour: "配信開始から1時間0分", 27*time.Hour + 5*time.Minute: "配信開始から27時間5分",
		-time.Minute: "はじまったばかり"} {
		got := Stream{Live: true, StartedAt: now.Add(-ago)}.LiveFor(now)
		check(t, got == want, ago.String()+": "+got)
	}
	check(t, Stream{StartedAt: now}.LiveFor(now) == "" && Stream{Live: true}.LiveFor(now) == "", "only for live streams with a known start")
}
