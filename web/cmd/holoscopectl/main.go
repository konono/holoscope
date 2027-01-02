// holoscopectl は、Podman で動かしている holoscope のサーバーを ssh で操作する。
// 控えの作成と復元、更新、別のサーバーへの引っ越しができる
package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const usage = `使い方: mise run ctl <コマンド>

  setup   <サーバー>             新しいサーバーに、ソースと設定ファイルを用意する
  deploy  <サーバー>             今の版をビルドし直して起動する。最初の起動と、設定を変えた時に使う
  status  <サーバー>             版、動作、利用者の数を表示する
  backup  <サーバー>             データと設定の控えを、手元に保存する
  upgrade <サーバー>             GitHub の main の最新版に更新する
  restore <サーバー> <控え>      控えのデータに戻す。--settings を付けると、設定と秘密情報も戻す
  rollback <サーバー> <控え>     控えを作った時の版とデータに、両方とも戻す。更新した後に問題が見つかった時に使う
  move    <元> <先>              データと設定を別のサーバーに移し、元のサーバーを止める
  start   <サーバー>             move で止めたサーバーを動かし直す。先に、移した先を止めておく

<サーバー> は ssh で接続する名前。変更する前に、今のデータの控えを手元に取り、失敗したら元に戻す。
--yes を付けると、確認せずに進める。控えは web/data/servers/ に置き、自動では消さない`

const (
	backupLayout = "holoscope-20060102T150405Z.tar.gz"
	// これより古い控えがあれば知らせる
	backupAge = 7 * 24 * time.Hour
	// backup.sh が、控えるデータがない時に返す
	noData = 3
	// restore.sh が失敗したが、サーバーは前と同じ状態だと確かめられた時に返す
	unchanged = 10
)

