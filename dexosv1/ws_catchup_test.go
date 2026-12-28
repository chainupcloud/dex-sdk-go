package dexosv1

import (
	"fmt"
	"reflect"
	"testing"
	"time"
)

func TestStreamCatchesUpALongIdleAccountInWindowsAndResumesAfterAFailedOne(t *testing.T) {
	const start, idle, readable, refused = 100, 63_000_000, 5_000_000, 6
	head := uint64(start + idle)
	type kind struct {
		path, channel string
		subscribe     func(h *wsHarness, from HistoryCursor, got chan string) (*Subscription, error)
		row           func(id string) map[string]any
		frame         func(id string) map[string]any
	}
	fill := func(id string) map[string]any { return private(fillRow(id)) }
	kinds := map[string]kind{
		"fills": {"/v1/account/fills", "fills", func(h *wsHarness, from HistoryCursor, got chan string) (*Subscription, error) {
			return h.st.SubscribeFills(h.ref, from, func(f Fill) { got <- f.ID })
		}, fillRow, fill},
		"matched fills": {"/v1/account/fills", "fills", func(h *wsHarness, from HistoryCursor, got chan string) (*Subscription, error) {
			return h.st.SubscribeMatchedFills(h.ref, from, func(f Fill) { got <- f.ID })
		}, fillRow, fill},
		"ledger frames": {"/v1/account/ledger", "ledger", func(h *wsHarness, from HistoryCursor, got chan string) (*Subscription, error) {
			return h.st.SubscribeLedgerFrames(h.ref, from, func(f LedgerFrame) {
				for _, e := range f.Entries {
					got <- e.ID
				}
			})
		}, ledgerRow, func(id string) map[string]any { return ledgerFrame(ledgerRow(id)) }},
	}
	for name, k := range kinds {
		t.Run(name, func(t *testing.T) {
			h := newWSHarness(t, nil)
			fh := h.history(start)
			got := make(chan string, 64)
			sub, err := k.subscribe(h, HistoryCursor{After: cursorAt(start).String(), Epoch: testEpoch}, got)
			if err != nil {
				t.Fatal(err)
			}
			h.run()
			conn := h.fw.accept(t)
			conn.ack(t, conn.subscribes(t, 1)[k.channel], testEpoch, start)
			h.waitState(sub, StateLive)

			_ = conn.ws.Close()
			h.waitState(sub, StateSyncing)
			edge := uint64(start + readable)
			var want []string
			for _, at := range []uint64{start + 1, edge, edge + 1, edge + 20*readable/10, head - 1, head} {
				for _, tail := range []string{"0-0", "0-1", "1-0"} {
					want = append(want, fmt.Sprintf("%d-%s", at, tail))
				}
			}
			for _, id := range want {
				fh.add(k.path, k.row(id))
			}
			fh.set(func(fh *fakeHistory) { fh.span, fh.refuse = readable, refused })
			conn = h.fw.accept(t)
			ack := conn.subscribes(t, 1)[k.channel]
			conn.ack(t, ack, testEpoch, head)
			next := fmt.Sprintf("%d-0-0", head+1)
			conn.push(t, k.channel, k.frame(next), head+1, testEpoch, false)
			quiet(t, got, 100*time.Millisecond)
			if sub.State() == StateLive {
				t.Fatal("live before the catch-up is complete")
			}
			fh.set(func(fh *fakeHistory) { fh.complete = head + 1 })
			if ids := ids(t, got, len(want)+1, func(id string) string { return id }); !reflect.DeepEqual(ids, append(want, next)) {
				t.Fatalf("got %v, want %v", ids, append(want, next))
			}
			h.waitState(sub, StateLive)
			quiet(t, got, 30*time.Millisecond)

			reached := cpos{}
			for i, q := range fh.asked(k.path) {
				after, _ := parseCursor(q.Get("after"))
				upper, _ := parseCursor(q.Get("upper"))
				if after.less(reached) {
					t.Fatalf("read %d starts at %v again, already read through %v", i, after, reached)
				}
				if i+1 != refused && upper.seq <= fh.complete {
					reached = after
				}
			}
			if reached.seq < head-readable {
				t.Fatalf("the last read starts at %v, want it near the head", reached)
			}
		})
	}
}

