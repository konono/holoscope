package main

import (
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// secondServer は、同じ DB を使う2つ目のアプリを返す。google が空でなければ、予定の API をそこへ向ける
func (a *app) secondServer(google string) *Server {
	box, _ := NewBox(make([]byte, 32))
	store, err := OpenStore(a.path, box)
	if err != nil {
		a.t.Fatal(err)
	}
	a.t.Cleanup(func() { store.Close() })
	u := a.google.URL
	if google == "" {
		google = u
	}
	endpoints := GoogleEndpoints{Issuer: u, AuthURL: u + "/auth", TokenURL: u + "/token",
		RevokeURL: u + "/revoke", JWKSURL: u + "/certs", CalendarURL: google}
	return NewServer(a.config, store, NewGoogle(a.config, endpoints), box, NewRunner(a.config, store), a.server.members)
}

func (a *app) forgetCalendar() *User {
	a.store.db.Exec("UPDATE users SET calendar_id = ''")
	a.google.calendars = map[string]bool{}
	return &User{ID: 1, GoogleSub: a.sub()}
}

func (a *app) sub() (sub string) {
	a.store.db.QueryRow("SELECT google_sub FROM users").Scan(&sub)
	return sub
}

func TestTwoServersCreateOneCalendar(t *testing.T) {
	a, _, _ := memberApp(t)
	u := a.forgetCalendar()
	var wg sync.WaitGroup
	for _, s := range []*Server{a.server, a.secondServer("")} {
		for range 5 {
			wg.Go(func() {
				if err := s.ensureCalendar(t.Context(), u); err != nil {
					t.Error(err)
				}
			})
		}
	}
	wg.Wait()
	id, _ := a.store.CalendarID(t.Context(), 1)
	check(t, len(a.google.calendars) == 1 && a.google.calendars[id], "two servers should create one calendar")
}

// Google が作成した後に応答が失われた場合、失敗を伝え、再試行すると使えるようになる
func TestLostResponseWhileCreatingCalendar(t *testing.T) {
	a, _, _ := memberApp(t)
	u := a.forgetCalendar()
	target, _ := url.Parse(a.google.URL)
	proxy, lost := httputil.NewSingleHostReverseProxy(target), atomic.Bool{}
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && !lost.Swap(true) {
			proxy.ServeHTTP(httptest.NewRecorder(), r)
			panic(http.ErrAbortHandler)
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	s := a.secondServer(front.URL)
	check(t, s.ensureCalendar(t.Context(), u) != nil, "a lost response should be reported")
	id, _ := a.store.CalendarID(t.Context(), 1)
	check(t, id == "", "an unknown calendar must not be saved")
	check(t, s.ensureCalendar(t.Context(), u) == nil, "should be able to try again at once")
	id, _ = a.store.CalendarID(t.Context(), 1)
	check(t, a.google.calendars[id], "the saved calendar should exist")
}

// 作成中に権利の期限が切れ、別のリクエストが作り終えていたら、後から作った方を消す
func TestCalendarOfAnExpiredClaimIsDeleted(t *testing.T) {
	a, _, _ := memberApp(t)
	u := a.forgetCalendar()
	target, _ := url.Parse(a.google.URL)
	proxy := httputil.NewSingleHostReverseProxy(target)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" {
			a.store.db.Exec("UPDATE users SET calendar_claim_until = 1")
			if err := a.server.ensureCalendar(t.Context(), u); err != nil {
				t.Error(err)
			}
		}
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(front.Close)
	err := a.secondServer(front.URL).ensureCalendar(t.Context(), u)
	id, _ := a.store.CalendarID(t.Context(), 1)
	check(t, errors.Is(err, sql.ErrNoRows) && len(a.google.calendars) == 1 && a.google.calendars[id], "only the saved calendar should remain")
}

func TestCalendarClaim(t *testing.T) {
	a, _, _ := memberApp(t)
	ctx := t.Context()
	claim := func(name string) bool { ok, _ := a.store.ClaimCalendar(ctx, 1, name); return ok }
	check(t, !claim("a"), "a user with a calendar cannot create another")
	a.forgetCalendar()
	check(t, claim("a") && !claim("b"), "only one request can create a calendar")
	a.store.ReleaseCalendar(ctx, 1, "b")
	check(t, !claim("b"), "another request cannot release the claim")
	a.store.db.Exec("UPDATE users SET calendar_claim_until = ?", time.Now().Unix()-1)
	check(t, claim("b"), "an expired claim can be taken")
}

func TestCreateCalendarErrorMentionsLeftovers(t *testing.T) {
	a, b, _ := memberApp(t)
	a.forgetCalendar()
	a.google.Close()
	_, body := b.do("POST", "/calendar", nil)
	check(t, strings.Contains(body, "空の「ホロライブ配信予定」"), body)
}
