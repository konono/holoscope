package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// setup は、今ある設定を変えない
func (c *ctl) setup(ctx context.Context) error {
	if err := c.checkRepo(ctx); err != nil {
		return err
	}
	path := c.setting(appEnv)
	if exists(path) {
		c.say("設定ファイルはすでにあります: %s", path)
		return nil
	}
	example, err := os.ReadFile(filepath.Join(c.repo, "deploy_scripts", "web", "holoscope.env.example"))
	if err != nil {
		return err
	}
	key := make([]byte, 32)
	rand.Read(key)
	body := bytes.Replace(example, []byte("\nENCRYPTION_KEY=\n"), []byte("\nENCRYPTION_KEY="+base64.StdEncoding.EncodeToString(key)+"\n"), 1)
	if bytes.Equal(body, example) {
		return errors.New("holoscope.env.example に ENCRYPTION_KEY= の行がありません。")
	}
	if err := writeFile(path, body); err != nil {
		return err
	}
	c.say("設定ファイルを作りました: %s\n値を書いてから、deploy を実行してください。", path)
	return nil
}

func (c *ctl) deploy(ctx context.Context) error {
	if err := c.ready(ctx); err != nil {
		return err
	}
	if !exists(c.setting(appEnv)) {
		return errors.New("設定ファイルがありません。先に setup を実行してください。")
	}
	if err := c.confirm(ctx, "再起動します。動いていれば、数十秒ほど停止します。続けますか?"); err != nil {
		return err
	}
	if err := c.closeTunnel(ctx); err != nil {
		return err
	}
	commit, err := c.git(ctx, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if err := c.build(ctx); err != nil {
		return err
	}
	if err := c.replace(ctx, commit, nil); err != nil {
		return err
	}
	return c.sayVersion(ctx, "起動しました")
}

func (s *server) status(ctx context.Context, out io.Writer) error {
	version := "未インストール"
	if exists(s.repo) {
		var err error
		if version, err = s.git(ctx, "log", "-1", "--format=%h %s"); err != nil {
			return err
		}
	}
	state, err := s.output(ctx, "podman", "ps", "--filter", "name=holoscope", "--format", "{{.Names}} ({{.Status}})")
	if err != nil {
		return err
	}
	state = strings.ReplaceAll(state, "\n", "、")
	switch {
	case exists(s.setting(stoppedFile)):
		state = "停止中 (再開するには start)"
	case s.masked(ctx):
		state = "前の操作に失敗したため、停止中"
	case state == "":
		state = "動いていません"
	}
	fmt.Fprintf(out, "バージョン: %s\n動作状況:   %s\n", version, state)
	db, err := s.findDatabase(ctx)
	if err != nil {
		return err
	}
	if db != "" {
		info, err := s.database(ctx, "info", db)
		if err != nil {
			return err
		}
		fmt.Fprintln(out, "データ:     "+info)
	}
	var disk syscall.Statfs_t
	if err := syscall.Statfs(s.home, &disk); err != nil {
		return err
	}
	fmt.Fprintf(out, "空き容量:   %d GB\n", uint64(disk.Bavail)*uint64(disk.Bsize)/1e9)
	return nil
}

func (c *ctl) backup(ctx context.Context, stream bool) error {
	db, err := c.findDatabase(ctx)
	if err != nil {
		return err
	}
	if db == "" {
		return errors.New("バックアップするデータがありません。")
	}
	saved, err := c.saveBackup(ctx, db, c.statsDays())
	if err != nil || !stream {
		return err
	}
	return c.send(saved)
}

// send は、保存したバックアップを標準出力に書く。途中で接続が切れても、サーバーの中には完全なものが残る
func (c *ctl) send(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	size, err := io.Copy(c.out, file)
	if err != nil {
		return fmt.Errorf("バックアップを転送できませんでした。サーバーの中には保存しています: %w", err)
	}
	c.say("同じバックアップを標準出力にも書き出しました (%d バイト)。「> ファイル名」を付けて実行した場合は、そのファイルに保存されています。", size)
	return nil
}

// backupFirst は、変更する前のバックアップを作る。データがなければ空を返す
func (s *server) backupFirst(ctx context.Context) (string, error) {
	db, err := s.findDatabase(ctx)
	if err != nil || db == "" {
		return "", err
	}
	return s.saveBackup(ctx, db, s.statsDays())
}

// statsDays は、YouTube の数値を保存する日数
func (s *server) statsDays() int {
	if days, err := strconv.Atoi(readSetting(s.setting(appEnv), "YOUTUBE_STATS_DAYS")); err == nil {
		return days
	}
	return 29
}

func (c *ctl) upgrade(ctx context.Context) error {
	if err := c.ready(ctx); err != nil {
		return err
	}
	if err := c.closeTunnel(ctx); err != nil {
		return err
	}
	if _, err := c.git(ctx, "fetch", "-q", "origin", "main"); err != nil {
		return err
	}
	old, err := c.git(ctx, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	// 確認したバージョンと、実際に適用するバージョンを同じにする
	target, err := c.git(ctx, "rev-parse", "origin/main")
	if err != nil {
		return err
	}
	if old == target {
		c.say("最新バージョンです。")
		return nil
	}
	if !c.isAncestor(ctx, old, target) {
		return errors.New("サーバーの main に、GitHub に push していない commit があります。")
	}
	changes, err := c.git(ctx, "log", "--format=%h %s", "--first-parent", old+".."+target)
	if err != nil {
		return err
	}
	c.say("適用する変更:\n%s", changes)
	if err := c.confirm(ctx, "更新します。切り替え中に数十秒ほど停止します。続けますか?"); err != nil {
		return err
	}
	saved, err := c.backupFirst(ctx)
	if err != nil {
		return err
	}
	if err := c.checkoutAndBuild(ctx, old, target, c.buildSelf); err != nil {
		return err
	}
	if err := c.replace(ctx, old, nil); err != nil {
		return err
	}
	err = c.sayVersion(ctx, "更新しました")
	if saved != "" {
		c.say("あとで問題が見つかったら、次のコマンドで更新前のバージョンとデータに戻せます。更新した後に増えたデータは失われます。\n  holoscopectl rollback %s", saved)
	}
	if selfErr := c.replaceSelf(); selfErr != nil {
		return errors.Join(err, fmt.Errorf("アプリは更新しましたが、holoscopectl を新しくできませんでした: %w", selfErr))
	}
	return err
}

func (c *ctl) restore(ctx context.Context, path string, withSettings bool) error {
	return c.goBack(ctx, path, "データ", func(in contents, old string) error {
		if !withSettings {
			if !exists(c.setting(appEnv)) {
				return errors.New("サーバーに設定がありません。--settings を付けてください。")
			}
			if readSetting(c.setting(appEnv), "ENCRYPTION_KEY") != readSetting(in.path(appEnv), "ENCRYPTION_KEY") {
				return errors.New("ENCRYPTION_KEY がバックアップと違うため、戻しても Google との連携が切れます。--settings を付けてください。")
			}
		}
		return nil
	}, func(in contents, _ string) error { return c.build(ctx) }, func(in contents) error {
		if !withSettings {
			return nil
		}
		return c.copySettings(in.dir, c.settings)
	})
}

func (c *ctl) rollback(ctx context.Context, path string) error {
	return c.goBack(ctx, path, "バージョンとデータ", func(in contents, old string) error {
		if !exists(c.setting(appEnv)) || readSetting(c.setting(appEnv), "ENCRYPTION_KEY") != readSetting(in.path(appEnv), "ENCRYPTION_KEY") {
			return errors.New("ENCRYPTION_KEY がバックアップと違うため、戻せません。")
		}
		return nil
	}, func(in contents, old string) error { return c.checkoutAndBuild(ctx, old, in.commit, nil) }, nil)
}

// goBack は、バックアップのデータに戻す。check は何かを変える前に、prepare は止める前に、change は止めた後に呼ぶ
func (c *ctl) goBack(ctx context.Context, path, what string, check func(contents, string) error,
	prepare func(contents, string) error, change func(contents) error) error {
	in, err := c.open(ctx, path)
	if err != nil {
		return err
	}
	if err := c.checkRepo(ctx); err != nil {
		return err
	}
	old, err := c.git(ctx, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if !c.isAncestor(ctx, in.commit, old) {
		return errors.New("バックアップを作ったバージョンのほうが新しいので、先に upgrade を実行してください。")
	}
	if err := check(in, old); err != nil {
		return err
	}
	if err := c.status(ctx, c.log); err != nil {
		return err
	}
	if err := c.confirm(ctx, what+"を、バックアップ "+filepath.Base(path)+" の時点に戻します。その後に増えたデータは失われ、切り替え中に数十秒ほど停止します。続けますか?"); err != nil {
		return err
	}
	if _, err := c.backupFirst(ctx); err != nil {
		return err
	}
	if err := prepare(in, old); err != nil {
		return err
	}
	if err := c.replace(ctx, old, func() error {
		if change != nil {
			if err := change(in); err != nil {
				return err
			}
		}
		return c.loadDatabase(ctx, in.path(dbFile))
	}); err != nil {
		return err
	}
	if err := os.Remove(c.setting(stoppedFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return c.sayVersion(ctx, "データを戻して起動しました")
}

// stop は、移行のために止める。バックアップには、期限が近い数値も含めてすべてを入れる
func (c *ctl) stop(ctx context.Context, stream bool) (err error) {
	db, err := c.findDatabase(ctx)
	if err != nil {
		return err
	}
	services, err := c.running(ctx)
	if err != nil {
		return err
	}
	if db == "" || len(services) == 0 {
		return errors.New("holoscope が動いていません。")
	}
	if err := c.confirm(ctx, "holoscope を停止します。サーバーを再起動しても、start を実行するまで起動しません。続けますか?"); err != nil {
		return err
	}
	// 再開する時に使う
	if err := writeFile(c.setting(stoppedFile), []byte(strings.Join(services, "\n")+"\n")); err != nil {
		return err
	}
	c.say("停止しています")
	saved, err := func() (string, error) {
		if err := c.systemctl(ctx, "stop", services...); err != nil {
			return "", err
		}
		if err := c.systemctl(ctx, "mask", services...); err != nil {
			return "", err
		}
		return c.saveBackup(ctx, db, 0)
	}()
	if err != nil {
		if again := c.revive(context.WithoutCancel(ctx)); again != nil {
			return errors.Join(err, fmt.Errorf("再起動できませんでした。status で確かめてください: %w", again))
		}
		return fmt.Errorf("%w\n失敗したため、再起動しました。", err)
	}
	c.say("停止しました。このバックアップを移行先に置き、移行先で次を実行してください。\n  holoscopectl restore --settings <file>")
	if !stream {
		return nil
	}
	return c.send(saved)
}

func (c *ctl) start(ctx context.Context) error {
	if !exists(c.setting(stoppedFile)) {
		return errors.New("stop で止めたサーバーではありません。")
	}
	if err := c.confirm(ctx, "再開します。移行先でも動いていると、通知が二重に届きます。続けますか?"); err != nil {
		return err
	}
	if err := c.revive(ctx); err != nil {
		return err
	}
	c.say("再開しました")
	return nil
}

func (s *server) revive(ctx context.Context) error {
	body, err := os.ReadFile(s.setting(stoppedFile))
	if err != nil {
		return err
	}
	services := strings.Fields(string(body))
	if err := s.systemctl(ctx, "unmask", services...); err != nil {
		return err
	}
	if err := s.systemctl(ctx, "daemon-reload"); err != nil {
		return err
	}
	if err := s.systemctl(ctx, "start", services...); err != nil {
		return err
	}
	return os.Remove(s.setting(stoppedFile))
}
