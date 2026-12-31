package dexosv1

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chainupcloud/dex-sdk-go/dexos"
)

// 流水类私有频道(成交 `fills`、资金流水 `ledger`)的续传。
//
// 不缺不重靠三件事:
//   - 按位置去重:只交付位置严格大于已交付位置的条目;
//   - WS 帧的连续性:订阅确认帧给出起点位号,位号大于它的条目都会在这个订阅上推;服务端没推的必有 `lagged`,
//     而 lagged 之后推的帧都在它给的上界之后;
//   - 先补齐、再放行:(重)订阅确认之后补拉到起点、lagged 之后补拉到上界,补齐之前到的帧先缓存,补齐后再交付。

// HistoryCursor 流水订阅的起点:只交付严格大于 After 的条目;Epoch 是 After 所属的账本纪元。
// 一般来自上一次的 [Subscription.Cursor],或 [Client.HistoryHead](从「现在」起)。
type HistoryCursor struct {
	After string
	Epoch string
}

// HistoryHead 账户当前视图处的游标:用它订阅成交 / 流水 = 只要这之后的,不要历史。
func (c *Client) HistoryHead(ctx context.Context, ref AccountRef) (HistoryCursor, error) {
	a, err := c.Account(ctx, ref)
	if err != nil {
		return HistoryCursor{}, err
	}
	return HistoryCursor{After: cursorAt(a.AsOfSeq).String(), Epoch: a.Epoch}, nil
}

// cpos 游标 `<seq>-<sub>-<idx>` 的数值形,按字典序比较。
type cpos struct{ seq, sub, idx uint64 }

// cursorAt 日志位号 seq 那一条命令的末尾(含折叠行):补拉到它 = 这条命令及之前的都要。
func cursorAt(seq uint64) cpos { return cpos{seq, 0xffff, 0xffffffff} }

func (p cpos) String() string { return fmt.Sprintf("%d-%d-%d", p.seq, p.sub, p.idx) }

func (p cpos) less(q cpos) bool {
	if p.seq != q.seq {
		return p.seq < q.seq
	}
	if p.sub != q.sub {
		return p.sub < q.sub
	}
	return p.idx < q.idx
}

func parseCursor(s string) (cpos, error) {
	parts := strings.Split(s, "-")
	if len(parts) != 3 {
		return cpos{}, fmt.Errorf("游标 %q 不是 <seq>-<sub>-<idx>", s)
	}
	var out [3]uint64
	for i, bits := range []int{64, 16, 32} {
		v, err := strconv.ParseUint(parts[i], 10, bits)
		if err != nil {
			return cpos{}, fmt.Errorf("游标 %q: %w", s, err)
		}
		out[i] = v
	}
	return cpos{out[0], out[1], out[2]}, nil
}

// histItem 一条待交付的流水(REST 补拉来的或 WS 帧)。
type histItem struct {
	id   string
	pos  cpos
	emit func()
}

type histSync struct {
	mu     sync.Mutex
	lastID string
	epoch  string
	queued string

	last       cpos       // 已交付到的位置;不超过它的都已交付
	covered    cpos       // REST 已补齐到(含)的位置
	hasCovered bool       //
	streaming  bool       // 当前订阅上的 WS 帧已与补拉接上,之后直接交付
	buf        []histItem // 还没接上时收到的 WS 帧
	lagging    bool       // 补拉到 lagTo 才接得上:订阅确认后是确认帧的起点,lagged 之后是它的上界
	lagTo      cpos       //
	running    bool       // 有一轮补拉在后台跑

	fetch  func(ctx context.Context, after, epoch, upper string) ([]histItem, error)
	decode func(f *wsFrame) ([]histItem, error)

	matched bool
	seen    map[cpos]struct{}
	top     cpos
}

func (st *Stream) histEmit(sub *Subscription, it histItem) {
	h := sub.hist
	if !h.last.less(it.pos) {
		return
	}
	if h.matched {
		if _, dup := h.seen[it.pos]; dup {
			return
		}
		h.seen[it.pos] = struct{}{}
		if h.top.less(it.pos) {
			h.top = it.pos
		}
		st.deliverData(sub, it.emit)
		return
	}
	h.last, h.queued = it.pos, it.id
	st.deliverData(sub, func() {
		it.emit()
		h.mu.Lock()
		h.lastID = it.id
		h.mu.Unlock()
	})
}

// reset 在当前连接上(重)订阅:WS 帧要重新接上。缓存的旧帧丢掉,由新确认帧之后的补拉覆盖。
func (h *histSync) reset() {
	h.streaming, h.buf, h.lagging = false, nil, false
}

const matchedSettleEvery = 1024

const catchUpSpan = 5_000_000

