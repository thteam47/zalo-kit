package client

// Lấy lại tin lỡ lúc mất kết nối (khởi động lại dịch vụ, rớt mạng). Zalo giữ hai hàng chờ cho mỗi phiên: chat riêng và nhóm.
// Nối lại xong thì xin từng trang từ mốc lần trước; trang nào về là giao tin TRƯỚC rồi mới lưu mốc, nên chết giữa chừng thì
// lần sau xin lại (bên nhận khử trùng theo mã tin). Tin trực tiếp chỉ đẩy mốc khi hàng chờ đã bắt kịp — đẩy sớm là nhảy qua
// đoạn tin lỡ.

import (
	"context"
	"errors"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/thteam47/zago"
	"github.com/thteam47/zalo-kit/inbound"
)

// ReplayOptions bật lấy tin lỡ cho một nick.
type ReplayOptions struct {
	// Cursor / SaveCursor: mốc lưu bền theo hàng chờ (group = nhóm). Lưu "" = bỏ mốc.
	Cursor     func(group bool) string
	SaveCursor func(group bool, id string)
	// Wait: chờ chừng này rồi mới xin (mạng chập chờn nối lại liên tục thì không xin dồn). nil = xin ngay.
	Wait func() time.Duration
	// OnMessage: một tin lỡ (Replayed = true), cũ → mới. OnDone: xong một hàng chờ.
	OnMessage func(inbound.Message)
	OnDone    func(ReplayResult)
}

// ReplayResult: kết quả một hàng chờ.
type ReplayResult struct {
	Group    bool
	Pages    int
	Messages int
	// Evicted: Zalo báo hàng chờ đầy, phần cũ nhất đã mất.
	Evicted bool
	// Err: dừng giữa chừng (lần nối sau xin tiếp từ mốc). nil = đã bắt kịp.
	Err error
}

const (
	replayMaxPages  = 30
	replayTimeout   = 8 * time.Second
	replayFlush     = 5 * time.Second
	replayPagePause = 2 * time.Second
)

var (
	errReplayNoReply = errors.New("zalo-kit: Zalo không trả trang tin lỡ")
	errReplayStuck   = errors.New("zalo-kit: Zalo báo còn trang nhưng mốc không tiến")
	errReplayTooMany = errors.New("zalo-kit: quá nhiều trang tin lỡ, phần còn lại lấy ở lần nối sau")
)

// SetReplay bật lấy tin lỡ; gọi trước Listen. nil = tắt.
func (c *Client) SetReplay(opts *ReplayOptions) { c.replay = opts }

// replayer phục vụ MỘT lượt Listen (một kết nối).
type replayer struct {
	opts    *ReplayOptions
	request func(group, first bool, lastID string) error
	convert func(zago.ReplayPage) []inbound.Message
	pages   [2]chan zago.ReplayPage
	timeout time.Duration
	pause   func() time.Duration

	mu       sync.Mutex
	caughtUp [2]bool
	latest   [2]string
}

func newReplayer(opts *ReplayOptions, request func(group, first bool, lastID string) error,
	convert func(zago.ReplayPage) []inbound.Message) *replayer {
	return &replayer{opts: opts, request: request, convert: convert, timeout: replayTimeout,
		pages: [2]chan zago.ReplayPage{make(chan zago.ReplayPage, 4), make(chan zago.ReplayPage, 4)},
		pause: func() time.Duration { return replayPagePause + rand.N(2*time.Second) }}
}

func queueIndex(group bool) int {
	if group {
		return 1
	}
	return 0
}

// receive nhận trang từ vòng đọc socket. Không bao giờ chặn vòng đó: trang thừa thì bỏ, mốc chưa tiến nên lần sau xin lại.
func (r *replayer) receive(page zago.ReplayPage) {
	select {
	case r.pages[queueIndex(page.Group)] <- page:
	default:
	}
}

// live: tin trực tiếp vừa tới.
func (r *replayer) live(m inbound.Message) {
	if m.ID == "" || m.Type == inbound.MessageReaction || m.Type == inbound.MessageDeletion {
		return
	}
	i := queueIndex(m.ThreadType == inbound.ThreadGroup)
	r.mu.Lock()
	if r.caughtUp[i] {
		r.latest[i] = m.ID
	}
	r.mu.Unlock()
}

func (r *replayer) flush() {
	r.mu.Lock()
	latest := r.latest
	r.latest = [2]string{}
	r.mu.Unlock()
	for i, id := range latest {
		if id != "" {
			r.opts.SaveCursor(i == 1, id)
		}
	}
}

// run xin hai hàng chờ rồi giữ mốc theo tin trực tiếp tới khi kết nối đóng.
func (r *replayer) run(ctx context.Context) {
	defer r.flush()
	if r.opts.Wait != nil && !sleepCtx(ctx, r.opts.Wait()) {
		return
	}
	for _, group := range []bool{false, true} {
		if group && !sleepCtx(ctx, r.pause()) {
			return
		}
		result := r.queue(ctx, group)
		if ctx.Err() != nil {
			return
		}
		if r.opts.OnDone != nil {
			r.opts.OnDone(result)
		}
	}
	ticker := time.NewTicker(replayFlush)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			r.flush()
		}
	}
}

func (r *replayer) queue(ctx context.Context, group bool) ReplayResult {
	out := ReplayResult{Group: group}
	i := queueIndex(group)
	last := r.opts.Cursor(group)
	for first := true; ; first = false {
		if out.Pages >= replayMaxPages {
			out.Err = errReplayTooMany
			return out
		}
		if err := r.request(group, first, last); err != nil {
			out.Err = err
			return out
		}
		var page zago.ReplayPage
		select {
		case page = <-r.pages[i]:
		case <-ctx.Done():
			out.Err = ctx.Err()
			return out
		case <-time.After(r.timeout):
			if first && last != "" {
				r.opts.SaveCursor(group, "") // Zalo không nhận mốc này nữa: lần sau xin từ đầu hàng chờ
			}
			out.Err = errReplayNoReply
			return out
		}
		if page.Err != nil {
			out.Err = page.Err
			return out
		}
		out.Pages++
		out.Evicted = out.Evicted || page.Evicted
		for _, m := range r.convert(page) {
			m.Replayed = true
			r.opts.OnMessage(m)
			out.Messages++
		}
		if ctx.Err() != nil { // chưa chắc tin đã tới nơi → giữ mốc cũ
			out.Err = ctx.Err()
			return out
		}
		next := page.LastActionID
		if next != "" {
			r.opts.SaveCursor(group, next)
		}
		if !page.More {
			r.mu.Lock()
			r.caughtUp[i] = true
			r.mu.Unlock()
			return out
		}
		if next == "" || next == last {
			out.Err = errReplayStuck
			return out
		}
		last = next
		if !sleepCtx(ctx, r.pause()) {
			out.Err = ctx.Err()
			return out
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
