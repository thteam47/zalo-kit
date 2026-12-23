package client

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/thteam47/zago"
	"github.com/thteam47/zalo-kit/inbound"
)

// Tin chữ CÓ ĐỊNH DẠNG kiểu Zalo, viết bằng Markdown rút gọn của za-go:
//
//	**đậm**  _nghiêng_  __gạch chân__  ~~gạch ngang~~
//	==vàng==  ++xanh lá++  !!đỏ!!  %%xanh dương%%
//
// Dấu mở phải dính chữ phía sau, dấu đóng dính chữ phía trước ("** a**" là chữ thường).
// Khách thấy chữ đã bỏ dấu, kèm kiểu chữ; socket dội về cũng là chữ đã bỏ dấu.

// FormatMarkdown là giá trị format cho tin viết bằng Markdown kiểu Zalo ở trên.
const FormatMarkdown = "markdown"

// MarkdownPlain trả đúng chữ khách thấy (đã bỏ dấu định dạng) — dùng làm vân tay
// chống dội, vì tin Zalo dội về không còn dấu.
func MarkdownPlain(text string) string {
	m, err := zago.NewParsedMessage(text, "", "", "Markdown")
	if err != nil {
		return text
	}
	return m.Text
}

// SendMarkdownText gửi tin chữ có định dạng (xem chú thích đầu tệp).
func (c *Client) SendMarkdownText(_ context.Context, threadID string, threadType inbound.ThreadType, text string) (SendResult, error) {
	if strings.TrimSpace(threadID) == "" || strings.TrimSpace(text) == "" {
		return SendResult{}, errors.New("zalo-kit: thread ID and text are required")
	}
	message, err := zago.NewParsedMessage(text, "", "", "Markdown")
	if err != nil {
		return SendResult{}, fmt.Errorf("zalo-kit: đọc định dạng tin: %w", err)
	}
	if strings.TrimSpace(message.Text) == "" {
		return SendResult{}, errors.New("zalo-kit: tin chỉ có dấu định dạng, không có chữ")
	}
	c.mu.Lock()
	raw, err := c.api.SendMessage(message, threadID, zaloThreadType(threadType))
	c.mu.Unlock()
	if err != nil {
		return SendResult{}, fmt.Errorf("send Zalo message: %w", err)
	}
	out, err := sendResultOf(raw)
	if err != nil {
		return SendResult{}, fmt.Errorf("send Zalo message: %w", err)
	}
	return out, nil
}
