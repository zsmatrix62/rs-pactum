package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/contract"
)

func (s *Store) ReplaceCalendar(ctx context.Context, dates []time.Time, rangeStart, rangeEnd time.Time, now time.Time) error {
	if len(dates) == 0 {
		return errors.New("calendar dates empty")
	}
	if rangeStart.IsZero() || rangeEnd.IsZero() || rangeEnd.Before(rangeStart) {
		return errors.New("invalid calendar range")
	}
	rangeStartStr := rangeStart.Format("2006-01-02")
	rangeEndStr := rangeEnd.Format("2006-01-02")
	prev := ""
	for i, d := range dates {
		if d.IsZero() {
			return errors.New("invalid calendar date")
		}
		ds := d.Format("2006-01-02")
		if i > 0 {
			if ds == prev {
				return errors.New("duplicate calendar date")
			}
			if ds < prev {
				return errors.New("calendar dates must be sorted ascending")
			}
		}
		if ds < rangeStartStr || ds > rangeEndStr {
			return errors.New("calendar date outside range")
		}
		prev = ds
	}
	// Keep the requested start so non-trading holiday periods at the beginning of
	// the range remain covered, while ending at the last actually stored date so
	// a truncated calendar ending today is treated as unavailable.
	metaStart := rangeStartStr
	metaEnd := dates[len(dates)-1].Format("2006-01-02")
	return s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM pctm_trading_calendar`); err != nil {
			return err
		}
		stmt, err := tx.PrepareContext(ctx, `INSERT INTO pctm_trading_calendar(trade_date) VALUES(?)`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, d := range dates {
			if _, err := stmt.ExecContext(ctx, d.Format("2006-01-02")); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO pctm_trading_calendar_meta(id, range_start, range_end, refreshed_at) VALUES(1, ?, ?, ?)
 ON DUPLICATE KEY UPDATE range_start=VALUES(range_start), range_end=VALUES(range_end), refreshed_at=VALUES(refreshed_at)`, metaStart, metaEnd, now.UTC())
		return err
	})
}

func (s *Store) CalendarMeta(ctx context.Context) (CalendarMetaRow, error) {
	row := s.db.QueryRowContext(ctx, `SELECT range_start, range_end, refreshed_at FROM pctm_trading_calendar_meta WHERE id=1`)
	var m CalendarMetaRow
	var start, end time.Time
	err := row.Scan(&start, &end, &m.RefreshedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return CalendarMetaRow{}, ErrNotFound
	}
	if err != nil {
		return CalendarMetaRow{}, err
	}
	m.RangeStart = start.Format("2006-01-02")
	m.RangeEnd = end.Format("2006-01-02")
	m.RefreshedAt = m.RefreshedAt.UTC()
	return m, nil
}

func (s *Store) IsTradingDay(ctx context.Context, date time.Time) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pctm_trading_calendar WHERE trade_date=?`, date.Format("2006-01-02")).Scan(&n)
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

func (s *Store) HasTradingDayOnOrAfter(ctx context.Context, date time.Time) (bool, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pctm_trading_calendar WHERE trade_date>=? LIMIT 1`, date.Format("2006-01-02")).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// ListTradingDays returns dates in [from, to] (Beijing date values normalized to UTC date).
func (s *Store) ListTradingDays(ctx context.Context, from, to time.Time) ([]time.Time, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT trade_date FROM pctm_trading_calendar WHERE trade_date BETWEEN ? AND ? ORDER BY trade_date`, from.Format("2006-01-02"), to.Format("2006-01-02"))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []time.Time
	for rows.Next() {
		var d time.Time
		if err := rows.Scan(&d); err != nil {
			return nil, err
		}
		out = append(out, d.UTC())
	}
	return out, rows.Err()
}

// Ensure JSON import used by future extensions.
var _ = json.Marshal
var _ = contract.Symbol("")
