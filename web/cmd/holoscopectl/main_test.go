package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// サーバーの代わりに、フォルダを HOME にして本物のスクリプトを動かす。podman と systemctl だけを偽物にする
var fakes = map[string]string{
	"ssh": `#!/bin/bash
while [ "$1" != -- ]; do shift; done
host=$2 command=$3
[ -d "$SERVERS/$host" ] || exit 255
cd "$SERVERS/$host"
if [ -e cut ] && [[ $command == *"データを戻して起動しました"* ]]; then
  HOME=$PWD bash -c "$command" >/dev/null 2>&1; exit 255
fi
HOME=$PWD USER=me exec bash -c "$command"`,
	"podman": `#!/bin/bash
cd_images=$HOME/images volume=$HOME/volume
mkdir -p "$cd_images"
file() { case $1 in localhost/holoscope:*) echo "$cd_images/${1##*:}" ;; *) echo "$cd_images/id-$1" ;; esac; }
case "$1 $2" in
  "image exists") [ -e "$(file "$3")" ] ;;
  "image inspect") cat "$(file "${!#}")" 2>/dev/null ;;
  "volume exists") [ -d "$volume" ] ;;
  "build "*)
    root=${!#}
    [ ! -e "$root/broken" ] || { echo "cannot build" >&2; exit 1; }
    id=$(git -C "$root" rev-parse HEAD)
    echo "$id" | tee "$cd_images/id-$id" >"$cd_images/new"
    [ ! -e "$root/crash" ] || touch "$cd_images/crash-$id" ;;
  "tag "*) cat "$(file "$2")" >"$cd_images/tmp" && mv "$cd_images/tmp" "$(file "$3")" ;;
  "untag "*) rm "$(file "$3")" ;;
  "ps "*) echo "holoscope (Up)" ;;
  "run "*)
    while [ "$1" != --entrypoint ]; do shift; done
    [ -e "$(file "$3")" ] || { echo "no image $3" >&2; exit 125; }
    while [ "$1" != -c ]; do shift; done
    [ "$2" != "import web_runner.__main__" ] || exit 0
    mkdir -p "$volume"
    DATABASE_PATH=$volume/holoscope.db exec python3 "$@" ;;
  *) echo "podman $*" >&2; exit 99 ;;
esac`,
	"systemctl": `#!/bin/bash
shift
active=$HOME/active masked=$HOME/masked
mkdir -p "$active" "$masked"
start() {
  for unit in "$@"; do
    unit=${unit%.service}
    [ ! -e "$masked/$unit" ] || { echo "$unit is masked" >&2; exit 1; }
    [ -e "$HOME/.config/containers/systemd/$unit.container" ] || { echo "no $unit" >&2; exit 5; }
    [ "$unit" != holoscope ] || [ ! -e "$HOME/images/crash-$(cat "$HOME/images/current")" ] || exit 1
    if [ -e "$HOME/crash-once" ]; then rm "$HOME/crash-once"; exit 1; fi
    touch "$active/$unit"
  done
}
verb=$1; shift
case $verb in
  list-units) for f in "$active"/*; do [ ! -e "$f" ] || echo "$(basename "$f").service loaded active running x"; done
    echo "holoscope-data-volume.service loaded active exited x" ;;
  is-enabled) if [ -e "$masked/${1%.service}" ]; then echo masked; exit 1; fi; echo generated ;;
  start | restart)
    start "$@"
    # 起動した後に失敗し、止めることもできない
    if [ -e "$HOME/stuck" ]; then mv "$HOME/stuck" "$HOME/stuck-now"; exit 1; fi ;;
  stop) [ ! -e "$HOME/stuck-now" ] || exit 1; for unit in "$@"; do rm -f "$active/${unit%.service}"; done ;;
  mask) for unit in "$@"; do touch "$masked/${unit%.service}"; done ;;
  unmask) for unit in "$@"; do rm -f "$masked/${unit%.service}"; done ;;
  daemon-reload | reset-failed) ;;
  *) echo "systemctl $verb" >&2; exit 99 ;;
esac`,
	"loginctl":   "#!/bin/bash\necho yes",
	"journalctl": "#!/bin/bash",
}

type world struct {
	t      *testing.T
	origin string
	ctl    *ctl
	out    bytes.Buffer
}

