package monitor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const coinGeckoMaxAge = 10 * time.Minute

var coinGecko = struct{ Name, URL string }{"CoinGecko", "https://www.coingecko.com"}

// Explicit mapping preserves the IDs and fingerprints in existing rules.
// Symbol matching is ambiguous and can silently select a different asset.
var coinGeckoIDs = map[string]string{"90": "bitcoin", "80": "ethereum", "2": "dogecoin"}

func (r *Runner) fetchCoinGecko(ctx context.Context, rules []Rule, key string) (map[string]quote, error) {
	ids := make([]string, 0, len(rules))
	wanted := make(map[string]string, len(rules))
	for _, rule := range rules {
		id, ok := coinGeckoIDs[rule.Coin]
		if !ok {
			return nil, fmt.Errorf("CoinGecko has no configured mapping for coin ID %s", rule.Coin)
		}
		if _, ok := wanted[id]; !ok {
			ids = append(ids, id)
			wanted[id] = rule.Coin
		}
	}
	params := url.Values{
		"vs_currency": {"usd"}, "ids": {strings.Join(ids, ",")},
		"price_change_percentage": {"24h,7d"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.coinGeckoURL+"?"+params.Encode(), nil)
	if err != nil {
		return nil, errors.New("create CoinGecko request failed")
	}
	req.Header.Set("x-cg-demo-api-key", key)
	resp, err := r.Client.Do(req)
	if err != nil {
		return nil, errors.New("CoinGecko request failed or cancelled")
	}
	body, err := readBody(resp)
	if err != nil {
		return nil, err
	}
	fetched := r.Now().UTC()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("CoinGecko HTTP %d", resp.StatusCode)
	}
	var rows []struct {
		ID          string          `json:"id"`
		Price       json.RawMessage `json:"current_price"`
		Day         json.RawMessage `json:"price_change_percentage_24h"`
		Week        json.RawMessage `json:"price_change_percentage_7d_in_currency"`
		LastUpdated json.RawMessage `json:"last_updated"`
	}
	if err := json.Unmarshal(body, &rows); err != nil || rows == nil {
		return nil, errors.New("invalid CoinGecko JSON")
	}
	quotes := make(map[string]quote, len(wanted))
	for _, row := range rows {
		id, ok := wanted[row.ID]
		if !ok {
			continue
		}
		if _, duplicate := quotes[id]; duplicate {
			quotes[id] = quote{priceErr: errors.New("duplicate CoinGecko ID")}
			continue
		}
		q := quote{fetchedAt: fetched}
		q.price, q.priceErr = coinGeckoNumber(row.Price, true)
		q.day, q.dayErr = coinGeckoNumber(row.Day, false)
		q.week, q.weekErr = coinGeckoNumber(row.Week, false)
		if err := json.Unmarshal(row.LastUpdated, &q.sourceUpdatedAt); err != nil {
			q.sourceUpdatedAt = time.Time{}
		}
		quotes[id] = q
	}
	return quotes, nil
}

func coinGeckoNumber(raw json.RawMessage, positive bool) (float64, error) {
	var v *float64
	if err := json.Unmarshal(raw, &v); err != nil || v == nil {
		return 0, errors.New("missing or non-numeric value")
	}
	if math.IsNaN(*v) || math.IsInf(*v, 0) || (positive && *v <= 0) {
		return 0, errors.New("invalid numeric value")
	}
	return *v, nil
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
