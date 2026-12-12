package monitor

import (
	"encoding/json"
	"errors"
	"reflect"
	"time"

	"marketwatch/internal/catalog"
)

const frozenQuoteThreshold = 5

// Incomplete checks retain only the hour to detect clock rollback.
type quoteObservation struct {
	Hour        time.Time                      `json:"hour"`
	Consecutive int                            `json:"consecutive,omitempty"`
	Coins       map[string]map[string]*float64 `json:"coins,omitempty"`
}

func observeQuotes(previous *quoteObservation, hour time.Time, coins map[string]map[string]*float64) *quoteObservation {
	current := &quoteObservation{Hour: hour, Consecutive: 1, Coins: coins}
	if previous != nil && reflect.DeepEqual(previous.Coins, coins) {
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
	if o.Hour.IsZero() || offset != 0 || !o.Hour.Equal(o.Hour.Truncate(time.Hour)) {
		return nil, invalid
	}
	if len(fields) == 1 {
		return &o, nil
	}
	if o.Consecutive < 1 || len(o.Coins) == 0 {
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
