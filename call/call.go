package call

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/thteam47/zago/zcall"
)

// Hướng cuộc gọi.
const (
	DirectionOut = "out"
	DirectionIn  = "in"
)

// Call — một cuộc gọi 1-1.
type Call struct {
	m    *Manager
	id   uint32
	dir  string
	peer string // uid dài của đối phương

	ctx    context.Context
	cancel context.CancelFunc

	video bool

	mu          sync.Mutex
	state       string
	peerName    string
	selfShort   uint32
	peerShort   uint32
	session     string
	keys        []string // khoá SRTP ứng viên, khoá đầu dùng cho chiều gửi
	servers     []zcall.Server
	answered    chan zcall.VoipEvent // bên gọi: nhận answer
	accepted    bool
	connectedAt time.Time
	ended       bool
	endOnce     sync.Once

	relay *zcall.Relay
	media *mediaSession
	web   *webLeg
	rec   *recorder
}

// recorder trả bộ ghi âm đang chạy (nil = không ghi).
func (c *Call) recorder() *recorder {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rec
}

func newCall(m *Manager, id uint32, dir, peer string) *Call {
	ctx, cancel := context.WithCancel(context.Background())
	return &Call{m: m, id: id, dir: dir, peer: peer, ctx: ctx, cancel: cancel, answered: make(chan zcall.VoipEvent, 1)}
}

// ID dạng chuỗi.
func (c *Call) ID() string { return strconv.FormatUint(uint64(c.id), 10) }

// Peer — uid dài của đối phương.
func (c *Call) Peer() string { return c.peer }

// Direction — in | out.
func (c *Call) Direction() string { return c.dir }

// Video — cuộc gọi video (đã biết từ lúc quay số / sự kiện gọi đến).
func (c *Call) Video() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.video
}

// State — trạng thái hiện tại (incoming/dialing/ringing/connecting/connected/ended).
func (c *Call) State() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state
}

// Snapshot trả trạng thái hiện tại dạng Event (dùng khi trình duyệt tải lại trang).
func (c *Call) Snapshot() Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	ev := Event{Kind: c.state, CallID: c.ID(), Direction: c.dir, Peer: c.peer, PeerName: c.peerName, Video: c.video, At: time.Now().UnixMilli()}
	if !c.connectedAt.IsZero() {
		ev.DurationSec = int64(time.Since(c.connectedAt).Seconds())
	}
	return ev
}

func (c *Call) emit(kind string, mod func(*Event)) {
	c.mu.Lock()
	if c.ended && kind != EventEnded {
		c.mu.Unlock()
		return
	}
	c.state = kind
	ev := Event{Kind: kind, CallID: c.ID(), Direction: c.dir, Peer: c.peer, PeerName: c.peerName, Video: c.video, At: time.Now().UnixMilli()}
	c.mu.Unlock()
	if mod != nil {
		mod(&ev)
	}
	c.m.onEvent(ev)
}

func (c *Call) call(path string, payload map[string]any) (map[string]any, error) {
	resp, err := c.m.sig.VoiceCall(path, payload)
	if err != nil {
		c.m.logf("call %d %s lỗi: %v", c.id, path, err)
	}
	return resp, err
}

// ---------------------------------------------------------------- gọi đi

