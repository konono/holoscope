package main

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

const sessionLifetime = 30 * 24 * time.Hour

// migrations は適用済みのものを変更せず、末尾に追加する
var migrations = []string{
	`CREATE TABLE users (
		id INTEGER PRIMARY KEY,
		google_sub TEXT NOT NULL UNIQUE,
		email TEXT NOT NULL,
		refresh_token BLOB NOT NULL,
		calendar_id TEXT NOT NULL DEFAULT '',
		created_at INTEGER NOT NULL
	) STRICT;
	CREATE TABLE sessions (
		token_hash BLOB PRIMARY KEY,
		user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		expires_at INTEGER NOT NULL
	) STRICT;
	CREATE INDEX sessions_user_id ON sessions(user_id);`,
	`ALTER TABLE users ADD COLUMN discord_webhook BLOB;
	ALTER TABLE users ADD COLUMN notify_added INTEGER NOT NULL DEFAULT 1;
	ALTER TABLE users ADD COLUMN notify_changed INTEGER NOT NULL DEFAULT 1;
	ALTER TABLE users ADD COLUMN notify_started INTEGER NOT NULL DEFAULT 1;
	ALTER TABLE users ADD COLUMN notify_soon INTEGER NOT NULL DEFAULT 1;
	CREATE TABLE favorites (
		user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		channel_id TEXT NOT NULL,
		PRIMARY KEY (user_id, channel_id)
	) STRICT, WITHOUT ROWID;`,
	`ALTER TABLE users ADD COLUMN sync_status TEXT NOT NULL DEFAULT '';
	ALTER TABLE users ADD COLUMN synced_at INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE users ADD COLUMN quiet INTEGER NOT NULL DEFAULT 1;
	CREATE TABLE streams (
		user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		video_id TEXT NOT NULL,
		title TEXT NOT NULL,
		start_at INTEGER NOT NULL,
		live INTEGER NOT NULL,
		PRIMARY KEY (user_id, video_id)
	) STRICT, WITHOUT ROWID;
	CREATE TABLE soon_sent (
		user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		video_id TEXT NOT NULL,
		start_at INTEGER NOT NULL,
		PRIMARY KEY (user_id, video_id, start_at)
	) STRICT, WITHOUT ROWID;
	CREATE TABLE runner_state (key TEXT PRIMARY KEY, value TEXT NOT NULL) STRICT, WITHOUT ROWID;`,
	// events は登録済みの予定のキャッシュ、locked_until は同期のロック。どちらも web_runner が使う
	`ALTER TABLE users ADD COLUMN events TEXT NOT NULL DEFAULT '{}';
	ALTER TABLE users ADD COLUMN events_until INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE users ADD COLUMN locked_until INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE users ADD COLUMN webhook_failed INTEGER NOT NULL DEFAULT 0;`,
	// locked_by は同期中のプロセス、calendar_claim はカレンダーを作成中のリクエストの印。
	// retry_at は、通知を送り終えたら0、送信中なら失敗とみなす時刻
	`ALTER TABLE users ADD COLUMN locked_by TEXT NOT NULL DEFAULT '';
	ALTER TABLE users ADD COLUMN calendar_claim TEXT NOT NULL DEFAULT '';
	ALTER TABLE users ADD COLUMN calendar_claim_until INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE soon_sent ADD COLUMN retry_at INTEGER NOT NULL DEFAULT 0;`,
	// text は再送するための本文、sent_by は送信中のプロセス
	`ALTER TABLE soon_sent ADD COLUMN text TEXT NOT NULL DEFAULT '';
	ALTER TABLE soon_sent ADD COLUMN sent_by TEXT NOT NULL DEFAULT '';`,
	// 管理画面で使う。invites は画面から招待した人、sync_runs は同期の実績
	`ALTER TABLE users ADD COLUMN blocked INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE users ADD COLUMN last_login_at INTEGER NOT NULL DEFAULT 0;
	CREATE TABLE invites (
		email TEXT PRIMARY KEY COLLATE NOCASE,
		created_at INTEGER NOT NULL
	) STRICT, WITHOUT ROWID;
	CREATE TABLE sync_runs (
		id INTEGER PRIMARY KEY,
		started_at INTEGER NOT NULL,
		duration_ms INTEGER NOT NULL,
		scheduled INTEGER NOT NULL,
		users INTEGER NOT NULL,
		failed INTEGER NOT NULL,
		crashed INTEGER NOT NULL
	) STRICT;
	CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT NOT NULL) STRICT, WITHOUT ROWID;`,
	// host は配信するチャンネル、members は出演する推しのチャンネル ID を空白で並べたもの
	`ALTER TABLE streams ADD COLUMN host TEXT NOT NULL DEFAULT '';
	ALTER TABLE streams ADD COLUMN members TEXT NOT NULL DEFAULT '';`,
	// それまでは title に「チャンネル名: タイトル」の形で入れていた
	`ALTER TABLE streams ADD COLUMN channel TEXT NOT NULL DEFAULT '';`,
	`ALTER TABLE streams ADD COLUMN ended INTEGER NOT NULL DEFAULT 0;`,
	// start_at は予定の時刻、started_at は実際に始まった時刻。始まっていなければ0
	`ALTER TABLE streams ADD COLUMN started_at INTEGER NOT NULL DEFAULT 0;`,
	// 送り先を複数にする。それまでの送り先と、送信済みの記録を引き継ぐ。
	// url は暗号化したもの、failed は Discord で削除されていた印
	`CREATE TABLE webhooks (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		user_id INTEGER NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		name TEXT NOT NULL,
		url BLOB NOT NULL,
		added INTEGER NOT NULL DEFAULT 1,
		changed INTEGER NOT NULL DEFAULT 1,
		started INTEGER NOT NULL DEFAULT 1,
		soon INTEGER NOT NULL DEFAULT 1,
		failed INTEGER NOT NULL DEFAULT 0
	) STRICT;
	CREATE INDEX webhooks_user_id ON webhooks(user_id);
	INSERT INTO webhooks (user_id, name, url, added, changed, started, soon, failed)
		SELECT id, '送り先 1', discord_webhook, notify_added, notify_changed, notify_started, notify_soon, webhook_failed
		FROM users WHERE discord_webhook IS NOT NULL;
	ALTER TABLE soon_sent RENAME TO old_soon_sent;
	CREATE TABLE soon_sent (
		webhook_id INTEGER NOT NULL REFERENCES webhooks(id) ON DELETE CASCADE,
		video_id TEXT NOT NULL,
		start_at INTEGER NOT NULL,
		retry_at INTEGER NOT NULL DEFAULT 0,
		text TEXT NOT NULL DEFAULT '',
		sent_by TEXT NOT NULL DEFAULT '',
		PRIMARY KEY (webhook_id, video_id, start_at)
	) STRICT, WITHOUT ROWID;
	INSERT INTO soon_sent SELECT webhooks.id, video_id, start_at, retry_at, text, sent_by
		FROM old_soon_sent JOIN webhooks USING (user_id);
	DROP TABLE old_soon_sent;
	ALTER TABLE users DROP COLUMN discord_webhook;
	ALTER TABLE users DROP COLUMN webhook_failed;
	ALTER TABLE users DROP COLUMN notify_added;
	ALTER TABLE users DROP COLUMN notify_changed;
	ALTER TABLE users DROP COLUMN notify_started;
	ALTER TABLE users DROP COLUMN notify_soon;`,
	// 全員分の配信の記録。YouTube API の結果は長く保存できないため、ホロジュールの情報だけを入れる。
	// host と collab (JSON の配列) はホロジュールでの名前、start_at は始まっていれば実際の時刻。
	// state は 1=終了か動画、2=配信中、3=予定。live_at は配信中だと最後に確認した時刻、
	// ended_at はその後に終了を確認した時刻で、確認できていなければ0。seen_at は一覧を取得した時刻
	`CREATE TABLE history (
		video_id TEXT PRIMARY KEY,
		host TEXT NOT NULL,
		title TEXT NOT NULL,
		collab TEXT NOT NULL,
		start_at INTEGER NOT NULL,
		state INTEGER NOT NULL,
		live_at INTEGER NOT NULL DEFAULT 0,
		ended_at INTEGER NOT NULL DEFAULT 0,
		seen_at INTEGER NOT NULL
	) STRICT, WITHOUT ROWID;
	CREATE INDEX history_start_at ON history(start_at);`,
	// YouTube が公開している数。規約で保存期間が決まっているため、YOUTUBE_STATS_DAYS を過ぎたものは web_runner が消す。
	// viewers は視聴中の人数、subscribers は登録者数で、day は日本時間の日付 (1970年からの日数)
	`CREATE TABLE viewers (
		video_id TEXT NOT NULL,
		at INTEGER NOT NULL,
		channel_id TEXT NOT NULL,
		count INTEGER NOT NULL,
		PRIMARY KEY (video_id, at)
	) STRICT, WITHOUT ROWID;
	CREATE INDEX viewers_at ON viewers(at);
	CREATE INDEX viewers_channel_id ON viewers(channel_id, count);
	CREATE TABLE subscribers (
		channel_id TEXT NOT NULL,
		day INTEGER NOT NULL,
		at INTEGER NOT NULL,
		count INTEGER NOT NULL,
		PRIMARY KEY (channel_id, day)
	) STRICT, WITHOUT ROWID;`,
	// streams_at は、streams を最後に取得した時刻。synced_at は失敗した同期でも進むため、
	// 取得した時刻が分からない一覧は消して、次の同期に任せる
	`ALTER TABLE users ADD COLUMN streams_at INTEGER NOT NULL DEFAULT 0;
	UPDATE users SET streams_at = synced_at WHERE sync_status IN ('ok', 'partial');
	DELETE FROM streams WHERE user_id IN (SELECT id FROM users WHERE streams_at = 0);`,
	// scheduled_at は、予定だった時にホロジュールにあった開始時刻。分からなければ0。
	// finished_at は終了の推定時刻で、配信中と終了の確認の真ん中。確認が1時間より離れていたら、分からないので0。
	// length は配信時間 (秒) で、分からなければ0。どちらも、ほかの列からいつも自動で決まる。
	// exact_times は、YouTube での実際の開始と終了の時刻。まだ終わっていなければ ended_at は0、
	// 動画がなくなっていればどちらも0。ホロジュールには
	// 終了の時刻がないので、別に持つ。YOUTUBE_STATS_DAYS を過ぎる前に web_runner が再取得し、
	// 再取得できなければ消す。at は取得した時刻
	`ALTER TABLE history ADD COLUMN scheduled_at INTEGER NOT NULL DEFAULT 0;
	UPDATE history SET scheduled_at = start_at WHERE state = 3;
	ALTER TABLE history ADD COLUMN finished_at INTEGER NOT NULL AS
		(iif(live_at > 0 AND ended_at > 0 AND ended_at - live_at <= 3600, (live_at + ended_at) / 2, 0));
	ALTER TABLE history ADD COLUMN length INTEGER NOT NULL AS (max(0, finished_at - start_at));
	CREATE TABLE exact_times (
		video_id TEXT PRIMARY KEY,
		started_at INTEGER NOT NULL,
		ended_at INTEGER NOT NULL,
		at INTEGER NOT NULL,
		length INTEGER NOT NULL AS (max(0, ended_at - started_at))
	) STRICT, WITHOUT ROWID;
	CREATE INDEX exact_times_at ON exact_times(at);`,
	// moved_from は変更前の開始予定で、変わっていなければ0。canceled は、始まる前に YouTube から枠がなくなった配信
	`ALTER TABLE streams ADD COLUMN moved_from INTEGER NOT NULL DEFAULT 0;
	ALTER TABLE streams ADD COLUMN canceled INTEGER NOT NULL DEFAULT 0;`,
}

