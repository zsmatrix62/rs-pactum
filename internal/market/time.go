package market

import (
	"time"
	_ "time/tzdata"
)

var beijingLoc = func() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.FixedZone("CST", 8*3600)
	}
	return loc
}()

func BeijingLocation() *time.Location { return beijingLoc }

func BeijingDate(t time.Time) string { return t.In(beijingLoc).Format("2006-01-02") }

func ParseBeijingDate(s string) (time.Time, error) {
	t, err := time.ParseInLocation("2006-01-02", s, beijingLoc)
	if err != nil {
		return time.Time{}, err
	}
	return t, nil
}

func DateOnly(t time.Time) time.Time {
	y, m, d := t.In(beijingLoc).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, beijingLoc)
}

// IsTradingSession reports whether t is in continuous auction [09:30,11:30) or [13:00,14:57) Beijing.
func IsTradingSession(t time.Time) bool {
	bt := t.In(beijingLoc)
	minutes := bt.Hour()*60 + bt.Minute()
	return (minutes >= 9*60+30 && minutes < 11*60+30) || (minutes >= 13*60 && minutes < 14*60+57)
}

// TradeSecondsBetween counts seconds inside continuous sessions for the given Beijing trade date.
func TradeSecondsBetween(start, end time.Time, tradeDate string) int64 {
	day, err := ParseBeijingDate(tradeDate)
	if err != nil {
		return 0
	}
	if !end.After(start) {
		return 0
	}
	segments := [][2]int{{9*60 + 30, 11*60 + 30}, {13 * 60, 14*60 + 57}}
	var total int64
	for _, seg := range segments {
		segStart := time.Date(day.Year(), day.Month(), day.Day(), seg[0]/60, seg[0]%60, 0, 0, beijingLoc)
		segEnd := time.Date(day.Year(), day.Month(), day.Day(), seg[1]/60, seg[1]%60, 0, 0, beijingLoc)
		from := start
		if from.Before(segStart) {
			from = segStart
		}
		to := end
		if to.After(segEnd) {
			to = segEnd
		}
		if to.After(from) {
			total += int64(to.Sub(from) / time.Second)
		}
	}
	return total
}
