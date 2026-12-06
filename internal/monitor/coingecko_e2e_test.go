package monitor

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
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
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requestCount++
		q := req.URL.Query()
		ids := strings.Split(q.Get("ids"), ",")
		slices.Sort(ids)
		windows := strings.Split(q.Get("price_change_percentage"), ",")
		slices.Sort(windows)
		if req.Method != "GET" || !slices.Equal(ids, []string{"bitcoin", "dogecoin", "ethereum"}) ||
			q.Get("vs_currency") != "usd" || !slices.Equal(windows, []string{"24h", "7d"}) ||
			req.Header.Get("x-cg-demo-api-key") != "fixture-demo-only" ||
			strings.Contains(req.URL.String(), "fixture-demo-only") {
			t.Error("unexpected CoinGecko request")
		}
		fmt.Fprintf(w, `[
			{"id":"dogecoin","symbol":"btc","current_price":0.1,"last_updated":%q},
			{"id":"bitcoin","symbol":"wrong","current_price":101,"price_change_percentage_24h":%s,"price_change_percentage_7d_in_currency":-13,"last_updated":%q},
			{"id":"ethereum","current_price":50,"last_updated":%q}
		]`, timestamp, btcDay, timestamp, h.now.Format(time.RFC3339))
	}))
	defer server.Close()
	h.runner.coinGeckoURL = server.URL
	h.options.MarketProvider = "coingecko"
	h.options.CoinGeckoDemoAPIKey = "fixture-demo-only"
	timestamp = h.now.Add(-10 * time.Minute).Format(time.RFC3339) // inclusive age limit
	h.run(true)                                                   // nullable BTC 24h fails only its own rule; 7d and ETH notify
	h.sent(2)
	if requestCount != 1 || h.gets != 0 || strings.Contains(h.logs.String(), h.options.CoinGeckoDemoAPIKey) {
		t.Fatal("expected one authenticated batch and no secret in logs")
	}
	btcDayID := ruleKey("90", ConditionAbsoluteChange, 5, Window24h)
	btcWeekID := ruleKey("90", ConditionAbsoluteChange, 12, Window7d)
	ethID := ruleKey("80", ConditionAbove, 40, WindowNone)
	rules := h.state().Rules
	if rules[btcDayID].Active || !rules[btcWeekID].Active || !rules[ethID].Active {
		t.Fatal("nullable 24h change should fail without blocking the BTC 7d and ETH price rules")
	}

	btcDay = "5"
	timestamp = h.now.Add(-10*time.Minute - time.Second).Format(time.RFC3339)
	h.run(true)
	h.sent(2) // no BTC 24h alert from stale data

	timestamp = "not-a-timestamp"
	h.run(true)
	h.sent(2)

	timestamp = h.now.Add(61 * time.Second).Format(time.RFC3339)
	h.run(true)
	h.sent(2)

	timestamp = h.now.Format(time.RFC3339)
	h.options.DryRun = true
	h.run(false)
	h.sent(2)
	if h.state().Rules[btcDayID].Active {
		t.Fatal("dry-run changed persistent alert state")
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
	var change float64
	updated := h.now.Add(-time.Hour)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		fmt.Fprintf(w, `[{"id":"bitcoin","current_price":400,"price_change_percentage_24h":%g,"last_updated":%q}]`, change, updated.Format(time.RFC3339))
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

	// A fresh observation above the same threshold is still covered by the
	// alert that fired on CoinLore. It must not be sent again on CoinGecko.
	change = 6
	updated = h.now
	h.run(false)
	h.sent(2)
	state = h.state().Rules[ruleKey("90", ConditionAbsoluteChange, 5, Window24h)]
	if !state.Active || state.Pending != nil {
		t.Fatal("fresh CoinGecko observation did not preserve the active rule")
	}
}
