package main

import (
	"context"
	"fmt"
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
	// 応答しなくなった web_runner を止めるまでの時間
	scheduledTimeout = 30 * time.Minute
	manualTimeout    = 10 * time.Minute

	// 送れなかった「もうすぐ開始」の通知を再送する間隔。次の定期の同期では開始に間に合わない
	resendInterval = time.Minute
	resendTimeout  = 5 * time.Minute

	// 1人が手動の同期と推しの保存で始められるのは、1時間にこの回数まで
	requestLimit  = 10
	requestWindow = time.Hour
)

// Runner は、Python の web_runner を15分ごとと、依頼された時に起動する。
// 定期と手動は同時に動くが、それぞれは1つずつしか動かさない
type Runner struct {
	store  *Store
	config *Config
	alerts *Alerter
	// exec は指定した利用者を同期する。fresh なら必ず最新の情報を取得する。テストで差し替える
	exec func(ctx context.Context, ids []int64, fresh bool) error
	// resend は、送れなかった通知を再送する。テストで差し替える
	resend func(ctx context.Context) error

	mu sync.Mutex
	// 手動の同期の、待機中と実行中の利用者
	pending map[int64]bool
	running map[int64]bool
	// recent は、利用者ごとの最近の依頼の時刻
	recent map[int64][]time.Time
	wake   chan struct{}
}

func NewRunner(config *Config, store *Store) *Runner {
	r := &Runner{store: store, config: config, alerts: NewAlerter(config.AlertWebhook), pending: map[int64]bool{}, running: map[int64]bool{},
		recent: map[int64][]time.Time{},
		wake:   make(chan struct{}, 1)}
	r.exec = r.command
	r.resend = func(ctx context.Context) error { return r.start(ctx, resendTimeout, "--resend") }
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

// RequestLimited は、回数の上限までなら同期を依頼する。上限に達していれば何もせず false を返す
func (r *Runner) RequestLimited(id int64) bool {
	now := time.Now()
	r.mu.Lock()
	// すでに待機中なら、まとめて1回で済むので数えない
	if !r.pending[id] {
		recent := slices.DeleteFunc(r.recent[id], func(t time.Time) bool { return now.Sub(t) >= requestWindow })
		if len(recent) >= requestLimit {
			r.recent[id] = recent
			r.mu.Unlock()
			return false
		}
		r.recent[id] = append(recent, now)
	}
	r.mu.Unlock()
	r.Request(id)
	return true
}

// Busy は、手動の同期の待機中か実行中なら true を返す
func (r *Runner) Busy(id int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.pending[id] || r.running[id]
}

func nextSync(now time.Time) time.Time { return now.Truncate(syncInterval).Add(syncInterval) }

// Loop は ctx が終わるまで動き続ける
func (r *Runner) Loop(ctx context.Context) {
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Until(nextSync(time.Now()))):
				r.runScheduled(ctx)
			}
		}
	})
	wg.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-r.wake:
				r.runPending(ctx)
			}
		}
	})
	wg.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(resendInterval):
				r.resendNotices(ctx)
			}
		}
	})
	wg.Wait()
}

func (r *Runner) resendNotices(ctx context.Context) {
	found, err := r.store.HasUnsentNotices(ctx)
	if err == nil && found {
		err = r.resend(ctx)
	}
	if err != nil && ctx.Err() == nil {
		slog.Error("could not resend notices", "error", err)
	}
}

func (r *Runner) runPending(ctx context.Context) {
	r.mu.Lock()
	r.running, r.pending = r.pending, map[int64]bool{}
	ids := slices.Sorted(maps.Keys(r.running))
	r.mu.Unlock()
	r.run(ctx, ids, false)
	r.mu.Lock()
	r.running = map[int64]bool{}
	r.mu.Unlock()
}

func (r *Runner) runScheduled(ctx context.Context) {
	ids, err := r.store.SyncTargets(ctx, r.config.Allowed)
	if err != nil {
		slog.Error("could not list users to sync", "error", err)
	} else {
		start := time.Now()
		if err = r.run(ctx, ids, true); err == nil {
			err = r.checkErrors(ctx, len(ids), start)
		}
	}
	if ctx.Err() != nil {
		return
	}
	problem := ""
	if err != nil {
		problem = "自動の同期に続けて失敗しています。サーバーのログを確認してください。"
	}
	r.alerts.Report(ctx, "自動の同期", problem, 2)
}

// checkErrors は、半数以上の人の同期に失敗していたらエラーを返す。1人だけの問題では知らせない
func (r *Runner) checkErrors(ctx context.Context, users int, since time.Time) error {
	failed, err := r.store.CountSyncErrors(ctx, since)
	if err == nil && failed > 0 && failed*2 >= users {
		err = fmt.Errorf("could not sync %d of %d users", failed, users)
		slog.Error("too many failures", "error", err)
	}
	return err
}

func (r *Runner) run(ctx context.Context, ids []int64, fresh bool) error {
	// 自動の同期では全員分の配信と数値も記録するため、対象の人がいなくても動かす
	if len(ids) == 0 && !fresh {
		return nil
	}
	start := time.Now()
	err := r.exec(ctx, ids, fresh)
	if err != nil && ctx.Err() == nil {
		slog.Error("sync failed", "error", err)
		if err := r.store.MarkSyncFailed(ctx, ids, start); err != nil {
			slog.Error("could not save the sync failure", "error", err)
		}
	}
	if ctx.Err() == nil {
		if err := r.store.SaveRun(ctx, start, fresh, len(ids), err != nil); err != nil {
			slog.Error("could not save the sync result", "error", err)
		}
	}
	slog.Info("sync finished", "scheduled", fresh, "users", len(ids), "ms", time.Since(start).Milliseconds())
	return err
}

func (r *Runner) command(ctx context.Context, ids []int64, fresh bool) error {
	timeout := manualTimeout
	var args []string
	if fresh {
		timeout = scheduledTimeout
		args = append(args, "--fresh")
	}
	for _, id := range ids {
		args = append(args, strconv.FormatInt(id, 10))
	}
	return r.start(ctx, timeout, args...)
}

// start は web_runner を起動し、終わるまで待つ
func (r *Runner) start(ctx context.Context, timeout time.Duration, args ...string) error {
	args = append(slices.Clone(r.config.RunnerCommand[1:]), args...)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, r.config.RunnerCommand[0], args...)
	cmd.Dir = r.config.RunnerDir
	// 秘密情報は、引数ではなく環境変数で渡す
	cmd.Env = append(os.Environ(), "DATABASE_PATH="+r.config.DatabasePath)
	output := serverLogs.Writer()
	defer output.Flush()
	cmd.Stdout, cmd.Stderr = output, output
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 10 * time.Second
	return cmd.Run()
}
