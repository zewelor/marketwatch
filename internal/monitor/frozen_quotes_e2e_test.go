package monitor

import (
	"context"
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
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
	h.options.DryRun = false
	h.pushStatus = 503
	err = h.run(true)
	h.checkObservation(conn, 5)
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
	h.checkObservation(conn, 5)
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

func (h *harness) checkObservation(conn *pgx.Conn, wantCount int) {
	h.t.Helper()
	var hour string
	var consecutive int
	err := conn.QueryRow(context.Background(), `SELECT quote_observation->>'hour',
		(quote_observation->>'consecutive')::bigint FROM public.marketwatch_state WHERE id = true`).Scan(&hour, &consecutive)
	if err != nil {
		h.t.Fatal(err)
	}
	wantHour := h.now.UTC().Truncate(time.Hour).Format(time.RFC3339)
	if hour != wantHour || consecutive != wantCount {
		h.t.Fatalf("step %d: stored hour=%s consecutive=%d, want hour=%s consecutive=%d", h.step, hour, consecutive, wantHour, wantCount)
	}
}

func TestE2EQuoteSeriesContinuity(t *testing.T) {
	h := newHarness(t, fourRules)
	conn := connectPostgresTest(t, "marketwatch_test")
	runAfter := func(elapsed time.Duration, wantCount int) {
		t.Helper()
		h.now = h.now.Add(elapsed)
		err := h.run(wantCount >= 5)
		if err != nil && !strings.Contains(err.Error(), "suspected frozen CoinLore quotes") {
			t.Fatalf("observation %d: expected freeze, got %v", wantCount, err)
		}
		h.checkObservation(conn, wantCount)
	}

	h.prices("90", "1", "", "60", "1", "2")
	h.run(false) // BTC's 7d change is unused.
	runAfter(59*time.Minute, 1)
	runAfter(time.Minute, 2) // 12:59 and 13:00 fall in different UTC hours.
	runAfter(2*time.Hour, 1) // A missing hour breaks the series.
	for count := 2; count <= 6; count++ {
		runAfter(time.Hour, count)
	}

	h.now = h.now.Add(-time.Hour)
	for _, change := range []string{"2", "invalid"} {
		h.prices("90", "1", "", "60", "1", change)
		if err := h.run(true); !strings.Contains(err.Error(), "precedes stored observation") {
			t.Fatalf("expected clock rollback error, got %v", err)
		}
		if strings.Contains(h.logs.String(), "rule_evaluated") {
			t.Fatal("evaluated rules during clock rollback")
		}
	}
	h.now = h.now.Add(time.Hour)
	h.checkObservation(conn, 6)

	h.prices("90", "2", "", "60", "1", "2") // Only BTC's 24h change moves.
	runAfter(time.Hour, 1)
	h.prices("90", "2", "", "60", "1", "3") // Only ETH's 7d change moves.
	runAfter(time.Hour, 1)

	h.now = h.now.Add(time.Hour)
	h.prices("90", "2", "", "50", "1", "invalid")
	h.run(true)
	h.sent(1) // A bad 7d value must not suppress a valid ETH price rule.
	if !strings.Contains(h.logs.String(), "rule_skipped") || strings.Contains(h.logs.String(), "market_quotes_suspected_frozen") {
		t.Fatal("partial data did not use the existing rule error path")
	}
	h.prices("90", "2", "", "60", "1", "3")
	runAfter(0, 1) // The partial run interrupted the series even within this hour.

	h.config(oneRule)
	runAfter(time.Hour, 1) // Removing ETH changes the monitored set.
	for count := 2; count <= 5; count++ {
		runAfter(time.Hour, count)
	}
	h.prices("91", "2", "", "60", "1", "3")
	runAfter(time.Hour, 1) // A percentage-only rule still tracks the USD price.

	h.now = h.now.Add(time.Hour)
	h.marketStatus = 503
	h.run(true)
	h.marketStatus = 200
	runAfter(0, 1) // The failed fetch interrupted the series.
}

func TestE2EClockRollback(t *testing.T) {
	const config = oneRule + "  - {coin: eth, above: 100}\n"
	h := newHarness(t, config)
	conn := connectPostgresTest(t, "marketwatch_test")
	snapshot := func() string {
		t.Helper()
		var row string
		if err := conn.QueryRow(context.Background(), "SELECT to_jsonb(s)::text FROM "+testStateTable+" s").Scan(&row); err != nil {
			t.Fatal(err)
		}
		return row
	}
	h.pushStatus = 503
	h.run(true)
	h.sent(1)
	original := h.messages[0].Get("message")

	checkRollback := func(sent int) {
		t.Helper()
		before := snapshot()
		h.config(oneRule) // An early save would remove the ETH rule.
		h.now = h.now.Add(-time.Hour)
		if err := h.run(true); !strings.Contains(err.Error(), "precedes stored observation") {
			t.Fatalf("expected clock rollback error, got %v", err)
		}
		h.sent(sent)
		if snapshot() != before {
			t.Fatal("clock rollback changed stored state")
		}
		if strings.Contains(h.logs.String(), "rule_removed") {
			t.Fatal("clock rollback reported a rule removal")
		}
		h.now = h.now.Add(time.Hour)
		h.config(config)
	}
	checkRollback(1)

	h.now = h.now.Add(time.Hour)
	h.marketStatus = 503
	h.run(true) // The failed fetch breaks the series but records the check hour.
	h.sent(2)
	h.marketStatus, h.pushStatus = 200, 200
	checkRollback(2)
	h.run(false)
	h.sent(3)
	if h.messages[2].Get("message") != original {
		t.Fatal("clock rollback replaced the queued alert")
	}
	h.checkObservation(conn, 1)
}

func TestE2EQuoteCounterOverflow(t *testing.T) {
	h := newHarness(t, oneRule)
	h.prices("100", "1", "", "50", "", "")
	h.run(false)
	conn := connectPostgresTest(t, "marketwatch_test")
	_, err := conn.Exec(context.Background(), `UPDATE public.marketwatch_state
		SET quote_observation = jsonb_set(quote_observation, '{consecutive}', to_jsonb($1::bigint))`, math.MaxInt-1)
	if err != nil {
		t.Fatal(err)
	}
	h.now = h.now.Add(time.Hour)
	h.run(true)
	h.checkObservation(conn, math.MaxInt)

	h.now = h.now.Add(time.Hour)
	if err := h.run(true); !strings.Contains(err.Error(), "quote observation counter overflow") {
		t.Fatalf("expected overflow error, got %v", err)
	}
	h.now = h.now.Add(-time.Hour)
	h.checkObservation(conn, math.MaxInt)
}

func TestE2EQuoteObservationPermissions(t *testing.T) {
	h := newHarness(t, oneRule)
	h.prices("100", "1", "", "50", "", "")
	h.run(false)
	conn := connectPostgresTest(t, "marketwatch_test")
	exec := func(sql string) {
		t.Helper()
		if _, err := conn.Exec(context.Background(), sql); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE ROLE preview")
	t.Cleanup(func() { exec("DROP OWNED BY preview; DROP ROLE preview") })
	exec("GRANT SELECT (id, state) ON public.marketwatch_state TO preview")
	t.Setenv("PGOPTIONS", "-c role=preview")
	h.options.DryRun = true
	h.now = h.now.Add(-time.Hour)
	if err := h.run(true); !strings.Contains(err.Error(), "SQLSTATE 42501") {
		t.Fatalf("expected insufficient privileges, got %v", err)
	}
	exec("GRANT SELECT (quote_observation) ON public.marketwatch_state TO preview")
	if err := h.run(true); !strings.Contains(err.Error(), "precedes stored observation") {
		t.Fatalf("expected clock rollback error, got %v", err)
	}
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
		`{"hour":"2026-10-07T12:00:00Z","coins":null}`,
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
