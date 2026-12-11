package call

// Gọi NHÓM Zalo (thoại; nhận được hình của người bật camera).
//
// Vòng đời:
//   - gọi đi (host): 12433 tạo phòng → vào phòng ngay (media + ping) → chờ bắt tay ≤ 3 s →
//     12434 đổ chuông mọi thành viên (một lần) → 12098 phát trạng thái;
//   - gọi đến: sự kiện group_request → đổ chuông; Accept = CHỈ 12436 (không 12043) → vào phòng;
//     Reject = chỉ tắt chuông ở máy mình (không có "từ chối nhóm");
//   - rời phòng: 12438 rồi 12446 (nhật ký của riêng mình); host chưa vào phòng thì 12437.
//
// Phòng sống hay không do ping 12097 quyết định (5 lần lỗi liền → gác máy; bỏ qua -3 "List incall empty").

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/thteam47/zago/zcall"
)

// GroupMemberView — một người trong cuộc gọi nhóm (báo ra ngoài).
type GroupMemberView struct {
	Short  uint32 `json:"short"`
	Long   string `json:"long,omitempty"`
	Name   string `json:"name,omitempty"`
	Avatar string `json:"avatar,omitempty"`
	State  int    `json:"state"` // zcall.Group*: 1 mời, 2 vào, 3 đã nối, 0 rời, 4 vắng
	Mic    bool   `json:"mic"`
	Cam    bool   `json:"cam"`
	Self   bool   `json:"self,omitempty"`
	Host   bool   `json:"host,omitempty"`
}

// GroupView — phần riêng của sự kiện gọi nhóm.
type GroupView struct {
	ConvID  string            `json:"convId"` // id hội thoại nhóm 18 số
	Name    string            `json:"name,omitempty"`
	Avatar  string            `json:"avatar,omitempty"`
	Members []GroupMemberView `json:"members,omitempty"`
	// Slots: mã luồng WebRTC ("slot-<i>") → uid ngắn người đang chiếm ô đó (để trình duyệt gắn
	// âm thanh / hình vào đúng người).
	Slots map[string]uint32 `json:"slots,omitempty"`
}

// Session — một cuộc gọi (1-1 hoặc nhóm) như ứng dụng nhìn thấy.
type Session interface {
	ID() string
	Direction() string
	Video() bool
	IsGroup() bool
	Snapshot() Event
	Attach(offer string) (string, error)
	Accept() error
	Reject() error
	Hangup() error
}

// IsGroup — cuộc gọi 1-1.
func (c *Call) IsGroup() bool { return false }

type groupMember struct {
	short     uint32
	long      string
	name      string
	avatar    string
	state     int
	audio     int // 0 = mic bật
	video     int // 0 = cam bật
	joinTime  int64
	everIn    bool
	greetedAt time.Time
}

// GroupCall — một cuộc gọi nhóm.
type GroupCall struct {
	m      *Manager
	id     uint32
	dir    string
	convID string

	ctx    context.Context
	cancel context.CancelFunc

	mu        sync.Mutex
	name      string
	avatar    string
	video     bool
	callType  int
	host      uint32
	self      uint32
	voipGID   uint64
	setting   zcall.GroupSetting
	members   map[uint32]*groupMember
	noise     map[string]uint32 // uid dài → uid ngắn
	invited   []string          // uid dài người được mời (host)
	state     string
	entered   bool
	enteredAt time.Time
	joinTime  int64
	muted     bool
	pingFail  int
	ended     bool
	endOnce   sync.Once
	media     *groupMedia
	web       *groupWeb
	callerNm  string
}

const groupRingTimeout = 60 * time.Second

func newGroupCall(m *Manager, id uint32, dir, convID string) *GroupCall {
	ctx, cancel := context.WithCancel(context.Background())
	return &GroupCall{m: m, id: id, dir: dir, convID: convID, ctx: ctx, cancel: cancel,
		members: map[uint32]*groupMember{}, noise: map[string]uint32{}, state: EventIncoming}
}