func (c *Call) runDial() {
	c.emit("dialing", nil)
	imei := c.m.sig.IMEI()
	resp, err := c.call(zcall.PathRequestCall, zcall.RequestCallPayload(c.peer, c.id, typeRequest(c.video), imei))
	if err != nil {
		c.finish(ReasonFailed, err, false)
		return
	}
	info := zcall.ParseRequestCall(resp)
	selfShort, peerShort := shortOf(info.FromID), shortOf(info.ToID)
	if info.Session == "" || selfShort == 0 || peerShort == 0 {
		c.finish(ReasonFailed, fmt.Errorf("phản hồi requestcall thiếu session/uid (session=%d from=%q to=%q)", len(info.Session), info.FromID, info.ToID), false)
		return
	}
	c.m.selfShort.Store(selfShort)
	servers := info.Servers
	if len(servers) == 0 && info.RTP != "" {
		servers = []zcall.Server{{RTP: info.RTP, RTCP: info.RTP}}
	}
	c.mu.Lock()
	c.selfShort, c.peerShort, c.session, c.servers = selfShort, peerShort, info.Session, servers
	c.keys = uniqKeys(info.SrtpKey, info.Session)
	c.mu.Unlock()

	relay, rep, chosen, err := c.handshake(servers, info.Session, selfShort, peerShort, zcall.InitCaller, 3*time.Second)
	if err != nil {
		c.finish(ReasonFailed, err, true)
		return
	}
	c.relay = relay
	ext := zcall.ExtendData(servers, nil, c.video)
	if _, err := c.call(zcall.PathRequest, zcall.RequestPayload(c.peer, c.id, chosen.RTP, orStr(chosen.RTCP, chosen.RTP), zcall.AudioCodec, info.Session, ext, imei)); err != nil {
		c.finish(ReasonFailed, err, true)
		return
	}
	relaySSRC := rep.SSRC
	if relaySSRC == 0 {
		relaySSRC = selfShort
	}

	timer := time.NewTimer(c.m.opt.RingTimeout)
	defer timer.Stop()
	select {
	case <-c.ctx.Done():
		return
	case <-timer.C:
		c.finish(ReasonNoAnswer, nil, true)
		return
	case ev := <-c.answered:
		status := ev.Int(-1, "status")
		if status == -1 {
			status = ev.Int(0, "callStatus")
		}
		switch status {
		case zcall.AnswerAccept:
		case zcall.AnswerReject:
			c.finish(ReasonRejected, nil, false)
			return
		default:
			c.finish(ReasonBusy, nil, false)
			return
		}
		c.emit(EventConnecting, nil)
		_, _ = c.call(zcall.PathAnswerAck, zcall.AnswerAckPayload(c.peer, c.id, imei))
		// Khoá bên kia công bố trong answer (nếu có) được ưu tiên cho chiều nhận.
		if k := ev.Str("srtpKey", "mediaKey"); len(k) >= zcall.SessionKeyLen {
			c.mu.Lock()
			c.keys = uniqKeys(append([]string{k}, c.keys...)...)
			c.mu.Unlock()
		}
		// Bên nghe có thể chọn relay khác → bắt tay lại tới relay đó.
		if r := ev.Str("rtpSerIp", "rtpAddress", "rtpIP"); r != "" && !sameAddr(r, chosen.RTP) {
			if relay2, rep2, _, err := c.handshake([]zcall.Server{{RTP: r, RTCP: r}}, info.Session, selfShort, peerShort, zcall.InitCaller, 3*time.Second); err == nil {
				_ = c.relay.Close()
				c.relay, relaySSRC = relay2, orU32(rep2.SSRC, selfShort)
			}
		}
		c.startMedia(relaySSRC)
	}
}

// ---------------------------------------------------------------- gọi đến

func (c *Call) onIncoming(ev zcall.VoipEvent) {
	c.absorbIncoming(ev)
	c.emit(EventIncoming, nil)
	go func() {
		_, _ = c.call(zcall.PathRingRing, zcall.RingRingPayload(c.peer, c.id, c.m.sig.IMEI()))
	}()
	go func() {
		t := time.NewTimer(c.m.opt.RingTimeout)
		defer t.Stop()
		select {
		case <-c.ctx.Done():
		case <-t.C:
			c.mu.Lock()
			acc := c.accepted
			c.mu.Unlock()
			if !acc {
				c.finish(ReasonNoAnswer, nil, false)
			}
		}
	}()
}

// absorbIncoming gom thông tin từ request/ring_ring (có thể đến nhiều gói, gói sau bổ sung).
func (c *Call) absorbIncoming(ev zcall.VoipEvent) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if s := shortOf(ev.UIDFrom); s != 0 {
		c.peerShort = s
	} else if s := shortOf(ev.Str("callerId", "fromId")); s != 0 && c.peerShort == 0 {
		c.peerShort = s
	}
	if s := shortOf(ev.Str("uidTo", "receiverId", "calleeId", "toId")); s != 0 {
		c.selfShort = s
	}
	if v := ev.Str("callType", "videoCallType"); v != "" && v != "0" {
		c.video = true
	}
	if n := ev.Str("Dname", "dName", "callerName", "displayName"); n != "" {
		c.peerName = n
	}
	if s := ev.Str("session", "sessId"); len(s) > len(c.session) {
		c.session = s
	}
	if k := ev.Str("srtpKey", "mediaKey"); len(k) >= zcall.SessionKeyLen {
		c.keys = uniqKeys(append([]string{k}, c.keys...)...)
	}
	for _, r := range collectRelays(ev) {
		if !hasServer(c.servers, r) {
			c.servers = append(c.servers, zcall.Server{RTP: r, RTCP: r})
		}
	}
}

