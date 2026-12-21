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
	"sync"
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

func editPath(id string) string {
	return "/edit?id=" + url.QueryEscape(id)
}

func deletePath(id string) string {
	return "/delete?id=" + url.QueryEscape(id)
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
	if got := headers.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control on index = %q, want no-store", got)
	}

	for _, path := range []string{"/static/app.js", "/static/app.css", "/static/bootstrap.min.css", "/static/bootstrap.min.js", "/static/favicon.svg"} {
		status, body, headers := instance.request(http.MethodGet, path, nil)
		if status != http.StatusOK || body == "" {
			t.Errorf("GET %s = %d, %d bytes; want 200 and non-empty", path, status, len(body))
		}
		if got := headers.Get("Cache-Control"); got != "public, max-age=3600" {
			t.Errorf("GET %s Cache-Control = %q, want public, max-age=3600", path, got)
		}
	}

	status, _, headers = instance.request(http.MethodGet, "/static/missing.js", nil)
	if status != http.StatusNotFound {
		t.Fatalf("GET missing static file = %d, want 404", status)
	}
	if got := headers.Get("Cache-Control"); strings.Contains(got, "public") {
		t.Fatalf("missing static file Cache-Control = %q, must not be publicly cacheable", got)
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

	token := instance.csrf(editPath("OLD ID"))
	status, body, _ := instance.request(http.MethodGet, editPath("OLD ID"), nil)
	if status != http.StatusOK || !strings.Contains(body, `value="Old description"`) {
		t.Fatalf("GET edit form = %d, body does not contain current description", status)
	}

	status, body, headers := instance.request(http.MethodPost, editPath("OLD ID"), url.Values{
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

	// IDs are opaque text: a slash must round-trip through the edit route
	// rather than becoming a path separator.
	status, body, _ = instance.request(http.MethodGet, editPath("NEW/ID"), nil)
	if status != http.StatusOK || !strings.Contains(body, `value="NEW/ID"`) {
		t.Fatalf("GET edit form for an ID containing a slash = %d, body = %s", status, body)
	}
	token = instance.csrf(editPath("NEW/ID"))

	status, body, _ = instance.request(http.MethodPost, editPath("NEW/ID"), url.Values{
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

	status, _, _ = instance.request(http.MethodGet, editPath("missing"), nil)
	if status != http.StatusNotFound {
		t.Fatalf("GET missing edit form status = %d, want 404", status)
	}
	status, _, _ = instance.request(http.MethodGet, "/edit", nil)
	if status != http.StatusNotFound {
		t.Fatalf("GET edit form without an ID status = %d, want 404", status)
	}
}

func TestDeleteRequiresPostAndCSRF(t *testing.T) {
	instance := newTestApp(t)
	instance.create(tracker.Tracking{ID: "DELETE ME", Provider: tracker.ProviderUSPS, Description: "Delete me"})

	token := instance.csrf("/")
	deleteTarget := deletePath("DELETE ME")

	status, _, _ := instance.request(http.MethodPost, deleteTarget, url.Values{
		"provider": {"usps"},
	})
	if status != http.StatusForbidden {
		t.Fatalf("delete without CSRF status = %d, want 403", status)
	}
	status, _, _ = instance.request(http.MethodPost, deleteTarget, url.Values{
		"csrf_token": {strings.Repeat("0", 64)},
	})
	if status != http.StatusForbidden {
		t.Fatalf("delete with wrong CSRF status = %d, want 403", status)
	}
	status, _, _ = instance.request(http.MethodGet, deleteTarget, nil)
	if status != http.StatusMethodNotAllowed {
		t.Fatalf("GET delete status = %d, want 405", status)
	}
	if _, err := instance.store.Get(context.Background(), "DELETE ME"); err != nil {
		t.Fatalf("delete request without a valid POST removed the item: %v", err)
	}

	status, body, headers := instance.request(http.MethodPost, deleteTarget, url.Values{
		"csrf_token": {token},
	})
	if status != http.StatusSeeOther || headers.Get("Location") != "/?notice=deleted" {
		t.Fatalf("valid delete status = %d, Location = %q; body = %s", status, headers.Get("Location"), body)
	}
	if _, err := instance.store.Get(context.Background(), "DELETE ME"); !errors.Is(err, tracker.ErrNotFound) {
		t.Fatalf("deleted item still exists: %v", err)
	}

	status, _, _ = instance.request(http.MethodPost, deleteTarget, url.Values{
		"csrf_token": {token},
	})
	if status != http.StatusNotFound {
		t.Fatalf("deleting a missing item status = %d, want 404", status)
	}
}

func TestNavigationHighlightsAddOnlyOnAddPage(t *testing.T) {
	instance := newTestApp(t)
	instance.create(tracker.Tracking{
		ID: "NAV", Provider: tracker.ProviderUSPS, Description: "Navigation",
	})

	const (
		activeAdd     = `<a class="nav-link active" href="/add" aria-current="page">Add</a>`
		inactiveAdd   = `<a class="nav-link" href="/add">Add</a>`
		inactiveIndex = `<a class="nav-link" href="/">Trackings</a>`
	)

	status, body, headers := instance.request(http.MethodGet, "/add", nil)
	if status != http.StatusOK || !strings.Contains(body, activeAdd) {
		t.Fatalf("GET /add status = %d, body does not mark Add as the current page", status)
	}
	if got := headers.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control on add form = %q, want no-store", got)
	}

	status, body, headers = instance.request(http.MethodGet, editPath("NAV"), nil)
	if status != http.StatusOK {
		t.Fatalf("GET edit form status = %d, want 200", status)
	}
	if strings.Contains(body, activeAdd) || !strings.Contains(body, inactiveAdd) {
		t.Fatal("edit form highlights Add as the active page")
	}
	if !strings.Contains(body, inactiveIndex) {
		t.Fatal("edit form does not leave Trackings inactive")
	}
	if got := headers.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control on edit form = %q, want no-store", got)
	}
}

func TestOpaqueTrackingIDsUseQueryParameters(t *testing.T) {
	for _, tc := range []struct {
		name string
		id   string
	}{
		{name: "dot", id: "."},
		{name: "dot-dot", id: ".."},
		{name: "slash", id: "NEW/ID"},
		{name: "query-special", id: "A?B#C"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			instance := newTestApp(t)
			instance.create(tracker.Tracking{
				ID: tc.id, Provider: tracker.ProviderUPS, Description: "Original",
			})

			status, body, _ := instance.request(http.MethodGet, editPath(tc.id), nil)
			if status != http.StatusOK || !strings.Contains(body, `value="Original"`) {
				t.Fatalf("GET edit form for %q = %d", tc.id, status)
			}

			token := instance.csrf(editPath(tc.id))
			status, body, _ = instance.request(http.MethodPost, editPath(tc.id), url.Values{
				"csrf_token":  {token},
				"provider":    {"fedex"},
				"tracking_id": {tc.id},
				"description": {"Edited"},
			})
			if status != http.StatusSeeOther {
				t.Fatalf("POST edit for %q = %d, want 303; body = %s", tc.id, status, body)
			}
			got, err := instance.store.Get(context.Background(), tc.id)
			if err != nil || got.Description != "Edited" || got.Provider != tracker.ProviderFedEx {
				t.Fatalf("tracking %q after edit = %+v, %v", tc.id, got, err)
			}

			status, body, _ = instance.request(http.MethodGet, "/", nil)
			if status != http.StatusOK || !strings.Contains(body, "/edit?id=") {
				t.Fatalf("index for %q does not use query-parameter edit links", tc.id)
			}
			if strings.Contains(body, `href="/edit/`) {
				t.Fatalf("index for %q still uses path-segment edit links", tc.id)
			}

			token = instance.csrf("/")
			status, body, _ = instance.request(http.MethodPost, deletePath(tc.id), url.Values{
				"csrf_token": {token},
			})
			if status != http.StatusSeeOther {
				t.Fatalf("POST delete for %q = %d, want 303; body = %s", tc.id, status, body)
			}
			if _, err := instance.store.Get(context.Background(), tc.id); !errors.Is(err, tracker.ErrNotFound) {
				t.Fatalf("tracking %q still exists after delete: %v", tc.id, err)
			}
		})
	}
}

type probeStore struct {
	tracker.Store
	mu      sync.Mutex
	pingErr error
	pings   int
}

func (s *probeStore) Ping(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pings++
	return s.pingErr
}

func (s *probeStore) setPingError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pingErr = err
}

