package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBackupsAreMadeDailyAndExpire(t *testing.T) {
	a, _, _ := memberApp(t)
	dir := filepath.Join(t.TempDir(), "backups")
	start := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	keep := func(after time.Duration) []backup {
		t.Helper()
		if err := a.store.KeepBackups(t.Context(), dir, start.Add(after)); err != nil {
			t.Fatal(err)
		}
		backups, _ := listBackups(dir)
		return backups
	}
	check(t, len(keep(0)) == 1 && len(keep(23*time.Hour)) == 1 && len(keep(24*time.Hour)) == 2, "one backup a day")
	other := filepath.Join(dir, "notes.txt")
	os.WriteFile(other, nil, 0o600)
	for hour := 25; hour <= 24*20; hour++ {
		keep(time.Duration(hour) * time.Hour)
	}
	backups := keep(24 * 20 * time.Hour)
	check(t, len(backups) == 7 && start.Add(24*20*time.Hour).Sub(backups[0].at) < backupLifetime, "old backups should be deleted")
	_, err := os.Stat(other)
	check(t, err == nil, "other files must be kept")
	backups = keep(24 * 60 * time.Hour)
	check(t, len(backups) == 1 && backups[0].at.Equal(start.Add(24*60*time.Hour)), "the newest backup should remain")
}

func TestExpiredBackupsAreDeletedEvenIfBackupsFail(t *testing.T) {
	a, _, _ := memberApp(t)
	dir, now := t.TempDir(), time.Now().UTC().Truncate(time.Second)
	create := func(age time.Duration, suffix string) string {
		path := filepath.Join(dir, now.Add(-age).Format(backupLayout)+suffix)
		os.WriteFile(path, nil, 0o600)
		return path
	}
	exists := func(path string) bool { _, err := os.Stat(path); return err == nil }
	expired, recent := create(backupLifetime, backupSuffix), create(backupLifetime-time.Hour, backupSuffix)
	// 異常終了で残ったものと、別のプロセスが作成中のもの
	crashed, running := create(3*time.Hour, partialSuffix), create(time.Minute, partialSuffix)

	a.store.Close()
	check(t, a.store.KeepBackups(t.Context(), dir, now) != nil, "the failure should be reported")
	check(t, !exists(expired) && exists(recent), "expired backups must be deleted")
	check(t, !exists(crashed) && exists(running), "only abandoned partial files must be deleted")
	check(t, a.store.KeepBackups(t.Context(), dir, now.Add(time.Hour)) != nil && !exists(recent), "the last backup also expires")
}

func TestBackupCanBeRestored(t *testing.T) {
	a, b, _ := memberApp(t)
	b.do("POST", "/notifications", map[string][]string{"webhook": {testWebhook}})
	dir := t.TempDir()
	check(t, a.store.KeepBackups(t.Context(), dir, time.Now()) == nil, "should back up")
	// バックアップの後の変更は含まれない
	a.store.DeleteUser(t.Context(), 1)
	backups, _ := listBackups(dir)
	info, _ := os.Stat(backups[0].path)
	check(t, info.Mode().Perm() == 0o600, "only the owner may read a backup")

	restored, err := OpenStore(backups[0].path, a.server.box)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	var sub string
	restored.db.QueryRow("SELECT google_sub FROM users WHERE id = 1").Scan(&sub)
	webhook, err := restored.Webhook(t.Context(), &User{ID: 1, GoogleSub: sub}, 1)
	check(t, err == nil && webhook == testWebhook, "encrypted values should be readable after a restore")
}

func TestFailedBackupIsReportedAndLeavesNothing(t *testing.T) {
	a, _, d := memberApp(t)
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	check(t, a.store.KeepBackups(ctx, dir, time.Now()) != nil, "should fail")
	entries, _ := os.ReadDir(dir)
	check(t, len(entries) == 0, "no partial file should remain")

	file := filepath.Join(dir, "file")
	os.WriteFile(file, nil, 0o600)
	alerts := testAlerter(d)
	ctx, cancel = context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	a.store.BackupLoop(ctx, file, alerts)
	check(t, len(d.sent) == 1 && strings.Contains(d.sent[0], "バックアップに失敗"), "the operator should be told")
}

func testAlerter(d *fakeDiscord) *Alerter {
	alerts := NewAlerter(testWebhook)
	alerts.client.Transport = d
	return alerts
}

func TestAlerts(t *testing.T) {
	d := &fakeDiscord{status: 204}
	a, ctx := testAlerter(d), t.Context()
	report := func(text string) int { a.Report(ctx, "同期", text, 2); return len(d.sent) }
	check(t, report("x") == 0 && report("") == 0 && report("x") == 0, "one failure should be ignored")
	d.status = 500
	report("x")
	d.sent, d.status = nil, 204
	check(t, report("x") == 1 && strings.Contains(d.sent[0], "異常"), "an alert that could not be sent is sent again")
	check(t, report("x") == 1, "the same problem is not repeated at once")
	a.problems["同期"].sentAt = time.Now().Add(-alertRepeat)
	check(t, report("x") == 2, "a lasting problem is repeated every day")
	check(t, report("") == 3 && strings.Contains(d.sent[2], "復旧") && report("") == 3, "recovery is sent once")
	NewAlerter("").Report(ctx, "同期", "x", 1)
}

