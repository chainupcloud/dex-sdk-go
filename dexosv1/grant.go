package dexosv1

import (
	"encoding/json"
	"fmt"
	"math/big"
	"slices"

	"github.com/chainupcloud/dex-sdk-go/dexos"
)

const (
	tagGrantCapability  byte = 0x8D
	tagRevokeCapability byte = 0x8E
	grantIDDomain            = "DEXOS/GrantId/v1"
)

// 代理可被授予的交易类动作(命名空间 1 的命令 tag)。带 clientOrderId 的变体按基础 tag 计。
const (
	ActionPlaceOrder    uint16 = 0x05
	ActionCancelOrder   uint16 = 0x06
	ActionSetLeverage   uint16 = 0x0A
	ActionBatchCancel   uint16 = 0x0F
	ActionModifyOrder   uint16 = 0x15
	ActionBatchPlace    uint16 = 0x31
	ActionBatchReplace  uint16 = 0x3E
	ActionBatchReplace2 uint16 = 0x88
	ActionBatchReplace3 uint16 = 0xE4
	ActionPairedTrade   uint16 = 0xD2
)

// GrantMarket grant 里一个市场的限制。SpecVersion 取 GET /v1/markets 的 marketSpecVersion,
// 和账本不一致时代理的单被拒 PolicyVersionMismatch;价格须落在 [MinTick, MaxTick]。
type GrantMarket struct {
	Market      uint16
	SpecVersion uint64
	MinTick     uint32
	MaxTick     uint32
}

// Grant limits layouts (limits_version in the grant).
const (
	// GrantLimitsV1 lists markets one by one in Markets; a market listed later is outside the grant.
	GrantLimitsV1 uint64 = 1
	// GrantLimitsV2 adds MarketSet, which can cover a whole dex or every dex, including markets listed later.
	GrantLimitsV2 uint64 = 2
)

// MarketSetKind selects which markets a version 2 grant covers beyond its Markets list.
type MarketSetKind uint8

const (
	// MarketSetListed covers only the markets in Markets (the version 1 meaning).
	MarketSetListed MarketSetKind = 0
	// MarketSetDex covers every market that belongs to MarketSet.Dex at order time.
	MarketSetDex MarketSetKind = 1
	// MarketSetAllDexes covers every market of every dex at order time.
	MarketSetAllDexes MarketSetKind = 2
	// MarketSetUnknown marks a grant view whose marketSet this SDK does not know (a newer node); it is never encoded.
	MarketSetUnknown MarketSetKind = 255
)

// MarketSet is the market range of a grant. The zero value is Listed. Markets covered by Dex / AllDexes
// and not in Markets are traded with the full tick band and the ledger's current market spec version
// (no pinned spec version); a market also in Markets keeps that row's pinned version and tick band.
// JSON form, as in the grant view: "listed" | {"dex": <u16>} | "allDexes".
type MarketSet struct {
	Kind MarketSetKind
	// Dex is the covered dex; only meaningful (and only allowed non-zero) with MarketSetDex.
	Dex uint16
}

// ListedMarkets is the market set that covers only the grant's Markets list.
func ListedMarkets() MarketSet { return MarketSet{} }

// DexMarkets is the market set that covers every market of dex, including markets listed after the grant.
func DexMarkets(dex uint16) MarketSet { return MarketSet{Kind: MarketSetDex, Dex: dex} }

// AllDexMarkets is the market set that covers every market of every dex, including markets listed after the grant.
func AllDexMarkets() MarketSet { return MarketSet{Kind: MarketSetAllDexes} }

func (s MarketSet) String() string {
	switch s.Kind {
	case MarketSetListed:
		return "listed"
	case MarketSetDex:
		return fmt.Sprintf("dex %d", s.Dex)
	case MarketSetAllDexes:
		return "allDexes"
	case MarketSetUnknown:
		return "unknown"
	}
	return fmt.Sprintf("MarketSet(%d)", s.Kind)
}

func (s MarketSet) validate() error {
	switch {
	case s.Kind > MarketSetAllDexes:
		return fmt.Errorf("dexosv1: unknown market set kind %d", s.Kind)
	case s.Kind != MarketSetDex && s.Dex != 0:
		return fmt.Errorf("dexosv1: market set %s does not take a dex (got %d)", s, s.Dex)
	}
	return nil
}

