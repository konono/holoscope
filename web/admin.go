package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/mail"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // YouTube の利用枠の日付を、どの環境でも太平洋時間で計算する
	"unicode/utf8"

	"github.com/labstack/echo/v5"
)

const (
	usersPerPage    = 50
	shownRuns       = 10
	keptRuns        = 500
	popularMembers  = 10
	youtubeQuota    = 10000
	announcementMax = 500
)

// version は、イメージを作る時に埋め込む
var version = ""

var startedAt = time.Now()

func appVersion() string {
	if version != "" {
		return version
	}
	if info, ok := debug.ReadBuildInfo(); ok {
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" && len(setting.Value) >= 7 {
				return setting.Value[:7]
			}
		}
	}
	return "開発版"
}

func formatTime(unix int64) string {
	if unix == 0 {
		return "なし"
	}
	return time.Unix(unix, 0).In(jst).Format("2006/01/02 15:04")
}

// Announcement は、全ページの上に出すお知らせ。なければ空
func (s *Store) Announcement(ctx context.Context) (text string, err error) {
	err = s.db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key = 'announcement'").Scan(&text)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return text, err
}

func (s *Store) SaveAnnouncement(ctx context.Context, text string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO settings (key, value) VALUES ('announcement', ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, text)
	return err
}

// Invited は、画面から招待した人なら true を返す
func (s *Store) Invited(ctx context.Context, email string) (found bool, err error) {
	err = s.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM invites WHERE email = ?)", email).Scan(&found)
	return found, err
}

func (s *Store) AddInvite(ctx context.Context, email string) error {
	_, err := s.db.ExecContext(ctx, "INSERT OR IGNORE INTO invites (email, created_at) VALUES (?, ?)",
		email, time.Now().Unix())
	return err
}

func (s *Store) RemoveInvite(ctx context.Context, email string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM invites WHERE email = ?", email)
	return err
}

type invite struct {
	Email   string
	AddedAt string
	// UserID は、すでに登録していればその ID。なければ0
	UserID int64
}

