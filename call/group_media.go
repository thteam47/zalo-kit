package call

// Media gọi nhóm qua SFU "Zavi" — xem za-go zcall/group_media.go cho bố cục gói.
// Mỗi người một luồng RTP (SSRC = uid ngắn), không trộn; trình duyệt tự trộn các track âm thanh.

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/thteam47/zago/zcall"
)

// Opus im lặng (CELT 20 ms) — gửi đều khi mic không có dữ liệu, SFU coi người im lặng vẫn còn trong phòng.
var opusSilence = []byte{0xf8, 0xff, 0xfe}

type groupRx struct {
	roc     zcall.ROCTracker
	vroc    zcall.ROCTracker
	mode    int // 0 chưa rõ, 1 rõ, 2 noseq khoá chính, 3 noseq khoá dự phòng
	votes   [4]int
	tried   int
	lastTS  uint32
	hasTS   bool
	vasm    *zcall.VideoAssembler
	vLastTS uint32
	vHasTS  bool
	skipped uint64 // số gói PT 100 (thống kê) đã gặp — chung dãy seq với video
	pliAt   time.Time
}

type groupMedia struct {
	g        *GroupCall
	relay    *zcall.Relay
	self     uint32
	host     bool
	video    bool
	session  string
	server   zcall.GroupServer
	rtcpAddr *net.UDPAddr

	tx    *zcall.SRTP
	rxAlt *zcall.SRTP // khoá dự phòng session[:30] khi srtpKey khác session

	sendMu  sync.Mutex
	apkt    *zcall.GroupAudioPacketizer
	fwdSeq  uint32
	micAt   atomic.Int64
	isReady atomic.Bool

	rxMu  sync.Mutex
	rx    map[uint32]*groupRx
	rxSec atomic.Uint32

	readyCh  chan struct{}
	ctx      context.Context
	cancel   context.CancelFunc
	stopOnce sync.Once
}

func startGroupMedia(g *GroupCall, set zcall.GroupSetting) (*groupMedia, error) {
	key := set.MediaKey()
	tx, err := zcall.NewSRTP([]byte(key))
	if err != nil {
		return nil, err
	}
	g.mu.Lock()
	self, host, video := g.self, g.host, g.video
	g.mu.Unlock()
	if self == 0 {
		return nil, errors.New("zalocall: chưa biết uid ngắn của nick")
	}
	relay, err := zcall.ListenRelay()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(g.ctx)
	ms := &groupMedia{g: g, relay: relay, self: self, host: host == self, video: video, session: set.Session,
		tx: tx, rx: map[uint32]*groupRx{}, readyCh: make(chan struct{}), ctx: ctx, cancel: cancel}
	if len(set.Session) >= zcall.SessionKeyLen && set.Session[:zcall.SessionKeyLen] != key {
		ms.rxAlt, _ = zcall.NewSRTP([]byte(set.Session[:zcall.SessionKeyLen]))
	}
	var seq [2]byte
	_, _ = rand.Read(seq[:])
	ms.apkt = zcall.NewGroupAudioPacketizer(self, binary.LittleEndian.Uint16(seq[:]), uint32(time.Now().UnixNano()))
	go ms.run(set.Servers, set.CallID)
	return ms, nil
}

func (ms *groupMedia) ready() bool { return ms.isReady.Load() }

// waitReady chờ bắt tay xong; trả relay đã chọn (chuỗi gốc để khai trong 12434).
func (ms *groupMedia) waitReady(d time.Duration) (zcall.GroupServer, bool) {
	select {
	case <-ms.readyCh:
		return ms.server, true
	case <-time.After(d):
		return zcall.GroupServer{}, false
	case <-ms.ctx.Done():
		return zcall.GroupServer{}, false
	}
}

