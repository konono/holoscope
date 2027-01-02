package main

import (
	"strings"
	"testing"
	"time"
)

func (a *app) saveHistory(id, host, guests string, start time.Time, length time.Duration) {
	live, ended := int64(0), int64(0)
	if length > 0 {
		live, ended = start.Add(length).Unix(), start.Add(length).Unix()
	}
	if _, err := a.store.db.Exec("INSERT INTO history VALUES (?, ?, ?, ?, ?, 1, ?, ?, 0, 0)", id, host, "T-"+id, guests, start.Unix(), live, ended); err != nil {
		a.t.Fatal(err)
	}
}

func TestLiveStreamsAreOrderedByCloseness(t *testing.T) {
	a, b, _ := memberApp(t)
	a.fakeSync("ok")
	now := time.Now()
	_, body := b.do("GET", "/live", nil)
	check(t, strings.Contains(body, "配信を調べられていません") && strings.Contains(body, "推しを選ぶ</a>と"), body)

	// 記念日が近くない4人で試す
	var members []Member
	for _, m := range a.server.members {
		if len(memorials([]Member{m}, now)) == 0 {
			members = append(members, m)
		}
	}
	oshi, partner, fresh, other := members[0], members[1], members[2], members[3]
	a.store.db.Exec("INSERT INTO favorites VALUES (1, ?)", oshi.ChannelID)
	day := now.AddDate(0, 0, -3)
	// 両方の枠で配信したコラボは1回と数える。古いもの、動画、始まらなかった予定は数えない
	a.saveHistory("c1", oshi.Name, `["`+partner.Name+`"]`, day, time.Hour)
	a.saveHistory("c2", partner.Name, `["`+oshi.Name+`", "外の人"]`, day.Add(time.Minute), time.Hour)
	a.saveHistory("c3", oshi.Name, `["`+other.Name+`"]`, now.AddDate(0, 0, -100), time.Hour)
	a.saveHistory("c4", oshi.Name, `["`+other.Name+`"]`, day, 0)
	stream := func(id, host string, minutes, viewers int, mentions ...string) catalogStream {
		return catalogStream{ID: id, Title: "T-" + id, Live: true, Host: host, Channel: "Ch." + id, Mentions: mentions,
			Started: now.Add(-time.Duration(minutes) * time.Minute).Unix(), Viewers: viewers}
	}
	ended := stream("ended", oshi.ChannelID, 90, 0)
	ended.Live = false
	a.saveCatalog(now, ended,
		stream("other", other.ChannelID, 50, 99999), stream("other2", other.ChannelID, 45, 1), stream("fresh", fresh.ChannelID, 5, 0),
		stream("partner", partner.ChannelID, 60, 20), stream("guest", "UCoutside", 70, 1234, oshi.ChannelID),
		stream("own", oshi.ChannelID, 80, 10), stream("outside", "UCoutside", 1, 5))
	_, body = b.do("GET", "/live", nil)
	last := 0
	for _, text := range []string{"推しの配信</h3>", "T-guest", "T-own", "推しとコラボした人の配信", "最近3か月で" + oshi.Name + "と1回コラボ", "T-partner",
		"はじまったばかりの配信", "T-fresh", "ほかの配信", "T-other2", "T-other<"} {
		at := strings.Index(body, text)
		check(t, at > last, "out of order: "+text)
		last = at
	}
	check(t, strings.Contains(body, "1,234人が視聴中") && strings.Count(body, "人が視聴中") == 5, body)
	check(t, !strings.Contains(body, "T-ended") && !strings.Contains(body, "T-outside"), "only live streams of listed members")
	check(t, strings.Contains(body, other.Name+"</span>"), "the host should be shown")

	a.saveCatalog(now.Add(-time.Hour), stream("old", oshi.ChannelID, 5, 1))
	_, body = b.do("GET", "/live", nil)
	check(t, !strings.Contains(body, "T-old"), "old results must not be shown as live")
}

func TestHomeShowsViewers(t *testing.T) {
	a, b, _ := memberApp(t)
	a.fakeSync("ok")
	a.choose(b)
	a.server.runner.runPending(t.Context())
	id := a.server.members[0].ChannelID
	a.store.db.Exec("INSERT INTO streams VALUES (1, 'now', 'A', 1798801200, 1, ?, ?, '', 0, 0, 0, 0)", id, id)
	a.saveCatalog(time.Now(), catalogStream{ID: "now", Live: true, Viewers: 1234567})
	_, body := b.do("GET", "/", nil)
	check(t, strings.Contains(body, "1,234,567人が視聴中"), body)
}
