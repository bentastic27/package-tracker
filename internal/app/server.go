// Package app contains the HTTP handlers and embedded web assets.
package app

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"runtime/debug"
	"time"

	"github.com/bentastic27/package-tracker/internal/tracker"
)

const (
	csrfCookieName   = "package_tracker_csrf"
	csrfFieldName    = "csrf_token"
	maxFormBytes     = 64 << 10
	readinessTimeout = 2 * time.Second
)

//go:embed templates/*.html static/*
var embeddedAssets embed.FS

var notices = map[string]string{
	"added":   "Tracking added.",
	"updated": "Tracking updated.",
	"deleted": "Tracking deleted.",
}

var pageNames = []string{"index", "form"}

// Options configures the HTTP application.
type Options struct {
	CSRFSecret    []byte
	SecureCookies bool
	Logger        *slog.Logger
}

// Server serves the package-tracker pages.
type Server struct {
	store         tracker.Store
	pages         map[string]*template.Template
	csrfSecret    []byte
	secureCookies bool
	logger        *slog.Logger
	staticFS      fs.FS
}

// New builds a Server from an already-opened store.
func New(store tracker.Store, options Options) (*Server, error) {
	if store == nil {
		return nil, errors.New("app: store is nil")
	}
	if len(options.CSRFSecret) == 0 {
		return nil, errors.New("app: CSRF secret is empty")
	}
	logger := options.Logger
	if logger == nil {
		logger = slog.Default()
	}

	staticFS, err := fs.Sub(embeddedAssets, "static")
	if err != nil {
		return nil, fmt.Errorf("app: embedded static files: %w", err)
	}

	server := &Server{
		store:         store,
		pages:         make(map[string]*template.Template, len(pageNames)),
		csrfSecret:    append([]byte(nil), options.CSRFSecret...),
		secureCookies: options.SecureCookies,
		logger:        logger,
		staticFS:      staticFS,
	}

	for _, name := range pageNames {
		parsed, err := parsePage(name)
		if err != nil {
			return nil, err
		}
		server.pages[name] = parsed
	}
	return server, nil
}

func parsePage(name string) (*template.Template, error) {
	parsed, err := template.New("base.html").
		Funcs(template.FuncMap{"queryEscape": url.QueryEscape}).
		ParseFS(embeddedAssets, "templates/base.html", "templates/"+name+".html")
	if err != nil {
		return nil, fmt.Errorf("app: parse %s page: %w", name, err)
	}
	return parsed, nil
}

// Handler returns the complete HTTP handler, including middleware.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.index)
	mux.HandleFunc("GET /add", s.addForm)
	mux.HandleFunc("POST /add", s.create)
	mux.HandleFunc("GET /edit", s.editForm)
	mux.HandleFunc("POST /edit", s.update)
	mux.HandleFunc("POST /delete", s.delete)
	mux.HandleFunc("GET /healthz", s.healthz)
	mux.HandleFunc("GET /readyz", s.readyz)

	staticHandler := http.StripPrefix("/static/", http.FileServer(http.FS(s.staticFS)))
	mux.Handle("GET /static/{file}", cacheStatic(staticHandler))

	var handler http.Handler = mux
	handler = s.securityHeaders(handler)
	handler = s.recoverPanic(handler)
	handler = s.logRequests(handler)
	return handler
}

type pageMeta struct {
	Section string
	CSRF    string
	Notice  string
}

type indexPage struct {
	pageMeta
	Trackings []tracker.Tracking
}

func (s *Server) index(w http.ResponseWriter, r *http.Request) {
	trackings, err := s.store.List(r.Context())
	if err != nil {
		s.internalError(w, r, "list trackings", err)
		return
	}
	token, err := s.ensureCSRF(w, r)
	if err != nil {
		s.internalError(w, r, "create CSRF token", err)
		return
	}

	s.render(w, http.StatusOK, "index", indexPage{
		pageMeta: pageMeta{
			Section: "index",
			CSRF:    token,
			Notice:  notices[r.URL.Query().Get("notice")],
		},
		Trackings: trackings,
	})
}

type formPage struct {
	pageMeta
	Heading     string
	SubmitLabel string
	Action      string
	Tracking    tracker.Tracking
	Providers   []tracker.Provider
	Errors      tracker.FieldErrors
}

func (s *Server) addForm(w http.ResponseWriter, r *http.Request) {
	s.renderForm(w, r, "", tracker.Tracking{Provider: tracker.ProviderUSPS}, nil, http.StatusOK)
}

