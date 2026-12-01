package dexos

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
)

// ErrIncompleteBatch 批量回执的逐项证据缺失或自相矛盾:结局不可信,会话锁定待人工 / 按原请求身份核查。
// 返回的回执与事件必须保留供核查,不能按价量猜失败项。
var ErrIncompleteBatch = errors.New("dexos: 批次逐项结果缺失或与输入/事件矛盾")

// BatchItem 一项批量输入的结局(dex-os #4;crates/raft-node/src/ring/publisher.rs batch_item)。
//
// 身份是 (Kind, InputIndex):撤单与下单**各自**从 0 编号,对应调用方传入的两个切片的下标。
// OrderID 是订单序号的十进制串:下单项 = 进了簿的新单号(被拒的没有),撤单项 = 要撤的那张单。
// 按引用撤单(BatchReplace3)的项回显 Ref;引用解析成功时 OrderID 是解析出的单号,解析失败的没有。
// 按客户单号撤单的项回显 ClientOrderID,同样命中时 OrderID 是解析出的单号;带客户单号的下单项也回显 ClientOrderID。
// Lots 是被接受的下单项实际进簿的手数,取自同号 OrderAccepted.lots,逐项核对通过后由 SDK 填上:
// 只减仓单按仓位截短、现货单借来的冻结没兜住时缩减(dex-os LEDGER 15),都可能小于请求量;挂单与成交按它记,不按请求量。
type BatchItem struct {
	InputIndex   uint32      `json:"inputIndex"`
	Kind         string      `json:"kind"`
	AccountID    uint32      `json:"accountId"`
	Market       uint16      `json:"market"`
	RecordSub    *uint16     `json:"recordSub"`
	OrderID      *string     `json:"orderId,omitempty"`
	State        string      `json:"state"`
	Reason       *string     `json:"reason,omitempty"`
	FilledLots   *uint64     `json:"filledLots,omitempty"`
	Resting      *bool       `json:"resting,omitempty"`
	CanceledLots *uint64     `json:"canceledLots,omitempty"`
	Ref          *CommandRef `json:"ref,omitempty"`
	Lots         *uint64     `json:"lots,omitempty"`
	// ClientOrderID 下单项带的客户单号,或按客户单号撤单的目标,原样回显。
	ClientOrderID *string `json:"clientOrderId,omitempty"`
}

