package monitor

import (
	"encoding/json"
	"errors"
	"maps"
	"time"

	"marketwatch/internal/catalog"
)

const frozenQuoteThreshold = 5

// SQL NULL means there is no complete observation in the current series.
type quoteObservation struct {
	Hour        time.Time                      `json:"hour"`
	Consecutive int                            `json:"consecutive"`
	Coins       map[string]map[string]*float64 `json:"coins"`
}

func observeQuotes(previous *quoteObservation, hour time.Time, coins map[string]map[string]*float64) *quoteObservation {
	current := &quoteObservation{Hour: hour, Consecutive: 1, Coins: coins}
	if previous != nil && maps.EqualFunc(previous.Coins, coins, func(a, b map[string]*float64) bool {
		return maps.EqualFunc(a, b, func(a, b *float64) bool { return *a == *b })
	}) {
		switch {
		case hour.Equal(previous.Hour):
			current.Consecutive = previous.Consecutive
		case hour.Equal(previous.Hour.Add(time.Hour)):
			current.Consecutive = previous.Consecutive + 1
		}
	}
	return current
}

func decodeQuoteObservation(data []byte) (*quoteObservation, error) {
	if data == nil {
		return nil, nil
	}
	invalid := errors.New("invalid quote observation; state left unchanged")
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, invalid
	}
	if err := exactFields(fields, "hour", "consecutive", "coins"); err != nil {
		return nil, invalid
	}
	var o quoteObservation
	if err := json.Unmarshal(data, &o); err != nil {
		return nil, invalid
	}
	_, offset := o.Hour.Zone()
	if o.Hour.IsZero() || offset != 0 || !o.Hour.Equal(o.Hour.Truncate(time.Hour)) || o.Consecutive < 1 || len(o.Coins) == 0 {
		return nil, invalid
	}
	for id, fields := range o.Coins {
		canonicalID, err := catalog.NormalizeID(id)
		price := fields["price_usd"]
		if err != nil || id != canonicalID || price == nil || *price <= 0 {
			return nil, invalid
		}
		for field, value := range fields {
			if _, isWindow := windowQuotes[Window(field)]; value == nil || (field != "price_usd" && !isWindow) {
				return nil, invalid
			}
		}
	}
	return &o, nil
}
