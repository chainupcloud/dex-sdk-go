package dexosv1

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/chainupcloud/dex-sdk-go/dexos"
)

const expectManifestHeader = "x-dexos-expect-manifest"

// decU64 安全读口里 u64 一律是十进制字符串(防 JS 精度丢失);null 解成 0。
type decU64 uint64

func (d *decU64) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "null" || s == "" {
		*d = 0
		return nil
	}
	v, err := strconv.ParseUint(s, 10, 64)
	if err != nil {
		return fmt.Errorf("dexosv1: %s 不是 u64: %w", b, err)
	}
	*d = decU64(v)
	return nil
}

// optDecU64 可空的 u64 十进制字符串。
type optDecU64 struct{ v *uint64 }

func (o *optDecU64) UnmarshalJSON(b []byte) error {
	if string(b) == "null" {
		o.v = nil
		return nil
	}
	var d decU64
	if err := d.UnmarshalJSON(b); err != nil {
		return err
	}
	v := uint64(d)
	o.v = &v
	return nil
}

// SecurityNetwork 读 GET /v1/network:签 139 要钉的网络身份。网络身份与这个客户端上次读到的不同
// (账本重置)时,丢掉旧账本的读一致性位号,见 [Client.Seq]。
func (c *Client) SecurityNetwork(ctx context.Context) (Network, error) {
	var w struct {
		NetworkID    Hash   `json:"networkId"`
		GenesisHash  Hash   `json:"genesisHash"`
		LedgerEpoch  decU64 `json:"ledgerEpoch"`
		NodeChainID  Hash   `json:"nodeChainId"`
		NodeVerifier string `json:"nodeVerifier"`
		ManifestHash Hash   `json:"manifestHash"`
		Profile      uint8  `json:"profile"`
	}
	if err := c.get(ctx, networkPath, nil, marketRead, &w); err != nil {
		return Network{}, err
	}
	chain := new(big.Int).SetBytes(w.NodeChainID[:])
	if !chain.IsUint64() || chain.Sign() == 0 {
		return Network{}, fmt.Errorf("dexosv1: nodeChainId %s 不是可用的链号", w.NodeChainID.Hex())
	}
	verifier, err := dexos.ParseAddress(w.NodeVerifier)
	if err != nil {
		return Network{}, fmt.Errorf("dexosv1: nodeVerifier: %w", err)
	}
	if w.NetworkID.IsZero() || w.GenesisHash.IsZero() || w.ManifestHash.IsZero() {
		return Network{}, fmt.Errorf("dexosv1: /v1/network 缺网络身份")
	}
	n := Network{NetworkID: w.NetworkID, GenesisHash: w.GenesisHash, LedgerEpoch: uint64(w.LedgerEpoch), ChainID: chain.Uint64(), Verifier: verifier, ManifestHash: w.ManifestHash, Profile: NetworkProfile(w.Profile)}
	c.pinLedger(n)
	return n, nil
}

// SecurityTime 账本认证时间与读到它的位号。139 的有效期按 TimestampMs 判;按 actionId 查回执时把 HostLogIndex
// 作 minSeq,读视图就一定覆盖了这个时刻之前定序的全部命令。
type SecurityTime struct {
	TimestampMs  uint64
	HostLogIndex uint64
	ManifestHash Hash
}

// SecurityTime 读 GET /v1/time/certified。
func (c *Client) SecurityTime(ctx context.Context) (SecurityTime, error) {
	var w struct {
		HostLogIndex decU64 `json:"hostLogIndex"`
		ManifestHash Hash   `json:"manifestHash"`
		Time         struct {
			TimestampMs decU64 `json:"timestampMs"`
			Paused      bool   `json:"paused"`
		} `json:"time"`
	}
	if err := c.get(ctx, "/v1/time/certified", nil, marketRead, &w); err != nil {
		return SecurityTime{}, err
	}
	if w.Time.TimestampMs == 0 || w.HostLogIndex == 0 {
		return SecurityTime{}, fmt.Errorf("dexosv1: 账本还没有认证时间")
	}
	return SecurityTime{TimestampMs: uint64(w.Time.TimestampMs), HostLogIndex: uint64(w.HostLogIndex), ManifestHash: w.ManifestHash}, nil
}

// NonceWindow 一个(主体, 车道)的 nonce 窗口:低于 Floor 拒,用过的拒,Next 及以上一定没用过。
type NonceWindow struct {
	Floor uint64
	High  *uint64
	Next  uint64
}

// SecurityNonce 读 GET /v1/nonces。
func (c *Client) SecurityNonce(ctx context.Context, p Principal, lane Lane) (NonceWindow, error) {
	if err := p.check(); err != nil {
		return NonceWindow{}, err
	}
	q := url.Values{"principal": {strings.ToLower(string(p.Kind))}, "policy": {strconv.FormatUint(p.Policy, 10)}, "lane": {lane.query()}}
	if p.Kind == PrincipalAgent {
		q.Set("grant", p.GrantID.Hex())
		q.Set("grantEpoch", strconv.FormatUint(p.GrantEpoch, 10))
	}
	var w struct {
		Floor decU64    `json:"floor"`
		High  optDecU64 `json:"high"`
		Next  decU64    `json:"next"`
	}
	if err := c.get(ctx, "/v1/nonces", q, accountRead, &w); err != nil {
		return NonceWindow{}, err
	}
	return NonceWindow{Floor: uint64(w.Floor), High: w.High.v, Next: uint64(w.Next)}, nil
}

// SecurityAccount 一个账户策略(成员、门限、纪元)。SoleSigner = 这个地址的单签主账户。
type SecurityAccount struct {
	AccountID   uint32
	PolicyID    uint64
	PolicyEpoch uint64
	Members     []dexos.Address
	Threshold   int
	SoleSigner  bool
}

