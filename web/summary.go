package main

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/labstack/echo/v5"
)

const (
	bandHours     = 3 // 時間帯の区切り
	shownPartners = 10
	shownBig      = 5
	// 配信中と終了の確認がこれより離れていたら、いつ終わったか分からないので配信時間に入れない
	endGap = time.Hour
)

type summaryPage struct {
	page
	Oshi    []Member
	Member  Member
	Year    int
	Years   []int // 記録がある年
	Summary *summary
	Numbers *channelNumbers
}

// summary は、1人の1年分のまとめ
type summary struct {
	Since         time.Time // 記録を始めた日
	Streams, Days int       // 自分の枠の配信と、その日数
	Guest         int       // ほかの人の枠への出演
	Length        time.Duration
	Timed         int // Length に入っている配信の数
	Week          []weekRow
	Busiest       string
	Partners      []partnerCount // 少人数のコラボの相手
	BigPartners   []partnerCount // 公式や大人数の企画で一緒だった人
	Kinds         []kindCount
}

type weekRow struct {
	Day   string
	Cells []weekCell
}

// Level は、濃さを表す0から4の数
type weekCell struct{ Count, Level int }

type partnerCount struct {
	Member
	Count int
}

type kindCount struct {
	Label string
	Count int
}

func (s summary) Start() string { return dateLabel(s.Since) }
func (s summary) Hours() int    { return int(s.Length.Round(time.Hour).Hours()) }
func (s summary) Bands() (bands []string) {
	for hour := 0; hour < 24; hour += bandHours {
		bands = append(bands, fmt.Sprintf("%d時〜", hour))
	}
	return bands
}

func dateLabel(at time.Time) string { return at.In(jst).Format("1月2日") }

func bandLabel(band int) string { return fmt.Sprintf("%d〜%d時", band*bandHours, (band+1)*bandHours) }

// channelNumbers は、YouTube が公開している数。古いものは消えるため、残っている期間だけを比べる
type channelNumbers struct {
	Subscribers, Before int
	BeforeAt            time.Time
	Peak                int
	PeakAt              time.Time
	PeakVideo           string
}

func (n channelNumbers) Since() string   { return dateLabel(n.BeforeAt) }
func (n channelNumbers) PeakDay() string { return dateLabel(n.PeakAt) }

// Change は、増えたか減ったかを「+10,000」「変化なし」のように返す。比べる日がなければ空を返す
func (n channelNumbers) Change() string {
	switch diff := n.Subscribers - n.Before; {
	case n.BeforeAt.IsZero():
		return ""
	case diff > 0:
		return "+" + comma(diff) + "人"
	case diff < 0:
		return comma(diff) + "人"
	}
	return "変化なし"
}

func (s *Store) ChannelNumbers(ctx context.Context, channelID string) (*channelNumbers, error) {
	n := &channelNumbers{}
	var first, last, at int64
	err := s.db.QueryRowContext(ctx, `
		SELECT new.count, new.day, old.count, old.day, old.at FROM subscribers AS new JOIN subscribers AS old USING (channel_id)
		WHERE channel_id = ? ORDER BY new.day DESC, old.day LIMIT 1`, channelID).Scan(&n.Subscribers, &last, &n.Before, &first, &at)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if first < last {
		n.BeforeAt = time.Unix(at, 0)
	}
	err = s.db.QueryRowContext(ctx, "SELECT count, at, video_id FROM viewers WHERE channel_id = ? ORDER BY count DESC, at LIMIT 1", channelID).
		Scan(&n.Peak, &at, &n.PeakVideo)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	n.PeakAt = time.Unix(at, 0)
	return n, nil
}

// HistorySpan は、記録にある最初と最後の配信の時刻を返す。記録がなければ、どちらもゼロ値
func (s *Store) HistorySpan(ctx context.Context) (first, last time.Time, err error) {
	var from, until sql.NullInt64
	err = s.db.QueryRowContext(ctx, `SELECT (SELECT start_at FROM history WHERE live_at > 0 ORDER BY start_at LIMIT 1),
		(SELECT start_at FROM history WHERE live_at > 0 ORDER BY start_at DESC LIMIT 1)`).Scan(&from, &until)
	if err != nil || !from.Valid {
		return time.Time{}, time.Time{}, err
	}
	return time.Unix(from.Int64, 0).In(jst), time.Unix(until.Int64, 0).In(jst), nil
}

