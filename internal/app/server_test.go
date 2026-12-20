package app_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/bentastic27/package-tracker/internal/app"
	"github.com/bentastic27/package-tracker/internal/store/sqlite"
	"github.com/bentastic27/package-tracker/internal/tracker"
)

var csrfPattern = regexp.MustCompile(`name="csrf_token" value="([0-9a-f]{64})"`)

type testApp struct {
	t      *testing.T
	server *httptest.Server
	client *http.Client
	store  *sqlite.Store
}

func newTestApp(t *testing.T) *testApp {
	t.Helper()
	store, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open(:memory:): %v", err)
	}
	handler, err := app.New(store, app.Options{
		CSRFSecret: []byte("test-secret-that-is-not-used-in-production"),
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("app.New(): %v", err)
	}

	server := httptest.NewServer(handler.Handler())
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatalf("cookiejar.New(): %v", err)
	}
	client := server.Client()
	client.Jar = jar
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}

	instance := &testApp{t: t, server: server, client: client, store: store}
	t.Cleanup(func() {
		server.Close()
		if err := store.Close(); err != nil {
			t.Errorf("store.Close(): %v", err)
		}
	})
	return instance
}

func (a *testApp) request(method, path string, form url.Values) (int, string, http.Header) {
	a.t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequest(method, a.server.URL+path, body)
	if err != nil {
		a.t.Fatalf("http.NewRequest(%s %s): %v", method, path, err)
	}
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		a.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		a.t.Fatalf("read %s %s response: %v", method, path, err)
	}
	return resp.StatusCode, string(data), resp.Header
}

func (a *testApp) csrf(path string) string {
	a.t.Helper()
	status, body, _ := a.request(http.MethodGet, path, nil)
	if status != http.StatusOK {
		a.t.Fatalf("GET %s status = %d, want 200", path, status)
	}
	match := csrfPattern.FindStringSubmatch(body)
	if len(match) != 2 {
		a.t.Fatalf("GET %s did not contain a CSRF token", path)
	}
	return match[1]
}

func (a *testApp) create(tracking tracker.Tracking) {
	a.t.Helper()
	if err := a.store.Create(context.Background(), tracking); err != nil {
		a.t.Fatalf("store.Create(%q): %v", tracking.ID, err)
	}
}

func TestIndexAndStaticAssets(t *testing.T) {
	instance := newTestApp(t)

	status, body, headers := instance.request(http.MethodGet, "/", nil)
	if status != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", status)
	}
	if !strings.Contains(body, "No packages tracked yet") {
		t.Fatalf("empty index does not contain the empty state")
	}
	if got := headers.Get("Content-Security-Policy"); !strings.Contains(got, "default-src 'self'") {
		t.Fatalf("Content-Security-Policy = %q, want a self-only policy", got)
	}
	if got := headers.Get("X-Frame-Options"); got != "DENY" {
		t.Fatalf("X-Frame-Options = %q, want DENY", got)
	}

	for _, path := range []string{"/static/app.js", "/static/app.css", "/static/bootstrap.min.css", "/static/bootstrap.min.js", "/static/favicon.svg"} {
		status, body, headers := instance.request(http.MethodGet, path, nil)
		if status != http.StatusOK || body == "" {
			t.Errorf("GET %s = %d, %d bytes; want 200 and non-empty", path, status, len(body))
		}
		if got := headers.Get("Cache-Control"); got == "" {
			t.Errorf("GET %s has no Cache-Control header", path)
		}
	}
}