// SecurityAccounts 读 GET /v1/accounts?member=:成员里有这个地址的全部账户策略。按 next 翻页直到 null。
func (c *Client) SecurityAccounts(ctx context.Context, member dexos.Address) ([]SecurityAccount, error) {
	var out []SecurityAccount
	q := url.Values{"member": {member.Hex()}, "limit": {"1000"}}
	for {
		var w struct {
			Accounts []struct {
				AccountID   uint32   `json:"accountId"`
				PolicyID    decU64   `json:"policyId"`
				PolicyEpoch decU64   `json:"policyEpoch"`
				Members     []string `json:"members"`
				Threshold   int      `json:"threshold"`
				SoleSigner  bool     `json:"soleSigner"`
			} `json:"accounts"`
			Next *string `json:"next"`
		}
		if err := c.get(ctx, "/v1/accounts", q, accountRead, &w); err != nil {
			return nil, err
		}
		for _, a := range w.Accounts {
			row := SecurityAccount{AccountID: a.AccountID, PolicyID: uint64(a.PolicyID), PolicyEpoch: uint64(a.PolicyEpoch), Threshold: a.Threshold, SoleSigner: a.SoleSigner}
			for _, m := range a.Members {
				addr, err := dexos.ParseAddress(m)
				if err != nil {
					return nil, fmt.Errorf("dexosv1: 账户 %d 的成员 %q: %w", a.AccountID, m, err)
				}
				row.Members = append(row.Members, addr)
			}
			out = append(out, row)
		}
		if w.Next == nil {
			return out, nil
		}
		if *w.Next == q.Get("after") {
			return nil, fmt.Errorf("dexosv1: /v1/accounts 的 next %q 没有前进", *w.Next)
		}
		q.Set("after", *w.Next)
	}
}

// GrantStatus grant 的状态。
type GrantStatus string

const (
	GrantActive  GrantStatus = "Active"
	GrantPaused  GrantStatus = "Paused"
	GrantRevoked GrantStatus = "Revoked"
)

// Grant 账本上的一份 grant(GET /v1/grants 的一行)。Reclaimable 非空 = 已失效、名额可回收
// ("revoked" | "expired" | "issuerEpochStale" | "resourceOwnerEpochStale")。
type Grant struct {
	GrantID     Hash
	Epoch       uint64
	IssuerEpoch uint64
	Status      GrantStatus
	Agent       dexos.Address
	Actions     []uint16
	Accounts    []uint32
	ExpiresAtMs uint64
	Markets     []GrantMarket
	// LimitsVersion is the grant's limits layout (GrantLimitsV1 / GrantLimitsV2).
	LimitsVersion uint64
	// MarketSet is limits.marketSet; Listed for version 1 grants and for views that do not carry it.
	MarketSet   MarketSet
	Reclaimable string
}

// Grants 一个账户策略签发的 grant 与名额。
type Grants struct {
	PolicyID       uint64
	IssuerEpoch    uint64
	LiveGrants     int
	MaxLiveGrants  int
	MaxGrants      int
	OccupiedGrants int
	Grants         []Grant
}

// SecurityGrants 读 GET /v1/grants?policy=。
func (c *Client) SecurityGrants(ctx context.Context, policy uint64) (Grants, error) {
	var w struct {
		PolicyID       decU64 `json:"policyId"`
		IssuerEpoch    decU64 `json:"issuerEpoch"`
		LiveGrants     int    `json:"liveGrants"`
		OccupiedGrants int    `json:"occupiedGrants"`
		MaxGrants      int    `json:"maxGrantsPerIssuer"`
		MaxLive        int    `json:"maxLiveGrantsPerPolicy"`
		Grants         []struct {
			GrantID     Hash        `json:"grantId"`
			Epoch       decU64      `json:"epoch"`
			IssuerEpoch decU64      `json:"issuerEpoch"`
			Status      GrantStatus `json:"status"`
			Grantee     struct {
				Agent string `json:"agent"`
			} `json:"grantee"`
			Actions []struct {
				Namespace uint8  `json:"namespace"`
				ID        uint16 `json:"id"`
			} `json:"actions"`
			Scope         json.RawMessage `json:"scope"`
			ExpiresAtMs   decU64          `json:"expiresAtMs"`
			LimitsVersion decU64          `json:"limitsVersion"`
			Limits        struct {
				MarketSet json.RawMessage `json:"marketSet"`
				Markets   []struct {
					Market            uint16 `json:"market"`
					MarketSpecVersion decU64 `json:"marketSpecVersion"`
					MinTick           uint32 `json:"minTick"`
					MaxTick           uint32 `json:"maxTick"`
				} `json:"markets"`
			} `json:"limits"`
			Reclaimable *string `json:"reclaimable"`
		} `json:"grants"`
	}
	if err := c.get(ctx, "/v1/grants", url.Values{"policy": {strconv.FormatUint(policy, 10)}}, accountRead, &w); err != nil {
		return Grants{}, err
	}
	out := Grants{PolicyID: uint64(w.PolicyID), IssuerEpoch: uint64(w.IssuerEpoch), LiveGrants: w.LiveGrants, MaxLiveGrants: w.MaxLive, MaxGrants: w.MaxGrants, OccupiedGrants: w.OccupiedGrants}
	for _, g := range w.Grants {
		row := Grant{GrantID: g.GrantID, Epoch: uint64(g.Epoch), IssuerEpoch: uint64(g.IssuerEpoch), Status: g.Status, ExpiresAtMs: uint64(g.ExpiresAtMs),
			LimitsVersion: uint64(g.LimitsVersion)}
		row.MarketSet = viewMarketSet(g.Limits.MarketSet)
		if g.Reclaimable != nil {
			row.Reclaimable = *g.Reclaimable
		}
		if g.Grantee.Agent != "" {
			agent, err := dexos.ParseAddress(g.Grantee.Agent)
			if err != nil {
				return Grants{}, fmt.Errorf("dexosv1: grant %s 的代理地址: %w", g.GrantID.Hex(), err)
			}
			row.Agent = agent
		}
		for _, a := range g.Actions {
			if a.Namespace == 1 {
				row.Actions = append(row.Actions, a.ID)
			}
		}
		var scope struct {
			Accounts []uint32 `json:"accounts"`
		}
		if json.Unmarshal(g.Scope, &scope) == nil {
			row.Accounts = scope.Accounts
		}
		for _, m := range g.Limits.Markets {
			row.Markets = append(row.Markets, GrantMarket{Market: m.Market, SpecVersion: uint64(m.MarketSpecVersion), MinTick: m.MinTick, MaxTick: m.MaxTick})
		}
		out.Grants = append(out.Grants, row)
	}
	return out, nil
}

