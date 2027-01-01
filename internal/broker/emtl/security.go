package emtl

import (
	"fmt"
	"math"
	"strings"
)

const MaxOrderAmount int64 = 1_000_000_000
const MaxQuerySize int64 = 10_000
const maxUsernameLen = 64

// ValidateUsername enforces the same restricted character set as emtl-rs.
func ValidateUsername(username string) error {
	if username == "" {
		return invalidInputError("用户名不能为空")
	}
	if len(username) > maxUsernameLen {
		return invalidInputError(fmt.Sprintf("用户名过长（最多 %d 字节）", maxUsernameLen))
	}
	if username == "." || username == ".." {
		return invalidInputError(fmt.Sprintf("用户名 %q 不合法", username))
	}
	for i := 0; i < len(username); i++ {
		c := username[i]
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '-' || c == '.' || c == '@' || c == '+'
		if !ok {
			return invalidInputError(fmt.Sprintf("用户名 %q 含非法字符，只允许字母、数字和 _- .@+", username))
		}
	}
	return nil
}

func CheckStockCode(code string) error {
	if len(code) != 6 {
		return invalidInputError(fmt.Sprintf("证券代码 %q 不合法，需要 6 位数字", code))
	}
	for i := 0; i < len(code); i++ {
		if code[i] < '0' || code[i] > '9' {
			return invalidInputError(fmt.Sprintf("证券代码 %q 不合法，需要 6 位数字", code))
		}
	}
	return nil
}

func CheckQuoteCode(code string) error {
	if len(code) != 8 || (code[:2] != "sh" && code[:2] != "sz") {
		return invalidInputError(fmt.Sprintf("行情代码 %q 不合法，需要形如 sh600000", code))
	}
	for i := 2; i < len(code); i++ {
		if code[i] < '0' || code[i] > '9' {
			return invalidInputError(fmt.Sprintf("行情代码 %q 不合法，需要形如 sh600000", code))
		}
	}
	return nil
}

func CheckMarket(market string) error {
	if market != "HA" && market != "SA" {
		return invalidInputError(fmt.Sprintf("市场 %q 不合法，只能是 HA 或 SA", market))
	}
	return nil
}

func CheckTradeType(tradeType string) error {
	if tradeType != "B" && tradeType != "S" {
		return invalidInputError(fmt.Sprintf("买卖方向 %q 不合法，只能是 B 或 S", tradeType))
	}
	return nil
}

// CheckPrice enforces Rust check_price: finite and strictly positive.
func CheckPrice(price float64) error {
	if math.IsNaN(price) || math.IsInf(price, 0) {
		return invalidInputError("委托价格必须是有限数")
	}
	if price <= 0 {
		return invalidInputError("委托价格必须大于 0")
	}
	return nil
}

func CheckPriceCents(cents int64) error {
	if cents <= 0 {
		return invalidInputError("委托价格必须大于 0")
	}
	return nil
}

func CheckAmount(amount int64) error {
	if amount <= 0 {
		return invalidInputError("委托数量必须大于 0")
	}
	if amount > MaxOrderAmount {
		return invalidInputError(fmt.Sprintf("委托数量过大（上限 %d）", MaxOrderAmount))
	}
	return nil
}

func CheckQuerySize(size int64) error {
	if size <= 0 {
		return invalidInputError("查询条数必须大于 0")
	}
	if size > MaxQuerySize {
		return invalidInputError(fmt.Sprintf("查询条数过大（上限 %d）", MaxQuerySize))
	}
	return nil
}

// CheckOrderStr validates YYYYMMDD_编号.
func CheckOrderStr(orderStr string) error {
	date, number, ok := strings.Cut(orderStr, "_")
	if !ok {
		return invalidInputError(fmt.Sprintf("委托串 %q 不合法，需要形如 20261208_264445", orderStr))
	}
	if len(date) != 8 || !allDigits(date) {
		return invalidInputError(fmt.Sprintf("委托串 %q 不合法，需要形如 20261208_264445", orderStr))
	}
	if len(number) == 0 || len(number) > 20 || !allDigits(number) {
		return invalidInputError(fmt.Sprintf("委托串 %q 不合法，需要形如 20261208_264445", orderStr))
	}
	return nil
}

// ParseSymbol maps pactum's suffix symbols (.SH/.SZ) to EMTL stock code and
// market. .BJ and bare codes are rejected as InvalidInput.
func ParseSymbol(symbol string) (stockCode, market string, err error) {
	raw := strings.TrimSpace(symbol)
	dot := strings.LastIndexByte(raw, '.')
	if dot <= 0 || dot == len(raw)-1 {
		return "", "", invalidInputError(fmt.Sprintf("证券代码 %q 不合法，需要带交易所后缀", symbol))
	}
	code := raw[:dot]
	suffix := strings.ToUpper(raw[dot+1:])
	if err := CheckStockCode(code); err != nil {
		return "", "", err
	}
	switch suffix {
	case "SH":
		if code[0] != '6' {
			return "", "", invalidInputError(fmt.Sprintf("证券代码 %q 不支持上交所市场映射", symbol))
		}
		return code, "HA", nil
	case "SZ":
		if code[0] != '0' && code[0] != '3' {
			return "", "", invalidInputError(fmt.Sprintf("证券代码 %q 不支持深交所市场映射", symbol))
		}
		return code, "SA", nil
	default:
		return "", "", invalidInputError(fmt.Sprintf("证券代码 %q 不支持的市场后缀", symbol))
	}
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
