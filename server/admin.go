package main

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/yuudi/mailslot/server/internal/model"
)

func respond(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}
func fail(w http.ResponseWriter, status int, msg string) {
	respond(w, status, map[string]string{"error": msg})
}
func decode(r *http.Request, v any) bool {
	d := json.NewDecoder(r.Body)
	return d.Decode(v) == nil && d.Decode(new(any)) == io.EOF
}

type session struct {
	csrf  string
	until time.Time
}
type admin struct {
	mu       sync.Mutex
	sessions map[string]session
	password [32]byte
	base     string
	failures int
	reset    time.Time
}

func newAdmin(c config) *admin {
	return &admin{sessions: map[string]session{}, password: sha256.Sum256([]byte(c.password)), base: c.base}
}

const cookieName = "mailslot_admin"

func (a *admin) cookie(w http.ResponseWriter, id string, seconds int) {
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: id, MaxAge: seconds, Path: "/api/", HttpOnly: true, Secure: strings.HasPrefix(a.base, "https:"), SameSite: http.SameSiteStrictMode})
}
func (a *admin) register(api, public *http.ServeMux) {
	protect := http.NewCrossOriginProtection()
	api.HandleFunc("POST /api/logout", func(w http.ResponseWriter, r *http.Request) {
		c, _ := r.Cookie(cookieName)
		a.mu.Lock()
		delete(a.sessions, c.Value)
		a.mu.Unlock()
		a.cookie(w, "", -1)
		respond(w, 200, struct{}{})
	})
	public.Handle("/api/", protect.Handler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
		if r.Method == "POST" && r.URL.Path == "/api/login" {
			a.login(w, r)
			return
		}
		c, e := r.Cookie(cookieName)
		if e != nil {
			fail(w, 401, "unauthorized")
			return
		}
		a.mu.Lock()
		s := a.sessions[c.Value]
		a.mu.Unlock()
		if time.Now().After(s.until) {
			fail(w, 401, "unauthorized")
			return
		}
		if r.Method == "GET" && r.URL.Path == "/api/session" {
			a.info(w, s)
			return
		}
		if r.Method != "GET" && r.Method != "HEAD" && subtle.ConstantTimeCompare([]byte(s.csrf), []byte(r.Header.Get("X-CSRF-Token"))) != 1 {
			fail(w, 403, "csrf")
			return
		}
		api.ServeHTTP(w, r)
	})))
}
func (a *admin) info(w http.ResponseWriter, s session) {
	respond(w, 200, map[string]string{"csrf": s.csrf, "base_url": a.base})
}
func (a *admin) login(w http.ResponseWriter, r *http.Request) {
	var in struct{ Username, Password string }
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") || !decode(r, &in) {
		fail(w, 400, "invalid_request")
		return
	}
	hash := sha256.Sum256([]byte(in.Password))
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	if now.After(a.reset) {
		a.reset = now.Add(time.Minute)
		a.failures = 0
	}
	if a.failures >= 15 {
		fail(w, 429, "rate_limited")
		return
	}
	if subtle.ConstantTimeCompare(hash[:], a.password[:]) != 1 || in.Username != "admin" {
		a.failures++
		fail(w, 401, "unauthorized")
		return
	}
	for k, s := range a.sessions {
		if now.After(s.until) {
			delete(a.sessions, k)
		}
	}
	id := model.ID()
	s := session{model.ID(), now.Add(12 * time.Hour)}
	a.sessions[id] = s
	a.cookie(w, id, 43200)
	a.info(w, s)
}