func (s *Store) Invites(ctx context.Context) ([]invite, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT email, created_at, coalesce((SELECT min(id) FROM users WHERE users.email = invites.email COLLATE NOCASE), 0)
		FROM invites ORDER BY email`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var invites []invite
	for rows.Next() {
		var i invite
		var at int64
		if err := rows.Scan(&i.Email, &at, &i.UserID); err != nil {
			return nil, err
		}
		i.AddedAt = formatTime(at)
		invites = append(invites, i)
	}
	return invites, rows.Err()
}

// SetBlocked は利用を停止または再開する。停止すると、ログイン中の画面も使えなくなる
func (s *Store) SetBlocked(ctx context.Context, userID int64, blocked bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "UPDATE users SET blocked = ? WHERE id = ?", blocked, userID); err != nil {
		return err
	}
	if blocked {
		if _, err := tx.ExecContext(ctx, "DELETE FROM sessions WHERE user_id = ?", userID); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) Blocked(ctx context.Context, sub string) (blocked bool, err error) {
	err = s.db.QueryRowContext(ctx,
		"SELECT EXISTS (SELECT 1 FROM users WHERE google_sub = ? AND blocked)", sub).Scan(&blocked)
	return blocked, err
}

type adminUser struct {
	User
	Status, CreatedAt, LastLogin, SyncedAt string
	Favorites                              int
	Webhook, Blocked, Invited, Problem     bool
}

var syncLabels = map[string]string{"": "未同期", "ok": "正常", "partial": "一部を反映できず", "error": "失敗",
	syncDisconnected: "連携切れ", syncCalendarMissing: "カレンダーなし"}

const adminUserColumns = `id, google_sub, email, calendar_id, sync_status, synced_at, created_at, last_login_at, blocked,
	EXISTS (SELECT 1 FROM webhooks WHERE user_id = users.id AND NOT failed), (SELECT count(*) FROM favorites WHERE user_id = users.id),
	EXISTS (SELECT 1 FROM invites WHERE invites.email = users.email)`

func (s *Server) scanAdminUser(scan func(...any) error) (*adminUser, error) {
	u := &adminUser{}
	var synced, created, login int64
	var invited bool
	if err := scan(&u.ID, &u.GoogleSub, &u.Email, &u.CalendarID, &u.Status, &synced, &created, &login, &u.Blocked,
		&u.Webhook, &u.Favorites, &invited); err != nil {
		return nil, err
	}
	u.SyncedAt, u.CreatedAt, u.LastLogin = formatTime(synced), formatTime(created), formatTime(login)
	u.Admin = s.config.AdminEmails[strings.ToLower(u.Email)]
	u.Invited = invited || s.config.Allowed(u.Email)
	u.Problem = u.Blocked || !u.Invited || u.Status != "" && u.Status != "ok"
	switch label, known := syncLabels[u.Status]; {
	case u.Blocked:
		u.Status = "停止中"
	case !u.Invited:
		u.Status = "招待なし"
	case known:
		u.Status = label
	}
	return u, nil
}

// listUsers は1ページ分と、次のページがあるかを返す
func (s *Server) listUsers(ctx context.Context, query, filter string, number int) ([]*adminUser, bool, error) {
	where, args := "instr(lower(email), lower(?)) > 0", []any{query}
	switch filter {
	case "problem":
		where += " AND sync_status NOT IN ('', 'ok')"
	case "blocked":
		where += " AND blocked"
	}
	rows, err := s.store.db.QueryContext(ctx,
		"SELECT "+adminUserColumns+" FROM users WHERE "+where+" ORDER BY id DESC LIMIT ? OFFSET ?",
		append(args, usersPerPage+1, (number-1)*usersPerPage)...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var users []*adminUser
	for rows.Next() {
		u, err := s.scanAdminUser(rows.Scan)
		if err != nil {
			return nil, false, err
		}
		users = append(users, u)
	}
	if len(users) > usersPerPage {
		return users[:usersPerPage], true, rows.Err()
	}
	return users, false, rows.Err()
}

type syncRun struct {
	StartedAt, Kind, Duration string
	Users, Failed             int
	Crashed                   bool
}

// SaveRun は同期の実績を残す。crashed は、web_runner が正常に終わらなかった場合
func (s *Store) SaveRun(ctx context.Context, start time.Time, scheduled bool, users int, crashed bool) error {
	failed, err := s.CountSyncErrors(ctx, start)
	if err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO sync_runs (started_at, duration_ms, scheduled, users, failed, crashed) VALUES (?, ?, ?, ?, ?, ?)`,
		start.Unix(), time.Since(start).Milliseconds(), scheduled, users, min(failed, users), crashed); err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, "DELETE FROM sync_runs WHERE id <= (SELECT max(id) FROM sync_runs) - ?", keptRuns)
	return err
}

