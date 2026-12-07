package githubx

// R-30 support: Transient tells a requeueable GitHub failure (5xx, 429, or a
// recognised secondary rate limit) from a permanent refusal.

import (
	"errors"
	"fmt"
	"net/http"
	"testing"
)

func TestErrorTransient(t *testing.T) {
	cases := []struct {
		name string
		err  *Error
		want bool
	}{
		{"500", &Error{Status: http.StatusInternalServerError}, true},
		{"502", &Error{Status: http.StatusBadGateway}, true},
		{"503", &Error{Status: http.StatusServiceUnavailable}, true},
		{"429", &Error{Status: http.StatusTooManyRequests}, true},
		{"403 secondary rate limit", &Error{Status: http.StatusForbidden, RateLimited: true}, true},
		{"plain 403", &Error{Status: http.StatusForbidden}, false},
		{"404", &Error{Status: http.StatusNotFound}, false},
		{"422", &Error{Status: http.StatusUnprocessableEntity}, false},
		{"nil", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.err.Transient(); got != tc.want {
				t.Fatalf("Transient() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestErrorTransientThroughWrapping(t *testing.T) {
	var apiErr *Error
	err := fmt.Errorf("fetch pull request: %w", &Error{Status: http.StatusBadGateway})
	if !errors.As(err, &apiErr) || !apiErr.Transient() {
		t.Fatalf("a wrapped 502 was not recognised as transient: %v", err)
	}
}
