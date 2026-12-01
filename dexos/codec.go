package dexos

import "encoding/binary"

// ── 内核命令的规范编码 ──
//
// 本文件是 SDK 唯一必须逐字节正确的部分。
//
// 这是整个 SDK 的技术核心,也是唯一必须逐字节正确的部分:agent 代执行的签名承诺的是
//
//	commandHash = keccak256(规范编码字节)
//
// 内核收到请求后会用**自己的**编码器重新编码内层命令再算哈希比对。编码差一个字节,
// 签名就对不上,请求被拒 —— 不会静默出错,但也无从调试。所以这里的每个字段顺序、
// 每个整数宽度、字节序都必须与 crates/kernel/src/codec.rs 完全一致。
//
// 三条容易踩的:
//   - 多字节整数一律**小端**(内核用 to_le_bytes),不是网络序
//   - Side:Buy=0 Sell=1;TimeInForce:Gtc=0 Ioc=1 PostOnly=2 Fok=3
//   - OrderId 是打包值:(market << 48) | seq,编码时按 u64 整体写出
//
// 命令 tag 是 append-only 的:内核那边只允许追加、禁止重排复用,所以这里的常量
// 一旦发布就不能改。testdata/golden.json 是与 Rust 对拍的金样字节,codec_test.go
// 逐条比对 —— 内核改了编码而这里没跟上时,那组测试会红。
// codecVersion 是规范编码的**第一个字节**,写在 tag 之前(内核 encode_command 首行
// 就是 put_u8(COMMAND_CODEC_VERSION))。漏掉它整条编码就整体错位一字节 ——
// 这正是金样对拍抓出来的第一个 bug,靠比对结构体定义永远发现不了。
const codecVersion byte = 0x01

// CodecVersion 本 SDK 实现的规范编码版本,与上面编码时写入的首字节**同源**。
// [Connect] 用它和节点的 /config 比对 —— 两者分开维护迟早会走散,
// 而走散的表现是签名一律被拒。
const CodecVersion uint32 = uint32(codecVersion)

const (
	tagPlaceOrder        byte = 0x05
	tagCancelOrder       byte = 0x06
	tagSetLeverage       byte = 0x0A
	tagBatchCancel       byte = 0x0F
	tagPlaceConditional  byte = 0x11
	tagCancelConditional byte = 0x12
	tagPlaceTwap         byte = 0x13
	tagCancelTwap        byte = 0x14
	tagPlaceTpslPair     byte = 0x17
	tagModifyOrder       byte = 0x15
	tagScheduleCancel    byte = 0x16
	tagBatchPlace        byte = 0x31
	tagBatchReplace      byte = 0x3E
	// 带改单项的原子换单(dex-os#256,规格 dex-os docs/specs/batch-replace-modify.md)
	tagBatchReplace2 byte = 0x88
	// 成对成交的一条腿(dex-os#292,规格 dex-os docs/specs/paired-trade.md)
	tagPairedTradeLeg byte = 0x8C
	// 撤单、改单目标可按命令位置引用新单的原子换单(dex-os#612)
	tagBatchReplace3 byte = 0xE4
	// 新单带客户单号的 BatchReplace3(dex-os 提案 2026-12-01-cancel-by-client-order-id D2);授权按 0xE4 计
	tagBatchReplace3Cid byte = 0xE5
)

// Side 买卖方向。取值必须与内核的 put_side 一致。
type Side uint8

const (
	Buy  Side = 0
	Sell Side = 1
)

func (s Side) String() string {
	if s == Sell {
		return "sell"
	}
	return "buy"
}

// TimeInForce 订单有效期类型。取值必须与内核的 put_tif 一致。
type TimeInForce uint8

const (
	GTC      TimeInForce = 0
	IOC      TimeInForce = 1
	PostOnly TimeInForce = 2
	FOK      TimeInForce = 3
)

// OrderID 是打包值 (market << 48) | seq —— 与内核 OrderId::new 一致。
type OrderID uint64

