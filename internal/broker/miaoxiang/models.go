package miaoxiang

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math"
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

// Cents converts a money amount to cents using half-up rounding, matching the
// Rust adapter's money_cents helper.
func (d DecLike) Cents() (int64, error) {
	s := strings.TrimSpace(string(d))
	if s == "" {
		return 0, errors.New("missing decimal")
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, errors.New("invalid decimal")
	}
	cents := math.Round(v * 100)
	if math.IsNaN(cents) || math.IsInf(cents, 0) || cents >= 9223372036854775808.0 || cents < -9223372036854775808.0 {
		return 0, errors.New("decimal overflow")
	}
	return int64(cents), nil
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

// CodeLike matches serde_json's code handling: strings and numbers are
// stringified; any other shape (including null/missing) becomes empty and is
// treated as a non-success reply.
type CodeLike string

func (c *CodeLike) UnmarshalJSON(b []byte) error {
	t := bytes.TrimSpace(b)
	if len(t) == 0 {
		*c = ""
		return nil
	}
	if t[0] == '"' {
		var s string
		if err := json.Unmarshal(t, &s); err != nil {
			*c = ""
			return nil
		}
		*c = CodeLike(s)
		return nil
	}
	if t[0] == '-' || (t[0] >= '0' && t[0] <= '9') {
		*c = CodeLike(string(t))
		return nil
	}
	*c = ""
	return nil
}

func (c CodeLike) success() bool { return c == "200" || c == "0" }

// MessageLike matches serde_json's message handling: string values are
// unescaped, other non-null JSON values become their compact serialization,
// and missing/null becomes empty.
type MessageLike string

func (m *MessageLike) UnmarshalJSON(b []byte) error {
	t := bytes.TrimSpace(b)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		*m = ""
		return nil
	}
	if t[0] == '"' {
		var s string
		if err := json.Unmarshal(t, &s); err == nil {
			*m = MessageLike(s)
			return nil
		}
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, t); err == nil {
		*m = MessageLike(compact.String())
	} else {
		*m = MessageLike(string(t))
	}
	return nil
}

