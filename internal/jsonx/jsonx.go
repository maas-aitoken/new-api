// Package jsonx 是独立选路服务内部统一的 JSON 编解码入口。
// 与网关宿主保持相同的编码行为（标准 encoding/json），便于两端按同一协议互通。
package jsonx

import (
	"bytes"
	"encoding/json"
)

func Marshal(v any) ([]byte, error) {
	return json.Marshal(v)
}

func Unmarshal(data []byte, v any) error {
	return json.Unmarshal(data, v)
}

func IndentJson(data []byte) ([]byte, error) {
	var buffer bytes.Buffer
	if err := json.Indent(&buffer, data, "", "  "); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}
