package monitor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"
)

const pendingLifetime = 3 * time.Hour

type Options struct {
	ConfigPath                          string
	DryRun                              bool
	Token, User                         string
	HealthchecksPingURL                 string
	MarketProvider, CoinGeckoDemoAPIKey string
}
type Runner struct {
	Client                         *http.Client
	Now                            func() time.Time
	Logger                         *slog.Logger
	coinURL, coinGeckoURL, pushURL string
}

func New(logger *slog.Logger) *Runner {
	return &Runner{
		Client: &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		Now:    time.Now, Logger: logger, coinURL: "https://api.coinlore.net/api/ticker/",
		coinGeckoURL: "https://api.coingecko.com/api/v3/coins/markets", pushURL: "https://api.pushover.net/1/messages.json",
	}
}
func (r *Runner) Run(ctx context.Context, opts Options) (result error) {
	start := time.Now()
	if !opts.DryRun && opts.HealthchecksPingURL != "" {
		r.pingHealthchecks(ctx, opts.HealthchecksPingURL, "start")
		defer func() {
			event := "success"
			if result != nil {
				event = "fail"
			}
			r.pingHealthchecks(context.WithoutCancel(ctx), opts.HealthchecksPingURL, event)
		}()
	}
	evaluated, sent, created, expired := 0, 0, 0, 0
	defer func() {
		r.Logger.Info("summary", "evaluated", evaluated, "pending_created", created, "accepted", sent, "expired", expired, "failed", result != nil, "duration_ms", time.Since(start).Milliseconds(), "dry_run", opts.DryRun)
	}()
	rules, err := loadConfig(opts.ConfigPath)
	if err != nil {
		return err
	}
	if _, legacy := os.LookupEnv("MARKETWATCH_STATE"); legacy {
		return errors.New("MARKETWATCH_STATE is no longer supported; configure PostgreSQL with DB_* variables")
	}
	if !opts.DryRun && (strings.TrimSpace(opts.Token) == "" || strings.TrimSpace(opts.User) == "") {
		return errors.New("PUSHOVER_APP_TOKEN and PUSHOVER_USER_KEY are required")
	}
	source, sourceURL := coinLore.Name, coinLore.URL
	fetch := r.fetch
	var maxAge time.Duration
	switch opts.MarketProvider {
	case "", "coinlore":
	case "coingecko":
		key := strings.TrimSpace(opts.CoinGeckoDemoAPIKey)
		if key == "" {
			return errors.New("COINGECKO_DEMO_API_KEY is required for CoinGecko")
		}
		source, sourceURL = coinGecko.Name, coinGecko.URL
		maxAge = coinGeckoMaxAge
		fetch = func(ctx context.Context, rules []Rule) (map[string]quote, error) {
			return r.fetchCoinGecko(ctx, rules, key)
		}
	default:
		return errors.New("MARKETWATCH_PROVIDER must be coinlore or coingecko")
	}
	store, state, err := openState(ctx, opts.DryRun)
	if err != nil {
		return err
	}
	defer store.close()
	r.Logger.Info("check_started", "source", source, "source_url", sourceURL, "currency", "USD", "rules", len(rules), "dry_run", opts.DryRun)
	present := map[string]bool{}
	for _, rule := range rules {
		present[rule.ID] = true
	}
	// Version-2 state may still use manually named keys. Preserve matching
	// definitions, but never silently choose between conflicting entries.
	rekeyed := make(map[string]*RuleState, len(state.Rules))
	for id, old := range state.Rules {
		key := id
		if present[old.Fingerprint] {
			key = old.Fingerprint
		}
		if rekeyed[key] != nil {
			return fmt.Errorf("ambiguous state entries for rule fingerprint %s; state left unchanged", key)
		}
		rekeyed[key] = old
	}
	for id, old := range state.Rules {
		if present[old.Fingerprint] && id != old.Fingerprint {
			r.Logger.Info("rule_id_migrated", "previous_rule_id", id, "rule_id", old.Fingerprint, "dry_run", opts.DryRun)
		}
	}
	state.Rules = rekeyed
	for _, rule := range rules {
		old := state.Rules[rule.ID]
		if old == nil || old.Fingerprint != rule.ID {
			if old != nil {
				r.Logger.Warn("rule_reset", "rule_id", rule.ID, "pending_lost", old.Pending != nil)
			}
			state.Rules[rule.ID] = &RuleState{Fingerprint: rule.ID}
		}
	}
	for id, old := range state.Rules {
		if !present[id] {
			r.Logger.Warn("rule_removed", "rule_id", id, "pending_lost", old.Pending != nil)
			delete(state.Rules, id)
		}
	}
	var failures []error
	for _, rule := range rules {
		rs := state.Rules[rule.ID]
		if rs.Pending != nil && r.Now().Sub(rs.Pending.ObservedAt) >= pendingLifetime {
			r.Logger.Warn("pending_expired", "rule_id", rule.ID, "observed_at", rs.Pending.ObservedAt)
			rs.Pending = nil
			expired++
			failures = append(failures, fmt.Errorf("rule %q: pending expired without delivery", rule.ID))
		}
	}
	quotes, fetchErr := fetch(ctx, rules)
	if fetchErr != nil {
		r.Logger.Error("market_unavailable", "reason", fetchErr.Error())
		failures = append(failures, fetchErr)
	}
	for _, rule := range rules {
		if fetchErr != nil {
			continue
		}
		q, ok := quotes[rule.Coin]
		var dataErr error
		value := q.price
		if !ok {
			dataErr = fmt.Errorf("missing %s ID", source)
		} else if q.priceErr != nil {
			dataErr = q.priceErr
		} else {
			dataErr = quoteFreshness(q, maxAge)
			if quoteForWindow, hasWindow := windowQuotes[rule.Window]; dataErr == nil && hasWindow {
				value, dataErr = quoteForWindow(q)
			}
		}
		if dataErr != nil {
			r.Logger.Error("rule_skipped", "source", source, "rule_id", rule.ID, "coin", rule.Coin, "reason", dataErr.Error())
			failures = append(failures, fmt.Errorf("rule %q: %w", rule.ID, dataErr))
			continue
		}
		evaluated++
		rs := state.Rules[rule.ID]
		decision := "unchanged"
		if rs.Active {
			if rule.rearmed(value) {
				rs.Active = false
				decision = "rearmed"
			}
		} else if rule.triggered(value) {
			rs.Active = true
			decision = "alert"
			if rs.Pending != nil {
				r.Logger.Warn("pending_replaced", "rule_id", rule.ID, "lost_observed_at", rs.Pending.ObservedAt)
			}
			rs.Pending = render(rule, q.price, value, q.fetchedAt)
			created++
		}
		r.Logger.Info("rule_evaluated", "source", source, "rule_id", rule.ID, "coin", rule.Coin, "currency", "USD", "condition", rule.Condition, "threshold", rule.Threshold, "price", q.price, "window", rule.Window, "value", value, "fetched_at", q.fetchedAt, "decision", decision, "active", rs.Active, "pending", rs.Pending != nil, "dry_run", opts.DryRun)
	}
	if opts.DryRun {
		for _, rule := range rules {
			if p := state.Rules[rule.ID].Pending; p != nil {
				r.Logger.Info("would_send", "rule_id", rule.ID, "observed_at", p.ObservedAt, "message", p.Message)
			}
		}
		return errors.Join(failures...)
	}
	if err := store.save(ctx, state); err != nil {
		return errors.Join(append(failures, err)...)
	}
	for _, rule := range rules {
		rs := state.Rules[rule.ID]
		if rs.Pending == nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			return errors.Join(append(failures, err)...)
		}
		// Network time can move an event across the expiry boundary.
		if r.Now().Sub(rs.Pending.ObservedAt) >= pendingLifetime {
			rs.Pending = nil
			expired++
			failures = append(failures, fmt.Errorf("rule %q: pending expired before send", rule.ID))
			r.Logger.Warn("pending_expired", "rule_id", rule.ID)
			if err := store.save(ctx, state); err != nil {
				return errors.Join(append(failures, err)...)
			}
			continue
		}
		stop, err := r.send(ctx, rs.Pending, opts)
		if err != nil {
			r.Logger.Error("send_failed", "rule_id", rule.ID, "reason", err.Error(), "remaining_sends_stopped", stop)
			failures = append(failures, fmt.Errorf("rule %q: %w", rule.ID, err))
			if stop {
				break
			}
			continue
		}
		now := r.Now().UTC()
		rs.Pending = nil
		sent++
		r.Logger.Info("pushover_accepted", "rule_id", rule.ID, "accepted_at", now)
		if err := store.save(ctx, state); err != nil {
			return errors.Join(append(failures, err)...)
		}
	}
	return errors.Join(failures...)
}

func quoteFreshness(q quote, maxAge time.Duration) error {
	if maxAge == 0 {
		return nil // provider has no documented source timestamp
	}
	switch age := q.fetchedAt.Sub(q.sourceUpdatedAt); {
	case q.sourceUpdatedAt.IsZero():
		return errors.New("missing or invalid market source timestamp")
	case age < -time.Minute:
		return errors.New("market source timestamp is in the future")
	case age > maxAge:
		return fmt.Errorf("stale market source timestamp (age %s, limit %s)", age.Round(time.Second), maxAge)
	default:
		return nil
	}
}

func render(rule Rule, price, value float64, fetchedAt time.Time) *Pending {
	return &Pending{ObservedAt: fetchedAt, Message: rule.formatMessage(price, value)}
}
