package emtl

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestEmtTradeEncryptLengthsAndRandomness(t *testing.T) {
	ct1, err := EmtTradeEncrypt("hunter2")
	if err != nil {
		t.Fatal(err)
	}
	ct2, err := EmtTradeEncrypt("hunter2")
	if err != nil {
		t.Fatal(err)
	}
	if ct1 == ct2 {
		t.Fatal("RSA PKCS1v15 ciphertext should be randomized")
	}
	for _, ct := range []string{ct1, ct2} {
		raw, err := base64.StdEncoding.DecodeString(ct)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) != 128 {
			t.Fatalf("ciphertext block = %d, want 128", len(raw))
		}
	}
	if _, err := EmtTradeEncrypt(strings.Repeat("x", 117)); err != nil {
		t.Fatalf("117-byte plaintext should fit: %v", err)
	}
	if _, err := EmtTradeEncrypt(strings.Repeat("x", 118)); err == nil {
		t.Fatal("118-byte plaintext should be rejected")
	}
	if _, err := EmtTradeEncrypt(""); err != nil {
		t.Fatalf("empty plaintext should encrypt: %v", err)
	}
}

func TestFormatFloat(t *testing.T) {
	cases := []struct {
		in   float64
		want string
	}{
		{10, "10.0"},
		{0, "0.0"},
		{3.72, "3.72"},
		{3.7, "3.7"},
		{-0.5, "-0.5"},
	}
	for _, tc := range cases {
		if got := FormatFloat(tc.in); got != tc.want {
			t.Errorf("FormatFloat(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestPriceCentsToYuan(t *testing.T) {
	cases := map[int64]string{
		1000: "10.0",
		372:  "3.72",
		370:  "3.7",
		305:  "3.05",
		0:    "0.0",
		-80:  "-0.8",
	}
	for cents, want := range cases {
		if got := PriceCentsToYuan(cents); got != want {
			t.Errorf("PriceCentsToYuan(%d)=%q want %q", cents, got, want)
		}
	}
}

func TestParseDecimalCents(t *testing.T) {
	cases := []struct {
		in   string
		want int64
		ok   bool
	}{
		{"20180.75", 2018075, true},
		{"-80.00", -8000, true},
		{"1,234.56", 123456, true},
		{"3.720", 372, true},
		{"3.725", 373, true},
		{"3.724", 372, true},
		{".00", 0, true},
		{"0", 0, true},
		{"abc", 0, false},
		{"", 0, false},
		{".", 0, false},
		{"1.2.3", 0, false},
	}
	for _, tc := range cases {
		got, ok := ParseDecimalCents(tc.in)
		if ok != tc.ok || (ok && got != tc.want) {
			t.Errorf("ParseDecimalCents(%q)=(%d,%v), want (%d,%v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestParseSymbol(t *testing.T) {
	code, market, err := ParseSymbol("600519.SH")
	if err != nil || code != "600519" || market != "HA" {
		t.Fatalf("got %q %q %v", code, market, err)
	}
	code, market, err = ParseSymbol("000001.SZ")
	if err != nil || code != "000001" || market != "SA" {
		t.Fatalf("got %q %q %v", code, market, err)
	}
	for _, sym := range []string{"830799.BJ", "600519.SZ", "000001.SH", "600519", "abc.SH"} {
		if _, _, err := ParseSymbol(sym); err == nil || !isKind(err, ErrorKindInvalidInput) {
			t.Errorf("ParseSymbol(%q) err=%v, want InvalidInput", sym, err)
		}
	}
}

func TestCancelOutcomeKeywords(t *testing.T) {
	success := []string{
		"1247910: 您的撤单委托已提交，可至当日委托查看撤单结果",
		"撤单成功",
		"success",
		"SUCCESS: done",
	}
	for _, s := range success {
		if out := CancelOutcomeFromResponse(s); !out.Success {
			t.Errorf("CancelOutcome(%q) should succeed", s)
		}
	}
	fail := []string{
		"撤单失败",
		"已成交无法撤销",
		"部分成交后撤单",
		"撤单错误",
		"不存在",
		"fail",
		"error",
		"invalid order",
		"unsuccessful",
		"",
	}
	for _, s := range fail {
		if out := CancelOutcomeFromResponse(s); out.Success {
			t.Errorf("CancelOutcome(%q) should fail", s)
		}
	}
}

func TestOrderOutcomeParsing(t *testing.T) {
	out, err := parseOrderOutcome([]byte(`{"Status":0,"Count":1,"Data":[{"Htxh":"1","Wtbh":"1247910"}],"Errcode":0}`))
	if err != nil {
		t.Fatal(err)
	}
	if !out.Success || out.OrderNo != "1247910" || out.OrderDate != "" || out.OrderID != "" || out.DateConfirmed {
		t.Fatalf("unexpected outcome: %+v", out)
	}
	out, err = parseOrderOutcome([]byte(`{"Status":0,"Data":[{"Wtrq":"20261208","Wtbh":"1247910"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if !out.Success || out.OrderID != "20261208_1247910" || !out.DateConfirmed {
		t.Fatalf("unexpected outcome: %+v", out)
	}
	out, err = parseOrderOutcome([]byte(`{"retcode":0,"Wtrq":"20261208","Wtbh":"9"}`))
	if err != nil || !out.Success || out.OrderID != "20261208_9" {
		t.Fatalf("top-level retcode outcome: %+v %v", out, err)
	}
	for _, body := range []string{
		`{"Status":-1,"Message":"拒绝"}`,
		`{"retcode":-1,"error":"bad"}`,
		`{}`,
	} {
		out, err := parseOrderOutcome([]byte(body))
		if err != nil {
			t.Fatalf("body %s unexpected err %v", body, err)
		}
		if out.Success {
			t.Fatalf("body %s should be rejected", body)
		}
	}
	out, err = parseOrderOutcome([]byte(`{"Status":-2}`))
	if err != nil || out.Success {
		t.Fatalf("Status -2 direct parse should be rejected outcome: %+v %v", out, err)
	}
	out, err = parseOrderOutcome([]byte(`{"Status":0,"Errcode":7}`))
	if err != nil || !out.Success {
		t.Fatalf("Errcode is ignored by Rust outcome rules: %+v %v", out, err)
	}
	if _, err := parseOrderOutcome([]byte(`not json`)); !isKind(err, ErrorKindDecode) {
		t.Fatalf("bad json err=%v", err)
	}
}

func TestFillDateFromOrdersFirstMatch(t *testing.T) {
	base := &OrderOutcome{Success: true, OrderNo: "123", hasOrderNo: true}
	rows := []OrderRow{
		{Wtrq: StringLike("20261208"), Wtbh: StringLike("123")},
		{Wtrq: StringLike("20261207"), Wtbh: StringLike("999")},
	}
	if !base.FillDateFromOrders(rows) || base.OrderID != "20261208_123" {
		t.Fatalf("first match should fill: %+v", base)
	}
	if !base.FillDateFromOrders(rows) {
		t.Fatal("already confirmed should return true")
	}
	multi := &OrderOutcome{Success: true, OrderNo: "123", hasOrderNo: true}
	rows = append(rows, OrderRow{Wtrq: StringLike("20261209"), Wtbh: StringLike("123")})
	if !multi.FillDateFromOrders(rows) || multi.OrderDate != "20261208" || multi.OrderID != "20261208_123" {
		t.Fatalf("duplicate Wtbh should use first match: %+v", multi)
	}
	none := &OrderOutcome{Success: true, OrderNo: "123", hasOrderNo: true}
	if none.FillDateFromOrders([]OrderRow{{Wtrq: StringLike("20261208"), Wtbh: StringLike("999")}}) {
		t.Fatal("no match must not fill")
	}
}
