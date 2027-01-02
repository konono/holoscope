package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/labstack/echo/v5"
	"golang.org/x/oauth2"
)

const (
	sessionCookie = "holoscope_session"
	loginCookie   = "holoscope_login"
	loginLifetime = 10 * time.Minute
)

//go:embed templates/*.html
var templateFiles embed.FS

//go:embed static
var staticFiles embed.FS

type renderer struct{ templates *template.Template }

func (r renderer) Render(_ *echo.Context, w io.Writer, name string, data any) error {
	return r.templates.ExecuteTemplate(w, name, data)
}

type Server struct {
	config *Config
	store  *Store
	google *Google
	box    *Box

	runner   *Runner
	members  []Member
	names    map[string]string // 推しに選べないものも含む、全チャンネルの名前
	groups   []Group
	discord  *http.Client
	testLock sync.Mutex
	lastTest map[int64]time.Time
}

func NewServer(config *Config, store *Store, google *Google, box *Box, runner *Runner, members []Member) *Server {
	names := map[string]string{}
	for _, m := range members {
		names[m.ChannelID] = m.Name
	}
	groups, members := arrange(members)
	return &Server{names: names, config: config, store: store, google: google, box: box, runner: runner, members: members, groups: groups,
		discord: newDiscordClient(), lastTest: map[int64]time.Time{}}
}

// pendingLogin は、Google へ移動してから戻るまでの間だけ、暗号化した Cookie に入れて持つ
type pendingLogin struct {
	State, Nonce, Verifier string
	Consent                bool
	Expires                int64
}

type page struct {
	Title   string
	User    *User
	Message string
	// Reconnect が true なら、Google への再接続を案内する
	Reconnect bool
	// Refresh が0でなければ、その秒数でページを読み込み直す
	Refresh int
}

func (s *Server) Handler() http.Handler {
	e := echo.New()
	e.Renderer = renderer{template.Must(template.New("").Funcs(template.FuncMap{"announcement": s.announcement, "tagURL": tagURL, "now": time.Now, "comma": comma}).
		ParseFS(templateFiles, "templates/*.html"))}
	e.HTTPErrorHandler = s.handleError

	csrf := http.NewCrossOriginProtection()
	if err := csrf.AddTrustedOrigin(s.config.BaseURL.String()); err != nil {
		panic(err) // BASE_URL は LoadConfig で検証済み
	}
	csrf.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "cross-origin request denied", http.StatusForbidden)
	}))
	e.Use(logRequests, s.forceHTTPS, securityHeaders, limitBody, echo.WrapMiddleware(csrf.Handler))

	e.StaticFS("/", echo.MustSubFS(staticFiles, "static"))
	e.GET("/", s.home)
	e.GET("/healthz", s.health)
	colors := memberColors(s.members)
	e.GET("/members.css", func(c *echo.Context) error { return c.Blob(http.StatusOK, "text/css; charset=utf-8", []byte(colors)) })
	e.GET("/help", s.help)
	e.GET("/terms", s.terms)
	e.GET("/policy", s.policy)
	e.GET("/login", s.login)
	e.GET("/auth/callback", s.callback)
	e.POST("/logout", s.logout)

	member := e.Group("", s.requireUser)
	member.POST("/calendar", s.createCalendar)
	member.POST("/sync", s.syncNow)
	member.GET("/live", s.live)
	member.GET("/stats", s.summary)
	member.GET("/stats/all", s.compare)
	member.GET("/stats/details", s.breakdown)
	member.GET("/oshi", s.favorites)
	member.POST("/oshi", s.saveFavorites)
	member.GET("/notifications", s.notifications)
	member.POST("/notifications", s.addDestination)
	member.POST("/notifications/:id", s.saveDestination)
	member.POST("/notifications/:id/remove", s.removeDestination)
	member.POST("/notifications/:id/test", s.testDestination)
	member.GET("/account/delete", s.confirmDelete)
	member.POST("/account/delete", s.deleteAccount)

	admin := e.Group("/admin", s.requireUser, s.requireAdmin)
	admin.GET("", s.adminHome)
	admin.POST("/announcement", s.adminAnnounce)
	admin.POST("/backup", s.adminBackup)
	admin.POST("/alert", s.adminTestAlert)
	admin.GET("/users", s.adminUsers)
	admin.GET("/users/:id", s.adminUser)
	admin.POST("/users/:id/sync", s.adminSync)
	admin.POST("/users/:id/block", s.adminBlock)
	admin.POST("/users/:id/unblock", s.adminUnblock)
	admin.POST("/users/:id/delete", s.adminDelete)
	admin.GET("/invites", s.adminInvites)
	admin.GET("/logs", s.adminLogs)
	admin.POST("/invites", s.adminInvite)
	admin.POST("/invites/remove", s.adminUninvite)
	return e
}

