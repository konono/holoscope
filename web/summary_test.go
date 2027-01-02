package main

import (
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"
)

func TestSummaryOfOneYear(t *testing.T) {
	a, b, _ := memberApp(t)
	a.fakeSync("ok")
	_, body := b.do("GET", "/matome", nil)
	check(t, strings.Contains(body, "推しを選ぶと、配信の回数"), body)

	oshi, other := a.server.members[0], a.server.members[1]
	a.store.db.Exec("INSERT INTO favorites VALUES (1, ?), (1, ?)", oshi.ChannelID, other.ChannelID)
	_, body = b.do("GET", "/matome", nil)
	check(t, strings.Contains(body, "まだ記録がありません") && !strings.Contains(body, "YouTubeの数"), body)

	at := func(text string) time.Time {
		v, err := time.ParseInLocation("2006-01-02 15:04", text, jst)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	// 2025年1月4日は土曜日。年の境目は日本時間で決める
	a.saveHistory("old", oshi.Name, `[]`, at("2024-12-31 23:59"), time.Hour)
	a.saveHistory("first", oshi.Name, `[]`, at("2025-01-01 00:00"), time.Hour)
	a.saveHistory("sat1", oshi.Name, `["`+other.Name+`","外の人"]`, at("2025-01-04 21:00"), 2*time.Hour)
	a.saveHistory("sat2", oshi.Name, `[]`, at("2025-01-11 23:30"), 3*time.Hour)
	a.saveHistory("guest", other.Name, `["`+oshi.Name+`"]`, at("2025-01-04 21:01"), time.Hour)
	a.saveHistory("again", other.Name, `["`+oshi.Name+`"]`, at("2025-01-04 23:30"), time.Hour) // 同じ日の別のコラボ
	a.saveHistory("official", "ホロライブ", `["`+oshi.Name+`","公式の人"]`, at("2025-01-06 20:00"), time.Hour)
	a.saveHistory("party", other.Name, `["`+oshi.Name+`","c","d","e","公式の人"]`, at("2025-01-07 20:00"), time.Hour)
	a.saveHistory("video", oshi.Name, `[]`, at("2025-01-05 12:00"), 0)
	a.saveHistory("apart", other.Name, `[]`, at("2025-01-05 12:00"), time.Hour)
	// 確認の間が空きすぎて、いつ終わったか分からない配信は、時間に入れない
	a.saveHistory("gap", oshi.Name, `[]`, at("2025-02-03 10:00"), time.Hour)
	a.store.db.Exec("UPDATE history SET ended_at = ended_at + 7200 WHERE video_id = 'gap'")
	a.store.db.Exec("UPDATE history SET title = '【歌枠】' WHERE video_id IN ('sat1', 'guest')")

	page := "/matome?member=" + oshi.ChannelID + "&year="
	_, body = b.do("GET", page+"2025", nil)
	text := strings.Join(strings.Fields(body), " ")
	for _, want := range []string{
		"<dt>配信</dt><dd>4<small>回", "<dt>配信した日</dt><dd>4<small>日", "</small>6<small>時間", "に出演</dt><dd>4<small>回",
		"土曜日の21〜24時に始まる配信が、いちばん多いです", "1月1日から記録した", "終わりを確かめられた3回分",
		`<th scope="row">土</th>`, `<td data-level="2">2</td>`, `<td data-level="1">1</td>`,
		"外の人</span><b>1回</b>", other.Name + "</span><b>2回</b>", "<span>歌枠</span><b>1回</b>"} {
		check(t, strings.Contains(text, want), "missing "+want)
	}
	close, big, found := strings.Cut(text, "公式や大人数の企画での共演")
	check(t, found && strings.Contains(big, other.Name+"</span><b>1回</b>") && strings.Contains(big, "公式の人</span><b>2回"), "missing the big events")
	check(t, !strings.Contains(close, "公式の人") && !strings.Contains(big, "ホロライブ</span>"), "official broadcasts are not a sign of closeness")
	_, body = b.do("GET", page+"2024", nil)
	check(t, strings.Contains(body, "<dd>1<small>回") && strings.Contains(body, "12月31日から記録した"), body)
	_, body = b.do("GET", "/matome?member=UCunknown&year=1", nil)
	check(t, strings.Contains(body, oshi.Name+"の"), "unknown values should be ignored")
}

func TestSummaryShowsYouTubeNumbers(t *testing.T) {
	a, b, _ := memberApp(t)
	a.fakeSync("ok")
	id, now := a.server.members[0].ChannelID, time.Now()
	a.store.db.Exec("INSERT INTO favorites VALUES (1, ?)", id)
	add := func(days, count int) {
		at := now.AddDate(0, 0, -days)
		a.store.db.Exec("INSERT INTO subscribers VALUES (?, ?, ?, ?)", id, (at.Unix()+9*3600)/86400, at.Unix(), count)
	}
	add(0, 2010000)
	_, body := b.do("GET", "/matome", nil)
	check(t, strings.Contains(body, "2,010,000人</b></dd>"), "nothing to compare with yet")
	add(20, 2000000)
	add(10, 1990000)
	a.store.db.Exec("INSERT INTO viewers VALUES ('v1', 1, ?, 900), ('v2', 2, ?, 12345), ('v3', 3, 'UCother', 99999)", id, id)
	_, body = b.do("GET", "/matome", nil)
	check(t, strings.Contains(body, dateLabel(now.AddDate(0, 0, -20))+"から&#43;10,000人"), body)
	check(t, strings.Contains(body, "watch?v=v2") && strings.Contains(body, "12,345人"), body)
	check(t, comma(-1234567) == "-1,234,567" && comma(-123) == "-123" && comma(0) == "0" && comma(1000) == "1,000", "comma")
}

// ホロジュールでの名前が違うメンバーも、同じ人として数える
func TestScheduleNames(t *testing.T) {
	a := newApp(t)
	for name, official := range holoduleNames {
		id := a.server.scheduleID(name)
		check(t, id != "" && id == a.server.scheduleID(official), name)
		check(t, strings.Join(a.server.scheduleNames(id), " ") == official+" "+name, name)
	}
	check(t, a.server.scheduleID("外の人") == "", "unknown names have no channel")
}

func TestPartnersCountEachCollabOnce(t *testing.T) {
	a := newApp(t)
	s := a.server
	oshi, other := "さくらみこ", "大空スバル"
	start := time.Date(2025, 1, 4, 20, 0, 0, 0, jst)
	at := func(minutes int, host string, guests ...string) broadcast {
		return broadcast{Host: host, Guests: guests, Start: start.Add(time.Duration(minutes) * time.Minute)}
	}
	for name, c := range map[string]struct {
		broadcasts []broadcast
		want       map[string]int
	}{
		"both channels":               {[]broadcast{at(0, oshi, other), at(1, other, oshi)}, map[string]int{other: 1}},
		"three channels":              {[]broadcast{at(0, oshi, other, "x"), at(1, other, oshi, "x"), at(2, "x", oshi, other)}, map[string]int{other: 1, "x": 1}},
		"one channel twice":           {[]broadcast{at(0, oshi, other), at(25, oshi, other)}, map[string]int{other: 2}},
		"both channels twice":         {[]broadcast{at(0, oshi, other), at(1, other, oshi), at(25, oshi, other), at(26, other, oshi)}, map[string]int{other: 2}},
		"later on another channel":    {[]broadcast{at(0, oshi, other), at(31, other, oshi)}, map[string]int{other: 2}},
		"another way to write Aki":    {[]broadcast{at(0, "アキロゼ", oshi), at(1, oshi, "アキ・ローゼンタール")}, map[string]int{"アキ・ローゼンタール": 1}},
		"another way to write Laplus": {[]broadcast{at(0, oshi, "ラプラス"), at(90, oshi, "ラプラス・ダークネス")}, map[string]int{"ラプラス・ダークネス": 2}},
	} {
		got := s.partners(c.broadcasts, s.scheduleID(oshi), false)
		check(t, maps.Equal(got, c.want), fmt.Sprintf("%s: %v", name, got))
	}
}