// NewOrderID 按内核的打包规则构造。seq 必须 < 2^48。
func NewOrderID(market uint16, seq uint64) OrderID {
	return OrderID(uint64(market)<<48 | (seq & (1<<48 - 1)))
}

// Market 返回打包值里的市场号。
func (o OrderID) Market() uint16 { return uint16(uint64(o) >> 48) }

// Seq 返回打包值里的订单序号。
func (o OrderID) Seq() uint64 { return uint64(o) & (1<<48 - 1) }

// BatchOrder 批量下单的单条。字段顺序即编码顺序。
type BatchOrder struct {
	Market     uint16
	Side       Side
	Price      uint32
	Lots       uint64
	TIF        TimeInForce
	ReduceOnly bool
	// ClientOrderID 客户单号(1–36 个 [A-Za-z0-9._:/-],[ValidClientOrderID])。只有 [EncodeBatchReplace3] 把它编进签名
	// (有一项带就出 0xE5);其余编码器不编它。空 = 不带。
	ClientOrderID string `json:",omitempty"`
}

// MaxClientOrderIDLen 客户单号的最大字节数(dex-os codec 的长度前缀上限)。
const MaxClientOrderIDLen = 36

// ValidClientOrderID 客户单号合法:1–36 个 [A-Za-z0-9._:/-]。dex-os 对不合法的编码报 NonCanonicalEncoding / BadLength。
func ValidClientOrderID(s string) bool {
	if len(s) == 0 || len(s) > MaxClientOrderIDLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' ||
			c == '.' || c == '_' || c == ':' || c == '/' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

// ── 编码原语(全部小端,与内核 put_* 对齐)──

type encoder struct{ buf []byte }

func (e *encoder) u8(v byte) { e.buf = append(e.buf, v) }
func (e *encoder) u16(v uint16) {
	var b [2]byte
	binary.LittleEndian.PutUint16(b[:], v)
	e.buf = append(e.buf, b[:]...)
}
func (e *encoder) u32(v uint32) {
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], v)
	e.buf = append(e.buf, b[:]...)
}
func (e *encoder) u64(v uint64) {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], v)
	e.buf = append(e.buf, b[:]...)
}
func (e *encoder) boolean(v bool) {
	if v {
		e.u8(1)
	} else {
		e.u8(0)
	}
}
func (e *encoder) order(o BatchOrder) {
	e.u16(o.Market)
	e.u8(byte(o.Side))
	e.u32(o.Price)
	e.u64(o.Lots)
	e.u8(byte(o.TIF))
	e.boolean(o.ReduceOnly)
}

// EncodeBatchPlace 规范编码 Command::BatchPlace。
//
// 布局:tag | account u32 | nowMs u64 | len u32 | 每条订单
// 注意 nowMs 在长度前缀**之前** —— 与 BatchCancel 的布局不同,别照着抄。
func EncodeBatchPlace(account uint32, nowMs uint64, orders []BatchOrder) []byte {
	e := &encoder{}
	e.u8(codecVersion)
	e.u8(tagBatchPlace)
	e.u32(account)
	e.u64(nowMs)
	e.u32(uint32(len(orders)))
	for _, o := range orders {
		e.order(o)
	}
	return e.buf
}

// EncodeBatchCancel 规范编码 Command::BatchCancel。
//
// 布局:tag | account u32 | len u32 | 每个 OrderId u64
// 这条**没有 nowMs** —— 撤单不需要时间语义。
func EncodeBatchCancel(account uint32, orders []OrderID) []byte {
	e := &encoder{}
	e.u8(codecVersion)
	e.u8(tagBatchCancel)
	e.u32(account)
	e.u32(uint32(len(orders)))
	for _, o := range orders {
		e.u64(uint64(o))
	}
	return e.buf
}