// SecurityMarket 账本上的市场与当前规格版本(签 grant 的市场限制要用)。
type SecurityMarket struct {
	Dex         uint16
	Market      uint16
	SpecVersion uint64
	Admission   int
}

// SecurityMarkets 读 GET /v1/markets 每行的账本字段。账本上的市场都在,还没有目录名的也在(symbol 为 null)。
func (c *Client) SecurityMarkets(ctx context.Context) ([]SecurityMarket, error) {
	var w struct {
		Markets []struct {
			Dex               uint16 `json:"dex"`
			Market            uint16 `json:"signingMarketId"`
			MarketSpecVersion decU64 `json:"marketSpecVersion"`
			Admission         int    `json:"admission"`
		} `json:"markets"`
	}
	if err := c.get(ctx, "/v1/markets", nil, marketRead, &w); err != nil {
		return nil, err
	}
	out := make([]SecurityMarket, 0, len(w.Markets))
	for _, m := range w.Markets {
		out = append(out, SecurityMarket{Dex: m.Dex, Market: m.Market, SpecVersion: uint64(m.MarketSpecVersion), Admission: m.Admission})
	}
	return out, nil
}

// 提交 139 的三种结论之外的错误。
var (
	// ErrCommandOutcomeUnknown 提交结果未知(503、读应答超时、连接中途断):原样重发同一份命令是安全的
	// (已受理时回 200 与第一次的回执);过了 ValidUntilMs 之后按 actionId 查回执定结论。
	ErrCommandOutcomeUnknown = errors.New("dexosv1: 提交结果未知")
	// ErrNetworkChanged 网关钉的网络(manifest)和命令签名时的不同:账本已换代,这份命令永远不会被受理。
	ErrNetworkChanged = errors.New("dexosv1: dex-os 网络已换代")
)

// CommandRejectedError 网关在定序之前拒了这份命令:没执行、nonce 也没消耗。Code 是网关的稳定错误码,
// 如 invalid_command_identity、precheck_rejected、grant_revoked、GatewayBuilderMarketNotListed。
type CommandRejectedError struct {
	Status     int
	Code       string
	Body       string
	RetryAfter time.Duration
}

func (e *CommandRejectedError) Error() string {
	return fmt.Sprintf("dexosv1: /v1/commands 拒绝(HTTP %d %s): %s", e.Status, e.Code, e.Body)
}

// CommandAck POST /v1/commands 的应答。202 只说明已定序,不说明执行了;Duplicate = 同一份原件早已受理,
// Receipt 是第一次的回执。
//
// 下单类命令的 202 还带 Orders:定序并翻译后就分配好的订单号,不等撮合,拿到就能按订单号撤改(dex-os 提案
// 2026-12-01-cancel-by-client-order-id 第一部分)。网关在等待上限内没拿到时 OrdersPending = true、Orders 为空,
// 改按 [Client.CommandReceipt] / [Client.AwaitCommand] 取(回执的 Orders)。老网关两项都不给。
type CommandAck struct {
	RequestID     Hash
	Seq           uint64
	Sub           uint16
	Duplicate     bool
	Receipt       *CommandReceipt
	Orders        []OrderAssignment
	OrdersPending bool
}

// OrderAssignment 下单类命令里一张新单(改单项是它改出的新单)分配到的订单号。只表示「已分配」,不表示已挂上:
// 之后被保证金或撮合拒了,按它撤改得 UnknownOrder,不会撤到别的单。挂没挂上、成没成交看撮合回执或推送。
type OrderAssignment struct {
	// Item 在命令的改单项与新单里的位置(改单项在前、新单在后,从 0 起;撤单项不编号),与 [CommandRef].Item 同一编号。
	Item uint16
	// Market 签名用的市场号(signingMarketId)。
	Market uint16
	// OrderID 完整的打包订单号((market << 48) | seq);翻译期就被拒的项为 nil,拒因在 Rejected。
	OrderID *dexos.OrderID
	// ClientOrderID 这一项带的客户单号,原样回显;没带为空。
	ClientOrderID string
	// Rejected 分配订单号之前就被拒的拒因(如 ZeroPrice)。
	Rejected string
}

type wireOrderAssignment struct {
	Item          *uint16 `json:"item"`
	Market        *uint16 `json:"market"`
	OrderID       *decU64 `json:"orderId"`
	ClientOrderID string  `json:"clientOrderId"`
	Rejected      string  `json:"rejected"`
}

