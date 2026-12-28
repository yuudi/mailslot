package main

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/joho/godotenv"
	"github.com/yuudi/mailslot/server/internal/access"
	"github.com/yuudi/mailslot/server/internal/mail"
	"github.com/yuudi/mailslot/server/internal/model"
	"github.com/yuudi/mailslot/server/internal/webui"
)

type config struct {
	addr, dir, base, password, key string
	level                          slog.Level
}

func env(k, d string) string {
	if v, ok := os.LookupEnv(k); ok {
		return v
	}
	return d
}
func readConfig() (config, error) {
	if err := godotenv.Load(); err != nil && !errors.Is(err, os.ErrNotExist) {
		return config{}, errors.New("cannot load .env")
	}
	c := config{addr: env("LISTEN_ADDR", ":8080"), dir: env("DATA_DIR", "data"), base: strings.TrimRight(env("BASE_URL", "http://localhost:8080"), "/"), password: os.Getenv("ADMIN_PASSWORD"), key: os.Getenv("MASTER_KEY")}
	if strings.TrimSpace(c.password) == "" {
		return c, errors.New("ADMIN_PASSWORD is required")
	}
	if c.dir == "" || c.addr == "" {
		return c, errors.New("DATA_DIR and LISTEN_ADDR cannot be empty")
	}
	u, err := url.Parse(c.base)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery || strings.Contains(c.base, "#") || (u.Scheme != "http" && u.Scheme != "https") {
		return c, errors.New("BASE_URL must be an HTTP(S) origin")
	}
	if c.level.UnmarshalText([]byte(env("LOG_LEVEL", "info"))) != nil {
		return c, errors.New("invalid LOG_LEVEL")
	}
	return c, nil
}

func routes(c config, db *sql.DB, v model.Vault) (http.Handler, *mail.Service, error) {
	syncer, e := mail.New(db, v, c.dir, c.base)
	if e != nil {
		return nil, nil, e
	}
	permissions, e := access.New(db, syncer, c.base)
	if e != nil {
		return nil, nil, e
	}
	api, public := http.NewServeMux(), http.NewServeMux()
	syncer.Register(api, public)
	permissions.Register(api, public)
	boxes := mailboxAPI{db, v, syncer, permissions, c.dir}
	boxes.register(api)
	auth := newAdmin(c)
	auth.register(api, public)
	public.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if db.PingContext(r.Context()) != nil {
			w.WriteHeader(503)
			return
		}
		respond(w, 200, map[string]bool{"ok": true})
	})
	public.Handle("/", webui.Handler())
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; object-src 'none'; base-uri 'none'; frame-ancestors 'none'")
		public.ServeHTTP(w, r)
	}), syncer, nil
}
func run() error {
	c, e := readConfig()
	if e != nil {
		return e
	}
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: c.level})))
	v, e := model.NewVault(c.key)
	if e != nil {
		return e
	}
	db, e := model.OpenDB(c.dir, v)
	if e != nil {
		return e
	}
	defer db.Close()
	h, s, e := routes(c, db, v)
	if e != nil {
		return e
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	go s.Run(ctx)
	go access.Run(ctx, db)
	srv := &http.Server{Addr: c.addr, Handler: h, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second, ErrorLog: log.New(safeLog{}, "", 0)}
	done := make(chan error, 1)
	go func() { slog.Info("listening", "address", c.addr); done <- srv.ListenAndServe() }()
	select {
	case e := <-done:
		return e
	case <-ctx.Done():
	}
	shutdown, stop := context.WithTimeout(context.Background(), 10*time.Second)
	defer stop()
	return srv.Shutdown(shutdown)
}

// net/http may include request data in parser diagnostics and panic stacks.
type safeLog struct{}

func (safeLog) Write(p []byte) (int, error) { slog.Error("HTTP server error"); return len(p), nil }
func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
	if len(os.Args) == 2 && os.Args[1] == "generate-key" {
		b := make([]byte, 32)
		rand.Read(b)
		fmt.Println(base64.StdEncoding.EncodeToString(b))
		return
	}
	if len(os.Args) != 1 {
		slog.Error("usage: mailslot [generate-key]")
		os.Exit(2)
	}
	if err := run(); err != nil {
		slog.Error("service stopped", "error", err)
		os.Exit(1)
	}
}
