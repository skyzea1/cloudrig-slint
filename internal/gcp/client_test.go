package gcp

import (
	"strings"
	"testing"

	"github.com/skyzea1/cloudrig-slint/internal/config"
)

func TestBuildStartupScriptEscaping(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"TAILSCALE_AUTH_KEY":     "tskey-auth-$(touch /tmp/pwn1)`id`\nwhoami",
			"TAILSCALE_HOSTNAME":     "box$(touch /tmp/pwn2)",
			"GAME_IDLE_MIN":          "15; touch /tmp/pwn3",
			"GAME_MAX_SESSION_HOURS": "-3",
			"SUNSHINE_USER":          "user'name $(id)",
			"SUNSHINE_PASS":          "pass'; touch /tmp/pwn4; # $HOME `uname`",
			"GAME_RES":               "1920x1080$(whoami)\r\n",
		},
	}

	script, err := BuildStartupScript(env)
	if err != nil {
		t.Fatalf("BuildStartupScript returned error: %v", err)
	}

	if strings.Contains(script, "\nwhoami") {
		t.Fatalf("newline injection was not stripped:\n%s", script)
	}

	wantLines := []string{
		`export CLOUDRIG_TS_AUTH_KEY='tskey-auth-$(touch /tmp/pwn1)` + "`id`" + `whoami'`,
		`export CLOUDRIG_TS_HOSTNAME='box$(touch /tmp/pwn2)'`,
		`export CLOUDRIG_IDLE_MIN='15'`,
		`export CLOUDRIG_MAX_SESSION_HOURS='6'`,
		`export CLOUDRIG_SUNSHINE_USER='user'\''name $(id)'`,
		`export CLOUDRIG_SUNSHINE_PASS='pass'\''; touch /tmp/pwn4; # $HOME ` + "`uname`" + `'`,
		`export CLOUDRIG_GAME_RES='1920x1080$(whoami)'`,
	}
	for _, want := range wantLines {
		if !strings.Contains(script, want) {
			t.Fatalf("expected script to contain %s, got header:\n%s", want, script[:min(len(script), 600)])
		}
	}

	// Verify empty values fall back to documented defaults and 0 is preserved.
	emptyEnv := &config.Env{
		Values: map[string]string{
			"GAME_IDLE_MIN":          "",
			"GAME_MAX_SESSION_HOURS": "0",
		},
	}
	emptyScript, err := BuildStartupScript(emptyEnv)
	if err != nil {
		t.Fatalf("BuildStartupScript(emptyEnv) returned error: %v", err)
	}
	if !strings.Contains(emptyScript, "export CLOUDRIG_IDLE_MIN='15'") {
		t.Fatalf("expected empty GAME_IDLE_MIN to default to 15, got:\n%s", emptyScript[:min(len(emptyScript), 400)])
	}
	if !strings.Contains(emptyScript, "export CLOUDRIG_MAX_SESSION_HOURS='0'") {
		t.Fatalf("expected 0 GAME_MAX_SESSION_HOURS to be preserved, got:\n%s", emptyScript[:min(len(emptyScript), 400)])
	}
}

func TestBuildWindowsBootScriptEscaping(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"TAILSCALE_AUTH_KEY": "tskey-auth-'evil'\nwhoami",
			"TAILSCALE_HOSTNAME": "box'01\r\n",
		},
	}
	script := BuildWindowsBootScript(env)
	if strings.Contains(script, "\nwhoami") {
		t.Fatalf("newline injection was not stripped:\n%s", script)
	}
	if !strings.Contains(script, "--authkey='tskey-auth-''evil''whoami'") {
		t.Fatalf("expected single quotes escaped in authkey, got:\n%s", script)
	}
	if !strings.Contains(script, "--hostname='box''01'") {
		t.Fatalf("expected single quotes escaped in hostname, got:\n%s", script)
	}
}

func TestHelpers(t *testing.T) {
	if got := RegionFromZone("asia-southeast1-b"); got != "asia-southeast1" {
		t.Fatalf("RegionFromZone got %q, want asia-southeast1", got)
	}
	if got := shortName("https://compute.googleapis.com/compute/v1/projects/p/zones/z/machineTypes/g2-standard-4"); got != "g2-standard-4" {
		t.Fatalf("shortName got %q, want g2-standard-4", got)
	}
	if got := GamesDiskName("cloudrig-box"); got != "cloudrig-box-games" {
		t.Fatalf("GamesDiskName got %q", got)
	}
	if got := SchedulePolicyName("cloudrig-box"); got != "cloudrig-box-daily-stop" {
		t.Fatalf("SchedulePolicyName got %q", got)
	}
}
