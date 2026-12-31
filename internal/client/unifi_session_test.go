// Copyright 2026 marcvstvllivs and contributors. Licensed under Apache-2.0. See LICENSE.

package client

import (
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/MarcvsTvllivs/unifi-network-pp-cli/internal/config"
)

// fakeUnifiOS models the two behaviours that broke the CLI in the field:
//   - site-scoped endpoints reject a request that arrives without the session
//     cookie (401), and
//   - UniFi OS applies its CSRF guard to *any* authenticated POST, including
//     /api/auth/login, so a cookie-bearing re-login with no X-CSRF-Token is
//     refused 403.
type fakeUnifiOS struct {
	mu sync.Mutex

	logins          int
	loginWithCookie bool // a login ever arrived carrying a session cookie
	dataRequests    int
	dataCookies     []string // raw Cookie header of each data request
	expireFirstData bool     // 401 the first data request even with a good cookie
	refuseNext      int      // answer the next data request with this status, once
}

func (f *fakeUnifiOS) server(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()

	// Root probe: a UniFi OS console answers 200 with a CSRF header.
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("x-csrf-token", "probe-token")
		w.WriteHeader(http.StatusOK)
	})

	mux.HandleFunc("/api/auth/login", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.logins++
		hasCookie := r.Header.Get("Cookie") != ""
		if hasCookie {
			f.loginWithCookie = true
		}
		f.mu.Unlock()

		// UniFi OS's CSRF guard: an authenticated POST without a matching
		// X-CSRF-Token is forbidden. This is the 403 the field trace saw.
		if hasCookie && r.Header.Get("X-CSRF-Token") == "" {
			http.Error(w, `{"code":"api.err.NoSiteContext"}`, http.StatusForbidden)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "TOKEN", Value: "sess-1", Path: "/"})
		w.Header().Set("x-csrf-token", "csrf-1")
		w.WriteHeader(http.StatusOK)
	})

	mux.HandleFunc("/proxy/network/api/s/default/stat/device", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.dataRequests++
		n := f.dataRequests
		f.dataCookies = append(f.dataCookies, r.Header.Get("Cookie"))
		expire := f.expireFirstData
		refuse := f.refuseNext
		f.refuseNext = 0
		f.mu.Unlock()

		if refuse != 0 {
			http.Error(w, `{"meta":{"rc":"error"}}`, refuse)
			return
		}

		ck, err := r.Cookie("TOKEN")
		if err != nil || ck.Value != "sess-1" || (expire && n == 1) {
			http.Error(w, `{"meta":{"rc":"error"}}`, http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"meta":{"rc":"ok"},"data":[]}`))
	})

	srv := httptest.NewTLSServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// newTestRT wires a round tripper at the fake console, mirroring production:
// the outer http.Client carries the same jar the transport holds.
func newTestRT(t *testing.T, srv *httptest.Server) (*unifiRoundTripper, *http.Client) {
	t.Helper()
	u, err := url.Parse(srv.URL)
	if err != nil {
		t.Fatalf("parsing test server URL: %v", err)
	}
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookiejar: %v", err)
	}
	rt := &unifiRoundTripper{
		base: srv.Client().Transport,
		jar:  jar,
		settings: config.UnifiSettings{
			Host:           u.Hostname(),
			Port:           u.Port(),
			Site:           "default",
			Username:       "admin",
			Password:       "hunter2",
			ControllerType: "auto",
		},
	}
	return rt, &http.Client{Transport: rt, Jar: jar}
}

// The reported bug: the first data request of a cold process must carry the
// session cookie. http.Client attaches jar cookies before the transport runs,
// and the transport is what logs in — so the transport must attach it itself.
func TestUnifiRoundTripAttachesSessionCookieOnFirstRequest(t *testing.T) {
	fake := &fakeUnifiOS{}
	srv := fake.server(t)
	rt, c := newTestRT(t, srv)

	// Callers pass the unprefixed path with the __SITE__ sentinel; the
	// transport substitutes the site and prepends the UniFi OS prefix.
	resp, err := c.Get(srv.URL + "/api/s/__SITE__/stat/device")
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("first data request: got HTTP %d, want 200 — it went out without the session cookie", resp.StatusCode)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.dataRequests != 1 {
		t.Errorf("data requests = %d, want 1 (no 401 retry should have been needed)", fake.dataRequests)
	}
	if fake.logins != 1 {
		t.Errorf("logins = %d, want 1", fake.logins)
	}
	if !strings.Contains(fake.dataCookies[0], "TOKEN=sess-1") {
		t.Errorf("first data request Cookie = %q, want it to carry TOKEN=sess-1", fake.dataCookies[0])
	}
	// Exactly one TOKEN: the outer Client's jar and the transport must not both
	// append one.
	if n := strings.Count(fake.dataCookies[0], "TOKEN="); n != 1 {
		t.Errorf("Cookie header carries TOKEN %d times, want exactly 1: %q", n, fake.dataCookies[0])
	}
	if !rt.isUnifiOS {
		t.Error("controller probe did not detect UniFi OS")
	}
}

// A mid-run session expiry must re-login *without* the stale cookie (else the
// CSRF guard 403s it), then replay the request with the fresh cookie.
func TestUnifiRoundTripReAuthDoesNotTripCSRFGuard(t *testing.T) {
	fake := &fakeUnifiOS{expireFirstData: true}
	srv := fake.server(t)
	_, c := newTestRT(t, srv)

	resp, err := c.Get(srv.URL + "/api/s/__SITE__/stat/device")
	if err != nil {
		t.Fatalf("request failed (a 403 here is the CSRF guard, misreported as bad credentials): %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("after re-auth: got HTTP %d, want 200", resp.StatusCode)
	}
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.loginWithCookie {
		t.Error("a login request carried a session cookie — UniFi OS answers that 403 unless X-CSRF-Token matches")
	}
	if fake.logins != 2 {
		t.Errorf("logins = %d, want 2 (initial + one re-auth)", fake.logins)
	}
	if fake.dataRequests != 2 {
		t.Fatalf("data requests = %d, want 2 (original + replay)", fake.dataRequests)
	}
	if !strings.Contains(fake.dataCookies[1], "TOKEN=sess-1") {
		t.Errorf("replayed request Cookie = %q, want the fresh TOKEN — the retry bypassed the jar", fake.dataCookies[1])
	}
}

// Every CLI call is a new process. UniFi OS answers logins with 429 after about
// five in a minute, so the calls must share one stored session, and log in again
// only when the controller refuses it.
func TestUnifiSessionIsReusedAcrossProcesses(t *testing.T) {
	fake := &fakeUnifiOS{}
	srv := fake.server(t)
	file := filepath.Join(t.TempDir(), "conf", "session-test.json")

	// call simulates one process: a fresh transport and an empty jar.
	call := func(wantStatus, wantLogins int) {
		t.Helper()
		rt, c := newTestRT(t, srv)
		rt.sessionFile = file
		resp, err := c.Get(srv.URL + "/api/s/__SITE__/stat/device")
		if err != nil {
			t.Fatalf("request failed: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != wantStatus {
			t.Fatalf("got HTTP %d, want %d", resp.StatusCode, wantStatus)
		}
		fake.mu.Lock()
		defer fake.mu.Unlock()
		if fake.logins != wantLogins {
			t.Fatalf("logins = %d, want %d", fake.logins, wantLogins)
		}
	}
	refuse := func(status int) {
		fake.mu.Lock()
		fake.refuseNext = status
		fake.mu.Unlock()
	}

	for range 20 {
		call(http.StatusOK, 1)
	}
	info, err := os.Stat(file)
	if err != nil {
		t.Fatalf("stored session: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("stored session mode = %o, want 600", info.Mode().Perm())
	}
	data, _ := os.ReadFile(file)
	if strings.Contains(string(data), "hunter2") {
		t.Error("stored session contains the password")
	}

	refuse(http.StatusUnauthorized) // expired
	call(http.StatusOK, 2)
	refuse(http.StatusForbidden) // stale CSRF token
	call(http.StatusOK, 3)
	call(http.StatusOK, 3) // the renewed session was stored

	// Without a stored session the login is fresh, so a 403 is a real refusal.
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	refuse(http.StatusForbidden)
	call(http.StatusForbidden, 4)

	fake.mu.Lock()
	defer fake.mu.Unlock()
	if fake.loginWithCookie {
		t.Error("a login request carried the old session cookie")
	}
}

// A legacy (non-UniFi OS) Network application logs in at /api/login, serves no
// /proxy/network prefix, and returns its CSRF token as the csrf_token cookie
// rather than a response header. Mutations must echo it.
func TestUnifiLegacyControllerEchoesCSRFCookieOnMutation(t *testing.T) {
	var (
		mu       sync.Mutex
		gotCSRF  string
		gotPath  string
		loginHit bool
	)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/api/login":
			loginHit = true
			http.SetCookie(w, &http.Cookie{Name: "unifises", Value: "leg-sess", Path: "/"})
			http.SetCookie(w, &http.Cookie{Name: "csrf_token", Value: "legacy-csrf", Path: "/"})
			w.WriteHeader(http.StatusOK)
		default:
			gotPath = r.URL.Path
			gotCSRF = r.Header.Get("X-CSRF-Token")
			if _, err := r.Cookie("unifises"); err != nil {
				http.Error(w, "no session", http.StatusUnauthorized)
				return
			}
			_, _ = w.Write([]byte(`{"meta":{"rc":"ok"},"data":[]}`))
		}
	}))
	defer srv.Close()

	rt, c := newTestRT(t, srv)
	rt.settings.ControllerType = "direct" // skip the probe; force legacy

	resp, err := c.Post(srv.URL+"/api/s/__SITE__/rest/wlanconf/abc", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("request failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("got HTTP %d, want 200", resp.StatusCode)
	}

	mu.Lock()
	defer mu.Unlock()
	if !loginHit {
		t.Error("legacy controller must log in at /api/login")
	}
	if gotPath != "/api/s/default/rest/wlanconf/abc" {
		t.Errorf("path = %q, want no /proxy/network prefix and __SITE__ substituted", gotPath)
	}
	if gotCSRF != "legacy-csrf" {
		t.Errorf("X-CSRF-Token = %q, want the csrf_token cookie value %q", gotCSRF, "legacy-csrf")
	}
}

// A 403 from login is the controller refusing an accepted request; it is not a
// wrong password, and must not be reported as one.
func TestUnifiLoginForbiddenIsNotReportedAsBadCredentials(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			w.Header().Set("x-csrf-token", "probe-token")
			return
		}
		http.Error(w, `{"code":"api.err.Forbidden"}`, http.StatusForbidden)
	}))
	defer srv.Close()
	_, c := newTestRT(t, srv)

	_, err := c.Get(srv.URL + "/api/s/__SITE__/stat/device")
	if err == nil {
		t.Fatal("expected a login error")
	}
	if strings.Contains(err.Error(), "UNIFI_PASSWORD") {
		t.Errorf("403 misreported as a credentials problem: %v", err)
	}
	if !strings.Contains(err.Error(), "403") {
		t.Errorf("error should surface the status: %v", err)
	}
}
