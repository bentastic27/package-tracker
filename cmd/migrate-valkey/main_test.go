package main

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/bentastic27/package-tracker/internal/store/sqlite"
	"github.com/bentastic27/package-tracker/internal/tracker"
	"github.com/redis/go-redis/v9"
)

func TestTrackingFromHash(t *testing.T) {
	tracking, err := trackingFromHash("TRACK-1", map[string]string{
		"provider":     " USPS ",
		"description":  "  Books  ",
		"last_checked": "2025-11-05 20:14:00.123456",
	})
	if err != nil {
		t.Fatalf("trackingFromHash(): %v", err)
	}
	if tracking.ID != "TRACK-1" || tracking.Provider != tracker.ProviderUSPS || tracking.Description != "Books" {
		t.Fatalf("trackingFromHash() = %+v", tracking)
	}
	wantTime := time.Date(2025, 11, 5, 20, 14, 0, 123456000, time.Local).UTC()
	if !tracking.LastChecked.Equal(wantTime) {
		t.Fatalf("LastChecked = %v, want %v", tracking.LastChecked, wantTime)
	}

	if _, err := trackingFromHash("BAD", map[string]string{
		"provider": "dhl", "description": "Nope",
	}); err == nil {
		t.Fatal("trackingFromHash() accepted an unsupported provider")
	}
	if _, err := trackingFromHash("BAD", map[string]string{
		"provider": "usps", "description": " ",
	}); err == nil {
		t.Fatal("trackingFromHash() accepted an empty description")
	}
}

func TestParseLegacyTime(t *testing.T) {
	got := parseLegacyTime("2025-11-05T20:14:00.123456789Z")
	want := time.Date(2025, 11, 5, 20, 14, 0, 123456789, time.UTC)
	if !got.Equal(want) {
		t.Fatalf("parseLegacyTime(RFC3339) = %v, want %v", got, want)
	}
	if got := parseLegacyTime("not a timestamp"); !got.IsZero() {
		t.Fatalf("parseLegacyTime(invalid) = %v, want zero time", got)
	}
}

func TestMigrateCopiesWithoutDeletingSource(t *testing.T) {
	mini := miniredis.RunT(t)
	mini.HSet("TRACK-1",
		"provider", "usps",
		"description", "Books",
		"last_checked", "2025-11-05 20:14:00.123456",
	)
	mini.HSet("TRACK-2",
		"provider", "UPS",
		"description", "Shoes",
		"last_checked", "2025-11-06T09:30:00Z",
	)

	client := redis.NewClient(&redis.Options{Addr: mini.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	store, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open(:memory:): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	result, err := migrate(context.Background(), client, store, logger)
	if err != nil {
		t.Fatalf("migrate(): %v", err)
	}
	if result.Scanned != 2 || result.Imported != 2 || result.Existing != 0 || result.Invalid != 0 || result.Failed != 0 {
		t.Fatalf("first migration summary = %+v", result)
	}

	list, err := store.List(context.Background())
	if err != nil {
		t.Fatalf("store.List(): %v", err)
	}
	if len(list) != 2 || list[0].ID != "TRACK-1" || list[0].Description != "Books" || list[1].Description != "Shoes" {
		t.Fatalf("imported trackings = %+v", list)
	}
	if list[0].LastChecked.IsZero() {
		t.Fatal("imported tracking lost its last_checked timestamp")
	}
	if !mini.Exists("TRACK-1") || !mini.Exists("TRACK-2") {
		t.Fatal("migration deleted source keys")
	}

	result, err = migrate(context.Background(), client, store, logger)
	if err != nil {
		t.Fatalf("second migrate(): %v", err)
	}
	if result.Scanned != 2 || result.Imported != 0 || result.Existing != 2 {
		t.Fatalf("second migration summary = %+v", result)
	}
}

func TestMigrateReportsInvalidRecords(t *testing.T) {
	mini := miniredis.RunT(t)
	mini.HSet("GOOD", "provider", "fedex", "description", "Good")
	mini.HSet("BAD", "provider", "dhl", "description", "Unsupported provider")

	client := redis.NewClient(&redis.Options{Addr: mini.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	store, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open(:memory:): %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	result, err := migrate(context.Background(), client, store, logger)
	if err == nil {
		t.Fatal("migrate() with an invalid record returned no error")
	}
	if result.Invalid != 1 || result.Imported != 1 {
		t.Fatalf("migration summary = %+v, want 1 invalid and 1 imported", result)
	}
}
