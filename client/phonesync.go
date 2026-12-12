package client

// Đồng bộ lịch sử tin từ ĐIỆN THOẠI chủ nick (Zalo "transfer-sync-v2"): tin 1-1 không nằm trên máy chủ
// Zalo, chỉ có trên điện thoại → phải xin điện thoại gửi sang (mã hoá đầu-cuối).
//
// Luồng: 590 "conversation" → chủ nick bấm Đồng ý trên điện thoại → lô metadata (lập khoá phiên) + lô
// danh sách hội thoại → 591 → 590 "message" theo từng nhóm ≤ 28 hội thoại (mỗi nhóm một syncId + ek
// mới) → lô tin → chuẩn hoá ra inbound.Message → OnMessages. Xem za-go phonesync.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/thteam47/zago"
	"github.com/thteam47/zago/phonesync"
	"github.com/thteam47/zalo-kit/inbound"
)

// PhoneSyncOptions — tham số một lượt đồng bộ từ điện thoại.
type PhoneSyncOptions struct {
	// IdentityKey: khoá ik LƯU BỀN của nick (lần đầu để trống → sinh mới, lấy lại ở PhoneSyncResult.IdentityKey
	// để lưu; đổi ik mỗi lần thì điện thoại coi là thiết bị lạ).
	IdentityKey *phonesync.Keypair
	DeviceName  string // tên máy hiện trên điện thoại
	TempKey     string // dkey lúc đăng nhập QR (nếu có) — điện thoại có thể bỏ bước xác nhận
	// Since: chỉ xin tin từ mốc này (0 = toàn bộ lịch sử).
	Since time.Time
	// MaxConversations: số hội thoại gần nhất (0 = 250).
	MaxConversations int
	// Scope: "all" | "direct" | "group".
	Scope string
	// OnProgress: tiến độ (gọi tuần tự, không được chặn lâu).
	OnProgress func(PhoneSyncProgress)
	// OnMessages: tin của một hội thoại (cũ → mới). Trả lỗi = dừng lượt đồng bộ.
	OnMessages func(threadID string, group bool, msgs []inbound.Message) error
	HTTP       *http.Client
}

// PhoneSyncProgress — tiến độ báo ra ngoài.
type PhoneSyncProgress struct {
	Phase         string `json:"phase"`  // waiting | conversations | messages | done
	Status        int    `json:"status"` // transfer_status cuối của điện thoại (3 chờ xác nhận, 4 chuẩn bị, 5 đang gửi…)
	Conversations int    `json:"conversations"`
	ConvDone      int    `json:"convDone"`
	Messages      int    `json:"messages"`
	Chunks        int    `json:"chunks"`
	ChunksDone    int    `json:"chunksDone"`
}

// PhoneSyncResult — kết quả một lượt.
type PhoneSyncResult struct {
	PhoneSyncProgress
	IdentityKey phonesync.Keypair
	Partial     bool // dừng giữa chừng nhưng đã nhập phần đã nhận
}

// Lỗi đồng bộ từ điện thoại.
var (
	ErrPhoneNoResponse  = errors.New("zalo-kit: điện thoại không phản hồi (mở Zalo trên điện thoại và bấm Đồng ý)")
	ErrPhoneRejected    = errors.New("zalo-kit: điện thoại từ chối đồng bộ")
	ErrPhoneCancelled   = errors.New("zalo-kit: đã huỷ đồng bộ trên điện thoại")
	ErrPhoneBusy        = errors.New("zalo-kit: điện thoại đang bận")
	ErrPhoneStorageFull = errors.New("zalo-kit: điện thoại hết dung lượng")
	ErrPhoneLoggedOut   = errors.New("zalo-kit: Zalo trên điện thoại đã đăng xuất")
	ErrSocketNotReady   = errors.New("zalo-kit: socket nick chưa sẵn sàng (đang tắt nghe tin?)")
)

const (
	syncChunkQueries = 28
	syncMaxOpen      = 2
	syncWatchdog     = 5 * time.Second
	syncWakeEvery    = 45 * time.Second
	syncMetaWait     = 30 * time.Second
)

