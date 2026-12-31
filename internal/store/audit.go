package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/contract"
)

// AuditInput is a strongly-typed audit row to append inside a transaction.
type AuditInput struct {
	CallerID   *contract.CallerID
	AccountKey *contract.AccountKey
	ContractID *contract.ContractID
	OrderID    *contract.OrderID
	SignalID   *string
	Kind       contract.AuditKind
	Payload    json.RawMessage
	At         time.Time
}

const maxAuditBytes = 16 * 1024

func truncateAudit(raw json.RawMessage) ([]byte, bool) {
	if len(raw) <= maxAuditBytes {
		if len(raw) == 0 {
			return []byte("{}"), false
		}
		return raw, false
	}
	// Keep required keys and truncate large string values; preserve valid JSON.
	// Parse only into RawMessage map (no any).
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return []byte(`{"truncated":true,"note":"payload too large"}`), true
	}
	required := []string{"reason_code", "reason", "symbol", "broker_status", "contract_id", "order_id", "account_key", "type_version", "signal_id"}
	out := make(map[string]json.RawMessage, len(required)+2)
	for _, k := range required {
		if v, ok := fields[k]; ok && len(v) <= 1024 {
			out[k] = v
		}
	}
	out["truncated"] = []byte("true")
	data, err := json.Marshal(out)
	if err != nil || len(data) > maxAuditBytes {
		return []byte(`{"truncated":true}`), true
	}
	return data, true
}

func appendAuditTx(ctx context.Context, tx *sql.Tx, in AuditInput) error {
	data, truncated := truncateAudit(in.Payload)
	var caller, account, contractID, orderID, signalID sql.NullString
	if in.CallerID != nil {
		caller = sql.NullString{String: string(*in.CallerID), Valid: true}
	}
	if in.AccountKey != nil {
		account = sql.NullString{String: string(*in.AccountKey), Valid: true}
	}
	if in.ContractID != nil {
		contractID = sql.NullString{String: string(*in.ContractID), Valid: true}
	}
	if in.OrderID != nil {
		orderID = sql.NullString{String: string(*in.OrderID), Valid: true}
	}
	if in.SignalID != nil {
		signalID = sql.NullString{String: *in.SignalID, Valid: true}
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO pctm_audit_logs(caller_id, account_key, contract_id, order_id, signal_id, kind, data_json, truncated, created_at) VALUES(?,?,?,?,?,?,?,?,?)`,
		caller, account, contractID, orderID, signalID, string(in.Kind), data, truncated, in.At.UTC())
	return err
}

func (s *Store) AppendAudit(ctx context.Context, in AuditInput) error {
	return s.withTx(ctx, func(tx *sql.Tx) error { return appendAuditTx(ctx, tx, in) })
}

// AuditQuery returns audit rows for tests/diagnostics.
type AuditFilter struct {
	ContractID *contract.ContractID
	OrderID    *contract.OrderID
	AccountKey *contract.AccountKey
	Limit      int
}

func (s *Store) AuditQuery(ctx context.Context, f AuditFilter) ([]AuditRow, error) {
	if f.Limit <= 0 || f.Limit > 1000 {
		f.Limit = 100
	}
	q := `SELECT id, caller_id, account_key, contract_id, order_id, signal_id, kind, data_json, truncated, created_at FROM pctm_audit_logs WHERE 1=1`
	var args []any
	if f.ContractID != nil {
		q += " AND contract_id=?"
		args = append(args, string(*f.ContractID))
	}
	if f.OrderID != nil {
		q += " AND order_id=?"
		args = append(args, string(*f.OrderID))
	}
	if f.AccountKey != nil {
		q += " AND account_key=?"
		args = append(args, string(*f.AccountKey))
	}
	q += " ORDER BY id LIMIT ?"
	args = append(args, f.Limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditRow
	for rows.Next() {
		var r AuditRow
		var caller, account, contractID, orderID, signalID sql.NullString
		var kind string
		var data []byte
		if err := rows.Scan(&r.ID, &caller, &account, &contractID, &orderID, &signalID, &kind, &data, &r.Truncated, &r.CreatedAt); err != nil {
			return nil, err
		}
		if caller.Valid {
			v := contract.CallerID(caller.String)
			r.CallerID = &v
		}
		if account.Valid {
			v := contract.AccountKey(account.String)
			r.AccountKey = &v
		}
		if contractID.Valid {
			v := contract.ContractID(contractID.String)
			r.ContractID = &v
		}
		if orderID.Valid {
			v := contract.OrderID(orderID.String)
			r.OrderID = &v
		}
		if signalID.Valid {
			v := signalID.String
			r.SignalID = &v
		}
		r.Kind = contract.AuditKind(kind)
		r.Data = json.RawMessage(data)
		r.CreatedAt = r.CreatedAt.UTC()
		out = append(out, r)
	}
	return out, rows.Err()
}
