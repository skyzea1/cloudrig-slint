package gcp

import (
	"cmp"
	"context"
	"fmt"
	"net/http"
	"strings"
)

// RegionFromZone extracts the GCP region from a zone (e.g. asia-southeast1-b -> asia-southeast1).
func RegionFromZone(zone string) string {
	idx := strings.LastIndex(zone, "-")
	if idx <= 0 {
		return zone
	}
	return zone[:idx]
}

// SchedulePolicyName returns the GCP Instance Schedule resource policy name.
func SchedulePolicyName(instanceName string) string {
	return instanceName + "-daily-stop"
}

// EnsureDailyStopSchedule creates a native Google Compute Engine Instance
// Schedule resource policy that forces a daily VM stop on Google's side even
// if the VM OS hangs or loses network connectivity (zero extra cloud cost).
func (c *Client) EnsureDailyStopSchedule(ctx context.Context, instanceName, cronExpr, timeZone string) (string, error) {
	if strings.TrimSpace(cronExpr) == "" {
		return "", nil
	}
	timeZone = cmp.Or(strings.TrimSpace(timeZone), "UTC")
	region := RegionFromZone(c.Zone)
	policyName := SchedulePolicyName(instanceName)
	policyRef := fmt.Sprintf("projects/%s/regions/%s/resourcePolicies/%s", c.Project, region, policyName)

	getURL := fmt.Sprintf("%s/%s", computeBaseURL, policyRef)
	code, err := c.doJSON(ctx, http.MethodGet, getURL, nil, nil)
	if err != nil {
		return "", err
	}
	if code == http.StatusOK {
		return policyRef, nil
	}

	payload := map[string]any{
		"name":        policyName,
		"description": "CloudRig cloud-side daily auto-stop watchdog",
		"instanceSchedulePolicy": map[string]any{
			"vmStopSchedule": map[string]string{
				"schedule": cronExpr,
			},
			"timeZone": timeZone,
		},
	}
	createURL := fmt.Sprintf("%s/projects/%s/regions/%s/resourcePolicies", computeBaseURL, c.Project, region)
	if _, err := c.doJSON(ctx, http.MethodPost, createURL, payload, nil); err != nil {
		return "", err
	}
	return policyRef, nil
}

// AttachDailyStopSchedule attaches the cloud-side daily stop schedule to an existing VM.
func (c *Client) AttachDailyStopSchedule(ctx context.Context, instanceName, cronExpr, timeZone string) error {
	policyRef, err := c.EnsureDailyStopSchedule(ctx, instanceName, cronExpr, timeZone)
	if err != nil || policyRef == "" {
		return err
	}
	url := fmt.Sprintf("%s/projects/%s/zones/%s/instances/%s/addResourcePolicies", computeBaseURL, c.Project, c.Zone, instanceName)
	payload := map[string]any{
		"resourcePolicies": []string{policyRef},
	}
	var op gceOperation
	if _, err := c.doJSON(ctx, http.MethodPost, url, payload, &op); err != nil {
		return err
	}
	return c.waitOp(ctx, op.Name)
}
