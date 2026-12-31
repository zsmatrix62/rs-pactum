package miaoxiang

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
)

// IntLike accepts either a JSON integer or a quoted integer.
type IntLike int64

func (i *IntLike) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 {
		return errors.New("empty integer")
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		v, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
		if err != nil {
			return fmt.Errorf("invalid integer %q", s)
		}
		*i = IntLike(v)
		return nil
	}
	if bytes.Equal(b, []byte("null")) {
		return errors.New("null integer")
	}
	v, err := strconv.ParseInt(string(b), 10, 64)
	if err != nil {
		return fmt.Errorf("invalid integer %s", string(b))
	}
	*i = IntLike(v)
	return nil
}

// DecLike accepts a JSON decimal string or number and preserves its exact text.
type DecLike string

func (d *DecLike) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 {
		return errors.New("empty decimal")
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*d = DecLike(s)
		return nil
	}
	if bytes.Equal(b, []byte("null")) {
		return errors.New("null decimal")
	}
	if b[0] == '-' || (b[0] >= '0' && b[0] <= '9') {
		*d = DecLike(string(b))
		return nil
	}
	return fmt.Errorf("invalid decimal %s", string(b))
}

// Cents converts the exact decimal to integer cents. Values with sub-cent precision fail.
func (d DecLike) Cents() (int64, error) {
	s := strings.TrimSpace(string(d))
	if s == "" {
		return 0, errors.New("missing decimal")
	}
	neg := false
	if s[0] == '-' || s[0] == '+' {
		neg = s[0] == '-'
		s = s[1:]
	}
	if s == "" {
		return 0, errors.New("invalid decimal")
	}
	if strings.ContainsAny(s, "eE") {
		return 0, errors.New("unsupported decimal exponent")
	}
	parts := strings.Split(s, ".")
	if len(parts) > 2 || parts[0] == "" {
		return 0, errors.New("invalid decimal")
	}
	whole := parts[0]
	for _, r := range whole {
		if r < '0' || r > '9' {
			return 0, errors.New("invalid decimal")
		}
	}
	frac := ""
	if len(parts) == 2 {
		frac = parts[1]
	}
	for _, r := range frac {
		if r < '0' || r > '9' {
			return 0, errors.New("invalid decimal")
		}
	}
	if len(frac) > 2 {
		for _, r := range frac[2:] {
			if r != '0' {
				return 0, errors.New("sub-cent decimal")
			}
		}
		frac = frac[:2]
	}
	for len(frac) < 2 {
		frac += "0"
	}
	digits := strings.TrimLeft(whole+frac, "0")
	if digits == "" {
		return 0, nil
	}
	if neg {
		digits = "-" + digits
	}
	v, err := strconv.ParseInt(digits, 10, 64)
	if err != nil {
		return 0, errors.New("decimal overflow")
	}
	return v, nil
}

// StringLike accepts a JSON string or number.
type StringLike string

func (s *StringLike) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 {
		return errors.New("empty string-like value")
	}
	if b[0] == '"' {
		var v string
		if err := json.Unmarshal(b, &v); err != nil {
			return err
		}
		*s = StringLike(v)
		return nil
	}
	if bytes.Equal(b, []byte("null")) {
		*s = ""
		return nil
	}
	if b[0] == '-' || (b[0] >= '0' && b[0] <= '9') {
		*s = StringLike(string(b))
		return nil
	}
	return fmt.Errorf("invalid string-like value %s", string(b))
}

