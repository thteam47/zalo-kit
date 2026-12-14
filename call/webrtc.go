package call

import (
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	"github.com/pion/webrtc/v4/pkg/media/samplebuilder"
	"github.com/thteam47/zago/zcall"
)

// MediaConfig — cấu hình chân WebRTC phía máy chủ.
type MediaConfig struct {
	// UDPPort: cổng UDP duy nhất cho mọi kết nối trình duyệt (mở trên tường lửa). 0 = cổng ngẫu nhiên (dev).
	UDPPort int
	// PublicIPs: IP public quảng bá cho trình duyệt khi máy chủ nằm sau NAT/container.
	PublicIPs []string
}

// Opus nhận từ trình duyệt: báo trình duyệt chỉ cần mã hoá băng hẹp 16 kHz (khớp Zalo, đỡ băng thông).
const opusFmtp = "minptime=10;useinbandfec=1;maxplaybackrate=16000;sprop-maxcapturerate=16000"

// H.264 Constrained Baseline, packetization-mode=1 — loại điện thoại Zalo giải được, trình duyệt nào cũng mã hoá được.
const h264Fmtp = "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f"

var h264Cap = webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: h264Fmtp}

// NewWebRTCAPI tạo API WebRTC dùng chung. Closer đóng cổng UDP.
func NewWebRTCAPI(cfg MediaConfig) (*webrtc.API, io.Closer, error) {
	m := &webrtc.MediaEngine{}
	if err := m.RegisterCodec(webrtc.RTPCodecParameters{
		RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2, SDPFmtpLine: opusFmtp},
		PayloadType:        111,
	}, webrtc.RTPCodecTypeAudio); err != nil {
		return nil, nil, err
	}
	videoCap := h264Cap
	videoCap.RTCPFeedback = []webrtc.RTCPFeedback{{Type: "nack"}, {Type: "nack", Parameter: "pli"}, {Type: "ccm", Parameter: "fir"}, {Type: "goog-remb"}}
	if err := m.RegisterCodec(webrtc.RTPCodecParameters{RTPCodecCapability: videoCap, PayloadType: 102}, webrtc.RTPCodecTypeVideo); err != nil {
		return nil, nil, err
	}
	reg := &interceptor.Registry{}
	if err := webrtc.RegisterDefaultInterceptors(m, reg); err != nil {
		return nil, nil, err
	}
	se := webrtc.SettingEngine{}
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	var closer io.Closer = nopCloser{}
	if cfg.UDPPort > 0 {
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4zero, Port: cfg.UDPPort})
		if err != nil {
			return nil, nil, fmt.Errorf("mở cổng UDP %d: %w", cfg.UDPPort, err)
		}
		se.SetICEUDPMux(webrtc.NewICEUDPMux(nil, conn))
		closer = conn
	}
	if len(cfg.PublicIPs) > 0 {
		se.SetNAT1To1IPs(cfg.PublicIPs, webrtc.ICECandidateTypeHost)
	}
	api := webrtc.NewAPI(webrtc.WithMediaEngine(m), webrtc.WithInterceptorRegistry(reg), webrtc.WithSettingEngine(se))
	return api, closer, nil
}

type nopCloser struct{}

func (nopCloser) Close() error { return nil }

// webLeg — chân trình duyệt của cuộc gọi.
type webLeg struct {
	pc     *webrtc.PeerConnection
	track  *webrtc.TrackLocalStaticSample
	vtrack *webrtc.TrackLocalStaticSample // nil nếu gọi thoại
	once   sync.Once

	mu       sync.Mutex
	camSSRC  uint32 // SSRC luồng camera trình duyệt gửi lên (để xin khung chính)
	keyAskAt time.Time
}

func (w *webLeg) writeAudio(opus []byte, dur time.Duration) {
	_ = w.track.WriteSample(media.Sample{Data: opus, Duration: dur})
}

func (w *webLeg) writeVideo(annexb []byte, dur time.Duration) {
	if w.vtrack != nil {
		_ = w.vtrack.WriteSample(media.Sample{Data: annexb, Duration: dur})
	}
}

// requestKeyframe xin trình duyệt gửi khung chính (PLI), tối đa 1 lần / 500 ms.
func (w *webLeg) requestKeyframe() { w.askKeyframe(false) }

// askKeyframe — force=true bỏ qua giới hạn tần suất (lúc vừa nối Zalo, bắt buộc phải có khung chính).
func (w *webLeg) askKeyframe(force bool) {
	w.mu.Lock()
	ssrc := w.camSSRC
	if ssrc == 0 || (!force && time.Since(w.keyAskAt) < 500*time.Millisecond) {
		w.mu.Unlock()
		return
	}
	w.keyAskAt = time.Now()
	w.mu.Unlock()
	_ = w.pc.WriteRTCP([]rtcp.Packet{&rtcp.PictureLossIndication{MediaSSRC: ssrc}})
}

func (w *webLeg) close() {
	w.once.Do(func() { _ = w.pc.Close() })
}

func (c *Call) webLeg() *webLeg {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.web
}

