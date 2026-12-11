package client

import "testing"

func TestReminderValidation(t *testing.T) {
	var c Client
	if _, err := c.CreateReminder("", false, Reminder{Title: "x"}); err == nil {
		t.Fatal("thiếu hội thoại phải báo lỗi")
	}
	if _, err := c.CreateReminder("123", false, Reminder{Title: "  "}); err == nil {
		t.Fatal("nội dung rỗng phải báo lỗi")
	}
	if _, err := c.CreateReminder("123", true, Reminder{Title: "họp", Repeat: 9}); err == nil {
		t.Fatal("kiểu lặp lạ phải báo lỗi")
	}
	if err := c.RemoveReminder("123", true, ""); err == nil {
		t.Fatal("thiếu mã nhắc hẹn phải báo lỗi")
	}
}
