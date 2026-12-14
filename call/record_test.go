package call

import (
	"bytes"
	"encoding/binary"
	"os"
	"testing"
	"time"
)

func TestOpusDuration48(t *testing.T) {
	cases := map[string]struct {
		p    []byte
		want int
	}{
		"celt20":      {[]byte{0xf8, 0xff, 0xfe}, 960},
		"silkwb20":    {[]byte{0x48, 1, 2}, 960},
		"silk60":      {[]byte{0x18, 1}, 2880},
		"hybrid10x2":  {[]byte{0x61, 1, 2}, 960},
		"celt20code3": {[]byte{0xfb, 0x03, 1}, 2880},
	}
	for name, c := range cases {
		if got := opusDuration48(c.p); got != c.want {
			t.Errorf("%s: %d, muốn %d", name, got, c.want)
		}
	}
}

func TestSelfDelimit(t *testing.T) {
	if got := selfDelimit([]byte{0xf8, 0xff, 0xfe}); !bytes.Equal(got, []byte{0xf8, 2, 0xff, 0xfe}) {
		t.Fatalf("mã 0: % x", got)
	}
	big := append([]byte{0x48}, make([]byte, 300)...)
	got := selfDelimit(big)
	if n, k := readOpusLen(got[1:]); n != 300 || k != 2 || len(got) != 1+2+300 {
		t.Fatalf("mã 0 dài: n=%d k=%d len=%d", n, k, len(got))
	}
	// mã 2: khung 1 dài 3, khung 2 dài 2 → thêm độ dài khung 2.
	if got := selfDelimit([]byte{0x4a, 3, 1, 1, 1, 9, 9}); !bytes.Equal(got, []byte{0x4a, 3, 2, 1, 1, 1, 9, 9}) {
		t.Fatalf("mã 2: % x", got)
	}
	if selfDelimit([]byte{0xfb, 1, 1}) != nil {
		t.Fatal("mã 3 phải trả nil")
	}
}

// readOgg tách gói + cờ trang từ tệp Ogg (đủ cho kiểm tra).
func readOgg(t *testing.T, b []byte) (packets [][]byte, lastGranule uint64, eos bool) {
	t.Helper()
	var cur []byte
	for len(b) > 0 {
		if len(b) < 27 || string(b[:4]) != "OggS" {
			t.Fatalf("trang hỏng")
		}
		h := append([]byte(nil), b[:27+int(b[26])]...)
		crc := binary.LittleEndian.Uint32(h[22:])
		binary.LittleEndian.PutUint32(h[22:], 0)
		nseg := int(b[26])
		segs := b[27 : 27+nseg]
		size := 0
		for _, s := range segs {
			size += int(s)
		}
		data := b[27+nseg : 27+nseg+size]
		if oggCRC(oggCRC(0, h), data) != crc {
			t.Fatalf("sai CRC trang")
		}
		lastGranule = binary.LittleEndian.Uint64(b[6:])
		eos = b[5]&0x04 != 0
		off := 0
		for _, s := range segs {
			cur = append(cur, data[off:off+int(s)]...)
			off += int(s)
			if s < 255 {
				packets = append(packets, cur)
				cur = nil
			}
		}
		b = b[27+nseg+size:]
	}
	return
}

func TestRecorderTimeline(t *testing.T) {
	r, err := newRecorder(t.TempDir(), 0)
	if err != nil {
		t.Fatal(err)
	}
	remote := []byte{0x48, 0xAA, 0xBB} // SILK WB 20 ms
	local := []byte{0xf8, 0x11, 0x22}
	// Khách nói 100 khung liền, mình nói 50 khung đầu rồi im (DTX) 30 khung, nói tiếp 20 khung.
	// (đưa xen kẽ theo thời gian như khi chạy thật)
	for i := 0; i < 100; i++ {
		r.add(recRemote, remote, uint32(1000+i*320))
		if i < 50 || i >= 80 {
			r.add(recLocal, local, uint32(5000+i*960))
		}
	}
	r.add(recLocal, local, uint32(5000+10*960))             // trùng → bỏ
	r.add(recRemote, []byte{0x18, 1}, uint32(1000+100*320)) // 60 ms → bỏ
	dur, size, err := r.close()
	if err != nil {
		t.Fatal(err)
	}
	if dur != 100*recSlot {
		t.Fatalf("độ dài %s", dur)
	}
	b, _ := os.ReadFile(r.f.Name())
	if int64(len(b)) != size {
		t.Fatalf("cỡ tệp %d ≠ %d", len(b), size)
	}
	pkts, gran, eos := readOgg(t, b)
	if !eos || gran != 100*recSlotS48 {
		t.Fatalf("eos=%v granule=%d", eos, gran)
	}
	if string(pkts[0][:8]) != "OpusHead" || pkts[0][9] != 2 || pkts[0][18] != 1 || string(pkts[1][:8]) != "OpusTags" {
		t.Fatalf("đầu tệp sai")
	}
	audio := pkts[2:]
	if len(audio) != 100 {
		t.Fatalf("%d gói âm thanh", len(audio))
	}
	withLocal := 0
	for i, p := range audio {
		// luồng 0 tự giới hạn: TOC + độ dài 2 + 2 byte
		if !bytes.Equal(p[:4], []byte{0x48, 2, 0xAA, 0xBB}) {
			t.Fatalf("gói %d luồng khách: % x", i, p[:4])
		}
		if bytes.Equal(p[4:], local) {
			withLocal++
		} else if !bytes.Equal(p[4:], silenceFrame) {
			t.Fatalf("gói %d luồng mình: % x", i, p[4:])
		}
	}
	if withLocal != 70 {
		t.Fatalf("luồng mình có %d khung, muốn 70", withLocal)
	}
	if r.odd != 1 {
		t.Fatalf("odd=%d", r.odd)
	}
	os.Remove(r.f.Name())
}

func TestRecorderEmptyRemovesFile(t *testing.T) {
	r, err := newRecorder(t.TempDir(), time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.close(); err == nil {
		t.Fatal("bản ghi rỗng phải báo lỗi")
	}
	if _, err := os.Stat(r.f.Name()); !os.IsNotExist(err) {
		t.Fatal("tệp rỗng phải bị xoá")
	}
}
