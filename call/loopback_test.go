package call

import (
	"bytes"
	"encoding/binary"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pion/rtp/codecs"
	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	"github.com/pion/webrtc/v4/pkg/media/samplebuilder"
	"github.com/thteam47/zago/zcall"
)

const (
	testSelf = 100
	testPeer = 200
)

var testKey = strings.Repeat("K", 30) + strings.Repeat("s", 122)

// fakeRelay giả máy chủ relay ZRTC: trả bắt tay, rồi dội gói âm thanh về như thể bên kia nói lại.
type fakeRelay struct {
	conn  *net.UDPConn
	srtp  *zcall.SRTP
	mu    sync.Mutex
	inits int
	media int
	video int
}

func newFakeRelay(t *testing.T) *fakeRelay {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	s, _ := zcall.NewSRTP([]byte(testKey))
	r := &fakeRelay{conn: conn, srtp: s}
	go r.loop()
	return r
}

func (r *fakeRelay) addr() string { return r.conn.LocalAddr().String() }

func (r *fakeRelay) loop() {
	buf := make([]byte, 2048)
	echo := zcall.NewAudioPacketizer(testPeer, 1, 1)
	for {
		n, from, err := r.conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		p := buf[:n]
		switch {
		case n > 2 && p[0] == 0x01 && p[1] == 0x7e && n > 25:
			r.mu.Lock()
			r.inits++
			r.mu.Unlock()
			rep := make([]byte, 33)
			rep[0], rep[1] = 0x02, 0x7e
			copy(rep[10:14], p[10:14])
			copy(rep[21:25], []byte{0, 0, 0, 0})
			copy(rep[25:29], p[21:25])
			copy(rep[29:33], []byte{7, 7, 7, 7})
			_, _ = r.conn.WriteToUDP(rep, from)
		case n > 5 && p[0] == zcall.StreamVideo:
			// Video: dội nguyên gói về, đổi SSRC thành của bên kia.
			rtpPkt, err := r.srtp.Unprotect(p[5:], 0)
			if err != nil {
				continue
			}
			binary.BigEndian.PutUint32(rtpPkt[8:12], testPeer)
			enc, _ := r.srtp.Protect(rtpPkt, 0)
			r.mu.Lock()
			r.video++
			r.mu.Unlock()
			_, _ = r.conn.WriteToUDP(append([]byte{zcall.StreamVideo}, enc...), from)
		case n > 5 && p[0] == zcall.StreamAudio:
			if !bytes.Equal(p[1:5], []byte{7, 7, 7, 7}) {
				continue
			}
			rtpPkt, err := r.srtp.Unprotect(p[5:], 0)
			if err != nil {
				continue
			}
			info, _ := zcall.ParseRTP(rtpPkt)
			if binary.BigEndian.Uint32(rtpPkt[8:12]) != testSelf {
				continue
			}
			r.mu.Lock()
			r.media++
			r.mu.Unlock()
			back, roc := echo.Next(info.Payload)
			enc, _ := r.srtp.Protect(back, roc)
			_, _ = r.conn.WriteToUDP(append([]byte{zcall.StreamAudio}, enc...), from)
		}
	}
}

type fakeSig struct {
	relay string
	mu    sync.Mutex
	paths []string
	onReq func()
}

func (f *fakeSig) IMEI() string { return "imei-test" }

func (f *fakeSig) VoiceCall(path string, payload map[string]any) (map[string]any, error) {
	f.mu.Lock()
	f.paths = append(f.paths, path)
	f.mu.Unlock()
	switch path {
	case zcall.PathRequestCall:
		return map[string]any{
			"session": testKey, "fromId": float64(testSelf), "toId": float64(testPeer),
			"servers":     []any{map[string]any{"rtpaddr": f.relay, "rtcpaddr": f.relay}},
			"zrtc_config": map[string]any{"srtpKey": testKey},
		}, nil
	case zcall.PathRequest:
		if f.onReq != nil {
			go f.onReq()
		}
	}
	return map[string]any{}, nil
}

func (f *fakeSig) called(path string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.paths {
		if p == path {
			return true
		}
	}
	return false
}

