package dexosv1

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/chainupcloud/dex-sdk-go/dexos"
)

// Client dex-os 开放 API v1 的 REST 客户端。并发安全。
type Client struct {
	BaseURL string
	HTTP    *http.Client
	// Host 非空即每个请求(REST 与 WS 握手)的 Host 头用它,而不是 BaseURL 里的主机名:按内网地址连接 dex-os、
	// 以白标前端的公网域名作入口时用。dex-os 按入口域名识别 builder(下单归属、上架目录闸门、[Client.Builder])。
	Host string
	// AckWait 写请求等结论的预算(`?waitMs=`,上限 5s);0 = 服务端缺省(`V1_ACK_WAIT_MS`)。
	// 预算内没等到折叠回 202,会话按结论未知锁定([ErrPending])。
	AckWait time.Duration

	// seq 这个客户端见过的最大提交位号(`x-dexos-seq`)。语义与 dexos.Client 相同:账户类读取带上
	// `x-dexos-min-seq`,落后的只读副本以 412 明确失败,而不是悄悄返回写之前的状态。
	// 行情类读取不带(OpenAPI 明确要求:行情投影有自己的时间线,带了只会无谓地 412)。
	// 位号只在一本账本里有意义:读回来的位号第一次采信前先读网络身份,钉住它属于哪本账本(读不到就不采信);
	// [Client.SecurityNetwork] 读到的网络身份与上次不同(账本重置),就清零重新采信。
	seq atomic.Uint64
	// ledger 上次 [Client.SecurityNetwork] 读到的网络身份。
	ledger atomic.Pointer[ledgerID]
}

type ledgerID struct {
	network, genesis Hash
	epoch            uint64
}

const networkPath = "/v1/network"

func (c *Client) adoptSeq(ctx context.Context, v uint64) {
	if c.ledger.Load() == nil {
		if _, err := c.SecurityNetwork(ctx); err != nil {
			return
		}
	}
	c.ObserveSeq(v)
}

func (c *Client) pinLedger(n Network) {
	id := ledgerID{network: n.NetworkID, genesis: n.GenesisHash, epoch: n.LedgerEpoch}
	if prev := c.ledger.Swap(&id); prev != nil && *prev != id {
		c.seq.Store(0)
	}
}

// 读一致性的两个头,与旧接口同义。
const (
	seqHeader    = "x-dexos-seq"
	minSeqHeader = "x-dexos-min-seq"
)

// NewClient baseURL 形如 http://127.0.0.1:8080(不带 /v1)。
func NewClient(baseURL string) *Client {
	return &Client{BaseURL: baseURL, HTTP: &http.Client{Timeout: 15 * time.Second}}
}

// Seq 这个客户端在当前账本上见过的最大提交位号。
func (c *Client) Seq() uint64 { return c.seq.Load() }

// ObserveSeq 把外部得知的位号并入(取较大者),让本客户端之后的账户读取挂在同一条链上。
func (c *Client) ObserveSeq(v uint64) {
	for {
		cur := c.seq.Load()
		if v <= cur || c.seq.CompareAndSwap(cur, v) {
			return
		}
	}
}

// AccountRef v1 的账户寻址:主钱包地址 + 子账户序号(0 = 主账户),或者金库号(v1.1 §4.3)。
//
// Vault 非 nil = 以金库身份寻址:读写的是金库主账户,与 Address / Subaccount 互斥(二者须为零值)。
// 金库身份能读汇总 / 持仓 / 挂单 / 成交 / 流水 / nonce、能订私有频道、能交易;
// API 钱包列表([Client.Agents])与 portfolio 不接受金库身份。
//
// v1 不按数字账户号寻址;nonce 接口返回的 signingAccountId 只用来填签名结构体。
type AccountRef struct {
	Address    dexos.Address
	Subaccount uint32
	Vault      *uint16
}

// VaultAccount 以金库身份寻址金库 id。
func VaultAccount(id uint16) AccountRef { return AccountRef{Vault: &id} }