// Accept nghe cuộc gọi đến (nên Attach trình duyệt trước để có âm thanh ngay).
func (c *Call) Accept() error {
	if c.dir != DirectionIn {
		return errors.New("zalocall: chỉ nghe được cuộc gọi đến")
	}
	c.mu.Lock()
	if c.accepted || c.ended {
		c.mu.Unlock()
		return errors.New("zalocall: cuộc gọi đã được xử lý")
	}
	c.accepted = true
	session, servers, peerShort := c.session, append([]zcall.Server(nil), c.servers...), c.peerShort
	selfShort := c.selfShort
	c.mu.Unlock()
	if selfShort == 0 {
		selfShort = c.m.ownShort()
		c.mu.Lock()
		c.selfShort = selfShort
		c.mu.Unlock()
	}
	if session == "" || len(servers) == 0 || selfShort == 0 || peerShort == 0 {
		err := fmt.Errorf("thiếu dữ liệu cuộc gọi đến (session=%d relay=%d self=%d peer=%d)", len(session), len(servers), selfShort, peerShort)
		c.finish(ReasonFailed, err, false)
		return err
	}
	c.emit(EventConnecting, nil)
	go func() {
		relay, _, chosen, err := c.handshake(servers, session, selfShort, peerShort, zcall.InitCallee, 3*time.Second)
		if err != nil {
			c.finish(ReasonFailed, err, true)
			return
		}
		c.relay = relay
		c.mu.Lock()
		c.keys = uniqKeys(append(c.keys, session)...)
		c.mu.Unlock()
		ext := zcall.ExtendData([]zcall.Server{chosen}, nil, c.Video())
		if _, err := c.call(zcall.PathAnswer, zcall.AnswerPayload(c.peer, peerShort, c.id, zcall.AnswerAccept, zcall.AudioCodec, chosen.RTP, orStr(chosen.RTCP, chosen.RTP), session, ext)); err != nil {
			c.finish(ReasonFailed, err, true)
			return
		}
		c.startMedia(selfShort)
	}()
	return nil
}

// Reject từ chối cuộc gọi đến.
func (c *Call) Reject() error {
	if c.dir != DirectionIn {
		return c.Hangup()
	}
	c.mu.Lock()
	peerShort, session := c.peerShort, c.session
	c.mu.Unlock()
	_, _ = c.call(zcall.PathAnswer, zcall.AnswerPayload(c.peer, peerShort, c.id, zcall.AnswerReject, zcall.AudioCodec, "", "", session, ""))
	c.finish(ReasonDeclined, nil, false)
	return nil
}

// Hangup cúp máy (hoặc huỷ khi bên kia chưa nghe).
func (c *Call) Hangup() error {
	c.finish(ReasonHangup, nil, true)
	return nil
}

// ---------------------------------------------------------------- sự kiện của cuộc gọi đang có

func (c *Call) onVoip(ev zcall.VoipEvent) {
	switch ev.Act {
	case zcall.ActRingRing:
		if c.dir == DirectionOut {
			c.emit(EventRinging, nil)
		} else {
			c.absorbIncoming(ev)
		}
	case zcall.ActRequest:
		if c.dir == DirectionIn {
			c.absorbIncoming(ev)
		}
	case zcall.ActAnswer:
		if c.dir == DirectionOut {
			select {
			case c.answered <- ev:
			default:
			}
			return
		}
		c.mu.Lock()
		acc := c.accepted
		c.mu.Unlock()
		if !acc { // nick đã nghe máy trên thiết bị khác
			c.finish(ReasonAnsweredElsewhere, nil, false)
		}
	case zcall.ActCancel:
		c.finish(ReasonCancelled, nil, false)
	case zcall.ActEndCall:
		c.finish(ReasonRemoteHangup, nil, false)
	}
}

// ---------------------------------------------------------------- kết thúc