func (s *Server) editForm(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get("id")
	if id == "" {
		http.NotFound(w, r)
		return
	}
	tracking, err := s.store.Get(r.Context(), id)
	if errors.Is(err, tracker.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.internalError(w, r, "load tracking", err)
		return
	}
	s.renderForm(w, r, id, tracking, nil, http.StatusOK)
}

func (s *Server) create(w http.ResponseWriter, r *http.Request) {
	if !s.acceptPost(w, r) {
		return
	}

	tracking := trackingFromForm(r)
	if errs := tracking.Validate(); len(errs) > 0 {
		s.renderForm(w, r, "", tracking, errs, http.StatusUnprocessableEntity)
		return
	}

	switch err := s.store.Create(r.Context(), tracking); {
	case err == nil:
		http.Redirect(w, r, "/?notice=added", http.StatusSeeOther)
	case errors.Is(err, tracker.ErrAlreadyExists):
		s.renderForm(w, r, "", tracking, tracker.FieldErrors{
			"tracking_id": "A tracking with this ID already exists.",
		}, http.StatusUnprocessableEntity)
	default:
		s.internalError(w, r, "create tracking", err)
	}
}

func (s *Server) update(w http.ResponseWriter, r *http.Request) {
	if !s.acceptPost(w, r) {
		return
	}

	originalID := r.URL.Query().Get("id")
	if originalID == "" {
		http.NotFound(w, r)
		return
	}
	tracking := trackingFromForm(r)
	if errs := tracking.Validate(); len(errs) > 0 {
		s.renderForm(w, r, originalID, tracking, errs, http.StatusUnprocessableEntity)
		return
	}

	switch err := s.store.Update(r.Context(), originalID, tracking); {
	case err == nil:
		http.Redirect(w, r, "/?notice=updated", http.StatusSeeOther)
	case errors.Is(err, tracker.ErrAlreadyExists):
		s.renderForm(w, r, originalID, tracking, tracker.FieldErrors{
			"tracking_id": "A tracking with this ID already exists.",
		}, http.StatusUnprocessableEntity)
	case errors.Is(err, tracker.ErrNotFound):
		http.NotFound(w, r)
	default:
		s.internalError(w, r, "update tracking", err)
	}
}

func (s *Server) delete(w http.ResponseWriter, r *http.Request) {
	if !s.acceptPost(w, r) {
		return
	}

	id := r.URL.Query().Get("id")
	if id == "" {
		http.NotFound(w, r)
		return
	}
	err := s.store.Delete(r.Context(), id)
	if errors.Is(err, tracker.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		s.internalError(w, r, "delete tracking", err)
		return
	}
	http.Redirect(w, r, "/?notice=deleted", http.StatusSeeOther)
}

func (s *Server) healthz(w http.ResponseWriter, _ *http.Request) {
	writeProbeOK(w)
}

func (s *Server) readyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), readinessTimeout)
	defer cancel()
	if err := s.store.Ping(ctx); err != nil {
		s.logger.Warn("readiness check failed", "error", err)
		http.Error(w, "not ready", http.StatusServiceUnavailable)
		return
	}
	writeProbeOK(w)
}

func writeProbeOK(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok\n"))
}

func trackingFromForm(r *http.Request) tracker.Tracking {
	return tracker.Tracking{
		ID:          r.PostForm.Get("tracking_id"),
		Provider:    tracker.Provider(r.PostForm.Get("provider")),
		Description: r.PostForm.Get("description"),
	}.Normalize()
}

func (s *Server) renderForm(
	w http.ResponseWriter,
	r *http.Request,
	originalID string,
	tracking tracker.Tracking,
	errs tracker.FieldErrors,
	status int,
) {
	token, err := s.ensureCSRF(w, r)
	if err != nil {
		s.internalError(w, r, "create CSRF token", err)
		return
	}

	section := "add"
	if originalID != "" {
		section = "edit"
	}

	page := formPage{
		pageMeta: pageMeta{
			Section: section,
			CSRF:    token,
		},
		Heading:     "Add Tracking",
		SubmitLabel: "Add Tracking",
		Action:      "/add",
		Tracking:    tracking,
		Providers:   tracker.Providers,
		Errors:      errs,
	}
	if originalID != "" {
		page.Heading = "Edit Tracking"
		page.SubmitLabel = "Save Changes"
		page.Action = "/edit?id=" + url.QueryEscape(originalID)
	}
	s.render(w, status, "form", page)
}

