package main

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/labstack/echo/v5"
)

// 同期の結果。web_runner が書き込む
const (
	syncDisconnected    = "disconnected"
	syncCalendarMissing = "calendar_missing"

	// 手動の同期は、この間隔を空けないと受け付けない
	manualSyncInterval = 30 * time.Second
	shownStreams       = 10

	// Google の応答を待つ時間 (トークンの更新と作成で最大30秒) より十分に長くする
	calendarClaimLifetime = 2 * time.Minute
	calendarWait          = 40 * time.Second
)

var jst = time.FixedZone("JST", 9*60*60)

type Stream struct {
	VideoID, Title string
	StartAt        time.Time
	Live           bool
}

func (s Stream) Time() string { return s.StartAt.In(jst).Format("15:04") }

// Channel と Name は、web_runner が「チャンネル名: タイトル」の形で保存したものを分ける。
// 区切りが1つに決まらない時は、間違った所で分けないよう、全体を Name にする
func (s Stream) Channel() string { channel, _ := s.split(); return channel }
func (s Stream) Name() string    { _, name := s.split(); return name }

func (s Stream) split() (channel, name string) {
	if strings.Count(s.Title, ": ") != 1 {
		return "", s.Title
	}
	channel, name, _ = strings.Cut(s.Title, ": ")
	return channel, name
}

// streamDay は、ホームで同じ見出しの下に並べる配信
type streamDay struct {
	Label   string
	Live    bool
	Streams []Stream
}

var weekdays = [...]string{"日", "月", "火", "水", "木", "金", "土"}

func dayLabel(at, now time.Time) string {
	at, now = at.In(jst), now.In(jst)
	label := fmt.Sprintf("%d月%d日（%s）", at.Month(), at.Day(), weekdays[at.Weekday()])
	switch at.Format(time.DateOnly) {
	case now.Format(time.DateOnly):
		return "今日 " + label
	case now.AddDate(0, 0, 1).Format(time.DateOnly):
		return "明日 " + label
	}
	return label
}

// Days は、配信中と日付ごとにまとめる。Streams は表示する順に並んでいる
func (s SyncState) Days() []streamDay {
	var days []streamDay
	for _, stream := range s.Streams {
		label := "配信中"
		if !stream.Live {
			label = dayLabel(stream.StartAt, time.Now())
		}
		if len(days) == 0 || days[len(days)-1].Label != label {
			days = append(days, streamDay{Label: label, Live: stream.Live})
		}
		last := &days[len(days)-1]
		last.Streams = append(last.Streams, stream)
	}
	return days
}

// SyncState は、ホームに出す同期の状態
type SyncState struct {
	Status   string
	SyncedAt time.Time
	Busy     bool
	Streams  []Stream
	// More は、一覧に出しきれなかった配信の件数
	More int
}

func (s SyncState) Last() string { return s.SyncedAt.In(jst).Format("1月2日 15:04") }
func (s SyncState) Next() string { return nextSync(time.Now()).In(jst).Format("15:04") }

func (s *Store) SyncState(ctx context.Context, userID int64) (*SyncState, error) {
	v := &SyncState{}
	var at int64
	if err := s.db.QueryRowContext(ctx, "SELECT sync_status, synced_at FROM users WHERE id = ?", userID).
		Scan(&v.Status, &at); err != nil {
		return nil, err
	}
	v.SyncedAt = time.Unix(at, 0)
	rows, err := s.db.QueryContext(ctx, `
		SELECT video_id, title, start_at, live FROM streams WHERE user_id = ? ORDER BY live DESC, start_at, video_id`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var stream Stream
		if err := rows.Scan(&stream.VideoID, &stream.Title, &at, &stream.Live); err != nil {
			return nil, err
		}
		stream.StartAt = time.Unix(at, 0)
		if len(v.Streams) < shownStreams {
			v.Streams = append(v.Streams, stream)
		} else {
			v.More++
		}
	}
	return v, rows.Err()
}

// SyncTargets は、定期的に同期する利用者を返す。招待を取り消した人と、利用を停止した人は含めない
func (s *Store) SyncTargets(ctx context.Context, allowed func(email string) bool) ([]int64, error) {
	// 連携切れとカレンダーの削除は、利用者が画面で直すまで同期できない
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, email, EXISTS (SELECT 1 FROM invites WHERE invites.email = users.email)
		FROM users WHERE calendar_id <> '' AND NOT blocked AND sync_status NOT IN (?, ?)`,
		syncDisconnected, syncCalendarMissing)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		var email string
		var invited bool
		if err := rows.Scan(&id, &email, &invited); err != nil {
			return nil, err
		}
		if invited || allowed(email) {
			ids = append(ids, id)
		}
	}
	return ids, rows.Err()
}

// HasUnsentNotices は、送れなかった「もうすぐ開始」の通知のうち、配信がまだ始まっていないものがあれば true を返す
func (s *Store) HasUnsentNotices(ctx context.Context) (found bool, err error) {
	now := time.Now().Unix()
	err = s.db.QueryRowContext(ctx,
		"SELECT EXISTS (SELECT 1 FROM soon_sent WHERE retry_at BETWEEN 1 AND ? AND start_at > ?)", now, now).Scan(&found)
	return found, err
}

// CountSyncErrors は、since 以降の同期に失敗した人数を返す
func (s *Store) CountSyncErrors(ctx context.Context, since time.Time) (n int, err error) {
	err = s.db.QueryRowContext(ctx,
		"SELECT count(*) FROM users WHERE sync_status = 'error' AND synced_at >= ?", since.Unix()).Scan(&n)
	return n, err
}

// MarkSyncFailed は、web_runner が結果を書けずに終わった利用者を失敗にする
func (s *Store) MarkSyncFailed(ctx context.Context, ids []int64, since time.Time) error {
	for _, id := range ids {
		if _, err := s.db.ExecContext(ctx,
			"UPDATE users SET sync_status = 'error', synced_at = ? WHERE id = ? AND synced_at < ?",
			time.Now().Unix(), id, since.Unix()); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) syncNow(c *echo.Context) error {
	u := c.Get("user").(*User)
	state, err := s.store.SyncState(c.Request().Context(), u.ID)
	if err != nil {
		return err
	}
	if u.CalendarID != "" && !s.runner.Busy(u.ID) {
		if time.Since(state.SyncedAt) < manualSyncInterval {
			return c.Redirect(http.StatusSeeOther, "/?done=recent")
		}
		if !s.runner.RequestLimited(u.ID) {
			return c.Redirect(http.StatusSeeOther, "/?done=limited")
		}
	}
	return c.Redirect(http.StatusSeeOther, "/")
}
