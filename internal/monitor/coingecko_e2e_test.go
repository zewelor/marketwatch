package monitor

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestE2ECoinGecko(t *testing.T) {
	h := newHarness(t, `rules:
 - {coin: btc, threshold: 5, window: 24h}
 - {coin: btc, threshold: 12, window: 7d}
 - {coin: eth, above: 40}
 - {coin: doge, above: 1}
`)
	var requestCount int
	var timestamp string
	var btcDay = "null"
	var btcWeek = "-13"
	const wantID = "bitcoin,ethereum,dogecoin"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requestCount++
		q := req.URL.Query()
		if req.Method != "GET" || q.Get("ids") != wantID || q.Get("vs_currency") != "usd" ||
			q.Get("price_change_percentage") != "24h,7d" || len(q) != 3 ||
			req.Header.Get("x-cg-demo-api-key") != "fixture-demo-only" ||
			strings.Contains(req.URL.String(), "fixture-demo-only") {
			t.Error("unexpected CoinGecko request")
		}
		fmt.Fprintf(w, `[
			{"id":"dogecoin","symbol":"btc","current_price":0.1,"last_updated":%q},
			{"id":"bitcoin","symbol":"wrong","current_price":101,"price_change_percentage_24h":%s,"price_change_percentage_7d_in_currency":%s,"last_updated":%q},
			{"id":"ethereum","current_price":50,"last_updated":%q}
		]`, timestamp, btcDay, btcWeek, timestamp, h.now.Format(time.RFC3339))
	}))
	defer server.Close()
	h.runner.coinGeckoURL = server.URL
	h.options.MarketProvider = "coingecko"
	h.options.CoinGeckoDemoAPIKey = "fixture-demo-only"
	timestamp = h.now.Add(-10 * time.Minute).Format(time.RFC3339) // inclusive age limit
	h.run(true)                                                   // nullable BTC 24h fails only its own rule; 7d and ETH notify
	h.sent(2)
	if requestCount != 1 || h.gets != 0 || !strings.Contains(h.logs.String(), "missing or non-numeric value") ||
		strings.Contains(h.logs.String(), h.options.CoinGeckoDemoAPIKey) {
		t.Fatal("expected one authenticated batch, partial failure, and no secret in logs")
	}

	btcDay = "5"
	timestamp = h.now.Add(-10*time.Minute - time.Second).Format(time.RFC3339)
	h.run(true)
	h.sent(2) // no BTC 24h alert from stale data
	if !strings.Contains(h.logs.String(), "stale market source timestamp") {
		t.Fatal("stale quote was not reported")
	}

	timestamp = "not-a-timestamp"
	h.run(true)
	h.sent(2)
	if !strings.Contains(h.logs.String(), "missing or invalid market source timestamp") {
		t.Fatal("invalid source timestamp was treated as fresh")
	}

	timestamp = h.now.Add(61 * time.Second).Format(time.RFC3339)
	h.run(true)
	h.sent(2)
	if !strings.Contains(h.logs.String(), "market source timestamp is in the future") {
		t.Fatal("future source timestamp was treated as fresh")
	}

	timestamp = h.now.Format(time.RFC3339)
	h.options.DryRun = true
	h.run(false)
	h.sent(2)
	if h.state().Rules[ruleKey("90", ConditionAbsoluteChange, 5, Window24h)].Active ||
		!strings.Contains(h.logs.String(), "would_send") {
		t.Fatal("dry-run changed persistent alert state or did not show fresh alert")
	}
	h.options.DryRun = false
	h.run(false)
	h.sent(3)
	for _, alert := range h.messages {
		if strings.Contains(alert.Get("message"), "CoinLore") || strings.Contains(alert.Get("title"), "CoinLore") {
			t.Fatal("CoinGecko alert was labeled CoinLore")
		}
	}
}

func TestE2ESwitchToCoinGeckoKeepsPendingAlert(t *testing.T) {
	h := newHarness(t, oneRule)
	h.pushStatus = 503
	h.run(true)
	p := h.state().Rules[ruleKey("90", ConditionAbsoluteChange, 5, Window24h)].Pending
	if p == nil {
		t.Fatal("expected a pending CoinLore alert")
	}
	h.now = h.now.Add(time.Hour)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		fmt.Fprintf(w, `[{"id":"bitcoin","current_price":400,"price_change_percentage_24h":0,"last_updated":%q}]`, h.now.Add(-time.Hour).Format(time.RFC3339))
	}))
	defer server.Close()
	h.runner.coinGeckoURL = server.URL
	h.options.MarketProvider = "coingecko"
	h.options.CoinGeckoDemoAPIKey = "fixture-demo-only"
	h.pushStatus = 200
	h.run(true)
	h.sent(2)
	state := h.state().Rules[ruleKey("90", ConditionAbsoluteChange, 5, Window24h)]
	if !state.Active || state.Pending != nil || h.messages[1].Get("message") != p.Message {
		t.Fatal("switch discarded or changed saved CoinLore alert, or stale data rearmed it")
	}
}
