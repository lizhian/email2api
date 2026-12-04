package main

import (
	"bufio"
	"context"
	"errors"
	"io"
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
	if len(os.Args) > 1 && os.Args[1] == "admin" {
		if err := createAdmin(os.Args[2:], os.Stdin); err != nil {
			startup.Fatal(err)
		}
		return
	}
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
	ctx, stopRequests := context.WithCancel(ctx)
	defer stopRequests()
	port, err := strconv.Atoi(strings.TrimSpace(env("PORT", "3000")))
	if err != nil || port < 1 || port > 65535 {
		return errors.New("PORT must be a valid TCP port")
	}
	db, token, err := openStore()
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
	defer listener.Close()
	admin, err := db.AdminHandler()
	if err != nil {
		return err
	}
	adminAddr := os.Getenv("EMAIL2API_ADMIN_ADDR")
	adminConfigured := adminAddr != ""
	if !adminConfigured {
		adminAddr = "127.0.0.1:8090"
	}
	adminListener, err := net.Listen("tcp", adminAddr)
	if !adminConfigured && errors.Is(err, syscall.EADDRINUSE) {
		adminListener, err = net.Listen("tcp", "127.0.0.1:0")
	}
	if err != nil {
		return err
	}
	defer adminListener.Close()
	adminServer := &http.Server{
		Handler:           admin,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	defer adminServer.Close()
	api := httpapi.NewWithOptions(token, db, httpapi.Options{WebRoot: webRoot})
	defer api.Close()
	api.Start()
	server := &http.Server{
		Handler:           api,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	defer server.Close()
	served := make(chan error, 2)
	go func() { served <- server.Serve(listener) }()
	go func() { served <- adminServer.Serve(adminListener) }()
	slog.Info("email2api listening", "address", listener.Addr())
	slog.Info("PocketBase admin listening", "address", adminListener.Addr())
	var serveErr error
	select {
	case serveErr = <-served:
	case <-ctx.Done():
	}
	stopRequests()
	api.Close()
	shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return errors.Join(serveErr, server.Shutdown(shutdown), adminServer.Shutdown(shutdown))
}

func openStore() (*store.Store, string, error) {
	token := os.Getenv("EMAIL2API_TOKEN")
	if len(utf16.Encode([]rune(token))) < 32 {
		return nil, "", errors.New("EMAIL2API_TOKEN is required and must contain at least 32 characters")
	}
	interval, err := strconv.Atoi(strings.TrimSpace(env("SYNC_INTERVAL_SECONDS", "10")))
	if err != nil || interval < 5 || interval > 3600 {
		return nil, "", errors.New("SYNC_INTERVAL_SECONDS must be between 5 and 3600")
	}
	db, err := store.Open(filepath.Join(env("EMAIL2API_DATA_DIR", "/data"), "email2api.db"), token, interval)
	return db, token, err
}

func createAdmin(args []string, input io.Reader) error {
	if len(args) != 2 || args[0] != "create" {
		return errors.New("usage: email2api admin create EMAIL (password on stdin)")
	}
	password, err := bufio.NewReader(io.LimitReader(input, 75)).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	password = strings.TrimSuffix(strings.TrimSuffix(password, "\n"), "\r")
	if len(password) < 8 || len(password) > 72 {
		return errors.New("PocketBase admin password must be 8 to 72 bytes")
	}
	db, _, err := openStore()
	if err != nil {
		return err
	}
	defer db.Close()
	return db.CreateAdmin(args[1], password)
}

func env(name, fallback string) string {
	if value, ok := os.LookupEnv(name); ok {
		return value
	}
	return fallback
}
