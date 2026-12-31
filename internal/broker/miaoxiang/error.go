package miaoxiang

import (
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/zsmatrix62/rs-pactum/internal/broker"
)

const maxRawSummaryRunes = 240

func sanitizeRaw(s, apiKey string) string {
	if apiKey != "" {
		s = strings.ReplaceAll(s, apiKey, "***")
	}
	s = strings.Map(func(r rune) rune {
		switch r {
		case '\r', '\n', '\t':
			return ' '
		}
		return r
	}, s)
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) > maxRawSummaryRunes {
		s = string(r[:maxRawSummaryRunes]) + "..."
	}
	return s
}

func envelopeSummary(code int64, message string) string {
	return "code=" + strconv.FormatInt(code, 10) + " message=" + message
}

func hasRateLimitKeyword(msg string) bool {
	lower := strings.ToLower(msg)
	for _, k := range []string{"频率", "频繁", "稍后再试", "rate limit", "too many"} {
		if strings.Contains(lower, k) {
			return true
		}
	}
	return false
}

func hasAuthKeyword(msg string) bool {
	lower := strings.ToLower(msg)
	for _, k := range []string{
		"apikey", "api key", "api_key", "未授权", "未认证", "认证失败", "认证",
		"鉴权", "授权失败", "unauthorized", "forbidden", "auth failed",
		"authentication", "登录失效", "登录过期", "未登录", "key无效", "key 无效",
		"无效key", "无效的key",
	} {
		if strings.Contains(lower, k) {
			return true
		}
	}
	return false
}

func parseRetryAfter(value string, now time.Time) (time.Duration, bool) {
	s := strings.TrimSpace(value)
	if s == "" {
		return 0, false
	}
	if sec, err := strconv.ParseInt(s, 10, 64); err == nil {
		if sec > 0 {
			return time.Duration(sec) * time.Second, true
		}
		return 0, false
	}
	if t, err := http.ParseTime(s); err == nil {
		if d := t.Sub(now); d > 0 {
			return d, true
		}
	}
	return 0, false
}

func addLoginAttempt(err *broker.BrokerError) *broker.BrokerError {
	if err != nil {
		err.LoginAttempts = 1
	}
	return err
}
