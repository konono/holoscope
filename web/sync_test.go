package main

import (
	"context"
	"errors"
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
	b.do("POST", "/favorites", url.Values{"channel": {a.server.members[0].ChannelID}})
}

func TestSavingFavoritesStartsSync(t *testing.T) {
	a, b, _ := memberApp(t)
	calls := a.fakeSync("ok")
	a.choose(b)
	_, body := b.do("GET", "/", nil)
	check(t, strings.Contains(body, "同期しています") && strings.Contains(body, `http-equiv="refresh"`) && !strings.Contains(body, "今すぐ同期"), body)

	a.server.runner.runPending(t.Context())
	a.store.db.Exec("INSERT INTO streams VALUES (1, 'live0000000', '<b>Live</b>', 1, 1), (1, 'next0000000', 'Next', 1798801200, 0)")
	_, body = b.do("GET", "/", nil)
	check(t, len(*calls) == 1 && strings.Contains(body, "に同期しました") && strings.Contains(body, "次は") && !strings.Contains(body, `http-equiv="refresh"`), body)
	check(t, strings.Contains(body, "配信中") && strings.Contains(body, "&lt;b&gt;Live") && strings.Contains(body, "1月1日（金）</h3>") && strings.Contains(body, ">20:00<"), body)
	check(t, strings.Index(body, "Live&lt;") < strings.Index(body, ">Next<"), "live streams come first")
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
	check(t, strings.Contains(body, "の同期に失敗しました") && strings.Contains(body, "今すぐ同期"), body)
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
	check(t, strings.Contains(body, "Googleに再接続") && !strings.Contains(body, "今すぐ同期"), body)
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
	check(t, strings.Contains(body, "に同期しました"), body)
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
	resp, _ := b.do("POST", "/favorites", url.Values{"channel": {a.server.members[1].ChannelID}})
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
	a.store.db.Exec("UPDATE users SET webhook_failed = 1")
	_, body := b.do("GET", "/", nil)
	check(t, strings.Contains(body, "通知を止めています"), body)
	u := &User{ID: 1, GoogleSub: "x"}
	a.store.SaveWebhook(t.Context(), u, "https://discord.com/api/webhooks/1/x")
	_, body = b.do("GET", "/", nil)
	check(t, !strings.Contains(body, "通知を止めています"), "saving a new webhook should clear the warning")
}

func TestUnsentNoticesAreResentUntilTheStreamStarts(t *testing.T) {
	a, _, _ := memberApp(t)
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
		a.store.db.Exec("INSERT INTO soon_sent (user_id, video_id, start_at, retry_at) VALUES (1, 'v', ?, ?)", c.startAt, c.retryAt)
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
	s := SyncState{Streams: []Stream{{Title: "Ch: A", StartAt: now, Live: true}, {Title: "x", StartAt: now},
		{Title: "y", StartAt: now}, {Title: "z", StartAt: now.AddDate(0, 0, 1)}}}
	days := s.Days()
	check(t, len(days) == 3 && days[0].Label == "配信中" && days[0].Live && len(days[1].Streams) == 2, "live, today, tomorrow")
	check(t, s.Streams[0].Channel() == "Ch" && s.Streams[0].Name() == "A" && s.Streams[1].Channel() == "" && s.Streams[1].Name() == "x", "split the title")
	ambiguous := Stream{Title: "A: B: C"}
	check(t, ambiguous.Channel() == "" && ambiguous.Name() == "A: B: C", "do not guess where the channel name ends")
	at := time.Date(2027, 1, 1, 15, 30, 0, 0, time.UTC) // 日本時間では翌日の0時30分
	check(t, dayLabel(at, at.Add(-time.Hour)) == "明日 1月2日（土）" && dayLabel(at, at) == "今日 1月2日（土）" &&
		dayLabel(at, at.AddDate(0, 0, -3)) == "1月2日（土）", "labels use Japan time")
}

func TestHomeDoesNotClaimNoStreamsAfterAProblem(t *testing.T) {
	a, b, _ := memberApp(t)
	a.store.SaveFavorites(t.Context(), 1, []string{a.server.members[0].ChannelID})
	for status, none := range map[string]bool{"ok": true, "partial": false, "error": false} {
		a.store.db.Exec("UPDATE users SET sync_status = ?, synced_at = ?", status, time.Now().Unix())
		_, body := b.do("GET", "/", nil)
		check(t, strings.Contains(body, "配信予定はありません") == none, status)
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
