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
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
)

// setup は、今ある設定を変えない
func (c *ctl) setup(ctx context.Context) error {
	path := c.setting(appEnv)
	if exists(path) {
		c.say("The settings file already exists: %s", path)
		return nil
	}
	version, err := c.currentOrLatest(ctx)
	if err != nil {
		return err
	}
	if err := c.prepare(ctx, version); err != nil {
		return err
	}
	example, err := os.ReadFile(filepath.Join(c.deployFiles(), "holoscope.env.example"))
	if err != nil {
		return err
	}
	key := make([]byte, 32)
	rand.Read(key)
	body := bytes.Replace(example, []byte("\nENCRYPTION_KEY=\n"), []byte("\nENCRYPTION_KEY="+base64.StdEncoding.EncodeToString(key)+"\n"), 1)
	if bytes.Equal(body, example) {
		return errors.New("holoscope.env.example has no ENCRYPTION_KEY= line")
	}
	if err := writeFile(path, body); err != nil {
		return err
	}
	c.say("Created the settings file: %s\nFill in the values, then run \"holoscopectl deploy\".", path)
	return nil
}

func (c *ctl) deploy(ctx context.Context) error {
	if err := c.ready(); err != nil {
		return err
	}
	if !exists(c.setting(appEnv)) {
		return errors.New("no settings file; run \"holoscopectl setup\" first")
	}
	if err := c.confirm(ctx, "This restarts holoscope. If it is running, it will be down for less than a minute. Continue?"); err != nil {
		return err
	}
	if err := c.closeTunnel(ctx); err != nil {
		return err
	}
	version, err := c.currentOrLatest(ctx)
	if err != nil {
		return err
	}
	if err := c.prepare(ctx, version); err != nil {
		return err
	}
	if err := c.replace(ctx, nil); err != nil {
		return err
	}
	c.say("Started holoscope %s", version)
	return nil
}

var digest = regexp.MustCompile(`(@sha256:[0-9a-f]{12})[0-9a-f]+`)

func (s *server) status(ctx context.Context, out io.Writer) error {
	version, err := s.appVersion(ctx)
	if err != nil {
		return err
	}
	list, err := s.output(ctx, "podman", "ps", "--filter", "name=^holoscope", "--format", "{{.Names}}|{{.Status}}|{{.Image}}")
	if err != nil {
		return err
	}
	containers := strings.Split(list, "\n")
	runs := func(name string) bool {
		return slices.ContainsFunc(containers, func(line string) bool { return strings.HasPrefix(line, name+"|") })
	}
	state := "running"
	switch {
	case exists(s.setting(stoppedFile)):
		state = `stopped (run "holoscopectl start" to resume)`
	case s.masked(ctx):
		state = "stopped (the last operation failed)"
	case !runs("holoscope"):
		state = "not running"
	case exists(s.setting(tunnelEnv)) && !runs("holoscope-tunnel"):
		state = "running, but the tunnel is down"
	}
	fmt.Fprintf(out, "Version:    %s\nState:      %s\n", version, state)
	if list != "" {
		fmt.Fprintln(out, "Containers:")
		table := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
		fmt.Fprintln(table, "  NAME\tSTATUS\tIMAGE")
		for _, line := range containers {
			// sha256 は、見分けられる長さにする
			line = digest.ReplaceAllString(line, "$1")
			fmt.Fprintln(table, "  "+strings.ReplaceAll(line, "|", "\t"))
		}
		if err := table.Flush(); err != nil {
			return err
		}
	}
	db, err := s.findDatabase(ctx)
	if err != nil {
		return err
	}
	if db != "" {
		info, err := s.database(ctx, "info", db)
		if err != nil {
			return err
		}
		fmt.Fprintln(out, "Data:       "+info)
	}
	var disk syscall.Statfs_t
	if err := syscall.Statfs(s.home, &disk); err != nil {
		return err
	}
	fmt.Fprintf(out, "Free disk:  %d GB\n", uint64(disk.Bavail)*uint64(disk.Bsize)/1e9)
	return nil
}

func (c *ctl) backup(ctx context.Context, stream bool) error {
	db, err := c.findDatabase(ctx)
	if err != nil {
		return err
	}
	if db == "" {
		return errors.New("there is no data to back up")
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
		return fmt.Errorf("could not send the backup, but it is saved on this server: %w", err)
	}
	c.say("Also wrote the same backup to standard output (%d bytes). If you ran this with \"> file\", it is in that file.", size)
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
	if err := c.ready(); err != nil {
		return err
	}
	if err := c.closeTunnel(ctx); err != nil {
		return err
	}
	latest, err := c.latest(ctx)
	if err != nil {
		return err
	}
	if err := c.upgradeApp(ctx, latest); err != nil {
		return err
	}
	if err := c.selfUpdate(ctx, latest); err != nil {
		return fmt.Errorf("the app is up to date, but holoscopectl could not be updated: %w", err)
	}
	return nil
}

