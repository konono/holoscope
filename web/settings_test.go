package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

const testWebhook = "https://discord.com/api/webhooks/123/webhook-secret"

type fakeDiscord struct {
	status int
	err    error
	sent   []string
}

func (d *fakeDiscord) RoundTrip(r *http.Request) (*http.Response, error) {
	if d.err != nil {
		return nil, d.err
	}
	body, _ := io.ReadAll(r.Body)
	d.sent = append(d.sent, r.URL.String()+" "+string(body))
	return &http.Response{StatusCode: d.status, Header: http.Header{"Location": {"https://evil.example/"}},
		Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
}

func memberApp(t *testing.T) (*app, *browser, *fakeDiscord) {
	a := newApp(t)
	d := &fakeDiscord{status: 204}
	a.server.discord.Transport = d
	b := a.browser()
	b.login()
	return a, b, d
}

func TestFavorites(t *testing.T) {
	a, b, _ := memberApp(t)
	m := a.server.members
	_, body := b.do("GET", "/oshi", nil)
	check(t, strings.Count(body, `name="channel"`) == len(m)+1 && !strings.Contains(body, " checked"), "all members should be listed, unchecked (白上フブキ twice)")

	form := url.Values{"channel": {m[0].ChannelID, m[1].ChannelID, m[1].ChannelID, "UCunknown"}}
	resp, _ := b.do("POST", "/oshi", form)
	check(t, resp.Header.Get("Location") == "/?done=oshi" && a.count("favorites") == 2, "only known members should be saved once")
	_, body = b.do("GET", "/?done=oshi", nil)
	check(t, strings.Contains(body, `<li data-member="`+m[0].ChannelID) && !strings.Contains(body, `<li data-member="`+m[2].ChannelID) && strings.Contains(body, "推しを保存しました"), body)

	a.google.sub, a.google.email = "sub-2", "other@example.com"
	other := a.browser()
	other.login()
	_, body = other.do("GET", "/oshi", nil)
	check(t, !strings.Contains(body, " checked"), "another user's favorites must not be visible")
	other.do("POST", "/oshi", nil)
	check(t, a.count("favorites") == 2, "another user's favorites must not change")

	b.login()
	_, body = b.do("GET", "/oshi", nil)
	check(t, strings.Count(body, " checked") == 0, "the browser now belongs to the other account")
	a.google.sub, a.google.email = "sub-1", "friend@example.com"
	b.login()
	_, body = b.do("GET", "/oshi", nil)
	check(t, strings.Count(body, " checked") == 2, "favorites should survive a new login")

	b.do("POST", "/oshi", nil)
	check(t, a.count("favorites") == 0, "all favorites can be removed")
	b.do("POST", "/oshi", form)
	b.do("POST", "/account/delete", nil)
	check(t, a.count("favorites") == 0, "favorites should be deleted with the account")
}

func TestNotificationTypes(t *testing.T) {
	_, b, _ := memberApp(t)
	b.do("POST", "/notifications", url.Values{"webhook": {testWebhook}})
	b.do("POST", "/notifications", url.Values{"webhook": {testWebhook + "2"}, "name": {" 友だちの \n<b>サーバー "}})
	_, body := b.do("GET", "/notifications", nil)
	check(t, strings.Count(body, " checked") == 8, "all types should be on by default")
	check(t, strings.Contains(body, ">送り先 1</h3>") && strings.Contains(body, ">友だちの &lt;b&gt;サーバー</h3>"), body)

	b.do("POST", "/notifications/2", url.Values{"soon": {"1"}, "name": {"配信部屋"}})
	_, body = b.do("GET", "/notifications", nil)
	check(t, strings.Count(body, " checked") == 5 && strings.Contains(body, ">配信部屋</h3>"), "only the chosen destination should change")
	_, home := b.do("GET", "/", nil)
	check(t, strings.Contains(home, "<li>送り先 1</li><li>配信部屋</li>"), home)
	b.do("POST", "/notifications/1", nil)
	_, home = b.do("GET", "/", nil)
	check(t, !strings.Contains(home, "<li>送り先 1</li>") && strings.Contains(home, "利用中"), "a destination can be paused")
}

func TestDestinationsBelongToOneUser(t *testing.T) {
	a, b, d := memberApp(t)
	b.do("POST", "/notifications", url.Values{"webhook": {testWebhook}, "name": {"自分用"}})
	a.google.sub, a.google.email = "sub-2", "other@example.com"
	other := a.browser()
	other.login()
	_, body := other.do("GET", "/notifications", nil)
	check(t, !strings.Contains(body, "</h3>") && !strings.Contains(body, `/notifications/1`), "another user's destinations must not be visible")
	for path, want := range map[string]int{"/notifications/1": 404, "/notifications/1/test": 404, "/notifications/1/remove": 303, "/notifications/x": 404} {
		resp, _ := other.do("POST", path, url.Values{"name": {"乗っ取り"}})
		check(t, resp.StatusCode == want, path)
	}
	check(t, len(d.sent) == 0, "nothing should be sent")
	_, body = b.do("GET", "/notifications", nil)
	check(t, strings.Contains(body, ">自分用</h3>") && strings.Count(body, " checked") == 4, "another user must not change it")
}

func TestDestinationLimits(t *testing.T) {
	a, b, _ := memberApp(t)
	add := func(n int) int {
		resp, _ := b.do("POST", "/notifications", url.Values{"webhook": {fmt.Sprint(testWebhook, n)}})
		return resp.StatusCode
	}
	check(t, add(1) == 303 && add(1) == 409 && a.count("webhooks") == 1, "the same URL should not be sent to twice")
	for n := 2; n <= maxDestinations; n++ {
		check(t, add(n) == 303, "should be added")
	}
	_, body := b.do("GET", "/notifications", nil)
	check(t, add(99) == 409 && a.count("webhooks") == maxDestinations && !strings.Contains(body, "送り先を追加する"), "no more than the limit")
	b.do("POST", "/notifications/2/remove", nil)
	check(t, add(99) == 303, "there is room again")
	_, body = b.do("GET", "/notifications", nil)
	check(t, strings.Count(body, ">送り先 2</h3>") == 1, "a name should not be used twice")
	b.do("POST", "/account/delete", nil)
	check(t, a.count("webhooks") == 0, "destinations should be deleted with the account")
}

func TestHomeShowsFavorites(t *testing.T) {
	_, b, _ := memberApp(t)
	miko, lui := "UC-hM6YJuNYVAmUWxeIr9FeA", "UCs9_O1tRPMQTHQ-N_L6FU2g"
	b.do("POST", "/oshi", url.Values{"channel": {lui, miko}})
	_, body := b.do("GET", "/", nil)
	check(t, strings.Index(body, "<dt>0期生</dt>") < strings.Index(body, "<dt>秘密結社holoX</dt>") && strings.Contains(body, "<dt>0期生</dt>"), body)
	check(t, strings.Contains(body, `href="https://hololive.hololivepro.com/talents/sakuramiko/"`) && strings.Contains(body, "🌸"), body)
}

func TestWebhook(t *testing.T) {
	var logs bytes.Buffer
	original := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(original)

	a, b, d := memberApp(t)
	resp, _ := b.do("POST", "/notifications/1/test", nil)
	check(t, resp.StatusCode == 404 && len(d.sent) == 0, "nothing to test yet")
	resp, _ = b.do("POST", "/notifications", url.Values{"webhook": {"https://evil.example/api/webhooks/1/x"}})
	check(t, resp.StatusCode == 400, "other hosts must be refused")

	b.do("POST", "/notifications", url.Values{"webhook": {testWebhook}})
	_, body := b.do("GET", "/notifications?done=webhook", nil)
	check(t, strings.Contains(body, ">送り先 1</h3>") && !strings.Contains(body, "webhook-secret"), "the URL must not be shown again")
	files, _ := filepath.Glob(a.path + "*")
	for _, file := range files {
		content, _ := os.ReadFile(file)
		check(t, !bytes.Contains(content, []byte("webhook-secret")), file+" contains a plain webhook")
	}

	resp, _ = b.do("POST", "/notifications/1/test", nil)
	check(t, resp.StatusCode == 303 && len(d.sent) == 1 && strings.HasPrefix(d.sent[0], testWebhook+" "), "a test message should be sent")
	resp, _ = b.do("POST", "/notifications/1/test", nil)
	check(t, resp.StatusCode == 429 && len(d.sent) == 1, "repeated tests should be limited")

	for _, test := range []struct {
		status int
		err    error
		text   string
	}{{404, nil, "作り直し"}, {500, nil, "送れませんでした"}, {302, nil, "送れませんでした"}, {0, errors.New("offline"), "送れませんでした"}} {
		a.server.lastTest = map[int64]time.Time{}
		d.status, d.err, d.sent = test.status, test.err, nil
		resp, body = b.do("POST", "/notifications/1/test", nil)
		check(t, resp.StatusCode == 502 && strings.Contains(body, test.text) && len(d.sent) <= 1, body)
	}
	check(t, strings.Contains(logs.String(), "offline") && !strings.Contains(logs.String(), "webhook-secret"), "logs must not contain the webhook")

	b.do("POST", "/notifications/1/remove", nil)
	_, body = b.do("GET", "/notifications", nil)
	check(t, !strings.Contains(body, "送り先 1"), "the webhook should be removed")
}

func TestSettingsNeedLogin(t *testing.T) {
	a := newApp(t)
	for _, p := range [][2]string{{"GET", "/oshi"}, {"POST", "/oshi"}, {"GET", "/notifications"}, {"POST", "/notifications"},
		{"POST", "/notifications/1"}, {"POST", "/notifications/1/remove"}, {"POST", "/notifications/1/test"}} {
		resp, _ := a.browser().do(p[0], p[1], nil)
		check(t, resp.StatusCode == 303 && resp.Header.Get("Location") == "/", p[1]+" needs a login")
	}
}

func TestParseWebhookURL(t *testing.T) {
	for _, ok := range []string{testWebhook, " " + testWebhook + "/ ", "https://discordapp.com/api/v10/webhooks/123/webhook-secret"} {
		got, err := ParseWebhookURL(ok)
		check(t, err == nil && got == testWebhook, ok)
	}
	for _, bad := range []string{"", "http://discord.com/api/webhooks/1/x", "https://discord.com.evil.example/api/webhooks/1/x",
		"https://discord.com@evil.example/api/webhooks/1/x", "https://discord.com:8443/api/webhooks/1/x", "https://127.0.0.1/api/webhooks/1/x",
		"https://discord.com/api/webhooks/1/../../users", "https://discord.com/api/webhooks/1/x%2F..", "https://discord.com/api/webhooks/1/x?wait=true"} {
		_, err := ParseWebhookURL(bad)
		check(t, err != nil, "should be refused: "+bad)
	}
}

func TestLoadMembers(t *testing.T) {
	members, err := LoadMembers("../holoscope/members.toml")
	check(t, err == nil && len(members) == 91, "the shared list should be readable")
	path := filepath.Join(t.TempDir(), "members.toml")
	for _, bad := range []string{"", `"a" = "x"`, "[section]"} {
		os.WriteFile(path, []byte(bad), 0o600)
		_, err := LoadMembers(path)
		check(t, err != nil, "should be refused: "+bad)
	}
}

// members.toml と画面の分類が一致し、全員がどこか1か所に並ぶ（兼任の白上フブキだけは2か所）
func TestMembersAreGrouped(t *testing.T) {
	members, err := LoadMembers("../holoscope/members.toml")
	if err != nil {
		t.Fatal(err)
	}
	known, used := map[string]bool{}, map[string]bool{}
	for _, m := range members {
		known[m.Name] = true
	}
	use := func(name string) {
		check(t, known[name] && !used[name], "missing in members.toml or used twice: "+name)
		used[name] = true
	}
	for _, g := range groups {
		for _, l := range g.listed {
			if g.ID != "gamers" || l.key != "白上フブキ" {
				use(l.key)
			}
		}
	}
	for _, name := range unlisted {
		use(name)
	}
	arranged, all := arrange(append(members, Member{Name: "新メンバー", ChannelID: "new"}))
	check(t, len(all) == len(members)+1-len(unlisted), "everyone except the unlisted should be selectable")
	both := 0
	for _, g := range arranged {
		for _, m := range g.Members {
			if m.Name == "白上フブキ" {
				both++
			}
		}
	}
	check(t, both == 2, "白上フブキ should be in both 1期生 and ゲーマーズ")
	// 「箱推しする」は期・ユニットの全員を選ぶので、公式チャンネルを混ぜない
	for _, g := range arranged {
		for _, m := range g.Members {
			check(t, strings.Contains(m.Name, "公式") == false || g.ID == "official", "not a person: "+m.Name)
			check(t, m.Fans != "" || g.ID == "official" || m.Name == "新メンバー", "no fan name: "+m.Name)
		}
	}
	last := arranged[len(arranged)-1]
	check(t, last.Name == "そのほか" && len(last.Members) == 1 && last.Members[0].ChannelID == "new", "a new member should be selectable")
}

// 前のバージョンで作られた DB が、データを失わずに更新される
func TestUpgradeDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	box, _ := NewBox(make([]byte, 32))
	all := migrations
	migrations = all[:1]
	old, err := OpenStore(path, box)
	migrations = all
	if err != nil {
		t.Fatal(err)
	}
	u, err := old.SaveLogin(t.Context(), "sub", "a@example.com", "refresh")
	old.Close()
	check(t, err == nil, "should save with the old schema")
	s, err := OpenStore(path, box)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	token, err := s.RefreshToken(t.Context(), u)
	v, err2 := s.Settings(t.Context(), u.ID)
	check(t, err == nil && token == "refresh" && err2 == nil && len(v.Destinations) == 0, "data should survive")
}