// EncodeBatchReplace 规范编码 Command::BatchReplace(原子换单:先撤后挂)。
//
// 布局:tag | account u32 | nowMs u64 | cancels len u32 | 每个 OrderId u64
//
//	| orders len u32 | 每条订单
//
// 两个变长段挨在一起,长度前缀写错顺序是这里最容易犯的错 ——
// 内核侧的 roundtrip 测试专门有一条空/空的边界用例钉这个。
func EncodeBatchReplace(account uint32, nowMs uint64, cancels []OrderID, orders []BatchOrder) []byte {
	e := &encoder{}
	e.u8(codecVersion)
	e.u8(tagBatchReplace)
	e.u32(account)
	e.u64(nowMs)
	e.u32(uint32(len(cancels)))
	for _, c := range cancels {
		e.u64(uint64(c))
	}
	e.u32(uint32(len(orders)))
	for _, o := range orders {
		e.order(o)
	}
	return e.buf
}

// BatchModify 原子换单(Command::BatchReplace2)的一个改单项:把 Order 改成新价量,语义同单笔改单
// (旧单不在则什么都不动,新单被拒则旧单一并撤)。不带方向 —— 从旧单继承,不进编码。
type BatchModify struct {
	Order      OrderID
	Price      uint32
	Lots       uint64
	TIF        TimeInForce
	ReduceOnly bool
}

// EncodeBatchReplace2 规范编码 Command::BatchReplace2(tag 0x88,带改单项的原子换单:撤单 → 改单 → 下单)。
//
// 布局同 BatchReplace,撤单段与下单段之间多一段改单项:
//
//	tag | account u32 | nowMs u64 | cancels len u32 | 每个 OrderId u64
//	| modifies len u32 | 每项 OrderId u64, price u32, lots u64, tif u8, reduceOnly u8
//	| orders len u32 | 每条订单
//
// 不进 testdata/golden.json(那份要求每份浏览器编码器都实现全部命令,前端不发这条);
// 字节钉在 TestEncodeBatchReplace2Pinned,与 dex-os `batch_replace2_roundtrips_with_pinned_layout` 同一个字面量。
func EncodeBatchReplace2(account uint32, nowMs uint64, cancels []OrderID, modifies []BatchModify, orders []BatchOrder) []byte {
	e := &encoder{}
	e.u8(codecVersion)
	e.u8(tagBatchReplace2)
	e.u32(account)
	e.u64(nowMs)
	e.u32(uint32(len(cancels)))
	for _, c := range cancels {
		e.u64(uint64(c))
	}
	e.u32(uint32(len(modifies)))
	for _, m := range modifies {
		e.u64(uint64(m.Order))
		e.u32(m.Price)
		e.u64(m.Lots)
		e.u8(byte(m.TIF))
		e.boolean(m.ReduceOnly)
	}
	e.u32(uint32(len(orders)))
	for _, o := range orders {
		e.order(o)
	}
	return e.buf
}

// CommandRef 引用此前一条 BatchReplace3 挂出的第 Item 张新单:Seq / Sub 是那条命令定序回执里的位号,
// Item 是那条命令里第几个输入(改单项在前、新单在后,从 0 起;撤单项不编号)。
type CommandRef struct {
	Market uint16 `json:"market"`
	Seq    uint64 `json:"seq"`
	Sub    uint16 `json:"sub"`
	Item   uint16 `json:"item"`
}

// ClientTarget 按客户单号指单:本账户在 Market 上挂着、客户单号为 ClientOrderID 的单。
// 只能指到 BatchReplace3(0xE5)挂出的单及其改单后的新单;查不到(还没到、已离开、不在这个市场)该项 UnknownOrder。
type ClientTarget struct {
	Market        uint16 `json:"market"`
	ClientOrderID string `json:"clientOrderId"`
}

// OrderTarget BatchReplace3 的撤单、改单目标:OrderID、Ref、Client 恰好给一个。
type OrderTarget struct {
	OrderID *OrderID
	Ref     *CommandRef
	Client  *ClientTarget
}

// BatchModify3 BatchReplace3 的改单项,语义同 [BatchModify],目标可以是引用。
type BatchModify3 struct {
	Target     OrderTarget
	Price      uint32
	Lots       uint64
	TIF        TimeInForce
	ReduceOnly bool
}

