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
	"strings"
	"time"

	"github.com/labstack/echo/v5"
)

const (
	bandHours     = 3 // 時間帯の区切り
	shownPartners = 5
	// 配信中と終了の確認がこれより離れていたら、いつ終わったか分からないので配信時間に入れない
	endGap = time.Hour
)

type summaryPage struct {
	page
	Oshi    []Member
	Also    []Member // 推しのほかに、一時的に見るメンバー。保存はせず、URL で引き継ぐ
	Others  []Group  // 追加できるメンバー
	Member  Member   // 推しも追加したメンバーもいなければ、空
	Year    int
	Years   []int     // 記録がある年
	Since   time.Time // この年の記録を始めた日
	Summary *summary
	Numbers *channelNumbers
}

// summary は、1人の1年分のまとめ
type summary struct {
	Streams, Days int // 自分の枠の配信と、その日数
	Guest         int // ほかの人の枠への出演
	Official      int // 公式チャンネルへの出演
	Length        time.Duration
	Timed         int // Length に入っている配信の数
	Week          []weekRow
	Busiest       string
	Partners      partnerList // コラボの相手
	Together      partnerList // 公式チャンネルで一緒に出演した人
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
	Key   string // 集計に使った名前。画面に出す名前とは違うことがある
	Count int
}

// partnerList は、相手の一覧。Rest は、はじめは畳んでおく分
type partnerList struct{ Top, Rest []partnerCount }

type kindCount struct {
	Label string
	Count int
}

func (p summaryPage) Start() string { return dateLabel(p.Since) }

// AlsoIDs は、一時的に見るメンバーを次の画面に引き継ぐための値
func (p summaryPage) AlsoIDs() string { return p.AlsoWithout("") }

// AlsoWithout は、AlsoIDs から1人を外した値
func (p summaryPage) AlsoWithout(channelID string) string {
	var ids []string
	for _, m := range p.Also {
		if m.ChannelID != channelID {
			ids = append(ids, m.ChannelID)
		}
	}
	return strings.Join(ids, ",")
}

func (s summary) Hours() int { return int(s.Length.Round(time.Hour).Hours()) }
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

// loadSummary は、選ばれたメンバーと年の配信を読む。推しも追加したメンバーもいなければ、Member は空になる
func (s *Server) loadSummary(c *echo.Context) (p summaryPage, broadcasts []broadcast, err error) {
	ctx, u := c.Request().Context(), c.Get("user").(*User)
	settings, err := s.store.Settings(ctx, u.ID)
	if err != nil {
		return p, nil, err
	}
	p = summaryPage{page: page{Title: "推しのまとめ", User: u}, Oshi: settings.pick(s.members), Year: time.Now().In(jst).Year()}
	chosen := c.QueryParam("member")
	also := append(strings.Split(c.QueryParam("also"), ","), chosen)
	for _, m := range s.members {
		if !settings.Favorites[m.ChannelID] && slices.Contains(also, m.ChannelID) {
			p.Also = append(p.Also, m)
		}
	}
	shown := slices.Concat(p.Oshi, p.Also)
	for _, g := range s.groups {
		g.Members = slices.DeleteFunc(slices.Clone(g.Members), func(m Member) bool {
			return slices.ContainsFunc(shown, func(other Member) bool { return other.ChannelID == m.ChannelID })
		})
		if len(g.Members) > 0 {
			p.Others = append(p.Others, g)
		}
	}
	if len(shown) == 0 {
		return p, nil, nil
	}
	p.Member = shown[0]
	for _, m := range shown {
		if m.ChannelID == chosen {
			p.Member = m
		}
	}
	first, last, err := s.store.HistorySpan(ctx)
	if err != nil {
		return p, nil, err
	}
	if !first.IsZero() {
		for year := last.Year(); year >= first.Year(); year-- {
			p.Years = append(p.Years, year)
		}
	}
	if year, err := strconv.Atoi(c.QueryParam("year")); err == nil && slices.Contains(p.Years, year) {
		p.Year = year
	}
	p.Since = time.Date(p.Year, 1, 1, 0, 0, 0, 0, jst)
	broadcasts, err = s.store.Broadcasts(ctx, p.Since, p.Since.AddDate(1, 0, 0), s.scheduleNames(p.Member.ChannelID)...)
	if first.After(p.Since) {
		p.Since = first
	}
	return p, broadcasts, err
}

