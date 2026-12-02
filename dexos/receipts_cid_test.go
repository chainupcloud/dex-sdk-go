package dexos

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestReceiptCheckReplaceResolvesCancelsByClientOrderID(t *testing.T) {
	orders := []BatchOrder{{Market: 7, Side: Buy, Price: 100, Lots: 2, TIF: PostOnly, ClientOrderID: "q-8"}}
	req := ReplaceRequest{Identity: AgentRequestIdentity{Account: 42, Nonce: 5, SigningHash: "0x" + strings.Repeat("cd", 32)}, Market: 7,
		Cancels: []uint64{0}, CancelClientOrderIDs: []string{"q-7"}, Orders: orders}
	mine, _ := req.Identity.RequestID()
	place := strings.Replace(itemPlaceOK, `"resting":true`, `"resting":true,"clientOrderId":"q-8"`, 1)
	receipt := func(cancel, place string, events ...string) *RequestReceipt {
		body := `{"status":"executed","epoch":"k1-1","seq":120,"sub":0,"nonceConsumed":true,"requestId":"` + mine + `","nonce":5,"items":[` + cancel + `,` + place + `],"events":[` +
			strings.Join(append(events, `{"seq":120,"sub":0,"idx":1,"kind":"OrderAccepted","data":{"account":42,"market":7,"orderSeq":4,"price":100,"lots":2,"filledLots":0,"resting":true}}`), ",") + `]}`
		var r RequestReceipt
		if err := json.Unmarshal([]byte(body), &r); err != nil {
			t.Fatal(err)
		}
		return &r
	}
	canceled9 := `{"seq":120,"sub":0,"idx":0,"kind":"OrderCanceled","data":{"account":42,"market":7,"orderSeq":9,"remainingLots":2}}`
	resolved := `{"inputIndex":0,"kind":"cancel","accountId":42,"market":7,"recordSub":0,"orderId":"9","state":"canceled","canceledLots":2,"clientOrderId":"q-7"}`

	r := receipt(resolved, place, canceled9)
	if err := r.CheckReplace(req); err != nil {
		t.Fatalf("a cancel by client order id that resolved to the canceled order must pass: %v", err)
	}
	if r.Items[0].ClientOrderID == nil || *r.Items[0].ClientOrderID != "q-7" || r.Items[1].ClientOrderID == nil || *r.Items[1].ClientOrderID != "q-8" {
		t.Fatalf("items keep the echoed client order ids: %+v %+v", r.Items[0], r.Items[1])
	}

	var bo *BatchOutcomeError
	unknown := `{"inputIndex":0,"kind":"cancel","accountId":42,"market":7,"recordSub":0,"state":"rejected","reason":"UnknownOrder","clientOrderId":"q-7"}`
	if err := receipt(unknown, place).CheckReplace(req); !errors.As(err, &bo) || *bo.Rejected[0].Reason != "UnknownOrder" {
		t.Fatalf("a client order id with no open order is an item rejection: %v", err)
	}
	if err := receipt(resolved, itemPlaceOK, canceled9).CheckReplace(req); err != nil {
		t.Fatalf("a place item that does not echo its client order id is still accepted: %v", err)
	}

	for name, rc := range map[string]*RequestReceipt{
		"other client order id echoed": receipt(strings.Replace(resolved, `"q-7"`, `"q-6"`, 1), place, canceled9),
		"no client order id echoed":    receipt(strings.Replace(resolved, `,"clientOrderId":"q-7"`, "", 1), place, canceled9),
		"canceled without an order id": receipt(strings.Replace(resolved, `"orderId":"9",`, "", 1), place, canceled9),
		"event cancels another order":  receipt(resolved, place, strings.Replace(canceled9, `"orderSeq":9`, `"orderSeq":8`, 1)),
		"place echoes another name":    receipt(resolved, strings.Replace(place, `"q-8"`, `"q-9"`, 1), canceled9),
		"echoes a ref instead": receipt(strings.Replace(resolved, `"clientOrderId":"q-7"`, `"clientOrderId":"q-7","ref":{"market":7,"seq":1,"sub":0,"item":0}`, 1),
			place, canceled9),
	} {
		if err := rc.CheckReplace(req); !errors.Is(err, ErrIncompleteBatch) {
			t.Fatalf("%s: must be contradictory evidence: %v", name, err)
		}
	}

	byID := req
	byID.Cancels, byID.CancelClientOrderIDs = []uint64{9}, nil
	if err := receipt(resolved, place, canceled9).CheckReplace(byID); err != nil {
		t.Fatalf("a cancel by order id stays checked by order id: %v", err)
	}
	for name, bad := range map[string]ReplaceRequest{
		"length differs":   func() ReplaceRequest { x := req; x.CancelClientOrderIDs = []string{"q-7", "q-6"}; return x }(),
		"ref and name":     func() ReplaceRequest { x := req; x.CancelRefs = []*CommandRef{{Market: 7}}; return x }(),
		"invalid name":     func() ReplaceRequest { x := req; x.CancelClientOrderIDs = []string{"q 7"}; return x }(),
		"name of 37 bytes": func() ReplaceRequest { x := req; x.CancelClientOrderIDs = []string{strings.Repeat("a", 37)}; return x }(),
	} {
		if err := receipt(resolved, place, canceled9).CheckReplace(bad); err == nil || errors.Is(err, ErrIncompleteBatch) {
			t.Fatalf("%s: is a caller error, not contradictory evidence: %v", name, err)
		}
	}
}

func TestReplaceRequestWithoutClientOrderIDsKeepsItsStoredForm(t *testing.T) {
	raw, err := json.Marshal(ReplaceRequest{Market: 7, Cancels: []uint64{3}, Orders: []BatchOrder{{Market: 7, Price: 1, Lots: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "ClientOrderID") || strings.Contains(string(raw), "CancelClientOrderIDs") {
		t.Fatalf("a journal entry without client order ids must serialize as before: %s", raw)
	}
}