// Envelope is the common {code,message,data} response wrapper.
// Data stays raw here so business failures do not require decoding a success payload.
type Envelope[T any] struct {
	Code    CodeLike        `json:"code"`
	Message MessageLike     `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func (e *Envelope[T]) success() bool {
	return e != nil && e.Code.success()
}

func (e *Envelope[T]) codeValue() string {
	if e == nil {
		return ""
	}
	return string(e.Code)
}

func (e *Envelope[T]) message() string {
	if e == nil {
		return ""
	}
	return string(e.Message)
}

func (e *Envelope[T]) decodeData() (*T, error) {
	var v T
	if e == nil {
		return &v, nil
	}
	trimmed := bytes.TrimSpace(e.Data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return &v, nil
	}
	if err := json.Unmarshal(trimmed, &v); err != nil {
		return nil, err
	}
	return &v, nil
}

func rawStringValue(raw json.RawMessage) (string, bool) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || t[0] != '"' {
		return "", false
	}
	var s string
	if err := json.Unmarshal(t, &s); err != nil {
		return "", false
	}
	return s, true
}

func rawIntValue(raw json.RawMessage) (int64, bool) {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 {
		return 0, false
	}
	if t[0] == '"' {
		s, ok := rawStringValue(t)
		if !ok {
			return 0, false
		}
		v, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
		if err != nil {
			return 0, false
		}
		return v, true
	}
	if t[0] == '-' || (t[0] >= '0' && t[0] <= '9') {
		v, err := strconv.ParseInt(string(t), 10, 64)
		if err != nil {
			return 0, false
		}
		return v, true
	}
	return 0, false
}

func rawIntDefault(raw json.RawMessage, def int64) int64 {
	if v, ok := rawIntValue(raw); ok {
		return v
	}
	return def
}

type PositionsData struct {
	AvailBalance  DecLike    `json:"availBalance"`
	TotalAssets   DecLike    `json:"totalAssets"`
	TotalPosValue DecLike    `json:"totalPosValue"`
	TotalProfit   DecLike    `json:"totalProfit"`
	PosCount      *IntLike   `json:"posCount"`
	PosList       []Position `json:"posList"`
}

func parseDecLike(raw json.RawMessage) DecLike {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return ""
	}
	if t[0] == '"' {
		if s, ok := rawStringValue(t); ok {
			return DecLike(s)
		}
		return ""
	}
	if t[0] == '-' || (t[0] >= '0' && t[0] <= '9') {
		return DecLike(string(t))
	}
	return ""
}

func (d *PositionsData) UnmarshalJSON(b []byte) error {
	*d = PositionsData{}
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil
	}
	var w struct {
		AvailBalance  json.RawMessage `json:"availBalance"`
		TotalAssets   json.RawMessage `json:"totalAssets"`
		TotalPosValue json.RawMessage `json:"totalPosValue"`
		TotalProfit   json.RawMessage `json:"totalProfit"`
		PosCount      json.RawMessage `json:"posCount"`
		PosList       json.RawMessage `json:"posList"`
	}
	if err := json.Unmarshal(trimmed, &w); err != nil {
		return nil
	}
	d.AvailBalance = parseDecLike(w.AvailBalance)
	d.TotalAssets = parseDecLike(w.TotalAssets)
	d.TotalPosValue = parseDecLike(w.TotalPosValue)
	d.TotalProfit = parseDecLike(w.TotalProfit)
	if v, ok := rawIntValue(w.PosCount); ok {
		x := IntLike(v)
		d.PosCount = &x
	}
	pt := bytes.TrimSpace(w.PosList)
	if len(pt) > 0 && pt[0] == '[' {
		var rows []json.RawMessage
		if err := json.Unmarshal(pt, &rows); err == nil {
			d.PosList = make([]Position, 0, len(rows))
			for _, raw := range rows {
				var p Position
				if err := json.Unmarshal(raw, &p); err == nil {
					d.PosList = append(d.PosList, p)
				}
			}
		}
	}
	return nil
}

type Position struct {
	SecCode    StringLike `json:"secCode"`
	SecName    StringLike `json:"secName"`
	Count      *IntLike   `json:"count"`
	AvailCount *IntLike   `json:"availCount"`
	PriceDec   *IntLike   `json:"priceDec"`
	Price      *IntLike   `json:"price"`
	DayProfit  DecLike    `json:"dayProfit"`
}

func (p *Position) UnmarshalJSON(b []byte) error {
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("position is not an object")
	}
	var w struct {
		SecCode    json.RawMessage `json:"secCode"`
		SecName    json.RawMessage `json:"secName"`
		Count      json.RawMessage `json:"count"`
		AvailCount json.RawMessage `json:"availCount"`
		PriceDec   json.RawMessage `json:"priceDec"`
		Price      json.RawMessage `json:"price"`
		DayProfit  json.RawMessage `json:"dayProfit"`
	}
	if err := json.Unmarshal(trimmed, &w); err != nil {
		return err
	}
	code, ok := rawStringValue(w.SecCode)
	if !ok {
		return errors.New("missing secCode")
	}
	*p = Position{SecCode: StringLike(code)}
	if name, ok := rawStringValue(w.SecName); ok {
		p.SecName = StringLike(name)
	}
	if v, ok := rawIntValue(w.Count); ok {
		x := IntLike(v)
		p.Count = &x
	}
	if v, ok := rawIntValue(w.AvailCount); ok {
		x := IntLike(v)
		p.AvailCount = &x
	}
	if v, ok := rawIntValue(w.PriceDec); ok {
		x := IntLike(v)
		p.PriceDec = &x
	}
	if v, ok := rawIntValue(w.Price); ok {
		x := IntLike(v)
		p.Price = &x
	}
	p.DayProfit = parseDecLike(w.DayProfit)
	return nil
}

type Order struct {
	ID             StringLike
	SecCode        StringLike
	SecName        StringLike
	Status         IntLike
	Drt            IntLike
	PriceDec       IntLike
	Price          IntLike
	Count          IntLike
	TradeCount     IntLike
	TradePrice     IntLike
	Time           IntLike
	AvgPriceCents  *broker.PriceCents
	AvgPriceMicros *broker.PriceMicros
}

func (o *Order) UnmarshalJSON(b []byte) error {
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("order is not an object")
	}
	var w struct {
		ID         json.RawMessage `json:"id"`
		SecCode    json.RawMessage `json:"secCode"`
		SecName    json.RawMessage `json:"secName"`
		Status     json.RawMessage `json:"status"`
		Drt        json.RawMessage `json:"drt"`
		PriceDec   json.RawMessage `json:"priceDec"`
		Price      json.RawMessage `json:"price"`
		Count      json.RawMessage `json:"count"`
		TradeCount json.RawMessage `json:"tradeCount"`
		TradePrice json.RawMessage `json:"tradePrice"`
		Time       json.RawMessage `json:"time"`
	}
	if err := json.Unmarshal(trimmed, &w); err != nil {
		return err
	}
	id, ok := rawStringValue(w.ID)
	if !ok {
		return errors.New("missing order id")
	}
	code, ok := rawStringValue(w.SecCode)
	if !ok {
		return errors.New("missing secCode")
	}
	status := rawIntDefault(w.Status, 0)
	drt := rawIntDefault(w.Drt, 0)
	priceDec := rawIntDefault(w.PriceDec, 2)
	if priceDec < 0 {
		priceDec = 0
	} else if priceDec > math.MaxUint32 {
		priceDec = 2
	}
	price := rawIntDefault(w.Price, 0)
	count := rawIntDefault(w.Count, 0)
	tradeCount := rawIntDefault(w.TradeCount, 0)
	tradePrice := rawIntDefault(w.TradePrice, 0)
	ts := rawIntDefault(w.Time, 0)
	name, _ := rawStringValue(w.SecName)
	*o = Order{
		ID:         StringLike(strings.TrimSpace(id)),
		SecCode:    StringLike(strings.TrimSpace(code)),
		SecName:    StringLike(strings.TrimSpace(name)),
		Status:     IntLike(status),
		Drt:        IntLike(drt),
		PriceDec:   IntLike(priceDec),
		Price:      IntLike(price),
		Count:      IntLike(count),
		TradeCount: IntLike(tradeCount),
		TradePrice: IntLike(tradePrice),
		Time:       IntLike(ts),
	}
	if filled := tradeCount; filled > 0 {
		effective := tradePrice
		if effective <= 0 {
			effective = price
		}
		if effective > 0 {
			if cents, err := scaledPriceToCents(effective, priceDec); err == nil && cents > 0 {
				v := broker.PriceCents(cents)
				o.AvgPriceCents = &v
			}
			if micros, err := scaledPriceToMicros(effective, priceDec); err == nil && micros > 0 {
				m := broker.PriceMicros(micros)
				o.AvgPriceMicros = &m
			}
		}
	}
	return nil
}

func scaledPriceToMicros(value, priceDec int64) (int64, error) {
	if priceDec < 0 {
		return 0, errors.New("priceDec out of range")
	}
	if priceDec <= 6 {
		mult := int64(1)
		for i := priceDec; i < 6; i++ {
			mult *= 10
		}
		if value > math.MaxInt64/mult || value < math.MinInt64/mult {
			return 0, errors.New("price overflow")
		}
		return value * mult, nil
	}
	exp := priceDec - 6
	if exp >= 20 {
		return 0, nil
	}
	var divisor uint64 = 1
	for i := int64(0); i < exp; i++ {
		divisor *= 10
	}
	neg := value < 0
	var abs uint64
	if neg {
		abs = uint64(-(value + 1)) + 1
	} else {
		abs = uint64(value)
	}
	q := abs / divisor
	rem := abs % divisor
	if rem >= divisor/2 {
		q++
	}
	if q > uint64(math.MaxInt64) {
		return 0, errors.New("price overflow")
	}
	out := int64(q)
	if neg {
		out = -out
	}
	return out, nil
}

func scaledPriceToCents(value, priceDec int64) (int64, error) {
	if priceDec < 0 {
		return 0, errors.New("priceDec out of range")
	}
	if priceDec <= 2 {
		mult := int64(1)
		for i := int64(0); i < 2-priceDec; i++ {
			mult *= 10
		}
		if value > math.MaxInt64/mult || value < math.MinInt64/mult {
			return 0, errors.New("price overflow")
		}
		return value * mult, nil
	}
	exp := priceDec - 2
	if exp >= 20 {
		return 0, nil
	}
	var divisor uint64 = 1
	for i := int64(0); i < exp; i++ {
		divisor *= 10
	}
	neg := value < 0
	var abs uint64
	if neg {
		abs = uint64(-(value + 1)) + 1
	} else {
		abs = uint64(value)
	}
	q := abs / divisor
	rem := abs % divisor
	if rem >= divisor/2 {
		q++
	}
	if q > uint64(math.MaxInt64) {
		return 0, errors.New("price overflow")
	}
	out := int64(q)
	if neg {
		out = -out
	}
	return out, nil
}

type OrdersData struct {
	Orders      []Order
	InvalidRows int
}

func (d *OrdersData) UnmarshalJSON(b []byte) error {
	*d = OrdersData{Orders: []Order{}}
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil
	}
	var w struct {
		Orders json.RawMessage `json:"orders"`
	}
	if err := json.Unmarshal(trimmed, &w); err != nil {
		return nil
	}
	t := bytes.TrimSpace(w.Orders)
	if len(t) == 0 || bytes.Equal(t, []byte("null")) {
		return nil
	}
	var rows []json.RawMessage
	if err := json.Unmarshal(t, &rows); err != nil {
		return nil
	}
	d.Orders = make([]Order, 0, len(rows))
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
	*t = TradeData{}
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if trimmed[0] == '"' {
		if s, ok := rawStringValue(trimmed); ok && s != "" {
			t.ID = s
		}
		return nil
	}
	if trimmed[0] != '{' {
		return nil
	}
	var w struct {
		OrderID      json.RawMessage `json:"orderID"`
		OrderIDCamel json.RawMessage `json:"orderId"`
		ID           json.RawMessage `json:"id"`
		Result       json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(trimmed, &w); err != nil {
		return nil
	}
	keys := []json.RawMessage{w.OrderID, w.OrderIDCamel, w.ID}
	rt := bytes.TrimSpace(w.Result)
	if len(rt) > 0 && rt[0] == '{' {
		var rw struct {
			OrderID json.RawMessage `json:"orderID"`
		}
		if err := json.Unmarshal(rt, &rw); err == nil && len(bytes.TrimSpace(rw.OrderID)) > 0 {
			keys = append(keys, rw.OrderID)
		}
	}
	for _, raw := range keys {
		kt := bytes.TrimSpace(raw)
		if len(kt) == 0 {
			continue
		}
		if s, ok := rawStringValue(kt); ok {
			t.ID = s
		}
		return nil
	}
	return nil
}

type CancelData struct {
	Rmsg StringLike `json:"rmsg"`
}

func (d *CancelData) UnmarshalJSON(b []byte) error {
	*d = CancelData{}
	trimmed := bytes.TrimSpace(b)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return nil
	}
	var w struct {
		Rmsg json.RawMessage `json:"rmsg"`
	}
	if err := json.Unmarshal(trimmed, &w); err != nil {
		return nil
	}
	if s, ok := rawStringValue(w.Rmsg); ok {
		d.Rmsg = StringLike(s)
	}
	return nil
}

func mxStatusLabel(status int64) string {
	switch status {
	case 1:
		return "未报"
	case 2:
		return "已报"
	case 3:
		return "部成"
	case 4:
		return "已成"
	case 5:
		return "部成待撤"
	case 6:
		return "已报待撤"
	case 7:
		return "部撤"
	case 8:
		return "已撤"
	case 9:
		return "废单"
	case 10:
		return "撤单失败"
	default:
		return "未知"
	}
}
