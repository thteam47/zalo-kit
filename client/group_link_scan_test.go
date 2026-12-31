package client

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

type fakeGroupLink struct {
	pages     map[int]map[string]any
	joinRaw   any
	joinErr   error
	joins     int
	outside   int // số người getmg trả khi chưa liên quan
	afterJoin []int
	calls     int
}

func (f *fakeGroupLink) linkPage(_ string, page int) (map[string]any, error) {
	if raw, ok := f.pages[page]; ok {
		return raw, nil
	}
	return map[string]any{"currentMems": []any{}}, nil
}

func (f *fakeGroupLink) join(string) (GroupJoinResult, error) {
	f.joins++
	return joinResultOf(f.joinRaw, f.joinErr)
}

func (f *fakeGroupLink) members(string) ([]Profile, error) {
	if f.joins == 0 {
		return people(1, f.outside), nil
	}
	n := 0
	if len(f.afterJoin) > 0 {
		n = f.afterJoin[min(f.calls, len(f.afterJoin)-1)]
	}
	f.calls++
	return people(1, n), nil
}

func people(from, count int) []Profile {
	out := []Profile{}
	for i := 0; i < count; i++ {
		out = append(out, Profile{UserID: fmt.Sprint(from + i), DisplayName: fmt.Sprintf("Người %d", from+i)})
	}
	return out
}

func rawPeople(from, count int) []any {
	out := []any{}
	for i := 0; i < count; i++ {
		out = append(out, map[string]any{"id": fmt.Sprint(from + i), "dName": fmt.Sprintf("Người %d", from+i)})
	}
	return out
}

func groupPage(total int, members []any, extra map[string]any) map[string]any {
	raw := map[string]any{"groupId": "g1", "name": "Nhóm", "totalMember": float64(total), "currentMems": members}
	for k, v := range extra {
		raw[k] = v
	}
	return raw
}

func noSleep(context.Context, time.Duration) error { return nil }

func scanFake(t *testing.T, f *fakeGroupLink, options GroupLinkScanOptions) GroupLinkScan {
	t.Helper()
	out, err := scanGroupLink(context.Background(), f, "https://zalo.me/g/abc", options, noSleep)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestScanGroupLinkPublicReadsPagesWithoutJoining(t *testing.T) {
	f := &fakeGroupLink{outside: 2, pages: map[int]map[string]any{
		1: groupPage(150, rawPeople(1, 99), map[string]any{"hasMoreMember": float64(1), "creatorId": "1"}),
		2: groupPage(150, rawPeople(100, 51), map[string]any{"hasMoreMember": float64(0)}),
	}}
	out := scanFake(t, f, GroupLinkScanOptions{})
	if len(out.Members) != 150 || out.State != GroupLinkOutside || out.Partial || out.Hidden || f.joins != 0 {
		t.Fatalf("members=%d state=%s partial=%v hidden=%v joins=%d", len(out.Members), out.State, out.Partial, out.Hidden, f.joins)
	}
	if out.Members[0].GroupRole != "owner" {
		t.Fatalf("role=%q", out.Members[0].GroupRole)
	}
}

func TestScanGroupLinkHiddenPendingStillReadsMembers(t *testing.T) {
	f := &fakeGroupLink{outside: 1, afterJoin: []int{0, 200},
		joinErr: errors.New("error #240 when sending requests: Waiting for approve"),
		pages: map[int]map[string]any{1: groupPage(200, []any{}, map[string]any{
			"setting": map[string]any{"lockViewMember": float64(1), "joinAppr": float64(1)}})}}
	out := scanFake(t, f, GroupLinkScanOptions{})
	if out.State != GroupLinkPending || len(out.Members) != 200 || !out.Hidden || !out.NeedApproval || out.Partial {
		t.Fatalf("%+v members=%d", out.State, len(out.Members))
	}
}

func TestScanGroupLinkAlreadyMemberSkipsJoin(t *testing.T) {
	f := &fakeGroupLink{outside: 40, pages: map[int]map[string]any{1: groupPage(40, nil, map[string]any{"isJoined": float64(1)})}}
	out := scanFake(t, f, GroupLinkScanOptions{})
	if out.State != GroupLinkMember || f.joins != 0 || len(out.Members) != 40 {
		t.Fatalf("state=%s joins=%d members=%d", out.State, f.joins, len(out.Members))
	}
}

func TestScanGroupLinkHiddenNoJoinStops(t *testing.T) {
	f := &fakeGroupLink{outside: 2, pages: map[int]map[string]any{1: groupPage(200, []any{}, nil)}}
	out, err := scanGroupLink(context.Background(), f, "x", GroupLinkScanOptions{NoJoin: true}, noSleep)
	if !errors.Is(err, ErrGroupMembersHidden) || f.joins != 0 || !out.Hidden || out.Group.Name != "Nhóm" {
		t.Fatalf("err=%v joins=%d out=%+v", err, f.joins, out)
	}
}

func TestScanGroupLinkJoinRefused(t *testing.T) {
	f := &fakeGroupLink{joinRaw: map[string]any{"error_code": float64(227), "error_message": "Nhóm không tồn tại"},
		pages: map[int]map[string]any{1: groupPage(200, []any{}, nil)}}
	if _, err := scanGroupLink(context.Background(), f, "x", GroupLinkScanOptions{}, noSleep); err == nil {
		t.Fatal("Zalo từ chối trong data phải thành lỗi")
	}
}

func TestScanGroupLinkPartialAfterJoin(t *testing.T) {
	f := &fakeGroupLink{afterJoin: []int{30}, pages: map[int]map[string]any{1: groupPage(200, []any{}, nil)}}
	out := scanFake(t, f, GroupLinkScanOptions{})
	if out.State != GroupLinkJoined || !out.Partial || len(out.Members) != 30 {
		t.Fatalf("state=%s partial=%v members=%d", out.State, out.Partial, len(out.Members))
	}
}

func TestJoinResultOf(t *testing.T) {
	already, err := joinResultOf(nil, errors.New("error #178 when sending requests: You already joined"))
	if err != nil || !already.Already {
		t.Fatalf("%+v %v", already, err)
	}
	pending, err := joinResultOf(map[string]any{"error_code": "240", "error_message": ""}, nil)
	if err != nil || !pending.Pending {
		t.Fatalf("%+v %v", pending, err)
	}
	if _, err = (&Client{}).ScanGroupLink(context.Background(), "x", GroupLinkScanOptions{}); !errors.Is(err, ErrSessionInvalid) {
		t.Fatalf("err=%v", err)
	}
}