func decodeOrderAssignments(w []wireOrderAssignment) ([]OrderAssignment, error) {
	if w == nil {
		return nil, nil
	}
	out := make([]OrderAssignment, len(w))
	for i, x := range w {
		if x.Item == nil || x.Market == nil {
			return nil, fmt.Errorf("dexosv1: orders[%d] 缺 item / market", i)
		}
		if (x.OrderID == nil) == (x.Rejected == "") {
			return nil, fmt.Errorf("dexosv1: orders[%d] 的 orderId 与 rejected 应恰好给一个", i)
		}
		o := OrderAssignment{Item: *x.Item, Market: *x.Market, ClientOrderID: x.ClientOrderID, Rejected: x.Rejected}
		if x.OrderID != nil {
			id := dexos.OrderID(*x.OrderID)
			if id.Market() != o.Market {
				return nil, fmt.Errorf("dexosv1: orders[%d] 的订单号 %d 不在市场 %d", i, uint64(id), o.Market)
			}
			o.OrderID = &id
		}
		out[i] = o
	}
	return out, nil
}

// SubmitOption 调整一次 [Client.SubmitCommand]。
type SubmitOption func(*submitOptions)

type submitOptions struct {
	waitMatch bool
}

// WaitMatch 让网关等这条下单类命令撮合完再回(?wait=match):200 带撮合回执(Stage = [StageMatched],
// 已折叠的是 [StageFolded]);网关等待超时回 202,结果改按 actionId 查。非下单类命令被拒(400 wait_match_unsupported_command)。
func WaitMatch() SubmitOption { return func(o *submitOptions) { o.waitMatch = true } }

