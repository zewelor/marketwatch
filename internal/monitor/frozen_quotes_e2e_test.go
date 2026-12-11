package monitor

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestE2EFrozenQuotes(t *testing.T) {
	h := newHarness(t, `rules:
  - {coin: btc, above: 100}
  - {coin: btc, above: 120}
  - {coin: eth, above: 100}
`)
	prices := func(btc string) { h.prices(btc, "", "", "50", "", "") }
	prices("100")
	trigger := ruleKey("90", "above", 100, "")
	rearm := ruleKey("90", "above", 120, "")
	expire := ruleKey("80", "above", 100, "")
	for range 4 {
		h.run(false)
		h.now = h.now.Add(time.Hour)
	}
	h.sent(1)
	state := h.state()
	state.Rules[trigger].Active = false
	state.Rules[rearm] = &RuleState{Fingerprint: rearm, Active: true, Pending: &Pending{ObservedAt: h.now.Add(-time.Hour), Message: "queued before freeze"}}
	state.Rules[expire].Pending = &Pending{ObservedAt: h.now.Add(-pendingLifetime), Message: "expired before freeze"}
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	setPostgresTestStateJSON(t, data)

	events := &healthchecksEvents{}
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		events.record(req.URL.Path)
	}))
	defer server.Close()
	h.options.HealthchecksPingURL = server.URL + "/fixture-check"

	// Same numeric values despite JSON row order, numeric spelling and unused windows.
	h.market = `[{"id":"90","price_usd":"100.0","percent_change_7d":"99"},{"id":"80","price_usd":"50.00"}]`
	h.options.DryRun = true
	err = h.run(true)
	if !strings.Contains(err.Error(), "suspected frozen CoinLore quotes") {
		t.Fatalf("dry-run missed freeze: %v", err)
	}
	h.sent(1)
	events.check(h, nil)
	afterDryRun, _ := postgresTestStateJSON(t)
	if !postgresTestJSONEqual(t, afterDryRun, data) {
		t.Fatal("dry-run changed alert state")
	}

	conn := connectPostgresTest(t, "marketwatch_test")
	checkFrozenObservation := func() {
		t.Helper()
		var hour string
		var consecutive int
		err := conn.QueryRow(context.Background(), `SELECT quote_observation->>'hour',
			(quote_observation->>'consecutive')::int FROM public.marketwatch_state WHERE id = true`).Scan(&hour, &consecutive)
		if err != nil {
			t.Fatal(err)
		}
		wantHour := h.now.UTC().Truncate(time.Hour).Format(time.RFC3339)
		if hour != wantHour || consecutive != 5 {
			t.Fatalf("stored observation: hour=%s consecutive=%d, want hour=%s consecutive=5", hour, consecutive, wantHour)
		}
	}

	h.options.DryRun = false
	h.pushStatus = 503
	err = h.run(true)
	checkFrozenObservation()
	if !strings.Contains(err.Error(), "suspected frozen CoinLore quotes") || !strings.Contains(h.logs.String(), "market_quotes_suspected_frozen") {
		t.Fatalf("missing freeze diagnosis: %v; %s", err, h.logs.String())
	}
	h.sent(2)
	state = h.state()
	if state.Rules[trigger].Active || !state.Rules[rearm].Active || state.Rules[rearm].Pending == nil || state.Rules[expire].Pending != nil {
		t.Fatalf("freeze changed alert decisions or failed to preserve queue semantics: %+v", state.Rules)
	}
	h.pushStatus = 200
	h.run(true) // Same-hour retry remains frozen and can deliver queued work.
	checkFrozenObservation()
	h.sent(3)
	for _, i := range []int{1, 2} {
		if h.messages[i].Get("message") != "queued before freeze" {
			t.Fatalf("request %d did not use the saved message", i)
		}
	}
	if h.state().Rules[rearm].Pending != nil {
		t.Fatal("accepted retry remained pending")
	}
	prices("101")
	h.run(false) // A changed quote recovers even during the same hour.
	h.sent(4)
	state = h.state()
	if !state.Rules[trigger].Active || state.Rules[rearm].Active {
		t.Fatal("normal triggering and rearming did not resume")
	}
	events.check(h, []string{"/fixture-check/start", "/fixture-check/fail", "/fixture-check/start", "/fixture-check/fail", "/fixture-check/start", "/fixture-check"})
}

