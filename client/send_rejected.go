package client

import (
	"fmt"
	"strconv"
	"strings"
)

/*
zaloRejected — phản hồi gửi tin mà bản thân nó là envelope LỖI của Zalo (error_code khác 0).

Zalo từ chối tin (nick bị hạn chế nhắn người lạ, khách chặn tin người lạ, #216…) bằng lỗi nằm
TRONG data đã mã hoá, vỏ ngoài vẫn error_code = 0. za-go bản mới (zago.APIError, Inner) đã trả
lỗi cho trường hợp này; nhưng dựng zalo-kit với za-go cũ thì phản hồi lỗi lọt ra như "kết quả":
chỉ có cliMsgId, không có msgId, và bên gọi tưởng tin đã đi. Chặn thêm ở đây để zalo-kit đúng
với mọi bản za-go. Chuỗi lỗi cùng dạng lỗi vỏ ngoài của za-go để bộ phân loại phía trên dò mã
("error #216") như cũ.
*/
func zaloRejected(raw any) error {
	var data map[string]any
	switch v := raw.(type) {
	case map[string]any:
		data = v
	case interface{ ToMap() map[string]any }:
		data = v.ToMap()
	case interface{ ToDict() map[string]any }:
		data = v.ToDict()
	}
	if data == nil {
		return nil
	}
	codeText, ok := data["error_code"]
	if !ok {
		return nil
	}
	code, err := strconv.Atoi(strings.TrimSuffix(strings.TrimSpace(fmt.Sprint(codeText)), ".0"))
	if err != nil || code == 0 {
		return nil
	}
	msg := ""
	if s, isStr := data["error_message"].(string); isStr {
		msg = strings.TrimSpace(s)
	}
	if msg == "" {
		return fmt.Errorf("error #%d when sending requests", code)
	}
	return fmt.Errorf("error #%d when sending requests: %s", code, msg)
}

// sendResultOf dựng SendResult từ phản hồi gửi tin, hoặc lỗi nếu phản hồi là envelope lỗi của Zalo.
func sendResultOf(raw any) (SendResult, error) {
	if err := zaloRejected(raw); err != nil {
		return SendResult{}, err
	}
	ids := extractIDs(raw)
	return SendResult{MessageID: ids["msgId"], ClientMessageID: ids["cliMsgId"], Raw: raw}, nil
}
