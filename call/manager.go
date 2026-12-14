// Package call — bộ máy gọi thoại Zalo 1-1 nối với trình duyệt qua WebRTC.
//
// Một Manager ứng với một nick Zalo đã đăng nhập. Phía ứng dụng:
//   - đẩy sự kiện socket `voip` của nick vào Manager.HandleVoip;
//   - nhận Event (có cuộc gọi đến, đổ chuông, đã kết nối, kết thúc) để báo cho người dùng;
//   - nối trình duyệt bằng Call.Attach(offer SDP) → answer SDP.
//
// Âm thanh Opus đi thẳng hai chiều (không giải mã/mã hoá lại): Zalo dùng Opus 16 kHz trong RTP 16 kHz,
// WebRTC dùng nhãn opus/48000 — chỉ đổi nhịp timestamp. Không phụ thuộc dự án cụ thể nào.
package call

import (
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/webrtc/v4"
	"github.com/thteam47/zago/zcall"
)

// Signaller — phần phiên Zalo bộ máy cần: gọi lệnh báo hiệu đã mã hoá. *zago.ZaloAPI đáp ứng sẵn.
type Signaller interface {
	VoiceCall(path string, payload map[string]any) (map[string]any, error)
	IMEI() string
}

// Options cấu hình Manager.
type Options struct {
	API         *webrtc.API          // tạo bằng NewWebRTCAPI; dùng chung cho mọi nick
	Logf        func(string, ...any) // nil = im lặng
	RingTimeout time.Duration        // mặc định 60 s
	// SelfShort trả uid ngắn của nick (userId trong profile) khi sự kiện cuộc gọi đến không mang theo.
	SelfShort func() uint32
	// SelfLong trả uid dài của nick — gọi nhóm loại chính mình khỏi danh sách mời.
	SelfLong func() string
	// Recording: bật ghi âm cuộc gọi 1-1 (nil = không ghi). Xem record.go.
	Recording *RecordingOptions
}

// Loại sự kiện gửi cho ứng dụng.
const (
	EventIncoming   = "incoming"   // có người gọi tới, đang đổ chuông
	EventRinging    = "ringing"    // máy bên kia đang đổ chuông (mình gọi đi)
	EventConnecting = "connecting" // đã nhận lời, đang nối âm thanh
	EventConnected  = "connected"
	EventEnded      = "ended"
	EventDialing    = "dialing"
	// EventGroupRoster: gọi nhóm — danh sách người / ô hình đổi (trạng thái cuộc gọi không đổi).
	EventGroupRoster = "roster"
)

// Lý do kết thúc.
const (
	ReasonHangup            = "hangup"        // mình cúp
	ReasonRemoteHangup      = "remote_hangup" // bên kia cúp
	ReasonRejected          = "rejected"      // bên kia từ chối
	ReasonDeclined          = "declined"      // mình từ chối cuộc gọi đến
	ReasonBusy              = "busy"
	ReasonNoAnswer          = "no_answer"
	ReasonCancelled         = "cancelled"          // bên gọi huỷ trước khi mình nghe
	ReasonAnsweredElsewhere = "answered_elsewhere" // đã nghe trên thiết bị khác (điện thoại)
	ReasonMediaTimeout      = "media_timeout"
	ReasonFailed            = "failed"
)

// Event — trạng thái cuộc gọi báo ra ngoài.
type Event struct {
	Kind        string `json:"kind"`
	CallID      string `json:"callId"`
	Direction   string `json:"direction"` // in | out
	Video       bool   `json:"video,omitempty"`
	Peer        string `json:"peer"` // uid dài của đối phương
	PeerName    string `json:"peerName,omitempty"`
	Reason      string `json:"reason,omitempty"`
	Error       string `json:"error,omitempty"`
	DurationSec int64  `json:"durationSec,omitempty"`
	At          int64  `json:"at"`
	// Group có mặt khi đây là cuộc gọi nhóm (Peer = id hội thoại nhóm, PeerName = tên nhóm).
	Group *GroupView `json:"group,omitempty"`
}

// Manager — các cuộc gọi của một nick.
type Manager struct {
	sig     Signaller
	opt     Options
	onEvent func(Event)

	mu        sync.Mutex
	calls     map[uint32]*Call
	groups    map[uint32]*GroupCall
	selfShort atomic.Uint32
}

// NewManager tạo bộ máy cho một nick. onEvent được gọi tuần tự theo từng cuộc gọi, không được chặn lâu.
func NewManager(sig Signaller, opt Options, onEvent func(Event)) *Manager {
	if opt.RingTimeout <= 0 {
		opt.RingTimeout = 60 * time.Second
	}
	if onEvent == nil {
		onEvent = func(Event) {}
	}
	return &Manager{sig: sig, opt: opt, onEvent: onEvent, calls: map[uint32]*Call{}, groups: map[uint32]*GroupCall{}}
}