// TestMain は、全部のテストで同じ偽物を使えるようにする。サーバーの名前はテストごとに変える
func TestMain(m *testing.M) { os.Exit(runTests(m)) }

func runTests(m *testing.M) int {
	root, err := os.MkdirTemp("", "holoscopectl")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(root)
	for name, script := range fakes {
		path := filepath.Join(root, "bin", name)
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(script), 0o755)); err != nil {
			panic(err)
		}
	}
	for key, value := range map[string]string{"PATH": filepath.Join(root, "bin") + ":" + os.Getenv("PATH"),
		"SERVERS": filepath.Join(root, "servers"), "GIT_CONFIG_GLOBAL": os.DevNull, "GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@example.com", "GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@example.com"} {
		os.Setenv(key, value)
	}
	return m.Run()
}

func newWorld(t *testing.T) *world {
	t.Helper()
	t.Parallel()
	root := t.TempDir()
	w := &world{t: t, origin: filepath.Join(root, "origin")}
	w.sh("git init -q -b main " + w.origin + " && mkdir -p " + w.origin + "/deploy_scripts && cp -R ../../../deploy_scripts/web " + w.origin + "/deploy_scripts/")
	w.commit("first")
	w.ctl = &ctl{dir: filepath.Join(root, "saved"), yes: true, in: bufio.NewReader(strings.NewReader("")), out: &w.out}
	return w
}

func (w *world) write(path, body string, mode os.FileMode) {
	w.t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) sh(script string) string {
	w.t.Helper()
	out, err := exec.Command("bash", "-euc", script).CombinedOutput()
	if err != nil {
		w.t.Fatalf("%s: %v\n%s", script, err, out)
	}
	return strings.TrimSpace(string(out))
}

// commit は、GitHub の main に新しい版を足す。files は空のファイルとして加える
func (w *world) commit(title string, files ...string) {
	w.t.Helper()
	w.sh("cd " + w.origin + " && touch x " + strings.Join(files, " ") + " && git add -A && git commit -q --allow-empty -m " + title)
}

// server は、user という利用者がいる動作中のサーバーを作る
func (w *world) server(host, user string) {
	w.t.Helper()
	home := w.home(host)
	w.sh("mkdir -p " + home + "/gitrepo && git clone -q " + w.origin + " " + home + "/gitrepo/holoscope")
	w.write(home+"/.config/holoscope/holoscope.env", "ENCRYPTION_KEY=key-"+host+"\nYOUTUBE_STATS_DAYS=29\n", 0o600)
	w.write(home+"/.config/holoscope/tunnel.env", "TUNNEL_TOKEN=token-"+host+"\n", 0o600)
	w.must("deploy", host)
	w.sql(host, `CREATE TABLE users (name TEXT); CREATE TABLE history (id); CREATE TABLE viewers (at INTEGER);
		CREATE TABLE runner_state (key TEXT); INSERT INTO runner_state VALUES ('snapshot'), ('kept');
		INSERT INTO viewers VALUES (unixepoch() - 25 * 86400), (unixepoch());
		INSERT INTO users VALUES ('`+user+`')`)
}

func (w *world) home(host string) string { return filepath.Join(os.Getenv("SERVERS"), w.name(host)) }

// name は、"a" などの短い名前を、このテストだけのサーバーの名前にする
func (w *world) name(host string) string {
	return strings.NewReplacer("/", "-", " ", "-", "=", "-").Replace(w.t.Name()) + "-" + host
}

func (w *world) saved(host, file string) string { return filepath.Join(w.ctl.dir, w.name(host), file) }

func (w *world) sql(host, query string) string {
	w.t.Helper()
	return w.query(w.home(host)+"/volume/holoscope.db", query)
}