// ID dạng chuỗi.
func (g *GroupCall) ID() string { return strconv.FormatUint(uint64(g.id), 10) }

// Direction in | out.
func (g *GroupCall) Direction() string { return g.dir }

// IsGroup — luôn true.
func (g *GroupCall) IsGroup() bool { return true }

// Video cho biết cuộc gọi nhóm là gọi video.
func (g *GroupCall) Video() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.video
}

// Snapshot trạng thái hiện tại.
func (g *GroupCall) Snapshot() Event {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.eventLocked(g.state)
}

func (g *GroupCall) eventLocked(kind string) Event {
	ev := Event{Kind: kind, CallID: g.ID(), Direction: g.dir, Video: g.video, Peer: g.convID,
		PeerName: g.name, At: time.Now().UnixMilli()}
	if g.callerNm != "" && g.dir == DirectionIn && g.name == "" {
		ev.PeerName = g.callerNm
	}
	view := &GroupView{ConvID: g.convID, Name: g.name, Avatar: g.avatar}
	ids := make([]uint32, 0, len(g.members))
	for id := range g.members {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for _, id := range ids {
		mem := g.members[id]
		view.Members = append(view.Members, GroupMemberView{Short: id, Long: mem.long, Name: mem.name, Avatar: mem.avatar,
			State: mem.state, Mic: mem.audio == 0, Cam: mem.video == 0 && mem.state == zcall.GroupConnected,
			Self: id == g.self, Host: id == g.host})
	}
	if g.web != nil {
		view.Slots = g.web.slotMap()
	}
	ev.Group = view
	return ev
}

func (g *GroupCall) emit(kind string, mod func(*Event)) {
	g.mu.Lock()
	if kind != EventGroupRoster {
		g.state = kind
	}
	ev := g.eventLocked(kind)
	g.mu.Unlock()
	if mod != nil {
		mod(&ev)
	}
	g.m.onEvent(ev)
}

func (g *GroupCall) call(path string, payload map[string]any) (map[string]any, error) {
	resp, err := g.m.sig.VoiceCall(path, payload)
	if err != nil {
		g.m.logf("group %d %s lỗi: %v", g.id, path, err)
	}
	return resp, err
}

// ---------------------------------------------------------------- gọi đi

// DialGroup gọi nhóm: convID = id hội thoại nhóm 18 số, membersLong = uid dài thành viên (lọc bỏ mình).
func (m *Manager) DialGroup(convID, name, avatar string, membersLong []string, video bool) (*GroupCall, error) {
	convID = strings.TrimPrefix(strings.TrimSpace(convID), "g")
	if convID == "" {
		return nil, fmt.Errorf("zalocall: thiếu nhóm")
	}
	if m.busy() {
		return nil, ErrBusy
	}
	invited := cleanLongUIDs(membersLong, m.selfLong())
	if len(invited) == 0 {
		return nil, fmt.Errorf("zalocall: nhóm không có thành viên nào khác để gọi")
	}
	g := newGroupCall(m, zcall.NewGroupCallID(), DirectionOut, convID)
	g.name, g.avatar, g.video, g.invited = name, avatar, video, invited
	g.callType = 0
	if video {
		g.callType = 1
	}
	g.state = EventDialing
	m.addGroup(g)
	go g.runDial()
	return g, nil
}

func (g *GroupCall) runDial() {
	g.emit(EventDialing, nil)
	g.mu.Lock()
	name, avatar, invited := g.name, g.avatar, append([]string(nil), g.invited...)
	g.mu.Unlock()
	resp, err := g.call(zcall.PathGroupRequestCall, zcall.GroupRequestCallPayload(g.convID, g.id, name, avatar, 0, invited))
	if err != nil {
		g.finish(ReasonFailed, err, false)
		return
	}
	if zcall.GroupFailed(resp, false) {
		g.finish(ReasonFailed, fmt.Errorf("group/requestcall bị từ chối: %v", truncate(resp)), false)
		return
	}
	set := zcall.ParseGroupSetting(resp)
	if !set.MediaReady() || set.HostShort == 0 {
		g.finish(ReasonFailed, fmt.Errorf("group/requestcall thiếu relay/khoá/uid (servers=%d host=%d)", len(set.Servers), set.HostShort), false)
		return
	}
	g.mu.Lock()
	if set.CallID != 0 && set.CallID != g.id {
		g.m.logf("group %d: server đổi callId → %d", g.id, set.CallID)
	}
	g.setting = set
	g.host, g.self, g.voipGID = set.HostShort, set.HostShort, set.VoipGroupID
	g.mergeNoiseLocked(set.Noise)
	g.upsertLocked(&groupMember{short: g.self, state: zcall.GroupJoined})
	for _, long := range invited {
		if s := g.noise[long]; s != 0 {
			g.upsertLocked(&groupMember{short: s, long: long, state: zcall.GroupInvited})
		}
	}
	g.mergeMembersLocked(set.Members, false)
	g.mu.Unlock()
	g.m.selfShort.Store(set.HostShort)

	if err := g.enter(); err != nil {
		g.finish(ReasonFailed, err, true)
		return
	}
	g.emit(EventRinging, nil)
	// Chờ bắt tay relay (≤ 3 s) để 12434 mang đúng relay đã chọn — server dựng callSetting cho callee từ đây.
	ms := g.mediaSession()
	srv, ok := ms.waitReady(3 * time.Second)
	if !ok {
		g.finish(ReasonFailed, errors.New("không bắt tay được relay gọi nhóm"), true)
		return
	}
	g.mu.Lock()
	host, video, sess := g.host, g.video, g.setting.Session
	g.mu.Unlock()
	resp, err = g.call(zcall.PathGroupRequest, zcall.GroupRequestPayload(g.convID, g.id, video, sess,
		srv.RTP, orStr(srv.RTCP, srv.RTP), srv.RTP6, srv.RTCP6, name, avatar, host, 0, invited))
	if err != nil || zcall.GroupFailed(resp, false) {
		g.m.logf("group %d group/request lỗi: %v %v", g.id, err, truncate(resp))
		g.finish(ReasonFailed, fmt.Errorf("không đổ chuông được các thành viên"), true)
		return
	}
	g.broadcast()
	go g.ringWatch()
}

// ringWatch: host gọi mà 60 s không ai vào thì tự gác (Zalo không có hẹn giờ chuông cho nhóm).
func (g *GroupCall) ringWatch() {
	select {
	case <-g.ctx.Done():
	case <-time.After(groupRingTimeout):
		g.mu.Lock()
		anyone := false
		for id, mem := range g.members {
			if id != g.self && mem.everIn {
				anyone = true
			}
		}
		g.mu.Unlock()
		if !anyone {
			g.finish(ReasonNoAnswer, nil, true)
		}
	}
}

// ---------------------------------------------------------------- gọi đến

func (m *Manager) handleGroup(ev zcall.VoipEvent) {
	act := zcall.NormalizeGroupAct(ev.Act)
	set := zcall.ParseGroupSetting(ev.Data)
	id := set.CallID
	if id == 0 {
		return
	}
	m.mu.Lock()
	g := m.groups[id]
	m.mu.Unlock()
	if g != nil {
		g.onVoip(act, ev, set)
		return
	}
	if act != zcall.ActGroupRequest {
		return
	}
	if m.busy() {
		m.logf("bỏ qua cuộc gọi nhóm đến %d: đang bận", id)
		return
	}
	g = newGroupCall(m, id, DirectionIn, set.ConvGID)
	g.mu.Lock()
	g.setting = set
	g.name, g.avatar, g.callerNm = set.GroupName, set.GroupAvatar, set.CallerName
	g.callType = set.CallType
	g.video = zcall.GroupCallTypeIsVideo(set.CallType)
	g.host, g.self, g.voipGID = set.HostShort, set.SelfShort, set.VoipGroupID
	if g.self == 0 {
		g.self = m.ownShort()
	}
	g.mergeNoiseLocked(set.Noise)
	g.mergeMembersLocked(set.Members, false)
	g.mu.Unlock()
	if g.self != 0 {
		m.selfShort.Store(g.self)
	}
	m.addGroup(g)
	g.emit(EventIncoming, nil)
	go func() {
		select {
		case <-g.ctx.Done():
		case <-time.After(groupRingTimeout):
			g.mu.Lock()
			waiting := !g.entered
			g.mu.Unlock()
			if waiting {
				g.finish(ReasonNoAnswer, nil, false)
			}
		}
	}()
}

// Accept nghe cuộc gọi nhóm: CHỈ 12436 (12043 sau answer bị từ chối "đang tham gia ở thiết bị khác").
func (g *GroupCall) Accept() error {
	g.mu.Lock()
	if g.dir != DirectionIn || g.entered || g.ended {
		g.mu.Unlock()
		return nil
	}
	host, callType, partners := g.host, g.callType, g.shortPartnersLocked()
	g.mu.Unlock()
	g.emit(EventConnecting, nil)
	resp, err := g.call(zcall.PathGroupAnswer, zcall.GroupAnswerPayload(g.id, host, callType, partners))
	if err != nil {
		g.finish(ReasonFailed, err, false)
		return err
	}
	if zcall.GroupFailed(resp, false) {
		err = fmt.Errorf("group/answer bị từ chối: %v", truncate(resp))
		g.finish(ReasonFailed, err, false)
		return err
	}
	set := zcall.ParseGroupSetting(resp)
	g.mu.Lock()
	if set.MediaReady() {
		g.setting.Servers, g.setting.Session = set.Servers, orStr(set.Session, g.setting.Session)
		if set.SRTPKey != "" {
			g.setting.SRTPKey = set.SRTPKey
		}
	}
	if set.IntervalSec > 0 {
		g.setting.IntervalSec = set.IntervalSec
	}
	if g.self == 0 {
		g.self = orU32(set.SelfShort, set.HostShort)
	}
	g.mergeNoiseLocked(set.Noise)
	g.mergeMembersLocked(set.Members, false)
	g.mu.Unlock()
	if err := g.enter(); err != nil {
		g.finish(ReasonFailed, err, true)
		return err
	}
	return nil
}

// Reject tắt chuông ở máy mình — gọi nhóm không có lệnh từ chối (gửi gì cũng ảnh hưởng phòng người khác).
func (g *GroupCall) Reject() error {
	g.mu.Lock()
	entered := g.entered
	g.mu.Unlock()
	if entered || g.dir == DirectionOut {
		return g.Hangup()
	}
	g.finish(ReasonDeclined, nil, false)
	return nil
}

// Hangup rời cuộc gọi nhóm (host chưa vào phòng thì huỷ).
func (g *GroupCall) Hangup() error {
	g.finish(ReasonHangup, nil, true)
	return nil
}

// SetMuted bật/tắt mic (báo cả phòng qua 12098; Opus im lặng vẫn đi đều).
func (g *GroupCall) SetMuted(muted bool) {
	g.mu.Lock()
	g.muted = muted
	g.mu.Unlock()
	g.broadcast()
}

func (g *GroupCall) onVoip(act string, ev zcall.VoipEvent, set zcall.GroupSetting) {
	from := uint32(ev.Int(0, "fromId", "userId"))
	switch act {
	case zcall.ActGroupCancel:
		g.mu.Lock()
		entered := g.entered
		g.mu.Unlock()
		if !entered {
			g.finish(ReasonCancelled, nil, false)
		}
	case zcall.ActGroupAnswer:
		g.mu.Lock()
		self, entered := g.self, g.entered
		g.mu.Unlock()
		if from != 0 && from == self {
			if !entered {
				g.finish(ReasonAnsweredElsewhere, nil, false)
			}
			return
		}
		if from != 0 {
			g.mu.Lock()
			g.upsertLocked(&groupMember{short: from, state: zcall.GroupConnected})
			g.mu.Unlock()
			g.onSomeoneJoined()
			g.greet(from)
		}
	case zcall.ActGroupAddUser:
		g.mu.Lock()
		g.mergeNoiseLocked(set.Noise)
		for _, s := range set.ToShort {
			g.upsertLocked(&groupMember{short: s, state: zcall.GroupInvited})
		}
		g.mergeMembersLocked(set.Members, false)
		g.mu.Unlock()
		g.rosterChanged()
	case zcall.ActGroupBroadcast:
		if from == 0 {
			return
		}
		mem := &groupMember{short: from, state: -1, audio: -1, video: -1}
		if n := ev.Int(-1, "callState", "callstate"); n >= 0 {
			mem.state = int(n)
		}
		if n := ev.Int(-1, "audioState", "audiostate"); n >= 0 {
			mem.audio = int(n)
		}
		if n := ev.Int(-1, "videoState", "videostate"); n >= 0 {
			mem.video = int(n)
		}
		g.mu.Lock()
		g.upsertLocked(mem)
		g.mu.Unlock()
		g.rosterChanged()
	case zcall.ActGroupEndCall:
		g.mu.Lock()
		host := g.host
		if m := g.members[from]; m != nil && from != host {
			m.state, m.audio, m.video = zcall.GroupLeft, 1, 1
		}
		g.mu.Unlock()
		if from == 0 || from == host {
			g.finish(ReasonRemoteHangup, nil, false)
			return
		}
		g.rosterChanged()
	case zcall.ActGroupFinish, zcall.ActGroupEnd:
		g.finish(ReasonRemoteHangup, nil, false)
	}
}

// ---------------------------------------------------------------- trong phòng

// enter: vào phòng — mở media, bắt đầu ping.
func (g *GroupCall) enter() error {
	g.mu.Lock()
	if g.entered {
		g.mu.Unlock()
		return nil
	}
	g.entered, g.enteredAt = true, time.Now()
	if me := g.members[g.self]; me != nil {
		me.state, me.everIn = zcall.GroupJoined, true
		g.joinTime = me.joinTime
	} else if g.self != 0 {
		g.members[g.self] = &groupMember{short: g.self, state: zcall.GroupJoined, everIn: true}
	}
	set := g.setting
	g.mu.Unlock()
	ms, err := startGroupMedia(g, set)
	if err != nil {
		return err
	}
	g.mu.Lock()
	g.media = ms
	g.mu.Unlock()
	go g.pingLoop()
	if g.dir == DirectionIn {
		g.emit(EventConnected, nil)
		g.broadcast()
	}
	return nil
}

func (g *GroupCall) mediaSession() *groupMedia {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.media
}

// onSomeoneJoined: host báo "đã kết nối" khi người đầu tiên vào.
func (g *GroupCall) onSomeoneJoined() {
	g.mu.Lock()
	first := g.dir == DirectionOut && g.state != EventConnected
	g.mu.Unlock()
	if first {
		g.emit(EventConnected, nil)
	} else {
		g.rosterChanged()
	}
	if ms := g.mediaSession(); ms != nil {
		ms.rosterChanged()
	}
}

func (g *GroupCall) rosterChanged() {
	if ms := g.mediaSession(); ms != nil {
		ms.rosterChanged()
	}
	g.emit(EventGroupRoster, nil)
}

// greet: người mới vào chưa biết trạng thái mic/cam của mình → phát ngay và lặp sau 2 s.
func (g *GroupCall) greet(who uint32) {
	g.broadcast()
	go func() {
		select {
		case <-g.ctx.Done():
		case <-time.After(2 * time.Second):
			g.broadcast()
		}
	}()
}

func (g *GroupCall) myStates() (callState, audio, video int) {
	callState = zcall.GroupJoined
	if ms := g.media; ms != nil && ms.ready() {
		callState = zcall.GroupConnected
	}
	audio, video = 0, 1
	if g.muted {
		audio = 1
	}
	return
}

// broadcast — 12098 phát trạng thái mic/cam của mình.
func (g *GroupCall) broadcast() {
	g.mu.Lock()
	if !g.entered || g.ended {
		g.mu.Unlock()
		return
	}
	cs, a, v := g.myStates()
	host, self := g.host, g.self
	g.mu.Unlock()
	_, _ = g.call(zcall.PathGroupBroadcast, zcall.GroupPingPayload(g.id, host, self, cs, a, v))
}

func (g *GroupCall) pingLoop() {
	g.mu.Lock()
	every := time.Duration(g.setting.IntervalSec) * time.Second
	g.mu.Unlock()
	if every <= 0 {
		every = 10 * time.Second
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-g.ctx.Done():
			return
		case <-t.C:
		}
		g.mu.Lock()
		cs, a, v := g.myStates()
		host, self := g.host, g.self
		g.mu.Unlock()
		resp, err := g.call(zcall.PathGroupPing, zcall.GroupPingPayload(g.id, host, self, cs, a, v))
		failed := err != nil || (zcall.GroupFailed(resp, false) && zcall.GroupErrorCode(resp) != -3)
		g.mu.Lock()
		if failed {
			g.pingFail++
		} else {
			g.pingFail = 0
		}
		fails := g.pingFail
		changed := false
		if !failed {
			set := zcall.ParseGroupSetting(resp)
			changed = g.mergeMembersLocked(set.Members, set.HasMembers)
		}
		g.mu.Unlock()
		if fails >= 5 {
			g.finish(ReasonMediaTimeout, errors.New("mất liên lạc với phòng gọi nhóm"), true)
			return
		}
		if changed {
			g.rosterChanged()
		}
	}
}

