package dexosv1

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"testing"

	"github.com/chainupcloud/dex-sdk-go/dexos"
)

// The byte layouts below are transcribed line by line from the dex-os golden tests (commit 0be6f3d8f):
// crates/core/src/engine/security_config/manifest/codec.rs grant_market_set_tests::v1_layout and
// crates/core/tests/security_grant_codec.rs grant_wire. They build bytes by hand with encoding/binary,
// not with the SDK's encoder, so they pin the wire format independently of the implementation.

// rustSpecV1Layout is codec.rs v1_layout(limits_version): the GrantSpec canonical bytes of items 1-16.
func rustSpecV1Layout(limitsVersion uint64) []byte {
	le := binary.LittleEndian
	b := bytes.Repeat([]byte{1}, 32)
	b = append(b, bytes.Repeat([]byte{2}, 32)...)
	b = append(b, 1)
	b = append(b, bytes.Repeat([]byte{3}, 20)...)
	b = le.AppendUint32(b, 2)
	b = append(b, 1)
	b = le.AppendUint16(b, 5)
	b = append(b, 1)
	b = le.AppendUint16(b, 6)
	b = append(b, 1)
	b = le.AppendUint32(b, 2)
	b = le.AppendUint32(b, 2)
	b = le.AppendUint32(b, 9)
	b = le.AppendUint64(b, 0)
	b = le.AppendUint64(b, 100)
	b = le.AppendUint64(b, 200)
	b = le.AppendUint64(b, limitsVersion)
	b = append(b, 1)
	b = le.AppendUint64(b, 10)
	b = le.AppendUint64(b, 1000)
	b = append(b, 1)
	b = le.AppendUint64(b, 7)
	b = append(b, 1)
	b = le.AppendUint64(b, 20) // 20u128 LE: low 8 bytes ...
	b = le.AppendUint64(b, 0)  // ... high 8 bytes
	b = append(b, 0)
	b = append(b, 0)
	b = le.AppendUint32(b, 2)
	b = le.AppendUint16(b, 7)
	b = le.AppendUint64(b, 2)
	b = le.AppendUint32(b, 40)
	b = le.AppendUint32(b, 60)
	b = le.AppendUint16(b, 0x0102)
	b = le.AppendUint64(b, 3)
	b = le.AppendUint32(b, 1)
	b = le.AppendUint32(b, math.MaxUint32)
	return b
}

// rustSpec is codec.rs spec(limits_version, market_set) in SDK terms; grant_id [1;32] and
// valid_from_ms 100 are passed to encodeGrantCapability, which the public encoder fixes to the
// computed id and 0.
func rustSpec(limitsVersion uint64, set MarketSet) (Hash, GrantSpec) {
	var id Hash
	for i := range id {
		id[i] = 1
	}
	var g GrantSpec
	for i := range g.Salt {
		g.Salt[i] = 2
	}
	for i := range g.Agent {
		g.Agent[i] = 3
	}
	g.Actions = []uint16{6, 5}
	g.Accounts = []uint32{2, 9}
	g.ExpiresAtMs = 200
	reqs, lots := uint64(10), uint64(7)
	g.Limits = GrantLimits{
		MaxRequestCount:    &reqs,
		WindowMs:           1000,
		MaxOrderLots:       &lots,
		MaxOrderQuoteAtoms: big.NewInt(20),
		Markets: []GrantMarket{
			{Market: 7, SpecVersion: 2, MinTick: 40, MaxTick: 60},
			{Market: 0x0102, SpecVersion: 3, MinTick: 1, MaxTick: math.MaxUint32},
		},
		LimitsVersion: limitsVersion,
		MarketSet:     set,
	}
	g.ExpectedIssuerEpoch = 4
	return id, g
}

// specBytes strips the command header [1, 141] and the trailing expected_issuer_epoch.
func specBytes(t *testing.T, cmd []byte) []byte {
	t.Helper()
	if len(cmd) < 10 || cmd[0] != 1 || cmd[1] != 141 || binary.LittleEndian.Uint64(cmd[len(cmd)-8:]) != 4 {
		t.Fatalf("not a 141 command with issuer epoch 4: %x", cmd)
	}
	return cmd[2 : len(cmd)-8]
}

// codec.rs a_version_1_grant_keeps_its_bytes_and_reads_as_listed: version 1 (also when LimitsVersion
// is left 0, as every caller before MarketSet did) has no market set bytes.
func TestGrantVersion1KeepsTheRustGoldenBytes(t *testing.T) {
	want := rustSpecV1Layout(1)
	for _, v := range []uint64{0, GrantLimitsV1} {
		id, g := rustSpec(v, ListedMarkets())
		cmd, err := encodeGrantCapability(id, 100, g)
		if err != nil {
			t.Fatal(err)
		}
		if got := specBytes(t, cmd); !bytes.Equal(got, want) {
			t.Fatalf("LimitsVersion %d:\n got %x\nwant %x", v, got, want)
		}
	}
}

