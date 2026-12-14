package call

import (
	"bytes"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/interceptor/pkg/twcc"
	"github.com/pion/rtcp"
	"github.com/thteam47/zago/zcall"
)

// mediaSession — chân Zalo của cuộc gọi: SRTP qua relay ZRTC (âm thanh + video).
type mediaSession struct {
	c       *Call
	relay   *zcall.Relay
	ssrc    uint32 // SSRC gói gửi đi trên relay (dùng chung âm thanh và video)
	self    uint32
	peer    uint32
	session string
	video   bool

	sendMu    sync.Mutex
	tx        *zcall.SRTP
	pkt       *zcall.AudioPacketizer
	vpkt      *zcall.VideoPacketizer
	txPackets uint32
	txOctets  uint32
	lastTxTS  uint32
	vSrcFirst uint32 // timestamp 90 kHz đầu tiên của trình duyệt
	vBase     uint32
	vHasSrc   bool

	rxMu    sync.Mutex
	rx      *zcall.SRTP
	rxCands []*zcall.SRTP
	roc     zcall.ROCTracker // luồng âm thanh nhận
	vroc    zcall.ROCTracker // luồng video nhận (seq riêng)
	vasm    *zcall.VideoAssembler
	lastTS  uint32
	hasTS   bool
	vLastTS uint32
	vHasTS  bool
	badAuth int

	rxSec       atomic.Uint32
	rxTotal     atomic.Uint64
	lastRxAt    atomic.Int64
	videoRxAt   atomic.Int64 // lần cuối ráp xong một khung video từ Zalo
	keyReqAt    atomic.Int64 // lần cuối xin Zalo gửi khung chính
	videoFrames atomic.Uint64
	videoSent   atomic.Uint64
	keySent     atomic.Uint64 // khung chính đã gửi sang Zalo
	plis        atomic.Uint64
	zaloKeyReq  atomic.Uint64 // Zalo xin khung chính (PLI/FIR)
	rtcpLogs    atomic.Int32
	peerEndAt   atomic.Int64 // relay báo bên kia ngắt (ms); chỉ kết thúc nếu sau đó không còn âm thanh
	ctrlLogs    atomic.Int32

	// Báo cáo cho bên Zalo: TWCC (băng thông) + thống kê nhận video. Thiếu TWCC đều đặn,
	// điện thoại tự hạ rồi khoá luồng video sau một lúc.
	fbMu   sync.Mutex
	twcc   *twcc.Recorder
	t0     time.Time
	vstats rxStats

	stopOnce sync.Once
	stopCh   chan struct{}
}

// rxStats — thống kê nhận một luồng RTP (RFC 3550) cho Receiver Report.
type rxStats struct {
	started            bool
	baseExt, maxExt    uint64
	received           uint64
	expPrior, recPrior uint64
}

func (s *rxStats) add(seq uint16, roc uint32) {
	ext := uint64(roc)<<16 | uint64(seq)
	if !s.started {
		s.started, s.baseExt, s.maxExt = true, ext, ext
	}
	if ext > s.maxExt {
		s.maxExt = ext
	}
	s.received++
}

func (s *rxStats) report(ssrc uint32) (rtcp.ReceptionReport, bool) {
	if !s.started {
		return rtcp.ReceptionReport{}, false
	}
	expected := s.maxExt - s.baseExt + 1
	lost := int64(expected) - int64(s.received)
	if lost < 0 {
		lost = 0
	}
	expInt, recInt := expected-s.expPrior, s.received-s.recPrior
	s.expPrior, s.recPrior = expected, s.received
	var frac uint8
	if expInt > 0 && expInt > recInt {
		frac = uint8((expInt - recInt) * 256 / expInt)
	}
	return rtcp.ReceptionReport{SSRC: ssrc, FractionLost: frac, TotalLost: uint32(lost), LastSequenceNumber: uint32(s.maxExt)}, true
}

