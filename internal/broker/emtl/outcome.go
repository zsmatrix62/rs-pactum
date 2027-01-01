package emtl

import (
	"bytes"
	"encoding/json"
	"strings"
)

// OrderOutcome is the semantic interpretation of a create-order response.
// Its rules mirror emtl-rs outcome.rs exactly.
type OrderOutcome struct {
	Success       bool
	OrderID       string
	OrderDate     string
	OrderNo       string
	Message       string
	DateConfirmed bool

	hasOrderDate bool
	hasOrderNo   bool
}

// optionString mirrors serde_json's Value::as_str(): only a JSON string
// (including the empty string) sets Set; null, numbers and other types do not.
type optionString struct {
	Set   bool
	Value string
}

func (o *optionString) UnmarshalJSON(data []byte) error {
	o.Set, o.Value = false, ""
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '"' {
		return nil
	}
	var s string
	if err := json.Unmarshal(trimmed, &s); err != nil {
		return err
	}
	o.Set, o.Value = true, s
	return nil
}

// optionalRaw preserves whether a JSON field was present (including null).
type optionalRaw struct {
	Set bool
	Raw json.RawMessage
}

func (o *optionalRaw) UnmarshalJSON(data []byte) error {
	o.Set = true
	o.Raw = append(o.Raw[:0], data...)
	return nil
}

type orderDetail struct {
	Wtrq optionString `json:"Wtrq"`
	Wtbh optionString `json:"Wtbh"`
}

type orderResponse struct {
	Status  *IntLike        `json:"Status"`
	Retcode *IntLike        `json:"retcode"`
	Error   optionalRaw     `json:"error"`
	Data    json.RawMessage `json:"Data"`
	Wtrq    optionString    `json:"Wtrq"`
	Wtbh    optionString    `json:"Wtbh"`
}

func intLikeIsZero(v *IntLike) bool {
	return v != nil && v.Valid && v.Value == 0
}

func (o *OrderOutcome) orderNoPresent() bool {
	return o.hasOrderNo || o.OrderNo != ""
}

// NeedsDateLookup reports whether a successful order has a Wtbh but no
// trustworthy Wtrq yet.
func (o *OrderOutcome) NeedsDateLookup() bool {
	return o.Success && o.orderNoPresent() && !o.DateConfirmed
}

// FillDateFromOrders fills OrderDate/OrderID from the first matching order row,
// mirroring emtl-rs OrderOutcome::fill_date_from_orders.
func (o *OrderOutcome) FillDateFromOrders(rows []OrderRow) bool {
	if o.DateConfirmed {
		return true
	}
	if !o.orderNoPresent() {
		return false
	}
	var match *OrderRow
	for i := range rows {
		if string(rows[i].Wtbh) == o.OrderNo {
			match = &rows[i]
			break
		}
	}
	if match == nil {
		return false
	}
	date := string(match.Wtrq)
	if date == "" {
		return false
	}
	o.OrderDate = date
	o.DateConfirmed = true
	o.hasOrderDate = true
	o.OrderID = date + "_" + o.OrderNo
	return true
}

func compactJSON(raw []byte) string {
	var b bytes.Buffer
	if err := json.Compact(&b, raw); err != nil {
		return string(bytes.TrimSpace(raw))
	}
	return b.String()
}

// parseOrderOutcome parses a create-order JSON body like
// OrderOutcome::from_response. Status:-1/-2 are normally caught earlier by
// checkResp, but direct callers still get the same pure outcome rules.
func parseOrderOutcome(data []byte) (*OrderOutcome, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || !json.Valid(trimmed) {
		return nil, decodeError("invalid JSON response")
	}
	if trimmed[0] != '{' {
		return &OrderOutcome{Success: false, Message: "Order creation failed"}, nil
	}
	var resp orderResponse
	if err := json.Unmarshal(trimmed, &resp); err != nil {
		return nil, decodeError("invalid JSON response")
	}
	success := intLikeIsZero(resp.Status) || intLikeIsZero(resp.Retcode)

	var detail orderDetail
	usedData := false
	if len(resp.Data) > 0 {
		var items []json.RawMessage
		if err := json.Unmarshal(resp.Data, &items); err == nil && len(items) > 0 {
			_ = json.Unmarshal(items[0], &detail)
			usedData = true
		}
	}
	if !usedData {
		detail.Wtrq = resp.Wtrq
		detail.Wtbh = resp.Wtbh
	}

	message := ""
	if resp.Error.Set {
		raw := bytes.TrimSpace(resp.Error.Raw)
		if len(raw) > 0 && raw[0] == '"' {
			if err := json.Unmarshal(raw, &message); err != nil {
				message = compactJSON(raw)
			}
		} else {
			message = compactJSON(raw)
		}
	} else if success {
		message = "Order created successfully"
	} else {
		message = "Order creation failed"
	}

	orderDate, orderNo := detail.Wtrq.Value, detail.Wtbh.Value
	dateConfirmed := detail.Wtrq.Set
	orderID := ""
	if detail.Wtrq.Set && detail.Wtbh.Set && orderDate != "" && orderNo != "" {
		orderID = orderDate + "_" + orderNo
	}
	return &OrderOutcome{
		Success:       success,
		OrderID:       orderID,
		OrderDate:     orderDate,
		OrderNo:       orderNo,
		Message:       message,
		DateConfirmed: dateConfirmed,
		hasOrderDate:  detail.Wtrq.Set,
		hasOrderNo:    detail.Wtbh.Set,
	}, nil
}

// CancelOutcome is the semantic interpretation of the cancel response text.
type CancelOutcome struct {
	Success bool
	Message string
}

// CancelOutcomeFromResponse mirrors emtl-rs CancelOutcome::from_response:
// failure keywords take precedence; success needs an explicit success keyword.
func CancelOutcomeFromResponse(text string) CancelOutcome {
	lower := strings.ToLower(text)
	failed := false
	for _, kw := range []string{"失败", "错误", "无法", "不能", "已成交", "不存在"} {
		if strings.Contains(text, kw) {
			failed = true
			break
		}
	}
	if !failed {
		for _, kw := range []string{"fail", "error", "invalid", "unsuccessful"} {
			if strings.Contains(lower, kw) {
				failed = true
				break
			}
		}
	}
	succeeded := !failed && (strings.Contains(text, "已提交") || strings.Contains(text, "成功") || strings.Contains(lower, "success"))
	return CancelOutcome{Success: succeeded, Message: text}
}
