package client

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/thteam47/zago"
	"github.com/thteam47/zago/phonesync"
	"github.com/thteam47/zalo-kit/inbound"
)

const testGID = "ABCDEFGHIJKLMNOPQRSTUVWXYZ012345"

func TestPhoneSyncMessageQueries(t *testing.T) {
	ps := &phoneSync{opt: PhoneSyncOptions{MaxConversations: 30, Scope: "all", Since: time.UnixMilli(1000)}}
	for i := 0; i < 40; i++ {
		ps.convs = append(ps.convs, phonesync.Conversation{ID: fmt.Sprintf("oneone/%032d", i), Type: 1, LastTS: int64(2000 + i)})
	}
	ps.convs = append(ps.convs,
		phonesync.Conversation{ID: "123456789", Type: 2, LastTS: 99999},                        // nhóm không tiền tố
		phonesync.Conversation{ID: "oneone/OLD", Type: 1, LastTS: 500},                         // cũ hơn mốc
		phonesync.Conversation{ID: "0", Type: 1, LastTS: 5000},                                 // rác
		phonesync.Conversation{ID: fmt.Sprintf("oneone/%032d", 39), Type: 1, LastTS: 2039}) // trùng
	qs := ps.messageQueries()
	if len(qs) != 2 || len(qs[0]) != 28 || len(qs[1]) != 2 {
		t.Fatalf("phải 30 hội thoại chia 28 + 2, có %d nhóm", len(qs))
	}
	if qs[0][0].Partition != "group/123456789" || qs[0][0].From != 1000 || qs[0][0].To != 99999 {
		t.Fatalf("hội thoại mới nhất (nhóm) phải đứng đầu, có tiền tố group/: %+v", qs[0][0])
	}
	ps.opt.Scope = "direct"
	for _, q := range ps.messageQueries()[0] {
		if strings.HasPrefix(q.Partition, "group/") {
			t.Fatal("phạm vi cá nhân không được lấy nhóm")
		}
	}
}

func TestPhoneSyncRawMessageNormalizes(t *testing.T) {
	ps := &phoneSync{self: "1000", gid: map[string]string{testGID: "2000"}}
	// Tin khách gửi (chữ) trong hội thoại 1-1.
	raw := ps.rawMessage(phonesync.Message{SenderID: testGID, ClientID: "11", Type: 1, TS: 1765500001000, GlobalID: "9001", Content: "chào shop"}, "2000", false)
	msg, ok := historyMessage("acc", "1000", raw, "", zago.ThreadTypeUSER)
	if !ok || msg.ThreadID != "2000" || msg.SenderID != "2000" || msg.IsSelf || msg.Text != "chào shop" || msg.ID != "9001" || msg.ClientMessageID != "11" {
		t.Fatalf("tin khách sai: %+v", msg)
	}
	if msg.OccurredAt.UnixMilli() != 1765500001000 {
		t.Fatalf("giờ sai: %v", msg.OccurredAt)
	}
	// Tin của mình ("0") → luồng vẫn là khách.
	raw = ps.rawMessage(phonesync.Message{SenderID: "0", Type: 1, TS: 1765500002000, GlobalID: "9002", Content: "dạ em chào chị"}, "2000", false)
	msg, ok = historyMessage("acc", "1000", raw, "", zago.ThreadTypeUSER)
	if !ok || !msg.IsSelf || msg.ThreadID != "2000" {
		t.Fatalf("tin của mình sai: %+v", msg)
	}
	// Ảnh: content là URL.
	raw = ps.rawMessage(phonesync.Message{SenderID: testGID, Type: 3, TS: 1765500003000, GlobalID: "9003", Content: "https://cdn.zalo/p.jpg"}, "2000", false)
	msg, _ = historyMessage("acc", "1000", raw, "", zago.ThreadTypeUSER)
	if msg.Type != inbound.MessageImage || msg.MediaURL == "" {
		t.Fatalf("ảnh sai: %+v", msg)
	}
	// Thu hồi / xoá không thành tin.
	if ps.rawMessage(phonesync.Message{Type: 36, TS: 1, GlobalID: "1"}, "2000", false) != nil {
		t.Fatal("chat.undo không được nhập thành tin")
	}
	if !isGlobalID(testGID) || isGlobalID("1234") || isGlobalID(strings.ToLower(testGID)) {
		t.Fatal("isGlobalID")
	}
}
