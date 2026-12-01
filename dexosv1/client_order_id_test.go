package dexosv1

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/chainupcloud/dex-sdk-go/dexos"
)

func TestSignReplace3SignsNewOrderClientOrderIDsAs0xE5(t *testing.T) {
	_, w, btc := newActionWriter(t, 0, 1793680000123)
	old := uint64(101)
	a, err := w.SignReplace3(btc,
		[]OrderTarget{ByClientOrderID("q-7"), {OrderID: &old}, {Ref: &CommandRef{Seq: 77, Sub: 2, Item: 1}}},
		[]ModifyTarget{{Target: ByClientOrderID("q-5"), Price: 64900, Lots: 200, TIF: dexos.PostOnly}},
		[]OrderRequest{
			{Market: btc, Side: dexos.Buy, Price: 64800, Lots: 100, TIF: dexos.PostOnly, ClientOrderID: "q-8"},
			{Market: btc, Side: dexos.Sell, Price: 65100, Lots: 100, TIF: dexos.GTC},
		}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	mk := btc.SigningMarketID
	oldID := dexos.NewOrderID(mk, 101)
	want := dexos.EncodeBatchReplace3(dexos.ActorPlaceholder, a.NowMs,
		[]dexos.OrderTarget{
			{Client: &dexos.ClientTarget{Market: mk, ClientOrderID: "q-7"}},
			{OrderID: &oldID},
			{Ref: &dexos.CommandRef{Market: mk, Seq: 77, Sub: 2, Item: 1}},
		},
		[]dexos.BatchModify3{{Target: dexos.OrderTarget{Client: &dexos.ClientTarget{Market: mk, ClientOrderID: "q-5"}}, Price: 64900, Lots: 200, TIF: dexos.PostOnly}},
		[]dexos.BatchOrder{
			{Market: mk, Side: dexos.Buy, Price: 64800, Lots: 100, TIF: dexos.PostOnly, ClientOrderID: "q-8"},
			{Market: mk, Side: dexos.Sell, Price: 65100, Lots: 100, TIF: dexos.GTC},
		})
	if hex0x(a.Command) != hex0x(want) || a.Command[1] != 0xE5 {
		t.Fatalf("a new order with a client order id must be signed as 0xE5:\n got %s\nwant %s", hex0x(a.Command), hex0x(want))
	}
	body := m(decodeJSON(t, a.Body))
	cancels := body["cancels"].([]any)
	if c := m(cancels[0]); len(c) != 1 || c["clientOrderId"] != "q-7" || cancels[1] != "101" {
		t.Fatalf("cancel by client order id on the wire: %v", cancels)
	}
	mod := m(body["modifies"].([]any)[0])
	if mod["clientOrderId"] != "q-5" || mod["orderId"] != nil || mod["ref"] != nil {
		t.Fatalf("modify by client order id carries only clientOrderId as its target: %v", mod)
	}
	if o := m(body["orders"].([]any)[0]); o["clientOrderId"] != "q-8" {
		t.Fatalf("new order keeps its clientOrderId on the wire: %v", o)
	}
}

func TestSignReplace3WithoutClientOrderIDsStaysOn0xE4(t *testing.T) {
	_, w, btc := newActionWriter(t, 0, 1793680000123)
	a, err := w.SignReplace3(btc, []OrderTarget{ByClientOrderID("q-7")}, nil,
		[]OrderRequest{{Market: btc, Side: dexos.Buy, Price: 64800, Lots: 100, TIF: dexos.PostOnly}}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if a.Command[1] != 0xE4 {
		t.Fatalf("a client target alone does not move the command to 0xE5: %s", hex0x(a.Command))
	}
}

func TestSignReplace3RefusesBadClientOrderIDsBeforeSigning(t *testing.T) {
	_, w, btc := newActionWriter(t, 0, 1793680000123)
	old := uint64(101)
	order := func(cid string) OrderRequest {
		return OrderRequest{Market: btc, Side: dexos.Buy, Price: 64800, Lots: 100, TIF: dexos.PostOnly, ClientOrderID: cid}
	}
	for name, c := range map[string]struct {
		cancels  []OrderTarget
		modifies []ModifyTarget
		orders   []OrderRequest
	}{
		"order id and client order id":        {cancels: []OrderTarget{{OrderID: &old, ClientOrderID: "q-7"}}},
		"ref and client order id":             {cancels: []OrderTarget{{Ref: &CommandRef{Seq: 1}, ClientOrderID: "q-7"}}},
		"client target with a space":          {cancels: []OrderTarget{ByClientOrderID("q 7")}},
		"client target of 37 bytes":           {cancels: []OrderTarget{ByClientOrderID(strings.Repeat("a", 37))}},
		"same client target twice":            {cancels: []OrderTarget{ByClientOrderID("q-7")}, modifies: []ModifyTarget{{Target: ByClientOrderID("q-7"), Price: 1, Lots: 1}}},
		"new order client order id invalid":   {orders: []OrderRequest{order("q#8")}},
		"two new orders with the same name":   {orders: []OrderRequest{order("q-8"), order("q-8")}},
		"cancel wrapper without any name":     {},
		"modify wrapper with an invalid name": {modifies: []ModifyTarget{{Target: ByClientOrderID(""), Price: 1, Lots: 1}}},
	} {
		var err error
		switch name {
		case "cancel wrapper without any name":
			_, err = w.CancelByClientOrderID(btc, nil, time.Time{})
		case "modify wrapper with an invalid name":
			_, err = w.ModifyByClientOrderID(btc, "", 1, 1, dexos.GTC, false, time.Time{})
		default:
			_, err = w.SignReplace3(btc, c.cancels, c.modifies, c.orders, time.Time{})
		}
		if err == nil {
			t.Fatalf("%s: must be refused before signing", name)
		}
	}
	if w.nonces.Last() != 0 {
		t.Fatalf("refusals before signing must not consume a nonce: %d", w.nonces.Last())
	}
}

func TestCancelAndModifyByClientOrderIDWrapBatchReplace3(t *testing.T) {
	_, w, btc := newActionWriter(t, 0, 1793680000123)
	mk := btc.SigningMarketID
	c, err := w.CancelByClientOrderID(btc, []string{"q-7", "q-9"}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	want := dexos.EncodeBatchReplace3(dexos.ActorPlaceholder, c.NowMs,
		[]dexos.OrderTarget{{Client: &dexos.ClientTarget{Market: mk, ClientOrderID: "q-7"}}, {Client: &dexos.ClientTarget{Market: mk, ClientOrderID: "q-9"}}}, nil, nil)
	if hex0x(c.Command) != hex0x(want) || c.Cancels != 2 || c.Modifies != 0 || c.Places != 0 {
		t.Fatalf("CancelByClientOrderID:\n got %s %+v\nwant %s", hex0x(c.Command), c, hex0x(want))
	}
	mo, err := w.ModifyByClientOrderID(btc, "q-5", 64900, 200, dexos.PostOnly, true, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	want = dexos.EncodeBatchReplace3(dexos.ActorPlaceholder, mo.NowMs, nil,
		[]dexos.BatchModify3{{Target: dexos.OrderTarget{Client: &dexos.ClientTarget{Market: mk, ClientOrderID: "q-5"}}, Price: 64900, Lots: 200, TIF: dexos.PostOnly, ReduceOnly: true}}, nil)
	if hex0x(mo.Command) != hex0x(want) || mo.Modifies != 1 {
		t.Fatalf("ModifyByClientOrderID:\n got %s\nwant %s", hex0x(mo.Command), hex0x(want))
	}
}

const assignedOrders = `"orders":[{"item":0,"market":3,"orderId":"844424930131968","clientOrderId":"q-8"},{"item":1,"market":3,"rejected":"InvalidPrice"}]`

func TestSubmitCommandReadsTheAssignedOrderIDs(t *testing.T) {
	cmd := waitMatchCommand()
	accepted := func(extra string) string {
		return fmt.Sprintf(`{"status":"Accepted","requestId":"%s","seq":"81000","sub":0,"executionKnown":false,"duplicate":false%s}`, cmd.ActionID.Hex(), extra)
	}
	c, _ := waitMatchServer(t, http.StatusAccepted, accepted(","+assignedOrders))
	ack, err := c.SubmitCommand(context.Background(), cmd)
	if err != nil {
		t.Fatal(err)
	}
	if ack.OrdersPending || len(ack.Orders) != 2 {
		t.Fatalf("ack %+v", ack)
	}
	first, second := ack.Orders[0], ack.Orders[1]
	if first.Item != 0 || first.Market != 3 || first.OrderID == nil || *first.OrderID != dexos.NewOrderID(3, 0) || first.ClientOrderID != "q-8" || first.Rejected != "" {
		t.Fatalf("assigned order: %+v", first)
	}
	if second.Item != 1 || second.OrderID != nil || second.Rejected != "InvalidPrice" || second.ClientOrderID != "" {
		t.Fatalf("item refused before an id was assigned: %+v", second)
	}

	for name, c := range map[string]struct {
		body    string
		pending bool
	}{
		"old gateway, no orders": {accepted(""), false},
		"orders pending":         {accepted(`,"ordersPending":true`), true},
		"orders unreadable":      {accepted(`,"orders":[{"item":0,"market":3}]`), true},
		"order id off market":    {accepted(`,"orders":[{"item":0,"market":4,"orderId":"844424930131968"}]`), true},
	} {
		client, _ := waitMatchServer(t, http.StatusAccepted, c.body)
		ack, err := client.SubmitCommand(context.Background(), cmd)
		if err != nil {
			t.Fatalf("%s: a sequenced command is accepted whatever its orders say: %v", name, err)
		}
		if ack.Orders != nil || ack.OrdersPending != c.pending || ack.Seq != 81000 {
			t.Fatalf("%s: %+v", name, ack)
		}
	}
}

func TestSubmitCommandDuplicateCarriesTheOriginalOrderIDs(t *testing.T) {
	cmd := waitMatchCommand()
	body := fmt.Sprintf(`{"status":"Executed","requestId":"%s","seq":"79","sub":1,"duplicate":true,"outcome":"Succeeded",%s}`, cmd.ActionID.Hex(), assignedOrders)
	c, _ := waitMatchServer(t, http.StatusOK, body)
	ack, err := c.SubmitCommand(context.Background(), cmd)
	if err != nil {
		t.Fatal(err)
	}
	if !ack.Duplicate || len(ack.Orders) != 2 || len(ack.Receipt.Orders) != 2 || *ack.Orders[0].OrderID != dexos.NewOrderID(3, 0) {
		t.Fatalf("duplicate ack %+v", ack)
	}
}

func TestCommandReceiptItemsDecodeWithAvgPriceAndClientTargets(t *testing.T) {
	raw := `{"status":"Executed","stage":"matched","seq":"81001","sub":0,"outcome":"Succeeded",` + assignedOrders + `,"items":[
		{"inputIndex":0,"kind":"cancel","accountId":1201,"market":3,"recordSub":1,"orderId":"844424930131968","clientOrderId":"q-7","state":"canceled","canceledLots":10},
		{"inputIndex":1,"kind":"cancel","accountId":1201,"market":3,"recordSub":null,"ref":{"market":3,"seq":"81000","sub":0,"item":1},"state":"rejected","reason":"ReferenceOutOfRange"},
		{"inputIndex":0,"kind":"modify","accountId":1201,"market":3,"recordSub":3,"replacedOrderId":"844424930131969","orderId":"844424930197507","state":"accepted","filledLots":0,"resting":true},
		{"inputIndex":0,"kind":"place","accountId":1201,"market":3,"recordSub":5,"orderId":"844424930197509","clientOrderId":"q-8","state":"accepted","filledLots":6,"avgPrice":9979,"resting":true},
		{"inputIndex":1,"kind":"place","accountId":1201,"market":3,"recordSub":6,"orderId":"844424930197510","state":"accepted","filledLots":0,"resting":true}]}`
	r, err := decodeReceipt([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Orders) != 2 || r.Orders[0].ClientOrderID != "q-8" {
		t.Fatalf("receipt orders: %+v", r.Orders)
	}
	items, err := r.DecodeItems()
	if err != nil {
		t.Fatal(err)
	}
	byCid, byRef, modify, filled, unfilled := items[0], items[1], items[2], items[3], items[4]
	if byCid.ClientOrderID != "q-7" || byCid.OrderID == nil || *byCid.OrderID != dexos.NewOrderID(3, 0) || *byCid.CanceledLots != 10 {
		t.Fatalf("cancel by client order id: %+v", byCid)
	}
	if byRef.Ref == nil || *byRef.Ref != (dexos.CommandRef{Market: 3, Seq: 81000, Item: 1}) || byRef.Reason != "ReferenceOutOfRange" || byRef.RecordSub != nil {
		t.Fatalf("cancel by ref: %+v", byRef)
	}
	if modify.ReplacedOrderID == nil || *modify.ReplacedOrderID != dexos.NewOrderID(3, 1) || modify.AvgPrice != nil {
		t.Fatalf("modify: %+v", modify)
	}
	if filled.AvgPrice == nil || *filled.AvgPrice != 9979 || *filled.FilledLots != 6 || filled.ClientOrderID != "q-8" {
		t.Fatalf("filled new order carries avgPrice: %+v", filled)
	}
	if unfilled.AvgPrice != nil {
		t.Fatalf("no fill, no avgPrice: %+v", unfilled)
	}

	old, err := decodeReceipt([]byte(`{"status":"Executed","seq":"5","sub":0,"items":[{"inputIndex":0,"kind":"place","accountId":1,"market":3,"orderId":"844424930131968","state":"accepted","filledLots":0,"resting":true}]}`))
	if err != nil || old.Orders != nil {
		t.Fatalf("a receipt without orders reads as before: %+v %v", old, err)
	}
	if _, err := (CommandReceipt{Items: []json.RawMessage{json.RawMessage(`{"kind":"place","state":"accepted"}`)}}).DecodeItems(); err == nil {
		t.Fatal("an item without inputIndex must not decode as item 0")
	}
}
