package main

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/labstack/echo/v5"
)

const testInterval = 10 * time.Second

// Notify は Discord に送る通知の種類。Lambda 版が送る4種類に対応する
type Notify struct{ Added, Changed, Started, Soon bool }

type Settings struct {
	// Favorites は推しのチャンネル ID
	Favorites  map[string]bool
	Notify     Notify
	HasWebhook bool
	// WebhookFailed は、送り先が Discord で削除されていれば true
	WebhookFailed bool
}

// pick は、members のうち推しだけを返す
func (v *Settings) pick(members []Member) []Member {
	var favorites []Member
	for _, m := range members {
		if v.Favorites[m.ChannelID] {
			favorites = append(favorites, m)
		}
	}
	return favorites
}

func (s *Store) Settings(ctx context.Context, userID int64) (*Settings, error) {
	v := &Settings{Favorites: map[string]bool{}}
	n := &v.Notify
	if err := s.db.QueryRowContext(ctx, `
		SELECT notify_added, notify_changed, notify_started, notify_soon, discord_webhook IS NOT NULL, webhook_failed
		FROM users WHERE id = ?`, userID).
		Scan(&n.Added, &n.Changed, &n.Started, &n.Soon, &v.HasWebhook, &v.WebhookFailed); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, "SELECT channel_id FROM favorites WHERE user_id = ?", userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		v.Favorites[id] = true
	}
	return v, rows.Err()
}