func (c *Call) startMedia(relaySSRC uint32) {
	c.mu.Lock()
	keys := append([]string(nil), c.keys...)
	self, peer, session, video := c.selfShort, c.peerShort, c.session, c.video
	c.mu.Unlock()
	if len(keys) == 0 {
		c.finish(ReasonFailed, errors.New("không có khoá SRTP"), true)
		return
	}
	ms := &mediaSession{c: c, relay: c.relay, ssrc: relaySSRC, self: self, peer: peer, session: session, video: video, stopCh: make(chan struct{})}
	for i, k := range keys {
		s, err := zcall.NewSRTP([]byte(k))
		if err != nil {
			continue
		}
		if i == 0 {
			ms.tx = s
		}
		ms.rxCands = append(ms.rxCands, s)
	}
	if ms.tx == nil {
		c.finish(ReasonFailed, errors.New("khoá SRTP không hợp lệ"), true)
		return
	}
	ms.pkt = zcall.NewAudioPacketizer(relaySSRC, uint16(rand.UintN(0x7fff)), rand.Uint32())
	if video {
		ms.vpkt = zcall.NewVideoPacketizer(relaySSRC, uint16(rand.UintN(0x7fff)))
		ms.vasm = zcall.NewVideoAssembler()
		ms.vBase = rand.Uint32()
	}
	ms.lastRxAt.Store(time.Now().UnixMilli())
	ms.twcc = twcc.NewRecorder(self)
	ms.t0 = time.Now()

	c.mu.Lock()
	if c.ended {
		c.mu.Unlock()
		return
	}
	c.media = ms
	c.connectedAt = time.Now()
	if ro := c.m.opt.Recording; ro != nil && ro.OnDone != nil && c.rec == nil {
		if rec, err := newRecorder(ro.Dir, ro.MaxDuration); err == nil {
			c.rec = rec
		} else {
			c.m.logf("call %d không mở được tệp ghi âm: %v", c.id, err)
		}
	}
	c.mu.Unlock()

	_ = ms.relay.SendRaw(zcall.BuildStreamRegister(ms.ssrc, ms.relay.StreamID(), session))
	go ms.readLoop()
	go ms.maintain()
	if video {
		if w := c.webLeg(); w != nil {
			w.askKeyframe(true) // Zalo cần khung chính đầu tiên để hiện hình
		}
	}
	c.emit(EventConnected, nil)
}

// sendAudio — gói Opus từ trình duyệt; samples tính ở 16 kHz.
func (ms *mediaSession) sendAudio(opus []byte, samples uint32) {
	ms.sendMu.Lock()
	rtpPkt, roc := ms.pkt.NextTS(opus, samples)
	srtp, err := ms.tx.Protect(rtpPkt, roc)
	if err == nil {
		ms.txPackets++
		ms.txOctets += uint32(len(opus))
		ms.lastTxTS += samples
	}
	ms.sendMu.Unlock()
	if err == nil {
		_ = ms.relay.SendMedia(zcall.StreamAudio, srtp)
	}
}

// sendVideo — một access unit H.264 Annex-B từ trình duyệt; srcTS là timestamp 90 kHz của trình duyệt.
func (ms *mediaSession) sendVideo(annexb []byte, srcTS uint32) {
	if ms.vpkt == nil {
		return
	}
	ms.sendMu.Lock()
	if !ms.vHasSrc {
		ms.vSrcFirst, ms.vHasSrc = srcTS, true
	}
	pkts := ms.vpkt.Frame(annexb, ms.vBase+(srcTS-ms.vSrcFirst))
	out := make([][]byte, 0, len(pkts))
	for _, p := range pkts {
		if s, err := ms.tx.Protect(p.RTP, p.ROC); err == nil {
			out = append(out, s)
		}
	}
	ms.sendMu.Unlock()
	for _, s := range out {
		_ = ms.relay.SendMedia(zcall.StreamVideo, s)
	}
	ms.videoSent.Add(1)
	if len(pkts) > 0 && pkts[0].RTP[1]&0x7f == zcall.PTH264Key {
		if ms.keySent.Add(1) == 1 {
			ms.c.m.logf("call %d gửi khung chính đầu tiên sang Zalo (%d gói)", ms.c.id, len(pkts))
		}
	}
}

