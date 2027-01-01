package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// このアプリが作ったカレンダーだけを操作できる権限。既存のカレンダーは見ることもできない
const calendarScope = "https://www.googleapis.com/auth/calendar.app.created"

const calendarName = "ホロライブ配信予定"

var (
	errCalendarScope = errors.New("calendar permission was not granted")
	// errDisconnected は、利用者が連携を取り消したなどで保存済みの認証が使えないことを表す
	errDisconnected = errors.New("google account is disconnected")
)

type GoogleEndpoints struct {
	Issuer, AuthURL, TokenURL, RevokeURL, JWKSURL, CalendarURL string
}

var googleEndpoints = GoogleEndpoints{
	Issuer:      "https://accounts.google.com",
	AuthURL:     "https://accounts.google.com/o/oauth2/v2/auth",
	TokenURL:    "https://oauth2.googleapis.com/token",
	RevokeURL:   "https://oauth2.googleapis.com/revoke",
	JWKSURL:     "https://www.googleapis.com/oauth2/v3/certs",
	CalendarURL: "https://www.googleapis.com/calendar/v3",
}

type Google struct {
	endpoints GoogleEndpoints
	oauth     *oauth2.Config
	verifier  *oidc.IDTokenVerifier
	client    *http.Client
}

type Identity struct {
	Sub, Email, RefreshToken string
	// AccessToken は、登録を断る時に許可を取り消すために使う
	AccessToken string
}

func NewGoogle(c *Config, e GoogleEndpoints) *Google {
	client := &http.Client{Timeout: 15 * time.Second}
	keys := oidc.NewRemoteKeySet(oidc.ClientContext(context.Background(), client), e.JWKSURL)
	return &Google{
		endpoints: e,
		oauth: &oauth2.Config{
			ClientID:     c.ClientID,
			ClientSecret: c.ClientSecret,
			RedirectURL:  c.BaseURL.String() + "/auth/callback",
			Scopes:       []string{oidc.ScopeOpenID, "email", calendarScope},
			Endpoint:     oauth2.Endpoint{AuthURL: e.AuthURL, TokenURL: e.TokenURL, AuthStyle: oauth2.AuthStyleInParams},
		},
		verifier: oidc.NewVerifier(e.Issuer, keys, &oidc.Config{ClientID: c.ClientID}),
		client:   client,
	}
}

func (g *Google) context(ctx context.Context) context.Context {
	return oidc.ClientContext(ctx, g.client)
}

// LoginURL の consent を true にすると、許可済みでも同意画面を出し、refresh token を再発行させる
func (g *Google) LoginURL(state, nonce, verifier string, consent bool) string {
	prompt := "select_account"
	if consent {
		prompt = "consent"
	}
	return g.oauth.AuthCodeURL(state, oauth2.AccessTypeOffline, oauth2.S256ChallengeOption(verifier),
		oidc.Nonce(nonce), oauth2.SetAuthURLParam("prompt", prompt))
}

func (g *Google) Exchange(ctx context.Context, code, nonce, verifier string) (*Identity, error) {
	ctx = g.context(ctx)
	token, err := g.oauth.Exchange(ctx, code, oauth2.VerifierOption(verifier))
	if err != nil {
		return nil, describeTokenError(err)
	}
	raw, _ := token.Extra("id_token").(string)
	id, err := g.verifier.Verify(ctx, raw)
	if err != nil {
		return nil, fmt.Errorf("verify id token: %w", err)
	}
	var claims struct {
		Email         string `json:"email"`
		EmailVerified bool   `json:"email_verified"`
	}
	if err := id.Claims(&claims); err != nil {
		return nil, err
	}
	if id.Nonce != nonce {
		return nil, errors.New("nonce does not match")
	}
	if !claims.EmailVerified {
		return nil, errors.New("email is not verified")
	}
	// 同意画面では、利用者がカレンダーの許可だけを外すことができる
	scope, _ := token.Extra("scope").(string)
	if !slices.Contains(strings.Fields(scope), calendarScope) {
		return nil, errCalendarScope
	}
	return &Identity{id.Subject, claims.Email, token.RefreshToken, token.AccessToken}, nil
}

// describeTokenError は、応答の本文をログに出さず、エラーの種類だけを残す
func describeTokenError(err error) error {
	var e *oauth2.RetrieveError
	if !errors.As(err, &e) {
		return err
	}
	if e.ErrorCode == "invalid_grant" {
		return errDisconnected
	}
	return fmt.Errorf("token endpoint: status %d %s", e.Response.StatusCode, e.ErrorCode)
}

func (g *Google) Revoke(ctx context.Context, token string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.endpoints.RevokeURL,
		strings.NewReader(url.Values{"token": {token}}.Encode()))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := g.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// 400 はすでに無効なトークン
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusBadRequest {
		return fmt.Errorf("revoke: status %d", resp.StatusCode)
	}
	return nil
}

func (g *Google) CreateCalendar(ctx context.Context, refreshToken string) (string, error) {
	var created struct {
		ID string `json:"id"`
	}
	body := map[string]string{
		"summary":     calendarName,
		"description": "推しの配信予定を自動で登録するカレンダーです。",
		"timeZone":    "Asia/Tokyo",
	}
	if _, err := g.calendar(ctx, refreshToken, http.MethodPost, "/calendars", body, &created); err != nil {
		return "", err
	}
	if created.ID == "" {
		return "", errors.New("calendar: response has no id")
	}
	return created.ID, nil
}

// DeleteCalendar は、すでに削除されている場合も成功とみなす
func (g *Google) DeleteCalendar(ctx context.Context, refreshToken, calendarID string) error {
	status, err := g.calendar(ctx, refreshToken, http.MethodDelete, "/calendars/"+url.PathEscape(calendarID), nil, nil)
	if status == http.StatusNotFound || status == http.StatusGone {
		return nil
	}
	return err
}

func (g *Google) calendar(ctx context.Context, refreshToken, method, path string, in, out any) (int, error) {
	token, err := g.oauth.TokenSource(g.context(ctx), &oauth2.Token{RefreshToken: refreshToken}).Token()
	if err != nil {
		return 0, describeTokenError(err)
	}
	var body io.Reader
	if in != nil {
		encoded, err := json.Marshal(in)
		if err != nil {
			return 0, err
		}
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, g.endpoints.CalendarURL+path, body)
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	token.SetAuthHeader(req)
	resp, err := g.client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		var e struct {
			Error struct {
				Errors []struct{ Reason string }
			}
		}
		json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&e)
		return resp.StatusCode, fmt.Errorf("calendar: %s status %d %v", method, resp.StatusCode, e.Error.Errors)
	}
	if out == nil {
		return resp.StatusCode, nil
	}
	return resp.StatusCode, json.NewDecoder(resp.Body).Decode(out)
}