// EncodeBatchReplace3 规范编码 Command::BatchReplace3(tag 0xE4)与带客户单号的 BatchReplace3Cid(tag 0xE5)。
// 布局同 BatchReplace2,只是每个撤单目标、改单目标换成 OrderTarget:按单号 u8 0 | OrderId u64,
// 按引用 u8 1 | market u16 | seq u64 | sub u16 | item u16,按客户单号 u8 2 | market u16 | 长度 u8 | 字节。
//
// orders 里至少一项带 ClientOrderID 时 tag 是 0xE5,每条订单后面都跟一个客户单号槽(长度 u8,0 = 不带);
// 一项都不带时是 0xE4,订单后面没有槽,与此前逐字节相同。JSON 的 kind 两者都是 BatchReplace3。
// 字节钉在 TestEncodeBatchReplace3Pinned(0xE4)与 TestEncodeBatchReplace3Cid*(0xE5 / 判别字节 2),
// 与 dex-os crates/core/src/codec.rs 的同名金样同一份字节。
// 目标不合法(没给 / 给了不止一个 / 客户单号不合法)或新单的客户单号不合法时编不出合法命令,调用方先用
// [OrderTarget.Valid] 与 [ValidClientOrderID] 核。
func EncodeBatchReplace3(account uint32, nowMs uint64, cancels []OrderTarget, modifies []BatchModify3, orders []BatchOrder) []byte {
	cid := false
	for _, o := range orders {
		cid = cid || o.ClientOrderID != ""
	}
	e := &encoder{}
	e.u8(codecVersion)
	if cid {
		e.u8(tagBatchReplace3Cid)
	} else {
		e.u8(tagBatchReplace3)
	}
	e.u32(account)
	e.u64(nowMs)
	e.u32(uint32(len(cancels)))
	for _, c := range cancels {
		e.target(c)
	}
	e.u32(uint32(len(modifies)))
	for _, m := range modifies {
		e.target(m.Target)
		e.u32(m.Price)
		e.u64(m.Lots)
		e.u8(byte(m.TIF))
		e.boolean(m.ReduceOnly)
	}
	e.u32(uint32(len(orders)))
	for _, o := range orders {
		e.order(o)
		if cid {
			e.clientOrderID(o.ClientOrderID)
		}
	}
	return e.buf
}

// Valid 目标恰好给了订单号、引用、客户单号之一,给的客户单号合法。
func (t OrderTarget) Valid() bool {
	n := 0
	for _, set := range []bool{t.OrderID != nil, t.Ref != nil, t.Client != nil} {
		if set {
			n++
		}
	}
	return n == 1 && (t.Client == nil || ValidClientOrderID(t.Client.ClientOrderID))
}

func (e *encoder) clientOrderID(s string) {
	e.u8(byte(len(s)))
	e.buf = append(e.buf, s...)
}

func (e *encoder) target(t OrderTarget) {
	if t.Client != nil {
		e.u8(2)
		e.u16(t.Client.Market)
		e.clientOrderID(t.Client.ClientOrderID)
		return
	}
	if t.Ref != nil {
		e.u8(1)
		e.u16(t.Ref.Market)
		e.u64(t.Ref.Seq)
		e.u16(t.Ref.Sub)
		e.u16(t.Ref.Item)
		return
	}
	e.u8(0)
	e.u64(uint64(*t.OrderID))
}

// EncodeCancelOrder 规范编码 Command::CancelOrder(单撤)。
//
// 布局:tag | account u32 | OrderId u64
func EncodeCancelOrder(account uint32, order OrderID) []byte {
	e := &encoder{}
	e.u8(codecVersion)
	e.u8(tagCancelOrder)
	e.u32(account)
	e.u64(uint64(order))
	return e.buf
}

// ── 以下命令此前在 HTTP 上够不着 ──
//
// 内核的 agent scope 白名单有 13 条命令,而网关固定形状的入口只覆盖 3 条。
// 通用入口 POST /agent/exec 打通了其余的,这里补上它们的规范编码。
//
// 其中 ScheduleCancel 对做市是刚需:断线时报价留在簿上被单边吃穿,
// 是做市商最怕的场景,而这个机制在内核里本来就是现成的。

