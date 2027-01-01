package main

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

var b64 = base64.RawURLEncoding.EncodeToString

// fakeGoogle は、認証とカレンダーの API のうち、このアプリが使う部分だけを再現する
type fakeGoogle struct {
	*httptest.Server
	key *rsa.PrivateKey

	mu              sync.Mutex
	sub, email      string
	scope           string
	granted         map[string]bool // 有効な refresh token
	neverConsented  bool            // true なら prompt=consent がなくても refresh token を返す
	badNonce        bool
	calendars       map[string]bool
	calendarFailure bool
	revokeFailure   bool
	revoked         []string
	pending         map[string]url.Values
}

func newFakeGoogle(t *testing.T) *fakeGoogle {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	g := &fakeGoogle{key: key, sub: "sub-1", email: "Friend@example.com", scope: "openid email " + calendarScope,
		neverConsented: true, granted: map[string]bool{}, calendars: map[string]bool{}, pending: map[string]url.Values{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /certs", g.certs)
	mux.HandleFunc("POST /token", g.token)
	mux.HandleFunc("POST /revoke", g.revoke)
	mux.HandleFunc("POST /calendars", g.createCalendar)
	mux.HandleFunc("DELETE /calendars/{id}", g.deleteCalendar)
	g.Server = httptest.NewServer(mux)
	t.Cleanup(g.Close)
	return g
}

func reply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(body)
}

func (g *fakeGoogle) certs(w http.ResponseWriter, _ *http.Request) {
	reply(w, 200, map[string]any{"keys": []any{map[string]string{"kty": "RSA", "alg": "RS256", "use": "sig", "kid": "k",
		"n": b64(g.key.N.Bytes()), "e": b64(big.NewInt(int64(g.key.E)).Bytes())}}})
}

func (g *fakeGoogle) idToken(nonce string) string {
	part := func(v any) string { j, _ := json.Marshal(v); return b64(j) }
	signed := part(map[string]string{"alg": "RS256", "kid": "k"}) + "." + part(map[string]any{
		"iss": g.URL, "aud": "client", "sub": g.sub, "email": g.email, "email_verified": true,
		"nonce": nonce, "exp": time.Now().Add(time.Hour).Unix(), "iat": time.Now().Unix()})
	hash := sha256.Sum256([]byte(signed))
	signature, _ := rsa.SignPKCS1v15(nil, g.key, crypto.SHA256, hash[:])
	return signed + "." + b64(signature)
}

func (g *fakeGoogle) token(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if r.FormValue("grant_type") == "refresh_token" {
		if !g.granted[r.FormValue("refresh_token")] {
			reply(w, 400, map[string]string{"error": "invalid_grant"})
			return
		}
		reply(w, 200, map[string]any{"access_token": "access", "token_type": "Bearer", "expires_in": 3600})
		return
	}
	auth, ok := g.pending[r.FormValue("code")]
	challenge := sha256.Sum256([]byte(r.FormValue("code_verifier")))
	if !ok || auth.Get("code_challenge") != b64(challenge[:]) || auth.Get("code_challenge_method") != "S256" {
		reply(w, 400, map[string]string{"error": "invalid_grant"})
		return
	}
	delete(g.pending, r.FormValue("code"))
	nonce := auth.Get("nonce")
	if g.badNonce {
		nonce = "other"
	}
	body := map[string]any{"access_token": "access", "token_type": "Bearer", "expires_in": 3600,
		"scope": g.scope, "id_token": g.idToken(nonce)}
	if g.neverConsented || auth.Get("prompt") == "consent" {
		refresh := "refresh-secret-" + rand.Text()
		g.granted[refresh] = true
		body["refresh_token"] = refresh
	}
	reply(w, 200, body)
}

func (g *fakeGoogle) revoke(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.revokeFailure {
		reply(w, 503, nil)
		return
	}
	g.revoked = append(g.revoked, r.FormValue("token"))
	delete(g.granted, r.FormValue("token"))
	reply(w, 200, nil)
}

func (g *fakeGoogle) createCalendar(w http.ResponseWriter, _ *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.calendarFailure {
		reply(w, 503, nil)
		return
	}
	id := rand.Text() + "@group.calendar.google.com"
	g.calendars[id] = true
	reply(w, 200, map[string]string{"id": id})
}

func (g *fakeGoogle) deleteCalendar(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.calendars[r.PathValue("id")] {
		reply(w, 404, nil)
		return
	}
	delete(g.calendars, r.PathValue("id"))
	w.WriteHeader(204)
}

type app struct {
	*httptest.Server
	t      *testing.T
	google *fakeGoogle
	store  *Store
	config *Config
	server *Server
	path   string
}

func newApp(t *testing.T) *app {
	a := &app{t: t, google: newFakeGoogle(t), path: filepath.Join(t.TempDir(), "data", "test.db")}
	a.Server = httptest.NewUnstartedServer(nil)
	base, _ := url.Parse("http://" + a.Listener.Addr().String())
	a.config = &Config{BaseURL: base, ClientID: "client", ClientSecret: "secret",
		AllowedEmails: map[string]bool{"friend@example.com": true, "other@example.com": true}}
	box, err := NewBox(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	if a.store, err = OpenStore(a.path, box); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.store.Close() })
	u := a.google.URL
	endpoints := GoogleEndpoints{Issuer: u, AuthURL: u + "/auth", TokenURL: u + "/token",
		RevokeURL: u + "/revoke", JWKSURL: u + "/certs", CalendarURL: u}
	members, err := LoadMembers("../holoscope/members.toml")
	if err != nil {
		t.Fatal(err)
	}
	s := NewServer(a.config, a.store, NewGoogle(a.config, endpoints), box, NewRunner(a.config, a.store), members)
	a.server = s
	a.Config.Handler = s.Handler()
	a.Start()
	t.Cleanup(a.Server.Close)
	return a
}