func (c *ctl) upgradeApp(ctx context.Context, latest release) error {
	if c.imageID(ctx, "current") == "" {
		return errors.New("holoscope is not installed; run \"holoscopectl deploy\" first")
	}
	old, err := c.appVersion(ctx)
	if err != nil {
		return err
	}
	if !newer(latest.version(), old) {
		c.say("holoscope %s is already the latest version.", old)
		return nil
	}
	c.say("Upgrading holoscope: %s -> %s\nChanges: %s", old, latest.version(), latest.Page)
	if err := c.confirm(ctx, "holoscope will be down for less than a minute. Continue?"); err != nil {
		return err
	}
	saved, err := c.backupFirst(ctx)
	if err != nil {
		return err
	}
	if err := c.prepareRelease(ctx, latest.version()); err != nil {
		return err
	}
	if err := c.replace(ctx, nil); err != nil {
		return err
	}
	c.say("Upgraded holoscope to %s", latest.version())
	// リリースを始める前のバージョンは、もうダウンロードできない
	if _, err := parseVersion(old); err == nil && saved != "" {
		c.say("If you find a problem later, this goes back to the previous version and data. Data added after the upgrade will be lost.\n  holoscopectl rollback %s", saved)
	}
	return nil
}

func (c *ctl) restore(ctx context.Context, path string, withSettings bool) error {
	return c.goBack(ctx, path, "the data", func(in contents) error {
		if !withSettings {
			if !exists(c.setting(appEnv)) {
				return errors.New("this server has no settings; add --settings")
			}
			if readSetting(c.setting(appEnv), "ENCRYPTION_KEY") != readSetting(in.path(appEnv), "ENCRYPTION_KEY") {
				return errors.New("ENCRYPTION_KEY differs from the backup, so the Google connections would stop working; add --settings")
			}
		}
		return nil
	}, func(_ contents, current string) error { return c.prepare(ctx, current) }, func(in contents) error {
		if !withSettings {
			return nil
		}
		return c.copySettings(in.dir, c.settings)
	})
}

func (c *ctl) rollback(ctx context.Context, path string) error {
	return c.goBack(ctx, path, "the version and the data", func(in contents) error {
		if _, err := parseVersion(in.version); err != nil {
			return errors.New("cannot roll back: the backup was made before holoscope had releases; use \"holoscopectl restore\" to restore only the data")
		}
		if !exists(c.setting(appEnv)) || readSetting(c.setting(appEnv), "ENCRYPTION_KEY") != readSetting(in.path(appEnv), "ENCRYPTION_KEY") {
			return errors.New("cannot roll back: ENCRYPTION_KEY differs from the backup")
		}
		return nil
	}, func(in contents, _ string) error { return c.prepareRelease(ctx, in.version) }, nil)
}

// goBack は、バックアップのデータに戻す。check は何かを変える前に、prepare は止める前に、change は止めた後に呼ぶ。
// prepare には、今のバージョンも渡す
func (c *ctl) goBack(ctx context.Context, path, what string, check func(contents) error,
	prepare func(contents, string) error, change func(contents) error) error {
	in, err := c.open(ctx, path)
	if err != nil {
		return err
	}
	current, err := c.currentOrLatest(ctx)
	if err != nil {
		return err
	}
	if newer(in.version, current) {
		return errors.New("the backup was made by a newer version; run \"holoscopectl upgrade\" first")
	}
	if err := check(in); err != nil {
		return err
	}
	if err := c.status(ctx, c.log); err != nil {
		return err
	}
	if err := c.confirm(ctx, "This puts "+what+" back to the backup "+filepath.Base(path)+". Data added since then will be lost, and holoscope will be down for less than a minute. Continue?"); err != nil {
		return err
	}
	if _, err := c.backupFirst(ctx); err != nil {
		return err
	}
	if err := prepare(in, current); err != nil {
		return err
	}
	if err := c.replace(ctx, func() error {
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
	version, err := c.appVersion(ctx)
	c.say("Restored the data and started holoscope %s", version)
	return err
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
		return errors.New("holoscope is not running")
	}
	if err := c.confirm(ctx, "This stops holoscope. It stays stopped, even after a reboot, until you run \"holoscopectl start\". Continue?"); err != nil {
		return err
	}
	// 再開する時に使う
	if err := writeFile(c.setting(stoppedFile), []byte(strings.Join(services, "\n")+"\n")); err != nil {
		return err
	}
	c.say("Stopping...")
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
			return errors.Join(err, fmt.Errorf("could not start holoscope again; check \"holoscopectl status\": %w", again))
		}
		return fmt.Errorf("%w\nThe stop failed, so holoscope was started again.", err)
	}
	c.say("Stopped. To move to another server, copy this backup there and run:\n  holoscopectl restore --settings <file>")
	if !stream {
		return nil
	}
	return c.send(saved)
}

func (c *ctl) start(ctx context.Context) error {
	if !exists(c.setting(stoppedFile)) {
		return errors.New("this server was not stopped with \"holoscopectl stop\"")
	}
	if err := c.confirm(ctx, "This starts holoscope again. If it also runs on another server, notifications will be sent twice. Continue?"); err != nil {
		return err
	}
	if err := c.revive(ctx); err != nil {
		return err
	}
	c.say("Started again.")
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
