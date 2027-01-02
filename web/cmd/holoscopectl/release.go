package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	latestRelease = "https://api.github.com/repos/konono/holoscope/releases/latest"
	// 壊れた応答で、メモリを使い切らないようにする。今のファイルは約10MB
	maxDownload = 200 << 20
)

var errNotFound = errors.New("404 Not Found")

// selfUpdate は、このプログラムを GitHub Releases の最新のものに置き換える。アプリには触れない
func (s *server) selfUpdate(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	body, err := download(ctx, s.release)
	if errors.Is(err, errNotFound) {
		s.say("holoscopectl has no release yet, so it was not changed.")
		return nil
	}
	if err != nil {
		return fmt.Errorf("could not check the latest holoscopectl: %w", err)
	}
	var latest struct {
		Tag    string `json:"tag_name"`
		Assets []struct {
			Name string `json:"name"`
			URL  string `json:"browser_download_url"`
		} `json:"assets"`
	}
	if err := json.Unmarshal(body, &latest); err != nil {
		return fmt.Errorf("could not check the latest holoscopectl: %w", err)
	}
	next, err := parseVersion(latest.Tag)
	if err != nil {
		return err
	}
	current, err := parseVersion(s.version)
	if err != nil {
		return err
	}
	if slices.Compare(next, current) <= 0 {
		s.say("holoscopectl %s is already the latest version.", s.version)
		return nil
	}
	fetch := func(name string) ([]byte, error) {
		for _, asset := range latest.Assets {
			if asset.Name == name {
				return download(ctx, asset.URL)
			}
		}
		return nil, fmt.Errorf("holoscopectl %s has no %s", latest.Tag, name)
	}
	// 名前は .goreleaser.yml と合わせる
	name := "holoscopectl_linux_" + runtime.GOARCH + ".tar.gz"
	sums, err := fetch("checksums.txt")
	if err != nil {
		return err
	}
	archive, err := fetch(name)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(archive)
	if !slices.Contains(strings.Split(string(sums), "\n"), hex.EncodeToString(sum[:])+"  "+name) {
		return fmt.Errorf("the checksum of %s does not match; holoscopectl was not changed", name)
	}
	program, err := extract(archive, "holoscopectl")
	if err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if err := s.replaceSelf(ctx, program, strings.TrimPrefix(latest.Tag, "v")); err != nil {
		return err
	}
	s.say("Updated holoscopectl: %s -> %s", s.version, strings.TrimPrefix(latest.Tag, "v"))
	return nil
}

func download(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("%s: %w", url, errNotFound)
	}
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: %s", url, res.Status)
	}
	return readAll(res.Body)
}

func readAll(from io.Reader) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(from, maxDownload+1))
	if err == nil && len(body) > maxDownload {
		err = errors.New("the file is too large")
	}
	return body, err
}

func extract(archive []byte, name string) ([]byte, error) {
	unzipped, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, err
	}
	files := tar.NewReader(unzipped)
	for {
		header, err := files.Next()
		if err != nil {
			return nil, fmt.Errorf("could not find %s: %w", name, err)
		}
		if header.Name == name && header.Typeflag == tar.TypeReg {
			return readAll(files)
		}
	}
}

// parseVersion は、v1.2.3 か 1.2.3 を数字に分ける
func parseVersion(text string) ([]int, error) {
	var version []int
	for part := range strings.SplitSeq(strings.TrimPrefix(text, "v"), ".") {
		n, err := strconv.Atoi(part)
		if err != nil {
			return nil, fmt.Errorf("unexpected version %q", text)
		}
		version = append(version, n)
	}
	return version, nil
}

func (s *server) replaceSelf(ctx context.Context, program []byte, version string) error {
	// 実行中のファイルには書き込めないので、新しいファイルで置き換える
	next := s.self + ".new"
	defer os.Remove(next)
	// 書いている間に別のコマンドを起動すると、ファイルが開いたまま引き継がれ、次の確認で起動できないことがある
	syscall.ForkLock.RLock()
	err := errors.Join(os.WriteFile(next, program, 0o755), os.Chmod(next, 0o755))
	syscall.ForkLock.RUnlock()
	if err != nil {
		return err
	}
	// 動かないもので置き換えると、このコマンドでは直せなくなる
	got, err := s.output(ctx, next, "version")
	if err != nil {
		return fmt.Errorf("the new holoscopectl does not run, so it was not changed: %w", err)
	}
	if got != version {
		return fmt.Errorf("the new holoscopectl is version %q, not %s, so it was not changed", got, version)
	}
	return os.Rename(next, s.self)
}
