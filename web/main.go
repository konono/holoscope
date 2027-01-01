// hololine の Web 版。Google でログインし、推しの配信予定を入れる専用カレンダーを管理する
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"
)

func main() {
	if err := run(); err != nil {
		slog.Error("stopped", "error", err)
		os.Exit(1)
	}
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