// 送り先が1つだったバージョンの設定と、送信済みの記録を引き継ぐ
func TestUpgradeToSeveralDestinations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	box, _ := NewBox(make([]byte, 32))
	all := migrations
	at := slices.IndexFunc(all, func(sql string) bool { return strings.Contains(sql, "CREATE TABLE webhooks") })
	migrations = all[:at]
	old, err := OpenStore(path, box)
	migrations = all
	if err != nil {
		t.Fatal(err)
	}
	for _, sql := range []string{
		"INSERT INTO users (id, google_sub, email, refresh_token, created_at, discord_webhook, notify_added, webhook_failed) VALUES (7, 'sub', 'a@example.com', x'00', 0, ?, 0, 1)",
		"INSERT INTO users (id, google_sub, email, refresh_token, created_at) VALUES (8, 'sub8', 'b@example.com', x'00', length(?))",
		"INSERT INTO soon_sent (user_id, video_id, start_at, retry_at, text) VALUES (7, 'v', 5, length(?), 'text'), (8, 'v', 5, 0, '')"} {
		if _, err := old.db.Exec(sql, box.Seal([]byte(testWebhook), webhookContext("sub"))); err != nil {
			t.Fatal(err)
		}
	}
	old.Close()
	s, err := OpenStore(path, box)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	got, _ := s.Destinations(t.Context(), 7)
	want := []Destination{{ID: 1, Name: "送り先 1", Notify: Notify{Changed: true, Started: true, Soon: true}, Failed: true}}
	check(t, slices.Equal(got, want), "the destination and its types should survive")
	webhook, err := s.Webhook(t.Context(), &User{ID: 7, GoogleSub: "sub"}, 1)
	check(t, err == nil && webhook == testWebhook, "the URL should survive")
	var rows int
	s.db.QueryRow("SELECT count(*) FROM soon_sent WHERE webhook_id = 1 AND video_id = 'v' AND start_at = 5 AND text = 'text'").Scan(&rows)
	check(t, rows == 1, "sent notices should not be sent again")
}