type browser struct {
	*http.Client
	app *app
}

func (a *app) browser() *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{&http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}, a}
}

func (b *browser) do(method, path string, form url.Values, headers ...string) (*http.Response, string) {
	b.app.t.Helper()
	target := path
	if strings.HasPrefix(path, "/") {
		target = b.app.URL + path
	}
	req, _ := http.NewRequest(method, target, strings.NewReader(form.Encode()))
	if method == "POST" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
	}
	for i := 0; i < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	resp, err := b.Do(req)
	if err != nil {
		b.app.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp, string(body)
}

// authorize は、Google の画面で許可した時に戻される URL を返す
func (b *browser) authorize(location string) string {
	u, err := url.Parse(location)
	if err != nil || !strings.HasPrefix(location, b.app.google.URL+"/auth?") {
		b.app.t.Fatalf("expected a redirect to Google, got %q", location)
	}
	code := rand.Text()
	b.app.google.mu.Lock()
	b.app.google.pending[code] = u.Query()
	b.app.google.mu.Unlock()
	return "/auth/callback?" + url.Values{"code": {code}, "state": {u.Query().Get("state")}}.Encode()
}

func (b *browser) login() (*http.Response, string) {
	resp, _ := b.do("GET", "/login", nil)
	return b.do("GET", b.authorize(resp.Header.Get("Location")), nil)
}

func (a *app) count(table string) (n int) {
	if err := a.store.db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil {
		a.t.Fatal(err)
	}
	return n
}

func check(t *testing.T, ok bool, message string) {
	t.Helper()
	if !ok {
		t.Error(message)
	}
}

func TestLoginCreatesOneCalendar(t *testing.T) {
	a := newApp(t)
	b := a.browser()
	resp, _ := b.do("GET", "/login", nil)
	u, _ := url.Parse(resp.Header.Get("Location"))
	check(t, u.Query().Get("scope") == "openid email "+calendarScope, "unexpected scopes: "+u.Query().Get("scope"))
	check(t, u.Query().Get("access_type") == "offline", "offline access is required")

	resp, _ = b.do("GET", b.authorize(resp.Header.Get("Location")), nil)
	check(t, resp.StatusCode == 303 && resp.Header.Get("Location") == "/", "login should lead to the home page")
	_, body := b.do("GET", "/", nil)
	check(t, strings.Contains(body, "Friend@example.com") && strings.Contains(body, "推しを選ぶと、すぐに"), "home page: "+body)

	b.login()
	a.browser().login()
	check(t, len(a.google.calendars) == 1 && a.count("users") == 1, "logging in again must not add calendars or users")
}

func TestCalendarIsCreatedOnceByConcurrentRequests(t *testing.T) {
	a := newApp(t)
	a.google.calendarFailure = true
	b := a.browser()
	b.login()
	_, body := b.do("GET", "/", nil)
	check(t, strings.Contains(body, "カレンダーを作成"), "a failed creation should be retryable")
	resp, _ := b.do("POST", "/calendar", nil)
	check(t, resp.StatusCode == 502, "a failure should be reported")

	a.google.calendarFailure = false
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { b.do("POST", "/calendar", nil) })
	}
	wg.Wait()
	check(t, len(a.google.calendars) == 1, "only one calendar should be created")
}

