package call

import (
	"encoding/binary"
	"encoding/json"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/thteam47/zago/zcall"
)

const (
	gSelf  = 466795960 // uid ngắn của nick (host)
	gPeer  = 2002      // uid ngắn của một thành viên
	gConv  = "559422071561687871"
	gLongA = "1199030532497728607"
)

var gKey = strings.Repeat("G", 30)

// fakeSFU: trả bắt tay init nhóm (25 byte), đếm gói điều khiển, phát âm thanh "noseq" của gPeer khi được bảo.
type fakeSFU struct {
	conn *net.UDPConn
	mu   sync.Mutex
	got  map[string]int
	from *net.UDPAddr
	sid  [4]byte
}

func newFakeSFU(t *testing.T) *fakeSFU {
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeSFU{conn: conn, got: map[string]int{}, sid: [4]byte{9, 8, 7, 6}}
	go f.loop()
	t.Cleanup(func() { _ = conn.Close() })
	return f
}

func (f *fakeSFU) count(k string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.got[k]
}

func (f *fakeSFU) loop() {
	buf := make([]byte, 4096)
	for {
		n, from, err := f.conn.ReadFromUDP(buf)
		if err != nil {
			return
		}
		p := buf[:n]
		f.mu.Lock()
		switch {
		case n > 30 && p[18] == 0x0b && p[20] == 0x04 && (p[1] == 0x7e || p[1] == 0x01):
			f.got["init"]++
			f.from = from
			rep := make([]byte, 25)
			rep[0], rep[1] = 0x02, p[1]
			copy(rep[10:14], p[10:14])
			copy(rep[14:18], f.sid[:])
			rep[18], rep[20] = 0x0c, 0x04
			_, _ = f.conn.WriteToUDP(rep, from)
		case n >= 21 && p[0] == 0x01 && p[1] == 0x01 && p[18] == 0x20:
			f.got["fwd20/"+string(rune('a'+p[20]))]++
		case n >= 21 && p[0] == 0x01 && p[1] == 0x01 && p[18] == 0x21:
			f.got["fwd21"]++
		case n > 30 && p[18] == 0x33:
			f.got["zavi"]++
		case p[0] == zcall.StreamAudio:
			f.got["audio"]++
		}
		f.mu.Unlock()
	}
}

// speak gửi n gói âm thanh noseq của gPeer (tiền tố 5 byte, loại 0x04 như SFU).
func (f *fakeSFU) speak(t *testing.T, n int) {
	s, _ := zcall.NewSRTP([]byte(gKey))
	pk := zcall.NewGroupAudioPacketizer(gPeer, 10, 0)
	f.mu.Lock()
	to := f.from
	f.mu.Unlock()
	for i := 0; i < n; i++ {
		pkt, roc := pk.Next([]byte{0x48, 0x11, 0x22, 0x33}, 320)
		enc, _ := s.ProtectNoSeq(pkt, roc)
		_, _ = f.conn.WriteToUDP(append([]byte{0x04, 1, 2, 3, 4}, enc...), to)
		time.Sleep(5 * time.Millisecond)
	}
}

type fakeGroupSig struct {
	mu    sync.Mutex
	calls []string
	body  map[string]map[string]any
	sfu   string
}

func (s *fakeGroupSig) IMEI() string { return "imei" }

func (s *fakeGroupSig) VoiceCall(path string, payload map[string]any) (map[string]any, error) {
	s.mu.Lock()
	s.calls = append(s.calls, path)
	s.body[path] = payload
	s.mu.Unlock()
	switch path {
	case zcall.PathGroupRequestCall:
		params, _ := json.Marshal(map[string]any{
			"callId": payload["callId"], "groupId": 718482615, "hostCall": gSelf, "interval": 3,
			"toId": []int{gPeer}, "noise": []string{gLongA},
			"callSetting": map[string]any{"servers": []any{map[string]any{"rtpaddr": s.sfu, "rtcpaddr": s.sfu}},
				"session": strings.Repeat("x", 120), "zrtcConfig": map[string]any{"srtpKey": gKey}},
		})
		return map[string]any{"error_code": 0, "data": map[string]any{"params": string(params)}}, nil
	case zcall.PathGroupPing:
		return map[string]any{"error_code": 0, "data": map[string]any{"status": 0}}, nil
	}
	return map[string]any{"error_code": 0}, nil
}

func (s *fakeGroupSig) has(path string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.calls {
		if c == path {
			return true
		}
	}
	return false
}

func waitFor(t *testing.T, what string, d time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("hết giờ chờ: %s", what)
}