func (ms *groupMedia) run(servers []zcall.GroupServer, callID uint32) {
	var addrs []*net.UDPAddr
	var srvs []zcall.GroupServer
	for _, s := range servers {
		if a, err := zcall.ParseAddr(s.RTP); err == nil {
			addrs, srvs = append(addrs, a), append(srvs, s)
		}
	}
	if len(addrs) == 0 {
		ms.g.finish(ReasonFailed, errors.New("relay gọi nhóm không hợp lệ"), true)
		return
	}
	id := ms.g.id
	primary := zcall.BuildGroupInit(ms.self, ms.session, ms.host, ms.video)
	mode, byte18 := byte(zcall.ModeAudio), byte(zcall.InitCaller)
	if ms.video || !ms.host {
		mode = zcall.ModeVideo
	}
	if !ms.host {
		byte18 = zcall.InitCallee
	}
	extra := [][]byte{primary, zcall.BuildGroupInitVariant(ms.self, ms.session, ms.video),
		zcall.BuildInit(ms.self, id, ms.g.host, ms.session, mode, byte18)}
	rounds := []struct {
		to    []*net.UDPAddr
		inits [][]byte
		wait  time.Duration
	}{
		{addrs[:1], [][]byte{primary}, 1800 * time.Millisecond},
		{addrs[:1], extra, 2200 * time.Millisecond},
		{addrs, extra, 3 * time.Second},
	}
	var rep zcall.RelayReply
	var err error
	for i, r := range rounds {
		rep, err = ms.relay.Handshake(ms.ctx, r.to, r.inits, r.wait)
		if err == nil {
			break
		}
		ms.g.m.logf("group %d bắt tay lượt %d chưa được: %v", id, i+1, err)
	}
	if err != nil {
		ms.g.finish(ReasonFailed, err, true)
		return
	}
	chosen := ms.relay.Server()
	for i, a := range addrs {
		if a.String() == chosen.String() {
			ms.server = srvs[i]
		}
	}
	if ms.server.RTP == "" {
		ms.server = srvs[0]
	}
	if a, err := zcall.ParseAddr(ms.server.RTCP); err == nil && ms.server.RTCP != "" {
		ms.rtcpAddr = a
	} else {
		ms.rtcpAddr = chosen
	}
	ms.g.m.logf("group %d bắt tay relay %s sid=%x host=%v", id, chosen, rep.StreamID, ms.host)
	ms.isReady.Store(true)
	close(ms.readyCh)

	sid := ms.relay.StreamID()
	_ = ms.relay.SendRaw(zcall.BuildGroupPing(ms.self, sid, ms.session, ms.host, ms.video))
	ms.sendQualityAndSubscribe()
	ms.forward(zcall.CmdForwardSync, zcall.SubRefClock, nil)
	ms.forward(zcall.CmdForwardSync, zcall.SubMultiSync, nil)
	go ms.readLoop(callID)
	go ms.silenceLoop()
	ms.maintain()
}

// forward gửi một ReqForward (2 bản như client thật).
func (ms *groupMedia) forward(cmd, sub byte, payload []byte) {
	ms.sendMu.Lock()
	ms.fwdSeq++
	seq := ms.fwdSeq
	ms.sendMu.Unlock()
	pkt := zcall.BuildReqForwardCmd(ms.self, ms.relay.StreamID(), seq, cmd, sub, payload)
	_ = ms.relay.SendRaw(pkt)
	_ = ms.relay.SendRaw(pkt)
}

func (ms *groupMedia) sendQualityAndSubscribe() {
	var layers []zcall.GroupLayer // chỉ công bố lớp mình thật sự gửi — chưa gửi hình thì không công bố lớp nào
	ms.forward(zcall.CmdForward, zcall.SubQuality, zcall.GroupQualityPayload(layers))
	ms.g.mu.Lock()
	others := ms.g.activeOthersLocked()
	ms.g.mu.Unlock()
	mask := byte(zcall.SubscribeCalleePeer)
	includeSelf := true
	if ms.host {
		mask, includeSelf = zcall.SubscribeHostPeer, false
	}
	ms.forward(zcall.CmdForward, zcall.SubSubscribe, zcall.GroupSubscribersPayload(ms.self, others, includeSelf, mask))
}