func TestOutgoingCallLoopback(t *testing.T) {
	relay := newFakeRelay(t)
	defer relay.conn.Close()
	api, closer, err := NewWebRTCAPI(MediaConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()

	events := make(chan Event, 32)
	sig := &fakeSig{relay: relay.addr()}
	mgr := NewManager(sig, Options{API: api, Logf: t.Logf, RingTimeout: 10 * time.Second}, func(e Event) { events <- e })

	// "Trình duyệt": gửi khung giả mỗi 20 ms, nhận lại khung dội về.
	browser, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer browser.Close()
	mic, _ := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "a", "mic")
	if _, err := browser.AddTrack(mic); err != nil {
		t.Fatal(err)
	}
	got := make(chan []byte, 64)
	browser.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		for {
			p, _, err := tr.ReadRTP()
			if err != nil {
				return
			}
			got <- append([]byte(nil), p.Payload...)
		}
	})
	offer, _ := browser.CreateOffer(nil)
	gather := webrtc.GatheringCompletePromise(browser)
	_ = browser.SetLocalDescription(offer)
	<-gather

	call, err := mgr.Dial("long-peer-uid", false)
	if err != nil {
		t.Fatal(err)
	}
	sig.onReq = func() {
		time.Sleep(100 * time.Millisecond)
		mgr.HandleVoip(zcall.VoipEvent{Act: zcall.ActRingRing, CallID: call.ID()})
		mgr.HandleVoip(zcall.VoipEvent{Act: zcall.ActAnswer, CallID: call.ID(), Params: map[string]any{"status": float64(0)}})
	}
	answer, err := call.Attach(browser.LocalDescription().SDP)
	if err != nil {
		t.Fatal(err)
	}
	if err := browser.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}); err != nil {
		t.Fatal(err)
	}

	waitKind(t, events, EventRinging)
	waitKind(t, events, EventConnected)

	stop := make(chan struct{})
	go func() {
		tk := time.NewTicker(20 * time.Millisecond)
		defer tk.Stop()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			case <-tk.C:
				_ = mic.WriteSample(media.Sample{Data: []byte{0xfc, byte(i), 0xab}, Duration: 20 * time.Millisecond})
			}
		}
	}()
	defer close(stop)

	select {
	case p := <-got:
		if len(p) != 3 || p[0] != 0xfc || p[2] != 0xab {
			t.Fatalf("khung dội về sai: %x", p)
		}
	case <-time.After(8 * time.Second):
		relay.mu.Lock()
		t.Fatalf("không nhận được âm thanh dội về (relay nhận init=%d media=%d)", relay.inits, relay.media)
	}

	_ = call.Hangup()
	ev := waitKind(t, events, EventEnded)
	if ev.Reason != ReasonHangup {
		t.Fatalf("lý do kết thúc %q", ev.Reason)
	}
	for _, p := range []string{zcall.PathRequestCall, zcall.PathRequest, zcall.PathAnswerAck, zcall.PathEndCall, zcall.PathLogEndCall} {
		if !sig.called(p) {
			t.Fatalf("thiếu lệnh %s", p)
		}
	}
	if len(mgr.Active()) != 0 {
		t.Fatal("cuộc gọi chưa được dọn")
	}
}

func TestIncomingRejectAndElsewhere(t *testing.T) {
	sig := &fakeSig{}
	events := make(chan Event, 16)
	mgr := NewManager(sig, Options{RingTimeout: 5 * time.Second}, func(e Event) { events <- e })
	mgr.HandleVoip(zcall.VoipEvent{Act: zcall.ActRequest, CallID: "1700000001", UIDFrom: "200", UIDN: "peer-long", Params: map[string]any{"session": testKey}})
	ev := waitKind(t, events, EventIncoming)
	if ev.Peer != "peer-long" || ev.Direction != DirectionIn {
		t.Fatalf("incoming: %+v", ev)
	}
	// Nick nghe máy trên điện thoại → web phải tắt chuông.
	mgr.HandleVoip(zcall.VoipEvent{Act: zcall.ActAnswer, CallID: "1700000001"})
	if ev := waitKind(t, events, EventEnded); ev.Reason != ReasonAnsweredElsewhere {
		t.Fatalf("reason %q", ev.Reason)
	}
	mgr.HandleVoip(zcall.VoipEvent{Act: zcall.ActRequest, CallID: "1700000002", UIDFrom: "200", UIDN: "peer-long"})
	waitKind(t, events, EventIncoming)
	_ = mgr.Get("1700000002").Reject()
	if ev := waitKind(t, events, EventEnded); ev.Reason != ReasonDeclined {
		t.Fatalf("reason %q", ev.Reason)
	}
	for i := 0; i < 50 && !sig.called(zcall.PathRingRing); i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if !sig.called(zcall.PathAnswer) || !sig.called(zcall.PathRingRing) {
		t.Fatal("thiếu ringring/answer")
	}
}

