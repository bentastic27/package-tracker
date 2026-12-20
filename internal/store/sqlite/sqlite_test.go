package sqlite

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/bentastic27/package-tracker/internal/tracker"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := Open(":memory:")
	if err != nil {
		t.Fatalf("Open(:memory:): %v", err)
	}
	t.Cleanup(func() {
		if err := store.Close(); err != nil {
			t.Errorf("Close(): %v", err)
		}
	})
	return store
}

func mustCreate(t *testing.T, store *Store, tracking tracker.Tracking) {
	t.Helper()
	if err := store.Create(context.Background(), tracking); err != nil {
		t.Fatalf("Create(%q): %v", tracking.ID, err)
	}
}

func TestStoreCRUDAndOrdering(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)

	trackings, err := store.List(ctx)
	if err != nil {
		t.Fatalf("List() on empty store: %v", err)
	}
	if len(trackings) != 0 {
		t.Fatalf("List() on empty store = %v, want empty", trackings)
	}

	mustCreate(t, store, tracker.Tracking{
		ID:          "1Z999",
		Provider:    tracker.ProviderUPS,
		Description: "Bravo order",
		LastChecked: time.Date(2026, 1, 2, 3, 4, 5, 123, time.UTC),
	})
	mustCreate(t, store, tracker.Tracking{
		ID:          "9400",
		Provider:    tracker.ProviderUSPS,
		Description: "alpha order",
	})

	trackings, err = store.List(ctx)
	if err != nil {
		t.Fatalf("List(): %v", err)
	}
	if len(trackings) != 2 {
		t.Fatalf("len(List()) = %d, want 2", len(trackings))
	}
	if trackings[0].ID != "9400" || trackings[1].ID != "1Z999" {
		t.Fatalf("List() order = %q, %q; want description order", trackings[0].ID, trackings[1].ID)
	}

	got, err := store.Get(ctx, "1Z999")
	if err != nil {
		t.Fatalf("Get(): %v", err)
	}
	if got.Provider != tracker.ProviderUPS || got.Description != "Bravo order" {
		t.Fatalf("Get() = %+v", got)
	}
	wantTime := time.Date(2026, 1, 2, 3, 4, 5, 123, time.UTC)
	if !got.LastChecked.Equal(wantTime) {
		t.Fatalf("LastChecked = %v, want %v", got.LastChecked, wantTime)
	}

	if err := store.Update(ctx, "1Z999", tracker.Tracking{
		ID:          "1Z999",
		Provider:    tracker.ProviderFedEx,
		Description: "Bravo order (edited)",
	}); err != nil {
		t.Fatalf("Update() same ID: %v", err)
	}
	got, err = store.Get(ctx, "1Z999")
	if err != nil {
		t.Fatalf("Get() after update: %v", err)
	}
	if got.Provider != tracker.ProviderFedEx || got.Description != "Bravo order (edited)" {
		t.Fatalf("Get() after update = %+v", got)
	}
	if got.LastChecked.IsZero() || time.Since(got.LastChecked) > time.Minute {
		t.Fatalf("LastChecked after update = %v, want recent time", got.LastChecked)
	}

	// Renaming must remove the old row and insert the new one atomically.
	if err := store.Update(ctx, "1Z999", tracker.Tracking{
		ID:          "1Z000",
		Provider:    tracker.ProviderUPS,
		Description: "Moved tracking",
	}); err != nil {
		t.Fatalf("Update() rename: %v", err)
	}
	if _, err := store.Get(ctx, "1Z999"); !errors.Is(err, tracker.ErrNotFound) {
		t.Fatalf("Get(old ID) error = %v, want ErrNotFound", err)
	}
	if _, err := store.Get(ctx, "1Z000"); err != nil {
		t.Fatalf("Get(new ID): %v", err)
	}

	if err := store.Delete(ctx, "1Z000"); err != nil {
		t.Fatalf("Delete(): %v", err)
	}
	if _, err := store.Get(ctx, "1Z000"); !errors.Is(err, tracker.ErrNotFound) {
		t.Fatalf("Get(deleted ID) error = %v, want ErrNotFound", err)
	}
	if err := store.Delete(ctx, "1Z000"); !errors.Is(err, tracker.ErrNotFound) {
		t.Fatalf("Delete(missing ID) error = %v, want ErrNotFound", err)
	}
}