// rosterChanged gửi lại 0x0d ngay khi danh sách người trong phòng đổi.
func (ms *groupMedia) rosterChanged() {
	if ms.ready() {
		ms.sendQualityAndSubscribe()
	}
}

func (ms *groupMedia) maintain() {
	t := time.NewTicker(100 * time.Millisecond)
	defer t.Stop()
	start := time.Now()
	for tick := 1; ; tick++ {
		select {
		case <-ms.ctx.Done():
			return
		case <-t.C:
		}
		sid := ms.relay.StreamID()
		if tick == 2 {
			ms.sendMu.Lock()
			ms.fwdSeq++
			seq := ms.fwdSeq
			ms.sendMu.Unlock()
			pkt := zcall.BuildCameraState(ms.self, sid, seq, false, 9)
			_ = ms.relay.SendRaw(pkt)
			_ = ms.relay.SendRaw(pkt)
		}
		if tick%10 == 0 {
			ms.sendMu.Lock()
			ms.fwdSeq++
			seq := ms.fwdSeq
			ms.sendMu.Unlock()
			st := zcall.BuildAudioStatus(ms.self, sid, seq, ms.rxSec.Swap(0))
			_ = ms.relay.SendRaw(st)
			_ = ms.relay.SendRaw(st)
			ms.sendQualityAndSubscribe()
		}
		if tick%20 == 0 {
			ka := zcall.BuildKeepalive(uint32(time.Since(start).Milliseconds()))
			for i := 0; i < 3; i++ {
				_ = ms.relay.SendRaw(ka)
			}
		}
		if tick%60 == 0 {
			_ = ms.relay.SendRaw(zcall.BuildGroupPing(ms.self, sid, ms.session, ms.host, ms.video))
		}
	}
}

// silenceLoop: mic không có dữ liệu quá 45 ms (tắt mic / trình duyệt chưa nối) → gửi khung Opus im lặng.
func (ms *groupMedia) silenceLoop() {
	t := time.NewTicker(20 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ms.ctx.Done():
			return
		case <-t.C:
		}
		if time.Now().UnixMilli()-ms.micAt.Load() > 45 {
			ms.writeAudio(opusSilence, zcall.AudioFrameTS)
		}
	}
}

// sendAudio nhận Opus từ micro trình duyệt.
func (ms *groupMedia) sendAudio(opus []byte, samples uint32) {
	ms.g.mu.Lock()
	muted := ms.g.muted
	ms.g.mu.Unlock()
	if muted {
		return // silenceLoop lo gửi khung im lặng
	}
	ms.micAt.Store(time.Now().UnixMilli())
	ms.writeAudio(opus, samples)
}

func (ms *groupMedia) writeAudio(opus []byte, samples uint32) {
	if !ms.ready() {
		return
	}
	ms.sendMu.Lock()
	pkt, roc := ms.apkt.Next(opus, samples)
	ms.sendMu.Unlock()
	enc, err := ms.tx.ProtectNoSeq(pkt, roc)
	if err != nil {
		return
	}
	_ = ms.relay.SendMedia(zcall.StreamAudio, enc)
}

func (ms *groupMedia) readLoop(callID uint32) {
	buf := make([]byte, 4096)
	for {
		select {
		case <-ms.ctx.Done():
			return
		default:
		}
		n, from, err := ms.relay.Read(buf, time.Now().Add(time.Second))
		if err != nil {
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return
		}
		p := buf[:n]
		switch {
		case p[0] == 0x02:
			if cid, ok := zcall.ServerEndCall(p); ok && cid != 0 && cid == ms.g.id && sameUDP(from, ms.relay.Server()) {
				ms.g.m.logf("group %d relay báo kết thúc phòng", ms.g.id)
				ms.g.finish(ReasonRemoteHangup, nil, false)
				return
			}
			continue
		case p[0] == 0x01 && len(p) > 1 && p[1] == 0x01:
			if cmd, sub, payload, ok := zcall.ParseReqForward(p); ok && cmd == zcall.CmdForward && sub == zcall.SubPing {
				ms.forward(zcall.CmdForward, zcall.SubPong, append([]byte(nil), payload...))
			}
			continue
		}
		typ, pkt, ok := zcall.UnwrapGroupMedia(p)
		if !ok || len(pkt) < 12 {
			continue
		}
		switch typ {
		case zcall.StreamAudio, zcall.StreamGroupAudioIn:
			ms.onAudio(pkt)
		case zcall.StreamVideo, zcall.StreamGroupVideoIn:
			ms.onVideo(pkt)
		case zcall.StreamAudioRTCP, zcall.StreamVideoRTCP:
			if isKeyframeRequest(pkt) {
				// chưa gửi hình — không có gì để đáp
			}
		}
	}
}