// announcement は、全ページの上に出すお知らせを返す。読めなくても、ページは表示する
func (s *Server) announcement() string {
	text, err := s.store.Announcement(context.Background())
	if err != nil {
		slog.Error("could not read the announcement", "error", err)
	}
	return text
}

// allowed は、設定か画面で招待された人なら true を返す
func (s *Server) allowed(ctx context.Context, email string) (bool, error) {
	if s.config.Allowed(email) {
		return true, nil
	}
	return s.store.Invited(ctx, email)
}

func (s *Server) health(c *echo.Context) error {
	if err := s.store.Ping(c.Request().Context()); err != nil {
		return err
	}
	return c.String(http.StatusOK, "ok")
}

func (s *Server) home(c *echo.Context) error {
	u, err := s.currentUser(c)
	if err != nil {
		return err
	}
	if u == nil {
		return c.Render(http.StatusOK, "welcome.html", struct {
			page
			OpenToAll bool
		}{page{Title: "推しの配信予定をカレンダーに"}, s.config.AllowAll})
	}
	return s.renderHome(c, http.StatusOK, page{User: u})
}

// help は、ログインしていなくても読める使い方のページ
func (s *Server) help(c *echo.Context) error {
	u, err := s.currentUser(c)
	if err != nil {
		return err
	}
	return c.Render(http.StatusOK, "help.html", page{Title: "使い方", User: u})
}

func (s *Server) renderHome(c *echo.Context, status int, p page) error {
	v, err := s.store.Settings(c.Request().Context(), p.User.ID)
	if err != nil {
		return err
	}
	state, err := s.store.SyncState(c.Request().Context(), p.User.ID)
	if err != nil {
		return err
	}
	if state.Busy = s.runner.Busy(p.User.ID); state.Busy && status == http.StatusOK {
		p.Refresh = 3
	}
	p.Reconnect = p.Reconnect || state.Status == syncDisconnected && !state.Busy
	p.Title = "ホーム"
	if p.Message == "" {
		p.Message = noticeErrors[c.QueryParam("done")]
	}
	saved, err := readCatalog(c.Request().Context(), s.store.db)
	if err != nil {
		return err
	}
	viewers := map[string]int{}
	for _, stream := range saved.Streams {
		viewers[stream.ID] = stream.Viewers
	}
	// 保存してあるのはチャンネル ID だけなので、名前や推しマークを補う
	for _, streams := range [][]Stream{state.Coming, state.Past} {
		for i := range streams {
			stream := &streams[i]
			stream.Host = s.member(stream.Host.ChannelID)
			if stream.Live {
				stream.Viewers = viewers[stream.VideoID]
			}
			for j, m := range stream.Members {
				stream.Members[j] = s.member(m.ChannelID)
			}
		}
	}
	return c.Render(status, "home.html", settingsPage{page: p, Settings: v, Oshi: oshi(s.groups, v.Favorites),
		Memorials: memorials(v.pick(s.members), time.Now()),
		Notice:    notices[c.QueryParam("done")], Sync: state})
}

// member は、推しに選べないチャンネルなら名前だけを補う。一覧から外れたメンバーを、前に選んだままの人もいる
func (s *Server) member(channelID string) Member {
	for _, m := range s.members {
		if m.ChannelID == channelID {
			return m
		}
	}
	return Member{ChannelID: channelID, Name: s.names[channelID]}
}