// 取得した時刻が分からない配信一覧を、新しいものとして残さない
func TestUpgradeDropsStreamsOfUnknownAge(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	box, _ := NewBox(make([]byte, 32))
	all := migrations
	at := slices.IndexFunc(all, func(sql string) bool { return strings.Contains(sql, "streams_at") })
	migrations = all[:at]
	old, err := OpenStore(path, box)
	migrations = all
	if err != nil {
		t.Fatal(err)
	}
	// 1: 成功、2: 一部だけ成功、3: 失敗が続いている、4: 最初の同期の前に選び直した
	for _, sql := range []string{
		`INSERT INTO users (id, google_sub, email, refresh_token, created_at, sync_status, synced_at) VALUES
			(1, 'a', 'a', x'00', 0, 'ok', 100), (2, 'b', 'b', x'00', 0, 'partial', 200),
			(3, 'c', 'c', x'00', 0, 'error', 300), (4, 'd', 'd', x'00', 0, '', 0)`,
		"INSERT INTO streams (user_id, video_id, title, start_at, live) SELECT id, 'v', 'T', 1, 0 FROM users"} {
		if _, err := old.db.Exec(sql); err != nil {
			t.Fatal(err)
		}
	}
	old.Close()
	s, err := OpenStore(path, box)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var ages, kept string
	s.db.QueryRow("SELECT group_concat(streams_at) FROM (SELECT streams_at FROM users ORDER BY id)").Scan(&ages)
	s.db.QueryRow("SELECT group_concat(user_id) FROM (SELECT user_id FROM streams ORDER BY user_id)").Scan(&kept)
	check(t, ages == "100,200,0,0" && kept == "1,2", "ages "+ages+", kept "+kept)
}

