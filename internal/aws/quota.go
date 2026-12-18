package aws

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/diag"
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

const defaultAWSRegion = "ap-southeast-1"

var awsRegionPattern = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]+$`)

func isValidAWSRegion(region string) bool {
	return awsRegionPattern.MatchString(region)
}

func quotaConsoleURL(region string) string {
	r := strings.TrimSpace(region)
	if !isValidAWSRegion(r) {
		r = defaultAWSRegion
	}
	return fmt.Sprintf("https://%s.console.aws.amazon.com/servicequotas/home/services/ec2/quotas/L-3819A6DF", r)
}

// CheckGPUQuotas queries AWS Service Quotas for G and VT Spot (L-3819A6DF)
// and On-Demand (L-DB2E81BA) vCPU limits in the configured AWS region.
func CheckGPUQuotas(ctx context.Context, env *config.Env) *QuotaReport {
	region := strings.TrimSpace(env.Get("AWS_REGION"))
	if !isValidAWSRegion(region) {
		region = defaultAWSRegion
	}
	useSpot := env.Get("AWS_SPOT") != "0"

	rep := &QuotaReport{
		Provider:   "aws",
		Region:     region,
		ConsoleURL: quotaConsoleURL(region),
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

	type quotaResult struct {
		item    *QuotaItem
		warning string
		ok      bool
	}
	results := make([]quotaResult, len(specs))

	var wg sync.WaitGroup
	for i, sp := range specs {
		wg.Add(1)
		go func(idx int, code, defaultName, defaultNote string) {
			defer wg.Done()
			raw, err := runAWS(ctx, region, "service-quotas", "get-service-quota",
				"--service-code", "ec2",
				"--quota-code", code,
			)
			if err != nil {
				d := formatAWSReportError(err)
				note := "Could not query (check AWS CLI auth & servicequotas:GetServiceQuota permission)"
				if d.Hint != "" {
					note = d.Hint
				}
				results[idx] = quotaResult{
					warning: fmt.Sprintf("%s: %s", code, diag.FormatReportLine(d)),
					item: &QuotaItem{
						Code: code,
						Name: defaultName,
						Unit: "vCPU",
						OK:   false,
						Note: note,
					},
				}
				return
			}
			var resp struct {
				Quota struct {
					QuotaName string  `json:"QuotaName"`
					Value     float64 `json:"Value"`
					Unit      string  `json:"Unit"`
				} `json:"Quota"`
			}
			if err := json.Unmarshal(raw, &resp); err != nil {
				results[idx] = quotaResult{
					warning: fmt.Sprintf("parse %s: %v", code, err),
				}
				return
			}
			name := cmp.Or(resp.Quota.QuotaName, defaultName)
			ok := resp.Quota.Value >= 4
			note := defaultNote
			if !ok {
				note = fmt.Sprintf("Current limit is %.0f vCPUs — request >= 4 vCPUs in AWS Service Quotas", resp.Quota.Value)
			}
			results[idx] = quotaResult{
				ok: ok,
				item: &QuotaItem{
					Code:  code,
					Name:  name,
					Limit: resp.Quota.Value,
					Unit:  "vCPU",
					OK:    ok,
					Note:  note,
				},
			}
		}(i, sp.code, sp.name, sp.note)
	}
	wg.Wait()

	spotOK := false
	odOK := false
	for i, r := range results {
		if r.warning != "" {
			rep.Warnings = append(rep.Warnings, r.warning)
		}
		if r.item != nil {
			rep.Quotas = append(rep.Quotas, *r.item)
		}
		if specs[i].code == "L-3819A6DF" && r.ok {
			spotOK = true
		}
		if specs[i].code == "L-DB2E81BA" && r.ok {
			odOK = true
		}
	}

	if useSpot {
		rep.AllOK = spotOK
	} else {
		rep.AllOK = odOK
	}
	return rep
}
