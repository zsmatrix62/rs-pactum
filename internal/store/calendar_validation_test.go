package store

import (
	"context"
	"testing"
	"time"
)

func TestReplaceCalendarValidation(t *testing.T) {
	st := &Store{}
	ctx := context.Background()
	now := time.Date(2026, 12, 31, 2, 0, 0, 0, time.UTC)
	day := func(d int) time.Time { return time.Date(2026, 12, d, 0, 0, 0, 0, time.UTC) }
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2027, 12, 31, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name  string
		dates []time.Time
		s, e  time.Time
	}{
		{"empty", nil, start, end},
		{"unsorted", []time.Time{day(2), day(1)}, start, end},
		{"duplicate", []time.Time{day(1), day(1)}, start, end},
		{"outside range", []time.Time{time.Date(2028, 1, 1, 0, 0, 0, 0, time.UTC)}, start, end},
		{"bad range", []time.Time{day(1)}, end, start},
		{"zero date", []time.Time{{}}, start, end},
	}
	for _, tc := range cases {
		if err := st.ReplaceCalendar(ctx, tc.dates, tc.s, tc.e, now); err == nil {
			t.Fatalf("%s: expected validation error", tc.name)
		}
	}
}
