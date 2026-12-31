package emtl

import (
	"testing"
	"time"
)

func daysBetween(start, end ymd) int {
	days := 0
	cursor := start
	for ymdCompare(cursor, end) < 0 {
		cursor = nextDay(cursor)
		days++
	}
	return days
}

func TestHistoryWindowsNewestFirstNonOverlappingAtMost730(t *testing.T) {
	windows, err := historyWindows("2000-01-01", "2026-12-17")
	if err != nil {
		t.Fatal(err)
	}
	if len(windows) < 2 {
		t.Fatalf("expected multiple windows, got %d", len(windows))
	}
	if windows[0].end != "2026-12-17" {
		t.Fatalf("first window end = %s", windows[0].end)
	}
	if windows[len(windows)-1].start != "2000-01-01" {
		t.Fatalf("last window start = %s", windows[len(windows)-1].start)
	}
	for i, w := range windows {
		start, ok1 := parseYMD(w.start)
		end, ok2 := parseYMD(w.end)
		if !ok1 || !ok2 {
			t.Fatalf("bad window %+v", w)
		}
		if ymdCompare(start, end) > 0 {
			t.Fatalf("reversed window %+v", w)
		}
		if days := daysBetween(start, end); days > 730 {
			t.Fatalf("window %+v spans %d days", w, days)
		}
		if i > 0 {
			prevStart, _ := parseYMD(windows[i-1].start)
			prev, _ := previousDay(prevStart)
			curEnd, _ := parseYMD(w.end)
			if ymdCompare(prev, curEnd) != 0 {
				t.Fatalf("windows overlap/gap between %+v and %+v", windows[i-1], w)
			}
		}
	}
}

func TestHistoryWindowsLeapDayAndErrors(t *testing.T) {
	windows, err := historyWindows("2020-02-29", "2022-02-28")
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range windows {
		start, _ := parseYMD(w.start)
		end, _ := parseYMD(w.end)
		if days := daysBetween(start, end); days > 730 {
			t.Fatalf("leap window %+v spans %d days", w, days)
		}
	}
	if _, err := historyWindows("2026-12-18", "2026-12-17"); err == nil {
		t.Fatal("reverse range should error")
	}
	if _, err := historyWindows("bad-date", "2026-12-17"); err == nil {
		t.Fatal("bad date should error")
	}
	if _, err := historyWindows("2016-02-29", "2026-12-17"); err != nil {
		t.Fatalf("leap start range: %v", err)
	}
}

func TestNormalizeDateAndBeijingDate(t *testing.T) {
	if got, ok := NormalizeDate("2026-12-08"); !ok || got != "20261208" {
		t.Fatalf("normalize = %q %v", got, ok)
	}
	if _, ok := NormalizeDate("2026-02-29"); ok {
		t.Fatal("2026-02-29 is not leap")
	}
	if _, ok := NormalizeDate("2024-02-29"); !ok {
		t.Fatal("2024-02-29 is leap")
	}
	utc := time.Date(2026, 12, 8, 23, 30, 0, 0, time.UTC)
	got := BeijingDate(utc).Format("2006-01-02")
	if got != "2026-12-09" {
		t.Fatalf("BeijingDate = %s, want 2026-12-09", got)
	}
}