func TestOshi(t *testing.T) {
	members, err := LoadMembers("../holoscope/members.toml")
	if err != nil {
		t.Fatal(err)
	}
	arranged, all := arrange(members)
	show := func(names ...string) string {
		favorites := map[string]bool{}
		for _, m := range all {
			favorites[m.ChannelID] = slices.Contains(names, m.Name)
		}
		var got []string
		for _, g := range oshi(arranged, favorites) {
			line := g.Name + ":"
			if g.All {
				line += "箱推し"
			} else {
				for _, m := range g.Members {
					line += m.Name + ","
				}
			}
			got = append(got, line)
		}
		return strings.Join(got, " ")
	}
	gamers := []string{"白上フブキ", "大神ミオ", "猫又おかゆ", "戌神ころね"}
	for want, names := range map[string][]string{
		"": nil,
		"1期生:白上フブキ, ホロライブゲーマーズ:大神ミオ,": gamers[:2],
		"ホロライブゲーマーズ:箱推し":              gamers,
		"1期生:夏色まつり, ホロライブゲーマーズ:箱推し":   append([]string{"夏色まつり"}, gamers...),
		"公式チャンネル:ホロライブ 公式,":           {"ホロライブ 公式"},
	} {
		check(t, show(names...) == want, show(names...))
	}
}

