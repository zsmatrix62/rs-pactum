package store

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"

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

const defaultMaxAuditBytes = 16 * 1024

func redactAudit(raw json.RawMessage) ([]byte, bool) {
	if len(raw) == 0 {
		return []byte("{}"), false
	}
	red, ok := redactJSONValue(raw, 0)
	if !ok {
		return []byte(`{"truncated":true,"note":"unparseable audit payload"}`), true
	}
	return red, false
}

func redactJSONValue(raw json.RawMessage, depth int) ([]byte, bool) {
	if depth > 16 {
		return []byte(`"[TRUNCATED]"`), true
	}
	trim := bytes.TrimSpace(raw)
	if len(trim) == 0 {
		return []byte("null"), true
	}
	switch trim[0] {
	case '{':
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(trim, &obj); err != nil {
			return nil, false
		}
		out := make(map[string]json.RawMessage, len(obj))
		for k, v := range obj {
			if sensitiveAuditKey(k) {
				out[k] = json.RawMessage(`"[REDACTED]"`)
				continue
			}
			r, ok := redactJSONValue(v, depth+1)
			if !ok {
				return nil, false
			}
			out[k] = r
		}
		b, err := json.Marshal(out)
		if err != nil {
			return nil, false
		}
		return b, true
	case '[':
		var arr []json.RawMessage
		if err := json.Unmarshal(trim, &arr); err != nil {
			return nil, false
		}
		for i := range arr {
			r, ok := redactJSONValue(arr[i], depth+1)
			if !ok {
				return nil, false
			}
			arr[i] = r
		}
		b, err := json.Marshal(arr)
		if err != nil {
			return nil, false
		}
		return b, true
	default:
		return trim, true
	}
}

func sensitiveAuditKey(key string) bool {
	n := strings.Map(func(r rune) rune {
		if r == '_' || r == '-' {
			return -1
		}
		return r
	}, strings.ToLower(key))
	switch n {
	case "password", "passwd", "validatekey", "cookie", "setcookie", "apikey", "authorization",
		"ciphertext", "token", "secret", "credential", "secretkey", "accesskey", "sessionid":
		return true
	}
	return strings.Contains(n, "password") || strings.Contains(n, "cookie") || strings.Contains(n, "apikey") ||
		strings.Contains(n, "authorization") || strings.Contains(n, "ciphertext") || strings.Contains(n, "validatekey") ||
		strings.Contains(n, "token") || strings.Contains(n, "secret") || strings.Contains(n, "bearer") ||
		strings.Contains(n, "credential") || strings.Contains(n, "session")
}

func truncateAudit(raw json.RawMessage, limit int) ([]byte, bool) {
	if limit <= 0 {
		limit = defaultMaxAuditBytes
	}
	red, redTruncated := redactAudit(raw)
	if len(red) <= limit {
		return red, redTruncated
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(red, &fields); err != nil {
		return []byte(`{"truncated":true,"note":"payload too large"}`), true
	}
	required := []string{"reason_code", "reason", "symbol", "broker_status", "contract_id", "order_id", "account_key", "type_version", "signal_id"}
	out := make(map[string]json.RawMessage, len(required)+2)
	for _, k := range required {
		if v, ok := fields[k]; ok {
			out[k] = truncateAuditField(v, 1024)
		}
	}
	out["truncated"] = []byte("true")
	data, err := json.Marshal(out)
	if err != nil || len(data) > limit {
		return []byte(`{"truncated":true}`), true
	}
	return data, true
}

func truncateAuditField(v json.RawMessage, maxBytes int) json.RawMessage {
	if len(v) <= maxBytes {
		return v
	}
	if len(v) > 0 && v[0] == '"' {
		var s string
		if err := json.Unmarshal(v, &s); err == nil {
			if len(s) > maxBytes-2 {
				s = s[:maxBytes-2]
				for !utf8.ValidString(s) && len(s) > 0 {
					s = s[:len(s)-1]
				}
			}
			b, err := json.Marshal(s)
			if err == nil {
				return b
			}
		}
	}
	return json.RawMessage(`"[TRUNCATED]"`)
}

func (s *Store) appendAuditTx(ctx context.Context, tx *sql.Tx, in AuditInput) error {
	data, truncated := truncateAudit(in.Payload, s.maxAuditBytes)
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
	return s.withTx(ctx, func(ctx context.Context, tx *sql.Tx) error { return s.appendAuditTx(ctx, tx, in) })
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
