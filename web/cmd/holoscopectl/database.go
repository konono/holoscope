package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"time"

	_ "modernc.org/sqlite"
)

// databaseCommand は、podman unshare の中で自分自身を動かす時だけに使う
const databaseCommand = "_database"

func databaseMain(args []string, out io.Writer) error {
	ctx := context.Background()
	switch {
	case len(args) == 2 && args[0] == "exists":
		if _, err := os.Stat(args[1]); errors.Is(err, os.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		_, err := fmt.Fprintln(out, "yes")
		return err
	case len(args) == 2 && args[0] == "info":
		return databaseInfo(ctx, args[1], out)
	case len(args) == 4 && args[0] == "dump":
		days, err := strconv.Atoi(args[3])
		if err != nil {
			return err
		}
		return dumpDatabase(ctx, args[1], args[2], days)
	case len(args) == 3 && args[0] == "load":
		return loadDatabase(ctx, args[1], args[2])
	}
	return errors.New("unknown database command")
}

// openDatabase は、ファイルがなければ作らずに失敗する
func openDatabase(path string) (*sql.DB, error) {
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+"?mode=rw&_pragma=busy_timeout(30000)")
	if err == nil {
		db.SetMaxOpenConns(1)
	}
	return db, err
}

func tables(ctx context.Context, db *sql.DB) ([]string, error) {
	rows, err := db.QueryContext(ctx, "SELECT name FROM sqlite_master WHERE type = 'table'")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

func databaseInfo(ctx context.Context, path string, out io.Writer) error {
	db, err := openDatabase(path)
	if err != nil {
		return err
	}
	defer db.Close()
	names, err := tables(ctx, db)
	if err != nil {
		return err
	}
	var users, history, version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM users").Scan(&users); err != nil {
		return err
	}
	if slices.Contains(names, "history") {
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM history").Scan(&history); err != nil {
			return err
		}
	}
	_, err = fmt.Fprintf(out, "users: %d, stream records: %d, DB schema version: %d\n", users, history, version)
	return err
}

// dumpDatabase は、動作中でも整合性のあるコピーを作る。days は YouTube の数値を保存する日数で、0 ならすべてを入れる
func dumpDatabase(ctx context.Context, path, copied string, days int) error {
	// VACUUM INTO は空のファイルになら書き込める。所有者だけが読めるように先に作る
	file, err := os.OpenFile(copied, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer file.Close()
	source, err := openDatabase(path)
	if err != nil {
		return err
	}
	defer source.Close()
	if _, err := source.ExecContext(ctx, "VACUUM INTO ?", copied); err != nil {
		return err
	}
	db, err := openDatabase(copied)
	if err != nil {
		return err
	}
	defer db.Close()
	if days > 0 {
		if err := dropOldNumbers(ctx, db, days); err != nil {
			return err
		}
	}
	if err := checkDatabase(ctx, db); err != nil {
		return err
	}
	return errors.Join(db.Close(), file.Sync())
}

// dropOldNumbers は、アプリのバックアップ (web/backup.go) と同じく、バックアップより先に期限が来るものを除く
func dropOldNumbers(ctx context.Context, db *sql.DB, days int) error {
	names, err := tables(ctx, db)
	if err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, "PRAGMA secure_delete = ON"); err != nil {
		return err
	}
	limit := time.Now().AddDate(0, 0, -max(0, days-7)).Unix()
	for _, name := range []string{"viewers", "subscribers", "exact_times"} {
		if slices.Contains(names, name) {
			if _, err := db.ExecContext(ctx, "DELETE FROM "+name+" WHERE at < ?", limit); err != nil {
				return err
			}
		}
	}
	if slices.Contains(names, "runner_state") {
		_, err = db.ExecContext(ctx, "DELETE FROM runner_state WHERE key IN ('snapshot', 'catalog')")
	}
	return err
}

func checkDatabase(ctx context.Context, db *sql.DB) error {
	var result string
	if err := db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&result); err != nil {
		return fmt.Errorf("cannot read the database: %w", err)
	}
	if result != "ok" {
		return errors.New("the database is corrupt")
	}
	var users int
	return db.QueryRowContext(ctx, "SELECT count(*) FROM users").Scan(&users)
}

// loadDatabase は、path を、検証済みの next で置き換える
func loadDatabase(ctx context.Context, path, next string) error {
	source, err := os.Open(next)
	if err != nil {
		return err
	}
	defer source.Close()
	dir := filepath.Dir(path)
	file, err := os.CreateTemp(dir, ".holoscope-*.partial") // 所有者だけが読める
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	if _, err := io.Copy(file, source); err != nil {
		return err
	}
	// アプリはコンテナの中の別のユーザーで動くので、保存場所と同じ所有者にする
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	owner := info.Sys().(*syscall.Stat_t)
	if err := errors.Join(file.Chown(int(owner.Uid), int(owner.Gid)), file.Sync(), file.Close()); err != nil {
		return err
	}
	db, err := openDatabase(file.Name())
	if err != nil {
		return err
	}
	if err := errors.Join(checkDatabase(ctx, db), db.Close()); err != nil {
		return err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := os.Remove(path + suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return os.Rename(file.Name(), path)
}