func (w *world) query(path, query string) string {
	w.t.Helper()
	w.sh("mkdir -p " + filepath.Dir(path))
	out, err := exec.Command("python3", "-c", `import sqlite3, sys
db = sqlite3.connect(sys.argv[1]); db.execute("PRAGMA journal_mode = WAL")
rows = None
for query in sys.argv[2].split(";"): rows = db.execute(query).fetchall()
db.commit(); print(",".join(str(row[0]) for row in rows))`, path, query).CombinedOutput()
	if err != nil {
		w.t.Fatalf("%v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

func (w *world) run(args ...string) error {
	w.out.Reset()
	args = slices.Clone(args)
	for i, arg := range args {
		if len(arg) == 1 {
			args[i] = w.name(arg)
		}
	}
	return w.ctl.run(context.Background(), args)
}

func (w *world) must(args ...string) {
	w.t.Helper()
	if err := w.run(args...); err != nil {
		w.t.Fatalf("%v: %v\n%s", args, err, w.out.String())
	}
}

// state は、動いているサービス、入っている版、利用者、鍵を1行で返す
func (w *world) state(host string) string {
	w.t.Helper()
	home := w.home(host)
	return w.sh("cd "+home+" && echo $(ls active) / $(git -C gitrepo/holoscope log -1 --format=%s) "+
		"/ $(git -C gitrepo/holoscope log -1 --format=%s $(cat images/current)) / $(head -1 .config/holoscope/holoscope.env)") +
		" / " + w.sql(host, "SELECT name FROM users")
}

func (w *world) expect(host, want string) {
	w.t.Helper()
	if got := w.state(host); got != want {
		w.t.Errorf("%s:\n got %s\nwant %s", host, got, want)
	}
	if left := w.sh("find " + w.home(host) + "/volume -name '*.partial'"); left != "" {
		w.t.Errorf("left in the volume: %s", left)
	}
}

func (w *world) backups(host string) []string {
	files, _ := filepath.Glob(w.saved(host, "holoscope-*.tar.gz"))
	return files
}

func TestBackupAndRestore(t *testing.T) {
	w := newWorld(t)
	w.server("a", "subaru")
	old := w.saved("a", time.Now().UTC().Add(-8*24*time.Hour).Format(backupLayout))
	w.write(old, "old", 0o600)
	w.must("backup", "a")
	saved := w.backups("a")
	// 古い控えは知らせるだけで、消さない
	if len(saved) != 2 || saved[0] != old || !strings.Contains(w.out.String(), "7日より前の控えが 1 個") {
		t.Fatalf("backups = %v\n%s", saved, w.out.String())
	}
	saved = saved[1:]
	if info, _ := os.Stat(saved[0]); info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v", info.Mode())
	}
	opened := t.TempDir()
	w.sh("tar -C " + opened + " -xzf " + saved[0])
	// 手元に置いている間に期限が来る数値は入れない
	if got := w.query(opened+"/holoscope.db", "SELECT (SELECT count(*) FROM viewers) || (SELECT group_concat(key) FROM runner_state)"); got != "1kept" {
		t.Errorf("numbers = %s", got)
	}
	w.sql("a", "UPDATE users SET name = 'changed'")
	w.must("restore", "a", saved[0])
	w.expect("a", "holoscope holoscope-tunnel / first / first / ENCRYPTION_KEY=key-a / subaru")
}

// 新しいサーバーは、setup で設定を用意し、値を書いてから deploy で起動する
func TestSetupAndDeploy(t *testing.T) {
	w := newWorld(t)
	w.sh("mkdir -p " + w.home("a") + "/gitrepo && git clone -q " + w.origin + " " + w.home("a") + "/gitrepo/holoscope")
	if w.run("deploy", "a") == nil {
		t.Error("deployed without settings")
	}
	w.must("setup", "a")
	env := w.home("a") + "/.config/holoscope/holoscope.env"
	key := w.sh("grep ^ENCRYPTION_KEY= " + env)
	if raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(key, "ENCRYPTION_KEY=")); err != nil || len(raw) != 32 {
		t.Errorf("bad key: %v", err)
	}
	if info, _ := os.Stat(env); info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v", info.Mode())
	}
	w.must("setup", "a") // 書いた設定を上書きしない
	if w.sh("grep ^ENCRYPTION_KEY= "+env) != key {
		t.Error("replaced the settings")
	}
	active := func() string { return w.sh("echo $(ls " + w.home("a") + "/active)") }
	w.sh("touch " + w.home("a") + "/crash-once") // 設定の誤りなどで、最初は起動できない
	if w.run("deploy", "a") == nil || active() != "" {
		t.Errorf("active = %s", active())
	}
	w.must("deploy", "a")
	if got := active(); got != "holoscope" {
		t.Errorf("active = %s", got)
	}
	// トンネルは、設定を置けば動き、消せば止まる
	tunnel := w.home("a") + "/.config/holoscope/tunnel.env"
	w.write(tunnel, "TUNNEL_TOKEN=x\n", 0o600)
	w.must("deploy", "a")
	if got := active(); got != "holoscope holoscope-tunnel" {
		t.Errorf("active = %s", got)
	}
	w.sh("rm " + tunnel)
	// ビルドできなくても、公開は先に止める
	broken := w.home("a") + "/gitrepo/holoscope/broken"
	w.write(broken, "", 0o644)
	if w.run("deploy", "a") == nil || active() != "holoscope" {
		t.Errorf("active = %s", active())
	}
	if _, err := os.Stat(w.home("a") + "/.config/containers/systemd/holoscope-tunnel.container"); err == nil {
		t.Error("the tunnel would start again after a reboot")
	}
	w.sh("rm " + broken)
	w.must("deploy", "a")
	if got := w.sh("echo $(ls " + w.home("a") + "/active " + w.home("a") + "/.config/containers/systemd)"); strings.Contains(got, "tunnel") {
		t.Errorf("tunnel is left: %s", got)
	}
}

