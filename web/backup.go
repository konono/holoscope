package main

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

const (
	backupInterval = 24 * time.Hour
	// 退会した人の情報も残るため、長くは保存しない。プライバシーポリシーの記載と合わせる
	backupLifetime = 7 * 24 * time.Hour
	backupLayout   = "hololine-20060102T150405Z.db"
	// 失敗した時も、この間隔でやり直す
	backupCheckInterval = time.Hour
)

type backup struct {
	path string
	at   time.Time
}

// listBackups は、古い順に返す。自分が作ったもの以外のファイルは無視する
func listBackups(dir string) ([]backup, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var backups []backup
	for _, entry := range entries {
		if at, err := time.Parse(backupLayout, entry.Name()); err == nil {
			backups = append(backups, backup{filepath.Join(dir, entry.Name()), at})
		}
	}
	slices.SortFunc(backups, func(a, b backup) int { return a.at.Compare(b.at) })
	return backups, nil
}

// KeepBackups は、最後のバックアップから1日たっていれば新しく作り、期限を過ぎたものを消す
func (s *Store) KeepBackups(ctx context.Context, dir string, now time.Time) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	backups, err := listBackups(dir)
	if err != nil {
		return err
	}
	if len(backups) == 0 || now.Sub(backups[len(backups)-1].at) >= backupInterval {
		path := filepath.Join(dir, now.UTC().Format(backupLayout))
		if err := s.backup(ctx, path); err != nil {
			return err
		}
		slog.Info("saved a backup", "file", filepath.Base(path))
		backups = append(backups, backup{path, now})
	}
	for _, b := range backups {
		if now.Sub(b.at) >= backupLifetime {
			if err := os.Remove(b.path); err != nil {
				return err
			}
		}
	}
	return nil
}

// backup は、動作中の DB から矛盾のない写しを作る。途中で止まっても、不完全なファイルを path に残さない
func (s *Store) backup(ctx context.Context, path string) error {
	partial := strings.TrimSuffix(path, ".db") + ".partial"
	// VACUUM INTO は空のファイルになら書き込める。本人だけが読めるように先に作る
	file, err := os.OpenFile(partial, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer os.Remove(partial)
	defer file.Close()
	if _, err := s.db.ExecContext(ctx, "VACUUM INTO ?", partial); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	return os.Rename(partial, path)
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
			problem = "データベースのバックアップに失敗しました。空き容量と、保存先に書き込めるかを確認してください。"
		}
		alerts.Report(ctx, "バックアップ", problem, 1)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backupCheckInterval):
		}
	}
}