func TestStoreRejectsDuplicatesAndMissingRows(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)
	first := tracker.Tracking{ID: "A", Provider: tracker.ProviderUSPS, Description: "First"}
	second := tracker.Tracking{ID: "B", Provider: tracker.ProviderUPS, Description: "Second"}
	mustCreate(t, store, first)
	mustCreate(t, store, second)

	if err := store.Create(ctx, first); !errors.Is(err, tracker.ErrAlreadyExists) {
		t.Fatalf("duplicate Create() error = %v, want ErrAlreadyExists", err)
	}

	if err := store.Update(ctx, "A", tracker.Tracking{
		ID: "B", Provider: tracker.ProviderFedEx, Description: "Would overwrite B",
	}); !errors.Is(err, tracker.ErrAlreadyExists) {
		t.Fatalf("Update() to existing ID error = %v, want ErrAlreadyExists", err)
	}
	got, err := store.Get(ctx, "A")
	if err != nil {
		t.Fatalf("Get(A) after failed rename: %v", err)
	}
	if got.Description != "First" {
		t.Fatalf("A was modified by failed rename: %+v", got)
	}

	if err := store.Update(ctx, "missing", tracker.Tracking{
		ID: "missing", Provider: tracker.ProviderUSPS, Description: "Missing",
	}); !errors.Is(err, tracker.ErrNotFound) {
		t.Fatalf("Update(missing) error = %v, want ErrNotFound", err)
	}
	if err := store.Delete(ctx, "missing"); !errors.Is(err, tracker.ErrNotFound) {
		t.Fatalf("Delete(missing) error = %v, want ErrNotFound", err)
	}
}

func TestStoreConcurrentCreateHasOneWinner(t *testing.T) {
	ctx := context.Background()
	store := openTestStore(t)

	const workers = 16
	var wait sync.WaitGroup
	results := make(chan error, workers)
	for i := range workers {
		wait.Add(1)
		go func() {
			defer wait.Done()
			results <- store.Create(ctx, tracker.Tracking{
				ID:          "SAME-ID",
				Provider:    tracker.ProviderUSPS,
				Description: fmt.Sprintf("Writer %d", i),
			})
		}()
	}
	wait.Wait()
	close(results)

	var created, duplicates int
	for err := range results {
		switch {
		case err == nil:
			created++
		case errors.Is(err, tracker.ErrAlreadyExists):
			duplicates++
		default:
			t.Fatalf("concurrent Create() returned an unexpected error: %v", err)
		}
	}
	if created != 1 || duplicates != workers-1 {
		t.Fatalf("concurrent Create() results: %d created, %d duplicates; want 1 and %d", created, duplicates, workers-1)
	}
	trackings, err := store.List(ctx)
	if err != nil {
		t.Fatalf("List() after concurrent creates: %v", err)
	}
	if len(trackings) != 1 {
		t.Fatalf("len(List()) after concurrent creates = %d, want 1", len(trackings))
	}
}

func TestStoreValidation(t *testing.T) {
	store := openTestStore(t)
	err := store.Create(context.Background(), tracker.Tracking{})
	var fieldErrors tracker.FieldErrors
	if !errors.As(err, &fieldErrors) {
		t.Fatalf("Create(invalid) error = %v, want FieldErrors", err)
	}
	for _, field := range []string{"tracking_id", "provider", "description"} {
		if fieldErrors[field] == "" {
			t.Errorf("missing validation error for %s", field)
		}
	}
}

func TestStorePersistsAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "package-tracker.db")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open(): %v", err)
	}
	mustCreate(t, store, tracker.Tracking{
		ID: "PERSIST", Provider: tracker.ProviderFedEx, Description: "Persistent",
	})
	if err := store.Close(); err != nil {
		t.Fatalf("Close(): %v", err)
	}

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("Open() again: %v", err)
	}
	defer reopened.Close()
	got, err := reopened.Get(context.Background(), "PERSIST")
	if err != nil {
		t.Fatalf("Get() after reopen: %v", err)
	}
	if got.Description != "Persistent" {
		t.Fatalf("Get() after reopen = %+v", got)
	}
}