func (s *Store) Runs(ctx context.Context) ([]syncRun, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT started_at, duration_ms, scheduled, users, failed, crashed FROM sync_runs ORDER BY id DESC LIMIT ?`, shownRuns)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var runs []syncRun
	for rows.Next() {
		var r syncRun
		var at, ms int64
		var scheduled bool
		if err := rows.Scan(&at, &ms, &scheduled, &r.Users, &r.Failed, &r.Crashed); err != nil {
			return nil, err
		}
		r.StartedAt, r.Duration, r.Kind = formatTime(at), fmt.Sprintf("%.1f秒", float64(ms)/1000), "手動"
		if scheduled {
			r.Kind = "自動"
		}
		runs = append(runs, r)
	}
	return runs, rows.Err()
}

type userCounts struct{ Total, New, OK, Failing, Disconnected, NoCalendar, Blocked, Webhook int }

func (s *Store) UserCounts(ctx context.Context) (c userCounts, err error) {
	err = s.db.QueryRowContext(ctx, `
		SELECT count(*), count(*) FILTER (WHERE created_at >= ?),
			count(*) FILTER (WHERE NOT blocked AND sync_status = 'ok'),
			count(*) FILTER (WHERE NOT blocked AND sync_status IN ('partial', 'error')),
			count(*) FILTER (WHERE NOT blocked AND sync_status = ?),
			count(*) FILTER (WHERE NOT blocked AND (calendar_id = '' OR sync_status = ?)),
			count(*) FILTER (WHERE blocked),
			count(*) FILTER (WHERE EXISTS (SELECT 1 FROM webhooks WHERE user_id = users.id AND NOT failed))
		FROM users`, time.Now().Add(-7*24*time.Hour).Unix(), syncDisconnected, syncCalendarMissing).
		Scan(&c.Total, &c.New, &c.OK, &c.Failing, &c.Disconnected, &c.NoCalendar, &c.Blocked, &c.Webhook)
	return c, err
}

type popularMember struct {
	Name  string
	Users int
}

func (s *Server) popular(ctx context.Context) ([]popularMember, error) {
	rows, err := s.store.db.QueryContext(ctx, `
		SELECT channel_id, count(*) FROM favorites GROUP BY channel_id ORDER BY count(*) DESC, channel_id LIMIT ?`, popularMembers)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := map[string]string{}
	for _, m := range s.members {
		names[m.ChannelID] = m.Name
	}
	var popular []popularMember
	for rows.Next() {
		var id string
		var p popularMember
		if err := rows.Scan(&id, &p.Users); err != nil {
			return nil, err
		}
		if p.Name = names[id]; p.Name == "" {
			p.Name = "一覧にないメンバー"
		}
		popular = append(popular, p)
	}
	return popular, rows.Err()
}

// runnerState は、web_runner が保存した状態を読む。まだなければ v を変えない
func (s *Store) runnerState(ctx context.Context, key string, v any) error {
	var value string
	err := s.db.QueryRowContext(ctx, "SELECT value FROM runner_state WHERE key = ?", key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal([]byte(value), v)
}

type systemInfo struct {
	Version, StartedAt, NextSync, LastBackup, DatabaseSize string
	QuotaUsed, QuotaLimit                                  int
	HoloduleHealthy, Alerts                                bool
}

func (s *Server) system(ctx context.Context) (*systemInfo, error) {
	info := &systemInfo{Version: appVersion(), StartedAt: formatTime(startedAt.Unix()), LastBackup: "なし",
		NextSync: nextSync(time.Now()).In(jst).Format("15:04"), QuotaLimit: youtubeQuota, Alerts: s.config.AlertWebhook != ""}
	var quota struct {
		Day   string
		Units int
	}
	health := struct{ Healthy bool }{true}
	if err := errors.Join(s.store.runnerState(ctx, "quota", &quota), s.store.runnerState(ctx, "health", &health)); err != nil {
		return nil, err
	}
	info.HoloduleHealthy = health.Healthy
	pacific, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		return nil, err
	}
	if quota.Day == time.Now().In(pacific).Format(time.DateOnly) {
		info.QuotaUsed = quota.Units
	}
	if backups, err := listBackups(s.config.BackupDir); err == nil && len(backups) > 0 {
		info.LastBackup = formatTime(backups[len(backups)-1].at.Unix())
	}
	var size int64
	for _, suffix := range []string{"", "-wal"} {
		if file, err := os.Stat(s.config.DatabasePath + suffix); err == nil {
			size += file.Size()
		}
	}
	info.DatabaseSize = fmt.Sprintf("%.1f MB", float64(size)/(1<<20))
	return info, nil
}

type adminPage struct {
	page
	Notice string
	// Tab は、選択中の画面
	Tab string

	Counts  userCounts
	System  *systemInfo
	Runs    []syncRun
	Popular []popularMember

	Users                []*adminUser
	Query, Filter        string
	Previous, Next       string
	Target               *adminUser
	Invites              []invite
	FixedInvites         []string
	OpenToAll            bool
	Logs                 []logEntry
	LogEntries           int
	OnlyProblems         bool
	CurrentAnnouncement  string
	AnnouncementMaxRunes int
}

var adminNotices = map[string]string{
	"synced":    "同期を依頼しました。結果は少し後に反映されます。",
	"blocked":   "利用を停止しました。",
	"unblocked": "利用を再開しました。",
	"deleted":   "利用者を削除しました。",
	"invited":   "招待しました。本人にこのサイトのURLを伝えてください。",
	"uninvited": "招待を取り消しました。",
	"announced": "お知らせを保存しました。",
	"backup":    "バックアップを作成しました。",
	"alert":     "テスト通知を送りました。Discordを確認してください。",
}

// 頼まれたことができなかった時
var adminErrors = map[string]string{
	"unreachable":  "失敗しました。サーバーのログを確認してください。",
	"no-google":    "Googleに接続できず、削除できませんでした。時間をおいてもう一度お試しください。",
	"not-synced":   "この利用者は、今は同期できません。",
	"bad-email":    "メールアドレスの形が正しくありません。",
	"too-long":     "お知らせが長すぎます。",
	"unconfirmed":  "削除するには、確認のチェックを入れてください。",
	"is-admin":     "管理者は停止も削除もできません。先に設定のADMIN_EMAILSから外してください。",
	"alert-absent": "ALERT_WEBHOOK_URLが設定されていません。",
}

func (s *Server) requireAdmin(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		// 管理画面があることを、管理者以外には見せない
		if !c.Get("user").(*User).Admin {
			return echo.ErrNotFound
		}
		return next(c)
	}
}

func (s *Server) renderAdmin(c *echo.Context, name, title string, p adminPage) error {
	p.page = page{Title: title, User: c.Get("user").(*User), Message: adminErrors[c.QueryParam("done")]}
	p.Notice = adminNotices[c.QueryParam("done")]
	return c.Render(http.StatusOK, name, p)
}

func (s *Server) adminHome(c *echo.Context) error {
	ctx := c.Request().Context()
	p := adminPage{Tab: "home", AnnouncementMaxRunes: announcementMax}
	var errs [5]error
	p.Counts, errs[0] = s.store.UserCounts(ctx)
	p.System, errs[1] = s.system(ctx)
	p.Runs, errs[2] = s.store.Runs(ctx)
	p.Popular, errs[3] = s.popular(ctx)
	p.CurrentAnnouncement, errs[4] = s.store.Announcement(ctx)
	if err := errors.Join(errs[:]...); err != nil {
		return err
	}
	return s.renderAdmin(c, "admin.html", "管理", p)
}

func (s *Server) adminUsers(c *echo.Context) error {
	p := adminPage{Tab: "users", Query: strings.TrimSpace(c.QueryParam("q")), Filter: c.QueryParam("filter")}
	number, err := strconv.Atoi(c.QueryParam("page"))
	if err != nil || number < 1 || number > 1_000_000 {
		number = 1
	}
	users, more, err := s.listUsers(c.Request().Context(), p.Query, p.Filter, number)
	if err != nil {
		return err
	}
	link := func(n int) string {
		return "/admin/users?" + url.Values{"q": {p.Query}, "filter": {p.Filter}, "page": {strconv.Itoa(n)}}.Encode()
	}
	if p.Users = users; more {
		p.Next = link(number + 1)
	}
	if number > 1 {
		p.Previous = link(number - 1)
	}
	return s.renderAdmin(c, "admin_users.html", "利用者", p)
}

// target は、URL で指定された利用者を返す
func (s *Server) target(c *echo.Context) (*adminUser, error) {
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil {
		return nil, echo.ErrNotFound
	}
	u, err := s.scanAdminUser(s.store.db.QueryRowContext(c.Request().Context(),
		"SELECT "+adminUserColumns+" FROM users WHERE id = ?", id).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, echo.ErrNotFound
	}
	return u, err
}

func (s *Server) adminUser(c *echo.Context) error {
	u, err := s.target(c)
	if err != nil {
		return err
	}
	return s.renderAdmin(c, "admin_user.html", "利用者の詳細", adminPage{Tab: "users", Target: u})
}

// adminDone は操作を記録し、結果を示す画面へ戻す
func adminDone(c *echo.Context, path, result string, target int64) error {
	slog.Info("admin action", "admin", c.Get("user").(*User).ID, "path", c.Path(), "target", target, "result", result)
	return c.Redirect(http.StatusSeeOther, path+"?done="+result)
}

func userPath(u *adminUser) string { return "/admin/users/" + strconv.FormatInt(u.ID, 10) }

func (s *Server) adminSync(c *echo.Context) error {
	u, err := s.target(c)
	if err != nil {
		return err
	}
	if u.Blocked || !u.Invited || u.CalendarID == "" {
		return adminDone(c, userPath(u), "not-synced", u.ID)
	}
	s.runner.Request(u.ID)
	return adminDone(c, userPath(u), "synced", u.ID)
}

func (s *Server) adminBlock(c *echo.Context) error {
	u, err := s.target(c)
	if err != nil {
		return err
	}
	if u.Admin {
		return adminDone(c, userPath(u), "is-admin", u.ID)
	}
	if err := s.store.SetBlocked(c.Request().Context(), u.ID, true); err != nil {
		return err
	}
	return adminDone(c, userPath(u), "blocked", u.ID)
}

func (s *Server) adminUnblock(c *echo.Context) error {
	u, err := s.target(c)
	if err != nil {
		return err
	}
	if err := s.store.SetBlocked(c.Request().Context(), u.ID, false); err != nil {
		return err
	}
	return adminDone(c, userPath(u), "unblocked", u.ID)
}

func (s *Server) adminDelete(c *echo.Context) error {
	u, err := s.target(c)
	if err != nil {
		return err
	}
	switch {
	case u.Admin:
		return adminDone(c, userPath(u), "is-admin", u.ID)
	case c.FormValue("confirm") == "":
		return adminDone(c, userPath(u), "unconfirmed", u.ID)
	}
	// カレンダーは利用者のものなので、残す
	if _, err := s.removeUser(c.Request().Context(), &u.User, false); err != nil {
		slog.Error("could not delete an account", "user", u.ID, "error", err)
		return adminDone(c, userPath(u), "no-google", u.ID)
	}
	return adminDone(c, "/admin/users", "deleted", u.ID)
}

func (s *Server) adminInvites(c *echo.Context) error {
	invites, err := s.store.Invites(c.Request().Context())
	if err != nil {
		return err
	}
	return s.renderAdmin(c, "admin_invites.html", "招待", adminPage{Tab: "invites", Invites: invites,
		FixedInvites: s.config.FixedEmails(), OpenToAll: s.config.AllowAll})
}

func (s *Server) adminLogs(c *echo.Context) error {
	only := c.QueryParam("only") == "problems"
	return s.renderAdmin(c, "admin_logs.html", "ログ", adminPage{Tab: "logs", Logs: serverLogs.Recent(only),
		LogEntries: logEntries, OnlyProblems: only})
}

func (s *Server) adminInvite(c *echo.Context) error {
	email := strings.ToLower(strings.TrimSpace(c.FormValue("email")))
	address, err := mail.ParseAddress(email)
	if err != nil || address.Address != email || len(email) > 254 {
		return adminDone(c, "/admin/invites", "bad-email", 0)
	}
	if err := s.store.AddInvite(c.Request().Context(), email); err != nil {
		return err
	}
	return adminDone(c, "/admin/invites", "invited", 0)
}

func (s *Server) adminUninvite(c *echo.Context) error {
	if err := s.store.RemoveInvite(c.Request().Context(), c.FormValue("email")); err != nil {
		return err
	}
	return adminDone(c, "/admin/invites", "uninvited", 0)
}

func (s *Server) adminAnnounce(c *echo.Context) error {
	text := strings.TrimSpace(c.FormValue("text"))
	if utf8.RuneCountInString(text) > announcementMax {
		return adminDone(c, "/admin", "too-long", 0)
	}
	if err := s.store.SaveAnnouncement(c.Request().Context(), text); err != nil {
		return err
	}
	return adminDone(c, "/admin", "announced", 0)
}

func (s *Server) adminBackup(c *echo.Context) error {
	dir, now := s.config.BackupDir, time.Now().UTC()
	err := os.MkdirAll(dir, 0o700)
	if err == nil {
		err = s.store.backup(c.Request().Context(), filepath.Join(dir, now.Format(backupLayout)))
	}
	if err != nil {
		slog.Error("could not back up the database", "error", err)
		return adminDone(c, "/admin", "unreachable", 0)
	}
	return adminDone(c, "/admin", "backup", 0)
}

func (s *Server) adminTestAlert(c *echo.Context) error {
	if s.config.AlertWebhook == "" {
		return adminDone(c, "/admin", "alert-absent", 0)
	}
	if err := sendDiscord(c.Request().Context(), s.discord, s.config.AlertWebhook,
		"【テスト】holoscopeの異常通知はこのチャンネルに届きます。"); err != nil {
		slog.Error("could not send a test alert", "error", err)
		return adminDone(c, "/admin", "unreachable", 0)
	}
	return adminDone(c, "/admin", "alert", 0)
}
