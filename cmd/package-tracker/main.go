package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/bentastic27/package-tracker/internal/app"
	"github.com/bentastic27/package-tracker/internal/store/sqlite"
)

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	slog.SetDefault(logger)
	if err := run(logger); err != nil {
		logger.Error("package-tracker stopped", "error", err)
		os.Exit(1)
	}
}

type config struct {
	ListenAddr    string
	DatabasePath  string
	CSRFSecret    []byte
	SecureCookies bool
}

func loadConfig(logger *slog.Logger) (config, error) {
	port := envOr("PORT", "8000")
	secureCookies, err := envBool("COOKIE_SECURE", false)
	if err != nil {
		return config{}, fmt.Errorf("parse COOKIE_SECURE: %w", err)
	}

	cfg := config{
		ListenAddr:    envOr("LISTEN_ADDR", ":"+port),
		DatabasePath:  envOr("DB_PATH", "data/package-tracker.db"),
		CSRFSecret:    []byte(os.Getenv("CSRF_SECRET_KEY")),
		SecureCookies: secureCookies,
	}
	if len(cfg.CSRFSecret) == 0 {
		cfg.CSRFSecret = make([]byte, 32)
		if _, err := rand.Read(cfg.CSRFSecret); err != nil {
			return config{}, fmt.Errorf("generate CSRF secret: %w", err)
		}
		logger.Warn("CSRF_SECRET_KEY is not set; generated a temporary secret that will change on restart")
	}
	return cfg, nil
}

func run(logger *slog.Logger) error {
	cfg, err := loadConfig(logger)
	if err != nil {
		return err
	}

	store, err := sqlite.Open(cfg.DatabasePath)
	if err != nil {
		return err
	}
	defer func() {
		if err := store.Close(); err != nil {
			logger.Error("close database", "error", err)
		}
	}()

	handler, err := app.New(store, app.Options{
		CSRFSecret:    cfg.CSRFSecret,
		SecureCookies: cfg.SecureCookies,
		Logger:        logger,
	})
	if err != nil {
		return err
	}

	httpServer := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           handler.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	serverErr := make(chan error, 1)
	go func() {
		logger.Info("package-tracker listening", "address", cfg.ListenAddr, "database", cfg.DatabasePath)
		serverErr <- httpServer.ListenAndServe()
	}()

	select {
	case err := <-serverErr:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("serve HTTP: %w", err)
		}
		return nil
	case <-ctx.Done():
		logger.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := httpServer.Shutdown(shutdownCtx); err != nil {
			_ = httpServer.Close()
			<-serverErr
			return fmt.Errorf("shut down HTTP server: %w", err)
		}
		if err := <-serverErr; err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("serve HTTP: %w", err)
		}
		return nil
	}
}

func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func envBool(key string, fallback bool) (bool, error) {
	value := os.Getenv(key)
	if value == "" {
		return fallback, nil
	}
	return strconv.ParseBool(value)
}
