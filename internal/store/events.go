package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/zsmatrix62/rs-pactum/internal/contract"
)

func FormatEventCursor(seq uint64) string {
	return fmt.Sprintf("ev_%06d", seq)
}

func ParseEventCursor(s string) (uint64, error) {
	if s == "" || !strings.HasPrefix(s, "ev_") {
		return 0, ErrInvalidCursor
	}
	num := strings.TrimPrefix(s, "ev_")
	if num == "" {
		return 0, ErrInvalidCursor
	}
	for i := 0; i < len(num); i++ {
		if num[i] < '0' || num[i] > '9' {
			return 0, ErrInvalidCursor
		}
	}
	v, err := strconv.ParseUint(num, 10, 64)
	if err != nil {
		return 0, ErrInvalidCursor
	}
	return v, nil
}

func (s *Store) ListEvents(ctx context.Context, callerID contract.CallerID, after *uint64, limit int, filter EventFilter) (EventRowPage, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	if filter.ContractID != nil {
		var n int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pctm_contracts WHERE contract_id=? AND caller_id=?`, *filter.ContractID, callerID).Scan(&n); err != nil {
			return EventRowPage{}, err
		}
		if n == 0 {
			return EventRowPage{}, ErrNotFound
		}
	}
	if filter.AccountKey != nil {
		var n int
		if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM pctm_accounts WHERE account_key=? AND caller_id=?`, *filter.AccountKey, callerID).Scan(&n); err != nil {
			return EventRowPage{}, err
		}
		if n == 0 {
			return EventRowPage{}, ErrNotFound
		}
	}
	if after == nil {
		var latest uint64
		err := s.db.QueryRowContext(ctx, `SELECT last_event_seq FROM pctm_callers WHERE caller_id=?`, callerID).Scan(&latest)
		if errors.Is(err, sql.ErrNoRows) {
			return EventRowPage{}, ErrNotFound
		}
		if err != nil {
			return EventRowPage{}, err
		}
		return EventRowPage{Items: []EventRow{}, NextCursor: FormatEventCursor(latest)}, nil
	}
	q := `SELECT caller_id, seq, type, account_key, contract_id, data_json, created_at FROM pctm_events WHERE caller_id=? AND seq>?`
	args := []any{callerID, *after}
	if filter.ContractID != nil {
		q += " AND contract_id=?"
		args = append(args, *filter.ContractID)
	}
	if filter.AccountKey != nil {
		q += " AND account_key=?"
		args = append(args, *filter.AccountKey)
	}
	q += " ORDER BY seq ASC LIMIT ?"
	args = append(args, limit+1)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return EventRowPage{}, err
	}
	defer rows.Close()
	var items []EventRow
	for rows.Next() {
		var e EventRow
		var typ, caller, account, contractID string
		var data []byte
		if err := rows.Scan(&caller, &e.Seq, &typ, &account, &contractID, &data, &e.CreatedAt); err != nil {
			return EventRowPage{}, err
		}
		e.CallerID = contract.CallerID(caller)
		e.Type = contract.EventType(typ)
		e.AccountKey = contract.AccountKey(account)
		e.ContractID = contract.ContractID(contractID)
		e.Data = json.RawMessage(data)
		e.CreatedAt = e.CreatedAt.UTC()
		items = append(items, e)
	}
	if err := rows.Err(); err != nil {
		return EventRowPage{}, err
	}
	next := FormatEventCursor(*after)
	if len(items) > limit {
		items = items[:limit]
		next = FormatEventCursor(items[len(items)-1].Seq)
	} else if len(items) > 0 {
		next = FormatEventCursor(items[len(items)-1].Seq)
	}
	if items == nil {
		items = []EventRow{}
	}
	return EventRowPage{Items: items, NextCursor: next}, nil
}