type User struct {
	ID         int64
	GoogleSub  string
	Email      string
	CalendarID string
	// Admin は、設定の ADMIN_EMAILS にある人なら true
	Admin bool
}

type Store struct {
	db  *sql.DB
	box *Box
	// statsLifetime は、設定の YOUTUBE_STATS_DAYS
	statsLifetime time.Duration
}

func OpenStore(path string, box *Box) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	// WAL なども同じ権限で作られるよう、SQLite が開く前に所有者だけが読めるファイルを用意する
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	file.Close()
	// 定期実行のプロセスと同時に使うため、WAL とロック待ちを有効にする
	dsn := "file:" + (&url.URL{Path: path}).EscapedPath() +
		"?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=secure_delete(1)&_txlock=immediate"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	s := &Store{db: db, box: box}
	if err := s.migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

func (s *Store) migrate() error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var version int
	if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version > len(migrations) {
		return fmt.Errorf("database version %d is newer than this program", version)
	}
	for _, migration := range migrations[version:] {
		if _, err := tx.Exec(migration); err != nil {
			return err
		}
	}
	if _, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", len(migrations))); err != nil {
		return err
	}
	return tx.Commit()
}

func refreshTokenContext(sub string) string { return "refresh_token:" + sub }

// SaveLogin は利用者を登録または更新する。refreshToken が空なら保存済みのものを使い続ける。
// どちらもない場合は sql.ErrNoRows を返す
func (s *Store) SaveLogin(ctx context.Context, sub, email, refreshToken string) (*User, error) {
	if refreshToken != "" {
		sealed := s.box.Seal([]byte(refreshToken), refreshTokenContext(sub))
		if _, err := s.db.ExecContext(ctx, `
			INSERT INTO users (google_sub, email, refresh_token, created_at) VALUES (?, ?, ?, ?)
			ON CONFLICT (google_sub) DO UPDATE SET email = excluded.email, refresh_token = excluded.refresh_token`,
			sub, email, sealed, time.Now().Unix()); err != nil {
			return nil, err
		}
	} else if _, err := s.db.ExecContext(ctx, "UPDATE users SET email = ? WHERE google_sub = ?", email, sub); err != nil {
		return nil, err
	}
	u := &User{GoogleSub: sub}
	err := s.db.QueryRowContext(ctx, "SELECT id, email, calendar_id FROM users WHERE google_sub = ?", sub).
		Scan(&u.ID, &u.Email, &u.CalendarID)
	return u, err
}