func waitKind(t *testing.T, ch <-chan Event, kind string) Event {
	t.Helper()
	deadline := time.After(8 * time.Second)
	for {
		select {
		case e := <-ch:
			if e.Kind == kind {
				return e
			}
			if e.Kind == EventEnded {
				t.Fatalf("kết thúc sớm khi chờ %s: %+v", kind, e)
			}
		case <-deadline:
			t.Fatalf("không thấy sự kiện %s", kind)
		}
	}
}

func TestVideoCallLoopback(t *testing.T) {
	relay := newFakeRelay(t)
	defer relay.conn.Close()
	api, closer, err := NewWebRTCAPI(MediaConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()
	events := make(chan Event, 32)
	sig := &fakeSig{relay: relay.addr()}
	mgr := NewManager(sig, Options{API: api, Logf: t.Logf, RingTimeout: 10 * time.Second}, func(e Event) { events <- e })

	browser, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer browser.Close()
	mic, _ := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 2}, "a", "mic")
	cam, _ := webrtc.NewTrackLocalStaticSample(webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: h264Fmtp}, "v", "cam")
	if _, err := browser.AddTrack(mic); err != nil {
		t.Fatal(err)
	}
	if _, err := browser.AddTrack(cam); err != nil {
		t.Fatal(err)
	}
	gotVideo := make(chan []byte, 8)
	browser.OnTrack(func(tr *webrtc.TrackRemote, _ *webrtc.RTPReceiver) {
		if tr.Kind() != webrtc.RTPCodecTypeVideo {
			for {
				if _, _, err := tr.ReadRTP(); err != nil {
					return
				}
			}
		}
		sb := samplebuilder.New(512, &codecs.H264Packet{}, 90000)
		for {
			p, _, err := tr.ReadRTP()
			if err != nil {
				return
			}
			sb.Push(p)
			for s := sb.Pop(); s != nil; s = sb.Pop() {
				gotVideo <- s.Data
			}
		}
	})
	offer, _ := browser.CreateOffer(nil)
	gather := webrtc.GatheringCompletePromise(browser)
	_ = browser.SetLocalDescription(offer)
	<-gather

	call, err := mgr.Dial("long-peer-uid", true)
	if err != nil {
		t.Fatal(err)
	}
	sig.onReq = func() {
		time.Sleep(100 * time.Millisecond)
		mgr.HandleVoip(zcall.VoipEvent{Act: zcall.ActAnswer, CallID: call.ID(), Params: map[string]any{"status": float64(0)}})
	}
	answer, err := call.Attach(browser.LocalDescription().SDP)
	if err != nil {
		t.Fatal(err)
	}
	if err := browser.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer}); err != nil {
		t.Fatal(err)
	}
	if ev := waitKind(t, events, EventConnected); !ev.Video {
		t.Fatal("sự kiện phải đánh dấu video")
	}

	// Khung chính lớn (bị cắt mảnh cả hai phía) + khung thường, lặp mỗi 40 ms.
	sps := []byte{0x67, 0x42, 0xe0, 0x1f, 0x8c, 0x8d, 0x40}
	pps := []byte{0x68, 0xce, 0x3c, 0x80}
	idr := make([]byte, 4000)
	idr[0] = 0x65
	for i := 1; i < len(idr); i++ {
		idr[i] = byte(i%250 + 1)
	}
	key := append(append(append(append(append(append([]byte{}, 0, 0, 0, 1), sps...), 0, 0, 0, 1), pps...), 0, 0, 0, 1), idr...)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		tk := time.NewTicker(40 * time.Millisecond)
		defer tk.Stop()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			case <-tk.C:
				_ = mic.WriteSample(media.Sample{Data: []byte{0xfc, 1}, Duration: 20 * time.Millisecond})
				frame := []byte{0, 0, 0, 1, 0x41, byte(i), 2, 3}
				if i%10 == 0 {
					frame = key
				}
				_ = cam.WriteSample(media.Sample{Data: frame, Duration: 40 * time.Millisecond})
			}
		}
	}()
	deadline := time.After(10 * time.Second)
	for {
		select {
		case f := <-gotVideo:
			if bytes.Contains(f, idr[:200]) && bytes.Contains(f, sps) {
				_ = call.Hangup()
				waitKind(t, events, EventEnded)
				return
			}
		case <-deadline:
			relay.mu.Lock()
			t.Fatalf("không nhận lại khung chính (relay nhận video=%d)", relay.video)
		}
	}
}
