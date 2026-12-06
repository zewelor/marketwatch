package monitor

import (
	"maps"
	"time"
)

const staleQuoteCount = 5

type marketObservation struct {
	Hour   time.Time                     `json:"hour"`
	Quotes map[string]map[string]float64 `json:"quotes"`
	Count  int                           `json:"count"`
}

// An incomplete response has no observation. A missing hour resets the next
// complete series; a successful retry within the missing hour may fill it.
func observeMarket(previous *marketObservation, rules []Rule, quotes map[string]quote) (*marketObservation, bool) {
	next := &marketObservation{Quotes: make(map[string]map[string]float64), Count: 1}
	for _, rule := range rules {
		q, ok := quotes[rule.Coin]
		if !ok || q.priceErr != nil {
			return previous, false
		}
		next.Hour = q.fetchedAt.UTC().Truncate(time.Hour)
		values := next.Quotes[rule.Coin]
		if values == nil {
			values = map[string]float64{"price": q.price}
			next.Quotes[rule.Coin] = values
		}
		if getWindow, ok := windowQuotes[rule.Window]; ok {
			value, err := getWindow(q)
			if err != nil {
				return previous, false
			}
			values[string(rule.Window)] = value
		}
	}
	if previous != nil && maps.EqualFunc(previous.Quotes, next.Quotes, maps.Equal) {
		switch {
		case next.Hour.Equal(previous.Hour):
			next.Count = previous.Count
		case next.Hour.Equal(previous.Hour.Add(time.Hour)):
			next.Count = min(previous.Count+1, staleQuoteCount)
		}
	}
	return next, next.Count == staleQuoteCount
}
