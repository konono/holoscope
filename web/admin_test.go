package main

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

// addUser は、管理される側の利用者を作り、ID を返す
func (a *app) addUser(email, calendarID string) *User {
	a.t.Helper()
	u, err := a.store.SaveLogin(context.Background(), "sub-"+email, email, "refresh-"+email)
	if err != nil {
		a.t.Fatal(err)
	}
	if _, err := a.store.db.Exec("UPDATE users SET calendar_id = ? WHERE id = ?", calendarID, u.ID); err != nil {
		a.t.Fatal(err)
	}
	return u
}

// admin は、管理者としてログインしたブラウザを返す
func (a *app) admin() *browser {
	a.t.Helper()
	b := a.browser()
	b.login()
	var email string
	if err := a.store.db.QueryRow("SELECT email FROM users ORDER BY id DESC LIMIT 1").Scan(&email); err != nil {
		a.t.Fatal(err)
	}
	a.config.AdminEmails = map[string]bool{strings.ToLower(email): true}
	return b
}

func TestAdminIsHiddenFromOthers(t *testing.T) {
	a := newApp(t)
	paths := [][2]string{{"GET", "/admin"}, {"GET", "/admin/users"}, {"GET", "/admin/users/1"}, {"GET", "/admin/invites"}, {"GET", "/admin/logs"},
		{"POST", "/admin/announcement"}, {"POST", "/admin/backup"}, {"POST", "/admin/alert"}, {"POST", "/admin/users/1/sync"},
		{"POST", "/admin/users/1/block"}, {"POST", "/admin/users/1/unblock"}, {"POST", "/admin/users/1/delete"},
		{"POST", "/admin/invites"}, {"POST", "/admin/invites/remove"}}
	b := a.browser()
	for _, p := range paths {
		resp, _ := b.do(p[0], p[1], nil)
		check(t, resp.StatusCode == 303 && resp.Header.Get("Location") == "/", "visitors should be sent to the top page: "+p[1])
	}
	_, home := b.login()
	_, home = b.do("GET", "/", nil)
	check(t, !strings.Contains(home, `href="/admin"`), "users should not see the link")
	for _, p := range paths {
		resp, _ := b.do(p[0], p[1], url.Values{"confirm": {"1"}, "text": {"x"}, "email": {"x@example.com"}})
		check(t, resp.StatusCode == 404, "users should get 404: "+p[0]+" "+p[1])
	}
	check(t, a.count("users") == 1 && a.count("invites") == 0 && a.count("settings") == 0, "nothing should change")
}

func TestAdminPages(t *testing.T) {
	a := newApp(t)
	b := a.admin()
	u := a.addUser("other@example.com", "cal")
	a.store.db.Exec("UPDATE users SET sync_status = 'error', synced_at = ? WHERE id = ?", time.Now().Unix(), u.ID)
	check(t, a.store.SaveFavorites(context.Background(), u.ID, []string{a.server.members[0].ChannelID}) == nil, "save favorites")
	check(t, a.store.SaveRun(context.Background(), time.Now().Add(-time.Second), true, 2, false) == nil, "save a run")

	_, body := b.do("GET", "/", nil)
	check(t, strings.Contains(body, `href="/admin"`), "the admin should see the link")
	resp, body := b.do("GET", "/admin", nil)
	check(t, resp.StatusCode == 200, "admin home")
	for _, want := range []string{"<dt>登録者</dt><dd>2</dd>", "<dt>同期に問題あり</dt><dd>1</dd>", "自動", a.server.members[0].Name + "（1人）"} {
		check(t, strings.Contains(body, want), "admin home should show "+want)
	}
	_, body = b.do("GET", "/admin/users?q=OTHER", nil)
	check(t, strings.Contains(body, "other@example.com") && strings.Count(body, "<tr><td>") == 1, "search should ignore case")
	_, body = b.do("GET", "/admin/users?filter=problem&page=0", nil)
	check(t, strings.Count(body, "<tr><td>") == 1 && strings.Contains(body, "失敗"), "filter by problem")
	_, body = b.do("GET", "/admin/users?filter=blocked&q=%25", nil)
	check(t, strings.Contains(body, "該当する利用者はいません"), "no match")
	resp, body = b.do("GET", userPath(&adminUser{User: *u}), nil)
	check(t, resp.StatusCode == 200 && !strings.Contains(body, "refresh-"), "user page must not show tokens")
	for _, path := range []string{"/admin/users/999", "/admin/users/x"} {
		resp, _ = b.do("GET", path, nil)
		check(t, resp.StatusCode == 404, "unknown user")
	}
	for range usersPerPage {
		a.addUser(time.Now().Format("150405.000000000")+"@example.com", "")
	}
	_, body = b.do("GET", "/admin/users", nil)
	check(t, strings.Count(body, "<tr><td>") == usersPerPage && strings.Contains(body, "次へ") && !strings.Contains(body, "前へ"), "first page")
	_, body = b.do("GET", "/admin/users?page=2", nil)
	check(t, strings.Count(body, "<tr><td>") == 2 && strings.Contains(body, "前へ") && !strings.Contains(body, "次へ"), "last page")
}

