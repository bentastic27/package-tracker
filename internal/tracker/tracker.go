// Package tracker contains the package-tracking domain model and storage
// contract shared by the web application.
package tracker

import (
	"context"
	"errors"
	"net/url"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// Provider is a supported parcel carrier.
type Provider string

const (
	ProviderUSPS  Provider = "usps"
	ProviderUPS   Provider = "ups"
	ProviderFedEx Provider = "fedex"
)

// Providers is the stable order used by the tracking form.
var Providers = []Provider{ProviderUSPS, ProviderUPS, ProviderFedEx}

const (
	maxTrackingIDLength  = 128
	maxDescriptionLength = 500
)

// ErrNotFound is returned when a tracking does not exist.
var ErrNotFound = errors.New("tracking not found")

// ErrAlreadyExists is returned when a tracking ID is already in use.
var ErrAlreadyExists = errors.New("tracking already exists")

// Tracking is one parcel being followed.
type Tracking struct {
	ID          string
	Provider    Provider
	Description string
	LastChecked time.Time
}

// FieldErrors maps a form field to a user-facing validation message.
type FieldErrors map[string]string

func (e FieldErrors) Error() string {
	if len(e) == 0 {
		return "tracking validation failed"
	}

	fields := make([]string, 0, len(e))
	for field := range e {
		fields = append(fields, field)
	}
	sort.Strings(fields)

	var message strings.Builder
	message.WriteString("tracking validation failed: ")
	for i, field := range fields {
		if i > 0 {
			message.WriteString("; ")
		}
		message.WriteString(field)
		message.WriteString(": ")
		message.WriteString(e[field])
	}
	return message.String()
}

// Normalize trims accidental surrounding whitespace without hiding internal
// spacing (some carriers include spaces in their tracking numbers).
func (t Tracking) Normalize() Tracking {
	t.ID = strings.TrimSpace(t.ID)
	t.Description = strings.TrimSpace(t.Description)
	return t
}

// Validate returns validation errors keyed by form field.
func (t Tracking) Validate() FieldErrors {
	errs := make(FieldErrors)

	switch {
	case t.ID == "":
		errs["tracking_id"] = "Tracking ID is required."
	case utf8.RuneCountInString(t.ID) > maxTrackingIDLength:
		errs["tracking_id"] = "Tracking ID must be 128 characters or fewer."
	}

	switch {
	case t.Description == "":
		errs["description"] = "Description is required."
	case utf8.RuneCountInString(t.Description) > maxDescriptionLength:
		errs["description"] = "Description must be 500 characters or fewer."
	}

	if !t.Provider.Valid() {
		errs["provider"] = "Choose USPS, UPS, or FedEx."
	}

	return errs
}

// Valid reports whether p is a supported provider.
func (p Provider) Valid() bool {
	switch p {
	case ProviderUSPS, ProviderUPS, ProviderFedEx:
		return true
	default:
		return false
	}
}

// Label is the display name for a provider.
func (p Provider) Label() string {
	switch p {
	case ProviderUSPS:
		return "USPS"
	case ProviderUPS:
		return "UPS"
	case ProviderFedEx:
		return "FedEx"
	default:
		return string(p)
	}
}

// TrackingURL returns the carrier's public tracking page for id.
func (p Provider) TrackingURL(id string) string {
	escaped := url.QueryEscape(id)
	switch p {
	case ProviderUSPS:
		return "https://tools.usps.com/go/TrackConfirmAction?qtc_tLabels1=" + escaped
	case ProviderUPS:
		return "https://www.ups.com/track?trackNums=" + escaped
	case ProviderFedEx:
		return "https://www.fedex.com/fedextrack/?trknbr=" + escaped
	default:
		return ""
	}
}

// Store is the persistence boundary. The web layer only depends on this
// interface, so an alternative backend does not require handler changes.
type Store interface {
	List(ctx context.Context) ([]Tracking, error)
	Get(ctx context.Context, id string) (Tracking, error)
	Create(ctx context.Context, tracking Tracking) error
	Update(ctx context.Context, originalID string, tracking Tracking) error
	Delete(ctx context.Context, id string) error
	Ping(ctx context.Context) error
	Close() error
}
