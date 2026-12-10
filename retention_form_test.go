package main

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestDaysFromForm(t *testing.T) {
	for _, tc := range []struct {
		value, unit string
		want        int64
	}{
		{"3", "days", 3}, {"3", "months", 90}, {"2", "years", 730},
		{"", "months", 0}, {"-4", "days", 0}, {"x", "years", 0},
	} {
		body := url.Values{"value": {tc.value}, "unit": {tc.unit}}.Encode()
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/", strings.NewReader(body))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if got := daysFromForm(r); got != tc.want {
			t.Errorf("%q %s = %d, want %d", tc.value, tc.unit, got, tc.want)
		}
	}
}
