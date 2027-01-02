package main

import (
	"fmt"
	"html"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSummaryOfOneYear(t *testing.T) {
	a, b, _ := memberApp(t)
	a.fakeSync("ok")
	_, body := b.do("GET", "/stats", nil)
	check(t, strings.Contains(body, "推しを選ぶと、配信の回数"), body)

	oshi, other := a.server.members[0], a.server.members[1]
	a.store.db.Exec("INSERT INTO favorites VALUES (1, ?), (1, ?)", oshi.ChannelID, other.ChannelID)
	_, body = b.do("GET", "/stats", nil)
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

	page := "/stats?member=" + oshi.ChannelID + "&year="
	_, body = b.do("GET", page+"2025", nil)
	text := strings.Join(strings.Fields(body), " ")
	for _, want := range []string{
		">4<small>回</small></a></dd></div> <div><dt>配信した日", "<dt>配信した日</dt><dd>4<small>日", "</small>6<small>時間", "show=guest\">3<small>回", "show=official\">1<small>回",
		"土曜日の21〜24時に始まる配信が、いちばん多いです", "1月1日から記録した", "終わった時刻が分かる3回分",
		`<th scope="row">土</th>`, `<td data-level="2">2</td>`, `<td data-level="1">1</td>`,
		"外の人 1回の内訳", other.Name + " 3回の内訳", "<span>歌枠</span><b>1回</b>"} {
		check(t, strings.Contains(text, want), "missing "+want)
	}
	close, official, found := strings.Cut(text, "公式チャンネルでの共演")
	check(t, found && strings.Contains(official, "公式の人 1回の内訳") && !strings.Contains(official, other.Name), "official broadcasts should be counted apart")
	check(t, strings.Contains(close, "公式の人 1回の内訳") && !strings.Contains(text, "ホロライブ</span>"), "large events are collabs, and the official channel is nobody's partner")

	// 内訳の件数は、まとめの数と同じになる
	for query, want := range map[string][]string{
		"own": {"sat2", "gap", "first", "sat1"}, "guest": {"guest", "again", "party"}, "official": {"official"},
		"collab&with=" + url.QueryEscape(other.Name): {"sat1", "guest", "again", "party"}, "together&with=" + url.QueryEscape("公式の人"): {"official"},
	} {
		_, body := b.do("GET", "/stats/details?member="+oshi.ChannelID+"&year=2025&show="+query, nil)
		for _, id := range []string{"old", "first", "sat1", "sat2", "guest", "again", "official", "party", "video", "apart", "gap"} {
			shown := strings.Contains(body, "watch?v="+id+"\"")
			check(t, shown == slices.Contains(want, id), fmt.Sprintf("%s: %s is shown: %t", query, id, shown))
		}
		times := len(want)
		if strings.HasPrefix(query, "collab") {
			times-- // 両方の枠で配信したもの
		}
		check(t, strings.Contains(body, fmt.Sprintf("2025年に%d回ありました", times)), query)
	}
	resp, _ := b.do("GET", "/stats/details?show=unknown", nil)
	check(t, resp.StatusCode == http.StatusSeeOther, "an unknown breakdown should lead back")
	_, body = b.do("GET", page+"2024", nil)
	check(t, strings.Contains(body, ">1<small>回</small></a>") && strings.Contains(body, "12月31日から記録した"), body)
	_, body = b.do("GET", "/stats?member=UCunknown&year=1", nil)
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
	_, body := b.do("GET", "/stats", nil)
	check(t, strings.Contains(body, "2,010,000人</b></dd>"), "nothing to compare with yet")
	add(20, 2000000)
	add(10, 1990000)
	a.store.db.Exec("INSERT INTO viewers VALUES ('v1', 1, ?, 900), ('v2', 2, ?, 12345), ('v3', 3, 'UCother', 99999)", id, id)
	_, body = b.do("GET", "/stats", nil)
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
		got := map[string]int{}
		for name, collabs := range s.collabs(c.broadcasts, s.scheduleID(oshi), false) {
			got[name] = len(collabs)
		}
		check(t, maps.Equal(got, c.want), fmt.Sprintf("%s: %v", name, got))
	}
}

// 画面に出す名前がホロジュールと違う相手でも、回数のリンクから内訳を開ける
func TestBreakdownLinksWork(t *testing.T) {
	a, b, _ := memberApp(t)
	a.fakeSync("ok")
	oshi := a.server.member(a.server.scheduleID("さくらみこ"))
	a.store.db.Exec("INSERT INTO favorites VALUES (1, ?)", oshi.ChannelID)
	start := time.Now().Add(-time.Minute)
	a.saveHistory("collab", oshi.Name, `["Risu","ラプラス","外の人 & 友達"]`, start, time.Minute)
	a.saveHistory("official", "ホロライブ", `["さくらみこ","Calli"]`, start, time.Minute)
	_, body := b.do("GET", "/stats", nil)
	check(t, strings.Contains(body, a.server.person("Risu").Name+" 1回の内訳") && a.server.person("Risu").Name != "Risu", body)
	links := regexp.MustCompile(`href="(/stats/details[^"]+)"`).FindAllStringSubmatch(body, -1)
	check(t, len(links) == 6, fmt.Sprint(links)) // 配信、公式への出演、相手4人
	for _, link := range links {
		_, page := b.do("GET", html.UnescapeString(link[1]), nil)
		check(t, strings.Contains(page, "年に1回ありました"), link[1])
	}
}