// ---------------------------------------------------------------- kết thúc

func (g *GroupCall) finish(reason string, err error, notify bool) {
	g.endOnce.Do(func() {
		g.mu.Lock()
		g.ended = true
		entered := g.entered
		dur := int64(0)
		if entered {
			dur = int64(time.Since(g.enteredAt).Seconds())
		}
		host, self, callType, voip := g.host, g.self, g.callType, g.voipGID
		partners := g.shortPartnersLocked()
		joinTime := g.joinTime
		if joinTime == 0 && entered {
			joinTime = g.enteredAt.Unix()
		}
		ms, web := g.media, g.web
		g.mu.Unlock()

		if notify && host != 0 {
			if entered {
				_, _ = g.call(zcall.PathGroupEndCall, zcall.GroupAnswerPayload(g.id, host, callType, partners))
				_, _ = g.call(zcall.PathGroupFinish, zcall.GroupFinishPayload(g.id, callType, host, partners, dur, joinTime))
			} else if g.dir == DirectionOut {
				_, _ = g.call(zcall.PathGroupCancel, zcall.GroupCancelPayload(g.id, host, callType, partners, voip))
			}
		}
		_ = self
		g.cancel()
		if ms != nil {
			ms.stop()
		}
		if web != nil {
			web.close()
		}
		g.m.removeGroup(g)
		g.emit(EventEnded, func(ev *Event) {
			ev.Reason, ev.DurationSec = reason, dur
			if err != nil {
				ev.Error = err.Error()
			}
		})
		g.m.logf("group %d kết thúc: %s (%ds) %v", g.id, reason, dur, err)
	})
}