func TestAdminBlocksAndUnblocks(t *testing.T) {
	a := newApp(t)
	ctx := context.Background()
	other := a.browser()
	other.login()
	u := &User{}
	if err := a.store.db.QueryRow("SELECT id, email FROM users").Scan(&u.ID, &u.Email); err != nil {
		t.Fatal(err)
	}
	a.store.db.Exec("UPDATE users SET calendar_id = 'cal' WHERE id = ?", u.ID)
	admin := a.addUser("boss@example.com", "")
	a.config.AdminEmails = map[string]bool{"boss@example.com": true}
	check(t, a.store.CreateSession(ctx, "boss", admin.ID) == nil, "session")
	b := a.browser()
	do := func(method, path string) string {
		resp, _ := b.do(method, path, url.Values{"confirm": {"1"}}, "Cookie", sessionCookie+"=boss")
		return resp.Header.Get("Location")
	}
	path, adminPath := userPath(&adminUser{User: *u}), userPath(&adminUser{User: *admin})

	check(t, do("POST", path+"/block") == path+"?done=blocked", "block")
	_, body := other.do("GET", "/", nil)
	check(t, !strings.Contains(body, u.Email), "a blocked user should be logged out")
	ids, err := a.store.SyncTargets(ctx, a.config.Allowed)
	check(t, err == nil && len(ids) == 0, "a blocked user should not be synced")
	resp, body := other.login()
	check(t, resp.StatusCode == 403 && strings.Contains(body, "停止されています"), "a blocked user should not log in")
	check(t, do("POST", path+"/sync") == path+"?done=not-synced", "a blocked user cannot be synced by hand")

	check(t, do("POST", path+"/unblock") == path+"?done=unblocked", "unblock")
	ids, _ = a.store.SyncTargets(ctx, a.config.Allowed)
	check(t, len(ids) == 1, "sync should start again")
	resp, _ = other.login()
	check(t, resp.StatusCode == 303, "login should work again")

	for _, action := range []string{"/block", "/delete"} {
		check(t, do("POST", adminPath+action) == adminPath+"?done=is-admin", "admins are protected: "+action)
	}
	resp, _ = b.do("POST", path+"/delete", nil, "Cookie", sessionCookie+"=boss")
	check(t, resp.Header.Get("Location") == path+"?done=unconfirmed" && a.count("users") == 2, "deleting needs a confirmation")
	check(t, do("POST", path+"/delete") == "/admin/users?done=deleted" && a.count("users") == 1, "delete")
}

func TestInvitesFromTheScreen(t *testing.T) {
	a := newApp(t)
	b := a.admin()
	ctx := context.Background()
	u := a.addUser("New@Example.com", "cal")
	targets := func() int {
		ids, err := a.store.SyncTargets(ctx, a.config.Allowed)
		check(t, err == nil, "sync targets")
		return len(ids)
	}
	before := targets()
	for _, bad := range []string{"", "x", "a b@example.com", "Name <a@example.com>", "a@example.com\nb@example.com"} {
		resp, _ := b.do("POST", "/admin/invites", url.Values{"email": {bad}})
		check(t, resp.Header.Get("Location") == "/admin/invites?done=bad-email", "should refuse "+bad)
	}
	for range 2 {
		resp, _ := b.do("POST", "/admin/invites", url.Values{"email": {" NEW@example.com "}})
		check(t, resp.Header.Get("Location") == "/admin/invites?done=invited", "invite")
	}
	ok, err := a.server.allowed(ctx, "neW@example.com")
	check(t, err == nil && ok && a.count("invites") == 1 && targets() == before+1, "invited users can log in and are synced")
	_, body := b.do("GET", "/admin/invites", nil)
	check(t, strings.Contains(body, userPath(&adminUser{User: *u})) && strings.Contains(body, "登録済み"), "list invites")
	b.do("POST", "/admin/invites/remove", url.Values{"email": {"new@example.com"}})
	ok, _ = a.server.allowed(ctx, "new@example.com")
	check(t, !ok && targets() == before && a.count("users") == 2, "removing an invite keeps the data")
}

func TestAnnouncement(t *testing.T) {
	a := newApp(t)
	b, visitor := a.admin(), a.browser()
	b.do("POST", "/admin/announcement", url.Values{"text": {"<b>今夜</b>メンテナンス"}})
	_, body := visitor.do("GET", "/", nil)
	check(t, strings.Contains(body, "&lt;b&gt;今夜&lt;/b&gt;メンテナンス"), "everyone should see it, escaped")
	resp, _ := b.do("POST", "/admin/announcement", url.Values{"text": {strings.Repeat("あ", announcementMax+1)}})
	check(t, resp.Header.Get("Location") == "/admin?done=too-long", "too long")
	b.do("POST", "/admin/announcement", url.Values{"text": {" "}})
	_, body = visitor.do("GET", "/", nil)
	check(t, !strings.Contains(body, "announcement"), "an empty text removes it")
}

func TestAdminBackupAndRuns(t *testing.T) {
	a := newApp(t)
	a.config.BackupDir = t.TempDir()
	b := a.admin()
	resp, _ := b.do("POST", "/admin/backup", nil)
	files, _ := os.ReadDir(a.config.BackupDir)
	check(t, resp.Header.Get("Location") == "/admin?done=backup" && len(files) == 1, "backup")
	resp, _ = b.do("POST", "/admin/alert", nil)
	check(t, resp.Header.Get("Location") == "/admin?done=alert-absent", "no alert webhook")
	for range keptRuns + 5 {
		if err := a.store.SaveRun(context.Background(), time.Now(), false, 1, true); err != nil {
			t.Fatal(err)
		}
	}
	check(t, a.count("sync_runs") == keptRuns, "old runs should be removed")
}

func TestAdminConfig(t *testing.T) {
	c := &Config{AdminEmails: map[string]bool{"boss@example.com": true}, AllowAll: true}
	check(t, strings.Join(c.FixedEmails(), ",") == "boss@example.com", "fixed emails without an allow list")
	check(t, (&Config{AdminEmails: c.AdminEmails}).Allowed("Boss@example.com"), "admins are always allowed")
}
