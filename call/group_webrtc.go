package call

// Chân trình duyệt của cuộc gọi nhóm: MỘT PeerConnection, nhiều ô ("slot-<i>") — mỗi ô một track
// âm thanh (+ một track hình nếu gọi video) gắn với một người (SSRC = uid ngắn), cấp động khi gặp người mới.
//
// Trình duyệt phải tạo sẵn các transceiver nhận trong offer (vd. addTransceiver('audio', {direction:
// 'recvonly'}) × N, cộng track micro của mình) — máy chủ chỉ trả lời đúng các m-line có trong offer,
// không đàm phán lại giữa chừng. Trình duyệt tự trộn các track âm thanh.

import (
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
)

// GroupMaxSlots — tối đa số người hiện cùng lúc (khớp giới hạn 8 ô hình của Zalo).
const GroupMaxSlots = 8

type groupSlot struct {
	id    string
	ssrc  uint32
	audio *webrtc.TrackLocalStaticSample
	video *webrtc.TrackLocalStaticSample
	used  time.Time
}

type groupWeb struct {
	pc    *webrtc.PeerConnection
	once  sync.Once
	mu    sync.Mutex
	slots []*groupSlot
	byID  map[uint32]*groupSlot

	camSSRC  uint32
	keyAskAt time.Time
}

func (w *groupWeb) close() { w.once.Do(func() { _ = w.pc.Close() }) }

// slot trả ô của một người, cấp ô trống (hoặc ô lâu không có tiếng nhất) nếu chưa có. changed=true nếu vừa cấp.
func (w *groupWeb) slot(ssrc uint32) (s *groupSlot, changed bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if s = w.byID[ssrc]; s != nil {
		s.used = time.Now()
		return s, false
	}
	var pick *groupSlot
	for _, c := range w.slots {
		if c.ssrc == 0 {
			pick = c
			break
		}
		if pick == nil || c.used.Before(pick.used) {
			pick = c
		}
	}
	if pick == nil {
		return nil, false
	}
	if pick.ssrc != 0 {
		if time.Since(pick.used) < 3*time.Second {
			return nil, false // mọi ô đều đang có người nói — người thứ 9 chờ
		}
		delete(w.byID, pick.ssrc)
	}
	pick.ssrc, pick.used = ssrc, time.Now()
	w.byID[ssrc] = pick
	return pick, true
}

func (w *groupWeb) release(ssrc uint32) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if s := w.byID[ssrc]; s != nil {
		s.ssrc = 0
		delete(w.byID, ssrc)
	}
}

func (w *groupWeb) slotMap() map[string]uint32 {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := map[string]uint32{}
	for _, s := range w.slots {
		if s.ssrc != 0 {
			out[s.id] = s.ssrc
		}
	}
	return out
}

func (w *groupWeb) writeAudio(ssrc uint32, opus []byte, dur time.Duration) (newSlot bool) {
	s, changed := w.slot(ssrc)
	if s != nil && s.audio != nil {
		_ = s.audio.WriteSample(media.Sample{Data: opus, Duration: dur})
	}
	return changed
}

func (w *groupWeb) writeVideo(ssrc uint32, annexb []byte, dur time.Duration) (newSlot bool) {
	s, changed := w.slot(ssrc)
	if s != nil && s.video != nil {
		_ = s.video.WriteSample(media.Sample{Data: annexb, Duration: dur})
	}
	return changed
}

func (g *GroupCall) webLeg() *groupWebAdapter {
	g.mu.Lock()
	w := g.web
	g.mu.Unlock()
	if w == nil {
		return nil
	}
	return &groupWebAdapter{g: g, w: w}
}

// groupWebAdapter báo roster khi một người vừa được cấp ô (trình duyệt cần biết ô nào là ai).
type groupWebAdapter struct {
	g *GroupCall
	w *groupWeb
}

func (a *groupWebAdapter) writeAudio(ssrc uint32, opus []byte, dur time.Duration) {
	if a.w.writeAudio(ssrc, opus, dur) {
		a.g.emit(EventGroupRoster, nil)
	}
}

func (a *groupWebAdapter) writeVideo(ssrc uint32, annexb []byte, dur time.Duration) {
	if a.w.writeVideo(ssrc, annexb, dur) {
		a.g.emit(EventGroupRoster, nil)
	}
}

