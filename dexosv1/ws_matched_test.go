package dexosv1

import (
	"reflect"
	"testing"
	"time"
)

func matchedPush(t *testing.T, c *fakeConn, row map[string]any, seq uint64) {
	t.Helper()
	c.send(t, map[string]any{"channel": "fills", "data": private(row), "seq": seq, "epoch": testEpoch, "isSnapshot": false, "stage": "matched"})
}

func TestStreamMatchedFillsSubscribeAtTheMatchedStage(t *testing.T) {
	h := newWSHarness(t, nil)
	h.history(300)
	if _, err := h.st.SubscribeMatchedFills(h.ref, HistoryCursor{}, func(Fill) {}); err == nil {
		t.Fatal("没给起点要拒绝")
	}
	if _, err := h.st.SubscribeMatchedFills(h.ref, HistoryCursor{After: "300-65535-4294967295", Epoch: testEpoch}, func(Fill) {}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.st.SubscribeFills(h.ref, HistoryCursor{After: "300-65535-4294967295", Epoch: testEpoch}, func(Fill) {}); err == nil {
		t.Fatal("同一账户在一条连接上只能订一种阶段的成交")
	}
	h.run()
	q := h.fw.accept(t).subscribes(t, 1)["fills"]
	if q.Params["stage"] != "matched" || q.Params["address"] != testAddr || q.Params["subaccount"] != float64(0) {
		t.Fatalf("撮合阶段成交订阅参数 %v", q.Params)
	}
}

func TestStreamMatchedFillsDeliverALateFoldedFillBelowAnEarlierMatchedOne(t *testing.T) {
	h := newWSHarness(t, nil)
	h.history(300)
	fills := make(chan Fill, 16)
	sub, _ := h.st.SubscribeMatchedFills(h.ref, HistoryCursor{After: "300-65535-4294967295", Epoch: testEpoch}, func(f Fill) { fills <- f })
	h.run()
	conn := h.fw.accept(t)
	conn.ack(t, conn.subscribes(t, 1)["fills"], testEpoch, 300)
	h.waitState(sub, StateLive)
	matchedPush(t, conn, fillRow("310-0-0"), 310)
	conn.push(t, "fills", private(fillRow("305-0-0")), 305, testEpoch, false)
	if got := ids(t, fills, 2, fillID); !reflect.DeepEqual(got, []string{"310-0-0", "305-0-0"}) {
		t.Fatalf("序号更小、晚到的折叠帧也要交付: %v", got)
	}
}

func TestStreamMatchedFillsDeliverEachIDOnce(t *testing.T) {
	h := newWSHarness(t, nil)
	h.history(300)
	fills := make(chan Fill, 16)
	sub, _ := h.st.SubscribeMatchedFills(h.ref, HistoryCursor{After: "300-65535-4294967295", Epoch: testEpoch}, func(f Fill) { fills <- f })
	h.run()
	conn := h.fw.accept(t)
	conn.ack(t, conn.subscribes(t, 1)["fills"], testEpoch, 300)
	h.waitState(sub, StateLive)
	matchedPush(t, conn, fillRow("310-0-0"), 310)
	matchedPush(t, conn, fillRow("310-0-0"), 310)
	conn.push(t, "fills", private(fillRow("310-0-0")), 310, testEpoch, false)
	matchedPush(t, conn, fillRow("311-0-0"), 311)
	if got := ids(t, fills, 2, fillID); !reflect.DeepEqual(got, []string{"310-0-0", "311-0-0"}) {
		t.Fatalf("同一编号只交付一次: %v", got)
	}
	quiet(t, fills, 50*time.Millisecond)
}

func TestStreamMatchedFillsResumeAfterReconnectWithoutLossOrRepeat(t *testing.T) {
	h := newWSHarness(t, nil)
	fh := h.history(300)
	fh.add("/v1/account/fills", fillRow("305-0-0"))
	fills := make(chan Fill, 16)
	sub, _ := h.st.SubscribeMatchedFills(h.ref, HistoryCursor{After: "300-65535-4294967295", Epoch: testEpoch}, func(f Fill) { fills <- f })
	h.run()
	conn := h.fw.accept(t)
	conn.ack(t, conn.subscribes(t, 1)["fills"], testEpoch, 300)
	h.waitState(sub, StateLive)
	matchedPush(t, conn, fillRow("308-0-0"), 308)
	matchedPush(t, conn, fillRow("310-0-0"), 310)
	if got := ids(t, fills, 2, fillID); !reflect.DeepEqual(got, []string{"308-0-0", "310-0-0"}) {
		t.Fatalf("撮合帧: %v", got)
	}
	if c := sub.Cursor(); c.After != "300-65535-4294967295" {
		t.Fatalf("撮合帧不推进续接游标: %+v", c)
	}

	_ = conn.ws.Close()
	h.waitState(sub, StateSyncing)
	fh.add("/v1/account/fills", fillRow("308-0-0"))
	conn = h.fw.accept(t)
	conn.ack(t, conn.subscribes(t, 1)["fills"], testEpoch, 310)
	quiet(t, fills, 100*time.Millisecond)
	fh.add("/v1/account/fills", fillRow("310-0-0"))
	fh.set(func(fh *fakeHistory) { fh.complete = 310 })
	if f := recv(t, fills); f.ID != "305-0-0" {
		t.Fatalf("补拉只交付没交付过的: %+v", f)
	}
	h.waitState(sub, StateLive)
	conn.push(t, "fills", private(fillRow("310-0-0")), 310, testEpoch, false)
	conn.push(t, "fills", private(fillRow("312-0-0")), 312, testEpoch, false)
	if f := recv(t, fills); f.ID != "312-0-0" {
		t.Fatalf("断线时已撮合未折叠的在折叠时补推,只交付一次: %+v", f)
	}
	quiet(t, fills, 50*time.Millisecond)
	if c := sub.Cursor(); c.After != "310-65535-4294967295" {
		t.Fatalf("续接游标推进到补齐的位置: %+v", c)
	}
	asked := fh.asked("/v1/account/fills")
	if last := asked[len(asked)-1]; last.Get("after") != "300-65535-4294967295" || last.Get("upper") != "310-65535-4294967295" {
		t.Fatalf("重连后从续接游标补到确认帧起点: %v", last)
	}
}

func TestStreamMatchedFillsAdvanceTheCursorOnceHistoryCoversDeliveredFills(t *testing.T) {
	h := newWSHarness(t, nil)
	h.st.settleEvery = 2
	fh := h.history(300)
	fills := make(chan Fill, 16)
	sub, _ := h.st.SubscribeMatchedFills(h.ref, HistoryCursor{After: "300-65535-4294967295", Epoch: testEpoch}, func(f Fill) { fills <- f })
	h.run()
	conn := h.fw.accept(t)
	conn.ack(t, conn.subscribes(t, 1)["fills"], testEpoch, 300)
	h.waitState(sub, StateLive)
	matchedPush(t, conn, fillRow("303-0-0"), 303)
	matchedPush(t, conn, fillRow("304-0-1"), 304)
	ids(t, fills, 2, fillID)
	fh.add("/v1/account/fills", fillRow("302-0-0"), fillRow("303-0-0"), fillRow("304-0-1"))
	fh.set(func(fh *fakeHistory) { fh.complete = 304 })
	if f := recv(t, fills); f.ID != "302-0-0" {
		t.Fatalf("补拉到已交付的最高位置,补出没推来的: %+v", f)
	}
	deadline := time.Now().Add(5 * time.Second)
	for sub.Cursor().After != "304-0-1" && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	if c := sub.Cursor(); c != (HistoryCursor{After: "304-0-1", Epoch: testEpoch}) {
		t.Fatalf("续接游标推进到补齐的位置: %+v", c)
	}
	conn.push(t, "fills", private(fillRow("303-0-0")), 303, testEpoch, false)
	matchedPush(t, conn, fillRow("305-0-0"), 305)
	if f := recv(t, fills); f.ID != "305-0-0" {
		t.Fatalf("游标以下的重复帧丢掉: %+v", f)
	}
	if got := h.trail(sub); !reflect.DeepEqual(got, []State{StateLive}) {
		t.Fatalf("推进游标的补拉不改订阅状态: %v", got)
	}
	asked := fh.asked("/v1/account/fills")
	if len(asked) == 0 {
		t.Fatal("没有补拉")
	}
	for _, q := range asked {
		if q.Get("after") != "300-65535-4294967295" || q.Get("upper") != "304-0-1" {
			t.Fatalf("补拉区间: %v", q)
		}
	}
}

func TestStreamMatchedFillsIgnoreTheMatchedStageLagged(t *testing.T) {
	h := newWSHarness(t, nil)
	h.history(300)
	fills := make(chan Fill, 16)
	sub, _ := h.st.SubscribeMatchedFills(h.ref, HistoryCursor{After: "300-65535-4294967295", Epoch: testEpoch}, func(f Fill) { fills <- f })
	h.run()
	conn := h.fw.accept(t)
	conn.ack(t, conn.subscribes(t, 1)["fills"], testEpoch, 300)
	h.waitState(sub, StateLive)
	conn.send(t, map[string]any{"channel": "lagged", "data": map[string]any{"epoch": testEpoch, "reason": "matched", "stage": "matched"}})
	conn.push(t, "fills", private(fillRow("301-0-0")), 301, testEpoch, false)
	if f := recv(t, fills); f.ID != "301-0-0" {
		t.Fatalf("撮合阶段丢的帧折叠时照推: %+v", f)
	}
	if errs := h.connErrors(); len(errs) != 0 {
		t.Fatalf("撮合阶段的 lagged 不是连接错误: %v", errs)
	}
	if got := h.trail(sub); !reflect.DeepEqual(got, []State{StateLive}) {
		t.Fatalf("状态轨迹 %v", got)
	}
}
