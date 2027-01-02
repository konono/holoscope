package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

var (
	errWebhookURL  = errors.New("not a Discord webhook URL")
	errWebhookGone = errors.New("the webhook does not exist")

	webhookPath = regexp.MustCompile(`^/api/(?:v\d+/)?webhooks/(\d{1,20})/([\w-]{1,200})/?$`)
)

// ParseWebhookURL は Discord の Webhook だけを受け付ける。
// サーバーから任意の URL へ送信させられるのを防ぐため、URL は入力をそのまま使わず組み立て直す
func ParseWebhookURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "https" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errWebhookURL
	}
	switch u.Host {
	case "discord.com", "discordapp.com", "ptb.discord.com", "canary.discord.com":
	default:
		return "", errWebhookURL
	}
	m := webhookPath.FindStringSubmatch(u.EscapedPath())
	if m == nil {
		return "", errWebhookURL
	}
	return "https://discord.com/api/webhooks/" + m[1] + "/" + m[2], nil
}

func newDiscordClient() *http.Client {
	return &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

func sendDiscord(ctx context.Context, client *http.Client, webhook, message string) error {
	body, err := json.Marshal(map[string]any{
		"content": message, "allowed_mentions": map[string]any{"parse": []string{}}})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, webhook, bytes.NewReader(body))
	if err != nil {
		return errWebhookURL
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		// 元のエラーには秘密情報である Webhook URL が含まれる
		var e *url.Error
		if errors.As(err, &e) {
			err = e.Err
		}
		return fmt.Errorf("discord: %w", err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode/100 == 2:
		return nil
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusUnauthorized:
		return errWebhookGone
	}
	return fmt.Errorf("discord: status %d", resp.StatusCode)
}