type syncBatch struct {
	ev   phonesync.Event
	blob []byte
	at   time.Time
}

type syncSession struct {
	id       string
	ek       phonesync.Keypair
	rec      *phonesync.SessionRecord
	queries  []phonesync.Query
	waiting  []syncBatch // lô tin đến trước metadata
	seen     map[int]bool
	last     int
	done     bool
	released bool
	lastAt   time.Time
	wakeAt   time.Time
	wakes    int
	firstAt  time.Time
}

func (s *syncSession) complete() bool {
	if s.last < 0 || s.rec == nil {
		return false
	}
	for i := 0; i <= s.last; i++ {
		if !s.seen[i] {
			return false
		}
	}
	return true
}

type phoneSync struct {
	c      *Client
	api    *zago.ZaloAPI
	opt    PhoneSyncOptions
	ik     phonesync.Keypair
	ussidx int
	reqN   int
	prog   PhoneSyncProgress
	status int

	events chan phonesync.Event
	sess   map[string]*syncSession
	convs  []phonesync.Conversation
	gidMu  sync.Mutex
	gid    map[string]string // globalId → uid
	self   string
}

// RunPhoneSync chạy một lượt đồng bộ từ điện thoại (chặn tới khi xong / lỗi / ctx huỷ).
func (c *Client) RunPhoneSync(ctx context.Context, opt PhoneSyncOptions) (PhoneSyncResult, error) {
	if c == nil || c.api == nil {
		return PhoneSyncResult{}, errors.New("zalo-kit: client chưa sẵn sàng")
	}
	if !c.api.SocketReady() {
		return PhoneSyncResult{}, ErrSocketNotReady
	}
	if opt.MaxConversations <= 0 {
		opt.MaxConversations = 250
	}
	if strings.TrimSpace(opt.DeviceName) == "" {
		opt.DeviceName = "TapKOC"
	}
	ps := &phoneSync{c: c, api: c.api, opt: opt, events: make(chan phonesync.Event, 1024),
		sess: map[string]*syncSession{}, gid: map[string]string{}, self: c.api.UserID()}
	if opt.IdentityKey != nil && opt.IdentityKey.Priv != ([32]byte{}) {
		ps.ik = *opt.IdentityKey
	} else {
		k, err := phonesync.GenerateKeypair()
		if err != nil {
			return PhoneSyncResult{}, err
		}
		ps.ik = k
	}
	c.api.SetPhoneSyncListener(func(act string, data any) {
		ev := phonesync.ParseEvent(act, data)
		select {
		case ps.events <- ev:
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
		}
	})
	defer c.api.SetPhoneSyncListener(nil)
	err := ps.run(ctx)
	res := PhoneSyncResult{PhoneSyncProgress: ps.prog, IdentityKey: ps.ik}
	if err != nil && ps.prog.Messages > 0 {
		res.Partial = true
	}
	return res, err
}

func (ps *phoneSync) report(phase string) {
	if phase != "" {
		ps.prog.Phase = phase
	}
	ps.prog.Status = ps.status
	if ps.opt.OnProgress != nil {
		ps.opt.OnProgress(ps.prog)
	}
}

func (ps *phoneSync) send(cmd uint16, body []byte) error {
	return ps.api.SendSocketCmd(cmd, 0, body)
}

func (ps *phoneSync) nextReq(prefix string) string {
	ps.reqN++
	return fmt.Sprintf("%s_%d", prefix, ps.reqN)
}

func (ps *phoneSync) openSession(kind string, priority int, queries []phonesync.Query, tempKey string) (*syncSession, error) {
	ek, err := phonesync.GenerateKeypair()
	if err != nil {
		return nil, err
	}
	s := &syncSession{id: phonesync.RandomSyncID(), ek: ek, queries: queries, seen: map[int]bool{}, last: -1,
		lastAt: time.Now(), firstAt: time.Now()}
	body := phonesync.RequestBody(phonesync.RequestInput{SyncID: s.id, EK: ek, IK: ps.ik, TempKey: tempKey,
		DeviceName: ps.opt.DeviceName, Type: kind, Priority: priority, Queries: queries, USSIdx: ps.ussidx,
		ReqID: ps.nextReq("req_sync")})
	ps.ussidx++
	if err := ps.send(phonesync.CmdRequest, body); err != nil {
		return nil, fmt.Errorf("zalo-kit: gửi lệnh đồng bộ: %w", err)
	}
	ps.sess[s.id] = s
	return s, nil
}