// codec.rs a_version_2_grant_appends_the_market_set_after_the_limits.
func TestGrantVersion2AppendsTheMarketSetLikeRust(t *testing.T) {
	for _, c := range []struct {
		set  MarketSet
		tail []byte
	}{
		{ListedMarkets(), []byte{0}},
		{DexMarkets(3), []byte{1, 3, 0}},
		{DexMarkets(0x0102), []byte{1, 2, 1}},
		{AllDexMarkets(), []byte{2}},
	} {
		id, g := rustSpec(GrantLimitsV2, c.set)
		cmd, err := encodeGrantCapability(id, 100, g)
		if err != nil {
			t.Fatalf("%s: %v", c.set, err)
		}
		want := append(rustSpecV1Layout(2), c.tail...)
		if got := specBytes(t, cmd); !bytes.Equal(got, want) {
			t.Fatalf("%s:\n got %x\nwant %x", c.set, got, want)
		}
	}
}

// rustGrantWire is security_grant_codec.rs grant_wire(): a whole 141 command, version 1, no markets.
func rustGrantWire() []byte {
	le := binary.LittleEndian
	b := []byte{1, 141}
	b = append(b, bytes.Repeat([]byte{7}, 32)...)
	b = append(b, bytes.Repeat([]byte{8}, 32)...)
	b = append(b, 1)
	b = append(b, bytes.Repeat([]byte{9}, 20)...)
	b = le.AppendUint32(b, 1)
	b = append(b, 1)
	b = le.AppendUint16(b, 5)
	b = append(b, 1)
	b = le.AppendUint32(b, 1)
	b = le.AppendUint32(b, 2)
	b = le.AppendUint64(b, 0)
	b = le.AppendUint64(b, 100)
	b = le.AppendUint64(b, 200)
	b = le.AppendUint64(b, 1)
	b = append(b, 0)
	b = le.AppendUint64(b, 1000)
	b = append(b, 0, 0, 0, 0)
	b = le.AppendUint32(b, 0)
	b = le.AppendUint64(b, 1)
	return b
}

// security_grant_codec.rs a_version_2_grant_command_carries_its_market_set_before_the_issuer_epoch:
// limits_version set to 2 and the market set inserted before expected_issuer_epoch. The fixture has
// no markets, so Listed (which the execution layer rejects with InvalidPolicy) is refused by the SDK.
func TestGrantVersion2CommandMatchesRustWithTheMarketSetBeforeTheIssuerEpoch(t *testing.T) {
	var id Hash
	for i := range id {
		id[i] = 7
	}
	g := GrantSpec{Actions: []uint16{ActionPlaceOrder}, Accounts: []uint32{2}, ExpiresAtMs: 200, ExpectedIssuerEpoch: 1}
	for i := range g.Salt {
		g.Salt[i] = 8
	}
	for i := range g.Agent {
		g.Agent[i] = 9
	}
	rustV2 := func(tail []byte) []byte {
		b := rustGrantWire()
		epoch := append([]byte(nil), b[len(b)-8:]...)
		b = b[:len(b)-8]
		version := 2 + 32 + 32 + 21 + 4 + 3 + 9 + 24
		binary.LittleEndian.PutUint64(b[version:version+8], 2)
		b = append(b, tail...)
		return append(b, epoch...)
	}
	for _, c := range []struct {
		limits GrantLimits
		tail   []byte
	}{
		{DexMarketsLimits(3, 1000), []byte{1, 3, 0}},
		{AllMarketsLimits(1000), []byte{2}},
	} {
		g.Limits = c.limits
		got, err := encodeGrantCapability(id, 100, g)
		if err != nil {
			t.Fatalf("%s: %v", c.limits.MarketSet, err)
		}
		if want := rustV2(c.tail); !bytes.Equal(got, want) {
			t.Fatalf("%s:\n got %x\nwant %x", c.limits.MarketSet, got, want)
		}
	}
	g.Limits = GrantLimits{WindowMs: 1000, LimitsVersion: GrantLimitsV2}
	if _, err := encodeGrantCapability(id, 100, g); err == nil {
		t.Fatal("version 2 + listed + no markets must be refused")
	}
}

func TestGrantLimitsVersionAndMarketSetMustAgree(t *testing.T) {
	net := vectorNetwork(t)
	base := GrantSpec{Actions: []uint16{ActionPlaceOrder}, Accounts: []uint32{2}, ExpiresAtMs: 200}
	one := []GrantMarket{{Market: 7, SpecVersion: 1, MinTick: 1, MaxTick: math.MaxUint32}}
	for _, c := range []struct {
		name   string
		limits GrantLimits
		ok     bool
	}{
		{"v1 listed", GrantLimits{WindowMs: 1000, Markets: one}, true},
		{"v1 no markets", GrantLimits{WindowMs: 1000}, false},
		{"v1 dex", GrantLimits{WindowMs: 1000, Markets: one, MarketSet: DexMarkets(3)}, false},
		{"unset version all dexes", GrantLimits{WindowMs: 1000, MarketSet: AllDexMarkets()}, false},
		{"v2 listed with markets", GrantLimits{WindowMs: 1000, Markets: one, LimitsVersion: 2}, true},
		{"v2 listed no markets", GrantLimits{WindowMs: 1000, LimitsVersion: 2}, false},
		{"v2 dex 0 no markets", DexMarketsLimits(0, 1000), true},
		{"v2 all dexes narrowed", GrantLimits{WindowMs: 1000, Markets: one, LimitsVersion: 2, MarketSet: AllDexMarkets()}, true},
		{"v2 unknown kind", GrantLimits{WindowMs: 1000, LimitsVersion: 2, MarketSet: MarketSet{Kind: 3}}, false},
		{"v2 all dexes with dex", GrantLimits{WindowMs: 1000, LimitsVersion: 2, MarketSet: MarketSet{Kind: MarketSetAllDexes, Dex: 3}}, false},
		{"v3", GrantLimits{WindowMs: 1000, Markets: one, LimitsVersion: 3}, false},
	} {
		g := base
		g.Limits = c.limits
		if _, _, err := net.EncodeGrantCapability(1, 1, g); (err == nil) != c.ok {
			t.Errorf("%s: err %v, want ok=%v", c.name, err, c.ok)
		}
	}
}