func (st *Stream) histSettle(sub *Subscription, upper cpos) {
	h := sub.hist
	if !h.last.less(upper) {
		return
	}
	h.last, h.queued = upper, upper.String()
	for p := range h.seen {
		if !upper.less(p) {
			delete(h.seen, p)
		}
	}
	id := h.queued
	st.deliverData(sub, func() {
		h.mu.Lock()
		h.lastID = id
		h.mu.Unlock()
	})
}

// SubscribeFills 账户成交(`fills`):从 from 起逐条交付,不缺不重。from 用 [Client.HistoryHead] 或上次的
// [Subscription.Cursor];纪元与当前不符时订阅失败([ErrEpochChanged])。
func (st *Stream) SubscribeFills(ref AccountRef, from HistoryCursor, fn func(Fill)) (*Subscription, error) {
	return st.subscribeFills(ref, from, fn, false)
}

func (st *Stream) SubscribeMatchedFills(ref AccountRef, from HistoryCursor, fn func(Fill)) (*Subscription, error) {
	return st.subscribeFills(ref, from, fn, true)
}

func (st *Stream) subscribeFills(ref AccountRef, from HistoryCursor, fn func(Fill), matched bool) (*Subscription, error) {
	sub, h, err := st.histSub("fills", ref, from)
	if err != nil {
		return nil, err
	}
	if matched {
		sub.params["stage"] = "matched"
		h.matched, h.seen = true, map[cpos]struct{}{}
	}
	item := func(f Fill) (histItem, error) {
		p, err := parseCursor(f.ID)
		if err != nil {
			return histItem{}, fmt.Errorf("dexosv1: 成交 id: %w", err)
		}
		return histItem{id: f.ID, pos: p, emit: func() { fn(f) }}, nil
	}
	h.fetch = func(ctx context.Context, after, epoch, upper string) ([]histItem, error) {
		res, err := st.c.Fills(ctx, st.catalog(), ref, nil, HistoryQuery{After: after, Epoch: epoch, Upper: upper})
		if err != nil {
			return nil, err
		}
		out := make([]histItem, 0, len(res.Fills))
		for _, f := range res.Fills {
			it, err := item(f)
			if err != nil {
				return nil, err
			}
			out = append(out, it)
		}
		return out, nil
	}
	h.decode = func(f *wsFrame) ([]histItem, error) {
		fill, err := f.body.(*fillsBody).fill(st.catalog())
		if err != nil {
			return nil, err
		}
		it, err := item(fill)
		if err != nil {
			return nil, err
		}
		return []histItem{it}, nil
	}
	return st.add(sub)
}

// SubscribeLedger 账户资金流水(`ledger`):从 from 起逐条交付,不缺不重,规则同 [Stream.SubscribeFills]。
func (st *Stream) SubscribeLedger(ref AccountRef, from HistoryCursor, fn func(LedgerEntry)) (*Subscription, error) {
	sub, h, err := st.histSub("ledger", ref, from)
	if err != nil {
		return nil, err
	}
	item := func(e LedgerEntry) (histItem, error) {
		p, err := parseCursor(e.ID)
		if err != nil {
			return histItem{}, fmt.Errorf("dexosv1: 流水 id: %w", err)
		}
		return histItem{id: e.ID, pos: p, emit: func() { fn(e) }}, nil
	}
	h.fetch = func(ctx context.Context, after, epoch, upper string) ([]histItem, error) {
		res, err := st.c.Ledger(ctx, ref, LedgerQuery{HistoryQuery: HistoryQuery{After: after, Epoch: epoch, Upper: upper}})
		if err != nil {
			return nil, err
		}
		out := make([]histItem, 0, len(res.Entries))
		for _, e := range res.Entries {
			it, err := item(e)
			if err != nil {
				return nil, err
			}
			out = append(out, it)
		}
		return out, nil
	}
	h.decode = func(f *wsFrame) ([]histItem, error) {
		entries, err := ledgerFrameEntries(f)
		if err != nil {
			return nil, err
		}
		out := make([]histItem, 0, len(entries))
		for _, e := range entries {
			it, err := item(e)
			if err != nil {
				return nil, err
			}
			out = append(out, it)
		}
		return out, nil
	}
	return st.add(sub)
}

func ledgerFrameEntries(f *wsFrame) ([]LedgerEntry, error) {
	w := f.body.(*ledgerBody)
	if w.Entries == nil {
		return nil, fmt.Errorf("dexosv1: ledger 帧没有 entries: %s", f.Data)
	}
	return *w.Entries, nil
}

type LedgerFrame struct {
	Seq     uint64
	Sub     uint16
	Entries []LedgerEntry
}

func commandEnd(seq uint64, sub uint16) cpos { return cpos{seq, uint64(sub), 0xffffffff} }

