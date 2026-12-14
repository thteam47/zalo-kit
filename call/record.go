package call

import (
	"bufio"
	"encoding/binary"
	"errors"
	"math/rand/v2"
	"os"
	"sync"
	"time"
)

// Ghi âm cuộc gọi 1-1 — không giải mã, không mã hoá lại.
//
// Gói Opus của hai bên được xếp lên CÙNG một trục thời gian 20 ms rồi ghi ra một tệp
// Ogg Opus HAI KÊNH theo chuẩn đa luồng (RFC 7845, channel mapping family 1): luồng 0
// là đối phương (gói đến từ Zalo) ở kênh trái, luồng 1 là mình (micro trình duyệt) ở
// kênh phải. Mỗi gói Ogg = một khung 20 ms của cả hai luồng; luồng nào khe đó không
// có gói (im lặng / DTX / mất gói) thì điền khung im lặng CELT 20 ms.
//
// Vì sao không trộn thành một kênh: trộn cần giải mã Opus (libopus, phải CGO) hoặc
// ffmpeg trong image — cả hai đều không có ở bản build hiện tại. Tách hai kênh lại có
// lợi: chuyển giọng nói thành chữ sau này biết ngay câu nào của ai. Trình phát web tự
// gộp hai kênh về một khi phát.

// RecordingOptions — bật ghi âm cuộc gọi 1-1 (nil = không ghi).
type RecordingOptions struct {
	// Dir: thư mục ghi tệp tạm (rỗng = os.TempDir()). Ứng dụng tự xoá tệp sau khi xử lý xong.
	Dir string
	// OnDone nhận bản ghi khi cuộc gọi kết thúc (gọi trên goroutine riêng). Bản ghi rỗng
	// (chưa nối âm thanh) thì không gọi.
	OnDone func(Recording)
	// MaxDuration: trần độ dài một bản ghi (mặc định 3 giờ); quá trần thì ngừng ghi, cuộc gọi vẫn tiếp.
	MaxDuration time.Duration
}

// Recording — một bản ghi âm đã đóng tệp.
type Recording struct {
	CallID    string
	Direction string // in | out
	Video     bool
	Peer      string // uid dài của đối phương
	PeerName  string
	StartedAt time.Time // lúc nối âm thanh
	EndedAt   time.Time
	Duration  time.Duration
	Path      string // tệp .ogg (Ogg Opus 2 kênh: trái = đối phương, phải = mình)
	Bytes     int64
	// RemotePackets / LocalPackets: số gói thật đã ghi mỗi bên (0 = bên đó im suốt — hữu ích khi dò lỗi).
	RemotePackets int
	LocalPackets  int
}

// MIME của tệp ghi âm.
const RecordingMIME = "audio/ogg"

const (
	recSlot      = 20 * time.Millisecond
	recSlotS48   = 960 // 20 ms ở 48 kHz
	recPreSkip   = 312
	recLag       = 25 // giữ 25 khe (0,5 s) chờ gói đến trễ trước khi ghi
	recPageSlots = 50 // ~1 s mỗi trang Ogg
	recStreams   = 2
	recRemote    = 0
	recLocal     = 1
)

// silenceFrame: khung CELT FB 20 ms mono im lặng (TOC 0xf8, mã 0).
var silenceFrame = []byte{0xf8, 0xff, 0xfe}

type recStream struct {
	based   bool
	slot0   int64
	ts0     uint32
	clockTS int64 // số đơn vị timestamp cho 20 ms
	packets int
}

type recorder struct {
	mu      sync.Mutex
	start   time.Time
	maxSlot int64
	f       *os.File
	w       *bufio.Writer
	ogg     *oggWriter
	streams [recStreams]recStream
	pending map[int64]*[recStreams][]byte
	next    int64 // khe kế tiếp sẽ ghi
	highest int64 // khe lớn nhất đã nhận (-1 = chưa có)
	closed  bool
	full    bool
	odd     int // gói không ghép được (độ dài khác 20 ms…) — thay bằng im lặng
}

func newRecorder(dir string, maxDur time.Duration) (*recorder, error) {
	if maxDur <= 0 {
		maxDur = 3 * time.Hour
	}
	f, err := os.CreateTemp(dir, "zalocall-*.ogg")
	if err != nil {
		return nil, err
	}
	r := &recorder{start: time.Now(), maxSlot: int64(maxDur / recSlot), f: f, w: bufio.NewWriterSize(f, 64<<10),
		pending: map[int64]*[recStreams][]byte{}, highest: -1}
	r.streams[recRemote].clockTS = 320 // Zalo: 16 kHz
	r.streams[recLocal].clockTS = 960  // WebRTC: 48 kHz
	r.ogg = newOggWriter(r.w, rand.Uint32())
	if err = r.ogg.writeHeaders(); err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return nil, err
	}
	return r, nil
}

