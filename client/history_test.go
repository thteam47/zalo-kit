package client

import (
	"testing"

	"github.com/thteam47/zago"
)

func TestTinLichSuChuanHoa(t *testing.T) {
	// Khách 111 nhắn cho nick 999 → luồng = 111, không phải tin của mình.
	in, ok := historyMessage("acc", "999", map[string]any{"msgId": "5001", "uidFrom": "111", "idTo": "999",
		"content": "chào shop", "ts": "1764700000000", "msgType": "webchat"}, "", zago.ThreadTypeUSER)
	if !ok || in.ThreadID != "111" || in.IsSelf || in.ID != "5001" || in.Text != "chào shop" {
		t.Fatalf("tin khách sai: ok=%v %+v", ok, in)
	}
	// Chủ nick tự gửi (uidFrom "0") → luồng = người nhận (idTo), IsSelf.
	out, ok := historyMessage("acc", "999", map[string]any{"msgId": "5002", "uidFrom": "0", "idTo": "111",
		"content": "dạ", "ts": "1764700001000"}, "", zago.ThreadTypeUSER)
	if !ok || out.ThreadID != "111" || !out.IsSelf || out.SenderID != "999" {
		t.Fatalf("tin của mình sai: ok=%v %+v", ok, out)
	}
	// Nhóm: luồng = mã nhóm truyền vào.
	g, ok := historyMessage("acc", "999", map[string]any{"msgId": "5003", "uidFrom": "222", "idTo": "777",
		"content": "hi cả nhà", "ts": "1764700002000"}, "777", zago.ThreadTypeGROUP)
	if !ok || g.ThreadID != "777" || g.ThreadType != "group" {
		t.Fatalf("tin nhóm sai: ok=%v %+v", ok, g)
	}
	// Thiếu giờ / thiếu mã → bỏ (không chống trùng, không xếp chỗ được).
	if _, ok := historyMessage("acc", "999", map[string]any{"msgId": "5004", "uidFrom": "111", "content": "x"}, "", zago.ThreadTypeUSER); ok {
		t.Fatal("tin thiếu ts phải bị bỏ")
	}
	if _, ok := historyMessage("acc", "999", map[string]any{"uidFrom": "111", "ts": "1764700000000"}, "", zago.ThreadTypeUSER); ok {
		t.Fatal("tin thiếu msgId phải bị bỏ")
	}
}

func TestTinNhomHayCaNhan(t *testing.T) {
	if !isGroupItem(map[string]any{"idTo": "g123"}) || !isGroupItem(map[string]any{"isGroup": 1}) || isGroupItem(map[string]any{"idTo": "123"}) {
		t.Fatal("isGroupItem sai")
	}
	if !truthy("1") || !truthy(true) || truthy("0") || truthy(nil) {
		t.Fatal("truthy sai")
	}
}