func TestStreamCatchUpBackoffDoesNotGrowAcrossWindowsThatEachSucceedOnRetry(t *testing.T) {
	h := newWSHarness(t, func(o *StreamOptions) { o.ReconnectMin, o.ReconnectMax = 20*time.Millisecond, time.Minute })
	fh := h.history(65_000_100)
	fh.set(func(fh *fakeHistory) { fh.span, fh.flaky = 5_000_000, map[string]bool{} })
	fh.add("/v1/account/fills", fillRow("65000100-0-0"))
	fills := make(chan Fill, 4)
	sub, err := h.st.SubscribeFills(h.ref, HistoryCursor{After: cursorAt(100).String(), Epoch: testEpoch}, func(f Fill) { fills <- f })
	if err != nil {
		t.Fatal(err)
	}
	h.run()
	conn := h.fw.accept(t)
	conn.ack(t, conn.subscribes(t, 1)["fills"], testEpoch, 65_000_100)
	if f := recv(t, fills); f.ID != "65000100-0-0" {
		t.Fatalf("got %s", f.ID)
	}
	h.waitState(sub, StateLive)
}

func TestStreamLaggedDuringAWindowedCatchUpMovesItsEnd(t *testing.T) {
	h := newWSHarness(t, nil)
	fh := h.history(5_000_100)
	fh.set(func(fh *fakeHistory) { fh.span = 5_000_000 })
	fh.add("/v1/account/fills", fillRow("200-0-0"), fillRow("12000000-0-0"), fillRow("12000005-0-0"), fillRow("12000009-1-3"))
	fills := make(chan Fill, 8)
	sub, err := h.st.SubscribeFills(h.ref, HistoryCursor{After: cursorAt(100).String(), Epoch: testEpoch}, func(f Fill) { fills <- f })
	if err != nil {
		t.Fatal(err)
	}
	h.run()
	conn := h.fw.accept(t)
	conn.ack(t, conn.subscribes(t, 1)["fills"], testEpoch, 12_000_000)
	if f := recv(t, fills); f.ID != "200-0-0" {
		t.Fatalf("the first window delivers what it read: %s", f.ID)
	}
	conn.send(t, map[string]any{"channel": "lagged", "data": map[string]any{"dropped": 2, "epoch": testEpoch, "upper": "12000009-1-4294967295", "reason": "buffer"}})
	h.waitState(sub, StateSyncing)
	conn.push(t, "fills", private(fillRow("12000010-0-0")), 12_000_010, testEpoch, false)
	fh.set(func(fh *fakeHistory) { fh.complete = 12_000_000 })
	quiet(t, fills, 100*time.Millisecond)
	if sub.State() == StateLive {
		t.Fatal("live before the frames lost to lag are read back")
	}
	fh.set(func(fh *fakeHistory) { fh.complete = 12_000_010 })
	if got, want := ids(t, fills, 4, fillID), []string{"12000000-0-0", "12000005-0-0", "12000009-1-3", "12000010-0-0"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	h.waitState(sub, StateLive)
}

func TestStreamBufferedFramesWaitUntilTheLaggedRangeIsReadBack(t *testing.T) {
	h := newWSHarness(t, nil)
	fh := h.history(5_000_100)
	fh.set(func(fh *fakeHistory) { fh.span = 5_000_000 })
	fh.add("/v1/account/fills", fillRow("200-0-0"), fillRow("12000001-0-0"), fillRow("17000000-0-0"))
	fills := make(chan Fill, 8)
	sub, err := h.st.SubscribeFills(h.ref, HistoryCursor{After: cursorAt(100).String(), Epoch: testEpoch}, func(f Fill) { fills <- f })
	if err != nil {
		t.Fatal(err)
	}
	h.run()
	conn := h.fw.accept(t)
	conn.ack(t, conn.subscribes(t, 1)["fills"], testEpoch, 12_000_000)
	if f := recv(t, fills); f.ID != "200-0-0" {
		t.Fatalf("got %s", f.ID)
	}
	conn.push(t, "fills", private(fillRow("12000001-0-0")), 12_000_001, testEpoch, false)
	conn.send(t, map[string]any{"channel": "lagged", "data": map[string]any{"dropped": 1, "epoch": testEpoch, "upper": cursorAt(17_500_000).String(), "reason": "buffer"}})
	h.waitState(sub, StateSyncing)
	conn.push(t, "fills", private(fillRow("17500001-0-0")), 17_500_001, testEpoch, false)
	fh.set(func(fh *fakeHistory) { fh.complete = 15_000_100 })
	if f := recv(t, fills); f.ID != "12000001-0-0" {
		t.Fatalf("got %s", f.ID)
	}
	quiet(t, fills, 100*time.Millisecond)
	if sub.State() == StateLive {
		t.Fatal("live before the lagged range is read back")
	}
	fh.set(func(fh *fakeHistory) { fh.complete = 17_500_001 })
	if got, want := ids(t, fills, 2, fillID), []string{"17000000-0-0", "17500001-0-0"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	h.waitState(sub, StateLive)
}
