// holoscopectl は、Podman で holoscope を動かしているサーバーの上で使う。
// 起動、更新、バックアップの作成と復元、移行ができる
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

const usage = `Usage: holoscopectl <command>

  setup            Create the settings file. Run once, before the first deploy
  deploy           Build the current version and start it. Run after changing the settings
  status           Show the version, containers and number of users
  backup           Save a backup of the data and settings on this server
  upgrade          Upgrade the app to the latest main on GitHub, then run self-update
  self-update      Update holoscopectl to the latest release. The app keeps running
  restore <file>   Restore the data from a backup. --settings also restores settings and secrets
  rollback <file>  Go back to the app version and data of a backup, after a bad upgrade
  stop             Save a last backup and stop, even across reboots. For moving to another server
  start            Resume after stop
  version          Show the version of holoscopectl

<file> is a backup file.

"backup -" and "stop -" also write the backup to standard output, to save it on another machine:
  ssh <server> holoscopectl backup - > backup.tar.gz

upgrade, restore and rollback back up the current data first, and undo everything if they fail.
--yes skips the confirmation. Backups are never deleted automatically.`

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
	case "version":
		fmt.Fprintln(c.out, c.version)
		return nil
	}
	unlock, err := c.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if c.work, err = os.MkdirTemp("/var/tmp", "holoscopectl."); err != nil { // 所有者だけが読める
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
		if err := c.upgrade(ctx); err != nil {
			return err
		}
		if err := c.selfUpdate(ctx); err != nil {
			return fmt.Errorf("the app is up to date, but holoscopectl could not be updated: %w", err)
		}
		return nil
	case "self-update":
		return c.selfUpdate(ctx)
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
	return errors.New("cancelled; the app and the data are unchanged")
}
