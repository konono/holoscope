package main

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// 問題が続いている間、もう一度知らせるまでの時間
const alertRepeat = 24 * time.Hour

// Alerter は、運営者に異常と復旧を Discord で知らせる。送り先がなければ何もしない
type Alerter struct {
	webhook string
	client  *http.Client

	mu       sync.Mutex
	problems map[string]*problem
}

type problem struct {
	count  int
	sentAt time.Time
}

func NewAlerter(webhook string) *Alerter {
	return &Alerter{webhook: webhook, client: newDiscordClient(), problems: map[string]*problem{}}
}

// Report は、name の現在の状態を伝える。text が空なら正常。
// 一時的な失敗で騒がないよう、threshold 回続いた時に初めて知らせる
func (a *Alerter) Report(ctx context.Context, name, text string, threshold int) {
	if a.webhook == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	p := a.problems[name]
	if text == "" {
		if p != nil && !p.sentAt.IsZero() && !a.send(ctx, "✅ 【復旧】"+name+"が正常に戻りました。") {
			return
		}
		delete(a.problems, name)
		return
	}
	if p == nil {
		p = &problem{}
		a.problems[name] = p
	}
	p.count++
	// 送れなかった時は sentAt を変えず、次の報告でもう一度試す
	if p.count >= threshold && time.Since(p.sentAt) >= alertRepeat && a.send(ctx, "⚠️ 【異常】"+text) {
		p.sentAt = time.Now()
	}
}

func (a *Alerter) send(ctx context.Context, text string) bool {
	err := sendDiscord(ctx, a.client, a.webhook, text)
	if err != nil {
		slog.Error("could not send an alert", "error", err)
	}
	return err == nil
}