// finish kết thúc một lần. notify=true: báo Zalo (endcall/cancel + gói UDP) vì mình chủ động.
func (c *Call) finish(reason string, err error, notify bool) {
	c.endOnce.Do(func() {
		c.mu.Lock()
		c.ended = true
		connected := !c.connectedAt.IsZero()
		dur := int64(0)
		if connected {
			dur = int64(time.Since(c.connectedAt).Seconds())
		}
		peerShort, session := c.peerShort, c.session
		media, web, relay, rec := c.media, c.web, c.relay, c.rec
		connectedAt, peerName := c.connectedAt, c.peerName
		accepted := c.accepted
		c.mu.Unlock()

		imei := c.m.sig.IMEI()
		if notify {
			if media != nil {
				media.sendEnd()
			}
			switch {
			case connected:
				_, _ = c.call(zcall.PathEndCall, zcall.EndCallPayload(c.peer, c.id, imei))
			case c.dir == DirectionOut:
				_, _ = c.call(zcall.PathCancel, zcall.CancelPayload(c.peer, c.id, 1, imei))
				_, _ = c.call(zcall.PathEndCall, zcall.EndCallPayload(c.peer, c.id, imei))
			case accepted:
				_, _ = c.call(zcall.PathEndCall, zcall.EndCallPayload(c.peer, c.id, imei))
			}
		}
		// logendcall là thứ khiến Zalo dựng bong bóng "Cuộc gọi … · X phút" trong
		// hội thoại (cả hai phía). partner_id phải là uid DÀI của đối phương —
		// gửi uid ngắn thì Zalo vẫn trả OK nhưng không có bong bóng nào.
		// Cuộc gọi đến mà mình chưa nhấc (bên gọi huỷ / nghe ở máy khác) thì
		// bên gọi tự ghi, mình không ghi trùng.
		logStatus := 0
		switch {
		case reason == ReasonDeclined:
			logStatus = zcall.LogStatusDeclined
		case c.dir == DirectionOut && session != "", connected, accepted:
			logStatus = zcall.LogStatusTalked
		}
		if logStatus != 0 {
			partner := c.peer
			if partner == "" && peerShort != 0 {
				partner = strconv.FormatUint(uint64(peerShort), 10)
			}
			if resp, err := c.call(zcall.PathLogEndCall, zcall.LogEndCallPayload(c.id, partner, logStatus, dur, c.dir == DirectionOut, imei)); err == nil {
				c.m.logf("call %d logendcall status=%d %ds -> %v", c.id, logStatus, dur, resp)
			}
		}
		c.cancel()
		if media != nil {
			media.stop()
		}
		if relay != nil {
			_ = relay.Close()
		}
		if web != nil {
			web.close()
		}
		c.m.remove(c)
		if rec != nil {
			go c.finishRecording(rec, connectedAt, peerName)
		}
		c.emit(EventEnded, func(ev *Event) {
			ev.Reason, ev.DurationSec = reason, dur
			if err != nil {
				ev.Error = err.Error()
			}
		})
		c.m.logf("call %d kết thúc: %s (%ds) %v", c.id, reason, dur, err)
	})
}

// ---------------------------------------------------------------- relay

// handshake thử các biến thể init (mode 2/1) với mọi relay; trả relay đã bắt tay + server được chọn.
func (c *Call) handshake(servers []zcall.Server, session string, self, peer uint32, byte18 byte, timeout time.Duration) (*zcall.Relay, zcall.RelayReply, zcall.Server, error) {
	var addrs []*net.UDPAddr
	var valid []zcall.Server
	for _, s := range servers {
		a, err := zcall.ParseAddr(s.RTP)
		if err != nil {
			continue
		}
		addrs = append(addrs, a)
		valid = append(valid, s)
	}
	if len(addrs) == 0 {
		return nil, zcall.RelayReply{}, zcall.Server{}, errors.New("không có địa chỉ relay hợp lệ")
	}
	relay, err := zcall.ListenRelay()
	if err != nil {
		return nil, zcall.RelayReply{}, zcall.Server{}, err
	}
	inits := [][]byte{
		zcall.BuildInit(self, c.id, peer, session, zcall.ModeVideo, byte18),
		zcall.BuildInit(self, c.id, peer, session, zcall.ModeAudio, byte18),
	}
	rep, err := relay.Handshake(c.ctx, addrs, inits, timeout)
	if err != nil {
		_ = relay.Close()
		return nil, rep, zcall.Server{}, err
	}
	chosen := valid[0]
	if srv := relay.Server(); srv != nil {
		for i, a := range addrs {
			if a.IP.Equal(srv.IP) && a.Port == srv.Port {
				chosen = valid[i]
			}
		}
	}
	c.m.logf("call %d bắt tay relay %s ssrc=%d", c.id, chosen.RTP, rep.SSRC)
	return relay, rep, chosen, nil
}

