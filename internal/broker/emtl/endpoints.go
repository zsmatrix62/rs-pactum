package emtl

import (
	"net/http"
	"net/url"
	"strings"
)

const JYWGBase = "https://jywg.18.cn"

const userAgent = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/114.0.0.0 Safari/537.36"

// Tag identifies an EMTL query/command endpoint.
type Tag int

const (
	TagQueryAssetAndPos Tag = iota
	TagQueryOrders
	TagQueryTrades
	TagQueryHisOrders
	TagQueryHisTrades
	TagQueryFundsFlow
	TagQueryPositions
	TagCreateOrder
	TagCancelOrder
	TagQueryCreditPosition
)

func (t Tag) String() string {
	switch t {
	case TagQueryAssetAndPos:
		return "query_asset_and_pos"
	case TagQueryOrders:
		return "query_orders"
	case TagQueryTrades:
		return "query_trades"
	case TagQueryHisOrders:
		return "query_his_orders"
	case TagQueryHisTrades:
		return "query_his_trades"
	case TagQueryFundsFlow:
		return "query_funds_flow"
	case TagQueryPositions:
		return "query_positions"
	case TagCreateOrder:
		return "create_order"
	case TagCancelOrder:
		return "cancel_order"
	case TagQueryCreditPosition:
		return "query_credit_position"
	default:
		return "unknown"
	}
}

// Endpoints stores the configured base URL and derives every endpoint URL and
// the Host/Origin headers from it. When BaseURL is empty the production site
// is used.
type Endpoints struct {
	BaseURL string
	Origin  string
	Host    string
}

func newEndpoints(base string) Endpoints {
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		base = JYWGBase
	}
	origin := base
	host := ""
	if u, err := url.Parse(base); err == nil && u.Scheme != "" && u.Host != "" {
		origin = u.Scheme + "://" + u.Host
		host = u.Host
	} else {
		origin = JYWGBase
		host = strings.TrimPrefix(strings.TrimPrefix(JYWGBase, "https://"), "http://")
	}
	return Endpoints{BaseURL: base, Origin: origin, Host: host}
}

func (e Endpoints) Captcha() string {
	return e.BaseURL + "/Login/YZM?randNum="
}

func (e Endpoints) Login() string {
	return e.BaseURL + "/Login/Authentication?validatekey="
}

func (e Endpoints) TradeBuy() string {
	return e.BaseURL + "/Trade/Buy"
}

func (e Endpoints) LoginReferer() string {
	return e.BaseURL + "/Login?el=1&clear=&returl=%2fTrade%2fBuy"
}

func (e Endpoints) Query(tag Tag) string {
	path := ""
	switch tag {
	case TagQueryAssetAndPos:
		path = "/Com/queryAssetAndPositionV1"
	case TagQueryOrders:
		path = "/Search/GetOrdersData"
	case TagQueryTrades:
		path = "/Search/GetDealData"
	case TagQueryHisOrders:
		path = "/Search/GetHisOrdersData"
	case TagQueryHisTrades:
		path = "/Search/GetHisDealData"
	case TagQueryFundsFlow:
		path = "/Search/GetFundsFlow"
	case TagQueryPositions:
		path = "/Search/GetStockList"
	case TagCreateOrder:
		path = "/Trade/SubmitTradeV2"
	case TagCancelOrder:
		path = "/Trade/RevokeOrders"
	case TagQueryCreditPosition:
		path = "/MarginSearch/queryCreditNewPosV2"
	}
	return e.BaseURL + path + "?validatekey="
}

func (e Endpoints) setBaseHeaders(req *http.Request) {
	req.Host = e.Host
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Origin", e.Origin)
}