func (s *Server) login(c *echo.Context) error {
	return s.redirectToGoogle(c, c.QueryParam("consent") == "1")
}

func (s *Server) redirectToGoogle(c *echo.Context, consent bool) error {
	login := pendingLogin{rand.Text(), rand.Text(), oauth2.GenerateVerifier(), consent,
		time.Now().Add(loginLifetime).Unix()}
	encoded, err := json.Marshal(login)
	if err != nil {
		return err
	}
	s.setCookie(c, loginCookie, base64.RawURLEncoding.EncodeToString(s.box.Seal(encoded, loginCookie)), loginLifetime)
	return c.Redirect(http.StatusSeeOther, s.google.LoginURL(login.State, login.Nonce, login.Verifier, consent))
}

func (s *Server) readLogin(c *echo.Context) (*pendingLogin, error) {
	cookie, err := c.Cookie(loginCookie)
	if err != nil {
		return nil, err
	}
	sealed, err := base64.RawURLEncoding.DecodeString(cookie.Value)
	if err != nil {
		return nil, err
	}
	encoded, err := s.box.Open(sealed, loginCookie)
	if err != nil {
		return nil, err
	}
	login := &pendingLogin{}
	if err := json.Unmarshal(encoded, login); err != nil {
		return nil, err
	}
	if time.Now().Unix() >= login.Expires {
		return nil, errors.New("login expired")
	}
	return login, nil
}

func (s *Server) callback(c *echo.Context) error {
	ctx := c.Request().Context()
	login, err := s.readLogin(c)
	s.setCookie(c, loginCookie, "", -time.Second)
	if err != nil || subtle.ConstantTimeCompare([]byte(c.QueryParam("state")), []byte(login.State)) != 1 {
		return s.message(c, http.StatusBadRequest, "ログインの途中で時間が空いたため、続けられませんでした。もう一度お試しください。")
	}
	if c.QueryParam("error") != "" {
		return s.message(c, http.StatusOK, "ログインをキャンセルしました。")
	}

	id, err := s.google.Exchange(ctx, c.QueryParam("code"), login.Nonce, login.Verifier)
	if errors.Is(err, errCalendarScope) {
		return s.message(c, http.StatusForbidden,
			"カレンダーの利用が許可されていません。もう一度ログインし、カレンダーの項目にチェックを入れてください。")
	}
	if err != nil {
		slog.Warn("login failed", "error", err)
		return s.message(c, http.StatusBadGateway, "Googleでのログインに失敗しました。もう一度お試しください。")
	}
	if blocked, err := s.store.Blocked(ctx, id.Sub); err != nil {
		return err
	} else if blocked {
		return s.message(c, http.StatusForbidden, "このアカウントの利用は停止されています。退会や再開を希望する場合は、プライバシーポリシーにある問い合わせ先に連絡してください。")
	}
	if allowed, err := s.allowed(ctx, id.Email); err != nil {
		return err
	} else if !allowed {
		// 使わない許可を Google 側に残さない
		if err := s.google.Revoke(ctx, id.AccessToken); err != nil {
			slog.Warn("could not revoke an uninvited login", "error", err)
		}
		return s.message(c, http.StatusForbidden, "このアカウントはまだ招待されていません。")
	}

	u, err := s.store.SaveLogin(ctx, id.Sub, id.Email, id.RefreshToken)
	if errors.Is(err, sql.ErrNoRows) {
		// 過去に許可済みだと refresh token は返らない。同意画面を出して再発行させる
		if login.Consent {
			return s.message(c, http.StatusBadGateway, "Googleから必要な情報を受け取れませんでした。もう一度お試しください。")
		}
		return s.redirectToGoogle(c, true)
	}
	if err != nil {
		return err
	}
	token := rand.Text()
	if err := s.store.CreateSession(ctx, token, u.ID); err != nil {
		return err
	}
	s.setCookie(c, sessionCookie, token, sessionLifetime)
	if err := s.ensureCalendar(ctx, u); err != nil {
		// ログインは成立しているため、ホームに出るボタンからやり直せる
		slog.Error("could not create a calendar", "user", u.ID, "error", err)
	}
	if state, err := s.store.SyncState(ctx, u.ID); err == nil && state.Status == syncDisconnected {
		s.runner.Request(u.ID)
	}
	return c.Redirect(http.StatusSeeOther, "/")
}