func (s *Store) SaveFavorites(ctx context.Context, userID int64, channelIDs []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "DELETE FROM favorites WHERE user_id = ?", userID); err != nil {
		return err
	}
	for _, id := range channelIDs {
		if _, err := tx.ExecContext(ctx, "INSERT INTO favorites (user_id, channel_id) VALUES (?, ?)", userID, id); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, "UPDATE users SET quiet = 1 WHERE id = ?", userID); err != nil {
		return err
	}
	if err := rechooseStreams(ctx, tx, userID, channelIDs); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) SaveNotify(ctx context.Context, userID int64, n Notify) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE users SET notify_added = ?, notify_changed = ?, notify_started = ?, notify_soon = ? WHERE id = ?`,
		n.Added, n.Changed, n.Started, n.Soon, userID)
	return err
}

func webhookContext(sub string) string { return "discord_webhook:" + sub }

// SaveWebhook に空の文字列を渡すと、登録を解除する
func (s *Store) SaveWebhook(ctx context.Context, u *User, webhook string) error {
	var sealed []byte
	if webhook != "" {
		sealed = s.box.Seal([]byte(webhook), webhookContext(u.GoogleSub))
	}
	_, err := s.db.ExecContext(ctx, "UPDATE users SET discord_webhook = ?, webhook_failed = 0 WHERE id = ?", sealed, u.ID)
	return err
}

// Webhook は、登録がなければ sql.ErrNoRows を返す
func (s *Store) Webhook(ctx context.Context, u *User) (string, error) {
	var sealed []byte
	if err := s.db.QueryRowContext(ctx,
		"SELECT discord_webhook FROM users WHERE id = ? AND discord_webhook IS NOT NULL", u.ID).Scan(&sealed); err != nil {
		return "", err
	}
	webhook, err := s.box.Open(sealed, webhookContext(u.GoogleSub))
	return string(webhook), err
}

type settingsPage struct {
	page
	Settings  *Settings
	Groups    []Group
	Oshi      []oshiGroup
	Memorials []memorial
	Notice    string
	Sync      *SyncState
}

// Near は、days 日以内で直近の記念日を返す。なければ nil。Memorials は近い順に並んでいる
func (p settingsPage) Near(channelID string, days int) *memorial {
	for i, m := range p.Memorials {
		if m.ChannelID == channelID && m.Days <= days {
			return &p.Memorials[i]
		}
	}
	return nil
}

var notices = map[string]string{
	"oshi":    "推しを保存しました。",
	"later":   "推しを保存しました。カレンダーには、次の自動のカレンダー同期で入ります。",
	"notify":  "通知の種類を保存しました。",
	"webhook": "Discordの送り先を登録しました。「テスト通知を送る」で、届くか確かめてください。",
	"removed": "Discordの送り先を解除しました。",
	"test":    "テスト通知を送りました。Discordを確認してください。",
}

// 頼まれたことができなかった時
var noticeErrors = map[string]string{
	"limited": "続けてできるカレンダー同期の回数を超えました。次の自動のカレンダー同期をお待ちください。",
	"recent":  "さきほどカレンダー同期をしたばかりです。30秒ほど空けてお試しください。",
}

func (s *Server) renderSettings(c *echo.Context, status int, name, title, message string) error {
	u := c.Get("user").(*User)
	v, err := s.store.Settings(c.Request().Context(), u.ID)
	if err != nil {
		return err
	}
	return c.Render(status, name, settingsPage{page: page{Title: title, User: u, Message: message},
		Settings: v, Groups: s.groups, Memorials: memorials(s.members, time.Now()), Notice: notices[c.QueryParam("done")]})
}

func (s *Server) favorites(c *echo.Context) error {
	return s.renderSettings(c, http.StatusOK, "favorites.html", "推しを選ぶ", "")
}

func (s *Server) saveFavorites(c *echo.Context) error {
	form, err := c.FormValues()
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid form")
	}
	chosen := map[string]bool{}
	for _, id := range form["channel"] {
		chosen[id] = true
	}
	// 一覧にないチャンネルは無視する
	var ids []string
	for _, m := range s.members {
		if chosen[m.ChannelID] {
			ids = append(ids, m.ChannelID)
		}
	}
	u := c.Get("user").(*User)
	if err := s.store.SaveFavorites(c.Request().Context(), u.ID, ids); err != nil {
		return err
	}
	if u.CalendarID != "" && !s.runner.RequestLimited(u.ID) {
		return c.Redirect(http.StatusSeeOther, "/?done=later")
	}
	return c.Redirect(http.StatusSeeOther, "/?done=oshi")
}

func (s *Server) notifications(c *echo.Context) error {
	return s.renderSettings(c, http.StatusOK, "notifications.html", "Discord通知", "")
}

func (s *Server) saveNotify(c *echo.Context) error {
	on := func(name string) bool { return c.FormValue(name) != "" }
	n := Notify{Added: on("added"), Changed: on("changed"), Started: on("started"), Soon: on("soon")}
	if err := s.store.SaveNotify(c.Request().Context(), c.Get("user").(*User).ID, n); err != nil {
		return err
	}
	return c.Redirect(http.StatusSeeOther, "/notifications?done=notify")
}

func (s *Server) saveWebhook(c *echo.Context) error {
	webhook, err := ParseWebhookURL(c.FormValue("webhook"))
	if err != nil {
		return s.renderSettings(c, http.StatusBadRequest, "notifications.html", "Discord通知",
			"Discordでコピーした送り先のURLではないようです。https://discord.com/api/webhooks/ で始まるURLを貼り付けてください。")
	}
	if err := s.store.SaveWebhook(c.Request().Context(), c.Get("user").(*User), webhook); err != nil {
		return err
	}
	return c.Redirect(http.StatusSeeOther, "/notifications?done=webhook")
}

func (s *Server) removeWebhook(c *echo.Context) error {
	if err := s.store.SaveWebhook(c.Request().Context(), c.Get("user").(*User), ""); err != nil {
		return err
	}
	return c.Redirect(http.StatusSeeOther, "/notifications?done=removed")
}

func (s *Server) testWebhook(c *echo.Context) error {
	ctx, u := c.Request().Context(), c.Get("user").(*User)
	fail := func(status int, message string) error {
		return s.renderSettings(c, status, "notifications.html", "Discord通知", message)
	}
	webhook, err := s.store.Webhook(ctx, u)
	if errors.Is(err, sql.ErrNoRows) {
		return fail(http.StatusBadRequest, "先に送り先を登録してください。")
	}
	if err != nil {
		return err
	}
	if !s.allowTest(u.ID) {
		return fail(http.StatusTooManyRequests, "続けて送ることはできません。少し待ってからお試しください。")
	}
	err = sendDiscord(ctx, s.discord, webhook, "【テスト】holoscopeからの通知はこのチャンネルに届きます。")
	if errors.Is(err, errWebhookGone) {
		return fail(http.StatusBadGateway, "登録したURLは、Discordで削除されているようです。Discordで作り直し、新しいURLを登録してください。")
	}
	if err != nil {
		slog.Warn("could not send a test message", "user", u.ID, "error", err)
		return fail(http.StatusBadGateway, "Discordに送れませんでした。時間をおいてもう一度お試しください。")
	}
	return c.Redirect(http.StatusSeeOther, "/notifications?done=test")
}

// allowTest は、Discord への連続送信を防ぐ
func (s *Server) allowTest(userID int64) bool {
	s.testLock.Lock()
	defer s.testLock.Unlock()
	now := time.Now()
	for id, last := range s.lastTest {
		if now.Sub(last) >= testInterval {
			delete(s.lastTest, id)
		}
	}
	if _, recent := s.lastTest[userID]; recent {
		return false
	}
	s.lastTest[userID] = now
	return true
}