// acceptPost enforces the body limit, parses an urlencoded form, and validates
// the CSRF token before any handler acts on the request.
func (s *Server) acceptPost(w http.ResponseWriter, r *http.Request) bool {
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
	if err := r.ParseForm(); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "Request body is too large.", http.StatusRequestEntityTooLarge)
		} else {
			http.Error(w, "Invalid form submission.", http.StatusBadRequest)
		}
		return false
	}

	cookie, err := r.Cookie(csrfCookieName)
	if err != nil || !validCSRFCookie(cookie.Value) {
		s.csrfFailure(w)
		return false
	}
	expected := s.csrfToken(cookie.Value)
	provided := r.PostForm.Get(csrfFieldName)
	if subtle.ConstantTimeCompare([]byte(provided), []byte(expected)) != 1 {
		s.csrfFailure(w)
		return false
	}
	return true
}

func (s *Server) csrfFailure(w http.ResponseWriter) {
	http.Error(w, "Invalid or expired form token. Reload the page and try again.", http.StatusForbidden)
}

// ensureCSRF returns the hidden-field token for the browser's CSRF cookie,
// creating the cookie when it is absent or malformed.
func (s *Server) ensureCSRF(w http.ResponseWriter, r *http.Request) (string, error) {
	if cookie, err := r.Cookie(csrfCookieName); err == nil && validCSRFCookie(cookie.Value) {
		return s.csrfToken(cookie.Value), nil
	}

	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		return "", fmt.Errorf("generate CSRF cookie: %w", err)
	}
	value := hex.EncodeToString(random)
	http.SetCookie(w, &http.Cookie{
		Name:     csrfCookieName,
		Value:    value,
		Path:     "/",
		MaxAge:   30 * 24 * 60 * 60,
		HttpOnly: true,
		Secure:   s.secureCookies,
		SameSite: http.SameSiteLaxMode,
	})
	return s.csrfToken(value), nil
}

func validCSRFCookie(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == 32
}

func (s *Server) csrfToken(cookieValue string) string {
	mac := hmac.New(sha256.New, s.csrfSecret)
	_, _ = mac.Write([]byte(cookieValue))
	return hex.EncodeToString(mac.Sum(nil))
}

func (s *Server) render(w http.ResponseWriter, status int, pageName string, data any) {
	page, ok := s.pages[pageName]
	if !ok {
		s.logger.Error("render unknown page", "page", pageName)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	var body bytes.Buffer
	if err := page.ExecuteTemplate(&body, "base.html", data); err != nil {
		s.logger.Error("render page", "page", pageName, "error", err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(body.Bytes())
}

func (s *Server) internalError(w http.ResponseWriter, r *http.Request, operation string, err error) {
	s.logger.Error(operation, "method", r.Method, "path", r.URL.Path, "error", err)
	http.Error(w, "Internal Server Error", http.StatusInternalServerError)
}

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers := w.Header()
		headers.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data:; base-uri 'self'; form-action 'self'; frame-ancestors 'none'")
		headers.Set("Referrer-Policy", "same-origin")
		headers.Set("X-Content-Type-Options", "nosniff")
		headers.Set("X-Frame-Options", "DENY")
		// Responses may contain per-session CSRF tokens or set a CSRF cookie.
		// cacheStatic overrides this for successfully served static assets.
		headers.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

func (s *Server) recoverPanic(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if recovered := recover(); recovered != nil {
				if recovered == http.ErrAbortHandler {
					panic(recovered)
				}
				s.logger.Error("panic serving request", "method", r.Method, "path", r.URL.Path,
					"panic", recovered, "stack", string(debug.Stack()))
				http.Error(w, "Internal Server Error", http.StatusInternalServerError)
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Kubernetes probes would otherwise generate thousands of log lines a day.
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
			next.ServeHTTP(w, r)
			return
		}

		started := time.Now()
		response := &statusWriter{ResponseWriter: w}
		next.ServeHTTP(response, r)
		status := response.status
		if status == 0 {
			status = http.StatusOK
		}
		s.logger.Info("request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", status,
			"duration", time.Since(started),
		)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	if w.status != 0 {
		return
	}
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (w *statusWriter) Write(body []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(body)
}

func (w *statusWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func cacheStatic(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(&staticCacheWriter{ResponseWriter: w}, r)
	})
}

// staticCacheWriter adds a public cache header only to successful static
// responses. Missing files must not be cached by proxies as if they existed.
type staticCacheWriter struct {
	http.ResponseWriter
	wroteHeader bool
}

func (w *staticCacheWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	if (status >= http.StatusOK && status < http.StatusMultipleChoices) || status == http.StatusNotModified {
		w.Header().Set("Cache-Control", "public, max-age=3600")
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *staticCacheWriter) Write(body []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(body)
}

func (w *staticCacheWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}
