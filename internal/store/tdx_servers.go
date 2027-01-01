package store

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/zsmatrix62/rs-pactum/internal/market/tdx"
)

var _ tdx.EndpointStore = (*Store)(nil)

const tdxLastErrorMaxRunes = 240

// EnsureTDXServers seeds an empty endpoint table; existing rows (including
// operator edits and availability marks) are never overwritten.
func (s *Store) EnsureTDXServers(ctx context.Context, seeds []tdx.EndpointSeed, now time.Time) error {
	if len(seeds) == 0 {
		return nil
	}
	return s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		var existing string
		err := tx.QueryRowContext(ctx, `SELECT address FROM pctm_tdx_servers ORDER BY address LIMIT 1 FOR UPDATE`).Scan(&existing)
		if err == nil {
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		stmt, err := tx.PrepareContext(ctx, `INSERT IGNORE INTO pctm_tdx_servers(address,name,enabled,status,priority,created_at,updated_at) VALUES(?,?,TRUE,'unknown',?,?,?)`)
		if err != nil {
			return err
		}
		defer stmt.Close()
		at := now.UTC()
		seen := make(map[string]struct{}, len(seeds))
		for i, seed := range seeds {
			addr := strings.TrimSpace(seed.Address)
			if addr == "" {
				continue
			}
			if _, dup := seen[addr]; dup {
				continue
			}
			seen[addr] = struct{}{}
			priority := seed.Priority
			if priority < 0 || priority > 65535 {
				priority = i
			}
			if _, err := stmt.ExecContext(ctx, addr, strings.TrimSpace(seed.Name), priority, at, at); err != nil {
				return err
			}
		}
		return nil
	})
}

// ListTDXServers returns all candidate endpoints in priority order, including
// disabled rows so operators can maintain the pool in the database.
func (s *Store) ListTDXServers(ctx context.Context) ([]tdx.Endpoint, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT address, name, enabled, status, consecutive_failures, cooldown_until, last_checked_at, last_success_at, last_failure_at, last_latency_ms, last_error, priority FROM pctm_tdx_servers ORDER BY priority ASC, address ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []tdx.Endpoint
	for rows.Next() {
		var ep tdx.Endpoint
		var enabled bool
		var failures, priority int64
		var cooldown, checked, success, failure sql.NullTime
		var latency sql.NullInt64
		if err := rows.Scan(
			&ep.Address, &ep.Name, &enabled, &ep.Status, &failures,
			&cooldown, &checked, &success, &failure, &latency, &ep.LastError, &priority,
		); err != nil {
			return nil, err
		}
		ep.Enabled = enabled
		ep.ConsecutiveFailures = int(failures)
		ep.Priority = int(priority)
		ep.CooldownUntil = nullTimePtr(cooldown)
		ep.LastCheckedAt = nullTimePtr(checked)
		ep.LastSuccessAt = nullTimePtr(success)
		ep.LastFailureAt = nullTimePtr(failure)
		if latency.Valid {
			v := int(latency.Int64)
			ep.LatencyMS = &v
		}
		out = append(out, ep)
	}
	return out, rows.Err()
}

// RecordTDXServerSuccess marks an endpoint available and clears its cooldown.
func (s *Store) RecordTDXServerSuccess(ctx context.Context, address string, latencyMS int, now time.Time) error {
	if latencyMS < 0 {
		latencyMS = 0
	}
	at := now.UTC()
	_, err := s.db.ExecContext(ctx, `UPDATE pctm_tdx_servers SET status='available', consecutive_failures=0, cooldown_until=NULL, last_checked_at=?, last_success_at=?, last_latency_ms=?, last_error='', updated_at=? WHERE address=?`, at, at, latencyMS, at, address)
	return err
}

// RecordTDXServerFailure marks an endpoint unavailable and moves its cooldown
// forward while retaining the observable error summary.
func (s *Store) RecordTDXServerFailure(ctx context.Context, address, errMsg string, cooldownUntil, now time.Time) error {
	at := now.UTC()
	summary := truncateRunes(strings.Join(strings.Fields(errMsg), " "), tdxLastErrorMaxRunes)
	_, err := s.db.ExecContext(ctx, `UPDATE pctm_tdx_servers SET status='unavailable', consecutive_failures=consecutive_failures+1, cooldown_until=?, last_checked_at=?, last_failure_at=?, last_error=?, updated_at=? WHERE address=?`, cooldownUntil.UTC(), at, at, summary, at, address)
	return err
}

func nullTimePtr(v sql.NullTime) *time.Time {
	if !v.Valid {
		return nil
	}
	t := v.Time.UTC()
	return &t
}

func truncateRunes(s string, max int) string {
	if max <= 0 || utf8.RuneCountInString(s) <= max {
		return s
	}
	runes := []rune(s)
	return string(runes[:max])
}