func TestGroupDialFlow(t *testing.T) {
	sfu := newFakeSFU(t)
	sig := &fakeGroupSig{body: map[string]map[string]any{}, sfu: sfu.conn.LocalAddr().String()}
	var evMu sync.Mutex
	var events []Event
	m := NewManager(sig, Options{SelfLong: func() string { return "999999999999" }}, func(ev Event) {
		evMu.Lock()
		events = append(events, ev)
		evMu.Unlock()
	})
	g, err := m.DialGroup("g"+gConv, "Nhóm A", "", []string{gLongA, "999999999999", "1234567890123456789_0"}, false)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "12434 group/request", 5*time.Second, func() bool { return sig.has(zcall.PathGroupRequest) })
	sig.mu.Lock()
	req := sig.body[zcall.PathGroupRequest]
	rc := sig.body[zcall.PathGroupRequestCall]
	sig.mu.Unlock()
	if rc["groupId"] != gConv || !strings.Contains(rc["partners"].(string), gLongA) || strings.Contains(rc["partners"].(string), "999999999999") {
		t.Fatalf("12433 sai (phải bỏ tiền tố g và loại chính mình): %v", rc)
	}
	if !strings.Contains(req["data"].(string), `"rtpAddress":"`+sfu.conn.LocalAddr().String()+`"`) {
		t.Fatalf("12434 phải khai relay đã bắt tay: %v", req["data"])
	}
	if sfu.count("init") == 0 {
		t.Fatal("chưa gửi init nhóm")
	}
	waitFor(t, "0x0d + 0x21 + ping Zavi", 3*time.Second, func() bool {
		return sfu.count("fwd20/"+string(rune('a'+zcall.SubSubscribe))) > 0 && sfu.count("fwd21") >= 2 && sfu.count("zavi") > 0
	})
	waitFor(t, "khung im lặng đều đặn", 2*time.Second, func() bool { return sfu.count("audio") > 10 })

	// Thành viên nghe máy.
	m.HandleVoip(zcall.VoipEvent{Act: zcall.ActGroupAnswer, Data: map[string]any{"id": g.ID(), "fromId": gPeer}})
	waitFor(t, "connected", 2*time.Second, func() bool { return g.Snapshot().Kind == EventConnected })
	// Âm thanh noseq của thành viên đến được (tự nhận chế độ).
	sfu.speak(t, 8)
	waitFor(t, "chốt chế độ âm thanh", 2*time.Second, func() bool {
		ms := g.mediaSession()
		ms.rxMu.Lock()
		defer ms.rxMu.Unlock()
		st := ms.rx[gPeer]
		return st != nil && st.mode == 2
	})
	snap := g.Snapshot()
	var peer *GroupMemberView
	for i := range snap.Group.Members {
		if snap.Group.Members[i].Short == gPeer {
			peer = &snap.Group.Members[i]
		}
	}
	if peer == nil || peer.State != zcall.GroupConnected || peer.Long != gLongA {
		t.Fatalf("roster sai: %+v", snap.Group.Members)
	}
	waitFor(t, "ping 12097", 5*time.Second, func() bool { return sig.has(zcall.PathGroupPing) })

	_ = g.Hangup()
	if !sig.has(zcall.PathGroupEndCall) || !sig.has(zcall.PathGroupFinish) || sig.has(zcall.PathGroupCancel) {
		t.Fatalf("rời phòng phải 12438 + 12446: %v", sig.calls)
	}
	sig.mu.Lock()
	fin := sig.body[zcall.PathGroupFinish]
	sig.mu.Unlock()
	if fin["hostCall"] != uint32(gSelf) {
		t.Fatalf("12446 sai host: %v", fin)
	}
	if m.Session(g.ID()) != nil {
		t.Fatal("cuộc gọi phải được gỡ khỏi manager")
	}
	evMu.Lock()
	last := events[len(events)-1]
	evMu.Unlock()
	if last.Kind != EventEnded || last.Group == nil || last.Group.ConvID != gConv {
		t.Fatalf("sự kiện cuối sai: %+v", last)
	}
}

func TestGroupIncomingRejectSendsNothing(t *testing.T) {
	sig := &fakeGroupSig{body: map[string]map[string]any{}}
	var got []Event
	m := NewManager(sig, Options{}, func(ev Event) { got = append(got, ev) })
	data := `{"id":"1500000001","groupId":718482615,"groupNoiseId":"` + gConv + `","groupName":"Nhóm A","Dname":"Lan","hostCall":1001,"receiverId":2002,"callType":0,
	 "partnerInfo":[{"userId":1001,"name":"Lan","callState":3}],"callSetting":{"servers":[{"rtpaddr":"127.0.0.1|9"}],"session":"` + strings.Repeat("s", 60) + `"}}`
	ev, _ := zcall.ParseVoipContent(map[string]any{"act_type": "voip", "act": "group_request", "data": data})
	m.HandleVoip(ev)
	s := m.Session("1500000001")
	if s == nil || !s.IsGroup() || s.Direction() != DirectionIn {
		t.Fatal("phải có cuộc gọi nhóm đến")
	}
	if got[0].Kind != EventIncoming || got[0].Group.Name != "Nhóm A" || len(got[0].Group.Members) == 0 {
		t.Fatalf("sự kiện đến sai: %+v", got[0])
	}
	_ = s.Reject()
	if len(sig.calls) != 0 {
		t.Fatalf("từ chối nhóm không được gửi gì: %v", sig.calls)
	}
	// Đang bận → cuộc gọi nhóm khác bị bỏ qua; nghe ở máy khác → kết thúc.
	m.HandleVoip(ev)
	m.HandleVoip(zcall.VoipEvent{Act: zcall.ActGroupAnswer, Data: map[string]any{"id": "1500000001", "fromId": json.Number("2002")}})
	if m.Session("1500000001") != nil || got[len(got)-1].Reason != ReasonAnsweredElsewhere {
		t.Fatalf("nghe ở máy khác phải kết thúc: %+v", got[len(got)-1])
	}
	_ = binary.LittleEndian
}