func TestMemorials(t *testing.T) {
	members, err := LoadMembers("../holoscope/members.toml")
	if err != nil {
		t.Fatal(err)
	}
	_, all := arrange(members)
	color := regexp.MustCompile(`^#[0-9a-f]{6}$`)
	known := 0
	for _, m := range all {
		if m.Fans != "" {
			known++
			check(t, m.Mark != "" && m.Debut != "" && m.Birthday != "" && strings.HasPrefix(m.Tag, "#") && strings.HasPrefix(m.ArtTag, "#"),
				fmt.Sprintf("incomplete profile: %+v", m))
			check(t, m.Color == "" || color.MatchString(m.Color), "invalid color: "+m.Name)
		}
	}
	check(t, known == len(profiles), fmt.Sprintf("%d of %d profiles are used", known, len(profiles)))

	show := func(now string) string {
		at, err := time.Parse(time.RFC3339, now)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, m := range memorials(all, at) {
			if m.Days <= 1 {
				got = append(got, m.When()+m.Who+m.What)
			}
		}
		return strings.Join(got, " ")
	}
	for now, want := range map[string]string{
		"2027-01-11T14:59:00Z": "明日兎田ぺこら誕生日", // 日本時間の1月11日 23:59
		"2027-01-11T15:00:00Z": "今日兎田ぺこら誕生日",
		"2027-02-01T03:00:00Z": "今日フワワ誕生日 明日モココ誕生日",
		"2027-02-28T03:00:00Z": "今日ハコス・ベールズ誕生日",
		"2028-02-29T03:00:00Z": "今日ハコス・ベールズ誕生日",
		"2026-12-31T03:00:00Z": "",
		"2027-01-03T03:00:00Z": "今日常闇トワ7周年 明日姫森ルーナ7周年",
	} {
		check(t, show(now) == want, now+": "+show(now))
	}
}
