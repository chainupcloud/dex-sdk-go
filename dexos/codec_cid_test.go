package dexos

import (
	"encoding/binary"
	"encoding/hex"
	"reflect"
	"strings"
	"testing"
)

// The two golden encodings below are copied verbatim from dex-os
// docs/proposals/2026-12-01-cancel-by-client-order-id/report-cid-exec.md, section "C1 编码金样",
// on branch feat/cid-client-target at commit b69e0e888e188a47160b15c32973b7ff5345c5f7
// ("feat: client order id target and the 0xE5 codec"). dex-os pins the same bytes in
// crates/core/src/codec.rs: batch_replace3_with_a_client_order_id_takes_0xe5_with_pinned_bytes and
// a_client_target_without_a_client_order_id_on_new_orders_stays_on_0xe4.
const (
	goldenReplace3Cid              = "01e5b1040000008435d79a0100000300000002030003712d37000000000000000300010300683c010000000000000001000100000002030003712d35fd2600000a00000000000000020002000000030000fc2600000a00000000000000020003712d38030001062700000400000000000000000100"
	goldenReplace3ClientTargetOnE4 = "01e4b1040000008435d79a0100000100000002030003712d370000000001000000030000fc2600000a000000000000000200"
)

func goldenCidInputs() ([]OrderTarget, []BatchModify3, []BatchOrder) {
	id := NewOrderID(3, 0)
	return []OrderTarget{
			{Client: &ClientTarget{Market: 3, ClientOrderID: "q-7"}},
			{OrderID: &id},
			{Ref: &CommandRef{Market: 3, Seq: 81000, Sub: 0, Item: 1}},
		},
		[]BatchModify3{{Target: OrderTarget{Client: &ClientTarget{Market: 3, ClientOrderID: "q-5"}}, Price: 9981, Lots: 10, TIF: PostOnly}},
		[]BatchOrder{
			{Market: 3, Side: Buy, Price: 9980, Lots: 10, TIF: PostOnly, ClientOrderID: "q-8"},
			{Market: 3, Side: Sell, Price: 9990, Lots: 4, TIF: GTC, ReduceOnly: true},
		}
}

func TestEncodeBatchReplace3CidMatchesTheDexOSGolden(t *testing.T) {
	cancels, modifies, orders := goldenCidInputs()
	got := hex.EncodeToString(EncodeBatchReplace3(1201, 1764547200000, cancels, modifies, orders))
	if got != goldenReplace3Cid {
		t.Fatalf("0xE5 bytes drifted from the dex-os golden:\n got %s\nwant %s", got, goldenReplace3Cid)
	}
}

func TestEncodeBatchReplace3ClientTargetWithoutNamedOrdersStaysOnE4(t *testing.T) {
	got := hex.EncodeToString(EncodeBatchReplace3(1201, 1764547200000,
		[]OrderTarget{{Client: &ClientTarget{Market: 3, ClientOrderID: "q-7"}}}, nil,
		[]BatchOrder{{Market: 3, Side: Buy, Price: 9980, Lots: 10, TIF: PostOnly}}))
	if got != goldenReplace3ClientTargetOnE4 {
		t.Fatalf("0xE4 with a client target drifted from the dex-os golden:\n got %s\nwant %s", got, goldenReplace3ClientTargetOnE4)
	}
}

// Without any client order id the encoder must produce the exact pre-0xE5 bytes; the literal is
// TestEncodeBatchReplace3Pinned's, so an Id/Ref-only command cannot move to 0xE5 or grow slots.
func TestEncodeBatchReplace3WithoutClientOrderIDsIsByteIdenticalToBefore(t *testing.T) {
	order := NewOrderID(0, 9)
	cancels := []OrderTarget{{OrderID: &order}, {Ref: &CommandRef{Market: 7, Seq: 77, Sub: 2, Item: 1}}}
	modifies := []BatchModify3{{Target: OrderTarget{Ref: &CommandRef{Market: 7, Seq: 76}}, Price: 51000, Lots: 5, TIF: PostOnly, ReduceOnly: true}}
	orders := []BatchOrder{{Market: 7, Side: Sell, Price: 52000, Lots: 3, TIF: GTC, ClientOrderID: ""}}
	const before = "01e404000000d307000000000000020000000009000000000000000107004d0000000000000002000100010000000107004c00000000000000000000" +
		"0038c70000050000000000000002010100000007000120cb000003000000000000000000"
	if got := hex.EncodeToString(EncodeBatchReplace3(4, 2003, cancels, modifies, orders)); got != before {
		t.Fatalf("Id/Ref-only BatchReplace3 changed:\n got %s\nwant %s", got, before)
	}
}

