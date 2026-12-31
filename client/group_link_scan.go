package client

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Quét thành viên một nhóm qua ĐƯỜNG MỜI.
//
// Ba tình huống, ba đường lấy danh sách:
//
//   - nhóm công khai: đọc thẳng các trang của đường mời, không cần vào nhóm;
//   - nick đã ở trong, hoặc đã xin vào và đang chờ duyệt: getmg trả đủ mã thành viên;
//   - nhóm ẩn thành viên: phải xin vào trước. Nhóm bật duyệt thì Zalo trả "chờ duyệt",
//     và từ lúc đó getmg đã trả đủ danh sách — không phải đợi trưởng nhóm bấm duyệt.

// GroupLinkState là quan hệ của nick với nhóm sau lượt quét.
type GroupLinkState string

const (
	// GroupLinkOutside: đọc được mà không vào nhóm (nhóm công khai).
	GroupLinkOutside GroupLinkState = "outside"
	// GroupLinkMember: nick đã ở trong nhóm từ trước.
	GroupLinkMember GroupLinkState = "member"
	// GroupLinkJoined: nick vừa vào nhóm trong lượt quét này.
	GroupLinkJoined GroupLinkState = "joined"
	// GroupLinkPending: đã xin vào, đang chờ duyệt.
	GroupLinkPending GroupLinkState = "pending"
)

// ErrGroupMembersHidden: nhóm ẩn thành viên, mà bên gọi không cho xin vào.
var ErrGroupMembersHidden = errors.New("zalo-kit: nhóm ẩn danh sách thành viên")

// GroupLinkScanOptions chỉnh một lượt quét.
type GroupLinkScanOptions struct {
	// NoJoin: nhóm ẩn thì dừng ở ErrGroupMembersHidden, không xin vào.
	NoJoin bool
}

// GroupLinkScan là kết quả một lượt quét.
type GroupLinkScan struct {
	Group       Group          `json:"group"`
	Description string         `json:"description,omitempty"`
	State       GroupLinkState `json:"state"`
	// Hidden: nhóm ẩn danh sách thành viên với người ngoài.
	Hidden bool `json:"hidden"`
	// NeedApproval: vào nhóm phải chờ trưởng nhóm duyệt.
	NeedApproval bool      `json:"needApproval"`
	Members      []Profile `json:"members"`
	// Partial: chỉ đọc được một phần (Zalo ngắt giữa chừng, nhóm vẫn còn ẩn...).
	Partial bool `json:"partial"`
}

// GroupJoinResult là kết quả xin vào nhóm.
type GroupJoinResult struct {
	// Pending: đã gửi yêu cầu, chờ duyệt.
	Pending bool
	// Already: nick đã ở trong nhóm.
	Already bool
}

const (
	// groupLinkMaxPages: trần số trang đọc từ đường mời (99 người/trang).
	groupLinkMaxPages = 100
	groupLinkPageGap  = 600 * time.Millisecond
)

// membersAfterJoinWaits: Zalo cần vài nhịp sau khi xin vào mới trả danh sách.
var membersAfterJoinWaits = []time.Duration{
	500 * time.Millisecond, time.Second, 1500 * time.Millisecond, 2 * time.Second, 3 * time.Second,
}

// groupLinkCalls là các lời gọi Zalo mà lượt quét cần; tách ra để kiểm thử cả luồng.
type groupLinkCalls interface {
	linkPage(link string, page int) (map[string]any, error)
	join(link string) (GroupJoinResult, error)
	members(groupID string) ([]Profile, error)
}

