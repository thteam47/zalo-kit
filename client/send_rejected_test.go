package client

import (
	"encoding/json"
	"strings"
	"testing"
)

type toMapRaw map[string]any

func (r toMapRaw) ToMap() map[string]any { return r }

// Phản hồi gửi tin là envelope lỗi của Zalo (za-go cũ chưa soi lớp trong) → lỗi, KHÔNG phải
// SendResult chỉ có cliMsgId như tin đã đi.
func TestSendResultOf_EnvelopeLoiThanhLoi(t *testing.T) {
	for _, code := range []any{216, float64(216), json.Number("216"), "216"} {
		raw := toMapRaw{"error_code": code, "error_message": "Không thể nhận tin nhắn từ bạn.", "data": nil,
			"cliMsgId": int64(1797469444871), "clientId": int64(1797469444871)}
		res, err := sendResultOf(raw)
		if err == nil {
			t.Fatalf("code %T: phải báo lỗi, got %+v", code, res)
		}
		if res.ClientMessageID != "" || res.MessageID != "" {
			t.Fatalf("lỗi thì không trả định danh tin: %+v", res)
		}
		if got := err.Error(); got != "error #216 when sending requests: Không thể nhận tin nhắn từ bạn." {
			t.Fatalf("chuỗi lỗi phải cùng dạng za-go: %q", got)
		}
	}
	_, err := sendResultOf(map[string]any{"error_code": -1})
	if err == nil || !strings.Contains(err.Error(), "#-1") {
		t.Fatalf("mã âm cũng là lỗi: %v", err)
	}
}

func TestSendResultOf_ThanhCong(t *testing.T) {
	res, err := sendResultOf(toMapRaw{"msgId": float64(8618178883587), "cliMsgId": "1797737551014"})
	if err != nil {
		t.Fatal(err)
	}
	if res.MessageID != "8618178883587" || res.ClientMessageID != "1797737551014" {
		t.Fatalf("got %+v", res)
	}
	for _, raw := range []any{map[string]any{"error_code": 0, "msgId": "1"}, nil, "x"} {
		if _, err := sendResultOf(raw); err != nil {
			t.Fatalf("%v: không được báo lỗi: %v", raw, err)
		}
	}
}