// add nhận một gói Opus của luồng s kèm timestamp RTP (đơn vị theo đồng hồ của luồng).
func (r *recorder) add(s int, payload []byte, ts uint32) {
	if r == nil || len(payload) == 0 {
		return
	}
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.full {
		return
	}
	st := &r.streams[s]
	arrival := int64(now.Sub(r.start) / recSlot)
	slot := arrival
	if st.based {
		slot = st.slot0 + divRound(int64(int32(ts-st.ts0)), st.clockTS)
		// Timestamp nhảy (bên kia khởi động lại luồng…) → lệch xa giờ đến thì neo lại.
		if d := slot - arrival; d > 100 || d < -100 {
			slot = arrival
			st.slot0, st.ts0 = arrival, ts
		}
	} else {
		st.based, st.slot0, st.ts0 = true, arrival, ts
	}
	if slot < r.next {
		return // đến quá trễ — khe đã ghi
	}
	if slot >= r.maxSlot {
		r.full = true
		return
	}
	cell := r.pending[slot]
	if cell == nil {
		cell = &[recStreams][]byte{}
		r.pending[slot] = cell
	}
	if cell[s] != nil {
		return // trùng
	}
	if opusDuration48(payload) != recSlotS48 || (s != recStreams-1 && selfDelimit(payload) == nil) {
		r.odd++
		return // để trống → im lặng
	}
	cell[s] = append([]byte(nil), payload...)
	st.packets++
	if slot > r.highest {
		r.highest = slot
	}
	r.flushLocked(r.highest - recLag)
}

// flushLocked ghi mọi khe < upto.
func (r *recorder) flushLocked(upto int64) {
	for r.next < upto {
		cell := r.pending[r.next]
		delete(r.pending, r.next)
		pkt := make([]byte, 0, 160)
		for s := 0; s < recStreams; s++ {
			var frame []byte
			if cell != nil {
				frame = cell[s]
			}
			if frame == nil {
				frame = silenceFrame
			}
			if s < recStreams-1 {
				frame = selfDelimit(frame)
			}
			pkt = append(pkt, frame...)
		}
		r.next++
		r.ogg.addPacket(pkt, uint64(r.next)*recSlotS48)
		if r.ogg.segments() >= recPageSlots {
			_ = r.ogg.flushPage(false)
		}
	}
}

// close ghi nốt các khe còn chờ, đóng tệp. Trả độ dài và số byte; chưa có gói nào thì xoá tệp, trả lỗi.
func (r *recorder) close() (time.Duration, int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return 0, 0, errors.New("recorder closed")
	}
	r.closed = true
	if r.highest >= 0 {
		r.flushLocked(r.highest + 1)
	}
	err := r.ogg.flushPage(true)
	if e := r.w.Flush(); err == nil {
		err = e
	}
	if e := r.f.Close(); err == nil {
		err = e
	}
	if err == nil && r.highest < 0 {
		err = errors.New("không có âm thanh")
	}
	if err != nil {
		_ = os.Remove(r.f.Name())
		return 0, 0, err
	}
	info, statErr := os.Stat(r.f.Name())
	if statErr != nil {
		return 0, 0, statErr
	}
	return time.Duration(r.next) * recSlot, info.Size(), nil
}

func (r *recorder) discard() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.closed {
		r.closed = true
		_ = r.f.Close()
	}
	_ = os.Remove(r.f.Name())
}

func divRound(a, b int64) int64 {
	if a >= 0 {
		return (a + b/2) / b
	}
	return -((-a + b/2) / b)
}

// ---------------------------------------------------------------- Opus

// opusDuration48 — độ dài gói Opus (số mẫu ở 48 kHz) đọc từ TOC; 0 = gói hỏng.
func opusDuration48(p []byte) int {
	if len(p) == 0 {
		return 0
	}
	toc := p[0]
	cfg := int(toc >> 3)
	var frame int // mẫu 48 kHz một khung
	switch {
	case cfg < 12: // SILK 10/20/40/60 ms
		frame = []int{480, 960, 1920, 2880}[cfg&3]
	case cfg < 16: // Hybrid 10/20 ms
		frame = []int{480, 960}[cfg&1]
	default: // CELT 2.5/5/10/20 ms
		frame = []int{120, 240, 480, 960}[cfg&3]
	}
	switch toc & 3 {
	case 0:
		return frame
	case 1, 2:
		return 2 * frame
	default:
		if len(p) < 2 {
			return 0
		}
		return int(p[1]&0x3f) * frame
	}
}

// opusLen ghi độ dài khung theo cách mã hoá của Opus (1–2 byte).
func opusLen(n int) []byte {
	if n < 252 {
		return []byte{byte(n)}
	}
	b0 := 252 + (n & 3)
	return []byte{byte(b0), byte((n - b0) >> 2)}
}

