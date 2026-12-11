// zcall-dev — trang thử cuộc gọi Zalo chạy trên máy dev.
//
// Đăng nhập một nick THỬ bằng QR (phiên lưu ở ~/.zcall-dev/session.json, chỉ trên máy này),
// rồi gọi đi theo số điện thoại hoặc nghe cuộc gọi đến, âm thanh qua micro/loa của trình duyệt.
//
//	go run ./cmd/zcall-dev -addr 127.0.0.1:8790
package main

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	zago "github.com/thteam47/zago"
	"github.com/thteam47/zago/zcall"
	zalocall "github.com/thteam47/zalo-kit/call"
)

//go:embed page.html
var page []byte

const userAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

type savedSession struct {
	IMEI    string            `json:"imei"`
	Cookies map[string]string `json:"cookies"`
	UID     string            `json:"uid"`
	Name    string            `json:"name"`
}

type server struct {
	file string
	api  *zalocall.MediaConfig

	mu   sync.Mutex
	z    *zago.ZaloAPI
	sess savedSession
	mgr  *zalocall.Manager
	opts zalocall.Options

	subMu sync.Mutex
	subs  map[chan []byte]struct{}
	qrImg string
	qrErr string
}

func main() {
	addr := flag.String("addr", "127.0.0.1:8790", "địa chỉ trang thử")
	udp := flag.Int("udp", 0, "cổng UDP WebRTC (0 = ngẫu nhiên)")
	flag.Parse()
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, ".zcall-dev")
	_ = os.MkdirAll(dir, 0o700)

	api, closer, err := zalocall.NewWebRTCAPI(zalocall.MediaConfig{UDPPort: *udp})
	if err != nil {
		log.Fatal(err)
	}
	defer closer.Close()
	s := &server{file: filepath.Join(dir, "session.json"), subs: map[chan []byte]struct{}{}}
	s.opts = zalocall.Options{API: api, Logf: log.Printf}
	if b, err := os.ReadFile(s.file); err == nil && json.Unmarshal(b, &s.sess) == nil && len(s.sess.Cookies) > 0 {
		if err := s.start(); err != nil {
			log.Printf("phiên đã lưu không dùng được: %v — đăng nhập lại bằng QR", err)
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(page)
	})
	mux.HandleFunc("GET /api/state", s.handleState)
	mux.HandleFunc("POST /api/qr", s.handleQR)
	mux.HandleFunc("POST /api/logout", s.handleLogout)
	mux.HandleFunc("POST /api/lookup", s.handleLookup)
	mux.HandleFunc("POST /api/calls", s.handleDial)
	mux.HandleFunc("POST /api/calls/{id}/{action}", s.handleAction)
	mux.HandleFunc("GET /api/events", s.handleEvents)
	log.Printf("mở http://%s", *addr)
	log.Fatal(http.ListenAndServe(*addr, mux))
}

// start đăng nhập bằng phiên đã lưu, gắn bộ máy gọi và nghe socket.
func (s *server) start() error {
	z, err := zago.Zalo("", "", s.sess.IMEI, s.sess.Cookies, userAgent, false, zago.LoginAPI)
	if err != nil {
		return err
	}
	z.SetSession(s.sess.Cookies)
	if !z.IsLoggedIn() {
		if err := z.Login("", "", s.sess.IMEI, userAgent); err != nil {
			return err
		}
	}
	opts := s.opts
	opts.SelfShort = func() uint32 { return selfShort(z) }
	mgr := zalocall.NewManager(z, opts, s.broadcast)
	z.SetVoipListener(func(ev zcall.VoipEvent) {
		log.Printf("voip act=%s call=%s from=%s n=%s", ev.Act, ev.CallID, ev.UIDFrom, ev.UIDN)
		mgr.HandleVoip(ev)
	})
	go func() {
		for {
			err := z.Listen(false, 0)
			log.Printf("socket dừng: %v — nối lại sau 5 s", err)
			time.Sleep(5 * time.Second)
		}
	}()
	s.mu.Lock()
	s.z, s.mgr = z, mgr
	if s.sess.UID == "" {
		s.sess.UID = z.UID()
	}
	if s.sess.Name == "" {
		s.sess.Name = z.AccountName()
	}
	s.mu.Unlock()
	log.Printf("đã đăng nhập nick %s (%s)", s.sess.Name, s.sess.UID)
	return nil
}

