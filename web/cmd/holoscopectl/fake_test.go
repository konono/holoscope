package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// helper は、偽のコマンドと DB の処理を動かす、このテストのプログラム
var helper string

// 本物の代わりに使うコマンド。helper を、この名前で呼び出す。状態は HOME のフォルダに置く
var fakes = map[string]func(home string, args []string) error{
	"podman": fakePodman, "systemctl": fakeSystemctl,
	"loginctl":   func(string, []string) error { fmt.Println("yes"); return nil },
	"journalctl": func(string, []string) error { fmt.Println("the last log line"); return nil },
}

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == databaseCommand {
		exit(databaseMain(os.Args[2:], os.Stdout))
	}
	if fake, ok := fakes[filepath.Base(os.Args[0])]; ok {
		exit(fake(os.Getenv("HOME"), os.Args[1:]))
	}
	os.Exit(runTests(m))
}

func exit(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func runTests(m *testing.M) int {
	bin, err := os.MkdirTemp("", "holoscopectl")
	if err != nil {
		panic(err)
	}
	defer os.RemoveAll(bin)
	// -race を付けたものは起動が遅いので、付けずにビルドする
	helper = filepath.Join(bin, "helper")
	if out, err := exec.Command("go", "test", "-c", "-o", helper, ".").CombinedOutput(); err != nil {
		panic(string(out))
	}
	for name := range fakes {
		if err := os.Symlink(helper, filepath.Join(bin, name)); err != nil {
			panic(err)
		}
	}
	for key, value := range map[string]string{"PATH": bin + ":" + os.Getenv("PATH"), "GIT_CONFIG_GLOBAL": os.DevNull, "GIT_CONFIG_NOSYSTEM": "1",
		"GIT_AUTHOR_NAME": "t", "GIT_AUTHOR_EMAIL": "t@example.com", "GIT_COMMITTER_NAME": "t", "GIT_COMMITTER_EMAIL": "t@example.com"} {
		os.Setenv(key, value)
	}
	return m.Run()
}

// fakePodman は、イメージの代わりに、そのバージョンを images/<名前> に書く。公開されたイメージは registry/<バージョン> にある
func fakePodman(home string, args []string) error {
	images, data := filepath.Join(home, "images"), filepath.Join(home, "volume")
	if err := os.MkdirAll(images, 0o755); err != nil {
		return err
	}
	file := func(ref string) string {
		return filepath.Join(images, strings.ReplaceAll(strings.TrimPrefix(ref, image+":"), "/", "_"))
	}
	find := func(ref string) (string, error) {
		if !strings.Contains(ref, ":") {
			return ref, nil
		}
		id, err := os.ReadFile(file(ref))
		return string(id), err
	}
	last := args[len(args)-1]
	switch args[0] {
	case "image":
		id, err := find(last)
		if strings.Contains(strings.Join(args, " "), ".Labels") && !exists(filepath.Join(home, "registry", id)) {
			id = "" // サーバーでビルドした古いイメージには、バージョンも起動の設定も入っていない
		}
		fmt.Println(id)
		return err
	case "volume":
		if !exists(data) {
			return nil
		}
		if args[1] == "ls" {
			fmt.Println(volume)
		} else {
			fmt.Println(data)
		}
		return nil
	case "unshare":
		cmd := exec.Command(args[1], args[2:]...)
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		return cmd.Run()
	case "pull":
		version := strings.TrimPrefix(last, published+":")
		if from := filepath.Join(home, "registry", version); !exists(from) || exists(filepath.Join(from, "broken")) {
			return errors.New("cannot download")
		}
		return os.WriteFile(file(last), []byte(version), 0o644)
	case "create":
		id, err := find(last)
		fmt.Println(id)
		return err
	case "cp":
		version, _, _ := strings.Cut(args[1], ":")
		return os.CopyFS(last, os.DirFS(filepath.Join(home, "registry", version, "deploy")))
	case "rm":
		return nil
	case "run":
		if i := slices.IndexFunc(args, func(arg string) bool { return strings.HasPrefix(arg, image) }); i < 0 {
			return errors.New("no image")
		} else if _, err := find(args[i]); err != nil {
			return err
		}
		if slices.Contains(args, "import web_runner.__main__") && exists(filepath.Join(home, "bad-image")) {
			return errors.New("cannot import")
		}
		if slices.Contains(args, volume+":/data") {
			return os.MkdirAll(data, 0o755)
		}
		return nil
	case "tag":
		id, err := find(args[1])
		if err != nil {
			return err
		}
		return os.WriteFile(file(last), []byte(id), 0o644)
	case "untag":
		return os.Remove(file(last))
	case "ps":
		files, err := os.ReadDir(filepath.Join(home, "active"))
		for _, f := range files {
			used := image + ":current"
			if f.Name() == tunnelService {
				used = "docker.io/cloudflare/cloudflared@sha256:" + strings.Repeat("0123456789abcdef", 4)
			}
			fmt.Printf("%s|Up|%s\n", strings.TrimSuffix(f.Name(), ".service"), used)
		}
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	return fmt.Errorf("podman %v", args)
}

func fakeSystemctl(home string, args []string) error {
	active, masked := filepath.Join(home, "active"), filepath.Join(home, "masked")
	if err := errors.Join(os.MkdirAll(active, 0o755), os.MkdirAll(masked, 0o755)); err != nil {
		return err
	}
	verb, units := args[1], args[2:]
	switch verb {
	case "list-units":
		files, err := os.ReadDir(active)
		for _, f := range files {
			fmt.Println(f.Name(), "loaded active running x")
		}
		fmt.Println("holoscope-data-volume.service loaded active exited x")
		return err
	case "is-enabled":
		if exists(filepath.Join(masked, units[0])) {
			fmt.Println("masked")
			return errors.New("")
		}
		fmt.Println("generated")
		return nil
	case "daemon-reload", "reset-failed":
		return nil
	}
	if verb == "stop" && exists(filepath.Join(home, "stuck")) {
		return errors.New("cannot stop")
	}
	for _, unit := range units {
		var err error
		switch verb {
		case "start":
			err = fakeStart(home, unit)
		case "stop":
			err = os.RemoveAll(filepath.Join(active, unit))
		case "mask":
			err = os.WriteFile(filepath.Join(masked, unit), nil, 0o644)
		case "unmask":
			err = os.RemoveAll(filepath.Join(masked, unit))
		default:
			err = fmt.Errorf("systemctl %v", args)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func fakeStart(home, unit string) error {
	if exists(filepath.Join(home, "masked", unit)) {
		return errors.New(unit + " is masked")
	}
	if !exists(filepath.Join(home, ".config", "containers", "systemd", strings.TrimSuffix(unit, ".service")+".container")) {
		return errors.New("no " + unit)
	}
	version, err := os.ReadFile(filepath.Join(home, "images", "current"))
	if err != nil {
		return err
	}
	if unit == appService {
		if exists(filepath.Join(home, "registry", string(version), "crash")) || os.Remove(filepath.Join(home, "crash-once")) == nil {
			return errors.New("crashed")
		}
		if os.Rename(filepath.Join(home, "hang-once"), filepath.Join(home, "hanging")) == nil {
			time.Sleep(time.Minute)
		}
	}
	if err := os.WriteFile(filepath.Join(home, "active", unit), nil, 0o644); err != nil {
		return err
	}
	// 起動した後に失敗し、止めることもできない
	if os.Rename(filepath.Join(home, "stuck-after-start"), filepath.Join(home, "stuck")) == nil {
		return errors.New("failed after the start")
	}
	return nil
}
