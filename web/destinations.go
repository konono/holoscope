package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/labstack/echo/v5"
)

const (
	testInterval = 10 * time.Second
	// 1人が増やしすぎて、ほかの人への通知を遅らせないようにする
	maxDestinations = 5
	maxNameLength   = 30
)

var (
	errTooManyDestinations = errors.New("too many destinations")
	errKnownDestination    = errors.New("the destination is already registered")
)

// Notify は Discord に送る通知の種類。Lambda 版が送る4種類に対応する
type Notify struct{ Added, Changed, Started, Soon bool }

// Destination は Discord の送り先。URL は秘密情報なので、ここには入れない
type Destination struct {
	ID     int64
	Name   string
	Notify Notify
	// Failed は、Discord で削除されていれば true
	Failed bool
}

// Off は、通知の種類を1つも選んでいなければ true
func (d Destination) Off() bool { return d.Notify == Notify{} }

// Sending は、通知が届く送り先の数
func (v *Settings) Sending() (n int) {
	for _, d := range v.Destinations {
		if !d.Failed && !d.Off() {
			n++
		}
	}
	return n
}

// Full は、これ以上送り先を増やせなければ true
func (v *Settings) Full() bool { return len(v.Destinations) >= maxDestinations }

func (s *Store) Destinations(ctx context.Context, userID int64) ([]Destination, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, name, added, changed, started, soon, failed FROM webhooks WHERE user_id = ? ORDER BY id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var all []Destination
	for rows.Next() {
		var d Destination
		n := &d.Notify
		if err := rows.Scan(&d.ID, &d.Name, &n.Added, &n.Changed, &n.Started, &n.Soon, &d.Failed); err != nil {
			return nil, err
		}
		all = append(all, d)
	}
	return all, rows.Err()
}

func webhookContext(sub string) string { return "discord_webhook:" + sub }

// AddDestination は、同じ URL があれば errKnownDestination を返す。name が空なら番号の名前を付ける
func (s *Store) AddDestination(ctx context.Context, u *User, name, webhook string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, "SELECT name, url FROM webhooks WHERE user_id = ?", u.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var known string
		var sealed []byte
		if err := rows.Scan(&known, &sealed); err != nil {
			return err
		}
		url, err := s.box.Open(sealed, webhookContext(u.GoogleSub))
		if err != nil {
			return err
		}
		if string(url) == webhook {
			return errKnownDestination
		}
		names = append(names, known)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(names) >= maxDestinations {
		return errTooManyDestinations
	}
	for i := 1; name == ""; i++ {
		if candidate := fmt.Sprintf("送り先 %d", i); !slices.Contains(names, candidate) {
			name = candidate
		}
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO webhooks (user_id, name, url) VALUES (?, ?, ?)",
		u.ID, name, s.box.Seal([]byte(webhook), webhookContext(u.GoogleSub))); err != nil {
		return err
	}
	return tx.Commit()
}

// SaveDestination は、name が空なら名前を変えない。本人の送り先でなければ sql.ErrNoRows を返す
func (s *Store) SaveDestination(ctx context.Context, userID, id int64, name string, n Notify) error {
	return found(s.db.ExecContext(ctx, `
		UPDATE webhooks SET name = iif(?1 = '', name, ?1), added = ?2, changed = ?3, started = ?4, soon = ?5
		WHERE id = ?6 AND user_id = ?7`, name, n.Added, n.Changed, n.Started, n.Soon, id, userID))
}

func (s *Store) RemoveDestination(ctx context.Context, userID, id int64) error {
	return found(s.db.ExecContext(ctx, "DELETE FROM webhooks WHERE id = ? AND user_id = ?", id, userID))
}

func found(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n > 0 {
		return err
	}
	return sql.ErrNoRows
}

// Webhook は送り先の URL を返す。本人の送り先でなければ sql.ErrNoRows を返す
func (s *Store) Webhook(ctx context.Context, u *User, id int64) (string, error) {
	var sealed []byte
	if err := s.db.QueryRowContext(ctx,
		"SELECT url FROM webhooks WHERE id = ? AND user_id = ?", id, u.ID).Scan(&sealed); err != nil {
		return "", err
	}
	webhook, err := s.box.Open(sealed, webhookContext(u.GoogleSub))
	return string(webhook), err
}