// ---------------------------------------------------------------- roster

func (g *GroupCall) mergeNoiseLocked(noise map[string]uint32) {
	for long, short := range noise {
		if short == 0 || long == "" {
			continue
		}
		g.noise[long] = short
		if mem := g.members[short]; mem != nil && mem.long == "" {
			mem.long = long
		}
	}
}

// upsertLocked gộp một thành viên: giữ tên/ảnh đã biết; trạng thái < 0 = không đổi.
func (g *GroupCall) upsertLocked(in *groupMember) bool {
	if in.short == 0 {
		return false
	}
	mem := g.members[in.short]
	if mem == nil {
		mem = &groupMember{short: in.short, state: zcall.GroupInvited, audio: 0, video: 1}
		g.members[in.short] = mem
	}
	before := *mem
	if in.long != "" {
		mem.long = in.long
	}
	for long, s := range g.noise {
		if s == in.short && mem.long == "" {
			mem.long = long
		}
	}
	if in.name != "" {
		mem.name = in.name
	}
	if in.avatar != "" {
		mem.avatar = in.avatar
	}
	if in.state >= 0 {
		mem.state = in.state
		if in.state == zcall.GroupJoined || in.state == zcall.GroupConnected {
			mem.everIn = true
		}
	}
	if in.audio >= 0 {
		mem.audio = in.audio
	}
	if in.video >= 0 {
		mem.video = in.video
	}
	if in.joinTime != 0 {
		mem.joinTime = in.joinTime
		if in.short == g.self {
			g.joinTime = in.joinTime
		}
	}
	return before != *mem
}

