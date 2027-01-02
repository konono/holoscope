package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// github は、リリースの公開元
type github struct {
	t     *testing.T
	dir   string            // 公開したイメージ
	pages map[string]string // holoscopectl のリリース。場所と内容
	url   string
}

// host は、フォルダを HOME にしたサーバー
type host struct {
	*ctl
	t        *testing.T
	out, log bytes.Buffer
}

func newGitHub(t *testing.T) *github {
	t.Helper()
	t.Parallel()
	g := &github{t: t, dir: t.TempDir(), pages: map[string]string{}}
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if page, ok := g.pages[r.URL.Path]; ok {
			io.WriteString(w, page)
		} else {
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(web.Close)
	g.url = web.URL
	g.publish("0.1.0")
	return g
}

// publish は、新しいバージョンをリリースする。problems は、fakePodman が失敗する理由
func (g *github) publish(version string, problems ...string) {
	g.t.Helper()
	deploy := filepath.Join(g.dir, version, "deploy")
	if err := errors.Join(os.RemoveAll(deploy), os.CopyFS(deploy, os.DirFS("../../../deploy_scripts/web"))); err != nil {
		g.t.Fatal(err)
	}
	// 起動の設定が、どのバージョンのものか分かるようにする
	unit := filepath.Join(deploy, "podman", "holoscope.container")
	body, err := os.ReadFile(unit)
	if err != nil {
		g.t.Fatal(err)
	}
	write(g.t, unit, string(body)+"# "+version)
	for _, problem := range problems {
		write(g.t, filepath.Join(g.dir, version, problem), "")
	}
	g.publishFile(version, program(version))
}

// program は、version と答えるだけの holoscopectl
func program(version string) string {
	return "#!/bin/sh\n[ \"$1\" = version ] && echo " + version + "\n"
}

func (g *github) publishFile(version, body string) {
	g.t.Helper()
	var archive bytes.Buffer
	zipped := gzip.NewWriter(&archive)
	files := tar.NewWriter(zipped)
	err := files.WriteHeader(&tar.Header{Name: "holoscopectl", Mode: 0o755, Size: int64(len(body))})
	_, writeErr := io.WriteString(files, body)
	if err := errors.Join(err, writeErr, files.Close(), zipped.Close()); err != nil {
		g.t.Fatal(err)
	}
	name := "holoscopectl_linux_" + runtime.GOARCH + ".tar.gz"
	g.pages["/"+name] = archive.String()
	g.pages["/checksums.txt"] = fmt.Sprintf("%x  other.tar.gz\n%x  %s\n", sha256.Sum256(nil), sha256.Sum256(archive.Bytes()), name)
	g.pages["/latest"] = fmt.Sprintf(`{"tag_name": "v%s", "html_url": "https://example.com/releases", "assets": [{"name": %q, "browser_download_url": %q}, {"name": "checksums.txt", "browser_download_url": %q}]}`,
		version, name, g.url+"/"+name, g.url+"/checksums.txt")
}

// empty は、holoscopectl だけを入れたサーバーを作る
func (g *github) empty() *host {
	g.t.Helper()
	h := &host{t: g.t}
	home := g.t.TempDir()
	h.ctl = &ctl{server: newServer(home, filepath.Join(home, "holoscopectl"), &h.log), yes: true, in: strings.NewReader(""), out: &h.out}
	h.program, h.version, h.releases = helper, "0.1.0", g.url+"/latest"
	write(g.t, h.self, "ctl old")
	if err := os.Symlink(g.dir, h.file("registry")); err != nil {
		g.t.Fatal(err)
	}
	return h
}

// server は、user という利用者がいる動作中のサーバーを作る
func (g *github) server(key, user string) *host {
	g.t.Helper()
	h := g.empty()
	write(g.t, h.setting(appEnv), "ENCRYPTION_KEY="+key+"\nYOUTUBE_STATS_DAYS=29\n")
	write(g.t, h.setting(tunnelEnv), "TUNNEL_TOKEN="+key+"\n")
	h.must("deploy")
	h.sql(`CREATE TABLE users (name TEXT); CREATE TABLE history (id); CREATE TABLE viewers (at INTEGER);
		CREATE TABLE runner_state (key TEXT); INSERT INTO runner_state VALUES ('snapshot'), ('kept');
		INSERT INTO viewers VALUES (unixepoch() - 25 * 86400), (unixepoch());
		PRAGMA user_version = 16; INSERT INTO users VALUES ('` + user + `')`)
	return h
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func remove(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
}

func query(t *testing.T, path, text string) string {
	t.Helper()
	if !exists(path) {
		write(t, path, "")
	}
	db, err := openDatabase(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	// アプリと同じ形にする
	if _, err := db.Exec("PRAGMA journal_mode = WAL"); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(text, "SELECT") {
		if _, err := db.Exec(text); err != nil {
			t.Fatal(err)
		}
		return ""
	}
	var value string
	if err := db.QueryRow(text).Scan(&value); err != nil {
		t.Fatal(err)
	}
	return value
}

func (h *host) file(names ...string) string {
	return filepath.Join(append([]string{h.home}, names...)...)
}

func (h *host) sql(text string) string {
	h.t.Helper()
	return query(h.t, h.file("volume", dbFile), text)
}

func (h *host) run(args ...string) error {
	h.out.Reset()
	h.log.Reset()
	h.keepWork = false
	return h.ctl.run(context.Background(), args)
}

func (h *host) must(args ...string) {
	h.t.Helper()
	if err := h.run(args...); err != nil {
		h.t.Fatalf("%v: %v\n%s", args, err, h.log.String())
	}
}

func (h *host) fails(want string, args ...string) {
	h.t.Helper()
	if err := h.run(args...); err == nil || !strings.Contains(err.Error(), want) {
		h.t.Errorf("%v: err = %v, want %q", args, err, want)
	}
}

func names(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var list []string
	for _, entry := range entries {
		list = append(list, strings.TrimSuffix(entry.Name(), ".service"))
	}
	slices.Sort(list)
	return strings.Join(list, " ")
}

// state は、動いているサービス、イメージと起動の設定のバージョン、鍵、利用者を1行で返す
func (h *host) state() string {
	h.t.Helper()
	unit, _ := os.ReadFile(filepath.Join(h.units, "holoscope.container"))
	_, version, _ := strings.Cut(string(unit), "\n# 0")
	running, _ := os.ReadFile(h.file("images", "current"))
	return fmt.Sprintf("%s / 0%s / %s / %s / %s", names(h.t, h.file("active")), version, running,
		readSetting(h.setting(appEnv), "ENCRYPTION_KEY"), h.sql("SELECT name FROM users"))
}

func (h *host) expect(want string) {
	h.t.Helper()
	if got := h.state(); got != want {
		h.t.Errorf("\n got %s\nwant %s", got, want)
	}
	for _, pattern := range []string{h.file("volume", "*.partial"), h.file("volume", ".*.partial"), filepath.Join(h.backups, ".partial-*"), h.setting(".partial-*")} {
		if left, _ := filepath.Glob(pattern); len(left) > 0 {
			h.t.Errorf("left: %v", left)
		}
	}
	if !h.keepWork && exists(h.work) {
		h.t.Errorf("left: %s", h.work)
	}
}

func (h *host) saved() []string {
	files, _ := filepath.Glob(filepath.Join(h.backups, "holoscope-*.tar.gz"))
	return files
}

const both = "holoscope holoscope-tunnel"

func TestBackupAndRestore(t *testing.T) {
	h := newGitHub(t).server("a", "subaru")
	old := filepath.Join(h.backups, time.Now().UTC().Add(-8*24*time.Hour).Format(backupLayout))
	write(t, old, "old")
	h.must("backup")
	saved := h.saved()
	// 古いバックアップは知らせるだけで、消さない
	if len(saved) != 2 || saved[0] != old || !strings.Contains(h.log.String(), "Backups older than 7 days: 1") {
		t.Fatalf("backups = %v\n%s", saved, h.log.String())
	}
	if info, _ := os.Stat(saved[1]); info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v", info.Mode())
	}
	h.work = t.TempDir()
	in, err := h.open(context.Background(), saved[1])
	if err != nil {
		t.Fatal(err)
	}
	// バックアップを置いている間に期限が来る数値は入れない。DB のスキーマバージョンは残す
	if got := query(t, in.path(dbFile), "SELECT (SELECT count(*) FROM viewers) || (SELECT group_concat(key) FROM runner_state) || (SELECT user_version FROM pragma_user_version)"); got != "1kept16" {
		t.Errorf("numbers = %s", got)
	}
	h.sql("UPDATE users SET name = 'changed'")
	h.must("restore", saved[1])
	h.expect(both + " / 0.1.0 / 0.1.0 / a / subaru")

	// 標準出力には、バックアップだけを書く
	h.log.Reset()
	h.must("backup", "-")
	sent := filepath.Join(t.TempDir(), "sent.tar.gz")
	write(t, sent, h.out.String())
	// どちらのマシンに保存したかが分かる
	host, _ := os.Hostname()
	for _, want := range []string{"on this server (" + host + ")", fmt.Sprintf("to standard output (%d bytes)", h.out.Len())} {
		if !strings.Contains(h.log.String(), want) {
			t.Errorf("%q is not in %s", want, h.log.String())
		}
	}
	count := len(h.saved())
	h.sql("UPDATE users SET name = 'changed'")
	h.must("restore", sent)
	h.expect(both + " / 0.1.0 / 0.1.0 / a / subaru")
	if len(h.saved()) != count+1 { // 戻す前のバックアップが増える
		t.Errorf("backups = %v", h.saved())
	}
	h.must("status")
	if got := h.out.String(); !strings.Contains(got, "users: 1, stream records: 0, DB schema version: 16") || !strings.Contains(got, "0.1.0") {
		t.Errorf("status = %s", got)
	}
}

// 管理しているコンテナを、どちらも表示する
func TestStatusShowsTheContainers(t *testing.T) {
	h := newGitHub(t).server("a", "subaru")
	expect := func(wants ...string) {
		t.Helper()
		h.must("status")
		for _, want := range wants {
			if !regexp.MustCompile("(?m)^" + want + "$").MatchString(h.out.String()) {
				t.Errorf("no %q in\n%s", want, h.out.String())
			}
		}
	}
	app, tunnel := `  holoscope +Up +localhost/holoscope:current`, `  holoscope-tunnel +Up +docker.io/cloudflare/cloudflared@sha256:0123456789ab`
	expect("State: +running", app, tunnel)
	remove(t, h.file("active", tunnelService))
	expect("State: +running, but the tunnel is down", app)
	remove(t, h.file("active", appService))
	expect("State: +not running")
	if strings.Contains(h.out.String(), "Containers") {
		t.Error(h.out.String())
	}
}

// brokenPipe は、途中で接続が切れた時のように、書き込みに失敗する
type brokenPipe struct{}

func (brokenPipe) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

// 接続元に送れなくても、サーバーの中には戻せるバックアップが残る
func TestBackupSurvivesALostConnection(t *testing.T) {
	for _, command := range []string{"backup", "stop"} {
		t.Run(command, func(t *testing.T) {
			h := newGitHub(t).server("a", "subaru")
			h.ctl.out = brokenPipe{}
			h.fails("saved on this server", command, "-")
			if len(h.saved()) != 1 {
				t.Fatalf("backups = %v", h.saved())
			}
			h.sql("UPDATE users SET name = 'changed'")
			h.must("restore", h.saved()[0])
			h.expect(both + " / 0.1.0 / 0.1.0 / a / subaru")
		})
	}
}

// 新しいサーバーは、setup で設定を用意し、値を書いてから deploy で起動する
func TestSetupAndDeploy(t *testing.T) {
	h := newGitHub(t).empty()
	h.fails("setup", "deploy")
	h.must("setup")
	env := h.setting(appEnv)
	key := readSetting(env, "ENCRYPTION_KEY")
	if raw, err := base64.StdEncoding.DecodeString(key); err != nil || len(raw) != 32 {
		t.Errorf("bad key: %v", err)
	}
	if info, _ := os.Stat(env); info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v", info.Mode())
	}
	h.must("setup") // 書いた設定を上書きしない
	if readSetting(env, "ENCRYPTION_KEY") != key {
		t.Error("replaced the settings")
	}
	expect := func(want string) {
		t.Helper()
		if got := names(t, h.file("active")); got != want {
			t.Errorf("active = %s, want %s", got, want)
		}
	}
	write(t, h.file("crash-once"), "") // 設定の誤りなどで、最初は起動できない
	h.fails("the last log line", "deploy")
	expect("")
	h.fails("not running", "stop")
	h.must("deploy")
	expect("holoscope")
	// トンネルは、設定を置けば動き、消せば止まる
	write(t, h.setting(tunnelEnv), "TUNNEL_TOKEN=x\n")
	h.must("deploy")
	expect(both)
	remove(t, h.setting(tunnelEnv))
	// 起動できないイメージでも、公開は先に停止する
	broken := h.file("bad-image")
	write(t, broken, "")
	h.fails("cannot import", "deploy")
	expect("holoscope")
	if exists(filepath.Join(h.units, tunnelUnit)) {
		t.Error("the tunnel would start again after a reboot")
	}
	remove(t, broken)
	h.must("deploy")
	expect("holoscope")
}

// 連続してバックアップを作っても、前のバックアップを上書きしない
func TestBackupsAreNeverReplaced(t *testing.T) {
	h := newGitHub(t).server("a", "subaru")
	bodies := map[string]string{}
	for _, name := range []string{"1", "2", "3"} {
		h.sql("UPDATE users SET name = '" + name + "'")
		h.must("backup")
		for _, path := range h.saved() {
			body, _ := os.ReadFile(path)
			if before, ok := bodies[path]; ok && before != string(body) {
				t.Errorf("%s was replaced", path)
			}
			bodies[path] = string(body)
		}
	}
	// 作ったばかりのバックアップに戻しても、直前のバックアップがそれを置き換えない
	h.must("restore", h.saved()[1])
	if got := h.sql("SELECT name FROM users"); got != "2" || len(h.saved()) != 4 {
		t.Errorf("name = %s, backups = %v", got, h.saved())
	}
}

func TestRestoreChecksTheBackupFirst(t *testing.T) {
	g := newGitHub(t)
	a, b := g.server("a", "subaru"), g.server("b", "okayu")
	a.must("backup")
	saved := a.saved()[0]
	want := b.state()
	b.fails("ENCRYPTION_KEY", "restore", saved)
	b.fails("ENCRYPTION_KEY", "rollback", saved)
	body, _ := os.ReadFile(saved)
	broken := filepath.Join(t.TempDir(), "broken.tar.gz")
	write(t, broken, string(body[:len(body)/2]))
	b.fails("cannot read the backup", "restore", "--settings", broken)
	b.expect(want)
	if len(b.saved()) != 0 {
		t.Error("saved a backup for a broken one")
	}
	b.must("restore", "--settings", saved)
	b.expect(both + " / 0.1.0 / 0.1.0 / a / subaru")

	g.publish("0.2.0")
	a.must("upgrade")
	a.must("backup")
	files := a.saved()
	b.fails("newer version", "restore", files[len(files)-1])
}

func TestUpgrade(t *testing.T) {
	g := newGitHub(t)
	h := g.server("a", "subaru")
	// 一時的に足したサービスも、止めてから再起動する
	write(t, filepath.Join(h.units, "holoscope-collect.container"), "")
	write(t, h.file("active", "holoscope-collect.service"), "")
	h.must("upgrade")
	if !strings.Contains(h.log.String(), "holoscope 0.1.0 is already the latest") || len(h.saved()) != 0 {
		t.Errorf("log = %s", h.log.String())
	}
	g.publish("0.2.0")
	h.yes = false
	h.fails("cancelled", "upgrade")
	h.in = strings.NewReader("y\n")
	h.must("upgrade")
	h.expect("holoscope holoscope-collect holoscope-tunnel / 0.2.0 / 0.2.0 / a / subaru")
	if len(h.saved()) != 1 {
		t.Error("did not save a backup")
	}
	if body, _ := os.ReadFile(h.self); string(body) != program("0.2.0") {
		t.Errorf("holoscopectl = %s", body)
	}
	if info, _ := os.Stat(h.self); info.Mode().Perm() != 0o755 {
		t.Errorf("mode = %v", info.Mode())
	}
}

// holoscopectl だけを置き換え、アプリには触れない
func TestSelfUpdate(t *testing.T) {
	g := newGitHub(t)
	h := g.server("a", "subaru")
	expect := func(want string) {
		t.Helper()
		if body, _ := os.ReadFile(h.self); string(body) != want || exists(h.self+".new") {
			t.Errorf("holoscopectl = %s, want %s", body, want)
		}
	}
	h.must("version")
	if h.out.String() != "0.1.0\n" {
		t.Errorf("version = %q", h.out.String())
	}
	h.must("self-update")
	if !strings.Contains(h.log.String(), "already the latest") {
		t.Errorf("log = %s", h.log.String())
	}
	g.publish("0.0.9") // 古いものには戻さない
	h.must("self-update")
	expect("ctl old")

	// 途中で失敗したら、今のものを残す
	g.publish("0.10.0")
	g.pages["/checksums.txt"] = strings.ReplaceAll(g.pages["/checksums.txt"], "holoscopectl_", "other_")
	h.fails("checksum", "self-update")
	delete(g.pages, "/checksums.txt")
	h.fails("404", "self-update")
	g.publishFile("0.10.0", "not a program")
	h.fails("does not run", "self-update")
	g.publishFile("0.10.0", "#!/bin/sh\nexit 1\n")
	h.fails("does not run", "self-update")
	g.publishFile("0.10.0", program("0.9.0"))
	h.fails(`is version "0.9.0"`, "self-update")
	expect("ctl old")

	g.publish("0.10.0")
	h.must("self-update")
	expect(program("0.10.0"))
	h.expect(both + " / 0.1.0 / 0.1.0 / a / subaru")

	// アプリを更新した後に失敗しても、アプリは新しいまま動かす
	g.publish("0.12.0")
	g.publishFile("0.12.0", "not a program")
	h.fails("the app is up to date", "upgrade")
	h.expect(both + " / 0.12.0 / 0.12.0 / a / subaru")
}

// リリースを始める前のアプリは、設定の反映や復元の時にも、最新のリリースに変わる
func TestMovesToAReleaseFromAnUnreleasedVersion(t *testing.T) {
	g := newGitHub(t)
	h := g.server("a", "subaru")
	h.must("backup")
	for _, args := range [][]string{{"deploy"}, {"restore", h.saved()[0]}} {
		write(t, h.file("images", "current"), "abc1234")
		h.must("status")
		if !regexp.MustCompile(`Version: +unknown\n`).MatchString(h.out.String()) {
			t.Errorf("status = %s", h.out.String())
		}
		h.must(args...)
		h.expect(both + " / 0.1.0 / 0.1.0 / a / subaru")
	}
	// 失敗したら、リリース前のイメージに戻す
	write(t, h.file("images", "current"), "abc1234")
	write(t, h.file("crash-once"), "")
	h.fails("Went back to the previous version and data", "deploy")
	h.expect(both + " / 0.1.0 / abc1234 / a / subaru")
}

// リリースを始める前に、サーバーでビルドしたアプリからも更新できる
func TestUpgradeFromAnUnreleasedVersion(t *testing.T) {
	g := newGitHub(t)
	h := g.server("a", "subaru")
	write(t, h.file("images", "current"), "abc1234")
	h.must("upgrade")
	h.expect(both + " / 0.1.0 / 0.1.0 / a / subaru")
	if strings.Contains(h.log.String(), "rollback") {
		t.Errorf("log = %s", h.log.String())
	}
	saved := h.saved()[0]
	h.fails("before holoscope had releases", "rollback", saved)

	// その時のバックアップは、バージョンのファイルの名前が違う
	old, dir := filepath.Join(t.TempDir(), "old.tar.gz"), t.TempDir()
	for _, args := range [][]string{{"tar", "xzf", saved, "-C", dir}, {"mv", filepath.Join(dir, versionFile), filepath.Join(dir, commitFile)}, {"tar", "czf", old, "-C", dir, "."}} {
		if out, err := exec.Command(args[0], args[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, out)
		}
	}
	h.fails("before holoscope had releases", "rollback", old)
	h.sql("UPDATE users SET name = 'okayu'")
	h.must("restore", old)
	h.expect(both + " / 0.1.0 / 0.1.0 / a / subaru")
}

func TestFailedUpgradeGoesBack(t *testing.T) {
	for _, problem := range []string{"broken", "crash"} {
		t.Run(problem, func(t *testing.T) {
			g := newGitHub(t)
			h := g.server("a", "subaru")
			want := h.state()
			g.publish("0.2.0", problem)
			h.fails("", "upgrade")
			h.expect(want)
			if body, _ := os.ReadFile(h.self); string(body) != "ctl old" {
				t.Errorf("holoscopectl = %s", body)
			}
			g.publish("0.3.0")
			h.must("upgrade")
			h.expect(both + " / 0.3.0 / 0.3.0 / a / subaru")
		})
	}
}

// 止めた後に Ctrl+C を押しても、止めたままにしない
func TestInterruptedUpgradeGoesBack(t *testing.T) {
	g := newGitHub(t)
	h := g.server("a", "subaru")
	want := h.state()
	g.publish("0.2.0")
	write(t, h.file("hang-once"), "")
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for !exists(h.file("hanging")) {
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
	}()
	if err := h.ctl.run(ctx, []string{"upgrade"}); err == nil || !strings.Contains(err.Error(), "Went back to the previous version and data") {
		t.Errorf("err = %v", err)
	}
	h.expect(want)
}

// 元に戻せない時は、直前のデータを残して、その場所を伝える
func TestKeepsTheDataWhenItCannotGoBack(t *testing.T) {
	g := newGitHub(t)
	h := g.server("a", "subaru")
	g.publish("0.2.0")
	write(t, h.file("stuck-after-start"), "")
	err := h.run("upgrade")
	if err == nil || !strings.Contains(err.Error(), h.work) {
		t.Fatalf("err = %v", err)
	}
	defer os.RemoveAll(h.work)
	if got := query(t, filepath.Join(h.work, "before.db"), "SELECT name FROM users"); got != "subaru" {
		t.Errorf("name = %s", got)
	}
}

func TestRollback(t *testing.T) {
	g := newGitHub(t)
	h := g.server("a", "subaru")
	before := h.state()
	g.publish("0.2.0")
	h.must("upgrade")
	saved := h.saved()[0]
	if !strings.Contains(h.log.String(), "holoscopectl rollback "+saved) {
		t.Errorf("log = %s", h.log.String())
	}
	h.sql("UPDATE users SET name = 'okayu'; ALTER TABLE users ADD COLUMN extra") // 新しいバージョンが、DB のスキーマを変えた
	after := h.state()

	broken := filepath.Join(g.dir, "0.1.0", "broken")
	write(t, broken, "")
	h.fails("cannot download", "rollback", saved)
	h.expect(after)
	remove(t, broken)
	write(t, h.file("crash-once"), "")
	h.fails("Went back to the previous version and data", "rollback", saved)
	h.expect(after)
	if got := h.sql("SELECT count(*) FROM pragma_table_info('users')"); got != "2" {
		t.Errorf("columns = %s", got)
	}

	h.must("rollback", saved)
	h.expect(before)
	if got := h.sql("SELECT count(*) FROM pragma_table_info('users')"); got != "1" {
		t.Errorf("columns = %s", got)
	}
	h.must("upgrade") // もう一度更新できる
	h.expect(strings.ReplaceAll(before, "0.1.0", "0.2.0"))
}

func TestMoveToAnotherServer(t *testing.T) {
	g := newGitHub(t)
	a, b := g.server("a", "subaru"), g.server("b", "okayu")
	a.must("stop", "-")
	sent := filepath.Join(t.TempDir(), "sent.tar.gz")
	write(t, sent, a.out.String())
	a.expect(" / 0.1.0 / 0.1.0 / a / subaru")
	if got := names(t, a.file("masked")); got != both || len(a.saved()) != 1 {
		t.Errorf("masked = %s, backups = %v", got, a.saved())
	}
	b.must("restore", "--settings", sent)
	b.expect(both + " / 0.1.0 / 0.1.0 / a / subaru")
	if got := b.sql("SELECT count(*) FROM viewers"); got != "2" { // 期限が近い数値も移す
		t.Errorf("moved numbers = %s", got)
	}
	// 誤って動かすと、通知が二重に届く
	g.publish("0.2.0")
	stopped := a.state()
	a.fails("start", "deploy")
	a.fails("start", "upgrade")
	a.fails("is not running", "stop")
	a.expect(stopped)
	a.must("status")
	if !strings.Contains(a.out.String(), "stopped (run") {
		t.Errorf("status = %s", a.out.String())
	}
	a.must("start")
	a.expect(both + " / 0.1.0 / 0.1.0 / a / subaru")
	a.fails("was not stopped", "start")

	// 停止したサーバーに、移行先から戻せる
	a.must("stop")
	b.sql("UPDATE users SET name = 'korone'")
	b.must("stop")
	a.must("restore", "--settings", b.saved()[len(b.saved())-1])
	a.expect(both + " / 0.1.0 / 0.1.0 / a / korone")
	a.fails("was not stopped", "start")
}

func TestFailedStopStartsAgain(t *testing.T) {
	h := newGitHub(t).server("a", "subaru")
	want := h.state()
	write(t, h.backups, "not a directory") // バックアップを保存できない
	h.fails("was started again", "stop")
	h.expect(want)
	if got := names(t, h.file("masked")); got != "" || exists(h.setting(stoppedFile)) {
		t.Errorf("masked = %s", got)
	}
}

// 止めたサーバーへの復元に失敗しても、起動しない
func TestFailedRestoreKeepsAStoppedServerStopped(t *testing.T) {
	h := newGitHub(t).server("a", "subaru")
	h.must("stop")
	want := h.state()
	write(t, h.file("crash-once"), "")
	h.fails("left stopped", "restore", h.saved()[0])
	h.expect(want)
	if got := names(t, h.file("masked")); got != both {
		t.Errorf("masked = %s", got)
	}
	h.must("start")
	h.expect(both + want)
}

// バージョンかデータがなかったサーバーでは、失敗した時に途中まで適用したものが残るので、再起動しても起動しないようにする
func TestFailedRestoreToANewServer(t *testing.T) {
	for _, has := range []string{"nothing", "data", "image"} {
		t.Run(has, func(t *testing.T) {
			g := newGitHub(t)
			a, b := g.server("a", "subaru"), g.empty()
			a.must("stop")
			switch has {
			case "image": // 前に起動できなかったサーバー
				write(t, b.file("images", "current"), "0.1.0")
			case "data":
				b.sql("CREATE TABLE users (name TEXT); INSERT INTO users VALUES ('okayu')")
				write(t, b.setting(appEnv), "ENCRYPTION_KEY=old\n")
			}
			write(t, b.file("crash-once"), "")
			b.fails("left stopped", "restore", "--settings", a.saved()[0])
			if got := names(t, b.file("active")) + "/" + names(t, b.file("masked")); got != "/"+both {
				t.Errorf("active / masked = %s", got)
			}
			if has == "data" {
				if got := b.sql("SELECT name FROM users"); got != "okayu" || len(b.saved()) != 1 {
					t.Errorf("data = %s, backups = %v", got, b.saved())
				}
			}
			b.must("restore", "--settings", a.saved()[0]) // 直してから、もう一度やり直せる
			b.expect(both + " / 0.1.0 / 0.1.0 / a / subaru")
		})
	}
}

func TestOnlyOneCommandAtATime(t *testing.T) {
	h := newGitHub(t).server("a", "subaru")
	unlock, err := h.lock()
	if err != nil {
		t.Fatal(err)
	}
	h.fails("another holoscopectl", "backup")
	h.must("status")
	unlock()
	h.must("backup")
}

func TestRejectsWrongArguments(t *testing.T) {
	c := &ctl{server: newServer(t.TempDir(), "", io.Discard), in: strings.NewReader(""), out: io.Discard}
	for _, args := range [][]string{{}, {"remove"}, {"status", "a"}, {"upgrade", "--settings"}, {"upgrade", "-"}, {"restore"},
		{"restore", "a", "b"}, {"rollback", "a", "--settings"}, {"backup", "a"}, {"backup", "-x"}} {
		if err := c.run(context.Background(), args); err == nil || err.Error() != usage {
			t.Errorf("%v: %v", args, err)
		}
	}
	if err := c.run(context.Background(), []string{"--help"}); err != nil {
		t.Error(err)
	}
}
