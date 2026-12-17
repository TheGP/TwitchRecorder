package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const lanSessionCookie = "__Host-twitch_listener"
const lanSessionDuration = 8 * time.Hour

type lanLoginAttempt struct {
	count int
	until time.Time
}

type lanPasswordGate struct {
	hash     []byte
	key      [32]byte
	next     http.Handler
	mu       sync.Mutex
	attempts map[string]lanLoginAttempt
}

func newLANPasswordGate(hash string, next http.Handler) (*lanPasswordGate, error) {
	cost, err := bcrypt.Cost([]byte(hash))
	if err != nil || cost > 14 {
		return nil, errors.New("invalid bcrypt password hash or excessive cost")
	}
	gate := &lanPasswordGate{hash: []byte(hash), next: next, attempts: make(map[string]lanLoginAttempt)}
	if _, err := rand.Read(gate.key[:]); err != nil {
		return nil, err
	}
	return gate, nil
}

func (g *lanPasswordGate) sign(value string) string {
	mac := hmac.New(sha256.New, g.key[:])
	mac.Write([]byte(value))
	return hex.EncodeToString(mac.Sum(nil))
}

func (g *lanPasswordGate) validSession(value string) bool {
	expires, signature, ok := strings.Cut(value, ".")
	if !ok || len(expires) > 20 || len(signature) != 64 {
		return false
	}
	seconds, err := strconv.ParseInt(expires, 10, 64)
	return err == nil && seconds > time.Now().Unix() && hmac.Equal([]byte(signature), []byte(g.sign(expires)))
}

func (g *lanPasswordGate) allowAttempt(peer string) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := time.Now()
	if len(g.attempts) >= 512 {
		for key, attempt := range g.attempts {
			if !now.Before(attempt.until) {
				delete(g.attempts, key)
			}
		}
	}
	attempt, exists := g.attempts[peer]
	if !exists && len(g.attempts) >= 512 {
		return false
	}
	if !now.Before(attempt.until) {
		attempt = lanLoginAttempt{until: now.Add(time.Minute)}
	}
	if attempt.count >= 5 {
		return false
	}
	attempt.count++
	g.attempts[peer] = attempt
	return true
}

func (g *lanPasswordGate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.TLS == nil {
		http.Error(w, "HTTPS is required", http.StatusBadRequest)
		return
	}
	if cookie, err := r.Cookie(lanSessionCookie); err == nil && g.validSession(cookie.Value) {
		g.next.ServeHTTP(w, r)
		return
	}
	username, password, ok := r.BasicAuth()
	if ok {
		peer, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			http.Error(w, "invalid client address", http.StatusBadRequest)
			return
		}
		if !g.allowAttempt(peer) {
			w.Header().Set("Retry-After", "60")
			http.Error(w, "too many login attempts; try again in a minute", http.StatusTooManyRequests)
			return
		}
		if username == "listener" && len(password) <= 72 && bcrypt.CompareHashAndPassword(g.hash, []byte(password)) == nil {
			g.mu.Lock()
			delete(g.attempts, peer)
			g.mu.Unlock()
			expires := time.Now().Add(lanSessionDuration)
			value := strconv.FormatInt(expires.Unix(), 10)
			http.SetCookie(w, &http.Cookie{Name: lanSessionCookie, Value: value + "." + g.sign(value), Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode, MaxAge: int(lanSessionDuration.Seconds()), Expires: expires})
			g.next.ServeHTTP(w, r)
			return
		}
	}
	w.Header().Set("WWW-Authenticate", `Basic realm="Twitch Listener", charset="UTF-8"`)
	http.Error(w, "password required", http.StatusUnauthorized)
}