// MarshalJSON writes "listed" | {"dex": n} | "allDexes".
func (s MarketSet) MarshalJSON() ([]byte, error) {
	if err := s.validate(); err != nil {
		return nil, err
	}
	if s.Kind == MarketSetDex {
		return json.Marshal(map[string]uint16{"dex": s.Dex})
	}
	return json.Marshal(s.String())
}

// UnmarshalJSON reads "listed" | {"dex": n} | "allDexes"; anything else is an error.
func (s *MarketSet) UnmarshalJSON(b []byte) error {
	var name string
	if json.Unmarshal(b, &name) == nil {
		switch name {
		case "listed":
			*s = ListedMarkets()
			return nil
		case "allDexes":
			*s = AllDexMarkets()
			return nil
		}
		return fmt.Errorf("dexosv1: unknown market set %s", b)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(b, &obj); err != nil || len(obj) != 1 || obj["dex"] == nil {
		return fmt.Errorf("dexosv1: unknown market set %s", b)
	}
	var dex uint16
	if err := json.Unmarshal(obj["dex"], &dex); err != nil {
		return fmt.Errorf("dexosv1: market set dex %s: %w", obj["dex"], err)
	}
	*s = DexMarkets(dex)
	return nil
}

// GrantLimits grant 的额度。指针为 nil = 不设该项上限。
//
// LimitsVersion 0 or 1 encodes the version 1 layout (byte-identical to SDKs without MarketSet):
// MarketSet must stay Listed and Markets must not be empty. LimitsVersion 2 appends MarketSet;
// with Listed, Markets must not be empty, with Dex / AllDexes it may be empty. Other versions are refused.
// AllMarketsLimits / DexMarketsLimits build version 2 limits for the common "whole dex" cases.
type GrantLimits struct {
	MaxRequestCount     *uint64
	WindowMs            uint64
	MaxOrderLots        *uint64
	MaxOrderQuoteAtoms  *big.Int
	MaxWindowQuoteAtoms *big.Int
	MaxFeeQuoteAtoms    *big.Int
	Markets             []GrantMarket
	LimitsVersion       uint64
	MarketSet           MarketSet
}

// AllMarketsLimits are version 2 limits covering every market of every dex, including markets listed
// after the grant (the Hyperliquid API wallet range). Markets is empty; set the optional caps on the result.
func AllMarketsLimits(windowMs uint64) GrantLimits {
	return GrantLimits{WindowMs: windowMs, LimitsVersion: GrantLimitsV2, MarketSet: AllDexMarkets()}
}

// DexMarketsLimits are version 2 limits covering every market of dex, including markets listed after
// the grant. Markets is empty; set the optional caps on the result.
func DexMarketsLimits(dex uint16, windowMs uint64) GrantLimits {
	return GrantLimits{WindowMs: windowMs, LimitsVersion: GrantLimitsV2, MarketSet: DexMarkets(dex)}
}

// version checks the limits against their layout and returns the limits_version to encode.
func (l GrantLimits) version() (uint64, error) {
	if err := l.MarketSet.validate(); err != nil {
		return 0, err
	}
	switch l.LimitsVersion {
	case 0, GrantLimitsV1:
		if l.MarketSet != ListedMarkets() {
			return 0, fmt.Errorf("dexosv1: market set %s needs LimitsVersion 2", l.MarketSet)
		}
		if len(l.Markets) == 0 {
			return 0, fmt.Errorf("dexosv1: a version 1 grant must list its markets")
		}
		return GrantLimitsV1, nil
	case GrantLimitsV2:
		if l.MarketSet == ListedMarkets() && len(l.Markets) == 0 {
			return 0, fmt.Errorf("dexosv1: a version 2 grant with market set listed must list its markets")
		}
		return GrantLimitsV2, nil
	}
	return 0, fmt.Errorf("dexosv1: unsupported grant limits version %d", l.LimitsVersion)
}

// GrantSpec 账户根发给代理的 Accounts grant(141 GrantCapability)。
type GrantSpec struct {
	Salt                Hash
	Agent               dexos.Address
	Actions             []uint16
	Accounts            []uint32
	ExpiresAtMs         uint64
	Limits              GrantLimits
	ExpectedIssuerEpoch uint64
}

// GrantID grant 的身份,由签发策略、策略纪元与 salt 确定;签名前就能算出,用来回查 grant 是否已生效。
func (n Network) GrantID(policy, policyEpoch uint64, salt Hash) Hash {
	return keccak(textHash(grantIDDomain).bytes(), n.NetworkID[:], n.GenesisHash[:], word(n.LedgerEpoch),
		textHash(string(PrincipalAccount)).bytes(), word(policy), word(policyEpoch), salt[:])
}

// EncodeGrantCapability 141 的规范编码。policy / policyEpoch 是签发 grant 的账户策略(与签它的账户根主体相同)。
func (n Network) EncodeGrantCapability(policy, policyEpoch uint64, g GrantSpec) ([]byte, Hash, error) {
	id := n.GrantID(policy, policyEpoch, g.Salt)
	b, err := encodeGrantCapability(id, 0, g)
	if err != nil {
		return nil, Hash{}, err
	}
	return b, id, nil
}

// encodeGrantCapability is 141 with the grant id and valid_from_ms given (the public encoder always sends 0);
// the golden-byte tests use it to set both to the dex-os fixtures' values.
func encodeGrantCapability(id Hash, validFromMs uint64, g GrantSpec) ([]byte, error) {
	if len(g.Actions) == 0 || len(g.Accounts) == 0 {
		return nil, fmt.Errorf("dexosv1: grant 的动作、账户都不能为空")
	}
	version, err := g.Limits.version()
	if err != nil {
		return nil, err
	}
	actions := slices.Clone(g.Actions)
	slices.Sort(actions)
	if len(slices.Compact(actions)) != len(g.Actions) {
		return nil, fmt.Errorf("dexosv1: grant 的动作有重复")
	}
	b := []byte{0x01, tagGrantCapability}
	b = append(b, id[:]...)
	b = append(b, g.Salt[:]...)
	b = append(b, 0x01)
	b = append(b, g.Agent[:]...)
	b = le32(b, uint32(len(actions)))
	for _, a := range actions {
		b = append(b, 0x01)
		b = le16(b, a)
	}
	b = append(b, 0x01)
	b = le32(b, uint32(len(g.Accounts)))
	for _, a := range g.Accounts {
		b = le32(b, a)
	}
	b = le64(b, 0)
	b = le64(b, validFromMs)
	b = le64(b, g.ExpiresAtMs)
	b = le64(b, version)
	l := g.Limits
	b = optU64(b, l.MaxRequestCount)
	b = le64(b, l.WindowMs)
	b = optU64(b, l.MaxOrderLots)
	for _, v := range []*big.Int{l.MaxOrderQuoteAtoms, l.MaxWindowQuoteAtoms, l.MaxFeeQuoteAtoms} {
		if b, err = optU128(b, v); err != nil {
			return nil, err
		}
	}
	b = le32(b, uint32(len(l.Markets)))
	for _, m := range l.Markets {
		b = le16(b, m.Market)
		b = le64(b, m.SpecVersion)
		b = le32(b, m.MinTick)
		b = le32(b, m.MaxTick)
	}
	if version == GrantLimitsV2 {
		// limits.market_set: u8 tag (0 listed, 1 dex + u16 LE, 2 all dexes), before expected_issuer_epoch.
		b = append(b, byte(l.MarketSet.Kind))
		if l.MarketSet.Kind == MarketSetDex {
			b = le16(b, l.MarketSet.Dex)
		}
	}
	b = le64(b, g.ExpectedIssuerEpoch)
	return b, nil
}

// EncodeRevokeCapability 142 的规范编码;expectedEpoch 是 grant 当前纪元。
func EncodeRevokeCapability(grant Hash, expectedEpoch uint64) []byte {
	b := []byte{0x01, tagRevokeCapability}
	b = append(b, grant[:]...)
	return le64(b, expectedEpoch)
}

func optU64(b []byte, v *uint64) []byte {
	if v == nil {
		return append(b, 0)
	}
	return le64(append(b, 1), *v)
}

func optU128(b []byte, v *big.Int) ([]byte, error) {
	if v == nil {
		return append(b, 0), nil
	}
	if v.Sign() < 0 || v.BitLen() > 128 {
		return nil, fmt.Errorf("dexosv1: 额度 %s 超出 u128", v)
	}
	var be [16]byte
	v.FillBytes(be[:])
	b = append(b, 1)
	for i := 15; i >= 0; i-- {
		b = append(b, be[i])
	}
	return b, nil
}
