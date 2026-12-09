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
	return fetchFromURL(ctx, hc, defaultEndpoint)
}

func fetchFromURL(ctx context.Context, hc *http.Client, endpoint string) float64 {
	fxCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()

	if hc == nil {
		hc = &http.Client{Timeout: 4 * time.Second}
	}
	req, err := http.NewRequestWithContext(fxCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return defaultUSDToMYR
	}
	resp, err := hc.Do(req)
	if err != nil {
		return defaultUSDToMYR
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return defaultUSDToMYR
	}
	var body struct {
		Rates map[string]float64 `json:"rates"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseSize)).Decode(&body); err != nil {
		return defaultUSDToMYR
	}
	if r := body.Rates["MYR"]; r > 2.0 && r < 10.0 {
		return math.Round(r*100) / 100
	}
	return defaultUSDToMYR
}
