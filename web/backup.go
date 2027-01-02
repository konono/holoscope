package main

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"time"
)

const (
	backupInterval = 24 * time.Hour
	// 退会した人の情報も残るため、長くは保存しない。プライバシーポリシーの記載と合わせる
	backupLifetime = 7 * 24 * time.Hour
	backupLayout   = "holoscope-20060102T150405Z"
	backupSuffix   = ".db"
	partialSuffix  = ".partial"
	backupTimeout  = 30 * time.Minute
	// 失敗した時も、この間隔で再試行する
	backupCheckInterval = time.Hour
)

type backup struct {
	path string
	at   time.Time
}

// listBackups は、完成したものを古い順に返す。自分が作ったもの以外のファイルは無視する
func listBackups(dir string) ([]backup, error) {
	return listFiles(dir, backupSuffix)
}

func listFiles(dir, suffix string) ([]backup, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var files []backup
	for _, entry := range entries {
		if at, err := time.Parse(backupLayout+suffix, entry.Name()); err == nil {
			files = append(files, backup{filepath.Join(dir, entry.Name()), at})
		}
	}
	slices.SortFunc(files, func(a, b backup) int { return a.at.Compare(b.at) })
	return files, nil
}

// KeepBackups は、最後のバックアップから1日たっていれば新しく作り、期限を過ぎたものを消す。
// 退会した人の情報を残し続けないよう、作るのに失敗しても、期限を過ぎたものは必ず消す
func (s *Store) KeepBackups(ctx context.Context, dir string, now time.Time) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return errors.Join(s.backupIfDue(ctx, dir, now),
		removeOlder(dir, backupSuffix, now.Add(-backupLifetime)),
		// 作成中に異常終了した時の残り。別のプロセスが作成中のものは、制限時間より新しいので消さない
		removeOlder(dir, partialSuffix, now.Add(-2*backupTimeout)))
}

func (s *Store) backupIfDue(ctx context.Context, dir string, now time.Time) error {
	backups, err := listBackups(dir)
	if err != nil {
		return err
	}
	if len(backups) > 0 && now.Sub(backups[len(backups)-1].at) < backupInterval {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, backupTimeout)
	defer cancel()
	name := now.UTC().Format(backupLayout)
	if err := s.backup(ctx, filepath.Join(dir, name)); err != nil {
		return err
	}
	slog.Info("saved a backup", "file", name+backupSuffix)
	return nil
}

func removeOlder(dir, suffix string, limit time.Time) error {
	files, err := listFiles(dir, suffix)
	errs := []error{err}
	for _, f := range files {
		if !f.at.After(limit) {
			if err := os.Remove(f.path); !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// backup は、動作中の DB から整合性のあるコピーを作る。途中で止まっても、不完全なものを完成したように見せない
func (s *Store) backup(ctx context.Context, path string) error {
	partial := path + partialSuffix
	numbersLimit := time.Now().Add(-max(0, s.statsLifetime-backupLifetime)).Unix()
	// VACUUM INTO は空のファイルになら書き込める。所有者だけが読めるように先に作る
	file, err := os.OpenFile(partial, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer os.Remove(partial)
	defer file.Close()
	if _, err := s.db.ExecContext(ctx, "VACUUM INTO ?", partial); err != nil {
		return err
	}
	// YouTube から取得したものは保存できる期間が決まっているので、バックアップを消す前に期限が来るものは入れない。
	// 同じ数を含む直近の取得結果は、戻しても古くて使えない
	db, err := sql.Open("sqlite", partial)
	if err != nil {
		return err
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `
		PRAGMA secure_delete = ON;
		DELETE FROM runner_state WHERE key IN ('snapshot', 'catalog');
		DELETE FROM viewers WHERE at < ?1;
		DELETE FROM exact_times WHERE at < ?1;
		DELETE FROM subscribers WHERE at < ?1`, numbersLimit); err != nil {
		return err
	}
	if err := db.Close(); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	return os.Rename(partial, path+backupSuffix)
}

// BackupLoop は、ctx が終わるまでバックアップを続ける
func (s *Store) BackupLoop(ctx context.Context, dir string, alerts *Alerter) {
	for {
		err := s.KeepBackups(ctx, dir, time.Now())
		if ctx.Err() != nil {
			return
		}
		problem := ""
		if err != nil {
			slog.Error("could not back up the database", "error", err)
			problem = "データベースのバックアップに失敗しました。空き容量と、保存先に書き込めるかを確認してください。直らないまま7日たつと、古いバックアップもすべて消えます。"
		}
		alerts.Report(ctx, "バックアップ", problem, 1)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backupCheckInterval):
		}
	}
}