func (ps *phoneSync) release(s *syncSession, reason int) {
	if s == nil || s.released {
		return
	}
	s.released = true
	_ = ps.send(phonesync.CmdRelease, phonesync.ReleaseBody(s.id, reason, ps.nextReq("req_sync_rel")))
}

func (ps *phoneSync) releaseAll(reason int) {
	for _, s := range ps.sess {
		r := reason
		if !s.done && reason == phonesync.ReasonSuccess {
			r = phonesync.ReasonOutdated
		}
		ps.release(s, r)
	}
}

// run: pha hội thoại rồi pha tin.
func (ps *phoneSync) run(ctx context.Context) error {
	ps.report("waiting")
	convSess, err := ps.openSession("conversation", 0, []phonesync.Query{{Partition: "", From: 0, To: phonesync.MaxTo, Limit: phonesync.MaxLimit}}, ps.opt.TempKey)
	if err != nil {
		return err
	}
	if err := ps.loop(ctx, func() bool { return convSess.done }); err != nil {
		ps.releaseAll(phonesync.ReasonError)
		return err
	}
	ps.release(convSess, phonesync.ReasonSuccess)

	queue := ps.messageQueries()
	ps.prog.Conversations = 0
	for _, q := range queue {
		ps.prog.Conversations += len(q)
	}
	ps.prog.Chunks = len(queue)
	ps.report("messages")
	var open []*syncSession
	for len(queue) > 0 || len(open) > 0 {
		for len(open) < syncMaxOpen && len(queue) > 0 {
			s, err := ps.openSession("message", 1, queue[0], "")
			if err != nil {
				ps.releaseAll(phonesync.ReasonError)
				return err
			}
			queue = queue[1:]
			open = append(open, s)
			time.Sleep(60 * time.Millisecond)
		}
		if err := ps.loop(ctx, func() bool {
			for _, s := range open {
				if s.done {
					return true
				}
			}
			return false
		}); err != nil {
			if ps.prog.Messages > 0 && (errors.Is(err, ErrPhoneNoResponse) || errors.Is(err, ErrPhoneCancelled) || errors.Is(err, ErrPhoneBusy)) {
				ps.releaseAll(phonesync.ReasonSuccess) // chốt phần đã nhận
				ps.report("done")
				return err
			}
			ps.releaseAll(phonesync.ReasonError)
			return err
		}
		var still []*syncSession
		for _, s := range open {
			if !s.done {
				still = append(still, s)
				continue
			}
			ps.prog.ChunksDone++
			ps.prog.ConvDone += len(s.queries)
			if len(queue) > 0 || len(still) > 0 {
				ps.release(s, phonesync.ReasonOutdated)
			}
		}
		open = still
		ps.report("")
	}
	// Lượt cuối: một release thành công duy nhất.
	var last *syncSession
	for _, s := range ps.sess {
		if !s.released && (last == nil || s.firstAt.After(last.firstAt)) {
			last = s
		}
	}
	for _, s := range ps.sess {
		if s != last {
			ps.release(s, phonesync.ReasonOutdated)
		}
	}
	ps.release(last, phonesync.ReasonSuccess)
	ps.report("done")
	return nil
}