// SubmitCommand 提交一条签好名的 139 / 179。命令签名时的 manifest 随请求钉住,签到旧网络上的命令拿到 [ErrNetworkChanged]。
func (c *Client) SubmitCommand(ctx context.Context, cmd Command, opts ...SubmitOption) (CommandAck, error) {
	var o submitOptions
	for _, opt := range opts {
		opt(&o)
	}
	body, err := json.Marshal(map[string]string{"command": cmd.Hex()})
	if err != nil {
		return CommandAck{}, err
	}
	target := c.BaseURL + "/v1/commands"
	if o.waitMatch {
		target += "?wait=match"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return CommandAck{}, err
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set(expectManifestHeader, cmd.ManifestHash.Hex())
	if c.Host != "" {
		req.Host = c.Host
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		var op *net.OpError
		if errors.As(err, &op) && op.Op == "dial" {
			return CommandAck{}, &CommandRejectedError{Code: "not_sent", Body: err.Error()}
		}
		return CommandAck{}, fmt.Errorf("%w: %w", ErrCommandOutcomeUnknown, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return CommandAck{}, fmt.Errorf("%w: 应答读取失败: %w", ErrCommandOutcomeUnknown, err)
	}
	if resp.StatusCode >= 400 && rejectedBeforeAdmission(raw) {
		return CommandAck{}, &CommandRejectedError{Status: resp.StatusCode, Code: securityErrorCode(raw), Body: string(raw), RetryAfter: retryAfterHeader(resp.Header)}
	}
	switch resp.StatusCode {
	case http.StatusAccepted:
		var w struct {
			RequestID     Hash                  `json:"requestId"`
			Seq           decU64                `json:"seq"`
			Sub           uint16                `json:"sub"`
			Orders        []wireOrderAssignment `json:"orders"`
			OrdersPending bool                  `json:"ordersPending"`
		}
		if err := json.Unmarshal(raw, &w); err != nil {
			return CommandAck{}, fmt.Errorf("%w: 202 应答解析失败: %w", ErrCommandOutcomeUnknown, err)
		}
		if w.RequestID != cmd.ActionID {
			return CommandAck{}, fmt.Errorf("dexosv1: 网关回的 requestId %s 不是本命令的 actionId %s", w.RequestID.Hex(), cmd.ActionID.Hex())
		}
		c.ObserveSeq(uint64(w.Seq))
		ack := CommandAck{RequestID: w.RequestID, Seq: uint64(w.Seq), Sub: w.Sub, OrdersPending: w.OrdersPending}
		orders, err := decodeOrderAssignments(w.Orders)
		if err != nil {
			// 已定序:订单号读不出来不改变「已受理」,当作没拿到,改按回执取。
			ack.OrdersPending = true
		} else {
			ack.Orders = orders
		}
		return ack, nil
	case http.StatusOK:
		r, err := decodeReceipt(raw)
		if err != nil {
			return CommandAck{}, fmt.Errorf("%w: 200 应答解析失败: %w", ErrCommandOutcomeUnknown, err)
		}
		var w struct {
			Duplicate bool `json:"duplicate"`
		}
		if err := json.Unmarshal(raw, &w); err != nil {
			return CommandAck{}, fmt.Errorf("%w: 200 应答解析失败: %w", ErrCommandOutcomeUnknown, err)
		}
		if !w.Duplicate && r.Stage == "" {
			return CommandAck{}, fmt.Errorf("%w: 200 应答既不是重发也不带撮合阶段: %s", ErrCommandOutcomeUnknown, raw)
		}
		if !w.Duplicate {
			c.ObserveSeq(r.Seq)
		}
		return CommandAck{RequestID: cmd.ActionID, Seq: r.Seq, Sub: r.Sub, Duplicate: w.Duplicate, Receipt: &r, Orders: r.Orders}, nil
	case http.StatusTooManyRequests:
		err := parseError(resp.StatusCode, resp.Header, raw)
		var limited *RateLimitedError
		if !errors.As(err, &limited) && securityErrorCode(raw) == "GatewayRateLimited" {
			return CommandAck{}, &CommandRejectedError{Status: resp.StatusCode, Code: "GatewayRateLimited", Body: string(raw), RetryAfter: retryAfterHeader(resp.Header)}
		}
		return CommandAck{}, err
	}
	code := securityErrorCode(raw)
	switch {
	case resp.StatusCode == http.StatusServiceUnavailable && code == "upstream_manifest_mismatch":
		return CommandAck{}, fmt.Errorf("%w: %s", ErrNetworkChanged, raw)
	case resp.StatusCode == http.StatusServiceUnavailable && code == "GatewayHistoryBackpressure":
		return CommandAck{}, &CommandRejectedError{Status: resp.StatusCode, Code: code, Body: string(raw)}
	case resp.StatusCode >= 500:
		return CommandAck{}, fmt.Errorf("%w: HTTP %d %s", ErrCommandOutcomeUnknown, resp.StatusCode, raw)
	}
	return CommandAck{}, &CommandRejectedError{Status: resp.StatusCode, Code: code, Body: string(raw)}
}

func rejectedBeforeAdmission(raw []byte) bool {
	var w struct {
		Status        string `json:"status"`
		NonceConsumed *bool  `json:"nonceConsumed"`
	}
	return json.Unmarshal(raw, &w) == nil && w.Status == "RejectedBeforeAdmission" && (w.NonceConsumed == nil || !*w.NonceConsumed)
}

func retryAfterHeader(h http.Header) time.Duration {
	s, err := strconv.Atoi(strings.TrimSpace(h.Get("retry-after")))
	if err != nil || s < 0 {
		return 0
	}
	return time.Duration(s) * time.Second
}

func securityErrorCode(raw []byte) string {
	var w struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(raw, &w) != nil || len(w.Error) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(w.Error, &s) == nil {
		return s
	}
	var obj struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(w.Error, &obj)
	return obj.Code
}

// CommandStatus 回执状态。
type CommandStatus string

const (
	// CommandUnknown 读视图里没有这份原件:单独看不证明没执行;配合 minSeq 与有效期才能下结论,见 [Client.CommandReceipt]。
	CommandUnknown CommandStatus = "Unknown"
	// CommandAccepted 已受理,结果可能还没落定(ResultsPending)。
	CommandAccepted CommandStatus = "Accepted"
	// CommandExecuted 已执行,业务结果在 Events / Items / BusinessRejected。
	CommandExecuted CommandStatus = "Executed"
	// CommandAuthorizationRejected 账本授权拒绝:没执行、nonce 没消耗。
	CommandAuthorizationRejected CommandStatus = "AuthorizationRejected"
	// CommandConflict 同一 actionId 账本受理的是另一份原件(digest 不同,如改了有效期重签)。
	CommandConflict CommandStatus = "Conflict"
)

// CommandStage 回执出自哪一步:撮合时交出的,或纪元折叠之后的。两者内容相同。
type CommandStage string

const (
	StageMatched CommandStage = "matched"
	StageFolded  CommandStage = "folded"
)

// CommandEvent 回执里的一条业务事件。
type CommandEvent struct {
	Kind string          `json:"kind"`
	Data json.RawMessage `json:"data"`
}

// CommandReceipt GET /v1/requests/{actionId} 的结论。
type CommandReceipt struct {
	Status           CommandStatus
	Stage            CommandStage
	Digest           Hash
	Seq              uint64
	Sub              uint16
	ReadSeq          uint64
	Outcome          string
	ResultsPending   bool
	BusinessRejected string
	StableError      string
	ErrorCode        int
	Events           []CommandEvent
	// Items 批量命令的逐项结果原文;[CommandReceipt.DecodeItems] 解析成 [CommandItem]。
	Items []json.RawMessage
	// Orders 下单类命令分配到的订单号,同 [CommandAck].Orders;节点翻译回执还在保留窗口内时才有。
	Orders []OrderAssignment
}

// CommandItem 批量命令(BatchReplace3 等)一项的结果(dex-os crates/raft-node/src/translator.rs batch_item)。
// 身份是 (Kind, InputIndex):撤单、改单、下单各自从 0 编号,对应命令里三段的下标。
type CommandItem struct {
	InputIndex uint32
	// Kind place / cancel / modify。
	Kind      string
	AccountID uint32
	Market    uint16
	RecordSub *uint16
	// State accepted / canceled / rejected;Reason 是被拒时的 CoreError 名。
	State  string
	Reason string
	// OrderID 下单、改单项是新单的完整订单号;撤单项是要撤的(按引用或客户单号撤时是解析出的)那张单。
	OrderID *dexos.OrderID
	// ReplacedOrderID 改单项被改掉的原单。
	ReplacedOrderID *dexos.OrderID
	// Ref / ClientOrderID 按引用或客户单号指单的项原样回显;带客户单号的新单也回显 ClientOrderID。
	Ref           *dexos.CommandRef
	ClientOrderID string
	FilledLots    *uint64
	CanceledLots  *uint64
	Resting       *bool
	// AvgPrice 新单在本命令里作为吃单方的成交均价(tick,向下取整);没有即时成交为 nil。
	AvgPrice *uint64
}

// DecodeItems 把 Items 解析成 [CommandItem];缺 inputIndex / kind / state 的项报错,不用零值冒充。
func (r CommandReceipt) DecodeItems() ([]CommandItem, error) {
	out := make([]CommandItem, 0, len(r.Items))
	for i, raw := range r.Items {
		var w struct {
			InputIndex      *uint32 `json:"inputIndex"`
			Kind            *string `json:"kind"`
			AccountID       uint32  `json:"accountId"`
			Market          uint16  `json:"market"`
			RecordSub       *uint16 `json:"recordSub"`
			State           *string `json:"state"`
			Reason          string  `json:"reason"`
			OrderID         *decU64 `json:"orderId"`
			ReplacedOrderID *decU64 `json:"replacedOrderId"`
			Ref             *struct {
				Market uint16 `json:"market"`
				Seq    decU64 `json:"seq"`
				Sub    uint16 `json:"sub"`
				Item   uint16 `json:"item"`
			} `json:"ref"`
			ClientOrderID string  `json:"clientOrderId"`
			FilledLots    *uint64 `json:"filledLots"`
			CanceledLots  *uint64 `json:"canceledLots"`
			Resting       *bool   `json:"resting"`
			AvgPrice      *uint64 `json:"avgPrice"`
		}
		if err := json.Unmarshal(raw, &w); err != nil {
			return nil, fmt.Errorf("dexosv1: items[%d]: %w", i, err)
		}
		if w.InputIndex == nil || w.Kind == nil || w.State == nil {
			return nil, fmt.Errorf("dexosv1: items[%d] 缺 inputIndex / kind / state", i)
		}
		it := CommandItem{InputIndex: *w.InputIndex, Kind: *w.Kind, AccountID: w.AccountID, Market: w.Market, RecordSub: w.RecordSub,
			State: *w.State, Reason: w.Reason, ClientOrderID: w.ClientOrderID, FilledLots: w.FilledLots,
			CanceledLots: w.CanceledLots, Resting: w.Resting, AvgPrice: w.AvgPrice}
		if w.Ref != nil {
			it.Ref = &dexos.CommandRef{Market: w.Ref.Market, Seq: uint64(w.Ref.Seq), Sub: w.Ref.Sub, Item: w.Ref.Item}
		}
		if w.OrderID != nil {
			id := dexos.OrderID(*w.OrderID)
			it.OrderID = &id
		}
		if w.ReplacedOrderID != nil {
			id := dexos.OrderID(*w.ReplacedOrderID)
			it.ReplacedOrderID = &id
		}
		out = append(out, it)
	}
	return out, nil
}

func receiptShaped(raw []byte) bool {
	if !json.Valid(raw) {
		return false
	}
	var w map[string]json.RawMessage
	if err := json.Unmarshal(raw, &w); err != nil || w == nil {
		return true
	}
	_, ok := w["status"]
	return ok
}

func decodeReceipt(raw []byte) (CommandReceipt, error) {
	var w struct {
		Status         CommandStatus `json:"status"`
		Stage          CommandStage  `json:"stage"`
		Digest         *Hash         `json:"digest"`
		HostLogIndex   decU64        `json:"hostLogIndex"`
		Seq            decU64        `json:"seq"`
		Sub            *uint16       `json:"sub"`
		Outcome        *string       `json:"outcome"`
		ResultsPending bool          `json:"resultsPending"`
		BusinessRej    *string       `json:"businessRejected"`
		StableError    string        `json:"stableError"`
		ErrorCode      int           `json:"errorCode"`
		Position       *struct {
			HostLogIndex   decU64 `json:"hostLogIndex"`
			CommandOrdinal uint16 `json:"commandOrdinal"`
		} `json:"position"`
		Events []CommandEvent        `json:"events"`
		Items  []json.RawMessage     `json:"items"`
		Orders []wireOrderAssignment `json:"orders"`
	}
	if err := json.Unmarshal(raw, &w); err != nil {
		return CommandReceipt{}, err
	}
	// orders 是后加的可选字段:读不出来当作没给(Orders 为空),不让整份回执读不出来。
	orders, _ := decodeOrderAssignments(w.Orders)
	r := CommandReceipt{Status: w.Status, Stage: w.Stage, ReadSeq: uint64(w.HostLogIndex), ResultsPending: w.ResultsPending, StableError: w.StableError, ErrorCode: w.ErrorCode, Events: w.Events, Items: w.Items, Orders: orders}
	if w.Digest != nil {
		r.Digest = *w.Digest
	}
	if w.Position != nil {
		r.Seq, r.Sub = uint64(w.Position.HostLogIndex), w.Position.CommandOrdinal
	}
	if w.Seq != 0 {
		r.Seq = uint64(w.Seq)
	}
	if w.Sub != nil {
		r.Sub = *w.Sub
	}
	if w.Outcome != nil {
		r.Outcome = *w.Outcome
	}
	if w.BusinessRej != nil {
		r.BusinessRejected = *w.BusinessRej
	}
	switch r.Status {
	case CommandUnknown, CommandAccepted, CommandExecuted, CommandAuthorizationRejected, CommandConflict:
	default:
		return CommandReceipt{}, fmt.Errorf("dexosv1: 未知回执状态 %q", r.Status)
	}
	return r, nil
}

// ReadViewBehindError 读视图还没到要求的位号(412):稍后再查,不能据此下结论。
type ReadViewBehindError struct {
	ReadSeq     uint64
	RequiredSeq uint64
}

func (e *ReadViewBehindError) Error() string {
	return fmt.Sprintf("dexosv1: 读视图在 %d,还没到要求的 %d", e.ReadSeq, e.RequiredSeq)
}

// CommandReceipt 按 actionId 查一份原件的回执。digest 是这份原件的签名摘要;minSeq 非 0 时读视图必须
// 覆盖到这个位号,否则返回 [*ReadViewBehindError]。
func (c *Client) CommandReceipt(ctx context.Context, actionID, digest Hash, minSeq uint64) (CommandReceipt, error) {
	u := c.BaseURL + "/v1/requests/" + actionID.Hex() + "?" + url.Values{"digest": {digest.Hex()}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return CommandReceipt{}, err
	}
	if minSeq > 0 {
		req.Header.Set(minSeqHeader, strconv.FormatUint(minSeq, 10))
	}
	if c.Host != "" {
		req.Host = c.Host
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return CommandReceipt{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return CommandReceipt{}, fmt.Errorf("dexosv1: 回执读取失败: %w", err)
	}
	switch resp.StatusCode {
	case http.StatusOK, http.StatusNotFound, http.StatusConflict:
		r, err := decodeReceipt(raw)
		if err != nil && resp.StatusCode == http.StatusNotFound && !receiptShaped(raw) {
			return CommandReceipt{}, &Error{Status: resp.StatusCode, Code: securityErrorCode(raw), Body: string(raw)}
		}
		if err != nil {
			return CommandReceipt{}, fmt.Errorf("dexosv1: 回执解析失败(HTTP %d): %w: %s", resp.StatusCode, err, raw)
		}
		if resp.StatusCode == http.StatusNotFound && r.Status != CommandUnknown {
			return CommandReceipt{}, fmt.Errorf("dexosv1: 404 回执状态是 %q: %s", r.Status, raw)
		}
		if resp.StatusCode == http.StatusConflict {
			r.Status = CommandConflict
		}
		if r.Status != CommandUnknown && r.Status != CommandConflict && r.Digest != digest {
			return CommandReceipt{}, fmt.Errorf("dexosv1: 回执 digest %s 不是查询的 %s", r.Digest.Hex(), digest.Hex())
		}
		if v, err := strconv.ParseUint(resp.Header.Get(seqHeader), 10, 64); err == nil {
			r.ReadSeq = max(r.ReadSeq, v)
		}
		if minSeq > 0 && r.ReadSeq < minSeq {
			return CommandReceipt{}, &ReadViewBehindError{ReadSeq: r.ReadSeq, RequiredSeq: minSeq}
		}
		return r, nil
	case http.StatusPreconditionFailed:
		var w struct {
			HostLogIndex decU64 `json:"hostLogIndex"`
			RequiredSeq  decU64 `json:"requiredSeq"`
		}
		_ = json.Unmarshal(raw, &w)
		return CommandReceipt{}, &ReadViewBehindError{ReadSeq: uint64(w.HostLogIndex), RequiredSeq: uint64(w.RequiredSeq)}
	}
	return CommandReceipt{}, &Error{Status: resp.StatusCode, Code: securityErrorCode(raw), Body: string(raw)}
}

// AwaitCommand 让网关等这条命令撮合完再回(GET /v1/requests/{actionId}?wait=match,下单类最多等 5 秒):
// 撮合完回 Stage = [StageMatched] 的回执;拿不到撮合回执时照普通回执回(已落定 [StageFolded]、未落定 ResultsPending、
// 没看到 [CommandUnknown])。网关不允许与 digest 同用,所以这里不核 digest,要核的用 [Client.CommandReceipt]。
func (c *Client) AwaitCommand(ctx context.Context, actionID Hash) (CommandReceipt, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/v1/requests/"+actionID.Hex()+"?wait=match", nil)
	if err != nil {
		return CommandReceipt{}, err
	}
	if c.Host != "" {
		req.Host = c.Host
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return CommandReceipt{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return CommandReceipt{}, fmt.Errorf("dexosv1: 回执读取失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound {
		return CommandReceipt{}, &Error{Status: resp.StatusCode, Code: securityErrorCode(raw), Body: string(raw)}
	}
	r, err := decodeReceipt(raw)
	if err != nil && resp.StatusCode == http.StatusNotFound && !receiptShaped(raw) {
		return CommandReceipt{}, &Error{Status: resp.StatusCode, Code: securityErrorCode(raw), Body: string(raw)}
	}
	if err != nil {
		return CommandReceipt{}, fmt.Errorf("dexosv1: 回执解析失败(HTTP %d): %w: %s", resp.StatusCode, err, raw)
	}
	if resp.StatusCode == http.StatusNotFound && r.Status != CommandUnknown {
		return CommandReceipt{}, fmt.Errorf("dexosv1: 404 回执状态是 %q: %s", r.Status, raw)
	}
	if v, err := strconv.ParseUint(resp.Header.Get(seqHeader), 10, 64); err == nil {
		r.ReadSeq = max(r.ReadSeq, v)
	}
	return r, nil
}

// ErrNotFinal 还下不了结论:命令还没过期,或已受理但结果未落定、读视图落后。稍后再查。
var ErrNotFinal = errors.New("dexosv1: 命令结论还没落定")

// FinalReceipt 一份命令的终局结论。Executed = false 时这份原件没有、也永远不会被执行(nonce 没消耗);
// Executed = true 时业务结果在 Receipt(含 BusinessRejected)。
type FinalReceipt struct {
	Executed bool
	Receipt  CommandReceipt
}

// Finalize 给出命令的终局结论,结果未知(超时、503)之后用它收口。账本认证时间超过 ValidUntilMs 之后,以那一刻的
// 位号作 minSeq 查回执:查到 Executed 按回执收口;授权被拒或查不到,说明这份原件没执行、以后也不会再被受理。
// 还没过期、结果未落定或读视图落后时返回 [ErrNotFinal]。
func (c *Client) Finalize(ctx context.Context, cmd Command) (FinalReceipt, error) {
	t, err := c.SecurityTime(ctx)
	if err != nil {
		return FinalReceipt{}, err
	}
	if t.ManifestHash != cmd.ManifestHash {
		return FinalReceipt{}, fmt.Errorf("%w: 命令签在 %s,账本已是 %s", ErrNetworkChanged, cmd.ManifestHash.Hex(), t.ManifestHash.Hex())
	}
	if t.TimestampMs <= cmd.ValidUntilMs {
		return FinalReceipt{}, fmt.Errorf("%w: 认证时间 %d 还没过有效期 %d", ErrNotFinal, t.TimestampMs, cmd.ValidUntilMs)
	}
	r, err := c.CommandReceipt(ctx, cmd.ActionID, cmd.Digest, t.HostLogIndex)
	var behind *ReadViewBehindError
	if errors.As(err, &behind) {
		return FinalReceipt{}, fmt.Errorf("%w: %w", ErrNotFinal, err)
	}
	if err != nil {
		return FinalReceipt{}, err
	}
	switch r.Status {
	case CommandUnknown, CommandAuthorizationRejected:
		return FinalReceipt{Executed: false, Receipt: r}, nil
	case CommandExecuted:
		if r.ResultsPending {
			return FinalReceipt{}, fmt.Errorf("%w: 已执行,业务结果还没落定", ErrNotFinal)
		}
		return FinalReceipt{Executed: true, Receipt: r}, nil
	case CommandAccepted:
		return FinalReceipt{}, fmt.Errorf("%w: 已受理,还没执行完", ErrNotFinal)
	}
	return FinalReceipt{}, fmt.Errorf("dexosv1: 账本受理的是同一 actionId 的另一份原件(digest %s)", r.Digest.Hex())
}

// FinalizeActionID 与 [Client.Finalize] 同一套收口规则,但只凭 actionId 查回执、不带也不核 digest:
// 给手里只剩 actionId、重建不出原件的命令用(例如签它的代理已经换掉)。manifestHash、validUntilMs 取那份原件签名时的值。
// actionId 已绑定网络、授权主体、nonce 与整份载荷,查到的回执就是这条命令的;没有绑定的只是有效期。
// 这条路径只用来下结论,不能拿来重发:重建不出原件时,另签的命令是另一条命令。
func (c *Client) FinalizeActionID(ctx context.Context, actionID, manifestHash Hash, validUntilMs uint64) (FinalReceipt, error) {
	t, err := c.SecurityTime(ctx)
	if err != nil {
		return FinalReceipt{}, err
	}
	if t.ManifestHash != manifestHash {
		return FinalReceipt{}, fmt.Errorf("%w: 命令签在 %s,账本已是 %s", ErrNetworkChanged, manifestHash.Hex(), t.ManifestHash.Hex())
	}
	if t.TimestampMs <= validUntilMs {
		return FinalReceipt{}, fmt.Errorf("%w: 认证时间 %d 还没过有效期 %d", ErrNotFinal, t.TimestampMs, validUntilMs)
	}
	r, err := c.actionReceipt(ctx, actionID, t.HostLogIndex)
	var behind *ReadViewBehindError
	if errors.As(err, &behind) {
		return FinalReceipt{}, fmt.Errorf("%w: %w", ErrNotFinal, err)
	}
	if err != nil {
		return FinalReceipt{}, err
	}
	switch r.Status {
	case CommandUnknown, CommandAuthorizationRejected:
		return FinalReceipt{Executed: false, Receipt: r}, nil
	case CommandExecuted:
		if r.ResultsPending {
			return FinalReceipt{}, fmt.Errorf("%w: 已执行,业务结果还没落定", ErrNotFinal)
		}
		return FinalReceipt{Executed: true, Receipt: r}, nil
	case CommandAccepted:
		return FinalReceipt{}, fmt.Errorf("%w: 已受理,还没执行完", ErrNotFinal)
	}
	return FinalReceipt{}, fmt.Errorf("dexosv1: actionId %s 的回执状态 %q 下不了结论", actionID.Hex(), r.Status)
}

func (c *Client) actionReceipt(ctx context.Context, actionID Hash, minSeq uint64) (CommandReceipt, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/v1/requests/"+actionID.Hex(), nil)
	if err != nil {
		return CommandReceipt{}, err
	}
	req.Header.Set(minSeqHeader, strconv.FormatUint(minSeq, 10))
	if c.Host != "" {
		req.Host = c.Host
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return CommandReceipt{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return CommandReceipt{}, fmt.Errorf("dexosv1: 回执读取失败: %w", err)
	}
	switch resp.StatusCode {
	case http.StatusOK, http.StatusNotFound:
		r, err := decodeReceipt(raw)
		if err != nil && resp.StatusCode == http.StatusNotFound && !receiptShaped(raw) {
			return CommandReceipt{}, &Error{Status: resp.StatusCode, Code: securityErrorCode(raw), Body: string(raw)}
		}
		if err != nil {
			return CommandReceipt{}, fmt.Errorf("dexosv1: 回执解析失败(HTTP %d): %w: %s", resp.StatusCode, err, raw)
		}
		if resp.StatusCode == http.StatusNotFound && r.Status != CommandUnknown {
			return CommandReceipt{}, fmt.Errorf("dexosv1: 404 回执状态是 %q: %s", r.Status, raw)
		}
		if v, err := strconv.ParseUint(resp.Header.Get(seqHeader), 10, 64); err == nil {
			r.ReadSeq = max(r.ReadSeq, v)
		}
		if r.ReadSeq < minSeq {
			return CommandReceipt{}, &ReadViewBehindError{ReadSeq: r.ReadSeq, RequiredSeq: minSeq}
		}
		return r, nil
	case http.StatusPreconditionFailed:
		var w struct {
			HostLogIndex decU64 `json:"hostLogIndex"`
			RequiredSeq  decU64 `json:"requiredSeq"`
		}
		_ = json.Unmarshal(raw, &w)
		return CommandReceipt{}, &ReadViewBehindError{ReadSeq: uint64(w.HostLogIndex), RequiredSeq: uint64(w.RequiredSeq)}
	}
	return CommandReceipt{}, &Error{Status: resp.StatusCode, Code: securityErrorCode(raw), Body: string(raw)}
}

// viewMarketSet reads limits.marketSet of a grant view. A missing or null value is Listed; a value this SDK does not
// know keeps the row as MarketSetUnknown instead of failing the whole list.
func viewMarketSet(raw json.RawMessage) MarketSet {
	if len(raw) == 0 || string(raw) == "null" {
		return ListedMarkets()
	}
	var s MarketSet
	if err := json.Unmarshal(raw, &s); err != nil {
		return MarketSet{Kind: MarketSetUnknown}
	}
	return s
}