func (s *server) handleState(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]any{"loggedIn": s.mgr != nil, "uid": s.sess.UID, "name": s.sess.Name, "qr": s.qrImg, "qrError": s.qrErr}
	if s.mgr != nil {
		var calls []zalocall.Event
		for _, c := range s.mgr.Active() {
			calls = append(calls, c.Snapshot())
		}
		out["calls"] = calls
	}
	writeJSON(w, out)
}

// handleQR sinh QR và chạy nền vòng chờ quét/xác nhận; trang tự hỏi lại /api/state.
func (s *server) handleQR(w http.ResponseWriter, _ *http.Request) {
	imei := newIMEI()
	z, err := zago.Zalo("", "", imei, nil, userAgent, false, zago.LoginAPI)
	if err != nil {
		httpErr(w, err)
		return
	}
	qr, err := z.AuthQRCode()
	if err != nil {
		httpErr(w, err)
		return
	}
	s.mu.Lock()
	s.qrImg, s.qrErr = "data:image/png;base64,"+base64.StdEncoding.EncodeToString(qr.ImageBytes), ""
	s.mu.Unlock()
	go func() {
		fail := func(e error) {
			s.mu.Lock()
			s.qrImg, s.qrErr = "", e.Error()
			s.mu.Unlock()
		}
		deadline := time.Now().Add(3 * time.Minute)
		scanned := false
		for time.Now().Before(deadline) {
			if !scanned {
				if res, err := z.CheckQRCodeScan(qr); err == nil && code(res) == 0 {
					scanned = true
				}
			}
			if scanned {
				res, err := z.CheckQRCodeConfirm(qr)
				if err != nil {
					fail(err)
					return
				}
				if code(res) == 0 {
					if _, err := z.CheckQRSession(qr); err != nil {
						fail(err)
						return
					}
					_, _ = z.FetchQRUserInfo(qr)
					cookies, err := z.QRCookies(qr)
					if err != nil || len(cookies) == 0 {
						fail(fmt.Errorf("không đọc được cookie phiên: %v", err))
						return
					}
					s.mu.Lock()
					s.sess = savedSession{IMEI: imei, Cookies: cookies, UID: z.UID(), Name: z.AccountName()}
					s.qrImg = ""
					b, _ := json.MarshalIndent(s.sess, "", " ")
					s.mu.Unlock()
					_ = os.WriteFile(s.file, b, 0o600)
					if err := s.start(); err != nil {
						fail(err)
					}
					return
				}
			}
			time.Sleep(2 * time.Second)
		}
		fail(fmt.Errorf("QR hết hạn"))
	}()
	writeJSON(w, map[string]any{"ok": true})
}

func (s *server) handleLogout(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	if s.mgr != nil {
		s.mgr.Close()
	}
	if s.z != nil {
		_ = s.z.StopListening()
	}
	s.z, s.mgr, s.sess = nil, nil, savedSession{}
	s.mu.Unlock()
	_ = os.Remove(s.file)
	writeJSON(w, map[string]any{"ok": true})
}

// handleLookup đổi số điện thoại → uid Zalo (người nhận cuộc gọi).
func (s *server) handleLookup(w http.ResponseWriter, r *http.Request) {
	var in struct{ Phone string }
	_ = json.NewDecoder(r.Body).Decode(&in)
	z := s.api0()
	if z == nil {
		httpErr(w, fmt.Errorf("chưa đăng nhập"))
		return
	}
	u, err := z.FetchPhoneNumber(strings.TrimSpace(in.Phone), "vi")
	if err != nil || u == nil {
		httpErr(w, fmt.Errorf("không tìm thấy số này trên Zalo: %v", err))
		return
	}
	writeJSON(w, u.ToMap())
}