// EncodeScheduleCancel 断线保护(dead man's switch)。
//
// 布局:tag | account u32 | triggerMs u64 | nowMs u64
//
// triggerMs 到期时撤销该账户**全部**挂单/条件单/TWAP;传 0 清除开关。
// 它是**绝对时刻**不是相对时长 —— 内核不读时钟,由命令携带。
// 做市的用法是每轮报价顺手往后续一次,断了就自动生效。
func EncodeScheduleCancel(account uint32, triggerMs, nowMs uint64) []byte {
	e := &encoder{}
	e.u8(codecVersion)
	e.u8(tagScheduleCancel)
	e.u32(account)
	e.u64(triggerMs)
	e.u64(nowMs)
	return e.buf
}

// EncodeSetLeverage 自定义杠杆。
//
// 布局:tag | account u32 | market u16 | customImfPpm u32
//
// 只能**调高**保证金要求(降杠杆):低于市场基础 IMF 会被拒。
// 注意它只抬高 IMR,不影响 MMR —— 所以改杠杆不会把健康账户推进可清算区间。
func EncodeSetLeverage(account uint32, market uint16, customImfPpm uint32) []byte {
	e := &encoder{}
	e.u8(codecVersion)
	e.u8(tagSetLeverage)
	e.u32(account)
	e.u16(market)
	e.u32(customImfPpm)
	return e.buf
}

// EncodePlaceOrder 单张下单。
//
// 布局:tag | account u32 | market u16 | side u8 | price u32 | lots u64
//
//	| tif u8 | reduceOnly u8 | goodTilMs u64 | nowMs u64 | router u32 | routerFeePpm u32
//
// 比 BatchPlace 的单项多了 goodTilMs(挂单过期时刻)与 router 两个字段 ——
// 批量那条走不了带过期的单,需要 GTT 时用这个。
func EncodePlaceOrder(account uint32, market uint16, side Side, price uint32, lots uint64,
	tif TimeInForce, reduceOnly bool, goodTilMs, nowMs uint64, router, routerFeePpm uint32) []byte {
	e := &encoder{}
	e.u8(codecVersion)
	e.u8(tagPlaceOrder)
	e.u32(account)
	e.u16(market)
	e.u8(byte(side))
	e.u32(price)
	e.u64(lots)
	e.u8(byte(tif))
	e.boolean(reduceOnly)
	e.u64(goodTilMs)
	e.u64(nowMs)
	e.u32(router)
	e.u32(routerFeePpm)
	return e.buf
}

// EncodeModifyOrder 改单 = **撤旧建新,非原子**。
//
// 布局:tag | account u32 | OrderId u64 | price u32 | lots u64 | tif u8 | reduceOnly u8
//
//	| goodTilMs u64 | nowMs u64
//
// 关键后果是**丢失时间优先**:同价位上原本排在前面的单,改完排到后面。
// 这不是实现瑕疵而是语义 —— 做市要保住队列位置就别用改单,用 BatchReplace 整轮换。
func EncodeModifyOrder(account uint32, order OrderID, price uint32, lots uint64,
	tif TimeInForce, reduceOnly bool, goodTilMs, nowMs uint64) []byte {
	e := &encoder{}
	e.u8(codecVersion)
	e.u8(tagModifyOrder)
	e.u32(account)
	e.u64(uint64(order))
	e.u32(price)
	e.u64(lots)
	e.u8(byte(tif))
	e.boolean(reduceOnly)
	e.u64(goodTilMs)
	e.u64(nowMs)
	return e.buf
}

// EncodeCancelConditional 撤销未触发的条件单。布局同 CancelTwap。
func EncodeCancelConditional(account uint32, order OrderID) []byte {
	e := &encoder{}
	e.u8(codecVersion)
	e.u8(tagCancelConditional)
	e.u32(account)
	e.u64(uint64(order))
	return e.buf
}

