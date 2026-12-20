// Command migrate-valkey copies trackings from the legacy Valkey/Redis schema
// into SQLite. It is idempotent and never deletes anything from Valkey.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/bentastic27/package-tracker/internal/store/sqlite"
	"github.com/bentastic27/package-tracker/internal/tracker"
	"github.com/redis/go-redis/v9"
)

type summary struct {
	Scanned  int
	Imported int
	Existing int
	Invalid  int
	Failed   int
}

func main() {
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	host := flag.String("host", envOr("VALKEY_HOST", "127.0.0.1"), "Valkey/Redis host")
	port := flag.String("port", envOr("VALKEY_PORT", "6379"), "Valkey/Redis port")
	database := flag.Int("valkey-db", 0, "Valkey/Redis database number")
	sqlitePath := flag.String("db", envOr("DB_PATH", "data/package-tracker.db"), "destination SQLite database")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	client := redis.NewClient(&redis.Options{
		Addr: net.JoinHostPort(*host, *port),
		DB:   *database,
	})
	defer func() { _ = client.Close() }()

	if err := client.Ping(ctx).Err(); err != nil {
		logger.Error("connect to Valkey", "address", client.Options().Addr, "error", err)
		os.Exit(1)
	}
	store, err := sqlite.Open(*sqlitePath)
	if err != nil {
		logger.Error("open SQLite destination", "path", *sqlitePath, "error", err)
		os.Exit(1)
	}
	defer func() {
		if err := store.Close(); err != nil {
			logger.Error("close SQLite destination", "error", err)
		}
	}()

	result, err := migrate(ctx, client, store, logger)
	logger.Info("migration complete",
		"source", client.Options().Addr,
		"destination", *sqlitePath,
		"scanned", result.Scanned,
		"imported", result.Imported,
		"already_present", result.Existing,
		"invalid", result.Invalid,
		"failed", result.Failed,
	)
	if err != nil {
		logger.Error("migration finished with errors", "error", err)
		os.Exit(1)
	}
}

func migrate(ctx context.Context, client *redis.Client, store tracker.Store, logger *slog.Logger) (summary, error) {
	var result summary
	var cursor uint64
	for {
		keys, next, err := client.Scan(ctx, cursor, "*", 100).Result()
		if err != nil {
			return result, fmt.Errorf("scan Valkey keys: %w", err)
		}
		for _, key := range keys {
			result.Scanned++
			hash, err := client.HGetAll(ctx, key).Result()
			if err != nil {
				result.Failed++
				logger.Warn("skip key: cannot read hash", "key", key, "error", err)
				continue
			}
			tracking, err := trackingFromHash(key, hash)
			if err != nil {
				result.Invalid++
				logger.Warn("skip invalid tracking", "key", key, "error", err)
				continue
			}
			switch err := store.Create(ctx, tracking); {
			case err == nil:
				result.Imported++
			case errors.Is(err, tracker.ErrAlreadyExists):
				result.Existing++
			default:
				result.Failed++
				logger.Warn("could not import tracking", "key", key, "error", err)
			}
		}
		cursor = next
		if cursor == 0 {
			break
		}
	}

	if result.Invalid > 0 || result.Failed > 0 {
		return result, fmt.Errorf("%d invalid and %d failed records; source data was left untouched", result.Invalid, result.Failed)
	}
	return result, nil
}

func trackingFromHash(id string, hash map[string]string) (tracker.Tracking, error) {
	tracking := tracker.Tracking{
		ID:          id,
		Provider:    tracker.Provider(strings.ToLower(strings.TrimSpace(hash["provider"]))),
		Description: strings.TrimSpace(hash["description"]),
		LastChecked: parseLegacyTime(hash["last_checked"]),
	}.Normalize()
	if errs := tracking.Validate(); len(errs) > 0 {
		return tracker.Tracking{}, fmt.Errorf("invalid tracking: %w", errs)
	}
	return tracking, nil
}

func parseLegacyTime(raw string) time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}
	}
	if parsed, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return parsed.UTC()
	}
	// The Flask app wrote Python's datetime.now() string, which is a naive
	// local timestamp with optional microseconds.
	for _, layout := range []string{
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
	} {
		if parsed, err := time.ParseInLocation(layout, raw, time.Local); err == nil {
			return parsed.UTC()
		}
	}
	return time.Time{}
}

func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