// Only BatchReplace3 signs client order ids; the older encoders never carry one.
func TestOlderEncodersIgnoreTheClientOrderID(t *testing.T) {
	plain := []BatchOrder{{Market: 7, Side: Sell, Price: 52000, Lots: 3, TIF: GTC}}
	named := []BatchOrder{{Market: 7, Side: Sell, Price: 52000, Lots: 3, TIF: GTC, ClientOrderID: "q-1"}}
	if hex.EncodeToString(EncodeBatchPlace(4, 2003, named)) != hex.EncodeToString(EncodeBatchPlace(4, 2003, plain)) ||
		hex.EncodeToString(EncodeBatchReplace(4, 2003, nil, named)) != hex.EncodeToString(EncodeBatchReplace(4, 2003, nil, plain)) ||
		hex.EncodeToString(EncodeBatchReplace2(4, 2003, nil, nil, named)) != hex.EncodeToString(EncodeBatchReplace2(4, 2003, nil, nil, plain)) {
		t.Fatal("BatchPlace / BatchReplace / BatchReplace2 must not encode a client order id")
	}
}

func TestBatchReplace3RoundTripsEveryTargetKind(t *testing.T) {
	cancels, modifies, orders := goldenCidInputs()
	for name, c := range map[string]struct {
		cancels  []OrderTarget
		modifies []BatchModify3
		orders   []BatchOrder
	}{
		"0xE5 with all three targets": {cancels, modifies, orders},
		"0xE4 with a client target":   {cancels[:1], nil, []BatchOrder{{Market: 3, Side: Buy, Price: 1, Lots: 1}}},
		"client target of 36 bytes":   {[]OrderTarget{{Client: &ClientTarget{Market: 65535, ClientOrderID: strings.Repeat("Az09._:/-", 4)}}}, nil, nil},
	} {
		raw := EncodeBatchReplace3(1201, 1764547200000, c.cancels, c.modifies, c.orders)
		got, err := decodeBatchReplace3(raw)
		if err != "" {
			t.Fatalf("%s: %s", name, err)
		}
		if !reflect.DeepEqual(got.cancels, c.cancels) || !reflect.DeepEqual(got.modifies, c.modifies) || !reflect.DeepEqual(got.orders, c.orders) {
			t.Fatalf("%s: round trip changed the command\n got %+v %+v %+v\nwant %+v %+v %+v", name,
				got.cancels, got.modifies, got.orders, c.cancels, c.modifies, c.orders)
		}
	}
}

func TestOrderTargetValidity(t *testing.T) {
	id := NewOrderID(3, 1)
	ref := &CommandRef{Market: 3, Seq: 1}
	client := func(s string) *ClientTarget { return &ClientTarget{Market: 3, ClientOrderID: s} }
	for name, c := range map[string]struct {
		target OrderTarget
		valid  bool
	}{
		"order id":                 {OrderTarget{OrderID: &id}, true},
		"ref":                      {OrderTarget{Ref: ref}, true},
		"client":                   {OrderTarget{Client: client("q-7")}, true},
		"none":                     {OrderTarget{}, false},
		"order id and client":      {OrderTarget{OrderID: &id, Client: client("q-7")}, false},
		"ref and client":           {OrderTarget{Ref: ref, Client: client("q-7")}, false},
		"empty client order id":    {OrderTarget{Client: client("")}, false},
		"client order id too long": {OrderTarget{Client: client(strings.Repeat("a", 37))}, false},
		"client order id space":    {OrderTarget{Client: client("q 7")}, false},
	} {
		if c.target.Valid() != c.valid {
			t.Errorf("%s: Valid() = %v, want %v", name, !c.valid, c.valid)
		}
	}
}