// 続けて控えを作っても、前の控えを上書きしない
func TestBackupsAreNeverReplaced(t *testing.T) {
	w := newWorld(t)
	w.server("a", "subaru")
	var paths []string
	for _, body := range []string{"1", "2", "3"} {
		w.sql("a", "UPDATE users SET name = '"+body+"'")
		path, err := w.ctl.save(w.name("a"), func(out io.Writer) error {
			return remote(context.Background(), w.name("a"), nil, out, backupScript)
		})
		if err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path)
	}
	// 作ったばかりの控えに戻しても、直前の控えがそれを置き換えない
	w.must("restore", "a", paths[1])
	if got := w.sql("a", "SELECT name FROM users"); got != "2" || len(w.backups("a")) != 4 {
		t.Errorf("name = %s, backups = %v", got, w.backups("a"))
	}
	// 同じ秒でも別の名前になる
	same := t.TempDir()
	c := &ctl{dir: same, out: io.Discard}
	body, _ := os.ReadFile(paths[0])
	for range 20 {
		if _, err := c.save("x", func(out io.Writer) error { _, err := out.Write(body); return err }); err != nil {
			t.Fatal(err)
		}
	}
	if files, _ := filepath.Glob(filepath.Join(same, "x", "*")); len(files) != 20 {
		t.Errorf("%d backups", len(files))
	}
}

func TestRestoreChecksTheBackupFirst(t *testing.T) {
	w := newWorld(t)
	w.server("a", "subaru")
	w.server("b", "okayu")
	w.must("backup", "a")
	saved := w.backups("a")[0]
	want := w.state("b")
	if w.run("restore", "b", saved) == nil { // 鍵が違う
		t.Error("restored with another key")
	}
	w.expect("b", want)
	body, _ := os.ReadFile(saved)
	body = bytes.TrimRight(body, "\x00")
	broken := filepath.Join(t.TempDir(), "broken.tar.gz")
	w.write(broken, string(body[:len(body)/2]), 0o600)
	if w.run("restore", "a", broken) == nil {
		t.Error("restored a broken backup")
	}
	w.must("restore", "b", saved, "--settings")
	w.expect("b", "holoscope holoscope-tunnel / first / first / ENCRYPTION_KEY=key-a / subaru")

	w.commit("second")
	w.must("upgrade", "a")
	w.must("backup", "a")
	files := w.backups("a")
	if w.run("restore", "b", files[len(files)-1], "--settings") == nil {
		t.Error("restored a backup of a newer version")
	}
}

func TestUpgrade(t *testing.T) {
	w := newWorld(t)
	w.server("a", "subaru")
	// 一時的に足したサービスも、止めてから動かし直す
	w.write(w.home("a")+"/.config/containers/systemd/holoscope-collect.container", "", 0o644)
	w.write(w.home("a")+"/active/holoscope-collect", "", 0o644)
	w.must("upgrade", "a")
	if !strings.Contains(w.out.String(), "最新") || len(w.backups("a")) != 0 {
		t.Errorf("out = %s", w.out.String())
	}
	w.commit("second")
	w.ctl.yes = false
	if w.run("upgrade", "a") == nil {
		t.Error("upgraded without an answer")
	}
	w.ctl.yes, w.ctl.in = false, bufio.NewReader(strings.NewReader("y\n"))
	w.must("upgrade", "a")
	w.expect("a", "holoscope holoscope-collect holoscope-tunnel / second / second / ENCRYPTION_KEY=key-a / subaru")
	if len(w.backups("a")) != 1 {
		t.Error("did not save a backup")
	}
}

