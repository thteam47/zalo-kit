package client

import (
	"errors"
	"fmt"
	"strings"

	"github.com/thteam47/zago"
)

// Nhắc hẹn: thẻ "Nhắc hẹn" trong hội thoại Zalo (1-1 hoặc nhóm). Zalo tự báo cho
// mọi người trong hội thoại khi tới giờ.

// Reminder là một nhắc hẹn sắp tạo. StartMs tính bằng mili giây (0 = ngay bây giờ).
// Repeat: 0 không lặp, 1 hằng ngày, 2 hằng tuần, 3 hằng tháng.
type Reminder struct {
	Title   string
	StartMs int64
	Emoji   string
	Repeat  int
}

// CreateReminder tạo nhắc hẹn trong hội thoại. Trả nguyên phản hồi Zalo (có mã nhắc hẹn).
func (c *Client) CreateReminder(threadID string, isGroup bool, r Reminder) (map[string]any, error) {
	title := strings.TrimSpace(r.Title)
	if strings.TrimSpace(threadID) == "" || title == "" {
		return nil, errors.New("zalo-kit: thiếu hội thoại hoặc nội dung nhắc hẹn")
	}
	if r.Repeat < 0 || r.Repeat > 3 {
		return nil, errors.New("zalo-kit: kiểu lặp nhắc hẹn không hợp lệ")
	}
	return c.boardCall("tạo nhắc hẹn", func(api *zago.ZaloAPI) (map[string]any, error) {
		return api.CreateReminder(strings.TrimSpace(threadID), isGroup, zago.ReminderInput{
			Title: title, StartMs: r.StartMs, Emoji: r.Emoji, Repeat: r.Repeat,
		})
	})
}

// RemoveReminder xoá một nhắc hẹn.
func (c *Client) RemoveReminder(threadID string, isGroup bool, reminderID string) error {
	if strings.TrimSpace(threadID) == "" || strings.TrimSpace(reminderID) == "" {
		return errors.New("zalo-kit: thiếu hội thoại hoặc mã nhắc hẹn")
	}
	_, err := c.boardCall("xoá nhắc hẹn", func(api *zago.ZaloAPI) (map[string]any, error) {
		return api.RemoveReminder(strings.TrimSpace(threadID), isGroup, strings.TrimSpace(reminderID))
	})
	return err
}

// Reminders đọc nhắc hẹn của hội thoại (nguyên dạng Zalo).
func (c *Client) Reminders(threadID string, isGroup bool, count int) (map[string]any, error) {
	if strings.TrimSpace(threadID) == "" {
		return nil, errors.New("zalo-kit: thiếu hội thoại")
	}
	return c.boardCall("đọc nhắc hẹn", func(api *zago.ZaloAPI) (map[string]any, error) {
		return api.ListReminders(strings.TrimSpace(threadID), isGroup, count)
	})
}

func (c *Client) boardCall(viec string, goi func(*zago.ZaloAPI) (map[string]any, error)) (map[string]any, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	api, err := c.guard()
	if err != nil {
		return nil, err
	}
	out, err := goi(api)
	if err != nil {
		return nil, fmt.Errorf("zalo-kit: %s: %w", viec, err)
	}
	if out == nil {
		out = map[string]any{}
	}
	return out, nil
}