func TestCreateValidationDuplicateAndRendering(t *testing.T) {
	instance := newTestApp(t)
	token := instance.csrf("/add")

	status, body, _ := instance.request(http.MethodPost, "/add", url.Values{
		"csrf_token":  {token},
		"provider":    {"usps"},
		"tracking_id": {"9400 111"},
		"description": {""},
	})
	if status != http.StatusUnprocessableEntity {
		t.Fatalf("invalid create status = %d, want 422", status)
	}
	if !strings.Contains(body, "Description is required.") {
		t.Fatalf("invalid create response does not show the field error")
	}
	if !strings.Contains(body, `value="9400 111"`) {
		t.Fatalf("invalid create response does not preserve the submitted ID")
	}

	status, body, _ = instance.request(http.MethodPost, "/add", url.Values{
		"csrf_token":  {token},
		"provider":    {"fedex"},
		"tracking_id": {"9400 111"},
		"description": {`Books <script>alert("x")</script>`},
	})
	if status != http.StatusSeeOther {
		t.Fatalf("valid create status = %d, want 303; body: %s", status, body)
	}

	status, body, _ = instance.request(http.MethodGet, "/?notice=added", nil)
	if status != http.StatusOK {
		t.Fatalf("GET /?notice=added status = %d, want 200", status)
	}
	if !strings.Contains(body, "Tracking added.") {
		t.Fatalf("index does not show the add notice")
	}
	if !strings.Contains(body, "Books &lt;script&gt;") {
		t.Fatalf("description was not HTML-escaped")
	}
	if strings.Contains(body, `Books <script>`) {
		t.Fatalf("description was rendered as raw HTML")
	}
	// html/template escapes "+" as "&#43;" inside URL attributes; the browser
	// decodes it back to the same query value.
	if !strings.Contains(body, "fedex.com/fedextrack/?trknbr=9400&#43;111") {
		t.Fatalf("index does not contain the FedEx tracking URL")
	}

	status, body, _ = instance.request(http.MethodPost, "/add", url.Values{
		"csrf_token":  {token},
		"provider":    {"ups"},
		"tracking_id": {"9400 111"},
		"description": {"Duplicate"},
	})
	if status != http.StatusUnprocessableEntity {
		t.Fatalf("duplicate create status = %d, want 422", status)
	}
	if !strings.Contains(body, "A tracking with this ID already exists.") {
		t.Fatalf("duplicate create response does not show the duplicate error")
	}
	got, err := instance.store.Get(context.Background(), "9400 111")
	if err != nil {
		t.Fatalf("store.Get() after duplicate: %v", err)
	}
	if got.Description != `Books <script>alert("x")</script>` || got.Provider != tracker.ProviderFedEx {
		t.Fatalf("duplicate create modified the original: %+v", got)
	}

	status, body, _ = instance.request(http.MethodPost, "/add", url.Values{
		"csrf_token":  {token},
		"provider":    {"dhl"},
		"tracking_id": {"OTHER"},
		"description": {"Other"},
	})
	if status != http.StatusUnprocessableEntity || !strings.Contains(body, "Choose USPS, UPS, or FedEx.") {
		t.Fatalf("invalid provider response = %d, %q", status, body)
	}
}