// Attach nối trình duyệt vào cuộc gọi: nhận offer SDP (có track micro), trả answer SDP.
// Gọi lại được (trình duyệt tải lại trang) — chân cũ bị thay.
func (c *Call) Attach(offer string) (string, error) {
	if c.m.opt.API == nil {
		return "", errors.New("zalocall: chưa cấu hình WebRTC API")
	}
	c.mu.Lock()
	ended := c.ended
	c.mu.Unlock()
	if ended {
		return "", errors.New("zalocall: cuộc gọi đã kết thúc")
	}
	pc, err := c.m.opt.API.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		return "", err
	}
	track, err := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "audio", "zalo-"+c.ID())
	if err != nil {
		_ = pc.Close()
		return "", err
	}
	sender, err := pc.AddTrack(track)
	if err != nil {
		_ = pc.Close()
		return "", err
	}
	go drainRTCP(sender, nil)
	leg := &webLeg{pc: pc, track: track}
	if c.Video() {
		vtrack, err := webrtc.NewTrackLocalStaticSample(h264Cap, "video", "zalo-"+c.ID())
		if err != nil {
			_ = pc.Close()
			return "", err
		}
		vsender, err := pc.AddTrack(vtrack)
		if err != nil {
			_ = pc.Close()
			return "", err
		}
		leg.vtrack = vtrack
		// Trình duyệt mất hình → xin Zalo gửi khung chính.
		go drainRTCP(vsender, func() {
			c.mu.Lock()
			ms := c.media
			c.mu.Unlock()
			if ms != nil {
				ms.requestZaloKeyframe()
			}
		})
	}
	pc.OnTrack(func(remote *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		switch remote.Kind() {
		case webrtc.RTPCodecTypeAudio:
			c.pumpUplink(remote)
		case webrtc.RTPCodecTypeVideo:
			leg.mu.Lock()
			leg.camSSRC = uint32(remote.SSRC())
			leg.mu.Unlock()
			leg.requestKeyframe()
			c.pumpVideoUp(remote)
		}
	})
	pc.OnConnectionStateChange(func(s webrtc.PeerConnectionState) {
		c.m.logf("call %d trình duyệt: %s", c.id, s)
		// Trình duyệt mất kết nối hẳn mà không có chân mới thay → cúp để khỏi treo cuộc gọi.
		if s == webrtc.PeerConnectionStateFailed {
			go func() {
				time.Sleep(15 * time.Second)
				if c.webLeg() == leg {
					c.finish(ReasonFailed, errors.New("mất kết nối âm thanh với trình duyệt"), true)
				}
			}()
		}
	})
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offer}); err != nil {
		_ = pc.Close()
		return "", err
	}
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
	c.mu.Lock()
	old := c.web
	c.web = leg
	c.mu.Unlock()
	if old != nil {
		old.close()
	}
	return pc.LocalDescription().SDP, nil
}

// pumpUplink đọc Opus từ micro trình duyệt và chuyển sang Zalo khi âm thanh đã nối.
func (c *Call) pumpUplink(remote *webrtc.TrackRemote) {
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
		samples := uint32(zcall.AudioFrameTS)
		if has {
			// WebRTC đếm 48 kHz, Zalo đếm 16 kHz.
			if d := (pkt.Timestamp - lastTS) / 3; d >= 160 && d <= 1920 {
				samples = d
			}
		}
		lastTS, has = pkt.Timestamp, true
		c.mu.Lock()
		ms := c.media
		c.mu.Unlock()
		if ms != nil {
			ms.sendAudio(pkt.Payload, samples)
			c.recorder().add(recLocal, pkt.Payload, pkt.Timestamp)
		}
	}
}

// pumpVideoUp ráp gói H.264 từ camera trình duyệt thành access unit rồi chuyển sang Zalo.
func (c *Call) pumpVideoUp(remote *webrtc.TrackRemote) {
	if !strings.EqualFold(remote.Codec().MimeType, webrtc.MimeTypeH264) {
		c.m.logf("call %d: trình duyệt gửi video %s, chỉ hỗ trợ H.264", c.id, remote.Codec().MimeType)
		return
	}
	sb := samplebuilder.New(512, &codecs.H264Packet{}, 90000)
	for {
		pkt, _, err := remote.ReadRTP()
		if err != nil {
			return
		}
		sb.Push(pkt)
		for s := sb.Pop(); s != nil; s = sb.Pop() {
			c.mu.Lock()
			ms := c.media
			c.mu.Unlock()
			if ms != nil && len(s.Data) > 0 {
				ms.sendVideo(s.Data, s.PacketTimestamp)
			}
		}
	}
}

// drainRTCP đọc RTCP trình duyệt gửi về cho một luồng; onKeyReq gọi khi trình duyệt xin khung chính.
func drainRTCP(s *webrtc.RTPSender, onKeyReq func()) {
	for {
		pkts, _, err := s.ReadRTCP()
		if err != nil {
			return
		}
		if onKeyReq == nil {
			continue
		}
		for _, p := range pkts {
			switch p.(type) {
			case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
				onKeyReq()
			}
		}
	}
}
