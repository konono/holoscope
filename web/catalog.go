package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"
)

// 定期の同期が止まっていた時などに、これより古い取得結果は使わない
const catalogLifetime = 30 * time.Minute

// 始まらない配信を残す長さ。web_runner の KEEP_DAYS と同じ
const keptFor = 2 * 24 * time.Hour

// catalogStream は、web_runner が最後に取得した配信。誰の推しかに関係なく全員分がある
type catalogStream struct {
	ID       string   `json:"id"`
	Title    string   `json:"title"`
	Start    int64    `json:"start"`
	Live     bool     `json:"live"`
	Ended    bool     `json:"ended"`
	Started  int64    `json:"started"`
	Host     string   `json:"host"`
	Channel  string   `json:"channel"`
	Mentions []string `json:"mentions"`
	Viewers  int      `json:"viewers"` // 分からなければ0
	// members は、出演する推し。movedFrom と canceled は、同期が streams に記録したもの
	members   []string
	movedFrom int64
	canceled  bool
}

// shown は、ホームに出す配信なら true を返す。web_runner の home_streams と同じ判定
func (s catalogStream) shown(now time.Time) bool {
	return s.Ended || s.Live || s.Start > now.Add(-keptFor).Unix()
}

type catalog struct {
	FetchedAt int64           `json:"fetched_at"`
	Streams   []catalogStream `json:"streams"`
}

// readCatalog は、最後に取得した全員分の配信を返す。古くて使えない時は、どちらも空にする
func readCatalog(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}) (saved catalog, err error) {
	var value []byte
	err = db.QueryRowContext(ctx, "SELECT value FROM runner_state WHERE key = 'catalog'").Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return catalog{}, nil
	}
	if err == nil {
		err = json.Unmarshal(value, &saved)
	}
	if err != nil || time.Since(time.Unix(saved.FetchedAt, 0)) > catalogLifetime {
		return catalog{}, err
	}
	return saved, nil
}

// chooseStreams は、推しの配信とコラボを選ぶ。holoscope の importer と同じ選び方にするので、終わった配信も含む
func chooseStreams(catalog []catalogStream, favorites []string) []catalogStream {
	type slot struct {
		member string
		start  int64
	}
	own := map[slot]bool{}
	for _, stream := range catalog {
		if slices.Contains(favorites, stream.Host) {
			own[slot{stream.Host, stream.Start}] = true
		}
	}
	var chosen []catalogStream
	for _, stream := range catalog {
		if own[slot{stream.Host, stream.Start}] {
			stream.members = []string{stream.Host}
		} else {
			stream.members = common(stream.Mentions, favorites)
			// 推しが同じ時刻に自分の枠でも配信するなら、そちらだけを出す
			if slices.ContainsFunc(stream.members, func(id string) bool { return own[slot{id, stream.Start}] }) {
				continue
			}
		}
		if len(stream.members) > 0 {
			chosen = append(chosen, stream)
		}
	}
	return chosen
}

func common(ids, favorites []string) []string {
	return slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return !slices.Contains(favorites, id) })
}

// rechooseStreams は、同期を待たずに、取得済みの配信からホームに出すものを選び直す。
// カレンダーには触らない。この後の同期が、正確な結果で置き換える
func rechooseStreams(ctx context.Context, tx *sql.Tx, userID int64, favorites []string) error {
	saved, err := readCatalog(ctx, tx)
	if err != nil {
		return err
	}
	listed := map[string]bool{}
	for _, stream := range saved.Streams {
		listed[stream.ID] = true
	}
	chosen := chooseStreams(saved.Streams, favorites)

	// ホロジュールから消えた配信は、推しが出るものだけを残す
	rows, err := tx.QueryContext(ctx, "SELECT video_id, title, start_at, live, host, channel, members, ended, started_at, moved_from, canceled FROM streams WHERE user_id = ?", userID)
	if err != nil {
		return err
	}
	defer rows.Close()
	previous := map[string]catalogStream{}
	for rows.Next() {
		var stream catalogStream
		var members string
		if err := rows.Scan(&stream.ID, &stream.Title, &stream.Start, &stream.Live, &stream.Host, &stream.Channel, &members, &stream.Ended, &stream.Started, &stream.movedFrom, &stream.canceled); err != nil {
			return err
		}
		previous[stream.ID] = stream
		stream.members = common(strings.Fields(members), favorites)
		if !listed[stream.ID] && len(stream.members) > 0 {
			chosen = append(chosen, stream)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM streams WHERE user_id = ?", userID); err != nil {
		return err
	}
	// 前からある配信も残るので、2回目からは時刻を進めない
	if _, err := tx.ExecContext(ctx, "UPDATE users SET streams_at = ? WHERE id = ? AND streams_at = 0", saved.FetchedAt, userID); err != nil {
		return err
	}
	now := time.Now()
	for _, stream := range chosen {
		if !stream.shown(now) {
			continue
		}
		// 変更前の開始予定は、web_runner の with_changes と同じ決め方にする
		if old, ok := previous[stream.ID]; ok && stream.Started == 0 {
			stream.movedFrom = old.movedFrom
			if old.Start != stream.Start {
				stream.movedFrom = old.Start
			}
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO streams (user_id, video_id, title, start_at, live, host, channel, members, ended, started_at, moved_from, canceled) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			userID, stream.ID, stream.Title, stream.Start, stream.Live, stream.Host, stream.Channel, strings.Join(stream.members, " "), stream.Ended, stream.Started, stream.movedFrom, stream.canceled); err != nil {
			return err
		}
	}
	return nil
}