// Attach nối trình duyệt vào cuộc gọi nhóm (offer có micro + các transceiver nhận), trả answer.
func (g *GroupCall) Attach(offer string) (string, error) {
	if g.m.opt.API == nil {
		return "", errors.New("zalocall: chưa cấu hình WebRTC API")
	}
	g.mu.Lock()
	ended, video := g.ended, g.video
	g.mu.Unlock()
	if ended {
		return "", errors.New("zalocall: cuộc gọi đã kết thúc")
	}
	pc, err := g.m.opt.API.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return "", err
	}
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		_ = pc.Close()
		return "", err
	}
	// Số ô = số m-line âm thanh trình duyệt mở (tối đa GroupMaxSlots).
	audioLines, videoLines := 0, 0
	for _, t := range pc.GetTransceivers() {
		switch t.Kind() {
		case webrtc.RTPCodecTypeAudio:
			audioLines++
		case webrtc.RTPCodecTypeVideo:
			videoLines++
		}
	}
	n := min(audioLines, GroupMaxSlots)
	w := &groupWeb{pc: pc, byID: map[uint32]*groupSlot{}}
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("slot-%d", i)
		s := &groupSlot{id: id}
		if s.audio, err = webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "a-"+id, id); err != nil {
			_ = pc.Close()
			return "", err
		}
		sender, err := pc.AddTrack(s.audio)
		if err != nil {
			_ = pc.Close()
			return "", err
		}
		go drainRTCP(sender, nil)
		if video && i < videoLines {
			if s.video, err = webrtc.NewTrackLocalStaticSample(h264Cap, "v-"+id, id); err != nil {
				_ = pc.Close()
				return "", err
			}
			vs, err := pc.AddTrack(s.video)
			if err != nil {
				_ = pc.Close()
				return "", err
			}
			slot := s
			go drainRTCP(vs, func() {
				w.mu.Lock()
				ssrc := slot.ssrc
				w.mu.Unlock()
				if ms := g.mediaSession(); ms != nil && ssrc != 0 {
					ms.requestKeyframe(ssrc)
				}
			})
		}
		w.slots = append(w.slots, s)
	}
	pc.OnTrack(func(remote *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		if remote.Kind() == webrtc.RTPCodecTypeAudio {
			go g.pumpMic(remote)
		}
	})
	pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		g.m.logf("group %d trình duyệt: %s", g.id, s)
		if s == webrtc.PeerConnectionStateFailed {
			go func() {
				time.Sleep(15 * time.Second)
				g.mu.Lock()
				same := g.web == w
				g.mu.Unlock()
				if same {
					g.finish(ReasonFailed, errors.New("mất kết nối âm thanh với trình duyệt"), true)
				}
			}()
		}
	})
	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		_ = pc.Close()
		return "", err
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(answer); err != nil {
		_ = pc.Close()
		return "", err
	}
	select {
	case <-gathered:
	case <-time.After(5 * time.Second):
	}
	g.mu.Lock()
	old := g.web
	g.web = w
	// Giữ người đang hiện ở các ô cũ (trình duyệt nối lại) theo đúng thứ tự.
	if old != nil {
		keep := old.slotMap()
		ids := make([]string, 0, len(keep))
		for id := range keep {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			w.slot(keep[id])
		}
	}
	g.mu.Unlock()
	if old != nil {
		old.close()
	}
	g.emit(EventGroupRoster, nil)
	return pc.LocalDescription().SDP, nil
}

// pumpMic chuyển Opus micro trình duyệt sang phòng gọi nhóm.
func (g *GroupCall) pumpMic(remote *webrtc.TrackRemote) {
	var lastTS uint32
	has := false
	for {
		pkt, _, err := remote.ReadRTP()
		if err != nil {
			return
		}
		if len(pkt.Payload) == 0 {
			continue
		}
		samples := uint32(320)
		if has {
			if d := (pkt.Timestamp - lastTS) / 3; d >= 160 && d <= 1920 {
				samples = d
			}
		}
		lastTS, has = pkt.Timestamp, true
		if ms := g.mediaSession(); ms != nil {
			ms.sendAudio(pkt.Payload, samples)
		}
	}
}

// askKeyframe (chưa dùng: gọi nhóm chưa gửi hình của mình).
func (w *groupWeb) askKeyframe() {
	w.mu.Lock()
	ssrc := w.camSSRC
	if ssrc == 0 || time.Since(w.keyAskAt) < 500*time.Millisecond {
		w.mu.Unlock()
		return
	}
	w.keyAskAt = time.Now()
	w.mu.Unlock()
	_ = w.pc.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: ssrc}})
}
