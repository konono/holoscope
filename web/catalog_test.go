package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"
)

func (a *app) saveCatalog(at time.Time, streams ...catalogStream) {
	value, _ := json.Marshal(map[string]any{"fetched_at": at.Unix(), "streams": streams})
	if _, err := a.store.db.Exec("INSERT OR REPLACE INTO runner_state VALUES ('catalog', ?)", string(value)); err != nil {
		a.t.Fatal(err)
	}
}

func TestStreamsChangeAsSoonAsFavoritesAreSaved(t *testing.T) {
	a, b, _ := memberApp(t)
	calls := a.fakeSync("ok")
	first, second := a.server.members[0].ChannelID, a.server.members[1].ChannelID
	start := time.Now().Add(time.Hour).Unix()
	a.saveCatalog(time.Now(),
		catalogStream{ID: "own", Title: "OwnStream", Start: start, Host: first, Mentions: []string{second}},
		catalogStream{ID: "same", Title: "SameTime", Start: start, Host: "other", Mentions: []string{first}},
		catalogStream{ID: "collab", Title: "LaterCollab", Start: start + 60, Host: "other", Channel: "Other Ch.", Mentions: []string{first, second}},
		catalogStream{ID: "none", Title: "Nobody", Start: start, Host: "other"})
	choose := func(ids ...string) string {
		b.do("POST", "/oshi", url.Values{"channel": ids})
		_, body := b.do("GET", "/", nil)
		return body
	}
	has := func(body string, want ...string) {
		t.Helper()
		for _, title := range []string{"OwnStream", "SameTime", "LaterCollab", "Nobody", "Tracked"} {
			check(t, strings.Contains(body, title) == strings.Contains(strings.Join(want, " "), title), title+" in "+body)
		}
	}
	has(choose(first), "OwnStream", "LaterCollab")
	check(t, a.count("users WHERE streams_at > 0") == 1, "the age of the streams is unknown")
	check(t, len(*calls) == 0, "the page must not wait for the sync")
	has(choose(second), "OwnStream", "LaterCollab")
	check(t, a.count("streams WHERE video_id = 'own' AND members = '"+second+"'") == 1, "the other member's stream is now a collab")

	// ホロジュールから消えても追跡中の配信は、推しが出る間だけ残す
	a.store.db.Exec("INSERT INTO streams VALUES (1, 'tracked', 'Tracked', ?, 0, ?, ?, '', 0, 0, 0, 0)", start, second, second)
	a.store.db.Exec("UPDATE streams SET moved_from = 7, canceled = 1 WHERE video_id = 'tracked'")
	a.store.db.Exec("UPDATE users SET streams_at = 5")
	has(choose(first, second), "OwnStream", "LaterCollab", "Tracked")
	check(t, a.count("streams WHERE video_id = 'tracked' AND moved_from = 7 AND canceled") == 1, "the changes are forgotten")
	check(t, a.count("users WHERE streams_at = 5") == 1, "kept streams look newer than they are")
	has(choose(first), "OwnStream", "LaterCollab")
	has(choose())

	a.saveCatalog(time.Now().Add(-catalogLifetime-time.Minute), catalogStream{ID: "own", Title: "OwnStream", Start: start, Host: first})
	has(choose(first))
}

func TestRechosenStreamsMatchTheSync(t *testing.T) {
	a, b, _ := memberApp(t)
	a.fakeSync("ok")
	first := a.server.members[0].ChannelID
	past := time.Now().Add(-5 * time.Minute).Unix()
	a.saveCatalog(time.Now().Add(-7*time.Minute),
		catalogStream{ID: "ended", Title: "A", Start: past, Ended: true, Host: first},
		// 終わった自分の枠と同じ時刻のコラボは、同期でも除かれる
		catalogStream{ID: "collab", Title: "B", Start: past, Live: true, Host: "other", Mentions: []string{first}},
		// 予定の時刻を過ぎても始まらない配信は、しばらく残す
		catalogStream{ID: "late", Title: "C", Start: past + 60, Host: first},
		catalogStream{ID: "never", Title: "E", Start: past - 72*3600, Host: first},
		catalogStream{ID: "live", Title: "D", Start: past + 120, Live: true, Started: past + 125, Host: first})
	a.choose(b)
	check(t, a.count(fmt.Sprintf("streams WHERE started_at = %d", past+125)) == 1, "the real start time is kept")
	_, body := b.do("GET", "/", nil)
	check(t, strings.Contains(body, "配信開始から2分"), body)
	check(t, a.count("streams") == 3 && a.count("streams WHERE video_id = 'late' AND NOT live") == 1 && a.count("streams WHERE video_id = 'live'") == 1 && a.count("streams WHERE video_id = 'ended' AND ended") == 1, "the collab and the stream that never started should be left out")
}

// 前回の同期の後に時刻が変わっていたら、推しを選び直した時にも変更前の時刻を正しく残す
func TestRechosenStreamsRememberTheirPreviousStart(t *testing.T) {
	a, b, _ := memberApp(t)
	a.fakeSync("ok")
	first := a.server.members[0].ChannelID
	start := time.Now().Add(3 * time.Hour).Unix()
	for _, tt := range []struct{ start, movedFrom, started, want int64 }{
		{start, 0, 0, 0},
		{start, start - 7200, 0, start - 7200},
		{start - 3600, 0, 0, start - 3600},
		{start - 3600, start - 7200, 0, start - 3600},
		{start - 3600, start - 7200, start, 0},
	} {
		a.store.db.Exec("DELETE FROM streams")
		if _, err := a.store.db.Exec("INSERT INTO streams (user_id, video_id, title, start_at, live, host, members, moved_from) VALUES (1, 'v', 'T', ?, 0, ?, ?, ?)",
			tt.start, first, first, tt.movedFrom); err != nil {
			t.Fatal(err)
		}
		a.saveCatalog(time.Now(), catalogStream{ID: "v", Title: "T", Start: start, Started: tt.started, Live: tt.started > 0, Host: first})
		b.do("POST", "/oshi", url.Values{"channel": {first}})
		check(t, a.count(fmt.Sprintf("streams WHERE video_id = 'v' AND start_at = %d AND moved_from = %d", start, tt.want)) == 1, fmt.Sprint(tt))
	}
}
