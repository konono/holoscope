package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	image         = "localhost/holoscope"
	volume        = "holoscope-data"
	appService    = "holoscope.service"
	tunnelService = "holoscope-tunnel.service"
	tunnelUnit    = "holoscope-tunnel.container"

	appEnv    = "holoscope.env"
	tunnelEnv = "tunnel.env"
	// stop で止めたサービスの名前を書いておく
	stoppedFile = "moved"
)

// server は、このプログラムを動かしているサーバー
type server struct {
	home, repo, settings, units, backups string
	self                                 string // 更新する時に置き換える、このプログラムの場所
	program                              string // DB を扱う時に動かすプログラム。ふだんは self と同じ
	work                                 string // 一時ファイルを置く場所
	keepWork                             bool   // 元に戻せなかった時は、直前のデータを残す
	log                                  io.Writer
}

func newServer(home, self string, log io.Writer) *server {
	// holoscope.container などが %h/.config を参照するため、XDG_CONFIG_HOME には従わない
	return &server{home: home, self: self, program: self, log: log,
		repo:     filepath.Join(home, "gitrepo", "holoscope"),
		settings: filepath.Join(home, ".config", "holoscope"),
		units:    filepath.Join(home, ".config", "containers", "systemd"),
		backups:  filepath.Join(home, ".local", "share", "holoscope", "backups")}
}

func (s *server) say(format string, args ...any) { fmt.Fprintf(s.log, format+"\n", args...) }

func (s *server) sayVersion(ctx context.Context, done string) error {
	version, err := s.git(ctx, "log", "-1", "--format=%h %s")
	s.say("%s: %s", done, version)
	return err
}

func (s *server) setting(name string) string { return filepath.Join(s.settings, name) }

func exists(path string) bool {
	_, err := os.Stat(path)
	return !errors.Is(err, os.ErrNotExist)
}

// readSetting は、KEY=値 の形のファイルから値を読む。なければ空を返す
func readSetting(path, key string) string {
	body, _ := os.ReadFile(path)
	value := ""
	for line := range strings.Lines(string(body)) {
		if v, ok := strings.CutPrefix(line, key+"="); ok {
			value = strings.TrimRight(v, "\r\n")
		}
	}
	return value
}

// writeFile は、所有者だけが読めるファイルを作る。途中で失敗しても、前の内容を壊さない
func writeFile(path string, body []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".partial-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, err = file.Write(body)
	if err := errors.Join(err, file.Sync(), file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

// lock は、2つの操作が同時に進まないようにする
func (s *server) lock() (func(), error) {
	if err := os.MkdirAll(s.settings, 0o700); err != nil {
		return nil, err
	}
	dir, err := os.Open(s.settings)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		dir.Close()
		return nil, errors.New("another holoscopectl is running; wait until it finishes")
	}
	return func() {
		_ = syscall.Flock(int(dir.Fd()), syscall.LOCK_UN)
		dir.Close()
	}, nil
}

// command は、秘密情報を引数に入れない
func (s *server) command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "HOME="+s.home)
	// Ctrl+C を直接は届けず、元に戻す処理まで止まらないようにする
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGINT) }
	cmd.WaitDelay = 20 * time.Second
	return cmd
}

// output は標準出力を返す。失敗したら、エラーの最後の部分を付ける
func (s *server) output(ctx context.Context, name string, args ...string) (string, error) {
	var out, problem bytes.Buffer
	cmd := s.command(ctx, name, args...)
	cmd.Stdout, cmd.Stderr = &out, &problem
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", errors.New("interrupted")
		}
		return "", fmt.Errorf("%s %s: %w\n%s", name, strings.Join(args, " "), err, lastLines(problem.String(), 20))
	}
	return strings.TrimSpace(out.String()), nil
}