func ledgerFrames(entries []LedgerEntry) ([]LedgerFrame, error) {
	var out []LedgerFrame
	for _, e := range entries {
		p, err := parseCursor(e.ID)
		if err != nil {
			return nil, fmt.Errorf("dexosv1: 流水 id: %w", err)
		}
		if p.seq != e.Seq || p.sub != uint64(e.Sub) || p.idx != uint64(e.Idx) {
			return nil, fmt.Errorf("dexosv1: 流水 %s 的 seq/sub/idx 与 id 不符", e.ID)
		}
		if n := len(out); n > 0 && out[n-1].Seq == e.Seq && out[n-1].Sub == e.Sub {
			out[n-1].Entries = append(out[n-1].Entries, e)
			continue
		}
		out = append(out, LedgerFrame{Seq: e.Seq, Sub: e.Sub, Entries: []LedgerEntry{e}})
	}
	return out, nil
}

func (st *Stream) SubscribeLedgerFrames(ref AccountRef, from HistoryCursor, fn func(LedgerFrame)) (*Subscription, error) {
	if p, err := parseCursor(from.After); err == nil && p.idx != 0xffffffff && p != (cpos{}) {
		return nil, fmt.Errorf("dexosv1: ledger 按帧订阅的起点 %s 要在命令末尾(<seq>-<sub>-4294967295)", from.After)
	}
	sub, h, err := st.histSub("ledger", ref, from)
	if err != nil {
		return nil, err
	}
	items := func(frames []LedgerFrame) []histItem {
		out := make([]histItem, 0, len(frames))
		for _, f := range frames {
			end := commandEnd(f.Seq, f.Sub)
			out = append(out, histItem{id: end.String(), pos: end, emit: func() { fn(f) }})
		}
		return out
	}
	h.fetch = func(ctx context.Context, after, epoch, upper string) ([]histItem, error) {
		p, err := parseCursor(upper)
		if err != nil {
			return nil, err
		}
		p.idx = 0xffffffff
		res, err := st.c.Ledger(ctx, ref, LedgerQuery{HistoryQuery: HistoryQuery{After: after, Epoch: epoch, Upper: p.String()}})
		if err != nil {
			return nil, err
		}
		frames, err := ledgerFrames(res.Entries)
		if err != nil {
			return nil, err
		}
		return items(frames), nil
	}
	h.decode = func(f *wsFrame) ([]histItem, error) {
		entries, err := ledgerFrameEntries(f)
		if err != nil {
			return nil, err
		}
		if len(entries) == 0 {
			return nil, fmt.Errorf("dexosv1: ledger 帧没有条目: %s", f.Data)
		}
		frames, err := ledgerFrames(entries)
		if err != nil {
			return nil, err
		}
		if len(frames) != 1 {
			return nil, fmt.Errorf("%w: ledger 帧跨了不止一条命令(%s 与 %s)", errFrameSeq, entries[0].ID, frames[1].Entries[0].ID)
		}
		if f.Seq != nil && *f.Seq != frames[0].Seq {
			return nil, fmt.Errorf("%w: ledger 帧的 seq %d 与条目 %s 不符", errFrameSeq, *f.Seq, entries[0].ID)
		}
		return items(frames), nil
	}
	return st.add(sub)
}

func (st *Stream) histSub(channel string, ref AccountRef, from HistoryCursor) (*Subscription, *histSync, error) {
	if from.After == "" || from.Epoch == "" {
		return nil, nil, fmt.Errorf("dexosv1: %s 订阅要给起点游标与纪元(从现在起用 Client.HistoryHead)", channel)
	}
	p, err := parseCursor(from.After)
	if err != nil {
		return nil, nil, fmt.Errorf("dexosv1: %s 起点: %w", channel, err)
	}
	sub, err := accountSub(channel, ref, false)
	if err != nil {
		return nil, nil, err
	}
	h := &histSync{lastID: from.After, queued: from.After, epoch: from.Epoch, last: p}
	sub.hist = h
	return sub, h, nil
}

// histStart 订阅确认之后(纪元已核对):位号大于确认帧 seq 的条目都会在这个订阅上推,补拉到 seq 那条命令的
// 末尾就接得上。本连接上已有过 lagged 时还要补到它的上界:服务端不再推不超过它的流水帧。
func (st *Stream) histStart(sub *Subscription, seq uint64) {
	h := sub.hist
	h.lagging, h.lagTo = true, cursorAt(seq)
	if st.hasFloor && h.lagTo.less(st.floor) {
		h.lagTo = st.floor
	}
	st.histKick(sub)
}