func (s *Server) summary(c *echo.Context) error {
	p, broadcasts, err := s.loadSummary(c)
	if err != nil {
		return err
	}
	if len(broadcasts) > 0 {
		p.Summary = s.summarize(p.Member.ChannelID, broadcasts)
	}
	if p.Member.ChannelID != "" && p.Year == time.Now().In(jst).Year() {
		if p.Numbers, err = s.store.ChannelNumbers(c.Request().Context(), p.Member.ChannelID); err != nil {
			return err
		}
	}
	return c.Render(http.StatusOK, "summary.html", p)
}

// breakdownPage は、まとめの1つの数の内訳。Entries の1件は、同じコラボを配信した枠をまとめたもの
type breakdownPage struct {
	summaryPage
	Heading string
	Entries [][]broadcast
	person  func(name string) Member
}

// Person は、ホロジュールでの名前からメンバーを返す
func (p breakdownPage) Person(name string) Member { return p.person(name) }

func (s *Server) breakdown(c *echo.Context) error {
	loaded, broadcasts, err := s.loadSummary(c)
	if err != nil {
		return err
	}
	p := breakdownPage{summaryPage: loaded, person: s.person}
	p.Title = "推しのまとめの内訳"
	id, with := p.Member.ChannelID, s.memberName(c.QueryParam("with"))
	pick := func(keep func(b broadcast, own bool) bool) {
		for _, b := range broadcasts {
			if keep(b, s.scheduleID(b.Host) == id) {
				p.Entries = append(p.Entries, []broadcast{b})
			}
		}
	}
	switch c.QueryParam("show") {
	case "own":
		p.Heading = p.Member.Name + "の配信"
		pick(func(_ broadcast, own bool) bool { return own })
	case "guest":
		p.Heading = p.Member.Name + "が出演した、ほかの人の配信"
		pick(func(b broadcast, own bool) bool { return !own && !b.official() })
	case "official":
		p.Heading = p.Member.Name + "が出演した、公式チャンネルの配信"
		pick(func(b broadcast, own bool) bool { return !own && b.official() })
	case "collab":
		p.Heading = p.Member.Name + "と" + s.person(with).Name + "のコラボ"
		p.Entries = s.collabs(broadcasts, id, false)[with]
	case "together":
		p.Heading = p.Member.Name + "と" + s.person(with).Name + "の、公式チャンネルでの共演"
		p.Entries = s.collabs(broadcasts, id, true)[with]
	}
	if p.Heading == "" || p.Member.ChannelID == "" {
		return c.Redirect(http.StatusSeeOther, "/stats")
	}
	slices.Reverse(p.Entries)
	return c.Render(http.StatusOK, "breakdown.html", p)
}

func (s *Server) summarize(channelID string, broadcasts []broadcast) *summary {
	v := &summary{}
	days, kinds := map[string]bool{}, map[string]int{}
	var week [7][24 / bandHours]int
	for _, b := range broadcasts {
		if s.scheduleID(b.Host) != channelID {
			if b.official() {
				v.Official++
			} else {
				v.Guest++
			}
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

	v.Partners = s.partnerList(s.collabs(broadcasts, channelID, false))
	v.Together = s.partnerList(s.collabs(broadcasts, channelID, true))
	for _, mark := range streamMarks {
		if kinds[mark.Label] > 0 {
			v.Kinds = append(v.Kinds, kindCount{mark.Label, kinds[mark.Label]})
		}
	}
	slices.SortStableFunc(v.Kinds, func(a, b kindCount) int { return cmp.Compare(b.Count, a.Count) })
	return v
}

// partnerList は、回数の多い順に並べる
func (s *Server) partnerList(collabs map[string][][]broadcast) (list partnerList) {
	var all []partnerCount
	for _, name := range slices.Sorted(maps.Keys(collabs)) {
		all = append(all, partnerCount{s.person(name), name, len(collabs[name])})
	}
	slices.SortStableFunc(all, func(a, b partnerCount) int { return cmp.Compare(b.Count, a.Count) })
	top := min(len(all), shownPartners)
	return partnerList{all[:top], all[top:]}
}

// person は、ホロジュールでの名前からメンバーを返す。登録のない人は、名前だけになる
func (s *Server) person(name string) Member {
	if id := s.scheduleID(name); id != "" {
		return s.member(id)
	}
	return Member{Name: name}
}