func TestScheduledSyncFailuresAreReported(t *testing.T) {
	a, _, d := memberApp(t)
	r := a.server.runner
	r.alerts = testAlerter(d)
	var result error
	status := "ok"
	r.exec = func(context.Context, []int64, bool) error {
		a.store.db.Exec("UPDATE users SET sync_status = ?, synced_at = ?", status, time.Now().Unix())
		return result
	}
	r.runScheduled(t.Context())
	status = "error"
	r.runScheduled(t.Context())
	check(t, len(d.sent) == 0, "one failure should be ignored")
	status, result = "ok", errors.New("exit status 1")
	r.runScheduled(t.Context())
	check(t, len(d.sent) == 1 && strings.Contains(d.sent[0], "自動の同期に続けて失敗"), "repeated failures should be reported")
	result = nil
	r.runScheduled(t.Context())
	check(t, len(d.sent) == 2 && strings.Contains(d.sent[1], "復旧"), "recovery should be reported")

	// 10人中1人だけの失敗では知らせない
	start := time.Now()
	a.store.db.Exec("UPDATE users SET sync_status = 'error', synced_at = ?", start.Unix())
	check(t, r.checkErrors(t.Context(), 10, start) == nil && r.checkErrors(t.Context(), 2, start) != nil, "half of the users")
}

func TestLegalPages(t *testing.T) {
	a := newApp(t)
	b := a.browser()
	_, body := b.do("GET", "/", nil)
	check(t, strings.Contains(body, `href="/terms"`) && strings.Contains(body, `href="/policy"`), "the top page should link to both")
	for _, path := range []string{"/terms", "/policy"} {
		resp, body := b.do("GET", path, nil)
		check(t, resp.StatusCode == 200 && strings.Contains(body, "招待した運営者") && strings.Contains(body, "</html>"), path)
	}
	a.config.ContactURL = "https://example.com/contact"
	_, contact := a.browser().do("GET", "/terms", nil)
	check(t, strings.Contains(contact, `href="https://example.com/contact" target="_blank" rel="noreferrer"`), "a contact page opens in a new tab")
	a.config.ContactURL = "mailto:help@example.com"
	_, contact = a.browser().do("GET", "/terms", nil)
	check(t, strings.Contains(contact, `href="mailto:help@example.com">`), "a mail link must not leave an empty tab")
	_, body = b.do("GET", "/policy", nil)
	check(t, strings.Contains(body, `href="mailto:help@example.com"`), body)
}

func TestScheduledSyncRunsWithoutUsers(t *testing.T) {
	a := newApp(t)
	calls := a.fakeSync("ok")
	a.server.runner.runScheduled(t.Context())
	check(t, len(*calls) == 1 && len((*calls)[0]) == 0, "every broadcast must be recorded even if nobody needs a sync")
	a.server.runner.runPending(t.Context())
	check(t, len(*calls) == 1, "a manual sync without users should do nothing")
}

func TestBackupsLeaveOutNumbersThatExpireSoon(t *testing.T) {
	a := newApp(t)
	now := time.Now()
	left := func(days int) (n int) {
		a.store.statsLifetime = time.Duration(days) * 24 * time.Hour
		dir := t.TempDir()
		if err := a.store.KeepBackups(t.Context(), dir, now); err != nil {
			t.Fatal(err)
		}
		backups, _ := listBackups(dir)
		saved, err := OpenStore(backups[0].path, a.server.box)
		if err != nil {
			t.Fatal(err)
		}
		defer saved.Close()
		var states string
		saved.db.QueryRow("SELECT group_concat(key) FROM runner_state").Scan(&states)
		check(t, states == "quota", "the last results also contain numbers: "+states)
		saved.db.QueryRow("SELECT (SELECT count(*) FROM viewers) + (SELECT count(*) FROM subscribers) + (SELECT count(*) FROM exact_times)").Scan(&n)
		return n
	}
	for _, days := range []int{1, 21, 23} {
		at := now.AddDate(0, 0, -days).Unix()
		a.store.db.Exec("INSERT INTO viewers VALUES ('v', ?, 'UC', 1)", at)
		a.store.db.Exec("INSERT INTO subscribers VALUES ('UC', ?, ?, 1)", days, at)
		a.store.db.Exec("INSERT INTO exact_times VALUES (?, 1, 0, ?)", days, at)
	}
	a.store.db.Exec("INSERT OR REPLACE INTO runner_state VALUES ('quota', '{}'), ('snapshot', '{}'), ('catalog', '{}')")
	check(t, left(29) == 6, "a backup is kept for 7 days, so 22-day-old numbers would become too old")
	check(t, left(100) == 9 && left(5) == 0, "the setting should be respected")
	check(t, a.count("viewers") == 3, "the database itself must not change")
}

func TestPlainHTTPIsSentToHTTPS(t *testing.T) {
	get := func(base, proto, path string) *http.Response {
		a := newApp(t)
		a.config.BaseURL, _ = url.Parse(base)
		r := httptest.NewRequest("GET", path, nil)
		r.Host = "other.example"
		if proto != "" {
			r.Header.Set("X-Forwarded-Proto", proto)
		}
		w := httptest.NewRecorder()
		a.Config.Handler.ServeHTTP(w, r)
		return w.Result()
	}
	for path, want := range map[string]string{
		"/help?a=1&b=2":  "https://holosco.pe/help?a=1&b=2",
		"//evil.example": "https://holosco.pe//evil.example",
		"/a%2Fb":         "https://holosco.pe/a%2Fb",
	} {
		resp := get("https://holosco.pe", "http", path)
		check(t, resp.StatusCode == 308 && resp.Header.Get("Location") == want, resp.Header.Get("Location"))
	}
	// プロキシ経由の https と、コンテナの中からの確認は、そのまま通す
	for _, proto := range []string{"https", ""} {
		resp := get("https://holosco.pe", proto, "/healthz")
		check(t, resp.StatusCode == 200 && resp.Header.Get("Strict-Transport-Security") != "", proto)
	}
	resp := get("http://localhost:8080", "http", "/healthz")
	check(t, resp.StatusCode == 200 && resp.Header.Get("Strict-Transport-Security") == "", "local use over http must keep working")
}
