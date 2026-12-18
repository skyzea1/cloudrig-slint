// Package fx fetches live USD-to-MYR exchange rates for cloud cost estimates.
package fx

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"time"
)

const (
	defaultUSDToMYR = 4.45
	defaultEndpoint = "https://open.er-api.com/v6/latest/USD"
	maxResponseSize = 1 << 20 // 1 MiB
)

// FetchUSDToMYR returns the live USD-to-MYR exchange rate, falling back to a
// safe default if the upstream API is unreachable or returns an invalid rate.
func FetchUSDToMYR(ctx context.Context, hc *http.Client) float64 {
	rate, _ := FetchUSDToMYRWithStatus(ctx, hc)
	return rate
}

// FetchUSDToMYRWithStatus returns the USD-to-MYR exchange rate alongside a
// fallback flag that is true whenever the live lookup failed and the static
// fallback rate (4.45) was returned.
func FetchUSDToMYRWithStatus(ctx context.Context, hc *http.Client) (float64, bool) {
	return fetchFromURLWithStatus(ctx, hc, defaultEndpoint)
}

func fetchFromURL(ctx context.Context, hc *http.Client, endpoint string) float64 {
	rate, _ := fetchFromURLWithStatus(ctx, hc, endpoint)
	return rate
}

func fetchFromURLWithStatus(ctx context.Context, hc *http.Client, endpoint string) (float64, bool) {
	fxCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()

	if hc == nil {
		hc = &http.Client{Timeout: 4 * time.Second}
	}
	req, err := http.NewRequestWithContext(fxCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return defaultUSDToMYR, true
	}
	resp, err := hc.Do(req)
	if err != nil {
		return defaultUSDToMYR, true
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return defaultUSDToMYR, true
	}
	var body struct {
		Rates map[string]float64 `json:"rates"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize)).Decode(&body); err != nil {
		return defaultUSDToMYR, true
	}
	if r := body.Rates["MYR"]; r > 2.0 && r < 10.0 {
		return math.Round(r*100) / 100, false
	}
	return defaultUSDToMYR, true
}