func (s *probeStore) pingCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pings
}

type lockedBuffer struct {
	mu      sync.Mutex
	builder strings.Builder
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.builder.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.builder.String()
}

func TestHealthAndReadinessProbes(t *testing.T) {
	store := &probeStore{pingErr: errors.New("database unavailable")}
	logs := &lockedBuffer{}
	handler, err := app.New(store, app.Options{
		CSRFSecret: []byte("test-secret-that-is-not-used-in-production"),
		Logger:     slog.New(slog.NewTextHandler(logs, nil)),
	})
	if err != nil {
		t.Fatalf("app.New(): %v", err)
	}
	server := httptest.NewServer(handler.Handler())
	defer server.Close()

	get := func(path string) (int, string, http.Header) {
		t.Helper()
		resp, err := server.Client().Get(server.URL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read GET %s response: %v", path, err)
		}
		return resp.StatusCode, string(body), resp.Header
	}

	status, body, headers := get("/healthz")
	if status != http.StatusOK || body != "ok\n" {
		t.Fatalf("GET /healthz = %d, %q; want 200 and ok", status, body)
	}
	if headers.Get("Set-Cookie") != "" {
		t.Fatal("GET /healthz set a cookie")
	}
	if store.pingCount() != 0 {
		t.Fatal("GET /healthz touched the store")
	}

	status, body, headers = get("/readyz")
	if status != http.StatusServiceUnavailable || !strings.Contains(body, "not ready") {
		t.Fatalf("GET /readyz with failing store = %d, %q; want 503", status, body)
	}
	if headers.Get("Set-Cookie") != "" {
		t.Fatal("GET /readyz set a cookie")
	}
	if store.pingCount() != 1 {
		t.Fatalf("readyz ping count = %d, want 1", store.pingCount())
	}

	store.setPingError(nil)
	status, body, _ = get("/readyz")
	if status != http.StatusOK || body != "ok\n" {
		t.Fatalf("GET /readyz with healthy store = %d, %q; want 200 and ok", status, body)
	}
	if store.pingCount() != 2 {
		t.Fatalf("readyz ping count = %d, want 2", store.pingCount())
	}

	// A non-probe request is still access-logged, while probe requests are not.
	status, _, _ = get("/static/app.js")
	if status != http.StatusOK {
		t.Fatalf("GET /static/app.js status = %d, want 200", status)
	}
	logged := logs.String()
	if strings.Contains(logged, "/healthz") || strings.Contains(logged, "/readyz") {
		t.Fatalf("probe requests were access-logged:\n%s", logged)
	}
	if !strings.Contains(logged, "path=/static/app.js") {
		t.Fatalf("regular requests are missing from access logs:\n%s", logged)
	}
}