func (s *Server) renderNotifications(c *echo.Context, status int, message string) error {
	return s.renderSettings(c, status, "notifications.html", "Discord通知", message)
}

func (s *Server) notifications(c *echo.Context) error {
	return s.renderNotifications(c, http.StatusOK, "")
}

func (s *Server) addDestination(c *echo.Context) error {
	webhook, err := ParseWebhookURL(c.FormValue("webhook"))
	if err != nil {
		return s.renderNotifications(c, http.StatusBadRequest,
			"Discordでコピーした送り先のURLではないようです。https://discord.com/api/webhooks/ で始まるURLを貼り付けてください。")
	}
	err = s.store.AddDestination(c.Request().Context(), c.Get("user").(*User), destinationName(c), webhook)
	switch {
	case errors.Is(err, errKnownDestination):
		return s.renderNotifications(c, http.StatusConflict, "このURLは、もう登録されています。")
	case errors.Is(err, errTooManyDestinations):
		return s.renderNotifications(c, http.StatusConflict,
			fmt.Sprintf("送り先は%dつまでです。使っていない送り先を解除してから、登録してください。", maxDestinations))
	case err != nil:
		return err
	}
	return c.Redirect(http.StatusSeeOther, "/notifications?done=webhook")
}

func destinationName(c *echo.Context) string {
	name := []rune(strings.Join(strings.Fields(c.FormValue("name")), " "))
	return string(name[:min(len(name), maxNameLength)])
}

// destination は、URL にある送り先の ID を返す
func destination(c *echo.Context) (int64, error) {
	id, err := echo.PathParam[int64](c, "id")
	if err != nil {
		return 0, echo.ErrNotFound
	}
	return id, nil
}

func (s *Server) destinationGone(c *echo.Context) error {
	return s.renderNotifications(c, http.StatusNotFound, "この送り先は、もう登録されていません。")
}

func (s *Server) saveDestination(c *echo.Context) error {
	id, err := destination(c)
	if err != nil {
		return err
	}
	on := func(name string) bool { return c.FormValue(name) != "" }
	n := Notify{Added: on("added"), Changed: on("changed"), Started: on("started"), Soon: on("soon")}
	err = s.store.SaveDestination(c.Request().Context(), c.Get("user").(*User).ID, id, destinationName(c), n)
	if errors.Is(err, sql.ErrNoRows) {
		return s.destinationGone(c)
	}
	if err != nil {
		return err
	}
	return c.Redirect(http.StatusSeeOther, "/notifications?done=notify")
}

func (s *Server) removeDestination(c *echo.Context) error {
	id, err := destination(c)
	if err != nil {
		return err
	}
	// 2回押されても、解除できたことに変わりはない
	err = s.store.RemoveDestination(c.Request().Context(), c.Get("user").(*User).ID, id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return c.Redirect(http.StatusSeeOther, "/notifications?done=removed")
}

func (s *Server) testDestination(c *echo.Context) error {
	id, err := destination(c)
	if err != nil {
		return err
	}
	ctx, u := c.Request().Context(), c.Get("user").(*User)
	webhook, err := s.store.Webhook(ctx, u, id)
	if errors.Is(err, sql.ErrNoRows) {
		return s.destinationGone(c)
	}
	if err != nil {
		return err
	}
	if !s.allowTest(u.ID) {
		return s.renderNotifications(c, http.StatusTooManyRequests, "続けて送ることはできません。少し待ってからお試しください。")
	}
	err = sendDiscord(ctx, s.discord, webhook, "【テスト】holoscopeからの通知はこのチャンネルに届きます。")
	if errors.Is(err, errWebhookGone) {
		return s.renderNotifications(c, http.StatusBadGateway,
			"この送り先は、Discordで削除されているようです。Discordで作り直し、新しいURLを登録してください。")
	}
	if err != nil {
		slog.Warn("could not send a test message", "user", u.ID, "error", err)
		return s.renderNotifications(c, http.StatusBadGateway, "Discordに送れませんでした。時間をおいてもう一度お試しください。")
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