func TestMarketSetJSON(t *testing.T) {
	for _, c := range []struct {
		set  MarketSet
		json string
	}{
		{ListedMarkets(), `"listed"`},
		{DexMarkets(3), `{"dex":3}`},
		{DexMarkets(0), `{"dex":0}`},
		{AllDexMarkets(), `"allDexes"`},
	} {
		b, err := json.Marshal(c.set)
		if err != nil || string(b) != c.json {
			t.Fatalf("marshal %s: %s %v", c.set, b, err)
		}
		var back MarketSet
		if err := json.Unmarshal([]byte(c.json), &back); err != nil || back != c.set {
			t.Fatalf("unmarshal %s: %+v %v", c.json, back, err)
		}
	}
	for _, bad := range []string{`"dex"`, `"all"`, `3`, `{}`, `{"dex":-1}`, `{"dex":65536}`, `{"dex":3,"x":1}`, `{"market":3}`, `null`} {
		var s MarketSet
		if err := json.Unmarshal([]byte(bad), &s); err == nil {
			t.Errorf("%s decoded as %+v", bad, s)
		}
	}
}

func TestSecurityGrantsReadsTheMarketSet(t *testing.T) {
	f, c := newFake(t)
	row := func(id byte, version, set string) string {
		limits := `"markets":[{"market":7,"marketSpecVersion":"2","minTick":1,"maxTick":4294967295}]`
		if set != "" {
			limits += `,"marketSet":` + set
		}
		return fmt.Sprintf(`{"grantId":"0x%064x","epoch":"1","issuerEpoch":"1","status":"Active","grantee":{"agent":"0x%040x"},`+
			`"actions":[{"namespace":1,"id":5}],"scope":{"accounts":[2]},"expiresAtMs":"9","limitsVersion":%q,"limits":{%s},"reclaimable":null}`,
			id, id, version, limits)
	}
	body := func(rows ...string) string {
		s := `{"policyId":"7","issuerEpoch":"1","liveGrants":1,"occupiedGrants":1,"maxGrantsPerIssuer":8,"maxLiveGrantsPerPolicy":4,"grants":[`
		for i, r := range rows {
			if i > 0 {
				s += ","
			}
			s += r
		}
		return s + "]}"
	}
	resp := body(row(1, "1", ""), row(2, "1", `"listed"`), row(3, "2", `{"dex":3}`), row(4, "2", `"allDexes"`), row(5, "2", `"listed"`))
	f.routes["/v1/grants"] = func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, resp) }
	gs, err := c.SecurityGrants(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	want := []struct {
		version uint64
		set     MarketSet
	}{{1, ListedMarkets()}, {1, ListedMarkets()}, {2, DexMarkets(3)}, {2, AllDexMarkets()}, {2, ListedMarkets()}}
	if len(gs.Grants) != len(want) {
		t.Fatalf("%d grants", len(gs.Grants))
	}
	for i, w := range want {
		g := gs.Grants[i]
		if g.LimitsVersion != w.version || g.MarketSet != w.set || len(g.Markets) != 1 || g.Markets[0].Market != 7 {
			t.Errorf("grant %d: version %d set %s markets %+v", i+1, g.LimitsVersion, g.MarketSet, g.Markets)
		}
	}
	if gs.Grants[2].Agent != (dexos.Address{19: 3}) {
		t.Errorf("agent %s", gs.Grants[2].Agent.Hex())
	}

	resp = body(row(1, "2", `"everything"`), row(2, "2", `"allDexes"`))
	gs, err = c.SecurityGrants(context.Background(), 7)
	if err != nil {
		t.Fatalf("a market set this SDK does not know must not fail the list: %v", err)
	}
	if len(gs.Grants) != 2 || gs.Grants[0].MarketSet.Kind != MarketSetUnknown || gs.Grants[1].MarketSet != AllDexMarkets() {
		t.Fatalf("grants %+v", gs.Grants)
	}
	if err := gs.Grants[0].MarketSet.validate(); err == nil {
		t.Fatal("an unknown market set read from a view must not be encodable")
	}
}
