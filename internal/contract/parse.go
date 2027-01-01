package contract

import (
	"encoding/json"
	"regexp"
	"strconv"
	"time"
)

var (
	idPattern     = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,64}$`)
	symbolPattern = regexp.MustCompile(`^[0-9]{6}\.(SH|SZ|BJ)$`)
)

func validID(s string) bool           { return idPattern.MatchString(s) }
func validSymbolSyntax(s Symbol) bool { return symbolPattern.MatchString(string(s)) }

// ValidSymbol reports whether s matches the pactum symbol syntax (000000.SH/SZ/BJ).
func ValidSymbol(s Symbol) bool { return validSymbolSyntax(s) }

// ParseCreateContract strictly decodes and validates a contract creation request.
func ParseCreateContract(raw []byte) (Spec, error) {
	var spec Spec
	d := NewStrictDecoder(raw)
	var (
		clientID, typ, accountKey, symbol string
		qty                               Quantity
		price                             Price
		params                            Params
		paramsSet                         bool
		paramsSeen                        []string
		validUntil                        time.Time
		cancelAfter                       *int64
	)
	handlers := map[string]func(*StrictDecoder, string) error{
		"client_contract_id": func(d *StrictDecoder, path string) error {
			v, err := d.String(path)
			if err != nil {
				return err
			}
			if !validID(v) {
				return FieldErrorf(path, "must be 1-64 chars of [A-Za-z0-9._:-]")
			}
			clientID = v
			return nil
		},
		"type": func(d *StrictDecoder, path string) error {
			v, err := d.String(path)
			if err != nil {
				return err
			}
			if !ContractType(v).Valid() {
				return FieldErrorf(path, "must be one of buy, sell, repeat_buy, repeat_sell")
			}
			typ = v
			return nil
		},
		"account_key": func(d *StrictDecoder, path string) error {
			v, err := d.String(path)
			if err != nil {
				return err
			}
			if v == "" {
				return FieldErrorf(path, "must not be empty")
			}
			accountKey = v
			return nil
		},
		"symbol": func(d *StrictDecoder, path string) error {
			v, err := d.String(path)
			if err != nil {
				return err
			}
			s := Symbol(v)
			if !validSymbolSyntax(s) {
				return FieldErrorf(path, "must match ^[0-9]{6}\\.(SH|SZ|BJ)$")
			}
			if len(v) >= 3 && v[len(v)-2:] == "BJ" {
				return FieldErrorf(path, "BJ symbols are not supported in this version")
			}
			symbol = v
			return nil
		},
		"quantity": func(d *StrictDecoder, path string) error {
			q, err := parseQuantity(d, path)
			if err != nil {
				return err
			}
			qty = q
			return nil
		},
		"valid_until": func(d *StrictDecoder, path string) error {
			t, err := d.Timestamp(path)
			if err != nil {
				return err
			}
			validUntil = t.UTC()
			return nil
		},
		"price": func(d *StrictDecoder, path string) error {
			pr, err := parsePrice(d, path)
			if err != nil {
				return err
			}
			price = pr
			return nil
		},
		"cancel_after_seconds": func(d *StrictDecoder, path string) error {
			v, err := d.Int64(path, 1, 1<<62)
			if err != nil {
				return err
			}
			cancelAfter = &v
			return nil
		},
		"params": func(d *StrictDecoder, path string) error {
			paramsSet = true
			// Type may be parsed after params in the JSON object; decode shape-exhaustively
			// after inspecting type using a permissive two-pass only for ordering: defer handling.
			// To preserve exact field paths we parse into a raw-free recursive schema now using
			// temporary type if type is not yet known. JSON order should not matter, so we
			// record whether this is an object and parse after top-level fields.
			// Fast path: token stream cannot be re-read; decode object generically is forbidden.
			// We therefore require params to be parsed with the handler map derived from type;
			// if type appeared later, we cannot know. Order-independent handling uses the union
			// rules: base allows no fields; repeat allows repeat fields. We parse union fields
			// and reject core fields only after type is known.
			p, seen, err := parseParamsUnion(d, path)
			if err != nil {
				return err
			}
			params = p
			paramsSeen = seen
			return nil
		},
	}
	if err := d.Object("", []string{"client_contract_id", "type", "account_key", "symbol", "quantity", "valid_until", "price"}, handlers); err != nil {
		return Spec{}, err
	}
	if err := d.End(); err != nil {
		return Spec{}, err
	}
	ct := ContractType(typ)
	if !ct.IsRepeat() {
		if paramsSet && len(paramsSeen) > 0 {
			return Spec{}, FieldErrorf("params."+paramsSeen[0], "not allowed for base contract")
		}
		params = Params{}
	} else {
		if !paramsSet || params.MaxCount == 0 {
			return Spec{}, FieldErrorf("params.max_count", "is required")
		}
		if params.DailyMaxCount != nil && *params.DailyMaxCount > params.MaxCount {
			return Spec{}, FieldErrorf("params.daily_max_count", "must be <= params.max_count")
		}
		if params.InflightPolicy == "" {
			params.InflightPolicy = InflightReject
		}
	}
	spec = Spec{
		ClientContractID:   ClientContractID(clientID),
		Type:               ct,
		TypeVersion:        ct.CurrentVersion(),
		AccountKey:         AccountKey(accountKey),
		Symbol:             Symbol(symbol),
		Quantity:           qty,
		Price:              price,
		Params:             params,
		CancelAfterSeconds: cancelAfter,
		ValidUntil:         validUntil,
	}
	return spec, nil
}

func parseQuantity(d *StrictDecoder, path string) (Quantity, error) {
	var q Quantity
	handlers := map[string]func(*StrictDecoder, string) error{
		"unit": func(d *StrictDecoder, p string) error {
			v, err := d.String(p)
			if err != nil {
				return err
			}
			if !QuantityUnit(v).Valid() {
				return FieldErrorf(p, "must be shares or amount")
			}
			q.Unit = QuantityUnit(v)
			return nil
		},
		"value": func(d *StrictDecoder, p string) error {
			v, err := d.Int64(p, 1, 1<<62)
			if err != nil {
				return err
			}
			q.Value = v
			return nil
		},
	}
	if err := d.Object(path, []string{"unit", "value"}, handlers); err != nil {
		return Quantity{}, err
	}
	return q, nil
}

func parsePrice(d *StrictDecoder, path string) (Price, error) {
	var p Price
	handlers := map[string]func(*StrictDecoder, string) error{
		"mode": func(d *StrictDecoder, fpath string) error {
			v, err := d.String(fpath)
			if err != nil {
				return err
			}
			if !PriceMode(v).Valid() {
				return FieldErrorf(fpath, "must be limit, opponent, or market_protection")
			}
			p.Mode = PriceMode(v)
			return nil
		},
		"limit_price": func(d *StrictDecoder, fpath string) error {
			v, err := d.PriceCents(fpath)
			if err != nil {
				return err
			}
			p.LimitPriceCents = v
			return nil
		},
		"slippage": func(d *StrictDecoder, fpath string) error {
			s, err := parseSlippage(d, fpath)
			if err != nil {
				return err
			}
			p.Slippage = &s
			return nil
		},
	}
	// We need mode-aware field presence; decode into temp markers first.
	var hasLimit, hasSlippage bool
	origLimit := handlers["limit_price"]
	origSlip := handlers["slippage"]
	handlers["limit_price"] = func(d *StrictDecoder, fpath string) error { hasLimit = true; return origLimit(d, fpath) }
	handlers["slippage"] = func(d *StrictDecoder, fpath string) error { hasSlippage = true; return origSlip(d, fpath) }
	if err := d.Object(path, []string{"mode"}, handlers); err != nil {
		return Price{}, err
	}
	switch p.Mode {
	case PriceLimit:
		if hasSlippage {
			return Price{}, FieldErrorf(joinField(path, "slippage"), "must be omitted when mode is limit")
		}
		if !hasLimit || p.LimitPriceCents <= 0 {
			return Price{}, FieldErrorf(joinField(path, "limit_price"), "limit mode requires a positive limit_price")
		}
	case PriceOpponent:
		if hasLimit {
			return Price{}, FieldErrorf(joinField(path, "limit_price"), "must be omitted when mode is opponent")
		}
		if !hasSlippage || p.Slippage == nil {
			return Price{}, FieldErrorf(joinField(path, "slippage"), "opponent mode requires slippage")
		}
	case PriceMarketProtection:
		if hasLimit {
			return Price{}, FieldErrorf(joinField(path, "limit_price"), "must be omitted when mode is market_protection")
		}
		if hasSlippage {
			return Price{}, FieldErrorf(joinField(path, "slippage"), "must be omitted when mode is market_protection")
		}
	}
	return p, nil
}

func parseSlippage(d *StrictDecoder, path string) (Slippage, error) {
	var s Slippage
	handlers := map[string]func(*StrictDecoder, string) error{
		"type": func(d *StrictDecoder, fpath string) error {
			v, err := d.String(fpath)
			if err != nil {
				return err
			}
			if !SlippageType(v).Valid() {
				return FieldErrorf(fpath, "must be none, bps, or amount_cents")
			}
			s.Type = SlippageType(v)
			return nil
		},
		"value": func(d *StrictDecoder, fpath string) error {
			v, err := d.Int64(fpath, 1, 1000000)
			if err != nil {
				return err
			}
			s.Value = v
			return nil
		},
	}
	// value upper bound differs for bps (2000) vs amount_cents (1,000,000):
	// parse permissively then validate after type known.
	var valueSet bool
	origValue := handlers["value"]
	handlers["value"] = func(d *StrictDecoder, fpath string) error {
		valueSet = true
		return origValue(d, fpath)
	}
	if err := d.Object(path, []string{"type"}, handlers); err != nil {
		return Slippage{}, err
	}
	switch s.Type {
	case SlippageNone:
		if valueSet {
			return Slippage{}, FieldErrorf(joinField(path, "value"), "must be omitted when type is none")
		}
	case SlippageBps:
		if !valueSet || s.Value < 1 || s.Value > 2000 {
			return Slippage{}, FieldErrorf(joinField(path, "value"), "must be 1..2000 for bps")
		}
	case SlippageAmountCents:
		if !valueSet || s.Value < 1 || s.Value > 1000000 {
			return Slippage{}, FieldErrorf(joinField(path, "value"), "must be 1..1000000 for amount_cents")
		}
	}
	return s, nil
}

// parseParamsUnion parses fields valid for repeat contracts. Base empty params is
// handled by the caller; unexpected fields are rejected with exact paths.
func parseParamsUnion(d *StrictDecoder, path string) (Params, []string, error) {
	var p Params
	var seen []string
	handlers := map[string]func(*StrictDecoder, string) error{
		"max_count": func(d *StrictDecoder, fpath string) error {
			seen = append(seen, "max_count")
			v, err := d.Int64(fpath, 1, 1<<62)
			if err != nil {
				return err
			}
			p.MaxCount = v
			return nil
		},
		"daily_max_count": func(d *StrictDecoder, fpath string) error {
			seen = append(seen, "daily_max_count")
			v, err := d.Int64(fpath, 1, 1<<62)
			if err != nil {
				return err
			}
			p.DailyMaxCount = &v
			return nil
		},
		"max_days": func(d *StrictDecoder, fpath string) error {
			seen = append(seen, "max_days")
			v, err := d.Int64(fpath, 1, 1<<62)
			if err != nil {
				return err
			}
			p.MaxDays = &v
			return nil
		},
		"inflight_policy": func(d *StrictDecoder, fpath string) error {
			seen = append(seen, "inflight_policy")
			v, err := d.String(fpath)
			if err != nil {
				return err
			}
			if !InflightPolicy(v).Valid() {
				return FieldErrorf(fpath, "must be reject or queue")
			}
			p.InflightPolicy = InflightPolicy(v)
			return nil
		},
	}
	if err := d.Object(path, nil, handlers); err != nil {
		return Params{}, nil, err
	}
	return p, seen, nil
}

// ParseSignal strictly decodes a signal request.
func ParseSignal(raw []byte) (SignalInput, error) {
	var in SignalInput
	d := NewStrictDecoder(raw)
	var occurred time.Time
	handlers := map[string]func(*StrictDecoder, string) error{
		"signal_id": func(d *StrictDecoder, path string) error {
			v, err := d.String(path)
			if err != nil {
				return err
			}
			if !validID(v) {
				return FieldErrorf(path, "must be 1-64 chars of [A-Za-z0-9._:-]")
			}
			in.SignalID = SignalID(v)
			return nil
		},
		"kind": func(d *StrictDecoder, path string) error {
			v, err := d.String(path)
			if err != nil {
				return err
			}
			if !SignalKind(v).Valid() {
				return FieldErrorf(path, "must be buy or sell")
			}
			in.Kind = SignalKind(v)
			return nil
		},
		"occurred_at": func(d *StrictDecoder, path string) error {
			t, err := d.Timestamp(path)
			if err != nil {
				return err
			}
			occurred = t.UTC()
			return nil
		},
		"expires_at": func(d *StrictDecoder, path string) error {
			t, err := d.Timestamp(path)
			if err != nil {
				return err
			}
			u := t.UTC()
			in.ExpiresAt = &u
			return nil
		},
	}
	if err := d.Object("", []string{"signal_id", "kind", "occurred_at"}, handlers); err != nil {
		return SignalInput{}, err
	}
	if err := d.End(); err != nil {
		return SignalInput{}, err
	}
	if in.ExpiresAt != nil && !in.ExpiresAt.After(occurred) {
		return SignalInput{}, FieldErrorf("expires_at", "must be later than occurred_at")
	}
	in.OccurredAt = occurred
	return in, nil
}

// UnmarshalJSON for Price is used only for stored internal JSON snapshots.
func (p *Price) UnmarshalJSON(data []byte) error {
	var raw struct {
		Mode       PriceMode   `json:"mode"`
		LimitPrice json.Number `json:"limit_price"`
		Slippage   *Slippage   `json:"slippage"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	p.Mode = raw.Mode
	p.LimitPriceCents = 0
	if raw.LimitPrice != "" {
		cents, err := parseYuanNumber(string(raw.LimitPrice))
		if err != nil {
			return err
		}
		p.LimitPriceCents = cents
	}
	p.Slippage = raw.Slippage
	return nil
}

