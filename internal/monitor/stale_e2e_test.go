package monitor

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestE2EStaleQuotesAndPending(t *testing.T) {
	const priceRule = "rules:\n - {coin: btc, above: 90}\n - {coin: btc, below: 110}\n - {coin: eth, threshold: 5, window: 24h}\n"
	h := newHarness(t, priceRule)
	conn := connectPostgresTest(t, "marketwatch_test")
	ctx := context.Background()
	events := &healthchecksEvents{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		events.record(req.URL.Path)
		fmt.Fprint(w, "OK")
	}))
	defer server.Close()
	h.options.HealthchecksPingURL = server.URL + "/fixture"
	h.prices("80", "0", "0", "50", "0", "0")

	// Begin with the exact legacy table shape and a valid persisted State v2.
	setPostgresTestStateJSON(t, []byte(`{"version":2,"rules":{}}`))
	h.options.DryRun = true
	h.run(false)
	var hasColumn bool
	if err := conn.QueryRow(ctx, `SELECT EXISTS (SELECT FROM pg_attribute
		WHERE attrelid = 'public.marketwatch_state'::regclass
		AND attname = 'market_observation' AND NOT attisdropped)`).Scan(&hasColumn); err != nil || hasColumn {
		t.Fatalf("dry-run migrated legacy schema: column=%v err=%v", hasColumn, err)
	}
	h.sent(0)
	h.options.DryRun = false

	var oldState []byte
	hour := h.now
	for i := 0; i < 4; i++ {
		h.now = hour.Add(time.Duration(i) * time.Hour)
		h.run(false)
	}
	h.sent(1) // initial below-price alert
	h.now = h.now.Add(20 * time.Minute)
	h.run(false) // same UTC hour does not advance the count
	var before []byte
	if err := conn.QueryRow(ctx, `SELECT market_observation::text FROM public.marketwatch_state WHERE id`).Scan(&before); err != nil {
		t.Fatal(err)
	}

	h.now = hour.Add(4 * time.Hour)
	pending := "saved alert from previous observation"
	state := h.state()
	above := state.Rules[ruleKey("90", ConditionAbove, 90, "")]
	below := state.Rules[ruleKey("90", ConditionBelow, 110, "")]
	eth := state.Rules[ruleKey("80", "absolute-change", 5, "24h")]
	if above == nil || below == nil || eth == nil {
		t.Fatalf("missing fixture rules: %v", state.Rules)
	}
	// Arrange active/pending combinations to ensure stale data does not rearm
	// an existing rule or create a new alert, while a previous delivery is retried.
	above.Active = true
	below.Active = false
	eth.Active = true
	eth.Pending = &Pending{ObservedAt: h.now.Add(-time.Hour), Message: pending}
	encoded, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	setPostgresTestStateJSON(t, encoded)

	h.options.DryRun = true
	h.run(true)
	h.sent(1)
	var afterDryRun []byte
	if err := conn.QueryRow(ctx, `SELECT market_observation::text FROM public.marketwatch_state WHERE id`).Scan(&afterDryRun); err != nil || !postgresTestJSONEqual(t, before, afterDryRun) {
		t.Fatalf("dry-run changed observation: err=%v", err)
	}
	h.options.DryRun = false

	failure := h.run(true)
	if !strings.Contains(failure.Error(), "suspected frozen CoinLore quotes") ||
		!strings.Contains(h.logs.String(), "market_quotes_stale") {
		t.Fatalf("not a frozen quote failure: %v; logs=%s", failure, h.logs.String())
	}
	h.sent(2)
	state = h.state()
	if h.messages[1].Get("message") != pending ||
		state.Rules[ruleKey("80", "absolute-change", 5, "24h")].Pending != nil ||
		!state.Rules[ruleKey("90", ConditionAbove, 90, "")].Active ||
		state.Rules[ruleKey("90", ConditionBelow, 110, "")].Active {
		t.Fatal("stale quote altered price rules or did not finish the pending delivery")
	}

	// Previous code strictly decodes and writes only state; a rollback
	// must be able to do both without changing the new observation.
	var observation []byte
	if err := conn.QueryRow(ctx, `SELECT state, market_observation FROM public.marketwatch_state WHERE id = true`).Scan(&oldState, &observation); err != nil {
		t.Fatal(err)
	}
	if _, err := decodeState(oldState); err != nil {
		t.Fatalf("State v2 compatibility: %v", err)
	}
	if _, err := conn.Exec(ctx, `UPDATE public.marketwatch_state SET state = $1 WHERE id = true`, oldState); err != nil {
		t.Fatal(err)
	}
	var afterOldWrite []byte
	if err := conn.QueryRow(ctx, `SELECT market_observation FROM public.marketwatch_state WHERE id = true`).Scan(&afterOldWrite); err != nil ||
		!postgresTestJSONEqual(t, observation, afterOldWrite) {
		t.Fatalf("v2 write changed observation: err=%v", err)
	}
	h.run(true) // a same-hour retry after the threshold still fails
	h.sent(2)

	h.now = hour.Add(5 * time.Hour)
	h.prices("81", "0", "0", "50", "0", "0")
	h.run(false)
	h.sent(3) // below rule can fire again on fresh data
	if h.state().Rules[ruleKey("90", ConditionAbove, 90, "")].Active {
		t.Fatal("fresh reading did not rearm above-price rule")
	}

	events.check(h, []string{
		"/fixture/start", "/fixture", "/fixture/start", "/fixture", "/fixture/start", "/fixture", "/fixture/start", "/fixture",
		"/fixture/start", "/fixture", "/fixture/start", "/fixture/fail", "/fixture/start", "/fixture/fail",
		"/fixture/start", "/fixture",
	})
}

func TestE2EStaleQuoteSeriesRestart(t *testing.T) {
	for _, cause := range []string{"gap", "incomplete", "change", "same-hour change", "coin set", "required window"} {
		t.Run(cause, func(t *testing.T) {
			h := newHarness(t, `rules:
 - {coin: btc, above: 1000}
 - {coin: eth, threshold: 100, window: 24h}
`)
			for i := 0; i < 4; i++ {
				h.prices("100", "not-required", fmt.Sprint(i), "50", "0", "not-required")
				h.run(false)
				h.now = h.now.Add(time.Hour)
			}
			start := h.now
			switch cause {
			case "gap":
				h.now = start.Add(time.Hour)
			case "incomplete":
				h.prices("2000", "0", "0", "50", "missing", "0")
				h.run(true)
				h.sent(1) // the complete BTC rule still evaluates
				if !strings.Contains(h.logs.String(), "rule_skipped") || strings.Contains(h.logs.String(), "market_quotes_stale") {
					t.Fatalf("incomplete data did not retain the old path: %s", h.logs.String())
				}
				h.now = start.Add(time.Hour)
				h.prices("100", "not-required", "0", "50", "0", "not-required")
			case "change":
				h.prices("100", "not-required", "0", "50", "1", "not-required")
			case "same-hour change":
				h.now = start.Add(-40 * time.Minute)
				h.prices("100", "not-required", "0", "50", "1", "not-required")
			case "coin set":
				h.config("rules:\n - {coin: btc, above: 1000}\n")
			case "required window":
				h.config("rules:\n - {coin: btc, above: 1000}\n - {coin: eth, threshold: 100, window: 7d}\n")
				h.prices("100", "not-required", "0", "50", "0", "0")
			}
			for i := 0; i < 5; i++ {
				h.run(i == 4)
				h.now = h.now.Add(time.Hour)
			}
		})
	}
}