func TestReturningUserWithoutSavedTokenIsAskedToConsent(t *testing.T) {
	a := newApp(t)
	a.google.neverConsented = false
	b := a.browser()
	resp, _ := b.login()
	location := resp.Header.Get("Location")
	check(t, strings.Contains(location, "prompt=consent"), "should ask for consent: "+location)
	resp, _ = b.do("GET", b.authorize(location), nil)
	check(t, resp.Header.Get("Location") == "/" && len(a.google.calendars) == 1, "should log in after consent")
}

func TestRejectedLogins(t *testing.T) {
	tests := map[string]struct {
		prepare func(*app)
		tamper  func(string) string
		status  int
		text    string
	}{
		"uninvited":        {prepare: func(a *app) { a.google.email = "stranger@example.com" }, status: 403, text: "招待されていません"},
		"calendar refused": {prepare: func(a *app) { a.google.scope = "openid email" }, status: 403, text: "チェックを入れて"},
		"bad nonce":        {prepare: func(a *app) { a.google.badNonce = true }, status: 502, text: "失敗しました"},
		"wrong state":      {tamper: func(u string) string { return strings.Replace(u, "state=", "state=x", 1) }, status: 400, text: "途中で時間が空いた"},
		"wrong code":       {tamper: func(u string) string { return strings.Replace(u, "code=", "code=x", 1) }, status: 502, text: "失敗しました"},
		"cancelled":        {tamper: func(u string) string { return u + "&error=access_denied" }, status: 200, text: "キャンセル"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			a := newApp(t)
			if test.prepare != nil {
				test.prepare(a)
			}
			b := a.browser()
			resp, _ := b.do("GET", "/login", nil)
			callback := b.authorize(resp.Header.Get("Location"))
			if test.tamper != nil {
				callback = test.tamper(callback)
			}
			resp, body := b.do("GET", callback, nil)
			check(t, resp.StatusCode == test.status && strings.Contains(body, test.text), body)
			check(t, a.count("users") == 0 && a.count("sessions") == 0 && len(a.google.calendars) == 0, "nothing should be saved")
			check(t, name != "uninvited" || len(a.google.revoked) == 1, "an uninvited login should be revoked")
		})
	}
}

func TestCallbackFromAnotherBrowserIsRejected(t *testing.T) {
	a := newApp(t)
	attacker, victim := a.browser(), a.browser()
	resp, _ := attacker.do("GET", "/login", nil)
	callback := attacker.authorize(resp.Header.Get("Location"))
	resp, _ = victim.do("GET", callback, nil)
	check(t, resp.StatusCode == 400 && a.count("sessions") == 0, "login CSRF must be rejected")
}

func TestSecretsAreNotStoredOrLogged(t *testing.T) {
	var logs bytes.Buffer
	original := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(original)

	a := newApp(t)
	b := a.browser()
	b.login()
	home, _ := url.Parse(a.URL)
	var session string
	for _, cookie := range b.Jar.Cookies(home) {
		if cookie.Name == sessionCookie {
			session = cookie.Value
		}
		check(t, cookie.Name != loginCookie, "the login cookie should be removed")
	}
	check(t, session != "", "a session should exist")
	files, _ := filepath.Glob(a.path + "*")
	for _, file := range files {
		content, _ := os.ReadFile(file)
		check(t, !bytes.Contains(content, []byte("refresh-secret-")), file+" contains a plain refresh token")
		check(t, !bytes.Contains(content, []byte(session)), file+" contains a plain session")
		info, _ := os.Stat(file)
		check(t, info.Mode().Perm() == 0o600, file+" is readable by others")
	}
	check(t, strings.Contains(logs.String(), "/auth/callback"), "requests should be logged")
	check(t, !strings.Contains(logs.String(), "code=") && !strings.Contains(logs.String(), "refresh-secret-"), "logs contain secrets")
}

func TestLogoutEndsTheSession(t *testing.T) {
	a := newApp(t)
	b := a.browser()
	b.login()
	b.do("POST", "/logout", nil)
	_, body := b.do("GET", "/", nil)
	check(t, strings.Contains(body, "Googleでログイン") && a.count("sessions") == 0, "should be logged out")
}

func TestMemberPagesNeedAnInvitedUser(t *testing.T) {
	a := newApp(t)
	b := a.browser()
	paths := [][2]string{{"POST", "/calendar"}, {"GET", "/account/delete"}, {"POST", "/account/delete"}}
	refused := func(b *browser, reason string) {
		for _, p := range paths {
			resp, _ := b.do(p[0], p[1], nil)
			check(t, resp.StatusCode == 303 && resp.Header.Get("Location") == "/", p[1]+" should be refused: "+reason)
		}
	}
	refused(b, "not logged in")
	b.login()
	delete(a.config.AllowedEmails, "friend@example.com")
	refused(b, "invitation withdrawn")
	check(t, a.count("users") == 1, "the user should remain")
}

