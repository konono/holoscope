// holoscopectl は、Podman で holoscope を動かしているサーバーの上で使う。
// 起動、更新、控えの作成と復元、引っ越しができる
package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
)

const usage = `使い方: holoscopectl <コマンド>

  setup            設定ファイルを用意する。最初に1度だけ使う
  deploy           今の版をビルドし直して起動する。最初の起動と、設定を変えた時に使う
  status           版、動作、利用者の数を表示する
  backup           データと設定の控えを、サーバーの中に保存する
  upgrade          GitHub の main の最新版に更新する。holoscopectl も新しくする
  restore <控え>   控えのデータに戻す。--settings を付けると、設定と秘密情報も戻す
  rollback <控え>  控えを作った時の版とデータに、両方とも戻す。更新した後に問題が見つかった時に使う
  stop             最後の控えを作って止める。再起動しても動き出さない。引っ越す時に使う
  start            stop で止めたものを動かし直す

backup と stop は、後ろに - を付けると、控えを標準出力にも書く。手元に保存する時に使う:
  ssh <サーバー> holoscopectl backup - > 控え.tar.gz

upgrade、restore、rollback は、先に今のデータの控えを作り、失敗したら元に戻す。
--yes を付けると、確認せずに進める。控えは自動では消さない`

type ctl struct {
	*server
	yes bool
	in  io.Reader
	out io.Writer // 結果。途中の経過は server.log に書く
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == databaseCommand {
		if err := databaseMain(os.Args[2:], os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	// 途中で ssh が切れても、止めたままにせず最後まで進める
	signal.Ignore(syscall.SIGHUP, syscall.SIGPIPE)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// 077 だと、取り込んだファイルをコンテナの中から読めなくなる
	syscall.Umask(0o022)
	if err := start(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func start(ctx context.Context) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	c := &ctl{server: newServer(home, self, os.Stderr), in: os.Stdin, out: os.Stdout}
	return c.run(ctx, os.Args[1:])
}

func (c *ctl) run(ctx context.Context, args []string) error {
	var words []string
	withSettings := false
	for _, arg := range args {
		switch {
		case arg == "--yes":
			c.yes = true
		case arg == "--settings":
			withSettings = true
		case arg == "--help" || arg == "-h":
			words = []string{"help"}
		case arg != "-" && strings.HasPrefix(arg, "-"):
			return errors.New(usage)
		default:
			words = append(words, arg)
		}
	}
	if len(words) == 0 {
		return errors.New(usage)
	}
	command, rest := words[0], words[1:]
	stream := (command == "backup" || command == "stop") && len(rest) == 1 && rest[0] == "-"
	takesBackup := command == "restore" || command == "rollback"
	if !stream && (takesBackup != (len(rest) == 1) || len(rest) > 1) || withSettings && command != "restore" {
		return errors.New(usage)
	}
	switch command {
	case "help":
		fmt.Fprintln(c.out, usage)
		return nil
	case "status":
		return c.status(ctx, c.out)
	}
	unlock, err := c.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if c.work, err = os.MkdirTemp("/var/tmp", "holoscopectl."); err != nil { // 本人だけが読める
		return err
	}
	defer func() {
		if !c.keepWork {
			os.RemoveAll(c.work)
		}
	}()
	switch command {
	case "setup":
		return c.setup(ctx)
	case "deploy":
		return c.deploy(ctx)
	case "backup":
		return c.backup(ctx, stream)
	case "upgrade":
		return c.upgrade(ctx)
	case "restore":
		return c.restore(ctx, rest[0], withSettings)
	case "rollback":
		return c.rollback(ctx, rest[0])
	case "stop":
		return c.stop(ctx, stream)
	case "start":
		return c.start(ctx)
	}
	return errors.New(usage)
}

func (c *ctl) confirm(ctx context.Context, question string) error {
	if c.yes {
		return nil
	}
	fmt.Fprint(c.log, question+" [y/N]: ")
	answer := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(c.in).ReadString('\n')
		answer <- line
	}()
	select {
	case line := <-answer:
		if strings.ToLower(strings.TrimSpace(line)) == "y" {
			return nil
		}
	case <-ctx.Done():
	}
	return errors.New("やめました。アプリとデータは変えていません。")
}