func (ms *mediaSession) readLoop() {
	buf := make([]byte, 2048)
	for {
		select {
		case <-ms.stopCh:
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
		if p[0] == 0x02 {
			ms.onControl(p, from)
			continue
		}
		typ, srtp, ok := zcall.UnwrapRelayMedia(p)
		if !ok {
			continue
		}
		switch typ {
		case zcall.StreamAudio, 0x04:
			ms.onAudio(srtp)
		case zcall.StreamVideo, 0x0e:
			ms.onVideo(srtp)
		case zcall.StreamAudioRTCP, zcall.StreamVideoRTCP:
			ms.onRTCP(srtp)
		}
	}
}

func (ms *mediaSession) onAudio(srtp []byte) {
	rtpPkt, _ := ms.decrypt(srtp, &ms.roc)
	if rtpPkt == nil {
		return
	}
	ms.recordTWCC(rtpPkt)
	info, ok := zcall.ParseRTP(rtpPkt)
	if !ok || info.PT != zcall.PTOpus || len(info.Payload) == 0 {
		return
	}
	ms.rxSec.Add(1)
	ms.rxTotal.Add(1)
	ms.lastRxAt.Store(time.Now().UnixMilli())
	dur := 20 * time.Millisecond
	ms.rxMu.Lock()
	if ms.hasTS {
		if d := info.Timestamp - ms.lastTS; d >= 160 && d <= 1920 {
			dur = time.Duration(d) * time.Second / zcall.AudioClock
		}
	}
	ms.lastTS, ms.hasTS = info.Timestamp, true
	ms.rxMu.Unlock()
	ms.c.recorder().add(recRemote, info.Payload, info.Timestamp)
	if w := ms.c.webLeg(); w != nil {
		w.writeAudio(info.Payload, dur)
	}
}

func (ms *mediaSession) onVideo(srtp []byte) {
	if ms.vasm == nil {
		return
	}
	rtpPkt, roc := ms.decrypt(srtp, &ms.vroc)
	if rtpPkt == nil {
		return
	}
	ms.recordTWCC(rtpPkt)
	info, ok := zcall.ParseRTP(rtpPkt)
	if !ok || (info.PT != zcall.PTH264 && info.PT != zcall.PTH264Key) {
		return
	}
	ms.lastRxAt.Store(time.Now().UnixMilli())
	ms.fbMu.Lock()
	ms.vstats.add(info.Seq, roc)
	ms.fbMu.Unlock()
	ms.rxMu.Lock()
	frames, lost := ms.vasm.Push(info, roc)
	type out struct {
		data []byte
		dur  time.Duration
	}
	var ready []out
	for _, f := range frames {
		dur := 40 * time.Millisecond
		if ms.vHasTS {
			if d := f.Timestamp - ms.vLastTS; d > 0 && d < zcall.VideoClock {
				dur = time.Duration(d) * time.Second / zcall.VideoClock
			}
		}
		ms.vLastTS, ms.vHasTS = f.Timestamp, true
		ready = append(ready, out{f.AnnexB, dur})
	}
	ms.rxMu.Unlock()
	if lost {
		ms.requestZaloKeyframe()
	}
	if len(ready) == 0 {
		return
	}
	ms.videoRxAt.Store(time.Now().UnixMilli())
	if ms.videoFrames.Add(uint64(len(ready))) == uint64(len(ready)) {
		ms.c.m.logf("call %d nhận khung video đầu tiên từ Zalo", ms.c.id)
	}
	if w := ms.c.webLeg(); w != nil {
		for _, f := range ready {
			w.writeVideo(f.data, f.dur)
		}
	}
}

// onRTCP — RTCP của Zalo (không mã hoá, srtcp=0): PLI/FIR thì xin trình duyệt gửi khung chính.
func (ms *mediaSession) onRTCP(b []byte) {
	pkts, err := rtcp.Unmarshal(b)
	if err != nil {
		if ms.rtcpLogs.Add(1) <= 5 {
			ms.c.m.logf("call %d RTCP Zalo không đọc được (%d byte): %x", ms.c.id, len(b), b[:min(len(b), 24)])
		}
		return
	}
	for _, p := range pkts {
		if ms.rtcpLogs.Add(1) <= 8 {
			ms.c.m.logf("call %d RTCP Zalo: %T", ms.c.id, p)
		}
		switch p.(type) {
		case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
			ms.zaloKeyReq.Add(1)
			if w := ms.c.webLeg(); w != nil {
				w.requestKeyframe()
			}
		}
	}
}

func (ms *mediaSession) recordTWCC(rtpPkt []byte) {
	seq, ok := zcall.TransportSeq(rtpPkt)
	if !ok || len(rtpPkt) < 12 {
		return
	}
	ssrc := uint32(rtpPkt[8])<<24 | uint32(rtpPkt[9])<<16 | uint32(rtpPkt[10])<<8 | uint32(rtpPkt[11])
	ms.fbMu.Lock()
	ms.twcc.Record(ssrc, seq, time.Since(ms.t0).Microseconds())
	ms.fbMu.Unlock()
}

// sendFeedback — mỗi 200 ms: TWCC (kênh RTCP âm thanh) + báo cáo nhận video (kênh RTCP video).
func (ms *mediaSession) sendFeedback() {
	ms.fbMu.Lock()
	fb := ms.twcc.BuildFeedbackPacket()
	var rr *rtcp.ReceiverReport
	if ms.video {
		if rep, ok := ms.vstats.report(ms.peer); ok {
			rr = &rtcp.ReceiverReport{SSRC: ms.self, Reports: []rtcp.ReceptionReport{rep}}
		}
	}
	ms.fbMu.Unlock()
	for _, p := range fb {
		if b, err := p.Marshal(); err == nil {
			_ = ms.relay.SendMedia(zcall.StreamAudioRTCP, b)
		}
	}
	if rr != nil {
		if b, err := rr.Marshal(); err == nil {
			_ = ms.relay.SendMedia(zcall.StreamVideoRTCP, b)
		}
	}
}

// requestZaloKeyframe gửi PLI cho bên Zalo (tối đa 1 lần / 600 ms).
func (ms *mediaSession) requestZaloKeyframe() {
	if !ms.video {
		return
	}
	now := time.Now().UnixMilli()
	if last := ms.keyReqAt.Load(); now-last < 600 || !ms.keyReqAt.CompareAndSwap(last, now) {
		return
	}
	ms.plis.Add(1)
	pli := &rtcp.PictureLossIndication{SenderSSRC: ms.self, MediaSSRC: ms.peer}
	if b, err := pli.Marshal(); err == nil {
		_ = ms.relay.SendMedia(zcall.StreamVideoRTCP, b)
	}
}

// onControl xử lý gói điều khiển 0x02 của relay. Chỉ tin "đối phương ngắt" khi gói đến từ đúng
// relay đang dùng và đúng mã cuộc gọi; relay khác hoặc phản hồi bắt tay đến muộn thì bỏ qua.
func (ms *mediaSession) onControl(p []byte, from *net.UDPAddr) {
	if ms.ctrlLogs.Add(1) <= 5 {
		n := len(p)
		if n > 40 {
			n = 40
		}
		ms.c.m.logf("call %d relay 0x02 từ %v (%d byte): %x", ms.c.id, from, len(p), p[:n])
	}
	cid, ok := zcall.ServerEndCall(p)
	if !ok {
		return
	}
	srv := ms.relay.Server()
	if srv == nil || from == nil || !srv.IP.Equal(from.IP) || srv.Port != from.Port {
		return
	}
	if cid != 0 && cid != ms.c.id {
		return
	}
	if rep, ok := zcall.ParseRelayReply(p); ok && len(p) >= 33 && rep.OK {
		return // phản hồi bắt tay đến muộn, không phải lệnh ngắt
	}
	ms.peerEndAt.CompareAndSwap(0, time.Now().UnixMilli())
}

// decrypt thử khoá đã chốt; chưa chốt thì thử lần lượt các khoá ứng viên (và ROC lân cận).
// Trả gói RTP và ROC đã dùng.
func (ms *mediaSession) decrypt(srtp []byte, tr *zcall.ROCTracker) ([]byte, uint32) {
	if len(srtp) < 12 {
		return nil, 0
	}
	seq := uint16(srtp[2])<<8 | uint16(srtp[3])
	ms.rxMu.Lock()
	defer ms.rxMu.Unlock()
	roc := tr.Guess(seq)
	try := func(s *zcall.SRTP) ([]byte, uint32) {
		for _, r := range []uint32{roc, roc + 1, roc - 1} {
			if out, err := s.Unprotect(srtp, r); err == nil {
				tr.Update(seq, r)
				return out, r
			}
		}
		return nil, 0
	}
	if ms.rx != nil {
		if out, r := try(ms.rx); out != nil {
			return out, r
		}
		ms.badAuth++
		return nil, 0
	}
	for i, s := range ms.rxCands {
		if out, r := try(s); out != nil {
			ms.rx = s
			ms.c.m.logf("call %d chốt khoá nhận #%d", ms.c.id, i)
			return out, r
		}
	}
	ms.badAuth++
	if ms.badAuth == 50 {
		ms.c.m.logf("call %d: 50 gói không giải mã được bằng %d khoá ứng viên", ms.c.id, len(ms.rxCands))
	}
	return nil, 0
}

// maintain — nhịp bảo trì: báo trạng thái + RTCP mỗi 1 s, keepalive 2 s, đăng ký luồng 6 s,
// video: báo bật camera + xin khung chính khi chưa có hình; ngắt nếu 30 s không nhận được gì.
func (ms *mediaSession) maintain() {
	t := time.NewTicker(200 * time.Millisecond)
	defer t.Stop()
	start := time.Now()
	var tick, fwdSeq, sub uint32 = 0, 1, 0
	for {
		select {
		case <-ms.stopCh:
			return
		case <-t.C:
		}
		ms.sendFeedback()
		if sub++; sub%5 != 0 {
			continue // phần dưới chạy mỗi 1 s
		}
		tick++
		sid := ms.relay.StreamID()
		if ms.video && tick == 1 {
			_ = ms.relay.SendRaw(zcall.BuildCameraState(ms.ssrc, sid, fwdSeq, true, 0))
			fwdSeq++
		}
		_ = ms.relay.SendRaw(zcall.BuildAudioStatus(ms.ssrc, sid, fwdSeq, ms.rxSec.Swap(0)))
		fwdSeq++
		ms.sendRTCP()
		if ms.video {
			last := ms.videoRxAt.Load()
			if (last == 0 && (tick <= 3 || tick%3 == 0)) || (last != 0 && time.Since(time.UnixMilli(last)) > 3*time.Second && tick%3 == 0) {
				ms.requestZaloKeyframe()
			}
		}
		if ms.video {
			// Không trông chờ PLI của điện thoại: xin trình duyệt khung chính dày lúc đầu, sau đó mỗi 3 s.
			if tick == 1 || tick == 2 || tick == 4 || tick%3 == 0 {
				if w := ms.c.webLeg(); w != nil {
					w.askKeyframe(true)
				}
			}
			if tick%10 == 0 {
				ms.c.m.logf("call %d video: nhận %d khung, gửi %d khung (%d khung chính), mình xin %d lần, Zalo xin %d lần", ms.c.id, ms.videoFrames.Load(), ms.videoSent.Load(), ms.keySent.Load(), ms.plis.Load(), ms.zaloKeyReq.Load())
			}
		}
		if tick%2 == 0 {
			_ = ms.relay.SendRaw(zcall.BuildKeepalive(uint32(time.Since(start).Milliseconds())))
		}
		if tick%6 == 0 {
			_ = ms.relay.SendRaw(zcall.BuildStreamRegister(ms.ssrc, sid, ms.session))
		}
		if at := ms.peerEndAt.Load(); at != 0 {
			if ms.lastRxAt.Load() > at+200 {
				ms.peerEndAt.Store(0) // vẫn còn tín hiệu sau gói ngắt → báo nhầm
			} else if time.Since(time.UnixMilli(at)) >= 1500*time.Millisecond {
				ms.c.finish(ReasonRemoteHangup, nil, false)
				return
			}
		}
		if time.Since(time.UnixMilli(ms.lastRxAt.Load())) > 30*time.Second {
			ms.c.finish(ReasonMediaTimeout, nil, true)
			return
		}
	}
}

// sendRTCP — Sender Report (không mã hoá, srtcp=0) kèm Receiver Report cho luồng bên kia.
func (ms *mediaSession) sendRTCP() {
	ms.sendMu.Lock()
	pk, oc, ts := ms.txPackets, ms.txOctets, ms.lastTxTS
	ms.sendMu.Unlock()
	now := time.Now()
	sr := &rtcp.SenderReport{SSRC: ms.ssrc, NTPTime: ntpTime(now), RTPTime: ts, PacketCount: pk, OctetCount: oc}
	if ms.peer != 0 {
		sr.Reports = []rtcp.ReceptionReport{{SSRC: ms.peer}}
	}
	b, err := sr.Marshal()
	if err != nil {
		return
	}
	_ = ms.relay.SendMedia(zcall.StreamAudioRTCP, b)
}

func (ms *mediaSession) sendEnd() {
	pkt := zcall.BuildEndCall(ms.ssrc, ms.relay.StreamID(), ms.c.id)
	for i := 0; i < 3; i++ {
		_ = ms.relay.SendRaw(pkt)
	}
}

func (ms *mediaSession) stop() {
	ms.stopOnce.Do(func() { close(ms.stopCh) })
}

func ntpTime(t time.Time) uint64 {
	const ntpEpochOffset = 2208988800
	sec := uint64(t.Unix()) + ntpEpochOffset
	frac := uint64(t.Nanosecond()) * (1 << 32) / 1e9
	return sec<<32 | frac
}

func decodeJSONAny(s string) any {
	dec := json.NewDecoder(bytes.NewReader([]byte(s)))
	dec.UseNumber()
	var out any
	if dec.Decode(&out) != nil {
		return nil
	}
	return out
}