func TestE2EQuoteSeriesContinuity(t *testing.T) {
	h := newHarness(t, fourRules)
	h.prices("90", "1", "", "60", "1", "2")
	h.run(false) // BTC's 7d change is unused.
	h.now = h.now.Add(59 * time.Minute)
	h.run(false)
	for range 3 {
		h.now = h.now.Add(time.Hour)
		h.run(false)
	}
	h.now = h.now.Add(2 * time.Hour)
	h.run(false) // A missing UTC hour breaks a four-observation series.
	for range 3 {
		h.now = h.now.Add(time.Hour)
		h.run(false)
	}
	h.now = h.now.Add(time.Minute)
	h.run(true) // 12:59 to 13:00 are distinct UTC hours.
	h.now = h.now.Add(time.Hour)
	h.prices("90", "2", "", "60", "1", "2")
	h.run(false) // A change in the used 24h value restores normal evaluation.
	for range 3 {
		h.now = h.now.Add(time.Hour)
		h.run(false)
	}
	h.now = h.now.Add(time.Hour)
	h.prices("90", "2", "", "50", "1", "invalid")
	h.run(true)
	h.sent(1) // A bad 7d value must not suppress a valid ETH price rule.
	if !strings.Contains(h.logs.String(), "rule_skipped") || strings.Contains(h.logs.String(), "market_quotes_suspected_frozen") {
		t.Fatal("partial data did not use the existing rule error path")
	}
	h.prices("90", "2", "", "60", "1", "2")
	h.run(false) // The partial run interrupted the previous series even within this hour.
	for range 3 {
		h.now = h.now.Add(time.Hour)
		h.run(false)
	}
	h.now = h.now.Add(time.Hour)
	h.config(oneRule)
	h.run(false) // Same BTC values with ETH removed are a different set.
	for range 3 {
		h.now = h.now.Add(time.Hour)
		h.run(false)
	}
	h.now = h.now.Add(time.Hour)
	h.marketStatus = 503
	h.run(true)
	h.marketStatus = 200
	h.run(false) // An upstream failure also interrupted the series.
	for range 3 {
		h.now = h.now.Add(time.Hour)
		h.run(false)
	}
	h.now = h.now.Add(time.Hour)
	h.run(true)
}

func TestE2EQuoteObservationMigration(t *testing.T) {
	h := newHarness(t, oneRule)
	legacy := []byte(`{"version":2,"rules":{}}`)
	setPostgresTestStateJSON(t, legacy)
	conn := connectPostgresTest(t, "marketwatch_test")
	columnExists := func() bool {
		t.Helper()
		var exists bool
		err := conn.QueryRow(context.Background(), `SELECT EXISTS (
			SELECT FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name = 'marketwatch_state' AND column_name = 'quote_observation'
		)`).Scan(&exists)
		if err != nil {
			t.Fatal(err)
		}
		return exists
	}
	h.options.DryRun = true
	h.run(false)
	h.sent(0)
	if columnExists() {
		t.Fatal("dry-run migrated the legacy schema")
	}
	h.options.DryRun = false
	h.run(false)
	h.sent(1)
	var before, after string
	readObservation := func(dest *string) {
		t.Helper()
		if err := conn.QueryRow(context.Background(), "SELECT quote_observation::text FROM "+testStateTable).Scan(dest); err != nil {
			t.Fatal(err)
		}
	}
	readObservation(&before)
	h.now = h.now.Add(time.Hour)
	h.prices("90", "1", "", "50", "", "")
	h.options.DryRun = true
	h.run(false)
	h.sent(1)
	readObservation(&after)
	if before != after {
		t.Fatal("dry-run changed the persisted observation")
	}
	h.options.DryRun = false
	for _, invalid := range []string{
		`null`,
		`{"Hour":"2026-10-07T12:00:00Z","consecutive":1,"coins":{"90":{"price_usd":100,"24h":5}}}`,
		`{"hour":"2026-10-07T12:00:00Z","consecutive":1,"coins":{"090":{"price_usd":100,"24h":5}}}`,
	} {
		if _, err := conn.Exec(context.Background(), "UPDATE "+testStateTable+" SET quote_observation = $1::jsonb", invalid); err != nil {
			t.Fatal(err)
		}
		if err := h.run(true); !strings.Contains(err.Error(), "invalid quote observation") {
			t.Fatalf("corrupt observation was not rejected: %v", err)
		}
		readObservation(&after)
		if !postgresTestJSONEqual(t, []byte(after), []byte(invalid)) {
			t.Fatal("corrupt observation was overwritten")
		}
	}
}