func TestValidClientOrderID(t *testing.T) {
	for _, ok := range []string{"a", "q-7", "3:1a2b3c4d:z:b1", "A.b_c:d/e-f", strings.Repeat("9", 36)} {
		if !ValidClientOrderID(ok) {
			t.Errorf("%q should be accepted", ok)
		}
	}
	for _, bad := range []string{"", strings.Repeat("9", 37), "q 7", "q#7", "q+7", "名字", "q\x007", "q,7"} {
		if ValidClientOrderID(bad) {
			t.Errorf("%q should be refused", bad)
		}
	}
}

type replace3 struct {
	cancels  []OrderTarget
	modifies []BatchModify3
	orders   []BatchOrder
}

// decodeBatchReplace3 reads the layout dex-os read_order_target / BatchReplace3(Cid) decode, independently of the encoder.
func decodeBatchReplace3(b []byte) (replace3, string) {
	var out replace3
	pos := 0
	take := func(n int) []byte {
		if pos+n > len(b) {
			panic("short")
		}
		pos += n
		return b[pos-n : pos]
	}
	u8 := func() byte { return take(1)[0] }
	u16 := func() uint16 { return binary.LittleEndian.Uint16(take(2)) }
	u32 := func() uint32 { return binary.LittleEndian.Uint32(take(4)) }
	u64 := func() uint64 { return binary.LittleEndian.Uint64(take(8)) }
	name := func() (string, string) {
		n := int(u8())
		if n > MaxClientOrderIDLen {
			return "", "BadLength"
		}
		return string(take(n)), ""
	}
	target := func() (OrderTarget, string) {
		switch u8() {
		case 0:
			id := OrderID(u64())
			return OrderTarget{OrderID: &id}, ""
		case 1:
			return OrderTarget{Ref: &CommandRef{Market: u16(), Seq: u64(), Sub: u16(), Item: u16()}}, ""
		case 2:
			market := u16()
			s, err := name()
			if err == "" && !ValidClientOrderID(s) {
				err = "NonCanonicalEncoding"
			}
			return OrderTarget{Client: &ClientTarget{Market: market, ClientOrderID: s}}, err
		default:
			return OrderTarget{}, "BadTag"
		}
	}
	if u8() != codecVersion {
		return out, "codec version"
	}
	tag := u8()
	if tag != tagBatchReplace3 && tag != tagBatchReplace3Cid {
		return out, "tag"
	}
	_, _ = u32(), u64()
	for n := u32(); n > 0; n-- {
		t, err := target()
		if err != "" {
			return out, err
		}
		out.cancels = append(out.cancels, t)
	}
	for n := u32(); n > 0; n-- {
		t, err := target()
		if err != "" {
			return out, err
		}
		out.modifies = append(out.modifies, BatchModify3{Target: t, Price: u32(), Lots: u64(), TIF: TimeInForce(u8()), ReduceOnly: u8() == 1})
	}
	named := false
	for n := u32(); n > 0; n-- {
		o := BatchOrder{Market: u16(), Side: Side(u8()), Price: u32(), Lots: u64(), TIF: TimeInForce(u8()), ReduceOnly: u8() == 1}
		if tag == tagBatchReplace3Cid {
			s, err := name()
			if err != "" {
				return out, err
			}
			o.ClientOrderID, named = s, named || s != ""
		}
		out.orders = append(out.orders, o)
	}
	if tag == tagBatchReplace3Cid && !named {
		return out, "NonCanonicalEncoding: 0xE5 without any client order id"
	}
	if pos != len(b) {
		return out, "trailing bytes"
	}
	return out, ""
}