// ---------------------------------------------------------------- tiện ích

func typeRequest(video bool) int {
	if video {
		return zcall.TypeVideo
	}
	return zcall.TypeVoice
}

func uniqKeys(keys ...string) []string {
	out := make([]string, 0, len(keys))
	seen := map[string]bool{}
	for _, k := range keys {
		if len(k) < zcall.SessionKeyLen {
			continue
		}
		p := k[:zcall.SessionKeyLen]
		if seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, k)
	}
	return out
}

// collectRelays lấy địa chỉ relay trong sự kiện: extendData.serverAddr[].rtp / serverResult + rtpSerIp.
func collectRelays(ev zcall.VoipEvent) []string {
	var out []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		for _, x := range out {
			if sameAddr(x, s) {
				return
			}
		}
		out = append(out, s)
	}
	for _, root := range []map[string]any{ev.Params, ev.Data} {
		walkRelays(root, add, 0)
	}
	add(ev.Str("rtpSerIp", "rtpAddress", "rtpIP"))
	return out
}

func walkRelays(v any, add func(string), depth int) {
	if depth > 6 {
		return
	}
	switch t := v.(type) {
	case map[string]any:
		for _, key := range []string{"serverAddr", "serverResult", "servers"} {
			if arr, ok := t[key].([]any); ok {
				for _, it := range arr {
					if m, ok := it.(map[string]any); ok {
						for _, k := range []string{"rtp", "rtpaddr"} {
							if s, ok := m[k].(string); ok {
								add(s)
							}
						}
					}
				}
			}
		}
		for _, x := range t {
			walkRelays(x, add, depth+1)
		}
	case []any:
		for _, x := range t {
			walkRelays(x, add, depth+1)
		}
	case string:
		s := strings.TrimSpace(t)
		if strings.HasPrefix(s, "{") || strings.HasPrefix(s, "[") {
			walkRelays(decodeJSONAny(s), add, depth+1)
		}
	}
}

func hasServer(list []zcall.Server, addr string) bool {
	for _, s := range list {
		if sameAddr(s.RTP, addr) {
			return true
		}
	}
	return false
}

func sameAddr(a, b string) bool {
	norm := func(s string) string { return strings.TrimSpace(strings.ReplaceAll(s, "|", ":")) }
	return norm(a) == norm(b)
}

func orStr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func orU32(a, b uint32) uint32 {
	if a != 0 {
		return a
	}
	return b
}

// finishRecording đóng tệp ghi âm và giao cho ứng dụng (chạy trên goroutine riêng).
func (c *Call) finishRecording(rec *recorder, connectedAt time.Time, peerName string) {
	ro := c.m.opt.Recording
	rec.mu.Lock()
	remote, local, odd := rec.streams[recRemote].packets, rec.streams[recLocal].packets, rec.odd
	rec.mu.Unlock()
	dur, size, err := rec.close()
	if err != nil {
		c.m.logf("call %d bỏ bản ghi âm: %v", c.id, err)
		return
	}
	c.m.logf("call %d ghi âm xong: %s, %d byte (gói khách %d, mình %d, bỏ %d)", c.id, dur.Round(time.Second), size, remote, local, odd)
	if ro == nil || ro.OnDone == nil {
		_ = os.Remove(rec.f.Name())
		return
	}
	ro.OnDone(Recording{
		CallID: c.ID(), Direction: c.dir, Video: c.Video(), Peer: c.peer, PeerName: peerName,
		StartedAt: connectedAt, EndedAt: time.Now(), Duration: dur, Path: rec.f.Name(), Bytes: size,
		RemotePackets: remote, LocalPackets: local,
	})
}