// mergeMembersLocked gộp partnerInfo; authoritative = danh sách đầy đủ (ping có roster) →
// ai không có mặt (trừ mình) thành rời / vắng. Ping keepalive (không partnerInfo) KHÔNG đánh vắng ai.
func (g *GroupCall) mergeMembersLocked(list []zcall.GroupMember, authoritative bool) bool {
	changed := false
	seen := map[uint32]bool{}
	for _, it := range list {
		seen[it.Short] = true
		in := &groupMember{short: it.Short, name: it.Name, avatar: it.Avatar, state: -1, audio: -1, video: -1, joinTime: it.JoinTime}
		if it.HasState {
			in.state, in.audio, in.video = it.CallState, it.Audio, it.Video
		}
		if g.upsertLocked(in) {
			changed = true
		}
	}
	if authoritative && len(list) > 0 {
		for id, mem := range g.members {
			if id == g.self || seen[id] {
				continue
			}
			want := zcall.GroupAbsent
			if mem.everIn {
				want = zcall.GroupLeft
			}
			if mem.state != want && mem.state != zcall.GroupInvited {
				mem.state = want
				changed = true
			}
		}
	}
	return changed
}

// shortPartnersLocked: uid ngắn mọi thành viên đã biết (gồm host và mình), sắp tăng.
func (g *GroupCall) shortPartnersLocked() []uint32 {
	set := map[uint32]bool{}
	for id := range g.members {
		set[id] = true
	}
	if g.host != 0 {
		set[g.host] = true
	}
	if g.self != 0 {
		set[g.self] = true
	}
	out := make([]uint32, 0, len(set))
	for id := range set {
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// activeOthersLocked: uid ngắn người khác đang ở trong phòng / được mời (cho 0x0d).
func (g *GroupCall) activeOthersLocked() []uint32 {
	var out []uint32
	for id, mem := range g.members {
		if id == g.self || mem.state == zcall.GroupLeft || mem.state == zcall.GroupAbsent {
			continue
		}
		out = append(out, id)
	}
	return out
}

func (g *GroupCall) markMediaFrom(ssrc uint32, video bool) {
	g.mu.Lock()
	mem := g.members[ssrc]
	changed := false
	if mem == nil {
		mem = &groupMember{short: ssrc, video: 1}
		g.members[ssrc] = mem
		changed = true
	}
	if mem.state != zcall.GroupConnected {
		mem.state, mem.everIn, changed = zcall.GroupConnected, true, true
	}
	if video && mem.video != 0 {
		mem.video, changed = 0, true
	}
	g.mu.Unlock()
	if changed {
		g.onSomeoneJoined()
	}
}

// ---------------------------------------------------------------- tiện ích

func cleanLongUIDs(list []string, selfLong string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range list {
		s = strings.TrimSuffix(strings.TrimSpace(s), "_0")
		if len(s) < 6 || s == selfLong || seen[s] || strings.Trim(s, "0123456789") != "" {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func truncate(v any) string {
	s := fmt.Sprint(v)
	if len(s) > 300 {
		s = s[:300] + "…"
	}
	return s
}
