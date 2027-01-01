package main

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Config はすべて環境変数から読む。コンテナの実行環境を問わず同じ方法で設定できるようにする
type Config struct {
	BaseURL      *url.URL
	Listen       string
	DatabasePath string
	MembersFile  string
	// RunnerCommand は、RunnerDir で実行する web_runner の起動コマンド
	RunnerCommand []string
	RunnerDir     string
	ClientID      string
	ClientSecret  string
	EncryptionKey []byte
	// AllowedEmails が空の場合は誰も登録できない。AllowAll なら誰でも登録できる
	AllowedEmails map[string]bool
	AllowAll      bool
	BackupDir     string
	// AlertWebhook と ContactURL は任意
	AlertWebhook string
	ContactURL   string
}

func LoadConfig() (*Config, error) {
	var errs []error
	required := func(name string) string {
		value := os.Getenv(name)
		if value == "" {
			errs = append(errs, fmt.Errorf("%s is not set", name))
		}
		return value
	}
	optional := func(name, fallback string) string {
		if value := os.Getenv(name); value != "" {
			return value
		}
		return fallback
	}

	c := &Config{
		Listen:        optional("LISTEN", "127.0.0.1:8080"),
		DatabasePath:  optional("DATABASE_PATH", "data/holoscope.db"),
		MembersFile:   optional("MEMBERS_FILE", "../holoscope/members.toml"),
		RunnerCommand: strings.Fields(optional("RUNNER_COMMAND", "uv run --quiet python -m web_runner")),
		RunnerDir:     optional("RUNNER_DIR", ".."),
		ClientID:      required("GOOGLE_CLIENT_ID"),
		ClientSecret:  required("GOOGLE_CLIENT_SECRET"),
	}

	var err error
	if c.BaseURL, err = parseBaseURL(optional("BASE_URL", "http://localhost:8080")); err != nil {
		errs = append(errs, err)
	}
	if key := required("ENCRYPTION_KEY"); key != "" {
		// 値がログに出ないよう、元のエラーは含めない
		c.EncryptionKey, err = base64.StdEncoding.DecodeString(key)
		if err != nil || len(c.EncryptionKey) != 32 {
			errs = append(errs, errors.New("ENCRYPTION_KEY must be 32 bytes encoded in base64"))
		}
	}
	// web_runner は別のフォルダで動くため、絶対パスで渡す
	if c.DatabasePath, err = filepath.Abs(c.DatabasePath); err != nil {
		errs = append(errs, err)
	}
	c.BackupDir = optional("BACKUP_DIR", filepath.Join(filepath.Dir(c.DatabasePath), "backups"))
	if raw := os.Getenv("ALERT_WEBHOOK_URL"); raw != "" {
		if c.AlertWebhook, err = ParseWebhookURL(raw); err != nil {
			errs = append(errs, errors.New("ALERT_WEBHOOK_URL is not a Discord webhook URL"))
		}
	}
	c.ContactURL = os.Getenv("CONTACT_URL")
	if c.ContactURL != "" && !strings.HasPrefix(c.ContactURL, "https://") && !strings.HasPrefix(c.ContactURL, "mailto:") {
		errs = append(errs, errors.New("CONTACT_URL must start with https:// or mailto:"))
	}
	if len(c.RunnerCommand) == 0 {
		errs = append(errs, errors.New("RUNNER_COMMAND is empty"))
	}
	// 使うのは web_runner だけだが、設定漏れに起動時に気づけるよう確認する
	required("YOUTUBE_API_KEY")
	if n, err := strconv.Atoi(optional("SYNC_THREADS", "5")); err != nil || n < 1 || n > 64 {
		errs = append(errs, errors.New("SYNC_THREADS must be a number from 1 to 64"))
	}
	c.AllowedEmails, c.AllowAll = parseAllowedEmails(required("ALLOWED_EMAILS"))
	return c, errors.Join(errs...)
}

func parseBaseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimRight(raw, "/"))
	if err != nil || u.Host == "" || u.Path != "" {
		return nil, errors.New("BASE_URL must look like https://example.com")
	}
	local := u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1"
	if u.Scheme != "https" && (u.Scheme != "http" || !local) {
		return nil, errors.New("BASE_URL must use https unless it is localhost")
	}
	return u, nil
}

func parseAllowedEmails(raw string) (emails map[string]bool, all bool) {
	emails = map[string]bool{}
	for _, email := range strings.Split(raw, ",") {
		email = strings.ToLower(strings.TrimSpace(email))
		if email == "*" {
			all = true
		} else if email != "" {
			emails[email] = true
		}
	}
	return emails, all
}

func (c *Config) Allowed(email string) bool {
	return c.AllowAll || c.AllowedEmails[strings.ToLower(email)]
}

func (c *Config) Secure() bool { return c.BaseURL.Scheme == "https" }