func TestFailedUpgradeGoesBack(t *testing.T) {
	for _, problem := range []string{"broken", "crash"} {
		t.Run(problem, func(t *testing.T) {
			w := newWorld(t)
			w.server("a", "subaru")
			want := w.state("a")
			w.commit("second", problem)
			if w.run("upgrade", "a") == nil {
				t.Error("no error")
			}
			w.expect("a", want)
			w.sh("cd " + w.origin + " && git rm -q " + problem)
			w.commit("third")
			w.must("upgrade", "a")
			w.expect("a", "holoscope holoscope-tunnel / third / third / ENCRYPTION_KEY=key-a / subaru")
		})
	}
}

func TestRollback(t *testing.T) {
	w := newWorld(t)
	w.server("a", "subaru")
	before := w.state("a")
	w.commit("second")
	w.must("upgrade", "a")
	saved := w.backups("a")[0]
	if !strings.Contains(w.out.String(), "ctl rollback "+w.name("a")+" "+saved) {
		t.Errorf("out = %s", w.out.String())
	}
	w.sql("a", "UPDATE users SET name = 'okayu'")
	w.sql("a", "ALTER TABLE users ADD COLUMN extra") // 新しい版が、DB の形を変えた
	after := w.state("a")

	broken := w.home("a") + "/gitrepo/holoscope/broken"
	w.write(broken, "", 0o644)
	if w.run("rollback", "a", saved) == nil {
		t.Error("no error")
	}
	w.expect("a", after)
	w.sh("rm " + broken)

	w.must("rollback", "a", saved)
	w.expect("a", before)
	if got := w.sql("a", "SELECT count(*) FROM pragma_table_info('users')"); got != "1" {
		t.Errorf("columns = %s", got)
	}
	w.must("upgrade", "a") // もう一度更新できる
	w.expect("a", strings.ReplaceAll(before, "first", "second"))
}

func TestMove(t *testing.T) {
	w := newWorld(t)
	w.server("a", "subaru")
	w.server("b", "okayu")
	w.must("move", "a", "b")
	w.expect("b", "holoscope holoscope-tunnel / first / first / ENCRYPTION_KEY=key-a / subaru")
	w.expect("a", "/ first / first / ENCRYPTION_KEY=key-a / subaru")
	if got := w.sh("ls " + w.home("a") + "/masked"); got != "holoscope\nholoscope-tunnel" {
		t.Errorf("masked = %s", got)
	}
	if got := w.sql("b", "SELECT count(*) FROM viewers"); got != "2" {
		t.Errorf("moved numbers = %s", got)
	}
	if len(w.backups("a")) != 1 {
		t.Errorf("backups = %v", w.backups("a"))
	}
	w.sql("b", "UPDATE users SET name = 'korone'")
	w.must("move", "b", "a") // 戻ってこられる
	w.expect("a", "holoscope holoscope-tunnel / first / first / ENCRYPTION_KEY=key-a / korone")
	w.expect("b", "/ first / first / ENCRYPTION_KEY=key-a / korone")
	stopped := w.state("b")
	w.commit("second")
	if w.run("deploy", "b") == nil || w.run("upgrade", "b") == nil {
		t.Error("started a server which was moved")
	}
	w.expect("b", stopped)
	if w.run("start", "a") == nil {
		t.Error("started a server which is already in use")
	}
}

func TestFailedMoveKeepsOneServerRunning(t *testing.T) {
	w := newWorld(t)
	w.server("a", "subaru")
	w.commit("second")
	w.server("c", "subaru") // a より新しいので、a には移せない
	wantA := w.state("a")
	if w.run("move", "c", "a") == nil {
		t.Error("moved to an older version")
	}
	w.expect("a", wantA)
	if got := w.sh("ls " + w.home("c") + "/masked"); got != "" {
		t.Errorf("masked = %s", got)
	}
	// 途中で接続が切れたら、両方を動かさない
	w.server("b", "okayu")
	w.write(w.home("b")+"/cut", "", 0o644)
	if w.run("move", "a", "b") == nil {
		t.Error("no error")
	}
	w.expect("a", "/ first / first / ENCRYPTION_KEY=key-a / subaru")
	w.expect("b", "holoscope holoscope-tunnel / second / second / ENCRYPTION_KEY=key-a / subaru")
	w.must("start", "a")
	w.expect("a", wantA)
}