// EncodeCancelTwap 撤销 TWAP 母单:已成交的留下,未执行的切片彻底停掉。
func EncodeCancelTwap(account uint32, order OrderID) []byte {
	e := &encoder{}
	e.u8(codecVersion)
	e.u8(tagCancelTwap)
	e.u32(account)
	e.u64(uint64(order))
	return e.buf
}

// ── agent 白名单里剩下的三条下单类命令 ──
//
// 白名单 13 条里此前只编了 10 条:条件单 / TWAP 母单 / TP-SL 配对只能撤不能下,
// 而 README 却说 API 钱包能做「条件单 / TWAP」。三条布局逐字段抄自 codec.rs,
// 金样 place_conditional / place_twap / place_tpsl_pair* 钉住。

// Conditional 条件单(止损 / 止盈触发):预言机价越过 TriggerPrice 时,派生一张
// 普通订单(Price / Lots / TIF / ReduceOnly 就是那张子单的参数)进簿。
//
// TriggerAbove=true 表示「价格涨到 ≥ TriggerPrice 触发」,false 表示「跌到 ≤」。
// 触发判定在**块边界按当时的预言机价重判**,块内瞬间越线又回落不会触发。
type Conditional struct {
	Market       uint16
	Side         Side
	Price        uint32
	Lots         uint64
	TIF          TimeInForce
	ReduceOnly   bool
	GoodTilMs    uint64 // 子单的过期时刻;0 = 不过期
	TriggerPrice uint32
	TriggerAbove bool
}

// EncodePlaceConditional 规范编码 Command::PlaceConditional。
//
// 布局:tag | account u32 | market u16 | side u8 | price u32 | lots u64 | tif u8
// | reduceOnly u8 | goodTilMs u64 | triggerPrice u32 | triggerAbove u8 | nowMs u64
func EncodePlaceConditional(account uint32, c Conditional, nowMs uint64) []byte {
	e := &encoder{}
	e.u8(codecVersion)
	e.u8(tagPlaceConditional)
	e.u32(account)
	e.u16(c.Market)
	e.u8(byte(c.Side))
	e.u32(c.Price)
	e.u64(c.Lots)
	e.u8(byte(c.TIF))
	e.boolean(c.ReduceOnly)
	e.u64(c.GoodTilMs)
	e.u32(c.TriggerPrice)
	e.boolean(c.TriggerAbove)
	e.u64(nowMs)
	return e.buf
}

// Twap TWAP 母单:把 TotalLots 分成 Slices 片,每 IntervalMs 下一片 IOC 子单,
// 子单限价 = 当时预言机价 ± PriceTolerancePpm。抵押耗尽即停止;撤母单停掉后续切片。
type Twap struct {
	Market            uint16
	Side              Side
	TotalLots         uint64
	Slices            uint32
	IntervalMs        uint64
	PriceTolerancePpm uint32
	ReduceOnly        bool
}

// EncodePlaceTwap 规范编码 Command::PlaceTwap。
//
// 布局:tag | account u32 | market u16 | side u8 | totalLots u64 | slices u32
// | intervalMs u64 | priceTolerancePpm u32 | reduceOnly u8 | nowMs u64
func EncodePlaceTwap(account uint32, t Twap, nowMs uint64) []byte {
	e := &encoder{}
	e.u8(codecVersion)
	e.u8(tagPlaceTwap)
	e.u32(account)
	e.u16(t.Market)
	e.u8(byte(t.Side))
	e.u64(t.TotalLots)
	e.u32(t.Slices)
	e.u64(t.IntervalMs)
	e.u32(t.PriceTolerancePpm)
	e.boolean(t.ReduceOnly)
	e.u64(nowMs)
	return e.buf
}

