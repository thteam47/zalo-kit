package client

import (
	"strings"
	"testing"

	"github.com/thteam47/zago"
)

func TestMarkdownPlain(t *testing.T) {
	cases := map[string]string{
		"**Chào** chị, ưu đãi ==hôm nay== thôi": "Chào chị, ưu đãi hôm nay thôi",
		"giá ~~500k~~ còn !!399k!!":            "giá 500k còn 399k",
		"không có định dạng":                    "không có định dạng",
		"2 ** 3 vẫn giữ":                        "2 ** 3 vẫn giữ",
	}
	for in, want := range cases {
		if got := MarkdownPlain(in); got != want {
			t.Errorf("MarkdownPlain(%q) = %q, muốn %q", in, got, want)
		}
	}
}

func TestMarkdownStyleSpans(t *testing.T) {
	m, err := zago.NewParsedMessage("**Chào** chị", "", "", "Markdown")
	if err != nil {
		t.Fatal(err)
	}
	if m.Text != "Chào chị" || !strings.Contains(m.Style, `"st":"b"`) {
		t.Fatalf("chữ / kiểu sai: %q %s", m.Text, m.Style)
	}
}
