package stream

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// PairSunshine submits a 4-digit Moonlight pairing PIN directly to Sunshine's
// HTTPS API over Tailscale (port 47990) using Basic Auth.
func PairSunshine(ctx context.Context, host, user, pass, pin string) error {
	pin = strings.TrimSpace(pin)
	if len(pin) != 4 {
		return fmt.Errorf("Moonlight PIN must be 4 digits (got %q)", pin)
	}
	if host == "" {
		return fmt.Errorf("target host IP is empty — ensure the VM is running and Tailscale is connected")
	}
	endpoint := fmt.Sprintf("https://%s:47990/api/pin", host)
	body, _ := json.Marshal(map[string]string{"pin": pin})

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.SetBasicAuth(user, pass)
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("connect to Sunshine at %s: %w", endpoint, err)
	}
	defer resp.Body.Close()

	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("Sunshine rejected PIN (%d): %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var parsed struct {
		Status bool `json:"status"`
	}
	if err := json.Unmarshal(raw, &parsed); err == nil && !parsed.Status {
		return fmt.Errorf("Sunshine pairing returned status=false (ensure Moonlight is waiting on the PIN screen)")
	}
	return nil
}
