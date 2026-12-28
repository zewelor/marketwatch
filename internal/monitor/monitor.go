package monitor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const pendingLifetime = 3 * time.Hour

type Options struct {
	ConfigPath          string
	DryRun              bool
	Token, User         string
	HealthchecksPingURL string
}

// Sources translate their API identifiers to the stable catalog IDs used by rules.
type quoteSource struct {
	name, url string
	fetch     func(context.Context, *http.Client, []string) (map[string]quote, error)
}

type Runner struct {
	Client  *http.Client
	Now     func() time.Time
	Logger  *slog.Logger
	source  quoteSource
	pushURL string
}

func New(logger *slog.Logger) *Runner {
	return &Runner{
		Client:  &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		Now:     time.Now,
		Logger:  logger,
		source:  coinLoreSource(coinLoreTickerURL),
		pushURL: "https://api.pushover.net/1/messages.json",
	}
}

type check struct {
	rules []Rule
	state State

	evaluated, created, sent, expired int
	failures                          []error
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
	var c check
	defer func() {
		r.Logger.Info("summary", "evaluated", c.evaluated, "pending_created", c.created, "accepted", c.sent, "expired", c.expired, "failed", result != nil, "duration_ms", time.Since(start).Milliseconds(), "dry_run", opts.DryRun)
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
	ttl := "86400"
	if raw, ok := os.LookupEnv("PUSHOVER_TTL_SECONDS"); ok {
		seconds, err := strconv.ParseUint(raw, 10, 64)
		if err != nil || seconds == 0 {
			return errors.New("PUSHOVER_TTL_SECONDS must be a positive integer")
		}
		ttl = strconv.FormatUint(seconds, 10)
	}
	store, state, err := openState(ctx, opts.DryRun)
	if err != nil {
		return err
	}
	defer store.close()
	r.Logger.Info("check_started", "source", r.source.name, "source_url", r.source.url, "currency", "USD", "rules", len(rules), "dry_run", opts.DryRun)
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

	beforeFetch := r.Now()
	quotes, fetchErr := r.source.fetch(ctx, r.Client, coinIDs(rules))
	fetchedAt := r.Now().UTC()
	hour := fetchedAt.Truncate(time.Hour)
	if previous := state.quoteObservation; previous != nil && hour.Before(previous.Hour) {
		return fmt.Errorf("quote hour %s precedes stored observation %s; state left unchanged", hour, previous.Hour)
	}

	c.rules, c.state = rules, state
	r.reconcileRules(&c, rekeyed, present, opts.DryRun)
	r.expirePending(&c, beforeFetch)
	if err := r.evaluateRules(&c, quotes, fetchErr, fetchedAt, opts.DryRun); err != nil {
		return err
	}
	if opts.DryRun {
		for _, rule := range rules {
			if p := c.state.Rules[rule.ID].Pending; p != nil {
				r.Logger.Info("would_send", "rule_id", rule.ID, "observed_at", p.ObservedAt, "message", p.Message)
			}
		}
		return errors.Join(c.failures...)
	}
	if err := store.save(ctx, c.state); err != nil {
		return errors.Join(append(c.failures, err)...)
	}
	return r.deliverPending(ctx, store, &c, opts, ttl)
}

func (r *Runner) reconcileRules(c *check, current map[string]*RuleState, present map[string]bool, dryRun bool) {
	for id, old := range c.state.Rules {
		if present[old.Fingerprint] && id != old.Fingerprint {
			r.Logger.Info("rule_id_migrated", "previous_rule_id", id, "rule_id", old.Fingerprint, "dry_run", dryRun)
		}
	}
	c.state.Rules = current
	for _, rule := range c.rules {
		old := current[rule.ID]
		if old == nil || old.Fingerprint != rule.ID {
			if old != nil {
				r.Logger.Warn("rule_reset", "rule_id", rule.ID, "pending_lost", old.Pending != nil)
			}
			current[rule.ID] = &RuleState{Fingerprint: rule.ID}
		}
	}
	for id, old := range current {
		if !present[id] {
			r.Logger.Warn("rule_removed", "rule_id", id, "pending_lost", old.Pending != nil)
			delete(current, id)
		}
	}
}

func (r *Runner) expirePending(c *check, beforeFetch time.Time) {
	for _, rule := range c.rules {
		rs := c.state.Rules[rule.ID]
		if rs.Pending != nil && beforeFetch.Sub(rs.Pending.ObservedAt) >= pendingLifetime {
			r.Logger.Warn("pending_expired", "rule_id", rule.ID, "observed_at", rs.Pending.ObservedAt)
			rs.Pending = nil
			c.expired++
			c.failures = append(c.failures, fmt.Errorf("rule %q: pending expired without delivery", rule.ID))
		}
	}
}

type ruleInput struct {
	rule         Rule
	price, value float64
}

func (r *Runner) ruleInputs(c *check, quotes map[string]quote, fetchErr error) ([]ruleInput, map[string]map[string]*float64) {
	if fetchErr != nil {
		r.Logger.Error("market_unavailable", "reason", fetchErr.Error())
		c.failures = append(c.failures, fetchErr)
		return nil, nil
	}
	inputs := make([]ruleInput, 0, len(c.rules))
	coins := map[string]map[string]*float64{}
	for _, rule := range c.rules {
		q, ok := quotes[rule.Coin]
		var dataErr error
		value := q.price
		if !ok {
			dataErr = fmt.Errorf("missing %s ID", r.source.name)
		} else if q.priceErr != nil {
			dataErr = q.priceErr
		} else if quoteForWindow, hasWindow := windowQuotes[rule.Window]; hasWindow {
			value, dataErr = quoteForWindow(q)
		}
		if dataErr != nil {
			r.Logger.Error("rule_skipped", "rule_id", rule.ID, "coin", rule.Coin, "reason", dataErr.Error())
			c.failures = append(c.failures, fmt.Errorf("rule %q: %w", rule.ID, dataErr))
			continue
		}
		inputs = append(inputs, ruleInput{rule, q.price, value})
		if coins[rule.Coin] == nil {
			coins[rule.Coin] = map[string]*float64{"price_usd": &q.price}
		}
		if rule.Window != WindowNone {
			coins[rule.Coin][string(rule.Window)] = &value
		}
	}
	return inputs, coins
}

func (r *Runner) evaluateRules(c *check, quotes map[string]quote, fetchErr error, fetchedAt time.Time, dryRun bool) error {
	hour := fetchedAt.Truncate(time.Hour)
	inputs, coins := r.ruleInputs(c, quotes, fetchErr)
	if len(inputs) == len(c.rules) {
		c.state.quoteObservation = observeQuotes(c.state.quoteObservation, hour, coins)
		if c.state.quoteObservation.Consecutive < 1 {
			return errors.New("quote observation counter overflow; state left unchanged")
		}
		if c.state.quoteObservation.Consecutive >= frozenQuoteThreshold {
			inputs = nil
			r.Logger.Warn("market_quotes_suspected_frozen", "hour", hour, "consecutive", c.state.quoteObservation.Consecutive, "coins", len(coins), "dry_run", dryRun)
			c.failures = append(c.failures, fmt.Errorf("suspected frozen %s quotes", r.source.name))
		}
	} else {
		c.state.quoteObservation = &quoteObservation{Hour: hour}
	}
	for _, input := range inputs {
		rule, value := input.rule, input.value
		c.evaluated++
		rs := c.state.Rules[rule.ID]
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
			rs.Pending = render(rule, input.price, value, fetchedAt)
			c.created++
		}
		r.Logger.Info("rule_evaluated", "source", r.source.name, "rule_id", rule.ID, "coin", rule.Coin, "currency", "USD", "condition", rule.Condition, "threshold", rule.Threshold, "price", input.price, "window", rule.Window, "value", value, "fetched_at", fetchedAt, "decision", decision, "active", rs.Active, "pending", rs.Pending != nil, "dry_run", dryRun)
	}
	return nil
}

