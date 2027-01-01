package main

import (
	"context"
	"net/http"
	"time"

	"github.com/labstack/echo/v5"
)

type Settings struct {
	// Favorites は推しのチャンネル ID
	Favorites    map[string]bool
	Destinations []Destination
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
	var err error
	if v.Destinations, err = s.Destinations(ctx, userID); err != nil {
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
	"notify":  "送り先の設定を保存しました。",
	"webhook": "Discordの送り先を登録しました。「テスト通知」で、届くか確かめてください。",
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
