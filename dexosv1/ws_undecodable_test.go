package dexosv1

import (
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestStreamReadsBackTheEntryOfAFrameItCouldNotDecode(t *testing.T) {
	set := func(row map[string]any, field string, v any) map[string]any {
		row[field] = v
		return row
	}
	type kind struct {
		path, channel string
		subscribe     func(h *wsHarness, got chan string) (*Subscription, error)
		row           func(id string) map[string]any
		frame         func(id string) map[string]any
		broken        map[string]map[string]any
	}
	from := HistoryCursor{After: cursorAt(100).String(), Epoch: testEpoch}
	fill := func(id string) map[string]any { return private(fillRow(id)) }
	brokenFills := map[string]map[string]any{
		"a market outside the catalog": set(fill("103-0-0"), "symbol", "GONE-USD"),
		"a field of another type":      set(fill("103-0-0"), "price", 7),
	}
	kinds := map[string]kind{
		"fills": {"/v1/account/fills", "fills", func(h *wsHarness, got chan string) (*Subscription, error) {
			return h.st.SubscribeFills(h.ref, from, func(f Fill) { got <- f.ID })
		}, fillRow, fill, brokenFills},
		"matched fills": {"/v1/account/fills", "fills", func(h *wsHarness, got chan string) (*Subscription, error) {
			return h.st.SubscribeMatchedFills(h.ref, from, func(f Fill) { got <- f.ID })
		}, fillRow, fill, brokenFills},
		"ledger": {"/v1/account/ledger", "ledger", func(h *wsHarness, got chan string) (*Subscription, error) {
			return h.st.SubscribeLedger(h.ref, from, func(e LedgerEntry) { got <- e.ID })
		}, ledgerRow, func(id string) map[string]any { return ledgerFrame(ledgerRow(id)) }, map[string]map[string]any{
			"an id that is not a cursor": ledgerFrame(set(ledgerRow("103-0-0"), "id", "103")),
			"a field of another type":    set(ledgerFrame(), "entries", 7),
		}},
		"ledger frames": {"/v1/account/ledger", "ledger", func(h *wsHarness, got chan string) (*Subscription, error) {
			return h.st.SubscribeLedgerFrames(h.ref, from, func(f LedgerFrame) {
				for _, e := range f.Entries {
					got <- e.ID
				}
			})
		}, ledgerRow, func(id string) map[string]any { return ledgerFrame(ledgerRow(id)) }, map[string]map[string]any{
			"no entries":              ledgerFrame(),
			"a field of another type": set(ledgerFrame(), "entries", 7),
		}},
	}
	for name, k := range kinds {
		for reason, broken := range k.broken {
			for _, when := range []string{"live", "live, no later frame", "catching up", "catching up, later frame before it ends", "catching up, no later frame"} {
				t.Run(name+"/"+reason+"/"+when, func(t *testing.T) {
					t.Parallel()
					h := newWSHarness(t, nil)
					fh := h.history(102)
					fh.add(k.path, k.row("101-0-0"), k.row("102-0-0"), k.row("103-0-0"), k.row("104-0-0"))
					if strings.HasPrefix(when, "catching up") {
						fh.set(func(fh *fakeHistory) { fh.complete = 100 })
					}
					readable := func() { fh.set(func(fh *fakeHistory) { fh.complete = 104 }) }
					got := make(chan string, 16)
					sub, err := k.subscribe(h, got)
					if err != nil {
						t.Fatal(err)
					}
					h.run()
					conn := h.fw.accept(t)
					conn.ack(t, conn.subscribes(t, 1)[k.channel], testEpoch, 101)
					if strings.HasPrefix(when, "live") {
						h.waitState(sub, StateLive)
					}
					conn.push(t, k.channel, k.frame("102-0-0"), 102, testEpoch, false)
					conn.push(t, k.channel, broken, 103, testEpoch, false)
					if e := h.waitState(sub, StateSyncing); e.Err == nil {
						t.Fatal("the frame is dropped without a reason")
					}
					next := func() { conn.push(t, k.channel, k.frame("104-0-0"), 104, testEpoch, false) }
					want := []string{"101-0-0", "102-0-0", "103-0-0", "104-0-0"}
					var all []string
					switch when {
					case "live", "catching up, later frame before it ends":
						next()
						time.Sleep(60 * time.Millisecond)
						if sub.State() == StateLive {
							t.Fatal("live although an entry is missing")
						}
						readable()
					case "catching up":
						readable()
						all = ids(t, got, 3, func(id string) string { return id })
						next()
					default:
						readable()
						want = want[:3]
					}
					all = append(all, ids(t, got, len(want)-len(all), func(id string) string { return id })...)
					if !reflect.DeepEqual(all, want) {
						t.Fatalf("got %v, want %v", all, want)
					}
					h.waitState(sub, StateLive)
					conn.push(t, k.channel, k.frame("105-0-0"), 105, testEpoch, false)
					if id := recv(t, got); id != "105-0-0" {
						t.Fatalf("got %s after the entry was read back", id)
					}
					quiet(t, got, 30*time.Millisecond)
					conn.silent(t, 60*time.Millisecond)
					if sub.State() != StateLive {
						t.Fatalf("state %s", sub.State())
					}
				})
			}
		}
	}
}

func goneFill(id string) map[string]any {
	row := fillRow(id)
	row["symbol"] = "GONE-USD"
	return row
}

func subscribeFrom(t *testing.T, h *wsHarness, matched bool, after uint64) (*Subscription, *fakeConn, chan Fill) {
	t.Helper()
	fills := make(chan Fill, 16)
	subscribe := h.st.SubscribeFills
	if matched {
		subscribe = h.st.SubscribeMatchedFills
	}
	sub, err := subscribe(h.ref, HistoryCursor{After: cursorAt(after).String(), Epoch: testEpoch}, func(f Fill) { fills <- f })
	if err != nil {
		t.Fatal(err)
	}
	h.run()
	return sub, h.fw.accept(t), fills
}

func TestStreamMatchedFillsKeepWhatArrivedAroundAnUndecodedFrame(t *testing.T) {
	h := newWSHarness(t, nil)
	fh := h.history(305)
	fh.add("/v1/account/fills", fillRow("307-0-0"), fillRow("310-0-0"), fillRow("311-0-0"))
	sub, conn, fills := subscribeFrom(t, h, true, 300)
	conn.ack(t, conn.subscribes(t, 1)["fills"], testEpoch, 306)
	conn.push(t, "fills", private(fillRow("310-0-0")), 310, testEpoch, false)
	conn.push(t, "fills", private(goneFill("311-0-0")), 311, testEpoch, false)
	conn.push(t, "fills", private(fillRow("307-0-0")), 307, testEpoch, false)
	h.waitState(sub, StateSyncing)
	fh.set(func(fh *fakeHistory) { fh.complete = 310 })
	time.Sleep(150 * time.Millisecond)
	if sub.State() == StateLive {
		t.Fatal("live before the undecoded fill can be read back")
	}
	fh.set(func(fh *fakeHistory) { fh.complete = 311 })
	conn.push(t, "fills", private(fillRow("312-0-0")), 312, testEpoch, false)
	got := ids(t, fills, 4, fillID)
	sort.Strings(got)
	if want := []string{"307-0-0", "310-0-0", "311-0-0", "312-0-0"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	h.waitState(sub, StateLive)
	quiet(t, fills, 50*time.Millisecond)
	conn.silent(t, 60*time.Millisecond)
}

func TestStreamMatchedFillsStayOutOfSyncWhenASettleEndsAfterAnUndecodedFrame(t *testing.T) {
	h := newWSHarness(t, nil)
	h.st.settleEvery = 1
	fh := h.history(101)
	fh.add("/v1/account/fills", fillRow("102-0-0"), fillRow("103-0-0"))
	sub, conn, fills := subscribeFrom(t, h, true, 100)
	conn.ack(t, conn.subscribes(t, 1)["fills"], testEpoch, 101)
	h.waitState(sub, StateLive)
	conn.push(t, "fills", private(fillRow("102-0-0")), 102, testEpoch, false)
	recv(t, fills)
	conn.push(t, "fills", private(goneFill("103-0-0")), 103, testEpoch, false)
	h.waitState(sub, StateSyncing)
	fh.set(func(fh *fakeHistory) { fh.complete = 102 })
	time.Sleep(150 * time.Millisecond)
	if sub.State() == StateLive {
		t.Fatal("live although a fill is missing")
	}
	fh.set(func(fh *fakeHistory) { fh.complete = 103 })
	if f := recv(t, fills); f.ID != "103-0-0" {
		t.Fatalf("got %s", f.ID)
	}
	h.waitState(sub, StateLive)
}

func TestStreamIgnoresAnUndecodableFrameOfTheReplacedSubscription(t *testing.T) {
	for reason, broken := range map[string]map[string]any{
		"a market outside the catalog": private(goneFill("101-0-0")),
		"a field of another type":      {"address": testAddr, "subaccount": 0, "price": 7},
	} {
		t.Run(reason, func(t *testing.T) {
			h := newWSHarness(t, nil)
			fh := h.history(101)
			fh.add("/v1/account/fills", fillRow("101-0-0"))
			sub, conn, fills := subscribeFrom(t, h, false, 100)
			q := conn.subscribes(t, 1)["fills"]
			conn.push(t, "fills", broken, 101, testEpoch, false)
			conn.ack(t, q, testEpoch, 101)
			if f := recv(t, fills); f.ID != "101-0-0" {
				t.Fatalf("got %s", f.ID)
			}
			h.waitState(sub, StateLive)
			if got := h.trail(sub); !reflect.DeepEqual(got, []State{StateLive}) {
				t.Fatalf("states %v", got)
			}
			conn.silent(t, 60*time.Millisecond)
		})
	}
}

func TestStreamReconnectsWhenAnUndecodedHistoryFrameHasNoSeq(t *testing.T) {
	h := newWSHarness(t, nil)
	fh := h.history(102)
	fh.add("/v1/account/fills", fillRow("102-0-0"))
	sub, conn, fills := subscribeFrom(t, h, false, 101)
	conn.ack(t, conn.subscribes(t, 1)["fills"], testEpoch, 101)
	h.waitState(sub, StateLive)
	conn.send(t, map[string]any{"channel": "fills", "data": private(goneFill("102-0-0")), "epoch": testEpoch})
	conn.gone(t)
	conn = h.fw.accept(t)
	conn.ack(t, conn.subscribes(t, 1)["fills"], testEpoch, 102)
	if f := recv(t, fills); f.ID != "102-0-0" {
		t.Fatalf("got %s", f.ID)
	}
	h.waitState(sub, StateLive)
}

func TestStreamStaysOutOfSyncWhileTheUndecodedEntryCannotBeReadBack(t *testing.T) {
	h := newWSHarness(t, nil)
	fh := h.history(103)
	fh.add("/v1/account/fills", fillRow("101-0-0"), goneFill("102-0-0"), fillRow("103-0-0"))
	sub, conn, fills := subscribeFrom(t, h, false, 100)
	conn.ack(t, conn.subscribes(t, 1)["fills"], testEpoch, 101)
	recv(t, fills)
	h.waitState(sub, StateLive)
	conn.push(t, "fills", private(goneFill("102-0-0")), 102, testEpoch, false)
	conn.push(t, "fills", private(fillRow("103-0-0")), 103, testEpoch, false)
	for range 3 {
		if e := h.waitState(sub, StateSyncing); e.Err == nil {
			t.Fatal("out of sync without a reason")
		}
	}
	quiet(t, fills, 100*time.Millisecond)
	if sub.State() == StateLive {
		t.Fatal("live although an entry cannot be read")
	}
	if c := sub.Cursor(); c.After != "101-0-0" {
		t.Fatalf("the cursor moved past the missing entry: %s", c.After)
	}
}

func TestStreamReconnectsWhenALedgerFrameContradictsItsSeq(t *testing.T) {
	for reason, entries := range map[string][]map[string]any{
		"entry of a later command": {ledgerRow("104-0-0")},
		"two commands":             {ledgerRow("103-0-0"), ledgerRow("104-0-0")},
	} {
		t.Run(reason, func(t *testing.T) {
			h := newWSHarness(t, nil)
			fh := h.history(104)
			fh.add("/v1/account/ledger", ledgerRow("103-0-0"), ledgerRow("104-0-0"))
			got := make(chan string, 8)
			sub, err := h.st.SubscribeLedgerFrames(h.ref, HistoryCursor{After: cursorAt(102).String(), Epoch: testEpoch}, func(f LedgerFrame) { got <- frameIDs(f) })
			if err != nil {
				t.Fatal(err)
			}
			h.run()
			conn := h.fw.accept(t)
			conn.ack(t, conn.subscribes(t, 1)["ledger"], testEpoch, 102)
			h.waitState(sub, StateLive)
			conn.push(t, "ledger", ledgerFrame(entries...), 103, testEpoch, false)
			conn.gone(t)
			conn = h.fw.accept(t)
			conn.ack(t, conn.subscribes(t, 1)["ledger"], testEpoch, 104)
			if ids, want := ids(t, got, 2, func(id string) string { return id }), []string{"103-0:103-0-0", "104-0:104-0-0"}; !reflect.DeepEqual(ids, want) {
				t.Fatalf("got %v, want %v", ids, want)
			}
			h.waitState(sub, StateLive)
		})
	}
}