// JoinGroupLink xin vào nhóm và nói rõ đã vào, đang chờ duyệt, hay vốn đã ở trong.
func (c *Client) JoinGroupLink(inviteURL string) (GroupJoinResult, error) {
	inviteURL = strings.TrimSpace(inviteURL)
	if inviteURL == "" {
		return GroupJoinResult{}, errors.New("zalo-kit: thiếu đường mời")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	api, err := c.guard()
	if err != nil {
		return GroupJoinResult{}, err
	}
	raw, err := api.JoinGroup(inviteURL)
	return joinResultOf(raw, err)
}

// joinResultOf: Zalo báo "chờ duyệt" và "đã ở trong" bằng LỖI, ở vỏ ngoài hoặc trong data.
func joinResultOf(raw any, err error) (GroupJoinResult, error) {
	if err == nil {
		err = zaloRejected(raw)
	}
	if err != nil {
		text := strings.ToLower(err.Error())
		switch {
		case containsAny(text, "#240", "waiting for appr", "wait for appr", "need approval", "pending approval",
			"chờ duyệt", "chờ phê duyệt"):
			return GroupJoinResult{Pending: true}, nil
		case containsAny(text, "#178", "already", "is member", "đã tham gia", "đã là thành viên", "đã ở trong"):
			return GroupJoinResult{Already: true}, nil
		}
		return GroupJoinResult{}, fmt.Errorf("zalo-kit: vào nhóm theo đường mời: %w", err)
	}
	if data, ok := raw.(map[string]any); ok && mapFlag(data, "needApproval", "pendingApproval", "isPending") {
		return GroupJoinResult{Pending: true}, nil
	}
	return GroupJoinResult{}, nil
}

func containsAny(text string, hints ...string) bool {
	for _, hint := range hints {
		if strings.Contains(text, hint) {
			return true
		}
	}
	return false
}

func mapFlag(raw map[string]any, keys ...string) bool {
	for _, key := range keys {
		if flag := firstFlag(raw, key); flag != nil && *flag {
			return true
		}
	}
	return false
}

// ScanGroupLink đọc thành viên nhóm qua đường mời, xin vào nhóm khi không còn đường nào khác.
//
// KHÔNG tự rời nhóm: đổi mã thành viên ra mã dùng chung chỉ đúng khi nick còn liên hệ với nhóm,
// nên bên gọi rời sau khi đã đổi xong. Khoá phiên chỉ giữ trong từng lời gọi, không giữ lúc chờ.
func (c *Client) ScanGroupLink(ctx context.Context, inviteURL string, options GroupLinkScanOptions) (GroupLinkScan, error) {
	inviteURL = strings.TrimSpace(inviteURL)
	if inviteURL == "" {
		return GroupLinkScan{}, errors.New("zalo-kit: thiếu đường mời")
	}
	return scanGroupLink(ctx, clientGroupLinkCalls{c}, inviteURL, options, sleepContext)
}

type clientGroupLinkCalls struct{ client *Client }

func (a clientGroupLinkCalls) linkPage(link string, page int) (map[string]any, error) {
	a.client.mu.Lock()
	defer a.client.mu.Unlock()
	api, err := a.client.guard()
	if err != nil {
		return nil, err
	}
	raw := api.CheckGroupPage(link, page)
	if len(raw) == 0 {
		return nil, errors.New("zalo-kit: không đọc được đường mời nhóm")
	}
	if err = zaloRejected(raw); err != nil {
		return nil, fmt.Errorf("zalo-kit: đọc đường mời nhóm: %w", err)
	}
	return raw, nil
}

func (a clientGroupLinkCalls) join(link string) (GroupJoinResult, error) {
	return a.client.JoinGroupLink(link)
}

func (a clientGroupLinkCalls) members(groupID string) ([]Profile, error) {
	return a.client.GroupMembers(groupID)
}

func sleepContext(ctx context.Context, wait time.Duration) error {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func scanGroupLink(ctx context.Context, calls groupLinkCalls, link string, options GroupLinkScanOptions,
	sleep func(context.Context, time.Duration) error) (GroupLinkScan, error) {
	first, err := calls.linkPage(link, 1)
	if err != nil {
		return GroupLinkScan{}, err
	}
	out := groupLinkScanOf(first)
	if out.Group.GroupID == "" {
		return out, errors.New("zalo-kit: đường mời không dẫn tới nhóm nào")
	}

	// Nick đã ở trong hoặc đang chờ duyệt thì danh sách đủ có ngay, khỏi lật trang. Người ngoài
	// cũng có thể nhận về vài mã (trưởng/phó nhóm), nên chỉ tin khi đủ gần hết nhóm.
	if members, memberErr := calls.members(out.Group.GroupID); memberErr == nil &&
		(mapFlag(first, "isJoined", "joined") || coversGroup(len(members), out.Group.MemberCount)) && len(members) > 0 {
		out.State = GroupLinkMember
		out.setMembers(members)
		return out, nil
	}

	if !out.Hidden {
		members, complete, pageErr := readLinkPages(ctx, calls, link, first, out.Group.MemberCount, sleep)
		if pageErr != nil && len(members) == 0 {
			return out, pageErr
		}
		out.setMembers(members)
		if complete || options.NoJoin {
			out.Partial = !complete
			return out, nil
		}
	}
	if options.NoJoin {
		return out, ErrGroupMembersHidden
	}

	joined, err := calls.join(link)
	if err != nil {
		if len(out.Members) > 0 {
			out.Partial = true
			return out, nil
		}
		return out, err
	}
	switch {
	case joined.Pending:
		out.State = GroupLinkPending
	case joined.Already:
		out.State = GroupLinkMember
	default:
		out.State = GroupLinkJoined
	}
	for _, wait := range membersAfterJoinWaits {
		if err = sleep(ctx, wait); err != nil {
			break
		}
		members, memberErr := calls.members(out.Group.GroupID)
		if memberErr == nil && len(members) > len(out.Members) {
			out.setMembers(members)
			if coversGroup(len(members), out.Group.MemberCount) {
				return out, nil
			}
		}
	}
	out.Partial = !coversGroup(len(out.Members), out.Group.MemberCount)
	return out, nil
}

// coversGroup: Zalo đếm cả tài khoản đã xoá, nên danh sách đủ vẫn hụt vài phần trăm so với tổng.
func coversGroup(read, total int) bool {
	return read > 0 && (total <= 0 || read*100 >= total*90)
}

func (s *GroupLinkScan) setMembers(members []Profile) {
	s.Members = members
	if s.Group.MemberCount < len(members) {
		s.Group.MemberCount = len(members)
	}
}

func readLinkPages(ctx context.Context, calls groupLinkCalls, link string, first map[string]any, total int,
	sleep func(context.Context, time.Duration) error) ([]Profile, bool, error) {
	members, seen := []Profile{}, map[string]bool{}
	for page, raw := 1, first; page <= groupLinkMaxPages; page++ {
		if page > 1 {
			if err := sleep(ctx, groupLinkPageGap); err != nil {
				return members, false, err
			}
			next, err := calls.linkPage(link, page)
			if err != nil {
				return members, false, err
			}
			raw = next
		}
		added := 0
		for _, profile := range linkPageMembers(raw) {
			if !seen[profile.UserID] {
				seen[profile.UserID] = true
				members = append(members, profile)
				added++
			}
		}
		more := mapFlag(raw, "hasMoreMember", "has_more_member")
		if added == 0 || (!more && (total <= 0 || len(members) >= total)) {
			break
		}
	}
	return members, coversGroup(len(members), total), nil
}

// linkPageMembers đọc currentMems. Người chưa có tên vẫn giữ lại: đã có mã thì vẫn hỏi tên sau được.
func linkPageMembers(raw map[string]any) []Profile {
	list, _ := raw["currentMems"].([]any)
	out := make([]Profile, 0, len(list))
	for _, item := range list {
		node, ok := item.(map[string]any)
		if !ok {
			continue
		}
		profile, ok := profileFromMap(node)
		if !ok {
			profile = Profile{UserID: firstID(node, "id", "userId", "uid"), Avatar: firstString(node, "avatar", "avt")}
		}
		if profile.UserID = normalizeMemberID(profile.UserID); profile.UserID == "" {
			continue
		}
		out = append(out, profile)
	}
	owner, admins := groupRolesFromAny(raw)
	if owner != "" || len(admins) > 0 {
		for i := range out {
			switch id := out[i].UserID; {
			case id == owner:
				out[i].GroupRole = "owner"
			case admins[id]:
				out[i].GroupRole = "admin"
			default:
				out[i].GroupRole = "member"
			}
		}
	}
	return out
}

func groupLinkScanOf(raw map[string]any) GroupLinkScan {
	count, _ := firstScalar(raw, "totalMember", "memberCount")
	total := 0
	_, _ = fmt.Sscanf(count, "%d", &total)
	setting, _ := raw["setting"].(map[string]any)
	out := GroupLinkScan{
		Group: Group{
			GroupID:     normalizeMemberID(firstID(raw, "groupId", "grid", "id")),
			GlobalID:    firstString(raw, "globalId", "global_id"),
			Name:        firstString(raw, "name"),
			Avatar:      firstString(raw, "fullAvt", "avt"),
			OwnerID:     normalizeMemberID(firstID(raw, "creatorId", "ownerId")),
			MemberCount: total,
		},
		Description:  firstString(raw, "desc", "description"),
		State:        GroupLinkOutside,
		Hidden:       mapFlag(raw, "lockViewMember") || mapFlag(setting, "lockViewMember"),
		NeedApproval: mapFlag(raw, "needApproval", "needAppr", "joinAppr") || mapFlag(setting, "joinAppr"),
	}
	// Không báo ẩn mà trang đầu trống trong khi nhóm có người: thực tế vẫn là ẩn.
	if list, _ := raw["currentMems"].([]any); len(list) == 0 && total > 0 {
		out.Hidden = true
	}
	return out
}