// ensureCalendar は、カレンダーがなければ作る。アプリが複数動いていても、1人に1つだけにする
func (s *Server) ensureCalendar(ctx context.Context, u *User) error {
	claim := rand.Text()
	for deadline := time.Now().Add(calendarWait); ; {
		calendarID, err := s.store.CalendarID(ctx, u.ID)
		if err != nil || calendarID != "" {
			return err
		}
		claimed, err := s.store.ClaimCalendar(ctx, u.ID, claim)
		if err != nil {
			return err
		}
		if claimed {
			break
		}
		// 別のリクエストが作り終えるのを待つ
		if time.Now().After(deadline) {
			return errors.New("another request is still creating the calendar")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	// 途中で接続が切れても、作ったカレンダーの ID は必ず保存する
	ctx = context.WithoutCancel(ctx)
	defer s.store.ReleaseCalendar(ctx, u.ID, claim)
	refreshToken, err := s.store.RefreshToken(ctx, u)
	if err != nil {
		return err
	}
	id, err := s.google.CreateCalendar(ctx, refreshToken)
	if err != nil {
		return err
	}
	if err := s.store.SetCalendarID(ctx, u.ID, claim, id); err != nil {
		// 使われないカレンダーを利用者に残さない
		return errors.Join(err, s.google.DeleteCalendar(ctx, refreshToken, id))
	}
	return nil
}

func (s *Server) createCalendar(c *echo.Context) error {
	u := c.Get("user").(*User)
	err := s.ensureCalendar(c.Request().Context(), u)
	if errors.Is(err, errDisconnected) {
		return s.renderHome(c, http.StatusConflict, page{User: u, Reconnect: true})
	}
	if err != nil {
		slog.Error("could not create a calendar", "user", u.ID, "error", err)
		return s.renderHome(c, http.StatusBadGateway, page{User: u,
			Message: "カレンダーを作成できませんでした。時間をおいてもう一度お試しください。Googleカレンダーに空の「ホロライブ配信予定」ができていたら、削除してください。"})
	}
	s.runner.Request(u.ID)
	return c.Redirect(http.StatusSeeOther, "/")
}

func (s *Server) confirmDelete(c *echo.Context) error {
	return c.Render(http.StatusOK, "delete.html", page{Title: "退会", User: c.Get("user").(*User)})
}

// removeUser は、Google との連携を解除して利用者を削除する。
// 連携がすでに切れていてカレンダーを削除できなかった場合は、left が true になる
func (s *Server) removeUser(ctx context.Context, u *User, deleteCalendar bool) (left bool, err error) {
	refreshToken, err := s.store.RefreshToken(ctx, u)
	if err != nil {
		return false, err
	}
	if deleteCalendar && u.CalendarID != "" {
		err := s.google.DeleteCalendar(ctx, refreshToken, u.CalendarID)
		if left = errors.Is(err, errDisconnected); err != nil && !left {
			return false, err
		}
	}
	if err := s.google.Revoke(ctx, refreshToken); err != nil {
		return false, err
	}
	return left, s.store.DeleteUser(context.WithoutCancel(ctx), u.ID)
}

func (s *Server) deleteAccount(c *echo.Context) error {
	u := c.Get("user").(*User)
	left, err := s.removeUser(c.Request().Context(), u, c.FormValue("calendar") == "delete")
	if err != nil {
		slog.Error("could not delete an account", "user", u.ID, "error", err)
		return c.Render(http.StatusBadGateway, "delete.html", page{Title: "退会", User: u,
			Message: "Googleに接続できず、退会を完了できませんでした。時間をおいてもう一度お試しください。"})
	}
	message := "退会しました。保存していた情報を削除し、Googleとの連携を解除しました。"
	if left {
		message = "退会しました。Googleとの連携がすでに切れていたため、カレンダーは削除できませんでした。Googleカレンダーから削除してください。"
	}
	s.setCookie(c, sessionCookie, "", -time.Second)
	return s.message(c, http.StatusOK, message)
}

func (s *Server) logout(c *echo.Context) error {
	if cookie, err := c.Cookie(sessionCookie); err == nil {
		if err := s.store.DeleteSession(c.Request().Context(), cookie.Value); err != nil {
			return err
		}
	}
	s.setCookie(c, sessionCookie, "", -time.Second)
	return c.Redirect(http.StatusSeeOther, "/")
}

// currentUser は、ログインしていないか、招待が取り消されていれば nil を返す
func (s *Server) currentUser(c *echo.Context) (*User, error) {
	cookie, err := c.Cookie(sessionCookie)
	if err != nil {
		return nil, nil
	}
	u, err := s.store.SessionUser(c.Request().Context(), cookie.Value)
	if err != nil || u == nil {
		return nil, err
	}
	if allowed, err := s.allowed(c.Request().Context(), u.Email); err != nil || !allowed {
		return nil, err
	}
	u.Admin = s.config.AdminEmails[strings.ToLower(u.Email)]
	return u, nil
}

func (s *Server) requireUser(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		u, err := s.currentUser(c)
		if err != nil {
			return err
		}
		if u == nil {
			return c.Redirect(http.StatusSeeOther, "/")
		}
		c.Set("user", u)
		return next(c)
	}
}

func (s *Server) setCookie(c *echo.Context, name, value string, lifetime time.Duration) {
	c.SetCookie(&http.Cookie{
		Name: name, Value: value, Path: "/", MaxAge: int(lifetime.Seconds()),
		HttpOnly: true, Secure: s.config.Secure(),
		// Google から戻る時にも送る必要があるため、Strict にはできない
		SameSite: http.SameSiteLaxMode,
	})
}

func (s *Server) message(c *echo.Context, status int, text string) error {
	return c.Render(status, "message.html", page{Title: "お知らせ", Message: text})
}

func (s *Server) handleError(c *echo.Context, err error) {
	resp, status := echo.ResolveResponseStatus(c.Response(), err)
	if resp != nil && resp.Committed {
		return
	}
	text := "問題が発生しました。時間をおいてもう一度お試しください。"
	if status < http.StatusInternalServerError {
		text = "ページが見つからないか、表示できません。"
	} else {
		slog.Error("request failed", "path", c.Request().URL.Path, "error", err)
	}
	if err := s.message(c, status, text); err != nil {
		slog.Error("could not render an error page", "error", err)
	}
}

// logRequests は、認証コードを含むクエリ文字列を記録しない
func logRequests(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		start := time.Now()
		err := next(c)
		if path := c.Request().URL.Path; path != "/healthz" {
			_, status := echo.ResolveResponseStatus(c.Response(), err)
			slog.Info("request", "method", c.Request().Method, "path", path, "status", status,
				"ms", time.Since(start).Milliseconds())
		}
		return err
	}
}

func limitBody(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		r := c.Request()
		r.Body = http.MaxBytesReader(c.Response(), r.Body, 64<<10)
		return next(c)
	}
}

// forceHTTPS は、前段のプロキシが http で受けたと伝えてきたら、https で開き直させる
func (s *Server) forceHTTPS(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		if !s.config.Secure() {
			return next(c)
		}
		r := c.Request()
		if r.Header.Get("X-Forwarded-Proto") == "http" {
			to := *s.config.BaseURL
			to.Path, to.RawPath, to.RawQuery = r.URL.Path, r.URL.RawPath, r.URL.RawQuery
			return c.Redirect(http.StatusPermanentRedirect, to.String())
		}
		c.Response().Header().Set("Strict-Transport-Security", "max-age=31536000")
		return next(c)
	}
}

func securityHeaders(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		h := c.Response().Header()
		h.Set("Content-Security-Policy",
			"default-src 'none'; style-src 'self'; script-src 'self'; img-src 'self' https://i.ytimg.com; form-action 'self'; base-uri 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "same-origin")
		h.Set("Cache-Control", "no-store")
		return next(c)
	}
}