// Envelope is the common {code,message,data} response wrapper.
// Data stays raw here so business failures do not require decoding a success payload.
type Envelope[T any] struct {
	Code    *IntLike        `json:"code"`
	Message StringLike      `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func (e *Envelope[T]) success() bool {
	return e != nil && e.Code != nil && (int64(*e.Code) == 200 || int64(*e.Code) == 0)
}

func (e *Envelope[T]) codeValue() int64 {
	if e == nil || e.Code == nil {
		return 0
	}
	return int64(*e.Code)
}

func (e *Envelope[T]) message() string {
	if e == nil {
		return ""
	}
	return string(e.Message)
}

func (e *Envelope[T]) decodeData() (*T, error) {
	if e == nil || len(e.Data) == 0 {
		return nil, errors.New("missing data")
	}
	trimmed := bytes.TrimSpace(e.Data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, errors.New("null data")
	}
	var v T
	if err := json.Unmarshal(trimmed, &v); err != nil {
		return nil, err
	}
	return &v, nil
}

type PositionsData struct {
	AvailBalance DecLike    `json:"availBalance"`
	PosList      []Position `json:"posList"`
}

type Position struct {
	SecCode    StringLike `json:"secCode"`
	Count      *IntLike   `json:"count"`
	AvailCount *IntLike   `json:"availCount"`
}

type Order struct {
	ID            StringLike
	SecCode       StringLike
	Status        IntLike
	Drt           IntLike
	PriceDec      IntLike
	Price         IntLike
	Count         IntLike
	TradeCount    IntLike
	TradePrice    IntLike
	Time          IntLike
	AvgPriceCents *broker.PriceCents
}

type orderWire struct {
	ID         *StringLike `json:"id"`
	SecCode    *StringLike `json:"secCode"`
	Status     *IntLike    `json:"status"`
	Drt        *IntLike    `json:"drt"`
	PriceDec   *IntLike    `json:"priceDec"`
	Price      *IntLike    `json:"price"`
	Count      *IntLike    `json:"count"`
	TradeCount *IntLike    `json:"tradeCount"`
	TradePrice *IntLike    `json:"tradePrice"`
	Time       *IntLike    `json:"time"`
}

func scaledPriceToCents(value, priceDec int64) (int64, error) {
	if priceDec < 0 || priceDec > 3 {
		return 0, errors.New("priceDec out of range")
	}
	switch priceDec {
	case 0:
		if value > (1<<63-1)/100 || value < -(1<<63-1)/100 {
			return 0, errors.New("price overflow")
		}
		return value * 100, nil
	case 1:
		if value > (1<<63-1)/10 || value < -(1<<63-1)/10 {
			return 0, errors.New("price overflow")
		}
		return value * 10, nil
	case 2:
		return value, nil
	default: // 3: value is in 0.001 yuan units; only exact cents are accepted.
		if value%10 != 0 {
			return 0, errors.New("sub-cent price")
		}
		return value / 10, nil
	}
}

func (o *Order) UnmarshalJSON(b []byte) error {
	var w orderWire
	if err := json.Unmarshal(b, &w); err != nil {
		return err
	}
	if w.ID == nil || strings.TrimSpace(string(*w.ID)) == "" ||
		w.SecCode == nil || w.Status == nil || w.Drt == nil || w.PriceDec == nil ||
		w.Price == nil || w.Count == nil || w.TradeCount == nil || w.Time == nil {
		return errors.New("missing required order field")
	}
	if _, ok := mapSecCode(string(*w.SecCode)); !ok {
		return errors.New("invalid secCode")
	}
	if int64(*w.Drt) != 1 && int64(*w.Drt) != 2 {
		return errors.New("invalid drt")
	}
	priceDec := int64(*w.PriceDec)
	if priceDec < 0 || priceDec > 3 {
		return errors.New("invalid priceDec")
	}
	price := int64(*w.Price)
	if price < 0 {
		return errors.New("negative price")
	}
	if price > 0 {
		if _, err := scaledPriceToCents(price, priceDec); err != nil {
			return err
		}
	}
	count := int64(*w.Count)
	filled := int64(*w.TradeCount)
	if count < 0 || filled < 0 || filled > count {
		return errors.New("invalid quantity")
	}
	status := int64(*w.Status)
	if status == 4 && filled < count {
		return errors.New("filled status with insufficient tradeCount")
	}
	tradePrice := int64(0)
	if w.TradePrice != nil {
		tradePrice = int64(*w.TradePrice)
		if tradePrice < 0 {
			return errors.New("negative tradePrice")
		}
	}
	var avg *broker.PriceCents
	if filled > 0 && tradePrice > 0 {
		cents, err := scaledPriceToCents(tradePrice, priceDec)
		if err != nil {
			return err
		}
		v := broker.PriceCents(cents)
		avg = &v
	}
	*o = Order{
		ID:            *w.ID,
		SecCode:       *w.SecCode,
		Status:        *w.Status,
		Drt:           *w.Drt,
		PriceDec:      *w.PriceDec,
		Price:         *w.Price,
		Count:         *w.Count,
		TradeCount:    *w.TradeCount,
		TradePrice:    IntLike(tradePrice),
		Time:          *w.Time,
		AvgPriceCents: avg,
	}
	return nil
}

type OrdersData struct {
	Orders      []Order
	InvalidRows int
}

func (d *OrdersData) UnmarshalJSON(b []byte) error {
	var aux struct {
		Orders json.RawMessage `json:"orders"`
	}
	if err := json.Unmarshal(b, &aux); err != nil {
		return err
	}
	trimmed := bytes.TrimSpace(aux.Orders)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return errors.New("missing orders")
	}
	var rows []json.RawMessage
	if err := json.Unmarshal(trimmed, &rows); err != nil {
		return err
	}
	d.Orders = make([]Order, 0, len(rows))
	d.InvalidRows = 0
	for _, raw := range rows {
		var o Order
		if err := json.Unmarshal(raw, &o); err != nil {
			d.InvalidRows++
			continue
		}
		d.Orders = append(d.Orders, o)
	}
	return nil
}

// TradeData parses the multi-shape trade response data into a single order id.
type TradeData struct {
	ID string
}

func (t *TradeData) UnmarshalJSON(b []byte) error {
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return errors.New("missing trade data")
	}
	switch {
	case trimmed[0] == '"' || trimmed[0] == '-' || (trimmed[0] >= '0' && trimmed[0] <= '9'):
		var s StringLike
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		t.ID = string(s)
		return nil
	case trimmed[0] == '{':
		var w struct {
			OrderID      *StringLike `json:"orderID"`
			OrderIDCamel *StringLike `json:"orderId"`
			ID           *StringLike `json:"id"`
			Result       *struct {
				OrderID *StringLike `json:"orderID"`
			} `json:"result"`
		}
		if err := json.Unmarshal(trimmed, &w); err != nil {
			return err
		}
		candidates := []*StringLike{w.OrderID, w.OrderIDCamel, w.ID}
		if w.Result != nil {
			candidates = append(candidates, w.Result.OrderID)
		}
		for _, c := range candidates {
			if c != nil && strings.TrimSpace(string(*c)) != "" {
				t.ID = string(*c)
				return nil
			}
		}
		return nil
	default:
		return fmt.Errorf("unsupported trade data form")
	}
}

type CancelData struct {
	Rmsg StringLike `json:"rmsg"`
}

func (d *CancelData) UnmarshalJSON(b []byte) error {
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		d.Rmsg = ""
		return nil
	}
	if trimmed[0] == '"' {
		var s StringLike
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		d.Rmsg = s
		return nil
	}
	var w struct {
		Rmsg *StringLike `json:"rmsg"`
	}
	if err := json.Unmarshal(trimmed, &w); err != nil {
		return err
	}
	if w.Rmsg != nil {
		d.Rmsg = *w.Rmsg
	}
	return nil
}