func lastLines(text string, n int) string {
	lines := strings.Split(strings.TrimSpace(text), "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}

func (s *server) git(ctx context.Context, args ...string) (string, error) {
	return s.output(ctx, "git", append([]string{"-C", s.repo}, args...)...)
}

func (s *server) isAncestor(ctx context.Context, old, new string) bool {
	_, err := s.git(ctx, "merge-base", "--is-ancestor", old, new)
	return err == nil
}

func (s *server) systemctl(ctx context.Context, verb string, services ...string) error {
	_, err := s.output(ctx, "systemctl", append([]string{"--user", verb}, services...)...)
	return err
}

// checkRepo は、ソースを切り替えてもよい状態かを確かめる
func (s *server) checkRepo(ctx context.Context) error {
	if !exists(filepath.Join(s.repo, ".git")) {
		return fmt.Errorf("%s does not exist; get it with git clone first", s.repo)
	}
	branch, err := s.git(ctx, "branch", "--show-current")
	if err != nil {
		return err
	}
	if branch != "main" {
		return fmt.Errorf("%s is not on the main branch", s.repo)
	}
	changed, err := s.git(ctx, "status", "--porcelain", "--untracked-files=no")
	if err != nil {
		return err
	}
	if changed != "" {
		return fmt.Errorf("%s has uncommitted changes", s.repo)
	}
	return nil
}

// ready は、動かしてよいサーバーかを確かめる。移行で止めたものを誤って動かすと、通知が二重に届く
func (s *server) ready(ctx context.Context) error {
	if exists(s.setting(stoppedFile)) {
		return errors.New("this server was stopped with \"holoscopectl stop\"; run \"holoscopectl start\" to resume")
	}
	return s.checkRepo(ctx)
}

// running は、動いている holoscope のサービスを返す。一時的に足したものも含む
func (s *server) running(ctx context.Context) ([]string, error) {
	list, err := s.output(ctx, "systemctl", "--user", "list-units", "--plain", "--no-legend", "--state=active,activating,deactivating", "holoscope*.service")
	if err != nil {
		return nil, err
	}
	var services []string
	for line := range strings.Lines(list) {
		name, _, _ := strings.Cut(strings.TrimSpace(line), " ")
		if name != "" && !strings.HasSuffix(name, "-network.service") && !strings.HasSuffix(name, "-volume.service") {
			services = append(services, name)
		}
	}
	return services, nil
}

func (s *server) masked(ctx context.Context) bool {
	var out bytes.Buffer
	cmd := s.command(ctx, "systemctl", "--user", "is-enabled", appService)
	cmd.Stdout = &out
	_ = cmd.Run() // mask していると、0以外で終わる
	return strings.TrimSpace(out.String()) == "masked"
}

func (s *server) imageID(ctx context.Context, tag string) string {
	id, err := s.output(ctx, "podman", "image", "inspect", "-f", "{{.Id}}", image+":"+tag)
	if err != nil {
		return ""
	}
	return id
}

// build は、動いているものには触れずに、今のソースからイメージを作って確かめる
func (s *server) build(ctx context.Context) error {
	s.say("Building...")
	version, err := s.git(ctx, "rev-parse", "--short", "HEAD")
	if err != nil {
		return err
	}
	if _, err := s.output(ctx, "podman", "build", "--build-arg", "VERSION="+version, "-t", image+":new", s.repo); err != nil {
		return err
	}
	// /healthz では分からない、同期する側の問題を、切り替える前に見つける
	_, err = s.output(ctx, "podman", "run", "--rm", "--pull", "never", "--network", "none",
		"--entrypoint", "/app/.venv/bin/python", image+":new", "-c", "import web_runner.__main__")
	return err
}

// checkoutAndBuild は、ソースを target に切り替えてビルドする。失敗したらソースを old に戻す。アプリはまだ止めない
func (s *server) checkoutAndBuild(ctx context.Context, old, target string, more func(context.Context) error) error {
	_, err := s.git(ctx, "reset", "-q", "--keep", target)
	if err == nil {
		err = s.build(ctx)
	}
	if err == nil && more != nil {
		err = more(ctx)
	}
	if err != nil {
		_, back := s.git(context.WithoutCancel(ctx), "reset", "-q", "--keep", old)
		return errors.Join(err, back)
	}
	return nil
}

// buildSelf は、新しい holoscopectl を作っておく
func (s *server) buildSelf(ctx context.Context) error {
	_, err := s.output(ctx, "podman", "build", "--target", "ctl", "-o", s.work, s.repo)
	return err
}

func (s *server) replaceSelf() error {
	body, err := os.ReadFile(filepath.Join(s.work, "holoscopectl"))
	if err != nil {
		return err
	}
	// 実行中のファイルには書き込めないので、新しいファイルで置き換える
	next := s.self + ".new"
	defer os.Remove(next)
	if err := errors.Join(os.WriteFile(next, body, 0o755), os.Chmod(next, 0o755)); err != nil {
		return err
	}
	return os.Rename(next, s.self)
}

// closeTunnel は、tunnel.env を消したら公開をすぐに止める。後のビルドに失敗しても、止めたままにする
func (s *server) closeTunnel(ctx context.Context) error {
	unit := filepath.Join(s.units, tunnelUnit)
	if exists(s.setting(tunnelEnv)) || !exists(unit) {
		return nil
	}
	if err := s.systemctl(ctx, "stop", tunnelService); err != nil {
		return err
	}
	if err := os.Remove(unit); err != nil {
		return err
	}
	s.say("Stopped the tunnel.")
	return s.systemctl(ctx, "daemon-reload")
}

// installUnits は、systemd に渡す定義を、今のソースと設定に合わせる。tunnel.env がなければトンネルは動かさない
func (s *server) installUnits(ctx context.Context) error {
	if err := os.MkdirAll(s.units, 0o755); err != nil {
		return err
	}
	names := []string{"holoscope.container", "holoscope-data.volume", "holoscope.network"}
	if exists(s.setting(tunnelEnv)) {
		names = append(names, tunnelUnit)
	} else if err := os.RemoveAll(filepath.Join(s.units, tunnelUnit)); err != nil {
		return err
	}
	for _, name := range names {
		body, err := os.ReadFile(filepath.Join(s.repo, "deploy_scripts", "web", "podman", name))
		if err != nil {
			return err
		}
		if err := writeFile(filepath.Join(s.units, name), body); err != nil {
			return err
		}
	}
	return s.systemctl(ctx, "daemon-reload")
}

// copySettings は、設定を from のものに置き換える。from にないものは消す
func (s *server) copySettings(from, to string) error {
	for _, name := range []string{appEnv, tunnelEnv} {
		body, err := os.ReadFile(filepath.Join(from, name))
		if errors.Is(err, os.ErrNotExist) {
			if err := os.RemoveAll(filepath.Join(to, name)); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if err := writeFile(filepath.Join(to, name), body); err != nil {
			return err
		}
	}
	return nil
}

// before は、止める前の状態。失敗した時に戻す
type before struct {
	commit   string
	services []string
	image    string
	db       string // 直前のデータのコピー。データがなければ空
	masked   bool
}

// replace は、アプリを止め、change を行い、build で作ったイメージで起動する。失敗したら、commit のバージョンと直前のデータに戻す
func (s *server) replace(ctx context.Context, commit string, change func() error) error {
	old := before{commit: commit, image: s.imageID(ctx, "current"), masked: s.masked(ctx)}
	var err error
	if old.services, err = s.running(ctx); err != nil {
		return s.undoCheckout(ctx, commit, err)
	}
	saved := filepath.Join(s.work, "settings")
	if err := s.copySettings(s.settings, saved); err != nil {
		return s.undoCheckout(ctx, commit, err)
	}
	s.say("Stopping...")
	// ここから先は、データを確かめるまで、前と同じ状態だと言える
	hadData := true
	err = func() error {
		if len(old.services) > 0 {
			if err := s.systemctl(ctx, "stop", old.services...); err != nil {
				return err
			}
		}
		db, err := s.findDatabase(ctx)
		if err != nil {
			return err
		}
		if db != "" {
			copied := filepath.Join(s.work, "before.db")
			if _, err := s.database(ctx, "dump", db, copied, "0"); err != nil {
				return err
			}
			old.db = copied
		} else {
			hadData = false
		}
		if change != nil {
			if err := change(); err != nil {
				return err
			}
		}
		return s.launch(ctx, old.services)
	}()
	if err == nil {
		return nil
	}
	return s.recover(context.WithoutCancel(ctx), old, hadData, err)
}

func (s *server) undoCheckout(ctx context.Context, commit string, problem error) error {
	_, err := s.git(context.WithoutCancel(ctx), "reset", "-q", "--keep", commit)
	return errors.Join(problem, err)
}

// launch は、build で作ったイメージに切り替えて起動する。others は、止める前に動いていたサービス
func (s *server) launch(ctx context.Context, others []string) error {
	s.say("Starting...")
	if _, err := s.output(ctx, "podman", "tag", image+":new", image+":current"); err != nil {
		return err
	}
	if err := s.installUnits(ctx); err != nil {
		return err
	}
	if err := s.systemctl(ctx, "unmask", appService, tunnelService); err != nil {
		return err
	}
	// アプリは、/healthz が応答するまで起動完了にならない
	services := []string{appService}
	if exists(s.setting(tunnelEnv)) {
		services = append(services, tunnelService)
	}
	for _, name := range others {
		if name != appService && name != tunnelService {
			services = append(services, name)
		}
	}
	if err := s.systemctl(ctx, "start", services...); err != nil {
		reason, _ := s.output(context.WithoutCancel(ctx), "journalctl", "--user", "-u", appService, "-n", "15", "--no-pager", "-o", "cat")
		return fmt.Errorf("could not start: %w\n%s", err, reason)
	}
	_, _ = s.output(ctx, "podman", "untag", image+":new", image+":new") // 残っていても困らない
	linger, err := s.output(ctx, "loginctl", "show-user", strconv.Itoa(os.Getuid()), "-p", "Linger", "--value")
	if err != nil || linger != "yes" {
		s.say("holoscope will stop when you log out of this server. Run \"loginctl enable-linger\" to keep it running.")
	}
	return nil
}

// recover は、失敗した時に元の状態へ戻す。problem は失敗した理由
func (s *server) recover(ctx context.Context, old before, hadData bool, problem error) error {
	s.say("Failed. Going back to the previous state...")
	lost := func(err error) error {
		s.keepWork = true
		return errors.Join(problem, err, fmt.Errorf("could not go back to the previous state; the last data and settings are kept in %s", s.work))
	}
	// トンネルがない時も stop は失敗するので、止まったかどうかは一覧で確かめる
	_ = s.systemctl(ctx, "stop", appService, tunnelService)
	services, err := s.running(ctx)
	if err != nil {
		return lost(err)
	}
	if slices.Contains(services, appService) || slices.Contains(services, tunnelService) {
		return lost(errors.New("could not stop holoscope"))
	}
	// バージョンかデータがなかったサーバーには、途中まで適用したものが残る。再起動しても起動しないようにする
	fresh := old.image == "" || !hadData
	var errs []error
	try := func(err error) { errs = append(errs, err) }
	if old.masked || fresh {
		try(s.systemctl(ctx, "mask", appService, tunnelService))
	}
	_, err = s.git(ctx, "reset", "-q", "--keep", old.commit)
	try(err)
	if saved := filepath.Join(s.work, "settings"); exists(filepath.Join(saved, appEnv)) {
		try(s.copySettings(saved, s.settings))
	}
	if old.db != "" {
		try(s.loadDatabase(ctx, old.db))
	}
	if old.image != "" {
		_, err := s.output(ctx, "podman", "tag", old.image, image+":current")
		try(err)
	}
	try(s.installUnits(ctx))
	if err := errors.Join(errs...); err != nil {
		return lost(err)
	}
	if fresh {
		return fmt.Errorf("%w\nThis server had no previous version or data, so holoscope was left stopped.", problem)
	}
	if len(old.services) == 0 {
		return fmt.Errorf("%w\nholoscope was already stopped, so it was left stopped.", problem)
	}
	_ = s.systemctl(ctx, "reset-failed", old.services...) // 失敗していないものがあると、エラーになる
	if err := s.systemctl(ctx, "start", old.services...); err != nil {
		return lost(err)
	}
	return fmt.Errorf("%w\nWent back to the previous version and data.", problem)
}

// findDatabase は、DB の場所を返す。なければ空を返す。確かめられない時は、ないことにせずエラーを返す
func (s *server) findDatabase(ctx context.Context) (string, error) {
	volumes, err := s.output(ctx, "podman", "volume", "ls", "--format", "{{.Name}}")
	if err != nil {
		return "", err
	}
	if !slices.Contains(strings.Fields(volumes), volume) {
		return "", nil
	}
	path, err := s.databasePath(ctx)
	if err != nil {
		return "", err
	}
	found, err := s.database(ctx, "exists", path)
	if err != nil || found != "yes" {
		return "", err
	}
	return path, nil
}

func (s *server) databasePath(ctx context.Context) (string, error) {
	dir, err := s.output(ctx, "podman", "volume", "inspect", "-f", "{{.Mountpoint}}", volume)
	return filepath.Join(dir, dbFile), err
}

// database は、データの所有者としてファイルを扱えるよう、podman unshare の中で自分自身を動かす
func (s *server) database(ctx context.Context, action string, args ...string) (string, error) {
	return s.output(ctx, "podman", append([]string{"unshare", s.program, databaseCommand, action}, args...)...)
}

// loadDatabase は、DB を path のもので置き換える。アプリは先に止めておく
func (s *server) loadDatabase(ctx context.Context, path string) error {
	// 新しいサーバーでは、コンテナを1度動かして、保存場所の所有者をアプリにする。すでにファイルがあれば何も変わらない
	tag := "new"
	if s.imageID(ctx, tag) == "" {
		tag = "current"
	}
	if _, err := s.output(ctx, "podman", "run", "--rm", "--pull", "never", "--network", "none", "-v", volume+":/data",
		"--entrypoint", "/bin/true", image+":"+tag); err != nil {
		return err
	}
	target, err := s.databasePath(ctx)
	if err != nil {
		return err
	}
	_, err = s.database(ctx, "load", target, path)
	return err
}