func TestExpiredSessionIsRefused(t *testing.T) {
	a := newApp(t)
	b := a.browser()
	b.login()
	a.store.db.Exec("UPDATE sessions SET expires_at = ?", time.Now().Unix())
	_, body := b.do("GET", "/", nil)
	check(t, strings.Contains(body, "Googleでログイン"), "an expired session should be refused")
}

func TestCrossOriginPostIsRefused(t *testing.T) {
	a := newApp(t)
	b := a.browser()
	b.login()
	for _, headers := range [][]string{
		{"Sec-Fetch-Site", "cross-site"},
		{"Sec-Fetch-Site", "", "Origin", "https://evil.example"},
	} {
		resp, _ := b.do("POST", "/account/delete", nil, headers...)
		check(t, resp.StatusCode == 403, "a cross-origin request should be refused")
	}
	check(t, a.count("users") == 1, "the account should remain")
}

func TestDeleteAccount(t *testing.T) {
	for _, choice := range []string{"keep", "delete"} {
		t.Run(choice, func(t *testing.T) {
			a := newApp(t)
			other := a.browser()
			a.google.sub, a.google.email = "sub-2", "other@example.com"
			other.login()
			a.google.sub, a.google.email = "sub-1", "friend@example.com"
			b := a.browser()
			b.login()

			a.google.revokeFailure = true
			resp, _ := b.do("POST", "/account/delete", url.Values{"calendar": {"keep"}})
			check(t, resp.StatusCode == 502 && a.count("users") == 2, "a failed revocation should be retryable")

			a.google.revokeFailure = false
			resp, body := b.do("POST", "/account/delete", url.Values{"calendar": {choice}})
			check(t, resp.StatusCode == 200 && strings.Contains(body, "退会しました"), body)
			left := map[string]int{"keep": 2, "delete": 1}[choice]
			check(t, len(a.google.calendars) == left, "unexpected number of calendars")
			check(t, a.count("users") == 1 && a.count("sessions") == 1 && len(a.google.granted) == 1, "only the other user should remain")
			_, body = other.do("GET", "/", nil)
			check(t, strings.Contains(body, "other@example.com"), "the other user should stay logged in")
		})
	}
}

func TestDisconnectedAccount(t *testing.T) {
	a := newApp(t)
	a.google.calendarFailure = true
	b := a.browser()
	b.login()
	a.google.granted = map[string]bool{}
	_, body := b.do("POST", "/calendar", nil)
	check(t, strings.Contains(body, "Googleでログインし直す"), "should offer to reconnect: "+body)

	a.store.db.Exec("UPDATE users SET calendar_id = 'x'")
	_, body = b.do("POST", "/account/delete", url.Values{"calendar": {"delete"}})
	check(t, strings.Contains(body, "カレンダーは削除できませんでした") && a.count("users") == 0, body)
}

func TestPagesAndHeaders(t *testing.T) {
	a := newApp(t)
	b := a.browser()
	for path, status := range map[string]int{"/": 200, "/healthz": 200, "/style.css": 200, "/missing": 404, "/../go.mod": 404} {
		resp, body := b.do("GET", path, nil)
		check(t, resp.StatusCode == status, path+": "+resp.Status)
		check(t, strings.Contains(resp.Header.Get("Content-Security-Policy"), "default-src 'none'"), path+" has no CSP")
		check(t, status != 404 || strings.Contains(body, "ページが見つからない"), path+": "+body)
	}
}

// 外のサイトは新しいタブで、holoscope の中は同じタブで開く
func TestOnlyExternalLinksOpenNewTabs(t *testing.T) {
	files, _ := templateFiles.ReadDir("templates")
	external := 0
	for _, file := range files {
		content, _ := templateFiles.ReadFile("templates/" + file.Name())
		for _, link := range regexp.MustCompile(`<a[ {][^>]*?(?:\{\{[^}]*\}\}[^>]*?)*>`).FindAllString(string(content), -1) {
			outside := strings.Contains(link, `href="https://`) || strings.Contains(link, `href="{{tagURL`) || strings.Contains(link, `{{with .URL}}`) ||
				strings.Contains(link, `href="{{.Contact}}"`) // メールの時だけは、同じタブで開く
			check(t, outside == strings.Contains(link, `target="_blank" rel="noreferrer"`), file.Name()+": "+link)
			if outside {
				external++
			}
		}
	}
	check(t, external > 10, "no external links were found")
}
