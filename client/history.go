package client

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/thteam47/zago"
	"github.com/thteam47/zalo-kit/inbound"
)

// Đọc LỊCH SỬ tin (đồng bộ tin cũ) — khác Listen (chỉ tin mới từ lúc mở socket).
//
// Zalo giữ tin NHÓM trên cloud (Zalo Web đọc qua /api/cm/getrecentv2 → getoldv2), còn tin 1-1 chỉ
// nằm trên điện thoại: phía web chỉ có "tin cuối mỗi hội thoại" (preloadconvers/get-last-msgs).
// Cả hai trả tin CÙNG DẠNG tin socket nên đi chung normalizeMessage — bên nhận xử lý như tin đến.

// GroupHistoryPage là một trang lịch sử nhóm.
type GroupHistoryPage struct {
	// Messages xếp từ CŨ tới MỚI.
	Messages []inbound.Message
	// HasMore: Zalo báo còn tin cũ hơn. OldestID: mã tin cũ nhất trang này — truyền làm before
	// cho trang kế (rỗng = không lùi tiếp được).
	HasMore  bool
	OldestID string
}

// GroupHistory đọc một trang lịch sử của nhóm groupID: before = "" → trang mới nhất,
// before = mã tin → các tin cũ hơn tin đó.
func (c *Client) GroupHistory(groupID, before string, count int) (GroupHistoryPage, error) {
	groupID = strings.TrimSpace(groupID)
	if groupID == "" {
		return GroupHistoryPage{}, errors.New("zalo-kit: thiếu mã nhóm")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	api, err := c.guard()
	if err != nil {
		return GroupHistoryPage{}, err
	}
	raw, err := api.GetGroupCloudMessages(groupID, before, count)
	if err != nil {
		return GroupHistoryPage{}, fmt.Errorf("zalo-kit: đọc lịch sử nhóm: %w", err)
	}
	page := GroupHistoryPage{HasMore: truthy(raw["hasMore"])}
	self := api.UserID()
	for _, item := range anyList(raw["groupMsgs"]) {
		m := thanhMap(item)
		msg, ok := historyMessage(c.accountID, self, m, groupID, zago.ThreadTypeGROUP)
		if !ok {
			continue
		}
		page.Messages = append(page.Messages, msg)
	}
	sortOldFirst(page.Messages)
	if len(page.Messages) > 0 {
		page.OldestID = page.Messages[0].ID
	} else {
		page.HasMore = false // không có tin để làm con trỏ → không lùi tiếp được
	}
	return page, nil
}

// RecentDirectMessages đọc tin cuối của các hội thoại 1-1 (get-last-msgs), xếp CŨ → MỚI. Tin nhóm trong
// cùng gói bị bỏ — lịch sử nhóm đọc đủ hơn qua GroupHistory.
func (c *Client) RecentDirectMessages() ([]inbound.Message, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	api, err := c.guard()
	if err != nil {
		return nil, err
	}
	raw, err := api.GetLastMsgs()
	if err != nil {
		return nil, fmt.Errorf("zalo-kit: đọc tin cuối của các hội thoại: %w", err)
	}
	if raw == nil {
		return nil, nil
	}
	self := api.UserID()
	data := raw.ToMap()
	seen := map[string]bool{}
	out := []inbound.Message{}
	for _, key := range []string{"msgs", "allmsgs", "allMsgs"} {
		for _, item := range anyList(data[key]) {
			m := thanhMap(item)
			if isGroupItem(m) {
				continue
			}
			msg, ok := historyMessage(c.accountID, self, m, "", zago.ThreadTypeUSER)
			if !ok || seen[msg.ID] {
				continue
			}
			seen[msg.ID] = true
			out = append(out, msg)
		}
	}
	sortOldFirst(out)
	return out, nil
}

// historyMessage chuẩn hoá một tin lịch sử. Luồng 1-1: tin mình gửi → luồng là người nhận (idTo), tin
// khách → luồng là người gửi. uidFrom "0"/rỗng = chính nick (y như socket của za-go).
// Bỏ tin không có mã hoặc không có giờ: không chống trùng / xếp chỗ được.
func historyMessage(accountID, self string, m map[string]any, groupID string, tt zago.ThreadType) (inbound.Message, bool) {
	if len(m) == 0 {
		return inbound.Message{}, false
	}
	from := cleanID(m["uidFrom"])
	if from == "" || from == "0" {
		from = cleanID(self)
		m["uidFrom"] = from
	}
	thread := groupID
	if tt == zago.ThreadTypeGROUP {
		if thread == "" {
			thread = cleanID(m["idTo"])
		}
	} else {
		thread = from
		if from == cleanID(self) {
			thread = cleanID(m["idTo"])
		}
	}
	if thread == "" || thread == "0" {
		return inbound.Message{}, false
	}
	mid := firstID(m, "msgId", "globalMsgId")
	msg := normalizeMessage(accountID, self, mid, from, "", zago.NewMessageObject(m), thread, tt, time.Time{})
	if msg.ID == "" || msg.OccurredAt.IsZero() {
		return inbound.Message{}, false
	}
	return msg, true
}

func isGroupItem(m map[string]any) bool {
	if v, ok := m["isGroup"]; ok && truthy(v) {
		return true
	}
	return strings.HasPrefix(cleanID(m["idTo"]), "g")
}

func sortOldFirst(list []inbound.Message) {
	sort.SliceStable(list, func(i, j int) bool { return list[i].OccurredAt.Before(list[j].OccurredAt) })
}

func anyList(v any) []any {
	switch cur := v.(type) {
	case []any:
		return cur
	case []map[string]any:
		out := make([]any, 0, len(cur))
		for _, m := range cur {
			out = append(out, m)
		}
		return out
	}
	return nil
}

// truthy: 1 / "1" / true / "true" → true.
func truthy(v any) bool {
	switch cur := v.(type) {
	case bool:
		return cur
	case nil:
		return false
	}
	s := strings.ToLower(cleanID(v))
	return s == "1" || s == "true"
}