var (
	//go:embed lib.sh
	lib string
	//go:embed status.sh
	statusScript string
	//go:embed backup.sh
	backupScript string
	//go:embed setup.sh
	setupScript string
	//go:embed deploy.sh
	deployScript string
	//go:embed prepare.sh
	prepareScript string
	//go:embed restore.sh
	restoreScript string
	//go:embed changes.sh
	changesScript string
	//go:embed upgrade.sh
	upgradeScript string
	//go:embed retire.sh
	retireScript string
	//go:embed start.sh
	startScript string
	//go:embed dump.py
	dumpDB string
	//go:embed load.py
	loadDB string
	//go:embed info.py
	infoDB string

	hostName = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._@-]*$`)
)

type ctl struct {
	dir           string // 控えを置く場所
	yes, settings bool
	in            *bufio.Reader
	out           io.Writer
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	c := &ctl{dir: filepath.Join("data", "servers"), in: bufio.NewReader(os.Stdin), out: os.Stdout}
	if err := c.run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func (c *ctl) run(ctx context.Context, args []string) error {
	c.settings = false
	var words []string
	for _, arg := range args {
		switch {
		case arg == "--yes":
			c.yes = true
		case arg == "--settings":
			c.settings = true
		case strings.HasPrefix(arg, "-"):
			return errors.New(usage)
		default:
			words = append(words, arg)
		}
	}
	counts := map[string]int{"setup": 1, "deploy": 1, "status": 1, "backup": 1, "upgrade": 1, "restore": 2, "rollback": 2, "move": 2, "start": 1}
	if len(words) == 0 || counts[words[0]] != len(words)-1 || c.settings && words[0] != "restore" {
		return errors.New(usage)
	}
	command, hosts := words[0], words[1:]
	if command == "restore" || command == "rollback" {
		hosts = hosts[:1]
	}
	for _, host := range hosts {
		if !hostName.MatchString(host) {
			return fmt.Errorf("サーバーの名前が正しくありません: %q", host)
		}
	}
	switch command {
	case "status":
		return remote(ctx, hosts[0], nil, c.out, statusScript)
	case "setup":
		return remote(ctx, hosts[0], nil, c.out, setupScript)
	case "deploy":
		if err := c.confirm(hosts[0] + " を起動し直します。動いていれば、数十秒ほど止まります。続けますか?"); err != nil {
			return err
		}
		return remote(ctx, hosts[0], nil, c.out, deployScript)
	case "backup":
		path, err := c.backup(ctx, hosts[0])
		if err == nil && path == "" {
			return errors.New("控えるデータがありません。")
		}
		return err
	case "upgrade":
		return c.upgrade(ctx, hosts[0])
	case "restore":
		mode := ""
		if c.settings {
			mode = "settings"
		}
		return c.restore(ctx, hosts[0], words[2], mode)
	case "rollback":
		return c.restore(ctx, hosts[0], words[2], "rollback")
	case "start":
		if err := c.confirm(hosts[0] + " を動かし直します。別のサーバーでも動いていると、通知が二重に届きます。続けますか?"); err != nil {
			return err
		}
		return remote(ctx, hosts[0], nil, c.out, startScript)
	default:
		return c.move(ctx, hosts[0], hosts[1])
	}
}

// remote は、サーバーで script を動かす。秘密情報は引数に入れず、標準入出力だけで渡す
func remote(ctx context.Context, host string, in io.Reader, out io.Writer, script string, args ...string) error {
	command := "bash -c " + quote("dump_db="+quote(dumpDB)+"\nload_db="+quote(loadDB)+"\ninfo_db="+quote(infoDB)+"\n"+
		lib+script) + " holoscopectl"
	for _, arg := range args {
		command += " " + quote(arg)
	}
	cmd := exec.CommandContext(ctx, "ssh", "-o", "ConnectTimeout=10", "-o", "ServerAliveInterval=15", "--", host, command)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, out, os.Stderr
	if err := cmd.Run(); err != nil {
		if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == 255 {
			return fmt.Errorf("%s に接続できませんでした: %w", host, err)
		}
		return fmt.Errorf("%s での処理に失敗しました: %w", host, err)
	}
	return nil
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func (c *ctl) confirm(question string) error {
	if c.yes {
		return nil
	}
	fmt.Fprint(c.out, question+" [y/N]: ")
	answer, err := c.in.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if strings.ToLower(strings.TrimSpace(answer)) != "y" {
		return errors.New("やめました。何も変更していません。")
	}
	return nil
}

// backup は控えを手元に保存し、その場所を返す。サーバーにデータがなければ空を返す
func (c *ctl) backup(ctx context.Context, host string) (string, error) {
	path, err := c.save(host, func(w io.Writer) error { return remote(ctx, host, nil, w, backupScript) })
	if exit, ok := errors.AsType[*exec.ExitError](err); ok && exit.ExitCode() == noData {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return path, nil
}

// save は、write が書いた控えを、中身を確かめてから保存する
func (c *ctl) save(host string, write func(io.Writer) error) (string, error) {
	dir, err := filepath.Abs(filepath.Join(c.dir, host))
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	file, err := os.CreateTemp(dir, ".partial-*") // 本人だけが読める
	if err != nil {
		return "", err
	}
	defer os.Remove(file.Name()) // 仮の名前だけを消す
	defer file.Close()
	if err := write(file); err != nil {
		return "", err
	}
	if err := errors.Join(file.Sync(), file.Close(), check(file.Name())); err != nil {
		return "", err
	}
	// 今ある控えを上書きしない。同じ秒のものがあれば、次の秒の名前にする
	var path string
	for at := time.Now().UTC(); ; at = at.Add(time.Second) {
		path = filepath.Join(dir, at.Format(backupLayout))
		if err = os.Link(file.Name(), path); !errors.Is(err, os.ErrExist) {
			break
		}
	}
	if err != nil {
		return "", err
	}
	fmt.Fprintln(c.out, "控えを保存しました:", path)
	return path, c.reportOld(host, time.Now().Add(-backupAge))
}

// check は、控えが最後まで読め、必要なものが入っていることを確かめる
func check(path string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	plain, err := gzip.NewReader(file)
	if err != nil {
		return fmt.Errorf("控えを読めません: %w", err)
	}
	plain.Multistream(false) // 後ろに詰め物を付ける tar がある
	missing := map[string]bool{"holoscope.db": true, "holoscope.env": true, "commit": true}
	for files := tar.NewReader(plain); ; {
		header, err := files.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("控えを読めません: %w", err)
		}
		start := make([]byte, 16)
		n, _ := io.ReadFull(files, start)
		name := filepath.Clean(header.Name)
		if name == "holoscope.db" && !bytes.HasPrefix(start, []byte("SQLite format 3")) {
			return errors.New("控えの中のデータベースが壊れています。")
		}
		if _, err := io.Copy(io.Discard, files); err != nil {
			return fmt.Errorf("控えを読めません: %w", err)
		}
		if n > 0 {
			delete(missing, name)
		}
	}
	// gzip の検査用の値まで読む
	if _, err := io.Copy(io.Discard, plain); err != nil {
		return fmt.Errorf("控えを読めません: %w", err)
	}
	if len(missing) > 0 {
		return errors.New("控えの中身が足りません。")
	}
	return nil
}

// reportOld は、古い控えがあれば知らせる。あとで必要になるかもしれないので、自動では消さない
func (c *ctl) reportOld(host string, limit time.Time) error {
	dir, err := filepath.Abs(filepath.Join(c.dir, host))
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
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
		fmt.Fprintf(c.out, "7日より前の控えが %d 個あります。退会した人の情報も残っているので、要らなくなったら消してください: %s\n", count, dir)
	}
	return nil
}

func (c *ctl) upgrade(ctx context.Context, host string) error {
	var changes bytes.Buffer
	if err := remote(ctx, host, nil, &changes, changesScript); err != nil {
		return err
	}
	if changes.Len() == 0 {
		fmt.Fprintln(c.out, "最新の版です。")
		return nil
	}
	// 表示した版と、実際に入れる版を同じにする
	target, _, _ := strings.Cut(changes.String(), " ")
	fmt.Fprintf(c.out, "%s に入る変更:\n%s", host, changes.String())
	if err := c.confirm(host + " を更新します。入れ替える間、数十秒ほど止まります。続けますか?"); err != nil {
		return err
	}
	path, err := c.backup(ctx, host)
	if err != nil {
		return err
	}
	if err := remote(ctx, host, nil, c.out, upgradeScript, target); err != nil {
		return err
	}
	if path != "" {
		fmt.Fprintf(c.out, "あとで問題が見つかったら、次のコマンドで更新前の版とデータに戻せます。更新した後に増えたデータは失われます。\n  mise run ctl rollback %s %s\n", host, path)
	}
	return nil
}

func (c *ctl) restore(ctx context.Context, host, path, mode string) error {
	if err := check(path); err != nil {
		return err
	}
	if err := remote(ctx, host, nil, c.out, statusScript); err != nil {
		return err
	}
	target := "データ"
	if mode == "rollback" {
		target = "版とデータ"
	}
	if err := c.confirm(fmt.Sprintf("%s の%sを、控え %s の時点に戻します。その後に増えたデータは失われ、入れ替える間、数十秒ほど止まります。続けますか?",
		host, target, filepath.Base(path))); err != nil {
		return err
	}
	if err := remote(ctx, host, nil, c.out, prepareScript); err != nil {
		return err
	}
	if _, err := c.backup(ctx, host); err != nil {
		return err
	}
	return c.send(ctx, host, path, mode)
}

func (c *ctl) send(ctx context.Context, host, path, mode string) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	return remote(ctx, host, file, c.out, restoreScript, mode)
}

func (c *ctl) move(ctx context.Context, from, to string) error {
	if from == to {
		return errors.New("引っ越し元と引っ越し先が同じです。")
	}
	for _, host := range []string{from, to} {
		fmt.Fprintf(c.out, "[%s]\n", host)
		if err := remote(ctx, host, nil, c.out, statusScript); err != nil {
			return err
		}
	}
	if err := c.confirm(fmt.Sprintf("%s のデータと設定を %s に移し、%s を止めます。%s に今あるデータは置き換わります。続けますか?",
		from, to, from, to)); err != nil {
		return err
	}
	if err := remote(ctx, to, nil, c.out, prepareScript); err != nil {
		return err
	}
	if _, err := c.backup(ctx, to); err != nil {
		return err
	}
	path, err := c.save(from, func(w io.Writer) error { return remote(ctx, from, nil, w, retireScript) })
	if err == nil {
		err = c.send(ctx, to, path, "settings")
		if exit, ok := errors.AsType[*exec.ExitError](err); err != nil && !(ok && exit.ExitCode() == unchanged) {
			// 移した先で続きが動いているかもしれない。両方を動かすと、通知が二重に届く
			return fmt.Errorf("%w\n%s を元に戻せたか分からないため、%s は止めたままにしています。両方を status で確かめてください。"+
				"%[2]s が元のデータのままか止まっていれば、%[3]s を start で動かし直せます", err, to, from)
		}
	}
	if err != nil {
		// 止める前に失敗していれば、start は何もせずに失敗する
		if remote(context.WithoutCancel(ctx), from, nil, c.out, startScript) != nil {
			fmt.Fprintf(c.out, "%s の様子を status で確かめてください。\n", from)
		}
		return err
	}
	fmt.Fprintf(c.out, "%s に引っ越しました。%s は止めたままにしています。\n", to, from)
	return nil
}