// TpslPair 止盈 / 止损配对(OCO):一腿触发另一腿自动撤。
//
// CloseSide 是平仓方向(多头止盈止损都是 Sell)。触发价为 0 的那一腿不建
// (只要止损就把 TpTrigger 留 0);**建的那一腿限价不能为 0**(内核 InvalidConditional),
// 要「市价平」就给一个远离触发价的限价(卖单给低价、买单给高价)。
// PositionTpsl=true 时两腿跟着持仓走:持仓归零自动扫除,Parent 留零值(编码成内核的
// 「无父单」哨兵 NoParent = u64::MAX —— 0 是「市场 0 的 0 号单」,不是「没有」);
// 否则挂在 Parent 那张单下,父单撤销则两腿级联撤。
type TpslPair struct {
	Market       uint16
	CloseSide    Side
	Lots         uint64
	TpTrigger    uint32
	TpPrice      uint32
	SlTrigger    uint32
	SlPrice      uint32
	PositionTpsl bool
	Parent       OrderID
}

// EncodePlaceTpslPair 规范编码 Command::PlaceTpslPair。
//
// 布局:tag | account u32 | market u16 | closeSide u8 | lots u64 | tpTrigger u32
// | tpPrice u32 | slTrigger u32 | slPrice u32 | positionTpsl u8 | parent u64 | nowMs u64
func EncodePlaceTpslPair(account uint32, p TpslPair, nowMs uint64) []byte {
	e := &encoder{}
	e.u8(codecVersion)
	e.u8(tagPlaceTpslPair)
	e.u32(account)
	e.u16(p.Market)
	e.u8(byte(p.CloseSide))
	e.u64(p.Lots)
	e.u32(p.TpTrigger)
	e.u32(p.TpPrice)
	e.u32(p.SlTrigger)
	e.u32(p.SlPrice)
	e.boolean(p.PositionTpsl)
	parent := uint64(p.Parent)
	if p.Parent == 0 {
		parent = uint64(NoParent)
	}
	e.u64(parent)
	e.u64(nowMs)
	return e.buf
}

// NoParent 「没有父单」的哨兵(内核 conditional.rs:`parent.0 == u64::MAX` 才算无父)。
// TpslPair.Parent 的零值在编码时映射成它,调用方不必自己写 MaxUint64。
const NoParent OrderID = OrderID(^uint64(0))

// ActorPlaceholder sigVersion 2 通用动作(SignedAction)内层命令的行为人占位值(内核 ACTOR_PLACEHOLDER = u32::MAX):
// 签名时内层的 account 一律填它,执行层认证之后换成按 (owner, 子账户编号) 解析出的账户。
const ActorPlaceholder uint32 = 0xFFFFFFFF

// PairedTradeLeg 成对成交一条腿的签名内容(Command::PairedTradeLeg,dex-os docs/specs/paired-trade.md §3.1)。
// 两条腿写同一个 Market / MakerSide / Price / Lots,各自的 Counterparty 指向另一条腿的账户 ——
// 一条腿的签名因此只对这个对手、这个价量、这个角色有效。
type PairedTradeLeg struct {
	// Taker false = 挂单腿(maker),true = 吃单腿(taker)。
	Taker  bool
	Market uint16
	// MakerSide 挂单腿的方向(吃单腿取反;两条腿写同一个值)。
	MakerSide Side
	Price     uint32
	Lots      uint64
	// Counterparty / CounterpartySubaccount 另一条腿的主钱包地址与子账户编号。
	Counterparty           Address
	CounterpartySubaccount uint16
}

// EncodePairedTradeLeg 规范编码 Command::PairedTradeLeg。行为人恒为 [ActorPlaceholder]:
// 这条命令只作 v2 Action 的内层(单独提交一律被拒),签名时没有别的取值。
//
// 布局:tag | account u32 | taker u8 | market u16 | makerSide u8 | price u32 | lots u64
// | counterparty [20] | counterpartySubaccount u16 | nowMs u64
func EncodePairedTradeLeg(l PairedTradeLeg, nowMs uint64) []byte {
	e := &encoder{}
	e.u8(codecVersion)
	e.u8(tagPairedTradeLeg)
	e.u32(ActorPlaceholder)
	e.boolean(l.Taker)
	e.u16(l.Market)
	e.u8(byte(l.MakerSide))
	e.u32(l.Price)
	e.u64(l.Lots)
	e.buf = append(e.buf, l.Counterparty[:]...)
	e.u16(l.CounterpartySubaccount)
	e.u64(nowMs)
	return e.buf
}
