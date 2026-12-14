package domain

import (
	"testing"
	"time"
)

// A consent the person did not finish before its link lapsed can no longer be
// completed: the broker refuses its callback (GetPending reads only unexpired
// pending rows). Reported as pending, callers kept waiting on it and never
// asked again (a caller may reuse a pending consent until it ends).
func TestAPendingConsentPastItsLinkIsExpired(t *testing.T) {
	now := time.Date(2026, 12, 14, 19, 0, 0, 0, time.UTC)
	cases := []struct {
		status  string
		expires time.Time
		want    string
	}{
		{"pending", now.Add(time.Minute), "pending"},
		{"pending", now.Add(-time.Second), "expired"},
		{"pending", time.Time{}, "pending"},
		{"active", now.Add(-time.Hour), "active"},
		{"failed", now.Add(-time.Hour), "failed"},
	}
	for _, c := range cases {
		got := Connection{Status: c.status, ExpiresAt: c.expires}.StatusAt(now)
		if got != c.want {
			t.Errorf("%s expiring %v: got %q, want %q", c.status, c.expires, got, c.want)
		}
	}
}
