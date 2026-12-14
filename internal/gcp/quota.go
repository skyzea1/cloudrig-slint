package gcp

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// QuotaItem describes a single GCP Compute Engine GPU quota entry.
type QuotaItem struct {
	Metric    string  `json:"metric"`
	Scope     string  `json:"scope"` // global | region
	Limit     float64 `json:"limit"`
	Usage     float64 `json:"usage"`
	Available float64 `json:"available"`
	OK        bool    `json:"ok"`
	Note      string  `json:"note,omitempty"`
}

// QuotaReport summarizes live global and regional GPU quotas in GCP.
type QuotaReport struct {
	Provider   string      `json:"provider"`
	Project    string      `json:"project"`
	Region     string      `json:"region"`
	AllOK      bool        `json:"all_ok"`
	Quotas     []QuotaItem `json:"quotas"`
	ConsoleURL string      `json:"console_url"`
	Warnings   []string    `json:"warnings,omitempty"`
}

type gceQuotaEntry struct {
	Metric string  `json:"metric"`
	Limit  float64 `json:"limit"`
	Usage  float64 `json:"usage"`
}

// CheckGPUQuotas queries live Compute Engine global (GPUS_ALL_REGIONS) and
// regional Spot/On-Demand GPU quotas for the configured project and region.
func (c *Client) CheckGPUQuotas(ctx context.Context) (*QuotaReport, error) {
	region := c.EffectiveRegion()
	rep := &QuotaReport{
		Provider:   "gcp",
		Project:    c.Project,
		Region:     region,
		ConsoleURL: fmt.Sprintf("https://console.cloud.google.com/iam-admin/quotas?project=%s", url.QueryEscape(c.Project)),
	}

	globalOK := false
	regionalOK := false

	// 1. Global project quota: GPUS_ALL_REGIONS
	projURL, err := c.computeURLWithQuery(url.Values{"fields": {fieldsQuotas}}, "projects", c.Project)
	if err != nil {
		return nil, fmt.Errorf("fetch global project quotas: %w", err)
	}
	var projResp struct {
		Quotas []gceQuotaEntry `json:"quotas"`
	}
	if _, err := c.doJSON(ctx, http.MethodGet, projURL, nil, &projResp); err != nil {
		return nil, fmt.Errorf("fetch global project quotas: %w", err)
	}
	foundGlobal := false
	for _, q := range projResp.Quotas {
		if q.Metric == "GPUS_ALL_REGIONS" {
			foundGlobal = true
			avail := max(q.Limit-q.Usage, 0)
			ok := avail >= 1
			if ok {
				globalOK = true
			}
			note := "Required >= 1 for any GPU VM in any region"
			if !ok {
				if q.Limit < 1 {
					note = "Limit is 0 — request GPUS_ALL_REGIONS >= 1 in Cloud Console"
				} else {
					note = fmt.Sprintf("No available GPU quota (limit=%.0f, usage=%.0f) — stop a running GPU VM or request a higher GPUS_ALL_REGIONS limit", q.Limit, q.Usage)
				}
			}
			rep.Quotas = append(rep.Quotas, QuotaItem{
				Metric:    q.Metric,
				Scope:     "global",
				Limit:     q.Limit,
				Usage:     q.Usage,
				Available: avail,
				OK:        ok,
				Note:      note,
			})
			break
		}
	}
	if !foundGlobal {
		rep.Warnings = append(rep.Warnings, "GPUS_ALL_REGIONS metric not returned by Compute Engine API")
	}

	// 2. Regional GPU quotas
	regURL, regURLErr := c.computeURLWithQuery(url.Values{"fields": {fieldsQuotas}}, "projects", c.Project, "regions", region)
	var regResp struct {
		Quotas []gceQuotaEntry `json:"quotas"`
	}
	if regURLErr != nil {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("regional quotas (%s): %v", region, regURLErr))
	} else if _, err := c.doJSON(ctx, http.MethodGet, regURL, nil, &regResp); err != nil {
		rep.Warnings = append(rep.Warnings, fmt.Sprintf("regional quotas (%s): %v", region, err))
	} else {
		wanted := map[string]string{
			"PREEMPTIBLE_NVIDIA_T4_GPUS": "Spot T4 (n1-standard-*)",
			"PREEMPTIBLE_NVIDIA_L4_GPUS": "Spot L4 (g2-standard-*)",
			"NVIDIA_T4_GPUS":             "On-Demand T4 (n1-standard-*)",
			"NVIDIA_L4_GPUS":             "On-Demand L4 (g2-standard-*)",
		}
		for _, q := range regResp.Quotas {
			note, isWanted := wanted[q.Metric]
			if !isWanted {
				if strings.Contains(q.Metric, "NVIDIA_") && strings.HasSuffix(q.Metric, "_GPUS") && q.Limit > 0 {
					note = "Additional GPU quota available in " + region
				} else {
					continue
				}
			}
			avail := max(q.Limit-q.Usage, 0)
			ok := avail >= 1
			if ok {
				regionalOK = true
			}
			rep.Quotas = append(rep.Quotas, QuotaItem{
				Metric:    q.Metric,
				Scope:     region,
				Limit:     q.Limit,
				Usage:     q.Usage,
				Available: avail,
				OK:        ok,
				Note:      note,
			})
		}
	}

	rep.AllOK = globalOK && regionalOK
	return rep, nil
}
