package client

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/thteam47/zago/zcall"
)

// Cửa cho bộ máy gọi (gói call): Client đáp ứng call.Signaller, và chuyển sự kiện
// voip của socket ra ngoài.
//
// Lệnh báo hiệu cuộc gọi KHÔNG khoá c.mu: một lượt gửi ảnh lớn đang giữ khoá
// mấy giây là đủ làm lỡ nhịp bắt máy (Zalo chỉ chờ vài giây cho answer/ack).

// VoiceCall gửi một lệnh báo hiệu cuộc gọi (requestcall, answer, endcall…) đã mã hoá.
func (c *Client) VoiceCall(path string, payload map[string]any) (map[string]any, error) {
	if c == nil || c.api == nil {
		return nil, errors.New("zalo-kit: client chưa sẵn sàng")
	}
	return c.api.VoiceCall(path, payload)
}

// IMEI trả mã máy của phiên (bộ máy gọi gửi kèm trong lệnh báo hiệu).
func (c *Client) IMEI() string {
	if c == nil {
		return ""
	}
	return c.imei
}

// SelfUID trả uid DÀI của chính nick (gọi nhóm loại mình khỏi danh sách mời).
func (c *Client) SelfUID() string {
	if c == nil || c.api == nil {
		return ""
	}
	return c.api.UserID()
}

// OnVoip nhận sự kiện cuộc gọi qua socket (có người gọi tới, đổ chuông, nghe
// máy, cúp…). Gắn lúc nào cũng được — zago đọc bộ nhận ở từng sự kiện. nil = bỏ.
func (c *Client) OnVoip(fn func(zcall.VoipEvent)) {
	if c == nil || c.api == nil {
		return
	}
	c.api.SetVoipListener(fn)
}

// SelfShortUID trả uid ngắn (profile.userId) của chính nick — sự kiện cuộc gọi
// đến đôi khi không mang theo, mà lệnh answer cần nó. 0 = không đọc được.
func (c *Client) SelfShortUID() uint32 {
	info, err := c.AccountInfo()
	if err != nil {
		return 0
	}
	// Đi một vòng JSON (giữ số dạng json.Number): AccountInfo có thể bọc struct
	// trong "data", và uid để float64 sẽ in ra dạng 1.2e+09.
	b, err := json.Marshal(info)
	if err != nil {
		return 0
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var tree any
	if dec.Decode(&tree) != nil {
		return 0
	}
	return findUserID(tree)
}

func findUserID(v any) uint32 {
	switch t := v.(type) {
	case map[string]any:
		if x, ok := t["userId"]; ok {
			if n, err := strconv.ParseUint(fmt.Sprint(x), 10, 64); err == nil && n > 0 && n <= 0xffffffff {
				return uint32(n)
			}
		}
		for _, y := range t {
			if n := findUserID(y); n != 0 {
				return n
			}
		}
	case []any:
		for _, y := range t {
			if n := findUserID(y); n != 0 {
				return n
			}
		}
	}
	return 0
}