// histFrame 一帧 WS 流水:接上了就直接交付(去重);没接上先缓存,补拉覆盖到它再交付。
func (st *Stream) histFrame(sub *Subscription, f *wsFrame) error {
	h := sub.hist
	items, err := h.decode(f)
	if err != nil {
		return err
	}
	if h.streaming {
		for _, it := range items {
			st.histEmit(sub, it)
		}
		st.histKick(sub)
		return nil
	}
	h.buf = append(h.buf, items...)
	st.histKick(sub)
	return nil
}

var errFrameSeq = errors.New("dexosv1: 帧的 seq 不可信")

func (st *Stream) histUndecoded(sub *Subscription, f *wsFrame, cause error) error {
	if f.Seq == nil {
		return fmt.Errorf("dexosv1: %s 帧解不开且没有 seq: %w", f.Channel, cause)
	}
	if errors.Is(cause, errFrameSeq) {
		return cause
	}
	st.histCatchUp(sub, cause, cursorAt(*f.Seq))
	return nil
}

func (st *Stream) histCatchUp(sub *Subscription, cause error, upper cpos) {
	h := sub.hist
	h.streaming = false
	if !h.lagging || h.lagTo.less(upper) {
		h.lagging, h.lagTo = true, upper
	}
	st.setState(sub, StateSyncing, cause)
	st.histKick(sub)
}

func (st *Stream) histKick(sub *Subscription) {
	h := sub.hist
	if h.running || sub.State() == StateFailed || st.isRemoved(sub) {
		return
	}
	var target cpos
	switch {
	case h.lagging:
		target = h.lagTo
	case len(h.buf) > 0:
		target = h.buf[0].pos
	case h.matched && len(h.seen) >= st.settleEvery:
		target = h.top
	default:
		return
	}
	h.running = true
	from, epoch, ctx := h.queued, h.epoch, st.ctx
	if start, err := parseCursor(from); err == nil && start.seq+catchUpSpan < target.seq {
		target = cursorAt(start.seq + catchUpSpan)
	}
	go func() {
		items, err := st.histFetch(ctx, h, from, epoch, target)
		st.post(func() { st.histDone(sub, target, items, err) })
	}()
}

// histFetch 补拉 (from, upper](后台 goroutine)。上界还没写进执行历史(400 GatewayHistoryIncomplete)就等,
// 最多 CatchUpWait。
func (st *Stream) histFetch(ctx context.Context, h *histSync, from, epoch string, upper cpos) ([]histItem, error) {
	start, err := parseCursor(from)
	if err != nil {
		return nil, err
	}
	if !start.less(upper) {
		return nil, nil
	}
	deadline := time.Now().Add(st.opt.CatchUpWait)
	wait := 50 * time.Millisecond
	for {
		items, err := h.fetch(ctx, from, epoch, upper.String())
		switch {
		case err == nil:
			return items, nil
		case errors.Is(err, dexos.ErrHistoryEpochMismatch):
			return nil, fmt.Errorf("%w: %w", ErrEpochChanged, err)
		case !errors.Is(err, dexos.ErrHistoryUpperIncomplete) || !time.Now().Before(deadline):
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
		wait = min(wait*2, time.Second)
	}
}

// histDone 一轮补拉的结果(Run 的 goroutine):交付、记下覆盖位置、能接上就放行缓存的帧,还有目标就再起一轮。
func (st *Stream) histDone(sub *Subscription, upper cpos, items []histItem, err error) {
	h := sub.hist
	h.running = false
	if sub.State() == StateFailed || st.isRemoved(sub) {
		return
	}
	if err != nil {
		if errors.Is(err, ErrEpochChanged) {
			st.fail(sub, err)
			return
		}
		st.setState(sub, StateSyncing, err)
		st.retryLater(sub, func() error {
			st.histKick(sub)
			return nil
		})
		return
	}
	sub.retries = 0
	for _, it := range items {
		st.histEmit(sub, it)
	}
	if !h.hasCovered || h.covered.less(upper) {
		h.covered, h.hasCovered = upper, true
	}
	if h.matched {
		st.histSettle(sub, upper)
	} else if reached, err := parseCursor(h.queued); err == nil && reached.less(upper) {
		h.queued = upper.String()
	}
	if h.lagging && !h.covered.less(h.lagTo) {
		h.lagging, h.streaming = false, true
	}
	// 还在补向 lagTo 时不能凭缓存的第一帧放行:lagTo 之内服务端不再推,缓存里第一帧之后可能就是缺口
	if !h.lagging && len(h.buf) > 0 && !h.covered.less(h.buf[0].pos) {
		h.streaming = true
	}
	if h.streaming {
		for _, it := range h.buf {
			st.histEmit(sub, it)
		}
		h.buf = nil
		st.setState(sub, StateLive, nil)
	}
	st.histKick(sub)
}