func TestEditRenameDuplicateAndMissing(t *testing.T) {
	instance := newTestApp(t)
	instance.create(tracker.Tracking{ID: "OLD ID", Provider: tracker.ProviderUSPS, Description: "Old description"})
	instance.create(tracker.Tracking{ID: "EXISTING", Provider: tracker.ProviderUPS, Description: "Existing"})

	token := instance.csrf("/edit/OLD%20ID")
	status, body, _ := instance.request(http.MethodGet, "/edit/OLD%20ID", nil)
	if status != http.StatusOK || !strings.Contains(body, `value="Old description"`) {
		t.Fatalf("GET edit form = %d, body does not contain current description", status)
	}

	status, body, headers := instance.request(http.MethodPost, "/edit/OLD%20ID", url.Values{
		"csrf_token":  {token},
		"provider":    {"fedex"},
		"tracking_id": {"NEW/ID"},
		"description": {"New description"},
	})
	if status != http.StatusSeeOther || headers.Get("Location") != "/?notice=updated" {
		t.Fatalf("rename status = %d, Location = %q; body = %s", status, headers.Get("Location"), body)
	}
	if _, err := instance.store.Get(context.Background(), "OLD ID"); !errors.Is(err, tracker.ErrNotFound) {
		t.Fatalf("old ID after rename error = %v, want ErrNotFound", err)
	}
	got, err := instance.store.Get(context.Background(), "NEW/ID")
	if err != nil {
		t.Fatalf("Get(new ID) after rename: %v", err)
	}
	if got.Provider != tracker.ProviderFedEx || got.Description != "New description" {
		t.Fatalf("Get(new ID) after rename = %+v", got)
	}

	// IDs are opaque text: an encoded slash must round-trip through the edit
	// route rather than becoming a path separator.
	status, body, _ = instance.request(http.MethodGet, "/edit/NEW%2FID", nil)
	if status != http.StatusOK || !strings.Contains(body, `value="NEW/ID"`) {
		t.Fatalf("GET edit form for an ID containing a slash = %d, body = %s", status, body)
	}
	token = instance.csrf("/edit/NEW%2FID")

	status, body, _ = instance.request(http.MethodPost, "/edit/NEW%2FID", url.Values{
		"csrf_token":  {token},
		"provider":    {"fedex"},
		"tracking_id": {"EXISTING"},
		"description": {"Would overwrite"},
	})
	if status != http.StatusUnprocessableEntity || !strings.Contains(body, "A tracking with this ID already exists.") {
		t.Fatalf("duplicate rename response = %d, %q", status, body)
	}
	if got, err := instance.store.Get(context.Background(), "NEW/ID"); err != nil || got.Description != "New description" {
		t.Fatalf("failed rename changed the original: %+v, %v", got, err)
	}

	status, _, _ = instance.request(http.MethodGet, "/edit/missing", nil)
	if status != http.StatusNotFound {
		t.Fatalf("GET missing edit form status = %d, want 404", status)
	}
}

func TestDeleteRequiresPostAndCSRF(t *testing.T) {
	instance := newTestApp(t)
	instance.create(tracker.Tracking{ID: "DELETE ME", Provider: tracker.ProviderUSPS, Description: "Delete me"})

	token := instance.csrf("/")
	deletePath := "/delete/DELETE%20ME"

	status, _, _ := instance.request(http.MethodPost, deletePath, url.Values{
		"provider": {"usps"},
	})
	if status != http.StatusForbidden {
		t.Fatalf("delete without CSRF status = %d, want 403", status)
	}
	status, _, _ = instance.request(http.MethodPost, deletePath, url.Values{
		"csrf_token": {strings.Repeat("0", 64)},
	})
	if status != http.StatusForbidden {
		t.Fatalf("delete with wrong CSRF status = %d, want 403", status)
	}
	status, _, _ = instance.request(http.MethodGet, deletePath, nil)
	if status != http.StatusMethodNotAllowed {
		t.Fatalf("GET delete status = %d, want 405", status)
	}
	if _, err := instance.store.Get(context.Background(), "DELETE ME"); err != nil {
		t.Fatalf("delete request without a valid POST removed the item: %v", err)
	}

	status, body, headers := instance.request(http.MethodPost, deletePath, url.Values{
		"csrf_token": {token},
	})
	if status != http.StatusSeeOther || headers.Get("Location") != "/?notice=deleted" {
		t.Fatalf("valid delete status = %d, Location = %q; body = %s", status, headers.Get("Location"), body)
	}
	if _, err := instance.store.Get(context.Background(), "DELETE ME"); !errors.Is(err, tracker.ErrNotFound) {
		t.Fatalf("deleted item still exists: %v", err)
	}

	status, _, _ = instance.request(http.MethodPost, deletePath, url.Values{
		"csrf_token": {token},
	})
	if status != http.StatusNotFound {
		t.Fatalf("deleting a missing item status = %d, want 404", status)
	}
}