// 移した先が元のデータで動いているかもしれない時は、引っ越し元を動かし直さない
func TestMoveNeverRunsBothServers(t *testing.T) {
	for name, inject := range map[string]string{
		"stop fails":    "touch stuck",
		"cleanup fails": "mkdir -p .config/holoscope/moved/x",
	} {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			w.server("a", "subaru")
			w.server("b", "okayu")
			w.sh("cd " + w.home("b") + " && " + inject)
			err := w.run("move", "a", "b")
			if err == nil || !strings.Contains(err.Error(), "止めたまま") {
				t.Errorf("err = %v", err)
			}
			w.expect("a", "/ first / first / ENCRYPTION_KEY=key-a / subaru")
			w.expect("b", "holoscope holoscope-tunnel / first / first / ENCRYPTION_KEY=key-a / subaru")
			w.must("start", "a") // 確かめた後に、自分で動かし直せる
		})
	}
}

// 前の版がないサーバーでは、元に戻したとは言えないので、引っ越し元を動かし直さない。DB だけがあれば元に戻す
func TestFailedMoveToServerWithoutApp(t *testing.T) {
	for _, data := range []string{"", "okayu", "image only"} {
		t.Run("data="+data, func(t *testing.T) {
			w := newWorld(t)
			w.server("a", "subaru")
			w.sh("mkdir -p " + w.home("b") + "/gitrepo && git clone -q " + w.origin + " " + w.home("b") + "/gitrepo/holoscope && touch " + w.home("b") + "/crash-once")
			if data == "image only" { // 前に起動できなかったサーバー。版はあるが、データがない
				w.sh("mkdir -p " + w.home("b") + "/images " + w.home("b") + "/volume && echo old | tee " + w.home("b") + "/images/id-old > " + w.home("b") + "/images/current")
				data = ""
			}
			if data != "" {
				w.sql("b", "CREATE TABLE users (name TEXT); INSERT INTO users VALUES ('"+data+"')")
				w.write(w.home("b")+"/.config/holoscope/holoscope.env", "ENCRYPTION_KEY=old\n", 0o600)
			}
			err := w.run("move", "a", "b")
			if err == nil || !strings.Contains(err.Error(), "止めたまま") {
				t.Errorf("err = %v", err)
			}
			w.expect("a", "/ first / first / ENCRYPTION_KEY=key-a / subaru")
			if got := w.sh("ls " + w.home("b") + "/active"); got != "" {
				t.Errorf("running: %s", got)
			}
			if data != "" {
				if got := w.sql("b", "SELECT name FROM users"); got != data || len(w.backups("b")) != 1 {
					t.Errorf("data = %s, backups = %v", got, w.backups("b"))
				}
			}
			if got := w.sh("ls " + w.home("b") + "/masked"); got != "holoscope\nholoscope-tunnel" {
				t.Errorf("masked = %s", got)
			}
			w.must("start", "a") // 直してから、もう一度やり直せる
			w.must("move", "a", "b")
			w.expect("b", "holoscope holoscope-tunnel / first / first / ENCRYPTION_KEY=key-a / subaru")
		})
	}
}

// 移した先が元に戻ったと確かめられたら、引っ越し元を動かし直す
func TestMoveGoesBackWhenTheTargetRecovers(t *testing.T) {
	w := newWorld(t)
	w.server("a", "subaru")
	w.server("b", "okayu")
	wantA, wantB := w.state("a"), w.state("b")
	w.sh("cd " + w.home("b") + " && touch crash-once")
	if w.run("move", "a", "b") == nil {
		t.Error("no error")
	}
	w.expect("a", wantA)
	w.expect("b", wantB)
}

func TestRejectsWrongArguments(t *testing.T) {
	c := &ctl{dir: t.TempDir(), in: bufio.NewReader(strings.NewReader("")), out: io.Discard}
	for _, args := range [][]string{{}, {"status"}, {"remove", "a"}, {"status", "-oProxyCommand=x"}, {"status", "a b"},
		{"upgrade", "a", "--settings"}, {"move", "a", "a"}, {"backup", "../a"}} {
		if c.run(context.Background(), args) == nil {
			t.Errorf("%v was accepted", args)
		}
	}
}
