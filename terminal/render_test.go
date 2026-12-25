package terminal

import (
	"testing"

	"golang.org/x/text/encoding/traditionalchinese"
)

func TestDecode(t *testing.T) {
	t.Parallel()
	const traditional = "這是一段繁體中文說明，用來確認網路設備的輸出。"
	big5, err := traditionalchinese.Big5.NewEncoder().String(traditional)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, raw, text, encoding string
	}{
		{name: "valid UTF-8", raw: traditional, text: traditional, encoding: "utf-8"},
		// Both legacy encodings round-trip these bytes and tie on confidence.
		{name: "ambiguous", raw: "\xc3\xe8\xca\xf6", text: "描述", encoding: "gb18030"},
		{name: "clear Big5", raw: big5, text: traditional, encoding: "big5"},
		{name: "incomplete", raw: "a\xff", text: "a�", encoding: "invalid"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, enc := decode(tt.raw)
			if got != tt.text || enc != tt.encoding {
				t.Errorf("decode = %q (%s), want %q (%s)", got, enc, tt.text, tt.encoding)
			}
		})
	}
}
