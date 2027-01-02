package main

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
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
	// スマホではこの件数だけを出し、残りは折りたたむ
	unfoldedStreams = 3

	// Google の応答を待つ時間 (トークンの更新と作成で最大30秒) より十分に長くする
	calendarClaimLifetime = 2 * time.Minute
	calendarWait          = 40 * time.Second
)

var jst = time.FixedZone("JST", 9*60*60)

type Stream struct {
	VideoID, Title, ChannelTitle string
	StartAt                      time.Time
	StartedAt                    time.Time // 実際に始まった時刻。分からなければゼロ値
	Live                         bool
	// Host は配信するチャンネル、Members は出演する推し。この項目ができる前の同期の結果では空になる
	Host    Member
	Members []Member
	// Viewers は視聴中の人数で、分からなければ0。Note は、おすすめする理由
	Viewers int
	Note    string
	Folded  bool // スマホでは折りたたむ
}

// Own は、推しが自分のチャンネルで配信するなら true
func (s Stream) Own() bool { return len(s.Members) == 1 && s.Members[0].ChannelID == s.Host.ChannelID }

type streamMark struct {
	Label   string
	Special bool // 見逃したくない、特別な配信
	pattern *regexp.Regexp
}

var streamMarks = []streamMark{
	{"記念", true, regexp.MustCompile(`(?i)周年|記念|生誕|誕生日|anniversary|birthday`)},
	{"3D", true, regexp.MustCompile(`(?i)3D\s*(live|ライブ|お披露目|配信|showcase|debut)`)},
	{"新衣装", true, regexp.MustCompile(`(?i)新衣装|new outfit|outfit reveal`)},
	{"歌枠", false, regexp.MustCompile(`(?i)歌枠|うたわく|弾き語り|karaoke|singing stream|unarchived singing`)},
	{"凸待ち", false, regexp.MustCompile(`凸待ち`)},
	{"耐久", false, regexp.MustCompile(`(?i)耐久|endurance`)},
	{"同時視聴", false, regexp.MustCompile(`(?i)同時視聴|watch[- ]?along`)},
	{"参加型", false, regexp.MustCompile(`参加型`)},
	{"メン限", false, regexp.MustCompile(`(?i)メン限|メンバー(シップ)?限定|members?[- ]only`)},
}

// Marks は、配信の種類をタイトルから見分ける。言い回しで見分けるので、取りこぼしや間違いもある
func (s Stream) Marks() []streamMark {
	var found []streamMark
	for _, mark := range streamMarks {
		if mark.pattern.MatchString(s.Title) {
			found = append(found, mark)
		}
	}
	return found
}

func (s Stream) Time() string { return s.StartAt.In(jst).Format("15:04") }

// LiveFor は、配信中なら、始まってからの長さを返す
func (s Stream) LiveFor(now time.Time) string {
	if !s.Live || s.StartedAt.IsZero() {
		return ""
	}
	minutes := int(now.Sub(s.StartedAt).Minutes())
	switch {
	case minutes < 1:
		return "はじまったばかり"
	case minutes < 60:
		return fmt.Sprintf("配信開始から%d分", minutes)
	}
	return fmt.Sprintf("配信開始から%d時間%d分", minutes/60, minutes%60)
}

// Channel は、配信するチャンネルの名前を返す。一覧にあるメンバーなら、ほかの画面と同じ名前にする
func (s Stream) Channel() string { return cmp.Or(s.Host.Name, s.ChannelTitle) }

// streamDay は、ホームで同じ見出しの下に並べる配信
type streamDay struct {
	Label   string
	Live    bool
	Streams []Stream
	Folded  bool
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
	case now.AddDate(0, 0, -1).Format(time.DateOnly):
		return "昨日 " + label
	}
	return label
}

// streamList は、ホームに出す配信。More は、出しきれなかった件数
type streamList struct {
	Streams []Stream
	More    int
}

func (l *streamList) add(stream Stream) {
	if len(l.Streams) < shownStreams {
		l.Streams = append(l.Streams, stream)
	} else {
		l.More++
	}
}

// Folded は、スマホで折りたたむ件数
func (l streamList) Folded() int { return max(0, len(l.Streams)-unfoldedStreams) }

// Days は、配信中と日付ごとにまとめる。Streams は表示する順に並んでいる
func (l streamList) Days() []streamDay {
	var days []streamDay
	for i, stream := range l.Streams {
		stream.Folded = i >= unfoldedStreams
		label := "配信中"
		if !stream.Live {
			label = dayLabel(stream.StartAt, time.Now())
		}
		if len(days) == 0 || days[len(days)-1].Label != label {
			days = append(days, streamDay{Label: label, Live: stream.Live, Folded: stream.Folded})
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
	// Coming は配信中とこれからの配信、Past は昨日からの終わった配信
	Coming, Past streamList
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
	now := time.Now().In(jst)
	yesterday := time.Date(now.Year(), now.Month(), now.Day()-1, 0, 0, 0, 0, jst)
	// 終わった配信は実際に始まった時刻で新しい順、ほかは予定の順に並べる
	rows, err := s.db.QueryContext(ctx, `
		SELECT video_id, title, iif(ended AND started_at > 0, started_at, start_at) AS at, live, host, members, channel, ended, started_at
		FROM streams WHERE user_id = ? AND (NOT ended OR at >= ?)
		ORDER BY live DESC, iif(ended, -at, at), video_id`, userID, yesterday.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var stream Stream
		var members string
		var ended bool
		var started int64
		if err := rows.Scan(&stream.VideoID, &stream.Title, &at, &stream.Live, &stream.Host.ChannelID, &members, &stream.ChannelTitle, &ended, &started); err != nil {
			return nil, err
		}
		for _, id := range strings.Fields(members) {
			stream.Members = append(stream.Members, Member{ChannelID: id})
		}
		stream.StartAt = time.Unix(at, 0)
		if started > 0 {
			stream.StartedAt = time.Unix(started, 0)
		}
		if ended {
			v.Past.add(stream)
		} else {
			v.Coming.add(stream)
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

// tagURL は、X でタグの付いた投稿を新しい順に探す URL を返す
func tagURL(tag string) string {
	return "https://x.com/search?" + url.Values{"q": {tag}, "f": {"live"}}.Encode()
}