func (ms *groupMedia) rxState(ssrc uint32) *groupRx {
	st := ms.rx[ssrc]
	if st == nil {
		st = &groupRx{}
		ms.rx[ssrc] = st
	}
	return st
}

// onAudio: tự nhận chế độ theo từng SSRC — rõ / noseq khoá chính / noseq khoá dự phòng — bằng TOC Opus.
func (ms *groupMedia) onAudio(pkt []byte) {
	ssrc := binary.BigEndian.Uint32(pkt[8:12])
	if ssrc == ms.self {
		return // gói của chính mình dội về
	}
	seq := binary.BigEndian.Uint16(pkt[2:4])
	ms.rxMu.Lock()
	st := ms.rxState(ssrc)
	roc := st.roc.Guess(seq)
	var plain []byte
	if st.mode != 0 {
		plain = ms.decode(st.mode, pkt, roc)
	} else {
		// Ưu tiên kết quả GIẢI MÃ ra TOC hợp lệ hơn là coi là bản rõ (bản mã đôi khi tình cờ trùng TOC hợp lệ).
		for _, mode := range []int{2, 3, 1} {
			out := ms.decode(mode, pkt, roc)
			if out != nil && opusTOCOK(out) {
				st.votes[mode]++
				plain = out
				if st.votes[mode] >= 2 {
					st.mode = mode
					ms.g.m.logf("group %d SSRC %d chốt chế độ âm thanh %d", ms.g.id, ssrc, mode)
				}
				break
			}
		}
		st.tried++
		if st.mode == 0 && st.tried >= 6 {
			best := 2
			for m := 1; m <= 3; m++ {
				if st.votes[m] > st.votes[best] {
					best = m
				}
			}
			st.mode = best
		}
	}
	if plain == nil {
		ms.rxMu.Unlock()
		return
	}
	st.roc.Update(seq, roc)
	info, ok := zcall.ParseRTP(plain)
	if !ok || len(info.Payload) == 0 {
		ms.rxMu.Unlock()
		return
	}
	dur := 20 * time.Millisecond
	if st.hasTS {
		if d := info.Timestamp - st.lastTS; d >= 160 && d <= 1920 {
			dur = time.Duration(d) * time.Second / zcall.AudioClock
		}
	}
	st.lastTS, st.hasTS = info.Timestamp, true
	ms.rxMu.Unlock()
	ms.rxSec.Add(1)
	ms.g.markMediaFrom(ssrc, false)
	if w := ms.g.webLeg(); w != nil {
		w.writeAudio(ssrc, info.Payload, dur)
	}
}

func (ms *groupMedia) decode(mode int, pkt []byte, roc uint32) []byte {
	switch mode {
	case 1:
		return pkt
	case 2:
		out, _ := ms.tx.UnprotectNoSeq(pkt, roc)
		return out
	case 3:
		if ms.rxAlt != nil {
			out, _ := ms.rxAlt.UnprotectNoSeq(pkt, roc)
			return out
		}
	}
	return nil
}

func opusTOCOK(rtp []byte) bool {
	info, ok := zcall.ParseRTP(rtp)
	return ok && len(info.Payload) > 0 && zcall.IsPlausibleOpusTOC(info.Payload[0])
}