func (s *Server) summary(c *echo.Context) error {
	ctx, now, u := c.Request().Context(), time.Now().In(jst), c.Get("user").(*User)
	settings, err := s.store.Settings(ctx, u.ID)
	if err != nil {
		return err
	}
	p := summaryPage{page: page{Title: "推しのまとめ", User: u}, Oshi: settings.pick(s.members), Year: now.Year()}
	if len(p.Oshi) == 0 {
		return c.Render(http.StatusOK, "summary.html", p)
	}
	p.Member = p.Oshi[0]
	for _, m := range p.Oshi {
		if m.ChannelID == c.QueryParam("member") {
			p.Member = m
		}
	}
	first, last, err := s.store.HistorySpan(ctx)
	if err != nil {
		return err
	}
	if !first.IsZero() {
		for year := last.Year(); year >= first.Year(); year-- {
			p.Years = append(p.Years, year)
		}
	}
	if year, err := strconv.Atoi(c.QueryParam("year")); err == nil && slices.Contains(p.Years, year) {
		p.Year = year
	}
	from := time.Date(p.Year, 1, 1, 0, 0, 0, 0, jst)
	broadcasts, err := s.store.Broadcasts(ctx, from, from.AddDate(1, 0, 0), s.scheduleNames(p.Member.ChannelID)...)
	if err != nil {
		return err
	}
	if len(broadcasts) > 0 {
		p.Summary = s.summarize(p.Member.ChannelID, broadcasts)
		if p.Summary.Since = from; first.After(from) {
			p.Summary.Since = first
		}
	}
	if p.Year == now.Year() {
		if p.Numbers, err = s.store.ChannelNumbers(ctx, p.Member.ChannelID); err != nil {
			return err
		}
	}
	return c.Render(http.StatusOK, "summary.html", p)
}

func (s *Server) summarize(channelID string, broadcasts []broadcast) *summary {
	v := &summary{}
	days, kinds := map[string]bool{}, map[string]int{}
	var week [7][24 / bandHours]int
	for _, b := range broadcasts {
		if s.scheduleID(b.Host) != channelID {
			v.Guest++
			continue
		}
		v.Streams++
		days[b.Start.Format(time.DateOnly)] = true
		week[(b.Start.Weekday()+6)%7][b.Start.Hour()/bandHours]++ // 月曜から並べる
		for _, mark := range (Stream{Title: b.Title}).Marks() {
			kinds[mark.Label]++
		}
		if !b.Ended.IsZero() && b.Ended.Sub(b.Live) <= endGap {
			// 終わったのは2つの確認の間なので、真ん中とみなす
			v.Timed++
			v.Length += b.Live.Add(b.Ended.Sub(b.Live) / 2).Sub(b.Start)
		}
	}
	v.Days = len(days)

	most, times := 0, 0
	for day, bands := range week {
		for band, count := range bands {
			if count > most {
				most, times = count, 0
				v.Busiest = fmt.Sprintf("%s曜日の%s", weekdays[(day+1)%7], bandLabel(band))
			}
			if count == most {
				times++
			}
		}
	}
	if most < 2 || times > 1 {
		v.Busiest = "" // 同じ数のところがあれば、1つには決めない
	}
	deepest := max(most, 4) // 記録が少ないうちは、薄い色にする
	for day, bands := range week {
		row := weekRow{Day: weekdays[(day+1)%7]}
		for _, count := range bands {
			cell := weekCell{Count: count}
			if count > 0 {
				cell.Level = (count*4 + deepest - 1) / deepest
			}
			row.Cells = append(row.Cells, cell)
		}
		v.Week = append(v.Week, row)
	}

	v.Partners = s.topPartners(s.partners(broadcasts, channelID, false), shownPartners)
	v.BigPartners = s.topPartners(s.partners(broadcasts, channelID, true), shownBig)
	for _, mark := range streamMarks {
		if kinds[mark.Label] > 0 {
			v.Kinds = append(v.Kinds, kindCount{mark.Label, kinds[mark.Label]})
		}
	}
	slices.SortStableFunc(v.Kinds, func(a, b kindCount) int { return cmp.Compare(b.Count, a.Count) })
	return v
}

// topPartners は、回数の多い順に limit 人までを返す
func (s *Server) topPartners(counts map[string]int, limit int) (top []partnerCount) {
	for _, name := range slices.Sorted(maps.Keys(counts)) {
		m := Member{Name: name}
		if id := s.scheduleID(name); id != "" {
			m = s.member(id)
		}
		top = append(top, partnerCount{m, counts[name]})
	}
	slices.SortStableFunc(top, func(a, b partnerCount) int { return cmp.Compare(b.Count, a.Count) })
	return top[:min(len(top), limit)]
}
