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
	Status      *IntLike    `json:"Status"`
	Message     *FlexString `json:"Message"`
	Errcode     *IntLike    `json:"Errcode"`
	Count       *IntLike    `json:"Count"`
	Data        []T         `json:"Data"`
	DataPresent bool        `json:"-"`
}

// UnmarshalJSON tracks whether the Data field was present and non-null so missing
// responses cannot be mistaken for a legitimate empty list.
func (r *Response[T]) UnmarshalJSON(data []byte) error {
	var raw struct {
		Status  *IntLike        `json:"Status"`
		Message *FlexString     `json:"Message"`
		Errcode *IntLike        `json:"Errcode"`
		Count   *IntLike        `json:"Count"`
		Data    json.RawMessage `json:"Data"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	r.Status, r.Message, r.Errcode, r.Count = raw.Status, raw.Message, raw.Errcode, raw.Count
	r.Data = nil
	r.DataPresent = false
	if len(raw.Data) > 0 && strings.TrimSpace(string(raw.Data)) != "null" {
		r.DataPresent = true
		if err := json.Unmarshal(raw.Data, &r.Data); err != nil {
			return err
		}
	}
	return nil
}

// OrderRow is a strong-typed current/history order row.
type OrderRow struct {
	Wtrq   StringLike `json:"Wtrq"`
	Wtsj   StringLike `json:"Wtsj"`
	Wtsj2  StringLike `json:"Wtsj2"`
	Wtbh   StringLike `json:"Wtbh"`
	Zqdm   StringLike `json:"Zqdm"`
	Zqmc   StringLike `json:"Zqmc"`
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
	Bpsj   StringLike `json:"Bpsj"`
}

// TradeRow is a strong-typed current/history trade row.
type TradeRow struct {
	Wtrq   StringLike `json:"Wtrq"`
	Cjrq   StringLike `json:"Cjrq"`
	Cjsj   StringLike `json:"Cjsj"`
	Cjsj2  StringLike `json:"Cjsj2"`
	Cjbh   StringLike `json:"Cjbh"`
	Cjxh   StringLike `json:"Cjxh"`
	Wtbh   StringLike `json:"Wtbh"`
	Zqdm   StringLike `json:"Zqdm"`
	Zqmc   StringLike `json:"Zqmc"`
	Market StringLike `json:"Market"`
	Mmlb   StringLike `json:"Mmlb"`
	MmlbBS StringLike `json:"Mmlb_bs"`
	Mmsm   StringLike `json:"Mmsm"`
	Cjjg   StringLike `json:"Cjjg"`
	Wtjg   StringLike `json:"Wtjg"`
	Cjsl   StringLike `json:"Cjsl"`
	Cjje   StringLike `json:"Cjje"`
	Sxf    StringLike `json:"Sxf"`
	Yhs    StringLike `json:"Yhs"`
	Ghf    StringLike `json:"Ghf"`
	Jygf   StringLike `json:"Jygf"`
	Zgf    StringLike `json:"Zgf"`
	Jsf    StringLike `json:"Jsf"`
	Qsf    StringLike `json:"Qsf"`
	Qtf    StringLike `json:"Qtf"`
	Qtfy   StringLike `json:"Qtfy"`
}

// AssetRow is Data[0] of the normal account asset query.
type AssetRow struct {
	RMBZzc        StringLike        `json:"RMBZzc"`
	Zzc           StringLike        `json:"Zzc"`
	Kyzj          StringLike        `json:"Kyzj"`
	Zxsz          StringLike        `json:"Zxsz"`
	TotalSecMkval StringLike        `json:"totalSecMkval"`
	Dryk          StringLike        `json:"Dryk"`
	Ljyk          StringLike        `json:"Ljyk"`
	Positions     []json.RawMessage `json:"positions"`
}

// PositionRow is one position inside AssetRow.Positions.
type PositionRow struct {
	Zqdm   StringLike  `json:"Zqdm"`
	Zqmc   StringLike  `json:"Zqmc"`
	Zqsl   StringLike  `json:"Zqsl"`
	Kysl   *StringLike `json:"Kysl"`
	Sssl   *StringLike `json:"Sssl"`
	Market StringLike  `json:"Market"`
	Zxjg   StringLike  `json:"Zxjg"`
	Zxsz   StringLike  `json:"Zxsz"`
	Cbjg   StringLike  `json:"Cbjg"`
	Ckcbj  StringLike  `json:"Ckcbj"`
	Ckyk   StringLike  `json:"Ckyk"`
	Dryk   StringLike  `json:"Dryk"`
}
