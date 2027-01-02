package main

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

func TestLoadConfig(t *testing.T) {
	t.Setenv("GOOGLE_CLIENT_ID", "id")
	t.Setenv("GOOGLE_CLIENT_SECRET", "secret")
	t.Setenv("ENCRYPTION_KEY", base64.StdEncoding.EncodeToString(make([]byte, 32)))
	t.Setenv("ALLOWED_EMAILS", " A@example.com , ")
	t.Setenv("BASE_URL", "")
	t.Setenv("YOUTUBE_API_KEY", "key")
	c, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	check(t, c.Allowed("a@EXAMPLE.com") && !c.Allowed("b@example.com") && !c.Allowed(""), "only invited emails are allowed")
	check(t, c.StatsLifetime < 30*24*time.Hour, "YouTube does not allow more than 30 days by default")
	check(t, !c.Secure(), "localhost may use http")

	t.Setenv("ALLOWED_EMAILS", "*")
	t.Setenv("BASE_URL", "https://example.com/")
	c, err = LoadConfig()
	check(t, err == nil && c.Allowed("anyone@example.com") && c.Secure(), "* should allow everyone")

	t.Setenv("BASE_URL", "http://example.com")
	t.Setenv("ENCRYPTION_KEY", "not-a-key-value")
	t.Setenv("ALLOWED_EMAILS", "")
	t.Setenv("ALERT_WEBHOOK_URL", "https://example.com/not-a-key-value")
	t.Setenv("YOUTUBE_STATS_DAYS", "forever")
	t.Setenv("CONTACT_URL", "javascript:alert(1)")
	_, err = LoadConfig()
	for _, want := range []string{"ALERT_WEBHOOK_URL", "CONTACT_URL", "BASE_URL", "ENCRYPTION_KEY", "ALLOWED_EMAILS", "YOUTUBE_STATS_DAYS"} {
		check(t, err != nil && strings.Contains(err.Error(), want), "missing error about "+want)
	}
	check(t, !strings.Contains(err.Error(), "not-a-key-value"), "the key must not appear in errors")
}

func TestBox(t *testing.T) {
	box, _ := NewBox(make([]byte, 32))
	sealed := box.Seal([]byte("value"), "a")
	plain, err := box.Open(sealed, "a")
	check(t, err == nil && string(plain) == "value", "should open")
	_, err = box.Open(sealed, "b")
	check(t, err != nil, "another context must fail")
	_, err = box.Open(nil, "a")
	check(t, err != nil, "a short value must fail")
}
