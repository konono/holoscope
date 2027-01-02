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
	// これより古いバックアップがあれば知らせる
	backupAge = 7 * 24 * time.Hour

	dbFile      = "holoscope.db"
	versionFile = "version"
	// リリースを始める前のバックアップには、versionFile の代わりにこれが入っている
	commitFile = "commit"
)

// contents は、展開したバックアップの内容
type contents struct {
	dir     string
	version string // バックアップを作った時のアプリのバージョン
}

func (c contents) path(name string) string { return filepath.Join(c.dir, name) }

// archive は、データ、設定、今のバージョンを out に書く。days は dumpDatabase と同じ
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
	version, err := s.appVersion(ctx)
	if err != nil {
		return err
	}
	if err := writeFile(filepath.Join(dir, versionFile), []byte(version+"\n")); err != nil {
		return err
	}
	packed := gzip.NewWriter(out)
	files := tar.NewWriter(packed)
	if err := files.AddFS(os.DirFS(dir)); err != nil {
		return err
	}
	return errors.Join(files.Close(), packed.Close())
}

// saveBackup は、バックアップをサーバーの中に保存し、その場所を返す
func (s *server) saveBackup(ctx context.Context, db string, days int) (string, error) {
	if err := os.MkdirAll(s.backups, 0o700); err != nil {
		return "", err
	}
	file, err := os.CreateTemp(s.backups, ".partial-*") // 所有者だけが読める
	if err != nil {
		return "", err
	}
	defer os.Remove(file.Name()) // 一時ファイルだけを消す
	defer file.Close()
	if err := errors.Join(s.archive(ctx, db, days, file), file.Sync(), file.Close()); err != nil {
		return "", err
	}
	if _, err := s.open(ctx, file.Name()); err != nil { // 読めることを確かめる
		return "", err
	}
	// 今あるバックアップを上書きしない。同じ秒のものがあれば、次の秒の名前にする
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
	// ssh で実行した時に、接続元のマシンに保存したと誤解されないようにする
	host, err := os.Hostname()
	if err != nil {
		host = "unknown host"
	}
	s.say("Saved a backup on this server (%s):\n  %s", host, path)
	return path, s.reportOld(time.Now().Add(-backupAge))
}

// open は、バックアップが最後まで読め、必要なものが入っていることを確かめて、内容を展開する
func (s *server) open(ctx context.Context, path string) (contents, error) {
	broken := func(err error) (contents, error) {
		return contents{}, fmt.Errorf("cannot read the backup: %w", err)
	}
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
	plain.Multistream(false) // 末尾にパディングを付ける tar がある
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
		case dbFile, appEnv, tunnelEnv, versionFile, commitFile:
			if header.Typeflag != tar.TypeReg {
				return broken(fmt.Errorf("%s is not a regular file", name))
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
	// gzip のチェックサムまで読む
	if _, err := io.Copy(io.Discard, plain); err != nil {
		return broken(err)
	}
	version, err := os.ReadFile(filepath.Join(dir, versionFile))
	if err != nil {
		version, _ = os.ReadFile(filepath.Join(dir, commitFile))
	}
	env, _ := os.ReadFile(filepath.Join(dir, appEnv))
	if len(bytes.TrimSpace(version)) == 0 || len(env) == 0 || !exists(filepath.Join(dir, dbFile)) {
		return contents{}, errors.New("the backup is missing required files")
	}
	db, err := openDatabase(filepath.Join(dir, dbFile))
	if err != nil {
		return contents{}, err
	}
	if err := errors.Join(checkDatabase(ctx, db), db.Close()); err != nil {
		return broken(err)
	}
	return contents{dir: dir, version: strings.TrimSpace(string(version))}, nil
}

// reportOld は、古いバックアップがあれば知らせる。あとで必要になるかもしれないので、自動では消さない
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
		s.say("Backups older than 7 days: %d. They still contain data of deleted accounts. Delete the ones you no longer need: %s", count, s.backups)
	}
	return nil
}
