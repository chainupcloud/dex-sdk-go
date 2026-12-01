package dexosv1

import (
	"context"
	"net/http"
	"testing"
)

func TestFundingHistoryReadsTheSettlementsOfAPerp(t *testing.T) {
	f, c := newFake(t)
	cat := catalog(t, f, c)
	ctx := context.Background()
	btc, _ := cat.Market("BTC-USD")
	f.routes["/v1/markets/BTC-USD/funding"] = serve(t, 200, "funding.json")
	ticks, err := c.FundingHistory(ctx, btc, FundingQuery{StartTime: 1791880000000, EndTime: 1791890000000, Limit: 24})
	if err != nil {
		t.Fatal(err)
	}
	want := []FundingTick{{At: 1791888000012, Seq: 40213, Rate: "-0.000012", Index: "-1262"}, {At: 1791884400012, Seq: 40007, Rate: "0.0000125", Index: "-1250"}}
	if len(ticks) != 2 || ticks[0] != want[0] || ticks[1] != want[1] {
		t.Fatalf("资金费结算不对: %+v", ticks)
	}
	q := f.requests()[len(f.requests())-1].URL.Query()
	if q.Get("startTime") != "1791880000000" || q.Get("endTime") != "1791890000000" || q.Get("limit") != "24" || q.Get("kind") != btc.Kind {
		t.Fatalf("资金费查询参数不对: %v", q)
	}
}

func TestFundingHistoryRejectsAnotherMarketOrABadRate(t *testing.T) {
	f, c := newFake(t)
	cat := catalog(t, f, c)
	ctx := context.Background()
	btc, _ := cat.Market("BTC-USD")
	for name, body := range map[string]string{
		"另一个市场":   `{"symbol":"ETH-USD","kind":"perp","funding":[]}`,
		"费率不是十进制": `{"symbol":"BTC-USD","kind":"perp","funding":[{"ts":1,"seq":1,"rate":"1e-5","index":"0"}]}`,
	} {
		f.routes["/v1/markets/BTC-USD/funding"] = func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("content-type", "application/json")
			_, _ = w.Write([]byte(body))
		}
		if _, err := c.FundingHistory(ctx, btc, FundingQuery{}); err == nil {
			t.Fatalf("%s 应当报错", name)
		}
	}
	before := len(f.requests())
	if _, err := c.FundingHistory(ctx, btc, FundingQuery{Limit: 501}); err == nil || len(f.requests()) != before {
		t.Fatalf("limit 超出 500 本地报错、不发请求: %v", err)
	}
}
