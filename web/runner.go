package main

import (
	"context"
	"log/slog"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"
)

const (
	syncInterval = 15 * time.Minute
	syncTimeout  = 10 * time.Minute
)

// Runner は、Python の web_runner を15分ごとと、依頼された時に1つずつ起動する
type Runner struct {
	store  *Store
	config *Config
	// exec は指定した利用者を同期する。テストで差し替える
	exec func(ctx context.Context, ids []int64) error

	mu      sync.Mutex
	pending map[int64]bool
	running map[int64]bool
	wake    chan struct{}
}

func NewRunner(config *Config, store *Store) *Runner {
	r := &Runner{store: store, config: config, pending: map[int64]bool{}, running: map[int64]bool{},
		wake: make(chan struct{}, 1)}
	r.exec = r.command
	return r
}

// Request は利用者の同期を依頼する。実行中に依頼された場合は、終わった後にもう一度同期する
func (r *Runner) Request(ids ...int64) {
	r.mu.Lock()
	for _, id := range ids {
		r.pending[id] = true
	}
	r.mu.Unlock()
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// Busy は、同期の待機中か実行中なら true を返す
func (r *Runner) Busy(id int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pending[id] || r.running[id]
}

func nextSync(now time.Time) time.Time { return now.Truncate(syncInterval).Add(syncInterval) }

// Loop は ctx が終わるまで動き続ける
func (r *Runner) Loop(ctx context.Context) {
	timer := time.NewTimer(time.Until(nextSync(time.Now())))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			timer.Reset(time.Until(nextSync(time.Now())))
			ids, err := r.store.SyncTargets(ctx, r.config.Allowed)
			if err != nil {
				slog.Error("could not list users to sync", "error", err)
			}
			r.Request(ids...)
		case <-r.wake:
			r.runPending(ctx)
		}
	}
}

func (r *Runner) runPending(ctx context.Context) {
	r.mu.Lock()
	r.running, r.pending = r.pending, map[int64]bool{}
	ids := slices.Sorted(maps.Keys(r.running))
	r.mu.Unlock()
	if len(ids) > 0 {
		start := time.Now()
		if err := r.exec(ctx, ids); err != nil && ctx.Err() == nil {
			slog.Error("sync failed", "error", err)
			if err := r.store.MarkSyncFailed(ctx, ids, start); err != nil {
				slog.Error("could not save the sync failure", "error", err)
			}
		}
		slog.Info("sync finished", "users", len(ids), "ms", time.Since(start).Milliseconds())
	}
	r.mu.Lock()
	r.running = map[int64]bool{}
	r.mu.Unlock()
}

func (r *Runner) command(ctx context.Context, ids []int64) error {
	ctx, cancel := context.WithTimeout(ctx, syncTimeout)
	defer cancel()
	args := slices.Clone(r.config.RunnerCommand[1:])
	for _, id := range ids {
		args = append(args, strconv.FormatInt(id, 10))
	}
	cmd := exec.CommandContext(ctx, r.config.RunnerCommand[0], args...)
	cmd.Dir = r.config.RunnerDir
	// 秘密情報は、引数ではなく環境変数で渡す
	cmd.Env = append(os.Environ(), "DATABASE_PATH="+r.config.DatabasePath)
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 10 * time.Second
	return cmd.Run()
}
