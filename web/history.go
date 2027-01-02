package main

import (
	"context"
	"encoding/json"
	"slices"
	"time"
)

// ホロジュールでの名前が members.toml と違うメンバー
var holoduleNames = map[string]string{
	"アキロゼ": "アキ・ローゼンタール",
	"ラプラス": "ラプラス・ダークネス",
}

// 個人ではなく、公式が配信するチャンネルの、ホロジュールでの名前
var officialHosts = []string{"ホロライブ", "holo EN", "ホロドリ", "holoANroom", "HOLOSTARSEN", "ReGLOSS", "FLOW GLOW", "アソビ★まわり隊！"}

// 同じ相手との、別々の枠での開始がこれより近ければ、同じコラボとみなす
const collabGap = 30 * time.Minute

// broadcast は、記録した1件の配信
type broadcast struct {
	VideoID string
	Title   string
	Host    string   // ホロジュールでの名前
	Guests  []string // 同上
	Start   time.Time
	Length  time.Duration // YouTube での時刻を優先し、なければ推定値。分からなければ0
}

func (b broadcast) cast() []string { return append([]string{b.Host}, b.Guests...) }

// Broadcasts は、from から until までに始まった配信を古い順に返す。動画と、始まらなかった予定は含めない。
// names (ホロジュールでの名前) を渡せば、その人が配信か出演をしたものだけにする
func (s *Store) Broadcasts(ctx context.Context, from, until time.Time, names ...string) ([]broadcast, error) {
	only, err := json.Marshal(names)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT video_id, title, host, collab, start_at, iif(exact_times.length > 0, exact_times.length, history.length)
		FROM history LEFT JOIN exact_times USING (video_id)
		WHERE start_at >= ?1 AND start_at < ?2 AND (live_at > 0 OR started_at > 0) AND (?4 = 0
			OR host IN (SELECT value FROM json_each(?3))
			OR EXISTS (SELECT 1 FROM json_each(collab) WHERE value IN (SELECT value FROM json_each(?3))))
		ORDER BY start_at, video_id`, from.Unix(), until.Unix(), string(only), len(names))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var found []broadcast
	for rows.Next() {
		var b broadcast
		var guests []byte
		var start, length int64
		if err := rows.Scan(&b.VideoID, &b.Title, &b.Host, &guests, &start, &length); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(guests, &b.Guests); err != nil {
			return nil, err
		}
		b.Start = time.Unix(start, 0).In(jst)
		b.Length = time.Duration(length) * time.Second
		found = append(found, b)
	}
	return found, rows.Err()
}

// scheduleID は、ホロジュールでの名前からチャンネル ID を返す。分からなければ空を返す
func (s *Server) scheduleID(name string) string {
	if official := holoduleNames[name]; official != "" {
		name = official
	}
	for id, known := range s.names {
		if known == name {
			return id
		}
	}
	return ""
}

// memberName は、ホロジュールでの名前を、表記の違いをそろえて返す
func (s *Server) memberName(name string) string {
	if id := s.scheduleID(name); id != "" {
		return s.names[id]
	}
	return name
}

// scheduleNames は、メンバーのホロジュールでの名前を返す
func (s *Server) scheduleNames(channelID string) []string {
	names := []string{s.names[channelID]}
	for name, official := range holoduleNames {
		if official == names[0] {
			names = append(names, name)
		}
	}
	return names
}

func (b broadcast) Day() string   { return b.Start.Format("1/2") }
func (b broadcast) Clock() string { return b.Start.Format("15:04") }

// official は、公式チャンネルの配信なら true を返す。公式の企画で一緒に出るのは、仲の良さとは別に数える
func (b broadcast) official() bool { return slices.Contains(officialHosts, b.Host) }

// collabs は、member と一緒に配信した人の名前から、コラボの一覧を古い順に返す。1つのコラボは、それを配信した枠を1つ以上持つ。
// official で、公式チャンネルでの共演と、それ以外のどちらを調べるかを選ぶ。broadcasts は古い順に渡す
func (s *Server) collabs(broadcasts []broadcast, member string, official bool) map[string][][]broadcast {
	found := map[string][][]broadcast{}
	for _, b := range broadcasts {
		cast := b.cast()
		if b.official() != official || !slices.ContainsFunc(cast, func(name string) bool { return s.scheduleID(name) == member }) {
			continue
		}
		for _, name := range cast {
			if s.scheduleID(name) == member || slices.Contains(officialHosts, name) {
				continue
			}
			name = s.memberName(name)
			all := found[name]
			if last := len(all) - 1; last >= 0 && s.sameCollab(all[last], b) {
				all[last] = append(all[last], b)
			} else {
				found[name] = append(all, []broadcast{b})
			}
		}
	}
	return found
}

// sameCollab は、b が、別々の枠でほぼ同時に配信した同じコラボなら true を返す
func (s *Server) sameCollab(collab []broadcast, b broadcast) bool {
	return b.Start.Sub(collab[0].Start) <= collabGap && !slices.ContainsFunc(collab, func(other broadcast) bool {
		return s.memberName(other.Host) == s.memberName(b.Host)
	})
}