func parseYuanNumber(s string) (PriceCents, error) {
	parts := split2(s, '.')
	if len(parts) > 2 {
		return 0, FieldErrorf("limit_price", "invalid number")
	}
	whole, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || whole < 0 {
		return 0, FieldErrorf("limit_price", "invalid number")
	}
	frac := int64(0)
	if len(parts) == 2 {
		f := parts[1]
		if len(f) > 2 {
			return 0, FieldErrorf("limit_price", "too many decimals")
		}
		if len(f) == 1 {
			f += "0"
		}
		if f != "" {
			frac, err = strconv.ParseInt(f, 10, 64)
			if err != nil {
				return 0, FieldErrorf("limit_price", "invalid number")
			}
		}
	}
	return PriceCents(whole*100 + frac), nil
}

func split2(s string, sep byte) []string {
	idx := -1
	for i := 0; i < len(s); i++ {
		if s[i] == sep {
			idx = i
			break
		}
	}
	if idx < 0 {
		return []string{s}
	}
	return []string{s[:idx], s[idx+1:]}
}

func (p *Params) UnmarshalJSON(data []byte) error {
	var raw struct {
		MaxCount       int64          `json:"max_count"`
		DailyMaxCount  *int64         `json:"daily_max_count"`
		MaxDays        *int64         `json:"max_days"`
		InflightPolicy InflightPolicy `json:"inflight_policy"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	p.MaxCount = raw.MaxCount
	p.DailyMaxCount = raw.DailyMaxCount
	p.MaxDays = raw.MaxDays
	p.InflightPolicy = raw.InflightPolicy
	if p.MaxCount > 0 && p.InflightPolicy == "" {
		p.InflightPolicy = InflightReject
	}
	return nil
}
