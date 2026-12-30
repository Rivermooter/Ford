// Package onebot 用 OneBot v11 接 QQ：NapCat、Lagrange 等实现用反向 WebSocket 连到 Ford。
package onebot

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

// Segment 是 OneBot 的一个消息段。
type Segment struct {
	Type string         `json:"type"`
	Data map[string]any `json:"data"`
}

// Str 取 data 里的一个字段，数字也转成字符串（不同实现有的给字符串、有的给数字）。
func (s Segment) Str(key string) string {
	return str(s.Data[key])
}

func str(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case json.Number:
		return x.String()
	case bool:
		return strconv.FormatBool(x)
	default:
		return fmt.Sprint(x)
	}
}

// ParseMessage 解析事件里的 message 字段：可能是消息段数组，也可能是 CQ 码字符串。
func ParseMessage(raw json.RawMessage) ([]Segment, error) {
	raw = json.RawMessage(strings.TrimSpace(string(raw)))
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	if raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, err
		}
		return ParseCQ(s), nil
	}
	var segs []Segment
	if err := json.Unmarshal(raw, &segs); err != nil {
		return nil, err
	}
	return segs, nil
}

// ParseCQ 解析 CQ 码字符串，如 "你好[CQ:at,qq=123]"。
func ParseCQ(s string) []Segment {
	var out []Segment
	for len(s) > 0 {
		i := strings.Index(s, "[CQ:")
		if i < 0 {
			out = appendText(out, unescape(s, false))
			break
		}
		if i > 0 {
			out = appendText(out, unescape(s[:i], false))
		}
		j := strings.IndexByte(s[i:], ']')
		if j < 0 {
			out = appendText(out, unescape(s[i:], false))
			break
		}
		body := s[i+4 : i+j]
		s = s[i+j+1:]
		fields := strings.Split(body, ",")
		seg := Segment{Type: fields[0], Data: map[string]any{}}
		for _, f := range fields[1:] {
			k, v, _ := strings.Cut(f, "=")
			seg.Data[k] = unescape(v, true)
		}
		out = append(out, seg)
	}
	return out
}

func appendText(out []Segment, t string) []Segment {
	if t == "" {
		return out
	}
	return append(out, Segment{Type: "text", Data: map[string]any{"text": t}})
}

func unescape(s string, param bool) string {
	s = strings.ReplaceAll(s, "&#91;", "[")
	s = strings.ReplaceAll(s, "&#93;", "]")
	if param {
		s = strings.ReplaceAll(s, "&#44;", ",")
	}
	return strings.ReplaceAll(s, "&amp;", "&")
}