func (s *server) handleDial(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Peer, Offer string
		Video       bool
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	mgr := s.manager()
	if mgr == nil {
		httpErr(w, fmt.Errorf("chưa đăng nhập"))
		return
	}
	c, err := mgr.Dial(strings.TrimSpace(in.Peer), in.Video)
	if err != nil {
		httpErr(w, err)
		return
	}
	answer, err := c.Attach(in.Offer)
	if err != nil {
		_ = c.Hangup()
		httpErr(w, err)
		return
	}
	writeJSON(w, map[string]any{"callId": c.ID(), "answer": answer})
}

func (s *server) handleAction(w http.ResponseWriter, r *http.Request) {
	mgr := s.manager()
	if mgr == nil {
		httpErr(w, fmt.Errorf("chưa đăng nhập"))
		return
	}
	c := mgr.Get(r.PathValue("id"))
	if c == nil {
		httpErr(w, fmt.Errorf("không có cuộc gọi này"))
		return
	}
	var err error
	out := map[string]any{"ok": true}
	switch r.PathValue("action") {
	case "attach":
		var in struct{ Offer string }
		_ = json.NewDecoder(r.Body).Decode(&in)
		var answer string
		answer, err = c.Attach(in.Offer)
		out["answer"] = answer
	case "accept":
		err = c.Accept()
	case "reject":
		err = c.Reject()
	case "hangup":
		err = c.Hangup()
	default:
		err = fmt.Errorf("thao tác không hợp lệ")
	}
	if err != nil {
		httpErr(w, err)
		return
	}
	writeJSON(w, out)
}

func (s *server) handleEvents(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "no flush", 500)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	ch := make(chan []byte, 16)
	s.subMu.Lock()
	s.subs[ch] = struct{}{}
	s.subMu.Unlock()
	defer func() {
		s.subMu.Lock()
		delete(s.subs, ch)
		s.subMu.Unlock()
	}()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case b := <-ch:
			fmt.Fprintf(w, "data: %s\n\n", b)
			fl.Flush()
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
			fl.Flush()
		}
	}
}

func (s *server) broadcast(ev zalocall.Event) {
	log.Printf("call %s %s %s %s", ev.CallID, ev.Kind, ev.Reason, ev.Error)
	b, _ := json.Marshal(ev)
	s.subMu.Lock()
	defer s.subMu.Unlock()
	for ch := range s.subs {
		select {
		case ch <- b:
		default:
		}
	}
}

func (s *server) manager() *zalocall.Manager {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mgr
}

func (s *server) api0() *zago.ZaloAPI {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.z
}

// selfShort lấy uid ngắn (profile.userId) của nick — cần cho cuộc gọi đến khi sự kiện không mang theo.
func selfShort(z *zago.ZaloAPI) uint32 {
	raw, err := z.FetchAccountInfo()
	if err != nil {
		return 0
	}
	b, _ := json.Marshal(raw)
	var any0 any
	_ = json.Unmarshal(b, &any0)
	var find func(v any) uint32
	find = func(v any) uint32 {
		switch t := v.(type) {
		case map[string]any:
			if x, ok := t["userId"]; ok {
				if n, err := strconv.ParseUint(fmt.Sprint(x), 10, 64); err == nil && n > 0 && n <= 0xffffffff {
					return uint32(n)
				}
			}
			for _, y := range t {
				if n := find(y); n != 0 {
					return n
				}
			}
		case []any:
			for _, y := range t {
				if n := find(y); n != 0 {
					return n
				}
			}
		}
		return 0
	}
	return find(any0)
}

func code(m map[string]any) int {
	if m == nil {
		return -1
	}
	for _, k := range []string{"error_code", "errorCode", "code"} {
		if v, ok := m[k]; ok {
			n, err := strconv.Atoi(fmt.Sprint(v))
			if err != nil {
				return -1
			}
			return n
		}
	}
	return -1
}

func newIMEI() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	uuid := h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
	sum := md5.Sum([]byte(userAgent))
	return uuid + "-" + hex.EncodeToString(sum[:])
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func httpErr(w http.ResponseWriter, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
}
