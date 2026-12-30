package media

import (
	"testing"
	"time"
)

func TestSleepClock(t *testing.T) {
	t.Setenv("TZ", "America/Los_Angeles")
	t.Setenv(layoutEnv, "")
	t.Setenv("RCAM_DATETIME_FORMAT", "")
	clock, err := clockFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	winter := time.Date(2026, 12, 30, 3, 3, 2, 0, time.UTC)
	summer := time.Date(2026, 7, 1, 2, 1, 5, 0, time.UTC)
	if got := clock.subtitle(winter); got != "SINCE 2026-12-29 19:03:02" {
		t.Fatal(got)
	}
	if got := clock.subtitle(summer); got != "SINCE 2026-06-30 19:01:05" {
		t.Fatal(got)
	}
	if got := clock.subtitle(time.Time{}); got != "" {
		t.Fatal("fabricated a cold start time")
	}
	t.Setenv(layoutEnv, "%a, %b %d, %Y %I:%M:%S %p %Z (%z)")
	clock, err = clockFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if got := clock.subtitle(winter); got != "SINCE Tue, Dec 29, 2026 07:03:02 PM PST (-0800)" {
		t.Fatal(got)
	}
	if got := clock.subtitle(summer); got != "SINCE Tue, Jun 30, 2026 07:01:05 PM PDT (-0700)" {
		t.Fatal(got)
	}
	t.Setenv("TZ", "Asia/Kathmandu")
	t.Setenv(layoutEnv, "%F %R %z")
	clock, err = clockFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if got := clock.subtitle(winter); got != "SINCE 2026-12-30 08:48 +0545" {
		t.Fatal(got)
	}
}

func TestEmulatedClockFormat(t *testing.T) {
	t.Setenv("TZ", "UTC")
	t.Setenv("RCAM_DATETIME_FORMAT", "%m/%d/%Y %r %Z")
	at := time.Date(2026, 12, 30, 3, 3, 2, 0, time.UTC)
	for key, want := range map[string]string{
		"":   "SINCE 12/30/2026 03:03:02 AM UTC",
		"%T": "SINCE 03:03:02",
	} {
		t.Setenv(layoutEnv, key)
		clock, err := clockFromEnv()
		if err != nil {
			t.Fatal(err)
		}
		if got := clock.subtitle(at); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
}

func TestInvalidSleepClock(t *testing.T) {
	t.Setenv("TZ", "Not/AZone")
	if ValidateClock() == nil {
		t.Fatal("invalid zone accepted")
	}
	t.Setenv("TZ", "UTC")
	for _, f := range []string{"%Q", "%", "%F\n%R", "YYYY-MM-DD", "%%"} {
		t.Setenv(layoutEnv, f)
		if ValidateClock() == nil {
			t.Fatalf("invalid format accepted %q", f)
		}
	}
}