// UnmarshalJSON 坐标、归属与结局缺一即解析失败:缺字段的项不能被零值冒充成「第 0 项 / 账户 0」。
func (b *BatchItem) UnmarshalJSON(raw []byte) error {
	type plain BatchItem
	var wire struct {
		plain
		InputIndex *uint32 `json:"inputIndex"`
		Kind       *string `json:"kind"`
		AccountID  *uint32 `json:"accountId"`
		Market     *uint16 `json:"market"`
		State      *string `json:"state"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return err
	}
	if wire.InputIndex == nil || wire.Kind == nil || wire.AccountID == nil || wire.Market == nil || wire.State == nil {
		return errors.New("dexos: 逐项结果缺 inputIndex/kind/accountId/market/state")
	}
	*b = BatchItem(wire.plain)
	b.InputIndex, b.Kind, b.AccountID, b.Market, b.State = *wire.InputIndex, *wire.Kind, *wire.AccountID, *wire.Market, *wire.State
	return nil
}

// BatchOutcomeError 批次已执行(nonce 已消耗),逐项结局齐全且可信,其中有项被拒。
//
// 它是**终局**结论,和 *RejectedError 一样不锁会话:被拒的是哪几项、为什么,全在 Rejected 里;
// 其余项已按回执生效(完整逐项结果见 WriteReceipt.Items)。不要重发被接受的那部分。
//
// Whole 非 nil = 整批被拒:每一项都被拒,网关回 status:"rejected"(整批拒因与位号在 Whole 里)。
// 此时 errors.As 也能取到 *RejectedError,与没有逐项结果的业务拒绝同一种判法。
type BatchOutcomeError struct {
	Rejected []BatchItem
	Whole    *RejectedError
}

func (e *BatchOutcomeError) Error() string {
	head := "批次部分成功"
	if e.Whole != nil {
		head = "批次整批被拒"
	}
	return fmt.Sprintf("dexos: %s,%d 项被拒(首项 %s#%d: %s)", head, len(e.Rejected), e.Rejected[0].Kind, e.Rejected[0].InputIndex, deref(e.Rejected[0].Reason))
}

func (e *BatchOutcomeError) Unwrap() error {
	if e.Whole == nil {
		return nil
	}
	return e.Whole
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// checkBatchOutcome 以逐项结果判批次结局,并用事件与聚合交叉核对。
//
//   - 每个输入恰好一项,坐标、账户、市场、撤单目标与输入逐一对上;
//   - 被接受的下单必须在事件里有同号的 OrderAccepted,价格与输入相同、手数不超过输入(接受手数写回该项的 Lots),
//     被撤的单必须有 OrderCanceled;
//     事件里不能多出逐项结果解释不了的接受;
//   - 聚合计数只能与逐项一致,不能替代它。
//
// 任何一条不成立 → ErrIncompleteBatch(证据不可信,锁会话);全部成立且有被拒项 → *BatchOutcomeError(终局)。
func checkBatchOutcome(receipt WriteReceipt, account uint32, orders []BatchOrder, cancels []OrderID) error {
	return checkBatchOutcomeRefs(receipt, account, orders, cancels, cancelTargets{})
}

// cancelTargets 不按单号撤的撤单项:refs / cids 各自为空或与 cancels 等长,refs[i] 非 nil 的按引用撤,
// cids[i] 非空的按客户单号撤。
type cancelTargets struct {
	refs []*CommandRef
	cids []string
}

func (t cancelTargets) at(i uint32) (*CommandRef, string) {
	var ref *CommandRef
	var cid string
	if t.refs != nil {
		ref = t.refs[i]
	}
	if t.cids != nil {
		cid = t.cids[i]
	}
	return ref, cid
}

// checkBatchOutcomeRefs 同 checkBatchOutcome,按引用或客户单号撤的撤单项:回执项必须回显同一个引用 / 客户单号,
// cancels[i] 只提供市场,要撤的单号取回执项解析出的单号(被撤掉的必须有)。
func checkBatchOutcomeRefs(receipt WriteReceipt, account uint32, orders []BatchOrder, cancels []OrderID, targets cancelTargets) error {
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{ErrIncompleteBatch}, args...)...)
	}
	if receipt.Items == nil {
		return bad("折叠后的批量回执缺 items")
	}
	places := make([]*BatchItem, len(orders))
	cancelItems := make([]*BatchItem, len(cancels))
	cancels = append([]OrderID(nil), cancels...)
	canceledTargets := make(map[OrderID]bool)
	var rejected []BatchItem
	for i := range receipt.Items {
		it := &receipt.Items[i]
		var slot []*BatchItem
		var market uint16
		switch it.Kind {
		case "place":
			slot = places
			if int(it.InputIndex) < len(orders) {
				market = orders[it.InputIndex].Market
			}
		case "cancel":
			slot = cancelItems
			if int(it.InputIndex) < len(cancels) {
				market = cancels[it.InputIndex].Market()
			}
		default:
			return bad("未知的项类型 %q", it.Kind)
		}
		if int(it.InputIndex) >= len(slot) || slot[it.InputIndex] != nil {
			return bad("%s#%d 越界或重复", it.Kind, it.InputIndex)
		}
		if it.AccountID != account || it.Market != market {
			return bad("%s#%d 的账户/市场与输入不符", it.Kind, it.InputIndex)
		}
		slot[it.InputIndex] = it
		if it.Kind == "cancel" {
			if err := resolveCancelTarget(it, cancels, targets); err != nil {
				return err
			}
		}
		if it.Kind == "place" && it.ClientOrderID != nil && *it.ClientOrderID != orders[it.InputIndex].ClientOrderID {
			return bad("place#%d 回显的客户单号与输入不符", it.InputIndex)
		}
		switch {
		case it.State == "rejected":
			if it.Reason == nil || *it.Reason == "" {
				return bad("%s#%d 被拒却没有拒因", it.Kind, it.InputIndex)
			}
			rejected = append(rejected, *it)
		case it.Kind == "place" && it.State == "accepted":
			if it.OrderID == nil || it.FilledLots == nil || it.Resting == nil {
				return bad("place#%d 被接受却缺 orderId/filledLots/resting", it.InputIndex)
			}
		case it.Kind == "cancel" && it.State == "canceled":
			// 同一张单只能被撤一次:两项都报撤掉是自相矛盾
			if canceledTargets[cancels[it.InputIndex]] {
				return bad("cancel#%d 的目标已被本批另一项撤掉", it.InputIndex)
			}
			canceledTargets[cancels[it.InputIndex]] = true
		default:
			return bad("%s#%d 的结局 %q 与类型不符", it.Kind, it.InputIndex, it.State)
		}
	}
	for i, it := range places {
		if it == nil {
			return bad("place#%d 没有逐项结果", i)
		}
	}
	for i, it := range cancelItems {
		if it == nil {
			return bad("cancel#%d 没有逐项结果", i)
		}
	}
	if err := checkItemEvents(receipt.Events, account, orders, cancels, places, cancelItems); err != nil {
		return err
	}
	if err := checkBatchAggregates(receipt, places, cancelItems, len(rejected)); err != nil {
		return err
	}
	if len(rejected) > 0 {
		return &BatchOutcomeError{Rejected: rejected}
	}
	return nil
}

// resolveCancelTarget 核对撤单项的目标:按单号撤的回执单号必须与输入相同;按引用 / 客户单号撤的回执必须回显同一引用 /
// 客户单号,解析出的单号写回 cancels(供事件旁证核对)。
func resolveCancelTarget(it *BatchItem, cancels []OrderID, targets cancelTargets) error {
	bad := func(format string, args ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{ErrIncompleteBatch, it.InputIndex}, args...)...)
	}
	ref, cid := targets.at(it.InputIndex)
	switch {
	case ref == nil && cid == "":
		if it.Ref != nil || it.OrderID == nil || *it.OrderID != strconv.FormatUint(cancels[it.InputIndex].Seq(), 10) {
			return bad("cancel#%d 的目标单号与输入不符")
		}
		return nil
	case ref != nil && (it.Ref == nil || *it.Ref != *ref):
		return bad("cancel#%d 回显的引用与输入不符")
	case cid != "" && (it.Ref != nil || it.ClientOrderID == nil || *it.ClientOrderID != cid):
		return bad("cancel#%d 回显的客户单号与输入不符")
	}
	switch {
	case it.OrderID != nil:
		seq, err := strconv.ParseUint(*it.OrderID, 10, 64)
		if err != nil || seq > 1<<48-1 {
			return bad("cancel#%d 解析出的单号 %q 不合法", *it.OrderID)
		}
		cancels[it.InputIndex] = NewOrderID(cancels[it.InputIndex].Market(), seq)
	case it.State == "canceled":
		return bad("cancel#%d 按引用或客户单号撤掉了却没有解析出的单号")
	}
	return nil
}

// wholeRejected 业务拒绝的回执带逐项结果时(整批被拒:命令已执行、每一项都被拒),按逐项判据核对:
// 每一项都被拒才是终局的逐项结局(*BatchOutcomeError,Whole=原拒绝);有项生效或与事件/聚合矛盾
// = ErrIncompleteBatch。没有逐项结果的拒绝(认证层、整条命令)原样返回。
func wholeRejected(err error, receipt *WriteReceipt, account uint32, orders []BatchOrder, cancels []OrderID) error {
	var re *RejectedError
	if !errors.As(err, &re) || receipt == nil || len(receipt.Items) == 0 {
		return err
	}
	return checkWholeRejected(*receipt, re, account, orders, cancels, cancelTargets{})
}

func checkWholeRejected(receipt WriteReceipt, re *RejectedError, account uint32, orders []BatchOrder, cancels []OrderID, targets cancelTargets) error {
	err := checkBatchOutcomeRefs(receipt, account, orders, cancels, targets)
	var bo *BatchOutcomeError
	if errors.As(err, &bo) && len(bo.Rejected) == len(orders)+len(cancels) {
		bo.Whole = re
		return bo
	}
	if err == nil || bo != nil {
		return fmt.Errorf("%w: 回执说整批被拒(%s),逐项却有项生效", ErrIncompleteBatch, re.Reason)
	}
	return err
}

// checkItemEvents 事件是逐项结果的独立旁证:被接受 / 被撤的每一项都要有对应事件,事件也不能多出接受。
func checkItemEvents(events []EventEnvelope, account uint32, orders []BatchOrder, cancels []OrderID, places, cancelItems []*BatchItem) error {
	type orderEvent struct {
		Account *uint32 `json:"account"`
		Market  *uint16 `json:"market"`
		Seq     *uint64 `json:"orderSeq"`
		Price   *uint32 `json:"price"`
		Lots    *uint64 `json:"lots"`
		Filled  *uint64 `json:"filledLots"`
		Resting *bool   `json:"resting"`
	}
	accepted := make(map[OrderID]orderEvent)
	canceled := make(map[OrderID]bool)
	for _, ev := range events {
		switch ev.Kind {
		case "OrderAccepted":
			var a orderEvent
			if json.Unmarshal(ev.Data, &a) != nil || a.Account == nil || a.Market == nil || a.Seq == nil || *a.Seq > 1<<48-1 || a.Price == nil || a.Lots == nil || *a.Lots == 0 || a.Filled == nil || a.Resting == nil || *a.Account != account || *a.Filled > *a.Lots {
				return fmt.Errorf("%w: OrderAccepted 字段缺失或身份不符", ErrIncompleteBatch)
			}
			id := NewOrderID(*a.Market, *a.Seq)
			if _, dup := accepted[id]; dup {
				return fmt.Errorf("%w: 重复订单身份", ErrIncompleteBatch)
			}
			accepted[id] = a
		case "OrderCanceled":
			var a orderEvent
			if json.Unmarshal(ev.Data, &a) != nil || a.Account == nil || a.Market == nil || a.Seq == nil || *a.Seq > 1<<48-1 || *a.Account != account {
				return fmt.Errorf("%w: OrderCanceled 字段缺失或身份不符", ErrIncompleteBatch)
			}
			canceled[NewOrderID(*a.Market, *a.Seq)] = true
		}
	}
	explained := 0
	for i, it := range places {
		if it.State != "accepted" {
			continue
		}
		seq, err := strconv.ParseUint(*it.OrderID, 10, 64)
		if err != nil || seq > 1<<48-1 {
			return fmt.Errorf("%w: place#%d 的单号 %q 不合法", ErrIncompleteBatch, i, *it.OrderID)
		}
		a, ok := accepted[NewOrderID(orders[i].Market, seq)]
		o := orders[i]
		lotsMatch := ok && *a.Lots <= o.Lots && (it.Lots == nil || *it.Lots == *a.Lots)
		if !ok || *a.Price != o.Price || !lotsMatch || *a.Filled != *it.FilledLots || *a.Resting != *it.Resting {
			return fmt.Errorf("%w: place#%d 被接受却没有一致的 OrderAccepted", ErrIncompleteBatch, i)
		}
		lots := *a.Lots
		it.Lots = &lots
		explained++
	}
	if explained != len(accepted) {
		return fmt.Errorf("%w: 事件里有逐项结果解释不了的 OrderAccepted", ErrIncompleteBatch)
	}
	for i, it := range cancelItems {
		if it.State == "canceled" && !canceled[cancels[i]] {
			return fmt.Errorf("%w: cancel#%d 被撤却没有 OrderCanceled", ErrIncompleteBatch, i)
		}
	}
	return nil
}

// checkBatchAggregates 聚合字段只能与逐项一致;给了就核,缺了不补。
func checkBatchAggregates(receipt WriteReceipt, places, cancels []*BatchItem, rejected int) error {
	count := func(items []*BatchItem, state string) uint64 {
		n := uint64(0)
		for _, it := range items {
			if it.State == state {
				n++
			}
		}
		return n
	}
	status := "ok"
	if total := len(places) + len(cancels); rejected == total && total > 0 {
		status = "none"
	} else if rejected > 0 {
		status = "partial"
	}
	if receipt.BatchStatus != nil && *receipt.BatchStatus != status {
		return fmt.Errorf("%w: batchStatus=%s 与逐项结果(%s)矛盾", ErrIncompleteBatch, *receipt.BatchStatus, status)
	}
	for _, field := range []struct {
		name string
		got  *uint64
		want uint64
	}{
		{"submitted", receipt.Submitted, uint64(len(places))},
		{"submittedCancels", receipt.SubmittedCancels, uint64(len(cancels))},
		{"accepted", receipt.Accepted, count(places, "accepted")},
		{"canceled", receipt.Canceled, count(cancels, "canceled")},
		{"rejected", receipt.Rejected, uint64(rejected)},
	} {
		if field.got != nil && *field.got != field.want {
			return fmt.Errorf("%w: %s 与逐项结果矛盾", ErrIncompleteBatch, field.name)
		}
	}
	return nil
}
