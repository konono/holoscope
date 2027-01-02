package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	backupLayout = "holoscope-20060102T150405Z.tar.gz"
	// これより古い控えがあれば知らせる
	backupAge = 7 * 24 * time.Hour

	dbFile     = "holoscope.db"
	commitFile = "commit"
)

// contents は、取り出した控えの中身
type contents struct {
	dir    string
	commit string // 控えを作った時の版
}

func (c contents) path(name string) string { return filepath.Join(c.dir, name) }

// archive は、データ、設定、今の版を out に書く。days は dumpDatabase と同じ
func (s *server) archive(ctx context.Context, db string, days int, out io.Writer) error {
	dir, err := os.MkdirTemp(s.work, "out-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if _, err := s.database(ctx, "dump", db, filepath.Join(dir, dbFile), fmt.Sprint(days)); err != nil {
		return err
	}
	if err := s.copySettings(s.settings, dir); err != nil {
		return err
	}
	commit, err := s.git(ctx, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if err := writeFile(filepath.Join(dir, commitFile), []byte(commit+"\n")); err != nil {
		return err
	}
	packed := gzip.NewWriter(out)
	files := tar.NewWriter(packed)
	if err := files.AddFS(os.DirFS(dir)); err != nil {
		return err
	}
	return errors.Join(files.Close(), packed.Close())
}

// saveBackup は、控えをサーバーの中に保存し、その場所を返す
func (s *server) saveBackup(ctx context.Context, db string, days int) (string, error) {
	if err := os.MkdirAll(s.backups, 0o700); err != nil {
		return "", err
	}
	file, err := os.CreateTemp(s.backups, ".partial-*") // 本人だけが読める
	if err != nil {
		return "", err
	}
	defer os.Remove(file.Name()) // 仮の名前だけを消す
	defer file.Close()
	if err := errors.Join(s.archive(ctx, db, days, file), file.Sync(), file.Close()); err != nil {
		return "", err
	}
	if _, err := s.open(ctx, file.Name()); err != nil { // 読めることを確かめる
		return "", err
	}
	// 今ある控えを上書きしない。同じ秒のものがあれば、次の秒の名前にする
	var path string
	for at := time.Now().UTC(); ; at = at.Add(time.Second) {
		path = filepath.Join(s.backups, at.Format(backupLayout))
		if err = os.Link(file.Name(), path); !errors.Is(err, os.ErrExist) {
			break
		}
	}
	if err != nil {
		return "", err
	}
	s.say("控えを保存しました: %s", path)
	return path, s.reportOld(time.Now().Add(-backupAge))
}

// open は、控えが最後まで読め、必要なものが入っていることを確かめて、中身を取り出す
func (s *server) open(ctx context.Context, path string) (contents, error) {
	broken := func(err error) (contents, error) { return contents{}, fmt.Errorf("控えを読めません: %w", err) }
	file, err := os.Open(path)
	if err != nil {
		return contents{}, err
	}
	defer file.Close()
	dir, err := os.MkdirTemp(s.work, "in-*")
	if err != nil {
		return contents{}, err
	}
	plain, err := gzip.NewReader(file)
	if err != nil {
		return broken(err)
	}
	plain.Multistream(false) // 後ろに詰め物を付ける tar がある
	for files := tar.NewReader(plain); ; {
		header, err := files.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return broken(err)
		}
		// 知っている名前のものだけを取り出す
		switch name := filepath.Clean(header.Name); name {
		case dbFile, appEnv, tunnelEnv, commitFile:
			if header.Typeflag != tar.TypeReg {
				return broken(fmt.Errorf("%s がファイルではありません", name))
			}
			target, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err != nil {
				return contents{}, err
			}
			_, err = io.Copy(target, files)
			if err := errors.Join(err, target.Close()); err != nil {
				return broken(err)
			}
		}
	}
	// gzip の検査用の値まで読む
	if _, err := io.Copy(io.Discard, plain); err != nil {
		return broken(err)
	}
	commit, _ := os.ReadFile(filepath.Join(dir, commitFile))
	env, _ := os.ReadFile(filepath.Join(dir, appEnv))
	if len(bytes.TrimSpace(commit)) == 0 || len(env) == 0 || !exists(filepath.Join(dir, dbFile)) {
		return contents{}, errors.New("控えの中身が足りません。")
	}
	db, err := openDatabase(filepath.Join(dir, dbFile))
	if err != nil {
		return contents{}, err
	}
	if err := errors.Join(checkDatabase(ctx, db), db.Close()); err != nil {
		return broken(err)
	}
	return contents{dir: dir, commit: strings.TrimSpace(string(commit))}, nil
}

// reportOld は、古い控えがあれば知らせる。あとで必要になるかもしれないので、自動では消さない
func (s *server) reportOld(limit time.Time) error {
	entries, err := os.ReadDir(s.backups)
	if err != nil {
		return err
	}
	count := 0
	for _, entry := range entries {
		if at, err := time.Parse(backupLayout, entry.Name()); err == nil && at.Before(limit) {
			count++
		}
	}
	if count > 0 {
		s.say("7日より前の控えが %d 個あります。退会した人の情報も残っているので、要らなくなったら消してください: %s", count, s.backups)
	}
	return nil
}
