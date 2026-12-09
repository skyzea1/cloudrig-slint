package aws

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/skyzea1/cloudrig-win/internal/config"
)

// QuotaItem describes a single AWS EC2 Service Quota entry.
type QuotaItem struct {
	Code  string  `json:"code"`
	Name  string  `json:"name"`
	Limit float64 `json:"limit"`
	Unit  string  `json:"unit"`
	OK    bool    `json:"ok"`
	Note  string  `json:"note,omitempty"`
}

// QuotaReport summarizes live AWS EC2 G/VT GPU vCPU quotas.
type QuotaReport struct {
	Provider   string      `json:"provider"`
	Region     string      `json:"region"`
	AllOK      bool        `json:"all_ok"`
	Quotas     []QuotaItem `json:"quotas"`
	ConsoleURL string      `json:"console_url"`
	Warnings   []string    `json:"warnings,omitempty"`
}

// CheckGPUQuotas queries AWS Service Quotas for G and VT Spot (L-3819A6DF)
// and On-Demand (L-DB2E81BA) vCPU limits in the configured AWS region.
func CheckGPUQuotas(ctx context.Context, env *config.Env) *QuotaReport {
	region := strings.TrimSpace(env.Get("AWS_REGION"))
	if region == "" {
		region = "ap-southeast-1"
	}
	useSpot := env.Get("AWS_SPOT") != "0"

	rep := &QuotaReport{
		Provider:   "aws",
		Region:     region,
		ConsoleURL: fmt.Sprintf("https://%s.console.aws.amazon.com/servicequotas/home/services/ec2/quotas/L-3819A6DF", region),
	}

	specs := []struct {
		code string
		name string
		note string
	}{
		{
			code: "L-3819A6DF",
			name: "All G and VT Spot Instance Requests",
			note: "Needs >= 4 vCPUs for g4dn.xlarge / g5.xlarge / g6.xlarge Spot",
		},
		{
			code: "L-DB2E81BA",
			name: "Running On-Demand G and VT instances",
			note: "Needs >= 4 vCPUs for On-Demand fallback",
		},
	}

	spotOK := false
	odOK := false

	for _, sp := range specs {
		raw, err := runAWS(ctx, region, "service-quotas", "get-service-quota",
			"--service-code", "ec2",
			"--quota-code", sp.code,
		)
		if err != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("%s: %v", sp.code, err))
			rep.Quotas = append(rep.Quotas, QuotaItem{
				Code: sp.code,
				Name: sp.name,
				Unit: "vCPU",
				OK:   false,
				Note: "Could not query (check AWS CLI auth & servicequotas:GetServiceQuota permission)",
			})
			continue
		}
		var resp struct {
			Quota struct {
				QuotaName string  `json:"QuotaName"`
				Value     float64 `json:"Value"`
				Unit      string  `json:"Unit"`
			} `json:"Quota"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			rep.Warnings = append(rep.Warnings, fmt.Sprintf("parse %s: %v", sp.code, err))
			continue
		}
		name := resp.Quota.QuotaName
		if name == "" {
			name = sp.name
		}
		ok := resp.Quota.Value >= 4
		if sp.code == "L-3819A6DF" && ok {
			spotOK = true
		}
		if sp.code == "L-DB2E81BA" && ok {
			odOK = true
		}
		note := sp.note
		if !ok {
			note = fmt.Sprintf("Current limit is %.0f vCPUs — request >= 4 vCPUs in AWS Service Quotas", resp.Quota.Value)
		}
		rep.Quotas = append(rep.Quotas, QuotaItem{
			Code:  sp.code,
			Name:  name,
			Limit: resp.Quota.Value,
			Unit:  "vCPU",
			OK:    ok,
			Note:  note,
		})
	}

	if useSpot {
		rep.AllOK = spotOK
	} else {
		rep.AllOK = odOK
	}
	return rep
}
