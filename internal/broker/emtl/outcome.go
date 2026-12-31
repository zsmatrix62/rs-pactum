package emtl

import (
	"encoding/json"
	"strings"
)

// OrderOutcome is the semantic interpretation of a create-order response.
type OrderOutcome struct {
	Success       bool
	OrderID       string
	OrderDate     string
	OrderNo       string
	Message       string
	DateConfirmed bool
}

type orderDetail struct {
	Wtrq StringLike `json:"Wtrq"`
	Wtbh StringLike `json:"Wtbh"`
}

type orderResponse struct {
	Status  *IntLike          `json:"Status"`
	Retcode *IntLike          `json:"retcode"`
	Errcode *IntLike          `json:"Errcode"`
	Error   FlexString        `json:"error"`
	Message *FlexString       `json:"Message"`
	Wtrq    StringLike        `json:"Wtrq"`
	Wtbh    StringLike        `json:"Wtbh"`
	Data    []json.RawMessage `json:"Data"`
}

func (o *OrderOutcome) NeedsDateLookup() bool {
	return o.Success && o.OrderNo != "" && !o.DateConfirmed
}

// FillDateFromOrders fills OrderDate/OrderID only when exactly one order row
// matches OrderNo. Zero or multiple matching rows leave the outcome unchanged.
func (o *OrderOutcome) FillDateFromOrders(rows []OrderRow) bool {
	if o.DateConfirmed || o.OrderNo == "" {
		return false
	}
	matchCount := 0
	var date string
	for i := range rows {
		no := rows[i].Wtbh.Trim()
		if no != o.OrderNo {
			continue
		}
		matchCount++
		if matchCount > 1 {
			return false
		}
		date = rows[i].Wtrq.Trim()
	}
	if matchCount != 1 || date == "" {
		return false
	}
	o.OrderDate = date
	o.DateConfirmed = true
	o.OrderID = date + "_" + o.OrderNo
	return true
}

// parseOrderOutcome parses a create-order JSON body. Explicit rejections are
// represented as Success=false outcomes, while session expiry/decode failures
// are returned as errors.
func parseOrderOutcome(data []byte) (*OrderOutcome, error) {
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil, decodeError("empty create-order response")
	}
	var resp orderResponse
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, decodeError("invalid JSON response: " + err.Error())
	}
	if resp.Status != nil && resp.Status.Valid && resp.Status.Value == -2 {
		return nil, sessionError("Session expired, please login again")
	}
	if resp.Retcode != nil && resp.Retcode.Valid && resp.Retcode.Value == -2 {
		return nil, sessionError("Session expired, please login again")
	}

	errcodeOK := resp.Errcode == nil || !resp.Errcode.Valid || resp.Errcode.Value == 0
	statusPresent := resp.Status != nil && resp.Status.Valid
	retcodePresent := resp.Retcode != nil && resp.Retcode.Valid
	statusOK := !statusPresent || resp.Status.Value == 0
	retcodeOK := !retcodePresent || resp.Retcode.Value == 0
	success := errcodeOK && (statusPresent || retcodePresent) && statusOK && retcodeOK

	message := strings.TrimSpace(string(resp.Error))
	if message == "" && resp.Message != nil {
		message = strings.TrimSpace(string(*resp.Message))
	}
	if message == "" {
		if success {
			message = "Order created successfully"
		} else {
			message = "Order creation failed"
		}
	}

	if !success {
		return &OrderOutcome{Success: false, Message: message}, nil
	}

	var detail orderDetail
	if len(resp.Data) > 0 {
		if err := json.Unmarshal(resp.Data[0], &detail); err != nil {
			return nil, decodeError("invalid order detail: " + err.Error())
		}
	} else {
		detail.Wtrq = resp.Wtrq
		detail.Wtbh = resp.Wtbh
	}

	orderDate := detail.Wtrq.Trim()
	orderNo := detail.Wtbh.Trim()
	dateConfirmed := orderDate != ""
	orderID := ""
	if orderDate != "" && orderNo != "" {
		orderID = orderDate + "_" + orderNo
	}
	return &OrderOutcome{
		Success:       true,
		OrderID:       orderID,
		OrderDate:     orderDate,
		OrderNo:       orderNo,
		Message:       message,
		DateConfirmed: dateConfirmed,
	}, nil
}

// CancelOutcome is the semantic interpretation of the cancel response text.
type CancelOutcome struct {
	Success bool
	Message string
}

// CancelOutcomeFromResponse classifies the upstream cancel message. Failure
// keywords take precedence over success keywords; empty text is a failure.
func CancelOutcomeFromResponse(text string) CancelOutcome {
	lower := strings.ToLower(text)
	failed := false
	for _, kw := range []string{"失败", "错误", "无法", "不能", "未成功", "已成交", "不存在", "部分成交后撤单"} {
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
