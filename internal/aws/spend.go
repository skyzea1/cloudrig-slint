package aws

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/diag"
	"github.com/skyzea1/cloudrig-slint/internal/fx"
)

// SpendReport holds month-to-date AWS unblended spend from AWS Cost Explorer.
type SpendReport struct {
	Provider    string  `json:"provider"`
	PeriodStart string  `json:"period_start"`
	PeriodEnd   string  `json:"period_end"`
	TotalUSD    float64 `json:"total_usd"`
	TotalMYR    float64 `json:"total_myr"`
	FXRate      float64 `json:"fx_rate"`
	FXFallback  bool    `json:"fx_fallback,omitempty"`
	Available   bool    `json:"available"`
	Note        string  `json:"note,omitempty"`
	ConsoleURL  string  `json:"console_url"`
}

// GetMonthSpend queries AWS Cost Explorer (`aws ce get-cost-and-usage`) for
// the current UTC month-to-date unblended cost.
func GetMonthSpend(ctx context.Context, _ *config.Env) *SpendReport {
	now := time.Now().UTC()
	start := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC).Format("2006-01-02")
	end := now.AddDate(0, 0, 1).Format("2006-01-02")
	if end == start {
		end = now.AddDate(0, 0, 2).Format("2006-01-02")
	}

	fxRate, fxFallback := fx.FetchUSDToMYRWithStatus(ctx, nil)
	rep := &SpendReport{
		Provider:    "aws",
		PeriodStart: start,
		PeriodEnd:   end,
		FXRate:      fxRate,
		FXFallback:  fxFallback,
		ConsoleURL:  "https://us-east-1.console.aws.amazon.com/costmanagement/home#/cost-explorer",
	}

	// Cost Explorer API always runs in us-east-1.
	raw, err := runAWS(ctx, "us-east-1", "ce", "get-cost-and-usage",
		"--time-period", fmt.Sprintf("Start=%s,End=%s", start, end),
		"--granularity", "MONTHLY",
		"--metrics", "UnblendedCost",
	)
	if err != nil {
		d := formatAWSReportError(err)
		rep.Available = false
		if d.Code == diag.CodeAWSCLIError {
			rep.Note = "Cost Explorer unavailable (enable Cost Explorer in AWS Billing Console or grant ce:GetCostAndUsage): " + d.Summary
		} else {
			rep.Note = "Cost Explorer unavailable: " + diag.FormatReportLine(d)
		}
		return rep
	}

	var resp struct {
		ResultsByTime []struct {
			Total struct {
				UnblendedCost struct {
					Amount string `json:"Amount"`
					Unit   string `json:"Unit"`
				} `json:"UnblendedCost"`
			} `json:"Total"`
		} `json:"ResultsByTime"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		rep.Available = false
		rep.Note = "Could not parse AWS Cost Explorer response: " + err.Error()
		return rep
	}

	var total float64
	for _, r := range resp.ResultsByTime {
		if v, err := strconv.ParseFloat(r.Total.UnblendedCost.Amount, 64); err == nil {
			total += v
		}
	}
	rep.TotalUSD = total
	rep.TotalMYR = total * fxRate
	rep.Available = true
	return rep
}