// 推しでないメンバーも、推しに登録せずに見られる
func TestSummaryOfOtherMembers(t *testing.T) {
	a, b, _ := memberApp(t)
	a.fakeSync("ok")
	oshi, other, third := a.server.members[0], a.server.members[1], a.server.members[2]
	a.saveHistory("other", a.server.scheduleNames(other.ChannelID)[0], `["外の人"]`, time.Now().Add(-time.Minute), time.Minute)
	a.store.db.Exec("UPDATE history SET ended_at = 0") // 終わった時刻は分からない
	get := func(path string) string {
		resp, body := b.do("GET", path, nil)
		check(t, resp.StatusCode == http.StatusOK, path+": "+resp.Status)
		return html.UnescapeString(body)
	}
	title := func(m Member) string { return m.Name + "の" + strconv.Itoa(time.Now().In(jst).Year()) + "年" }

	body := get("/stats")
	check(t, strings.Contains(body, "推しを選ぶと") && strings.Contains(body, "ほかのメンバーを追加"), "members can be added before choosing any oshi")
	check(t, strings.Contains(get("/stats?member="+other.ChannelID), title(other)), "without any oshi")

	a.store.db.Exec("INSERT INTO favorites VALUES (1, ?)", oshi.ChannelID)
	check(t, strings.Contains(get("/stats"), title(oshi)), "an oshi comes first")
	body = get("/stats?member=" + other.ChannelID + "&also=" + third.ChannelID + ",UCunknown," + oshi.ChannelID)
	check(t, strings.Contains(body, title(other)) && !strings.Contains(body, "UCunknown"), body)
	check(t, strings.Contains(body, "まだ分かりません") && strings.Contains(body, "配信が終わってから数えます"), "the reason should be shown")
	check(t, strings.Count(body, "を外す") == 2 && !strings.Contains(body, oshi.Name+"を外す"), "only added members can be removed")
	// 追加したメンバーは、内訳を見て戻っても残る
	link := regexp.MustCompile(`/stats/details[^"]+show=own`).FindString(body)
	body = get(link)
	check(t, strings.Contains(body, "watch?v=other") && strings.Contains(body, title(other)+"に戻る"), body)
	back := regexp.MustCompile(`/stats\?[^"]+`).FindString(body)
	check(t, strings.Count(get(back), "を外す") == 2, back)
	// 見ているメンバーを外すと、推しに戻る
	remove := regexp.MustCompile(`href="([^"]+)" aria-label="` + other.Name + `を外す"`).FindStringSubmatch(get(back))
	body = get(remove[1])
	check(t, strings.Contains(body, title(oshi)) && strings.Count(body, "を外す") == 1, remove[1])
	var favorites int
	a.store.db.QueryRow("SELECT count(*) FROM favorites").Scan(&favorites)
	check(t, favorites == 1, "looking should not change the oshi")
}

// YouTube での時刻が分かれば、記録が止まっていた間の配信も数え、正確な長さを使う
func TestBroadcastsUseExactTimes(t *testing.T) {
	a, _, _ := memberApp(t)
	start := time.Now().Add(-24 * time.Hour).Truncate(time.Second)
	for _, id := range []string{"missed", "upcoming", "live", "late"} {
		a.saveHistory(id, "h", "[]", start, 0)
	}
	a.saveHistory("estimated", "h", "[]", start, 2*time.Hour)
	a.saveHistory("exact", "h", "[]", start, 2*time.Hour)
	a.store.db.Exec("UPDATE history SET live_at = start_at, ended_at = start_at + 90000 WHERE video_id = 'late'")
	save := func(id string, started, length int64) {
		ended := int64(0)
		if length > 0 {
			ended = started + length
		}
		a.store.db.Exec("INSERT INTO exact_times VALUES (?, ?, ?, 1)", id, started, ended)
	}
	save("missed", start.Unix(), 3600)
	save("live", start.Unix(), 0)
	save("exact", start.Unix(), 5000)
	save("estimated", 0, 0) // 動画がなくなった
	found, err := a.store.Broadcasts(t.Context(), start, start.Add(time.Second))
	got := map[string]time.Duration{}
	for _, b := range found {
		got[b.VideoID] = b.Length
	}
	check(t, err == nil && maps.Equal(got, map[string]time.Duration{
		"missed": time.Hour, "live": 0, "late": 0, "estimated": 2 * time.Hour, "exact": 5000 * time.Second}), fmt.Sprint(got, err))
}
