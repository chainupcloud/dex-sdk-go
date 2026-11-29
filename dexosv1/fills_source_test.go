package dexosv1

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestFillsCarryTheSourceOfEachRowAndLeaveTheOrderOfAnADLRowEmpty(t *testing.T) {
	f, c := newFake(t)
	cat := catalog(t, f, c)
	f.routes["/v1/account/fills"] = serve(t, 200, "fills_forced.json")
	h, err := c.Fills(context.Background(), cat, AccountRef{Address: mustAddr(t, testAddr)}, nil, HistoryQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if len(h.Fills) != 3 {
		t.Fatalf("三行成交: %+v", h.Fills)
	}
	order, adl, liq := h.Fills[0], h.Fills[1], h.Fills[2]
	if order.Source != "order" || order.OrderID == nil || *order.OrderID != 2240412712969 {
		t.Fatalf("普通成交: %+v", order)
	}
	if adl.Source != "adl" || adl.OrderID != nil || adl.Role != "maker" || adl.Price != 83120 || adl.Lots != 1 || adl.Fee != "0" {
		t.Fatalf("自动减仓行: %+v", adl)
	}
	if liq.Source != "liquidation" || liq.OrderID == nil || *liq.OrderID != 0 || liq.Role != "taker" {
		t.Fatalf("强平行: %+v", liq)
	}
}

func TestFillsLeaveTheSourceEmptyWhenTheServerDoesNotSendIt(t *testing.T) {
	f, c := newFake(t)
	cat := catalog(t, f, c)
	f.routes["/v1/account/fills"] = serve(t, 200, "fills_p2.json")
	h, err := c.Fills(context.Background(), cat, AccountRef{Address: mustAddr(t, testAddr)}, nil, HistoryQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if h.Fills[0].Source != "" {
		t.Fatalf("服务端没给就留空,不补成 order: %+v", h.Fills[0])
	}
}

func TestFillsNameTheSourceWhenASettlementRowHasNoPrice(t *testing.T) {
	f, c := newFake(t)
	cat := catalog(t, f, c)
	f.routes["/v1/account/fills"] = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"address":"0x1111111111111111111111111111111111111111","epoch":"k1-1","fills":[{"fee":"0","feeToken":"USDC",` +
			`"id":"34186504-0-0","orderId":null,"price":null,"role":"taker","seq":34186504,"side":"sell","size":null,"symbol":"BTC-USD",` +
			`"ts":1791600490000,"source":"settlement"}],"finality":"raft_committed","hasMore":false,"next":"34186504-0-0","subaccount":0,` +
			`"upper":"231461888-65535-4294967295"}`))
	}
	_, err := c.Fills(context.Background(), cat, AccountRef{Address: mustAddr(t, testAddr)}, nil, HistoryQuery{})
	if err == nil || !strings.Contains(err.Error(), `34186504-0-0(source "settlement")price`) {
		t.Fatalf("结算价为空的行要报错并写明 source: %v", err)
	}
}

func TestStreamFillsDeliverTheSourceOfAnADLFrame(t *testing.T) {
	h := newWSHarness(t, nil)
	fh := h.history(102)
	fh.add("/v1/account/fills", fillRow("100-0-0"))
	fills := make(chan Fill, 4)
	sub, err := h.st.SubscribeFills(h.ref, HistoryCursor{After: "100-0-0", Epoch: testEpoch}, func(f Fill) { fills <- f })
	if err != nil {
		t.Fatal(err)
	}
	h.run()
	conn := h.fw.accept(t)
	q := conn.subscribes(t, 1)["fills"]
	conn.ack(t, q, testEpoch, 101)
	h.waitState(sub, StateLive)
	row := fillRow("101-0-2")
	row["orderId"], row["source"], row["fee"] = nil, "adl", "0"
	conn.push(t, "fills", private(row), 101, testEpoch, false)
	if got := recv(t, fills); got.ID != "101-0-2" || got.Source != "adl" || got.OrderID != nil {
		t.Fatalf("推送的自动减仓帧: %+v", got)
	}
}
