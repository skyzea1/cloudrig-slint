// Package contract defines the command registry and NDJSON event version
// shared between the Go CLI backend and the Rust Slint Windows frontend.
package contract

import "encoding/json"

// EventsVersion is the NDJSON event stream version on stderr.
const EventsVersion = 6

// Command describes one CLI command supported by cloudrig.
type Command struct {
	Path    []string `json:"path"`
	Summary string   `json:"summary"`
	JSON    bool     `json:"json"`
}

// Registry lists every top-level command exposed by cloudrig.
var Registry = []Command{
	{Path: []string{"gcp"}, Summary: "GCP Compute Engine Spot GPU box: discover, init, start, stop, status, destroy, test, disk, snapshot, watchdog, machines, regions, quota, spend", JSON: true},
	{Path: []string{"aws"}, Summary: "AWS EC2 Spot GPU box: discover, init, start, stop, status, destroy, test, disk, snapshot, watchdog, quota, spend", JSON: true},
	{Path: []string{"preflight"}, Summary: "verify cloud credentials, TAILSCALE_AUTH_KEY, local Tailscale login, and Moonlight readiness (--provider gcp|aws [--json])", JSON: true},
	{Path: []string{"latency"}, Summary: "measure TCP round-trip latency across GCP or AWS regions (--provider gcp|aws [--regions r1,r2] [--json])", JSON: true},
	{Path: []string{"own"}, Summary: "stream to your own home PC / server via Tailscale or LAN (zero cloud cost): status, wake, open, pair", JSON: true},
	{Path: []string{"status"}, Summary: "show status of the active cloud provider (GCP or AWS)", JSON: true},
	{Path: []string{"open"}, Summary: "start the active cloud box if stopped and launch Moonlight (auto-stops on exit when enabled)", JSON: true},
	{Path: []string{"stop"}, Summary: "stop the active cloud box to halt GPU billing", JSON: true},
	{Path: []string{"destroy"}, Summary: "delete the active cloud box (keeps persistent GCP games disk)", JSON: true},
	{Path: []string{"pair"}, Summary: "submit a 4-digit Moonlight pairing PIN or check Sunshine pairing status ([--provider gcp|aws] <PIN> | status)", JSON: true},
	{Path: []string{"moonlight"}, Summary: "open the Moonlight desktop app without starting a stream", JSON: true},
	{Path: []string{"logs"}, Summary: "fetch live bootstrap status and recent /var/log/cloudrig-bootstrap.log over SSH ([--provider gcp|aws] [--json])", JSON: true},
	{Path: []string{"ssh"}, Summary: "open an interactive SSH session to the cloud box over Tailscale", JSON: false},
	{Path: []string{"config"}, Summary: "read or update .env settings: list, get <KEY>, set <KEY> <VALUE>", JSON: true},
	{Path: []string{"deps"}, Summary: "check local Windows tools (Moonlight, Tailscale, gcloud, aws, ssh)", JSON: true},
	{Path: []string{"help"}, Summary: "show available commands", JSON: false},
}

// JSON returns the serialized contract payload for `--contract`.
func JSON() ([]byte, error) {
	payload := struct {
		EventsVersion int       `json:"events_version"`
		Commands      []Command `json:"commands"`
	}{
		EventsVersion: EventsVersion,
		Commands:      Registry,
	}
	return json.MarshalIndent(payload, "", "  ")
}