func (s *Store) RefreshToken(ctx context.Context, u *User) (string, error) {
	var sealed []byte
	if err := s.db.QueryRowContext(ctx, "SELECT refresh_token FROM users WHERE id = ?", u.ID).Scan(&sealed); err != nil {
		return "", err
	}
	token, err := s.box.Open(sealed, refreshTokenContext(u.GoogleSub))
	return string(token), err
}

// CalendarID は、未作成か、利用者が削除していれば空を返す
func (s *Store) CalendarID(ctx context.Context, userID int64) (id string, err error) {
	err = s.db.QueryRowContext(ctx, "SELECT iif(sync_status = ?, '', calendar_id) FROM users WHERE id = ?",
		syncCalendarMissing, userID).Scan(&id)
	return id, err
}

// ClaimCalendar は、カレンダーがまだなく、ほかに作成中のリクエストもなければ、作成する権利を取って true を返す
func (s *Store) ClaimCalendar(ctx context.Context, userID int64, claim string) (bool, error) {
	now := time.Now()
	result, err := s.db.ExecContext(ctx, `
		UPDATE users SET calendar_claim = ?, calendar_claim_until = ?
		WHERE id = ? AND calendar_claim_until <= ? AND (calendar_id = '' OR sync_status = ?)`,
		claim, now.Add(calendarClaimLifetime).Unix(), userID, now.Unix(), syncCalendarMissing)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

func (s *Store) ReleaseCalendar(ctx context.Context, userID int64, claim string) error {
	_, err := s.db.ExecContext(ctx,
		"UPDATE users SET calendar_claim = '', calendar_claim_until = 0 WHERE id = ? AND calendar_claim = ?", userID, claim)
	return err
}

// SetCalendarID は、作成する権利を失っていたら sql.ErrNoRows を返す
func (s *Store) SetCalendarID(ctx context.Context, userID int64, claim, calendarID string) error {
	// 新しいカレンダーには予定がないため、以前の同期の結果を消す
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `
		UPDATE users SET calendar_id = ?, sync_status = '', synced_at = 0, events_until = 0, quiet = 1,
			calendar_claim = '', calendar_claim_until = 0
		WHERE id = ? AND calendar_claim = ?`, calendarID, userID, claim)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return sql.ErrNoRows
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM streams WHERE user_id = ?", userID); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) DeleteUser(ctx context.Context, userID int64) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM users WHERE id = ?", userID)
	return err
}

