package emtl

import (
	"encoding/json"
	"fmt"
	"strings"
)

func jsonUnmarshalString(data []byte, out *string) error {
	return json.Unmarshal(data, out)
}

func invalidJSONTypeError(msg string) error {
	return fmt.Errorf("invalid JSON type: %s", msg)
}

// FlexString accepts any JSON scalar/object and keeps its textual form. It is
// only used at the JSON boundary for upstream messages/error fields.
type FlexString string

func (f *FlexString) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*f = ""
		return nil
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal([]byte(trimmed), &s); err != nil {
			return err
		}
		*f = FlexString(s)
		return nil
	}
	*f = FlexString(trimmed)
	return nil
}

func (f FlexString) String() string {
	return strings.TrimSpace(string(f))
}

// Response is the common upstream envelope. T is the row type; for per-row
// fault tolerance callers may use Response[json.RawMessage] and decode rows
// one at a time.
type Response[T any] struct {
	Status  *IntLike    `json:"Status"`
	Message *FlexString `json:"Message"`
	Errcode *IntLike    `json:"Errcode"`
	Count   *IntLike    `json:"Count"`
	Data    []T         `json:"Data"`
}

// OrderRow is a strong-typed current/history order row.
type OrderRow struct {
	Wtrq   StringLike `json:"Wtrq"`
	Wtsj   StringLike `json:"Wtsj"`
	Wtsj2  StringLike `json:"Wtsj2"`
	Wtbh   StringLike `json:"Wtbh"`
	Zqdm   StringLike `json:"Zqdm"`
	Market StringLike `json:"Market"`
	Mmlb   StringLike `json:"Mmlb"`
	MmlbBS StringLike `json:"Mmlb_bs"`
	Mmsm   StringLike `json:"Mmsm"`
	Wtjg   StringLike `json:"Wtjg"`
	Wtsl   StringLike `json:"Wtsl"`
	Wtzt   StringLike `json:"Wtzt"`
	Cjsl   StringLike `json:"Cjsl"`
	Cjjg   StringLike `json:"Cjjg"`
	Cjje   StringLike `json:"Cjje"`
	Bzxx   StringLike `json:"Bzxx"`
}

// TradeRow is a strong-typed current/history trade row.
type TradeRow struct {
	Wtrq   StringLike `json:"Wtrq"`
	Cjrq   StringLike `json:"Cjrq"`
	Cjsj   StringLike `json:"Cjsj"`
	Cjsj2  StringLike `json:"Cjsj2"`
	Cjbh   StringLike `json:"Cjbh"`
	Wtbh   StringLike `json:"Wtbh"`
	Zqdm   StringLike `json:"Zqdm"`
	Market StringLike `json:"Market"`
	Cjjg   StringLike `json:"Cjjg"`
	Wtjg   StringLike `json:"Wtjg"`
	Cjsl   StringLike `json:"Cjsl"`
	Cjje   StringLike `json:"Cjje"`
}

// AssetRow is Data[0] of the normal account asset query.
type AssetRow struct {
	Kyzj      StringLike        `json:"Kyzj"`
	Positions []json.RawMessage `json:"positions"`
}

// PositionRow is one position inside AssetRow.Positions.
type PositionRow struct {
	Zqdm   StringLike  `json:"Zqdm"`
	Zqsl   StringLike  `json:"Zqsl"`
	Kysl   *StringLike `json:"Kysl"`
	Sssl   *StringLike `json:"Sssl"`
	Market StringLike  `json:"Market"`
}
