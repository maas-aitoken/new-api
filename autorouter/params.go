package autorouter

import (
	"slices"

	"github.com/tidwall/gjson"
)

// contentFields lists, per inbound protocol, the fields that carry the
// conversation itself. Every other top-level field of a request body is a
// parameter: sampling knobs, reasoning effort and whatever a client merged in
// from its SDK's extra_body.
var contentFields = map[Protocol][]string{
	ProtocolChat:      {"messages", "tools"},
	ProtocolAnthropic: {"system", "messages", "tools"},
	ProtocolResponses: {"instructions", "input", "tools"},
}

// RequestParams returns the request body without its conversation content, as a
// JSON object of at most maxBytes bytes. Values are copied as written, so large
// integers keep their digits. A field that would push the object past maxBytes
// is left out whole, which keeps the result valid JSON. It is empty when the
// protocol is unknown, the body is not a JSON object, or no parameter fits.
func RequestParams(body []byte, protocol Protocol, maxBytes int) string {
	return RequestParamsWithMeta(body, protocol, nil, maxBytes)
}

// RequestParamsWithMeta 在保留客户端非正文参数的同时，把可插拔选路的实验与策略标签
// 写入顶层（以 _auto_ 为前缀，优先装入上限内），让零 DDL 的 request_params 子串检索
// 能直接筛选 strategy / experiment / variant / fallback。
func RequestParamsWithMeta(body []byte, protocol Protocol, meta map[string]string, maxBytes int) string {
	if maxBytes < 2 {
		return ""
	}
	params := []byte{'{'}
	appendRawField := func(rawKey, rawVal []byte) bool {
		size := len(params) + len(rawKey) + 1 + len(rawVal) + 1
		if len(params) > 1 {
			size++
		}
		if size > maxBytes {
			return false
		}
		if len(params) > 1 {
			params = append(params, ',')
		}
		params = append(params, rawKey...)
		params = append(params, ':')
		params = append(params, rawVal...)
		return true
	}

	if len(meta) > 0 {
		keys := make([]string, 0, len(meta))
		for k, v := range meta {
			if k != "" && v != "" {
				keys = append(keys, k)
			}
		}
		slices.Sort(keys)
		for _, k := range keys {
			appendRawField(quoteSimpleJSONString(k), quoteSimpleJSONString(meta[k]))
		}
	}

	content, known := contentFields[protocol]
	root := gjson.ParseBytes(body)
	if known && root.IsObject() {
		root.ForEach(func(key, value gjson.Result) bool {
			if slices.Contains(content, key.String()) {
				return true
			}
			if _, collision := meta[key.String()]; collision {
				return true
			}
			appendRawField([]byte(key.Raw), []byte(value.Raw))
			return true
		})
	}
	if len(params) == 1 {
		return ""
	}
	return string(append(params, '}'))
}

func quoteSimpleJSONString(s string) []byte {
	out := make([]byte, 0, len(s)+2)
	out = append(out, '"')
	for i := range len(s) {
		switch c := s[i]; c {
		case '"':
			out = append(out, '\\', '"')
		case '\\':
			out = append(out, '\\', '\\')
		case '\n':
			out = append(out, '\\', 'n')
		case '\r':
			out = append(out, '\\', 'r')
		case '\t':
			out = append(out, '\\', 't')
		default:
			if c < 0x20 {
				continue
			}
			out = append(out, c)
		}
	}
	return append(out, '"')
}