// loop xử lý sự kiện tới khi until() đúng, kèm watchdog đánh thức / hết hạn.
func (ps *phoneSync) loop(ctx context.Context, until func() bool) error {
	t := time.NewTicker(syncWatchdog)
	defer t.Stop()
	quietSince := time.Now()
	for !until() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case ev := <-ps.events:
			quietSince = time.Now()
			if err := ps.onEvent(ctx, ev); err != nil {
				return err
			}
		case <-t.C:
			limit := 120 * time.Second
			switch ps.status {
			case phonesync.StatusIdle:
				limit = 180 * time.Second
			case phonesync.StatusConfirm:
				limit = 900 * time.Second
			case phonesync.StatusPreparing:
				limit = 300 * time.Second
			}
			if time.Since(quietSince) > limit {
				return ErrPhoneNoResponse
			}
			for _, s := range ps.sess {
				if s.done || s.released {
					continue
				}
				if s.rec == nil && len(s.waiting) > 0 && time.Since(s.waiting[0].at) > syncMetaWait {
					return fmt.Errorf("zalo-kit: không nhận được metadata của lượt đồng bộ")
				}
				quiet := time.Since(s.lastAt) >= syncWakeEvery
				if (ps.status == phonesync.StatusIdle || quiet) && ps.status != phonesync.StatusConfirm &&
					s.wakes < 4 && time.Since(s.wakeAt) >= syncWakeEvery {
					s.wakes++
					s.wakeAt = time.Now()
					_ = ps.send(phonesync.CmdWakeup, phonesync.WakeupBody(s.id, ps.nextReq("req_sync_wakeup")))
				}
			}
		}
	}
	return nil
}

func (ps *phoneSync) onEvent(ctx context.Context, ev phonesync.Event) error {
	s := ps.sess[ev.SyncID]
	switch ev.Act {
	case "transfer_status":
		ps.status = ev.Status
		ps.report("")
		switch ev.Status {
		case phonesync.StatusRejected:
			return ErrPhoneRejected
		case phonesync.StatusCancelled:
			return ErrPhoneCancelled
		case phonesync.StatusBusy:
			return ErrPhoneBusy
		case phonesync.StatusNoStorage:
			return ErrPhoneStorageFull
		case phonesync.StatusLoggedOut:
			return ErrPhoneLoggedOut
		}
	case "upload_batch":
		if s == nil || s.done {
			return nil
		}
		s.lastAt = time.Now()
		if ev.Err != 0 {
			return fmt.Errorf("zalo-kit: điện thoại báo lỗi lô %d", ev.Err)
		}
		if ev.URL == "" || s.seen[ev.Idx] {
			return nil
		}
		if ev.IsLast {
			s.last = ev.Idx
		}
		blob, err := phonesync.Download(ctx, ps.opt.HTTP, ev.URL)
		if err != nil {
			return err
		}
		b := syncBatch{ev: ev, blob: blob, at: time.Now()}
		if ev.BatchType == phonesync.BatchMetadata {
			chunks := phonesync.SplitChunks(blob)
			if len(chunks) == 0 {
				return errors.New("zalo-kit: lô metadata rỗng")
			}
			rec, _, err := phonesync.DecryptMetadata(chunks[0], ps.ik, s.ek)
			if err != nil {
				return err
			}
			s.rec = &rec
			s.seen[ev.Idx] = true
			for _, w := range s.waiting {
				if err := ps.handleBatch(s, w); err != nil {
					return err
				}
			}
			s.waiting = nil
		} else if s.rec == nil {
			s.waiting = append(s.waiting, b)
			return nil
		} else if err := ps.handleBatch(s, b); err != nil {
			return err
		}
		if s.complete() {
			s.done = true
		}
	}
	return nil
}

// handleBatch giải một lô tin / hội thoại của phiên đã có khoá.
func (ps *phoneSync) handleBatch(s *syncSession, b syncBatch) error {
	s.seen[b.ev.Idx] = true
	for _, chunk := range phonesync.SplitChunks(b.blob) {
		plain, err := phonesync.DecryptMessage(chunk, *s.rec)
		if err != nil {
			return fmt.Errorf("zalo-kit: giải mã lô đồng bộ: %w", err)
		}
		raw, err := phonesync.Decompress(plain)
		if err != nil {
			return fmt.Errorf("zalo-kit: giải nén lô đồng bộ: %w", err)
		}
		if len(s.queries) == 1 && s.queries[0].Partition == "" { // pha hội thoại
			convs, err := phonesync.ParseConversationChunk(raw)
			if err != nil {
				continue
			}
			ps.convs = append(ps.convs, convs...)
			ps.prog.Conversations = len(ps.convs)
			ps.report("conversations")
			continue
		}
		parts, err := phonesync.ParseMessageChunk(raw)
		if err != nil {
			continue // một lô hỏng không làm hỏng cả lượt
		}
		for _, p := range parts {
			if err := ps.deliver(p); err != nil {
				return err
			}
		}
	}
	return nil
}