func (ms *groupMedia) onVideo(pkt []byte) {
	ssrc := binary.BigEndian.Uint32(pkt[8:12])
	if ssrc == ms.self {
		return
	}
	pt := pkt[1] & 0x7f
	seq := binary.BigEndian.Uint16(pkt[2:4])
	ms.rxMu.Lock()
	st := ms.rxState(ssrc)
	roc := st.vroc.Guess(seq)
	st.vroc.Update(seq, roc)
	if pt == 100 { // thống kê video: chung dãy seq với video → báo bộ ráp bỏ qua lỗ này
		st.skipped++
		ms.rxMu.Unlock()
		return
	}
	plain, _ := ms.tx.UnprotectNoSeq(pkt, roc)
	info, ok := zcall.ParseRTP(plain)
	if !ok || (info.PT != zcall.PTH264 && info.PT != zcall.PTH264Key) {
		ms.rxMu.Unlock()
		return
	}
	if st.vasm == nil {
		st.vasm = zcall.NewVideoAssembler()
	}
	idx := (uint64(roc)<<16 | uint64(seq)) - st.skipped
	info.Seq = uint16(idx)
	frames, lost := st.vasm.Push(info, uint32(idx>>16))
	type out struct {
		data []byte
		dur  time.Duration
	}
	var ready []out
	for _, f := range frames {
		dur := 50 * time.Millisecond
		if st.vHasTS {
			if d := f.Timestamp - st.vLastTS; d > 0 && d < zcall.VideoClock {
				dur = time.Duration(d) * time.Second / zcall.VideoClock
			}
		}
		st.vLastTS, st.vHasTS = f.Timestamp, true
		ready = append(ready, out{f.AnnexB, dur})
	}
	askKey := lost && time.Since(st.pliAt) > 1500*time.Millisecond
	if askKey {
		st.pliAt = time.Now()
	}
	ms.rxMu.Unlock()
	if askKey {
		ms.sendPLI(ssrc)
	}
	if len(ready) == 0 {
		return
	}
	ms.g.markMediaFrom(ssrc, true)
	if w := ms.g.webLeg(); w != nil {
		for _, f := range ready {
			w.writeVideo(ssrc, f.data, f.dur)
		}
	}
}

// sendPLI xin khung chính của một người (RTCP gửi cổng rtcpaddr riêng, bọc 0x0f + streamId, không mã hoá).
func (ms *groupMedia) sendPLI(ssrc uint32) {
	pkt := zcall.WrapMedia(zcall.StreamVideoRTCP, ms.relay.StreamID(), zcall.BuildPLI(ms.self, ssrc))
	_ = ms.relay.SendTo(ms.rtcpAddr, pkt)
}

func (ms *groupMedia) requestKeyframe(ssrc uint32) {
	ms.rxMu.Lock()
	st := ms.rxState(ssrc)
	ok := time.Since(st.pliAt) > 1500*time.Millisecond
	if ok {
		st.pliAt = time.Now()
	}
	ms.rxMu.Unlock()
	if ok {
		ms.sendPLI(ssrc)
	}
}

// stop: RTCP BYE cho SSRC của mình — KHÔNG gửi ZRTC EndCall (cmd 3) kẻo huỷ phòng của người khác.
func (ms *groupMedia) stop() {
	ms.stopOnce.Do(func() {
		if ms.ready() {
			bye := zcall.BuildRTCPBye(ms.self)
			_ = ms.relay.SendTo(ms.rtcpAddr, zcall.WrapMedia(zcall.StreamAudioRTCP, ms.relay.StreamID(), bye))
			_ = ms.relay.SendTo(ms.rtcpAddr, zcall.WrapMedia(zcall.StreamVideoRTCP, ms.relay.StreamID(), bye))
		}
		ms.cancel()
		_ = ms.relay.Close()
	})
}

func isKeyframeRequest(b []byte) bool {
	return len(b) >= 2 && b[1] == 206 && (b[0]&0x1f == 1 || b[0]&0x1f == 4)
}

func sameUDP(a, b *net.UDPAddr) bool {
	return a != nil && b != nil && a.String() == b.String()
}
