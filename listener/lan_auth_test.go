package main

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

func testLANGate(t *testing.T) *lanPasswordGate {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte("test-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	gate, err := newLANPasswordGate(string(hash), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	if err != nil {
		t.Fatal(err)
	}
	return gate
}

func lanRequest(method, path string) *http.Request {
	r := httptest.NewRequest(method, "https://192.168.110.94:8787"+path, nil)
	r.RemoteAddr = "192.168.110.20:50000"
	return r
}

func TestLANPasswordProtectsPagesAndEveryAPI(t *testing.T) {
	gate := testLANGate(t)
	for _, path := range []string{"/", "/app.js", "/api/health", "/api/recordings", "/api/recordings/test.ts/stream", "/api/recordings/test.ts/chat", "/api/recordings/test.ts/bookmarks"} {
		w := httptest.NewRecorder()
		gate.ServeHTTP(w, lanRequest(http.MethodGet, path))
		if w.Code != http.StatusUnauthorized || !strings.HasPrefix(w.Header().Get("WWW-Authenticate"), "Basic ") {
			t.Fatalf("unprotected path %s: status %d", path, w.Code)
		}
	}
	for _, method := range []string{http.MethodPost, http.MethodPatch, http.MethodDelete} {
		w := httptest.NewRecorder()
		gate.ServeHTTP(w, lanRequest(method, "/api/recordings/test.ts/bookmarks"))
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("unprotected %s: %d", method, w.Code)
		}
	}
	for _, credentials := range [][2]string{{"listener", "wrong"}, {"other", "test-password"}, {"listener", strings.Repeat("x", 73)}} {
		r := lanRequest(http.MethodGet, "/")
		r.SetBasicAuth(credentials[0], credentials[1])
		w := httptest.NewRecorder()
		gate.ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Fatal("incorrect credentials accepted")
		}
	}
}

func TestLANSessionIsSecureExpiresAndCannotBeForged(t *testing.T) {
	gate := testLANGate(t)
	r := lanRequest(http.MethodGet, "/")
	r.SetBasicAuth("listener", "test-password")
	w := httptest.NewRecorder()
	gate.ServeHTTP(w, r)
	if w.Code != http.StatusNoContent || len(w.Result().Cookies()) != 1 {
		t.Fatal("valid login failed")
	}
	cookie := w.Result().Cookies()[0]
	if !cookie.Secure || !cookie.HttpOnly || cookie.SameSite != http.SameSiteStrictMode || cookie.Path != "/" || cookie.MaxAge != 28800 || cookie.Domain != "" {
		t.Fatalf("unsafe cookie attributes: %+v", cookie)
	}
	r = lanRequest(http.MethodGet, "/api/recordings/test.ts/stream")
	r.AddCookie(cookie)
	w = httptest.NewRecorder()
	gate.ServeHTTP(w, r)
	if w.Code != http.StatusNoContent {
		t.Fatal("session did not authorize the audio request")
	}
	parts := strings.Split(cookie.Value, ".")
	expired := strconv.FormatInt(time.Now().Add(-time.Hour).Unix(), 10)
	for _, value := range []string{cookie.Value + "x", "9999999999." + parts[1], expired + "." + gate.sign(expired)} {
		if gate.validSession(value) {
			t.Fatal("forged or expired session accepted")
		}
	}
	if testLANGate(t).validSession(cookie.Value) {
		t.Fatal("old session survived a new server key")
	}
	r = httptest.NewRequest(http.MethodGet, "http://192.168.110.94:8787/", nil)
	r.AddCookie(cookie)
	w = httptest.NewRecorder()
	gate.ServeHTTP(w, r)
	if w.Code != http.StatusBadRequest {
		t.Fatal("session was accepted without HTTPS")
	}
}

func TestLANLoginAttemptsAreLimitedPerAddress(t *testing.T) {
	gate := testLANGate(t)
	for i := 0; i < 6; i++ {
		r := lanRequest(http.MethodGet, "/")
		r.SetBasicAuth("listener", "wrong")
		w := httptest.NewRecorder()
		gate.ServeHTTP(w, r)
		want := http.StatusUnauthorized
		if i == 5 {
			want = http.StatusTooManyRequests
		}
		if w.Code != want {
			t.Fatalf("attempt %d: status %d, want %d", i+1, w.Code, want)
		}
	}
	r := lanRequest(http.MethodGet, "/")
	r.RemoteAddr = "192.168.110.21:50000"
	r.SetBasicAuth("listener", "test-password")
	w := httptest.NewRecorder()
	gate.ServeHTTP(w, r)
	if w.Code != http.StatusNoContent {
		t.Fatal("one client's failures blocked another client")
	}
	gate.attempts["192.168.110.20"] = lanLoginAttempt{count: 5, until: time.Now().Add(-time.Second)}
	r = lanRequest(http.MethodGet, "/")
	r.SetBasicAuth("listener", "test-password")
	w = httptest.NewRecorder()
	gate.ServeHTTP(w, r)
	if w.Code != http.StatusNoContent {
		t.Fatal("expired attempt window still blocked login")
	}
}

func TestHTTPSWriteOriginAndLocalPasswordBypass(t *testing.T) {
	const addr = "192.168.110.94:8787"
	gate := testLANGate(t)
	handler := localHostOnly(addr, gate)
	for _, origin := range []string{"https://" + addr, "http://" + addr, "https://foreign.example"} {
		r := lanRequest(http.MethodPatch, "/api/progress")
		r.Header.Set("Origin", origin)
		r.SetBasicAuth("listener", "test-password")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		want := http.StatusForbidden
		if origin == "https://"+addr {
			want = http.StatusNoContent
		}
		if w.Code != want {
			t.Fatalf("origin %s: status %d, want %d", origin, w.Code, want)
		}
	}
	local := localHostOnly("127.0.0.1:8787", gate.next)
	r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8787/api/recordings", nil)
	r.RemoteAddr = "127.0.0.1:50000"
	w := httptest.NewRecorder()
	local.ServeHTTP(w, r)
	if w.Code != http.StatusNoContent {
		t.Fatal("local HTTP access unexpectedly required a password")
	}
}