// DB が漏れてもログインに使えないよう、セッションはハッシュだけを保存する
func hashSession(token string) []byte {
	hash := sha256.Sum256([]byte(token))
	return hash[:]
}

func (s *Store) CreateSession(ctx context.Context, token string, userID int64) error {
	now := time.Now()
	if _, err := s.db.ExecContext(ctx, "DELETE FROM sessions WHERE expires_at <= ?", now.Unix()); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, "UPDATE users SET last_login_at = ? WHERE id = ?", now.Unix(), userID); err != nil {
		return err
	}
	_, err := s.db.ExecContext(ctx, "INSERT INTO sessions (token_hash, user_id, expires_at) VALUES (?, ?, ?)",
		hashSession(token), userID, now.Add(sessionLifetime).Unix())
	return err
}

// SessionUser は有効なセッションの利用者を返す。なければ nil を返す
func (s *Store) SessionUser(ctx context.Context, token string) (*User, error) {
	u := &User{}
	err := s.db.QueryRowContext(ctx, `
		SELECT u.id, u.google_sub, u.email, u.calendar_id FROM sessions s JOIN users u ON u.id = s.user_id
		WHERE s.token_hash = ? AND s.expires_at > ? AND NOT u.blocked`, hashSession(token), time.Now().Unix()).
		Scan(&u.ID, &u.GoogleSub, &u.Email, &u.CalendarID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return u, err
}

func (s *Store) DeleteSession(ctx context.Context, token string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM sessions WHERE token_hash = ?", hashSession(token))
	return err
}
