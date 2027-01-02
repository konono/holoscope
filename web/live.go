package main

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/labstack/echo/v5"
)

const (
	partnerPeriod = 90 * 24 * time.Hour // コラボした人を探す期間
	nearMemorial  = 7                   // 記念日が近いとする日数
	justStarted   = 30 * time.Minute
)

// 「今やっている配信」の見出し。視聴中の人数は添えるだけで、並びには使わない。
// YouTube の規約で、数を使ってチャンネルに順位を付けることはできない
var liveSections = []string{"推しの配信", "推しとコラボした人の配信", "記念日が近い人の配信", "はじまったばかりの配信", "ほかの配信"}

type livePage struct {
	page
	Sections  liveList
	FetchedAt time.Time // 取得できていなければゼロ値
	Favorites bool
}

func (p livePage) At() string { return p.FetchedAt.In(jst).Format("15:04") }

// liveList は、streams.html に渡す形にしたもの
type liveList []streamDay

func (l liveList) Days() []streamDay { return l }

func (s *Server) live(c *echo.Context) error {
	ctx, now, u := c.Request().Context(), time.Now(), c.Get("user").(*User)
	settings, err := s.store.Settings(ctx, u.ID)
	if err != nil {
		return err
	}
	saved, err := readCatalog(ctx, s.store.db)
	if err != nil {
		return err
	}
	broadcasts, err := s.store.Broadcasts(ctx, now.Add(-partnerPeriod), now)
	if err != nil {
		return err
	}
	p := livePage{page: page{Title: "今やっている配信", User: u}, Favorites: len(settings.Favorites) > 0}
	if saved.FetchedAt > 0 {
		p.FetchedAt = time.Unix(saved.FetchedAt, 0)
		p.Sections = s.recommend(saved.Streams, settings.pick(s.members), broadcasts, now)
	}
	return c.Render(http.StatusOK, "live.html", p)
}

// recommend は、配信中のものを、推しとの関わりが深い順に分ける
func (s *Server) recommend(streams []catalogStream, favorites []Member, broadcasts []broadcast, now time.Time) liveList {
	type partner struct {
		name  string
		count int
	}
	closest := map[string]partner{} // チャンネル ID から、いちばん多くコラボした推し
	var ids []string
	for _, m := range favorites {
		ids = append(ids, m.ChannelID)
		for name, collabs := range s.collabs(broadcasts, m.ChannelID, false) {
			if id := s.scheduleID(name); id != "" && len(collabs) > closest[id].count {
				closest[id] = partner{m.Name, len(collabs)}
			}
		}
	}
	near := map[string]memorial{}
	for _, m := range memorials(s.members, now) {
		if _, found := near[m.ChannelID]; !found && m.Days <= nearMemorial {
			near[m.ChannelID] = m
		}
	}

	type entry struct {
		Stream
		order int // 小さいほど先
	}
	sections := make([][]entry, len(liveSections))
	for _, v := range streams {
		if !v.Live {
			continue
		}
		e := entry{Stream: Stream{VideoID: v.ID, Title: v.Title, ChannelTitle: v.Channel, Live: true, Viewers: v.Viewers,
			Host: s.member(v.Host), StartAt: time.Unix(v.Started, 0), StartedAt: time.Unix(v.Started, 0)}}
		appearing := common(v.Mentions, ids)
		if slices.Contains(ids, v.Host) {
			appearing = []string{v.Host}
		}
		for _, id := range appearing {
			e.Members = append(e.Members, s.member(id))
		}
		anniversary, celebrating := near[v.Host]
		with := closest[v.Host]
		section := len(sections) - 1
		switch {
		case len(appearing) > 0:
			section = 0
		case !slices.ContainsFunc(s.members, func(m Member) bool { return m.ChannelID == v.Host }):
			continue // 推しに選べないチャンネル
		case with.count > 0:
			section, e.order = 1, -with.count
			e.Note = fmt.Sprintf("最近3か月で%sと%d回コラボ", with.name, with.count)
		case celebrating:
			section, e.order = 2, anniversary.Days
			e.Note = anniversary.Icon + " " + anniversary.Countdown()
		case now.Sub(e.StartedAt) <= justStarted:
			section = 3
		}
		sections[section] = append(sections[section], e)
	}

	var list liveList
	for i, entries := range sections {
		if len(entries) == 0 {
			continue
		}
		slices.SortStableFunc(entries, func(a, b entry) int {
			if a.order != b.order {
				return a.order - b.order
			}
			return b.StartedAt.Compare(a.StartedAt)
		})
		day := streamDay{Label: liveSections[i]}
		for _, e := range entries {
			day.Streams = append(day.Streams, e.Stream)
		}
		list = append(list, day)
	}
	return list
}

// comma は、数を3桁ごとに区切る
func comma(n int) string {
	text := strconv.Itoa(n)
	for i := len(text) - 3; i > 0 && text[i-1] != '-'; i -= 3 {
		text = text[:i] + "," + text[i:]
	}
	return text
}
