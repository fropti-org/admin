package adminapi

import (
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestCalendarUntil(t *testing.T) {
	for _, tc := range []struct{ start, plan, end string }{
		{"2024-01-31T12:34:56Z", "calendar_month", "2024-02-29T12:34:56Z"},
		{"2025-01-31T12:34:56Z", "calendar_month", "2025-02-28T12:34:56Z"},
		{"2024-02-29T12:34:56Z", "year", "2025-02-28T12:34:56Z"},
		{"2024-11-30T12:34:56Z", "three_months", "2025-02-28T12:34:56Z"},
		{"2024-12-01T12:34:56Z", "calendar_month", "2025-01-01T12:34:56Z"},
	} {
		start, _ := time.Parse(time.RFC3339, tc.start)
		if got := calendarUntil(start, tc.plan).Format(time.RFC3339); got != tc.end {
			t.Errorf("%s + %s = %s, want %s", tc.start, tc.plan, got, tc.end)
		}
	}
}

func TestEffectivePremiumBoundary(t *testing.T) {
	start := time.Date(2024, 1, 31, 0, 0, 0, 0, time.UTC)
	end := calendarUntil(start, "calendar_month")
	p := premiumStatus{Status: "premium_active", From: &start, Until: &end, Updated: start}
	if got := effectivePremium(p, end.Add(-time.Microsecond)); got.Status != "premium_active" {
		t.Fatalf("premature expiration: %+v", got)
	}
	if got := effectivePremium(p, end); got.Status != "expired" || got.From != nil || got.Until != nil || !got.Updated.Equal(end) {
		t.Fatalf("incorrect expiration: %+v", got)
	}
}

func TestStrictRequestFields(t *testing.T) {
	for input, valid := range map[string]bool{
		`{"body":"текст"}`: true, `{"body":"text","kind":"admin_reply"}`: true,
		`{"body":null}`: false, `{"body":1}`: false, `{"body":"x","body":"y"}`: false,
		`{"Body":"x"}`: false, `{"body":"x","extra":"y"}`: false, `{"body":"x"}{}`: false,
		`[]`: false, `null`: false, `{}`: false,
	} {
		r := httptest.NewRequest("POST", "/", strings.NewReader(input))
		_, err := fields(httptest.NewRecorder(), r, []string{"body"}, []string{"kind"})
		if (err == nil) != valid {
			t.Errorf("%q: %v; valid=%v", input, err, valid)
		}
	}
}

func TestCursorRoundTripAndRejection(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	p := makePage([]string{"first", "second"}, 1, "users", func(s string) cursor { return cursor{When: now, Key: s, Priority: true} })
	if len(p.Items) != 1 || p.Next == nil {
		t.Fatalf("bad page: %+v", p)
	}
	path := "/?limit=1&cursor=" + url.QueryEscape(*p.Next)
	_, limit, c, err := parsePage(httptest.NewRequest("GET", path, nil), "users")
	if err != nil || limit != 1 || c.Key != "first" || !c.When.Equal(now) || !c.Priority {
		t.Fatalf("bad cursor: %+v %v", c, err)
	}
	for _, path := range []string{path, "/?limit=0", "/?limit=101", "/?limit=1&limit=2", "/?cursor=", "/?cursor=broken"} {
		if _, _, _, err := parsePage(httptest.NewRequest("GET", path, nil), "tickets"); err != invalid {
			t.Errorf("accepted %s: %v", path, err)
		}
	}
}

func TestProxyAddressOnlyFromTrustedPeer(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.Header.Set("X-Forwarded-For", "198.51.100.9")
	r.RemoteAddr = "10.0.0.1:1234"
	if got := clientIP(r, false).String(); got != "10.0.0.1" {
		t.Fatal(got)
	}
	if got := clientIP(r, true).String(); got != "198.51.100.9" {
		t.Fatal(got)
	}
	r.RemoteAddr = "198.51.100.1:1234"
	if got := clientIP(r, true).String(); got != "198.51.100.1" {
		t.Fatal(got)
	}
}