// messageQueries: hội thoại có tin, mới nhất trước, tối đa MaxConversations, chia nhóm 28.
func (ps *phoneSync) messageQueries() [][]phonesync.Query {
	seen := map[string]bool{}
	var list []phonesync.Conversation
	for _, c := range ps.convs {
		id := strings.TrimSpace(c.ID)
		if c.LastTS <= 0 || id == "" || id == "0" || seen[id] {
			continue
		}
		group := c.Type == 2 || strings.HasPrefix(id, "group/")
		if (ps.opt.Scope == "direct" && group) || (ps.opt.Scope == "group" && !group) {
			continue
		}
		if !strings.Contains(id, "/") {
			if group {
				id = "group/" + id
			} else {
				id = "oneone/" + id
			}
			c.ID = id
		}
		if !ps.opt.Since.IsZero() && c.LastTS < ps.opt.Since.UnixMilli() {
			continue
		}
		seen[id] = true
		list = append(list, c)
	}
	sort.SliceStable(list, func(i, j int) bool {
		if list[i].LastTS != list[j].LastTS {
			return list[i].LastTS > list[j].LastTS
		}
		return list[i].ID < list[j].ID
	})
	if len(list) > ps.opt.MaxConversations {
		list = list[:ps.opt.MaxConversations]
	}
	var from int64
	if !ps.opt.Since.IsZero() {
		from = ps.opt.Since.UnixMilli()
	}
	var out [][]phonesync.Query
	for i := 0; i < len(list); i += syncChunkQueries {
		end := min(i+syncChunkQueries, len(list))
		var qs []phonesync.Query
		for _, c := range list[i:end] {
			qs = append(qs, phonesync.Query{Partition: c.ID, From: from, To: c.LastTS, Limit: phonesync.MaxLimit})
		}
		out = append(out, qs)
	}
	return out
}

// deliver chuẩn hoá tin của một hội thoại rồi giao OnMessages.
func (ps *phoneSync) deliver(p phonesync.Partition) error {
	kind, key, _ := strings.Cut(p.ID, "/")
	if key == "" {
		key, kind = kind, "oneone"
	}
	group := kind == "group"
	if kind == "oa" || kind == "page" {
		return nil // tin trang OA / page không thuộc hộp thư khách
	}
	thread := key
	need := []string{}
	if !group && isGlobalID(key) {
		need = append(need, key)
	}
	for _, m := range p.Messages {
		if isGlobalID(m.SenderID) {
			need = append(need, m.SenderID)
		}
		if m.Quote != nil && isGlobalID(m.Quote.OwnerID) {
			need = append(need, m.Quote.OwnerID)
		}
	}
	ps.decodeGIDs(need)
	if !group {
		if uid := ps.uidOf(key); uid != "" {
			thread = uid
		} else if isGlobalID(key) {
			return nil // không đổi được globalId sang uid của nick → bỏ hội thoại này
		}
	}
	tt := zago.ThreadTypeUSER
	if group {
		tt = zago.ThreadTypeGROUP
	}
	var out []inbound.Message
	for _, m := range p.Messages {
		raw := ps.rawMessage(m, thread, group)
		if raw == nil {
			continue
		}
		groupID := ""
		if group {
			groupID = thread
		}
		msg, ok := historyMessage(ps.c.accountID, ps.self, raw, groupID, tt)
		if !ok || msg.Type == inbound.MessageReaction || msg.Type == inbound.MessageDeletion {
			continue
		}
		msg.ThreadGlobalID = ""
		if !group && isGlobalID(key) {
			msg.ThreadGlobalID = key
		}
		out = append(out, msg)
	}
	if len(out) == 0 {
		return nil
	}
	sortOldFirst(out)
	ps.prog.Messages += len(out)
	if ps.opt.OnMessages != nil {
		if err := ps.opt.OnMessages(thread, group, out); err != nil {
			return err
		}
	}
	ps.report("")
	return nil
}

