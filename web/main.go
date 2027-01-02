// holoscope の Web 版。Google でログインし、推しの配信予定を入れる専用カレンダーを管理する
package main

import (
	"context"
	"errors"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

func main() {
	log.SetOutput(serverLogs.Writer()) // slog の既定の出力先も、これで変わる
	command := run
	if len(os.Args) == 2 && os.Args[1] == "health" {
		command = checkHealth
	}
	if err := command(); err != nil {
		slog.Error("stopped", "error", err)
		os.Exit(1)
	}
}

// checkHealth は、同じコンテナで動いているアプリが応答するかを確かめる。コンテナの監視から `holoscope health` で呼ばれる
func checkHealth() error {
	_, port, err := net.SplitHostPort(os.Getenv("LISTEN"))
	if err != nil {
		return err
	}
	client := &http.Client{Timeout: 4 * time.Second}
	resp, err := client.Get("http://127.0.0.1:" + port + "/healthz")
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return errors.New(resp.Status)
	}
	return nil
}

func run() error {
	config, err := LoadConfig()
	if err != nil {
		return err
	}
	members, err := LoadMembers(config.MembersFile)
	if err != nil {
		return err
	}
	box, err := NewBox(config.EncryptionKey)
	if err != nil {
		return err
	}
	store, err := OpenStore(config.DatabasePath, box)
	if err != nil {
		return err
	}
	store.statsLifetime = config.StatsLifetime
	defer store.Close()

	runner := NewRunner(config, store)
	app := NewServer(config, store, NewGoogle(config, googleEndpoints), box, runner, members)
	server := &http.Server{
		Addr:              config.Listen,
		Handler:           app.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       2 * time.Minute,
		MaxHeaderBytes:    64 << 10,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	runnerDone := make(chan struct{})
	go func() {
		defer close(runnerDone)
		var wg sync.WaitGroup
		wg.Go(func() { runner.Loop(ctx) })
		wg.Go(func() { store.BackupLoop(ctx, config.BackupDir, runner.alerts) })
		wg.Wait()
	}()
	defer func() { stop(); <-runnerDone }()
	failed := make(chan error, 1)
	go func() { failed <- server.ListenAndServe() }()
	slog.Info("started", "listen", config.Listen, "url", config.BaseURL.String())

	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdown); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	slog.Info("stopped")
	return nil
}