func (r AccountRef) values() (url.Values, error) {
	if r.Vault == nil {
		return url.Values{
			"address":    {r.Address.Hex()},
			"subaccount": {strconv.FormatUint(uint64(r.Subaccount), 10)},
		}, nil
	}
	if !r.Address.IsZero() || r.Subaccount != 0 {
		return nil, fmt.Errorf("dexosv1: 金库 %d 的寻址不能再带地址 / 子账户(%s/%d)", *r.Vault, r.Address.Hex(), r.Subaccount)
	}
	return url.Values{"vault": {strconv.FormatUint(uint64(*r.Vault), 10)}}, nil
}

// walletValues 只接受钱包寻址的端点(金库身份服务端回 400,这里先拦住)。
func (r AccountRef) walletValues(what string) (url.Values, error) {
	if r.Vault != nil {
		return nil, fmt.Errorf("dexosv1: %s 不接受金库身份(金库 %d)", what, *r.Vault)
	}
	return r.values()
}

func (r AccountRef) String() string {
	if r.Vault != nil {
		return fmt.Sprintf("vault %d", *r.Vault)
	}
	return fmt.Sprintf("%s/%d", r.Address.Hex(), r.Subaccount)
}

// readKind 决定一次读要不要带 `x-dexos-min-seq`。
type readKind int

const (
	marketRead  readKind = iota // 行情:不带
	accountRead                 // 账户:带(写之后的读要看到这次写)
)

// get 发一次 GET;2xx 解码进 out,非 2xx 解析成类型化错误。
func (c *Client) get(ctx context.Context, path string, q url.Values, kind readKind, out any) error {
	return c.getWith(ctx, path, q, kind, nil, out)
}

// AccountGet 发一次账户类 GET:和本包其他账户读一样带 `x-dexos-min-seq` 并采信回来的位号,再附上 header 里的请求头
// (如签名读凭据);2xx 解码进 out,非 2xx 解析成类型化错误。用于本包没有专门方法的账户读。
// 返回这次读保证覆盖到的位号:发出前见过的最大位号(没见过为 0),读视图不早于它。
func (c *Client) AccountGet(ctx context.Context, path string, q url.Values, header http.Header, out any) (uint64, error) {
	covered := c.seq.Load()
	return covered, c.getWith(ctx, path, q, accountRead, header, out)
}

func (c *Client) getWith(ctx context.Context, path string, q url.Values, kind readKind, extra http.Header, out any) error {
	status, header, raw, err := c.roundTrip(ctx, path, q, kind, extra)
	if err != nil {
		return err
	}
	if status < 200 || status >= 300 {
		return parseError(status, header, raw)
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("dexosv1: %s 响应解析失败: %w", path, err)
	}
	return nil
}

func (c *Client) roundTrip(ctx context.Context, path string, q url.Values, kind readKind, extra http.Header) (int, http.Header, []byte, error) {
	u := c.BaseURL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, nil, nil, err
	}
	for k, vs := range extra {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	if s := c.seq.Load(); s > 0 && kind == accountRead {
		req.Header.Set(minSeqHeader, strconv.FormatUint(s, 10))
	}
	if c.Host != "" {
		req.Host = c.Host
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	raw, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return 0, nil, nil, fmt.Errorf("dexosv1: 响应读取失败: %w", err)
	}
	// 只在 2xx 上采信位号:412 带的是副本**本地已应用**位号,并入它会把要求放松,方向正好错。
	// 412 时重读一次网络身份:账本已重置的话,旧账本的位号就此作废,下一次读不再带它。
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300 && path != networkPath:
		if v, err := strconv.ParseUint(resp.Header.Get(seqHeader), 10, 64); err == nil {
			c.adoptSeq(ctx, v)
		}
	case resp.StatusCode == http.StatusPreconditionFailed && kind == accountRead:
		_, _ = c.SecurityNetwork(ctx)
	}
	return resp.StatusCode, resp.Header, raw, nil
}