// rawMessage dựng tin dạng map như tin socket / lịch sử Zalo để dùng chung bộ chuẩn hoá.
func (ps *phoneSync) rawMessage(m phonesync.Message, thread string, group bool) map[string]any {
	msgType := phonesync.MsgTypeName(m.Type)
	if msgType == "chat.delete" || msgType == "chat.undo" {
		return nil
	}
	if m.GlobalID == "" || m.GlobalID == "0" || m.TS <= 0 {
		return nil
	}
	from := ps.self
	if m.SenderID != "0" && m.SenderID != "" && m.SenderID != ps.self {
		from = m.SenderID
		if uid := ps.uidOf(m.SenderID); uid != "" {
			from = uid
		}
	}
	idTo := thread
	if !group && from != ps.self {
		idTo = ps.self
	}
	var content any = m.Content
	trim := strings.TrimSpace(m.Content)
	if strings.HasPrefix(trim, "{") {
		var obj map[string]any
		dec := json.NewDecoder(strings.NewReader(trim))
		dec.UseNumber()
		if dec.Decode(&obj) == nil {
			content = obj
		}
	}
	if len(m.Attaches) > 0 {
		obj, _ := content.(map[string]any)
		if obj == nil {
			obj = map[string]any{}
			if s, ok := content.(string); ok && s != "" && !strings.HasPrefix(s, "http") {
				obj["title"] = s
			}
		}
		a := m.Attaches[0]
		for k, v := range map[string]string{"action": a.Action, "params": a.Params, "title": a.Title, "href": a.Href,
			"thumb": a.Thumb, "description": a.Description, "extra": a.Extra} {
			if _, has := obj[k]; !has && v != "" {
				obj[k] = v
			}
		}
		content = obj
	} else if (msgType == "chat.photo" || msgType == "chat.gif" || msgType == "chat.video.msg") && strings.HasPrefix(trim, "http") {
		content = map[string]any{"href": trim, "thumb": trim}
	}
	raw := map[string]any{
		"msgId": m.GlobalID, "cliMsgId": m.ClientID, "uidFrom": from, "idTo": idTo,
		"ts": strconv.FormatInt(m.TS, 10), "msgType": msgType, "content": content,
	}
	if q := m.Quote; q != nil && q.GlobalMsgID != "" {
		owner := q.OwnerID
		if uid := ps.uidOf(owner); uid != "" {
			owner = uid
		}
		raw["quote"] = map[string]any{"ownerId": owner, "globalMsgId": q.GlobalMsgID, "cliMsgId": q.CliMsgID,
			"msg": q.Msg, "ts": q.TS, "fromD": q.FromName, "attach": q.Attach, "cliMsgType": q.CliMsgType}
	}
	return raw
}

func (ps *phoneSync) uidOf(gid string) string {
	ps.gidMu.Lock()
	defer ps.gidMu.Unlock()
	return ps.gid[gid]
}

func (ps *phoneSync) decodeGIDs(ids []string) {
	ps.gidMu.Lock()
	var missing []string
	seen := map[string]bool{}
	for _, id := range ids {
		if _, ok := ps.gid[id]; !ok && !seen[id] {
			seen[id] = true
			missing = append(missing, id)
		}
	}
	ps.gidMu.Unlock()
	for i := 0; i < len(missing); i += 50 {
		end := min(i+50, len(missing))
		got, err := ps.c.DecodeGlobalIDs(missing[i:end]...)
		ps.gidMu.Lock()
		for _, id := range missing[i:end] {
			ps.gid[id] = "" // đánh dấu đã hỏi (không hỏi lại)
		}
		if err == nil {
			for gid, uid := range got {
				ps.gid[gid] = uid
			}
		}
		ps.gidMu.Unlock()
	}
}

// isGlobalID: globalId Zalo — 32 ký tự chữ hoa / số.
func isGlobalID(s string) bool {
	if len(s) != 32 {
		return false
	}
	for _, c := range s {
		if !(c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}