// readOpusLen đọc độ dài khung; trả (độ dài, số byte đã đọc).
func readOpusLen(p []byte) (int, int) {
	if len(p) == 0 {
		return 0, 0
	}
	if p[0] < 252 {
		return int(p[0]), 1
	}
	if len(p) < 2 {
		return 0, 0
	}
	return int(p[0]) + 4*int(p[1]), 2
}

// selfDelimit đổi gói Opus sang dạng tự giới hạn (RFC 6716 phụ lục B) — bắt buộc cho
// mọi luồng trừ luồng cuối trong gói đa luồng. Chỉ hỗ trợ mã 0/1/2; còn lại trả nil.
func selfDelimit(p []byte) []byte {
	if len(p) == 0 {
		return nil
	}
	toc := p[0]
	body := p[1:]
	switch toc & 3 {
	case 0:
		out := append([]byte{toc}, opusLen(len(body))...)
		return append(out, body...)
	case 1:
		if len(body)%2 != 0 {
			return nil
		}
		out := append([]byte{toc}, opusLen(len(body)/2)...)
		return append(out, body...)
	case 2:
		n1, k := readOpusLen(body)
		if k == 0 || n1 > len(body)-k {
			return nil
		}
		n2 := len(body) - k - n1
		out := append([]byte{toc}, body[:k]...)
		out = append(out, opusLen(n2)...)
		return append(out, body[k:]...)
	}
	return nil
}

// ---------------------------------------------------------------- Ogg

type oggWriter struct {
	w       *bufio.Writer
	serial  uint32
	seq     uint32
	segs    []byte
	data    []byte
	granule uint64
	err     error
}

func newOggWriter(w *bufio.Writer, serial uint32) *oggWriter {
	return &oggWriter{w: w, serial: serial}
}

func (o *oggWriter) writeHeaders() error {
	head := []byte("OpusHead")
	head = append(head, 1, recStreams)
	head = binary.LittleEndian.AppendUint16(head, recPreSkip)
	head = binary.LittleEndian.AppendUint32(head, 48000)
	head = binary.LittleEndian.AppendUint16(head, 0) // gain
	head = append(head, 1, recStreams, 0)            // family 1, 2 luồng, 0 cặp
	for i := 0; i < recStreams; i++ {
		head = append(head, byte(i))
	}
	o.addPacket(head, 0)
	if err := o.writePage(0x02); err != nil {
		return err
	}
	vendor := "zalo-kit"
	tags := []byte("OpusTags")
	tags = binary.LittleEndian.AppendUint32(tags, uint32(len(vendor)))
	tags = append(tags, vendor...)
	tags = binary.LittleEndian.AppendUint32(tags, 0)
	o.addPacket(tags, 0)
	return o.writePage(0)
}

func (o *oggWriter) segments() int { return len(o.segs) }

// addPacket thêm một gói vào trang hiện tại; granule = mẫu tích luỹ tới hết gói.
func (o *oggWriter) addPacket(p []byte, granule uint64) {
	n := len(p)
	for n >= 255 {
		o.segs = append(o.segs, 255)
		n -= 255
	}
	o.segs = append(o.segs, byte(n))
	o.data = append(o.data, p...)
	o.granule = granule
	// Trang tối đa 255 đoạn: gói quá to thì ghi trang ngay.
	if len(o.segs) > 200 {
		_ = o.flushPage(false)
	}
}

func (o *oggWriter) flushPage(last bool) error {
	if len(o.segs) == 0 && !last {
		return nil
	}
	var flags byte
	if last {
		flags = 0x04
	}
	return o.writePage(flags)
}

func (o *oggWriter) writePage(flags byte) error {
	if o.err != nil {
		return o.err
	}
	h := make([]byte, 27, 27+len(o.segs))
	copy(h, "OggS")
	h[5] = flags
	binary.LittleEndian.PutUint64(h[6:], o.granule)
	binary.LittleEndian.PutUint32(h[14:], o.serial)
	binary.LittleEndian.PutUint32(h[18:], o.seq)
	h[26] = byte(len(o.segs))
	h = append(h, o.segs...)
	crc := oggCRC(0, h)
	crc = oggCRC(crc, o.data)
	binary.LittleEndian.PutUint32(h[22:], crc)
	if _, err := o.w.Write(h); err != nil {
		o.err = err
		return err
	}
	if _, err := o.w.Write(o.data); err != nil {
		o.err = err
		return err
	}
	o.seq++
	o.segs, o.data = o.segs[:0], o.data[:0]
	return nil
}

var oggTable = func() (t [256]uint32) {
	for i := range t {
		r := uint32(i) << 24
		for j := 0; j < 8; j++ {
			if r&0x80000000 != 0 {
				r = r<<1 ^ 0x04c11db7
			} else {
				r <<= 1
			}
		}
		t[i] = r
	}
	return
}()

func oggCRC(crc uint32, p []byte) uint32 {
	for _, b := range p {
		crc = crc<<8 ^ oggTable[byte(crc>>24)^b]
	}
	return crc
}
