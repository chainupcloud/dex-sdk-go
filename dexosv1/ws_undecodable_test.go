package dexosv1

import (
	"reflect"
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
					h := newWSHarness(t, func(o *StreamOptions) { o.ReconnectMin, o.ReconnectMax = 400*time.Millisecond, 400*time.Millisecond })
					fh := h.history(100)
					fh.add(k.path, k.row("101-0-0"), k.row("102-0-0"), k.row("103-0-0"), k.row("104-0-0"))
					readable := func() { fh.set(func(fh *fakeHistory) { fh.complete = 104 }) }
					catchingUp := strings.HasPrefix(when, "catching up")
					if !catchingUp {
						readable()
					}
					got := make(chan string, 16)
					sub, err := k.subscribe(h, got)
					if err != nil {
						t.Fatal(err)
					}
					h.run()
					conn := h.fw.accept(t)
					conn.ack(t, conn.subscribes(t, 1)[k.channel], testEpoch, 101)
					if !catchingUp {
						h.waitState(sub, StateLive)
					}
					conn.push(t, k.channel, k.frame("102-0-0"), 102, testEpoch, false)
					conn.push(t, k.channel, broken, 103, testEpoch, false)
					if e := h.waitState(sub, StateSyncing); e.Err == nil {
						t.Fatal("the frame is dropped without a reason")
					}
					var all []string
					next := func() { conn.push(t, k.channel, k.frame("104-0-0"), 104, testEpoch, false) }
					switch when {
					case "live":
						next()
					case "catching up":
						readable()
						all = append(all, recv(t, got))
						next()
					case "catching up, later frame before it ends":
						next()
						time.Sleep(20 * time.Millisecond)
						readable()
					default:
						readable()
						time.Sleep(100 * time.Millisecond)
						if sub.State() == StateLive {
							t.Fatal("live although an entry is missing")
						}
					}
					want, head := []string{"101-0-0", "102-0-0", "103-0-0"}, uint64(103)
					if !strings.HasSuffix(when, "no later frame") {
						want, head = append(want, "104-0-0"), 104
						all = append(all, ids(t, got, len(want)-len(all), func(id string) string { return id })...)
					}
					if q := conn.next(t); q.Method != "unsubscribe" {
						t.Fatalf("got %s, want a fresh subscription", q.Method)
					}
					conn.ack(t, conn.subscribes(t, 1)[k.channel], testEpoch, head)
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
				})
			}
		}
	}
}

func TestStreamMatchedFillsStayOutOfSyncWhenASettleEndsAfterAnUndecodedFrame(t *testing.T) {
	h := newWSHarness(t, func(o *StreamOptions) { o.ReconnectMin, o.ReconnectMax = 400*time.Millisecond, 400*time.Millisecond })
	h.st.settleEvery = 1
	fh := h.history(101)
	fh.add("/v1/account/fills", fillRow("102-0-0"), fillRow("103-0-0"))
	fills := make(chan Fill, 8)
	sub, err := h.st.SubscribeMatchedFills(h.ref, HistoryCursor{After: cursorAt(100).String(), Epoch: testEpoch}, func(f Fill) { fills <- f })
	if err != nil {
		t.Fatal(err)
	}
	h.run()
	conn := h.fw.accept(t)
	conn.ack(t, conn.subscribes(t, 1)["fills"], testEpoch, 101)
	h.waitState(sub, StateLive)
	conn.push(t, "fills", private(fillRow("102-0-0")), 102, testEpoch, false)
	recv(t, fills)
	gone := private(fillRow("103-0-0"))
	gone["symbol"] = "GONE-USD"
	conn.push(t, "fills", gone, 103, testEpoch, false)
	h.waitState(sub, StateSyncing)
	fh.set(func(fh *fakeHistory) { fh.complete = 103 })
	time.Sleep(150 * time.Millisecond)
	if sub.State() == StateLive {
		t.Fatal("live although a fill is missing")
	}
	conn.next(t)
	conn.ack(t, conn.subscribes(t, 1)["fills"], testEpoch, 103)
	if f := recv(t, fills); f.ID != "103-0-0" {
		t.Fatalf("got %s", f.ID)
	}
	h.waitState(sub, StateLive)
}

func TestStreamStaysOutOfSyncWhileTheUndecodedEntryCannotBeReadBack(t *testing.T) {
	h := newWSHarness(t, nil)
	fh := h.history(103)
	gone := fillRow("102-0-0")
	gone["symbol"] = "GONE-USD"
	fh.add("/v1/account/fills", fillRow("101-0-0"), gone, fillRow("103-0-0"))
	fills := make(chan Fill, 8)
	sub, err := h.st.SubscribeFills(h.ref, HistoryCursor{After: cursorAt(100).String(), Epoch: testEpoch}, func(f Fill) { fills <- f })
	if err != nil {
		t.Fatal(err)
	}
	h.run()
	conn := h.fw.accept(t)
	conn.ack(t, conn.subscribes(t, 1)["fills"], testEpoch, 101)
	recv(t, fills)
	h.waitState(sub, StateLive)
	conn.push(t, "fills", private(gone), 102, testEpoch, false)
	h.waitState(sub, StateSyncing)
	conn.push(t, "fills", private(fillRow("103-0-0")), 103, testEpoch, false)
	conn.next(t)
	conn.ack(t, conn.subscribes(t, 1)["fills"], testEpoch, 103)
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
