package main

import (
	"context"
	"errors"
	"log"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"

	"github.com/lizhian/email2api/apps/server-go/internal/httpapi"
	"github.com/lizhian/email2api/apps/server-go/internal/store"
)

func main() {
	startup := log.New(os.Stderr, "", 0)
	level, ok := logLevels[env("LOG_LEVEL", "info")]
	if !ok {
		startup.Fatal("LOG_LEVEL must be trace, debug, info, warn, error, fatal or silent")
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: level})))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		startup.Fatal(err)
	}
}

var logLevels = map[string]slog.Level{
	"trace": -8, "debug": slog.LevelDebug, "info": slog.LevelInfo,
	"warn": slog.LevelWarn, "error": slog.LevelError, "fatal": 12, "silent": 100,
}

func run(ctx context.Context) error {
	token := os.Getenv("EMAIL2API_TOKEN")
	if len(utf16.Encode([]rune(token))) < 32 {
		return errors.New("EMAIL2API_TOKEN is required and must contain at least 32 characters")
	}
	port, err := strconv.Atoi(strings.TrimSpace(env("PORT", "3000")))
	if err != nil || port < 1 || port > 65535 {
		return errors.New("PORT must be a valid TCP port")
	}
	interval, err := strconv.Atoi(strings.TrimSpace(env("SYNC_INTERVAL_SECONDS", "10")))
	if err != nil || interval < 5 || interval > 3600 {
		return errors.New("SYNC_INTERVAL_SECONDS must be between 5 and 3600")
	}
	path := filepath.Join(env("EMAIL2API_DATA_DIR", "/data"), "email2api.db")
	db, err := store.Open(path, token, interval)
	if err != nil {
		return err
	}
	defer db.Close()

	// API-only startup is supported when the frontend is unavailable.
	webRoot, _ := os.OpenRoot(filepath.Clean(env("EMAIL2API_WEB_DIST", "apps/web/dist")))
	if webRoot != nil {
		defer webRoot.Close()
	}

	addr := net.JoinHostPort(env("HOST", "0.0.0.0"), strconv.Itoa(port))
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	api := httpapi.NewWithOptions(token, db, httpapi.Options{WebRoot: webRoot})
	defer api.Close()
	api.Start()
	server := &http.Server{
		Handler:           api,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	slog.Info("email2api listening", "address", listener.Addr())
	select {
	case err := <-served:
		return err
	case <-ctx.Done():
		api.Close()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdown); err != nil {
			_ = server.Close()
			return err
		}
		return nil
	}
}

func env(name, fallback string) string {
	if value, ok := os.LookupEnv(name); ok {
		return value
	}
	return fallback
}