func (m *Manager) logf(format string, args ...any) {
	if m.opt.Logf != nil {
		m.opt.Logf("[zalocall] "+format, args...)
	}
}

// Get trả cuộc gọi đang hoạt động theo id.
func (m *Manager) Get(callID string) *Call {
	id, err := strconv.ParseUint(callID, 10, 32)
	if err != nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls[uint32(id)]
}

// Active liệt kê các cuộc gọi chưa kết thúc.
func (m *Manager) Active() []*Call {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*Call, 0, len(m.calls))
	for _, c := range m.calls {
		out = append(out, c)
	}
	return out
}

// Close cúp mọi cuộc gọi (vd. khi nick đăng xuất).
func (m *Manager) Close() {
	for _, s := range m.Sessions() {
		_ = s.Hangup()
	}
}

// Session trả cuộc gọi (1-1 hoặc nhóm) đang hoạt động theo id; nil nếu không có.
func (m *Manager) Session(callID string) Session {
	id, err := strconv.ParseUint(callID, 10, 32)
	if err != nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if c := m.calls[uint32(id)]; c != nil {
		return c
	}
	if g := m.groups[uint32(id)]; g != nil {
		return g
	}
	return nil
}

// Sessions liệt kê mọi cuộc gọi chưa kết thúc (1-1 và nhóm).
func (m *Manager) Sessions() []Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Session, 0, len(m.calls)+len(m.groups))
	for _, c := range m.calls {
		out = append(out, c)
	}
	for _, g := range m.groups {
		out = append(out, g)
	}
	return out
}

func (m *Manager) busy() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.calls)+len(m.groups) > 0
}

func (m *Manager) addGroup(g *GroupCall) {
	m.mu.Lock()
	m.groups[g.id] = g
	m.mu.Unlock()
}

func (m *Manager) removeGroup(g *GroupCall) {
	m.mu.Lock()
	if m.groups[g.id] == g {
		delete(m.groups, g.id)
	}
	m.mu.Unlock()
}

func (m *Manager) selfLong() string {
	if m.opt.SelfLong != nil {
		return m.opt.SelfLong()
	}
	return ""
}

func (m *Manager) add(c *Call) {
	m.mu.Lock()
	m.calls[c.id] = c
	m.mu.Unlock()
}

func (m *Manager) remove(c *Call) {
	m.mu.Lock()
	if m.calls[c.id] == c {
		delete(m.calls, c.id)
	}
	m.mu.Unlock()
}

// ErrBusy — nick đang có cuộc gọi khác.
var ErrBusy = errors.New("zalocall: nick đang trong một cuộc gọi khác")

// Dial gọi đi tới uid dài peer (video=true: gọi video). Trả ngay Call ở trạng thái đang quay số;
// tiến trình báo qua Event.
func (m *Manager) Dial(peer string, video bool) (*Call, error) {
	if peer == "" {
		return nil, fmt.Errorf("zalocall: thiếu người nhận")
	}
	if m.busy() {
		return nil, ErrBusy
	}
	c := newCall(m, zcall.NewCallID(), DirectionOut, peer)
	c.video = video
	m.add(c)
	go c.runDial()
	return c, nil
}

// HandleVoip nhận một sự kiện socket `voip` của nick.
func (m *Manager) HandleVoip(ev zcall.VoipEvent) {
	if zcall.IsGroupAct(ev.Act) {
		m.handleGroup(ev)
		return
	}
	id64, err := strconv.ParseUint(ev.CallID, 10, 32)
	if err != nil || id64 == 0 {
		return
	}
	id := uint32(id64)
	if s := shortOf(ev.Str("uidTo", "receiverId", "calleeId", "toId")); s != 0 && ev.Act == zcall.ActRequest {
		m.selfShort.Store(s)
	}
	m.mu.Lock()
	c := m.calls[id]
	m.mu.Unlock()
	if c != nil {
		c.onVoip(ev)
		return
	}
	if ev.Act != zcall.ActRequest && ev.Act != zcall.ActRingRing {
		return
	}
	if m.busy() {
		m.logf("bỏ qua cuộc gọi đến %d: đang bận", id)
		return
	}
	peer := ev.UIDN
	if peer == "" {
		peer = ev.UIDFrom
	}
	c = newCall(m, id, DirectionIn, peer)
	m.add(c)
	c.onIncoming(ev)
}

func (m *Manager) ownShort() uint32 {
	if v := m.selfShort.Load(); v != 0 {
		return v
	}
	if m.opt.SelfShort != nil {
		if v := m.opt.SelfShort(); v != 0 {
			m.selfShort.Store(v)
			return v
		}
	}
	return 0
}

func shortOf(s string) uint32 {
	n, err := strconv.ParseUint(s, 10, 64)
	if err != nil || n == 0 || n > 0xffffffff {
		return 0
	}
	return uint32(n)
}