func (r *Runner) deliverPending(ctx context.Context, store *postgresStore, c *check, opts Options, ttl string) error {
	for _, rule := range c.rules {
		rs := c.state.Rules[rule.ID]
		if rs.Pending == nil {
			continue
		}
		if err := ctx.Err(); err != nil {
			return errors.Join(append(c.failures, err)...)
		}
		// Network time can move an event across the expiry boundary.
		if r.Now().Sub(rs.Pending.ObservedAt) >= pendingLifetime {
			rs.Pending = nil
			c.expired++
			c.failures = append(c.failures, fmt.Errorf("rule %q: pending expired before send", rule.ID))
			r.Logger.Warn("pending_expired", "rule_id", rule.ID)
			if err := store.save(ctx, c.state); err != nil {
				return errors.Join(append(c.failures, err)...)
			}
			continue
		}
		stop, err := r.send(ctx, rs.Pending, opts, ttl)
		if err != nil {
			r.Logger.Error("send_failed", "rule_id", rule.ID, "reason", err.Error(), "remaining_sends_stopped", stop)
			c.failures = append(c.failures, fmt.Errorf("rule %q: %w", rule.ID, err))
			if stop {
				break
			}
			continue
		}
		now := r.Now().UTC()
		rs.Pending = nil
		c.sent++
		r.Logger.Info("pushover_accepted", "rule_id", rule.ID, "accepted_at", now)
		// Give an accepted delivery a bounded commit window during cancellation/SIGTERM.
		if err := store.save(context.WithoutCancel(ctx), c.state); err != nil {
			return errors.Join(append(c.failures, err)...)
		}
	}
	return errors.Join(c.failures...)
}

func render(rule Rule, price, value float64, fetchedAt time.Time) *Pending {
	return &Pending{ObservedAt: fetchedAt, Message: rule.formatMessage(price, value)}
}
