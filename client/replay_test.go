package client

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/thteam47/zago"
	"github.com/thteam47/zalo-kit/inbound"
)

type replayRig struct {
	r       *replayer
	cursors map[bool]string
	asked   []string
	got     []string
}

// rig: Zalo giả — answer trả trang cho từng lượt xin (nil = im).
func rig(cursors map[bool]string, answer func(group, first bool, last string) *zago.ReplayPage) *replayRig {
	x := &replayRig{cursors: cursors}
	opts := &ReplayOptions{Cursor: func(g bool) string { return x.cursors[g] }, SaveCursor: func(g bool, id string) { x.cursors[g] = id },
		OnMessage: func(m inbound.Message) {
			if !m.Replayed {
				x.got = append(x.got, "THIẾU CỜ")
			}
			x.got = append(x.got, m.ID)
		}}
	x.r = newReplayer(opts, func(group, first bool, last string) error {
		x.asked = append(x.asked, fmt.Sprintf("%v/%v/%s", group, first, last))
		if p := answer(group, first, last); p != nil {
			p.Group = group
			x.r.receive(*p)
		}
		return nil
	}, func(p zago.ReplayPage) []inbound.Message {
		out := []inbound.Message{}
		for _, m := range p.Messages {
			out = append(out, inbound.Message{ID: m.MessageID})
		}
		return out
	})
	x.r.timeout, x.r.pause = 30*time.Millisecond, func() time.Duration { return 0 }
	return x
}

func pageOf(last string, more bool, ids ...string) *zago.ReplayPage {
	p := &zago.ReplayPage{LastActionID: last, More: more}
	p.Messages = make([]zago.MessageEvent, 0, len(ids))
	for _, id := range ids {
		p.Messages = append(p.Messages, zago.MessageEvent{MessageID: id})
	}
	return p
}

func TestReplayQueue(t *testing.T) {
	ctx := context.Background()
	x := rig(map[bool]string{false: "m0"}, func(_, _ bool, last string) *zago.ReplayPage {
		if last == "m0" {
			return pageOf("m2", true, "1", "2")
		}
		return pageOf("m3", false, "3")
	})
	x.r.live(inbound.Message{ID: "99"}) // tin trực tiếp tới khi CHƯA bắt kịp: không được đẩy mốc
	res := x.r.queue(ctx, false)
	x.r.flush()
	if res.Err != nil || res.Pages != 2 || strings.Join(x.got, ",") != "1,2,3" || x.cursors[false] != "m3" || strings.Join(x.asked, " ") != "false/true/m0 false/false/m2" {
		t.Fatalf("lấy hai trang: %+v got=%v cursor=%v asked=%v", res, x.got, x.cursors, x.asked)
	}
	x.r.live(inbound.Message{ID: "100"})
	x.r.live(inbound.Message{ID: "101", Type: inbound.MessageReaction})
	x.r.live(inbound.Message{ID: "g1", ThreadType: inbound.ThreadGroup}) // hàng nhóm chưa bắt kịp
	x.r.flush()
	if x.cursors[false] != "100" || x.cursors[true] != "" {
		t.Fatalf("mốc theo tin trực tiếp: %v", x.cursors)
	}
}

func TestReplayQueueDungGiuaChung(t *testing.T) {
	for name, tc := range map[string]struct {
		answer func(group, first bool, last string) *zago.ReplayPage
		err    error
		cursor string
	}{
		"Zalo im khi xin từ mốc → bỏ mốc": {func(bool, bool, string) *zago.ReplayPage { return nil }, errReplayNoReply, ""},
		"trang hỏng → giữ mốc":            {func(bool, bool, string) *zago.ReplayPage { return &zago.ReplayPage{Err: errors.New("x")} }, nil, "m0"},
		"mốc không tiến":                  {func(bool, bool, string) *zago.ReplayPage { return pageOf("m0", true, "1") }, errReplayStuck, "m0"},
	} {
		x := rig(map[bool]string{false: "m0"}, tc.answer)
		res := x.r.queue(context.Background(), false)
		if res.Err == nil || (tc.err != nil && !errors.Is(res.Err, tc.err)) || x.cursors[false] != tc.cursor {
			t.Errorf("%s: err=%v cursor=%q", name, res.Err, x.cursors[false])
		}
	}
	n := 0
	x := rig(map[bool]string{}, func(bool, bool, string) *zago.ReplayPage { n++; return pageOf(fmt.Sprint("p", n), true, fmt.Sprint(n)) })
	if res := x.r.queue(context.Background(), false); !errors.Is(res.Err, errReplayTooMany) || res.Pages != replayMaxPages || x.cursors[false] != fmt.Sprint("p", replayMaxPages) {
		t.Errorf("trần trang: %+v %v", res, x.cursors)
	}
}

func TestReplayRun(t *testing.T) {
	x := rig(map[bool]string{}, func(group, _ bool, _ string) *zago.ReplayPage { return pageOf(fmt.Sprint("end-", group), false) })
	done := make(chan ReplayResult, 2)
	x.r.opts.OnDone = func(r ReplayResult) { done <- r }
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() { x.r.run(ctx); close(stopped) }()
	if a, b := <-done, <-done; a.Group || !b.Group || a.Err != nil || b.Err != nil {
		t.Fatalf("xin cả hai hàng chờ: %+v %+v", a, b)
	}
	x.r.live(inbound.Message{ID: "7"})
	cancel()
	<-stopped
	if x.cursors[false] != "7" || x.cursors[true] != "end-true" {
		t.Fatalf("đóng kết nối phải lưu mốc cuối: %v", x.cursors)
	}
}
