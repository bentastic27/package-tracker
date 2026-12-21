package tracker

import (
	"strings"
	"testing"
)

func TestNormalizeAndValidate(t *testing.T) {
	tracking := Tracking{
		ID:          "  1Z999  ",
		Provider:    ProviderUPS,
		Description: "  A parcel  ",
	}.Normalize()
	if tracking.ID != "1Z999" || tracking.Description != "A parcel" {
		t.Fatalf("Normalize() = %+v", tracking)
	}
	if errs := tracking.Validate(); len(errs) != 0 {
		t.Fatalf("Validate() = %v, want no errors", errs)
	}

	invalid := Tracking{ID: strings.Repeat("x", maxTrackingIDLength+1), Provider: "dhl", Description: ""}
	errs := invalid.Validate()
	for _, field := range []string{"tracking_id", "provider", "description"} {
		if errs[field] == "" {
			t.Errorf("Validate() missing %s error", field)
		}
	}
}

func TestTrackingURLsUseEscapedIDs(t *testing.T) {
	cases := []struct {
		provider Provider
		want     string
	}{
		{ProviderUSPS, "https://tools.usps.com/go/TrackConfirmAction?qtc_tLabels1=A+B%2FC"},
		{ProviderUPS, "https://www.ups.com/track?trackNums=A+B%2FC"},
		{ProviderFedEx, "https://www.fedex.com/fedextrack/?trknbr=A+B%2FC"},
	}
	for _, tc := range cases {
		if got := tc.provider.TrackingURL("A B/C"); got != tc.want {
			t.Errorf("%s TrackingURL() = %q, want %q", tc.provider, got, tc.want)
		}
	}
	if got := Provider("dhl").TrackingURL("A"); got != "" {
		t.Errorf("unknown provider TrackingURL() = %q, want empty", got)
	}
}

func TestFieldErrorsErrorIsDeterministicAndDetailed(t *testing.T) {
	errs := FieldErrors{
		"tracking_id": "Tracking ID is required.",
		"provider":    "Choose USPS, UPS, or FedEx.",
		"description": "Description is required.",
	}
	want := "tracking validation failed: description: Description is required.; " +
		"provider: Choose USPS, UPS, or FedEx.; tracking_id: Tracking ID is required."
	for range 10 {
		if got := errs.Error(); got != want {
			t.Fatalf("Error() = %q, want %q", got, want)
		}
	}
	if got := (FieldErrors{}).Error(); got != "tracking validation failed" {
		t.Fatalf("empty Error() = %q, want fallback message", got)
	}
}
