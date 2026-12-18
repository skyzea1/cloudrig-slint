package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestValidateAndSave(t *testing.T) {
	if msg := Validate("GCP_NETWORK_TIER", "STANDARD"); msg != "" {
		t.Fatalf("expected STANDARD valid, got %q", msg)
	}
	if msg := Validate("GCP_NETWORK_TIER", "INVALID"); msg == "" {
		t.Fatalf("expected INVALID rejected")
	}
	if msg := Validate("GAME_IDLE_MIN", "3"); msg == "" {
		t.Fatalf("expected idle < 5 rejected")
	}
	if msg := Validate("GAME_AUTO_STOP_ON_EXIT", "1"); msg != "" {
		t.Fatalf("expected GAME_AUTO_STOP_ON_EXIT=1 valid, got %q", msg)
	}
	if msg := Validate("GAME_AUTO_STOP_ON_EXIT", "2"); msg == "" {
		t.Fatalf("expected GAME_AUTO_STOP_ON_EXIT=2 rejected")
	}
	if msg := Validate("GAME_DISPLAY_MODE", "borderless"); msg != "" {
		t.Fatalf("expected borderless valid, got %q", msg)
	}
	if msg := Validate("GAME_VIDEO_CODEC", "AV1"); msg != "" {
		t.Fatalf("expected AV1 valid, got %q", msg)
	}
	if msg := Validate("GAME_PERF_OVERLAY", "1"); msg != "" {
		t.Fatalf("expected GAME_PERF_OVERLAY=1 valid, got %q", msg)
	}
	if msg := Validate("GCP_PROJECT", "demo\nEVIL=1"); msg == "" {
		t.Fatalf("expected newline injection rejected")
	}

	tmp := filepath.Join(t.TempDir(), ".env")
	env := Load(tmp)
	if err := env.Set("GCP_PROJECT", "demo-proj"); err != nil {
		t.Fatalf("set GCP_PROJECT: %v", err)
	}
	if err := env.Set("OWN_HOST", "home-rig"); err != nil {
		t.Fatalf("set OWN_HOST: %v", err)
	}
	if err := env.Set("GCP_PROJECT", "bad\r\nvalue"); err == nil {
		t.Fatalf("expected Set to reject newline value")
	}
	reloaded := Load(tmp)
	if got := reloaded.Get("GCP_PROJECT"); got != "demo-proj" {
		t.Fatalf("got %q, want demo-proj", got)
	}
	if got := reloaded.Get("OWN_HOST"); got != "home-rig" {
		t.Fatalf("got %q, want home-rig", got)
	}
	if got := reloaded.Get("GAME_AUTO_STOP_ON_EXIT"); got != "1" {
		t.Fatalf("expected default GAME_AUTO_STOP_ON_EXIT=1, got %q", got)
	}
}

func TestSetBatchAndRepeatedSave(t *testing.T) {
	tmp := filepath.Join(t.TempDir(), ".env")
	env := Load(tmp)

	// First batch write (creates .env)
	err := env.SetBatch([][2]string{
		{"GCP_PROJECT", "cloudrig-test-1"},
		{"VM_OS_MODE", "windows"},
		{"GAME_RES", "2560x1440"},
		{"GAME_FPS", "120"},
		{"GAME_BITRATE_KBPS", "30000"},
	})
	if err != nil {
		t.Fatalf("first SetBatch failed: %v", err)
	}

	// Second batch write (overwrites existing .env — exercises Windows rename/chmod path)
	err = env.SetBatch([][2]string{
		{"GCP_PROJECT", "cloudrig-test-2"},
		{"GAME_VIDEO_CODEC", "AV1"},
		{"GITHUB_TOKEN", "github_pat_example123"},
	})
	if err != nil {
		t.Fatalf("second SetBatch overwrite failed: %v", err)
	}

	// Reject batch atomically if any key is invalid
	if err := env.SetBatch([][2]string{
		{"GCP_PROJECT", "should-not-persist"},
		{"GAME_IDLE_MIN", "1"},
	}); err == nil {
		t.Fatalf("expected SetBatch with invalid GAME_IDLE_MIN to fail")
	}

	reloaded := Load(tmp)
	if got := reloaded.Get("GCP_PROJECT"); got != "cloudrig-test-2" {
		t.Fatalf("GCP_PROJECT = %q, want cloudrig-test-2", got)
	}
	if got := reloaded.Get("VM_OS_MODE"); got != "windows" {
		t.Fatalf("VM_OS_MODE = %q, want windows", got)
	}
	if got := reloaded.Get("GAME_VIDEO_CODEC"); got != "AV1" {
		t.Fatalf("GAME_VIDEO_CODEC = %q, want AV1", got)
	}
	if got := reloaded.Get("GITHUB_TOKEN"); got != "github_pat_example123" {
		t.Fatalf("GITHUB_TOKEN = %q, want github_pat_example123", got)
	}
	if got := reloaded.Get("AWS_GAMES_DISK_GB"); got != "100" {
		t.Fatalf("AWS_GAMES_DISK_GB default = %q, want 100", got)
	}
	if msg := Validate("AWS_GAMES_DISK_GB", "0"); msg != "" {
		t.Fatalf("expected AWS_GAMES_DISK_GB=0 valid, got %q", msg)
	}
	if msg := Validate("AWS_GAMES_DISK_GB", "-10"); msg == "" {
		t.Fatalf("expected negative AWS_GAMES_DISK_GB rejected")
	}
}

func TestValidateGameResAndFPS(t *testing.T) {
	validRes := []string{
		"auto",
		"AUTO",
		"640x480",
		"1280x720",
		"1920x1080",
		"1920x1200",
		"2560x1080",
		"2560x1440",
		"3440x1440",
		"3840x2160",
		"7680x4320",
	}
	for _, r := range validRes {
		if msg := Validate("GAME_RES", r); msg != "" {
			t.Errorf("expected GAME_RES=%q valid, got %q", r, msg)
		}
	}

	invalidRes := []string{
		"",
		"1080p",
		"auto ",
		"1920x",
		"x1080",
		"639x480",
		"640x479",
		"7681x4320",
		"7680x4321",
		"0x0",
		"-1920x1080",
		"+1920x1080",
		"01920x1080",
		"1920x1080; id",
		"1920x1080\nEVIL=1",
		"1920 x 1080",
		"3440x1440x60",
	}
	for _, r := range invalidRes {
		if msg := Validate("GAME_RES", r); msg == "" {
			t.Errorf("expected GAME_RES=%q rejected, got empty message", r)
		}
	}

	validFPS := []string{"auto", "AUTO", "24", "30", "60", "90", "120", "144", "165", "240"}
	for _, f := range validFPS {
		if msg := Validate("GAME_FPS", f); msg != "" {
			t.Errorf("expected GAME_FPS=%q valid, got %q", f, msg)
		}
	}

	invalidFPS := []string{"", "0", "23", "241", "1000", "-60", "+60", "060", "60.5", "60; id", "auto; id"}
	for _, f := range invalidFPS {
		if msg := Validate("GAME_FPS", f); msg == "" {
			t.Errorf("expected GAME_FPS=%q rejected, got empty message", f)
		}
	}

	if got := SanitizeResolution("auto", "1920x1080"); got != "1920x1080" {
		t.Errorf("SanitizeResolution(auto) = %q, want 1920x1080", got)
	}
	if got := SanitizeResolution("3440X1440", "1920x1080"); got != "3440x1440" {
		t.Errorf("SanitizeResolution(3440X1440) = %q, want 3440x1440", got)
	}
	if got := SanitizeResolution("1920x1080; rm -rf /", "1920x1080"); got != "1920x1080" {
		t.Errorf("SanitizeResolution(injection) = %q, want 1920x1080", got)
	}
	if got := SanitizeFPS("auto", 60); got != 60 {
		t.Errorf("SanitizeFPS(auto) = %d, want 60", got)
	}
	if got := SanitizeFPS("120", 60); got != 120 {
		t.Errorf("SanitizeFPS(120) = %d, want 120", got)
	}
	if got := SanitizeFPS("300", 60); got != 60 {
		t.Errorf("SanitizeFPS(300) = %d, want 60", got)
	}
}

func TestValidateAndSanitizeBitrateKbps(t *testing.T) {
	validBitrates := []string{"500", "5000", "20000", "100000", "150000"}
	for _, b := range validBitrates {
		if msg := Validate("GAME_BITRATE_KBPS", b); msg != "" {
			t.Errorf("expected GAME_BITRATE_KBPS=%q valid, got %q", b, msg)
		}
	}

	invalidBitrates := []string{
		"",
		"0",
		"-500",
		"499",
		"150001",
		"500000",
		"20000.5",
		"abc",
		"20000; id",
		"20000\nEVIL=1",
	}
	for _, b := range invalidBitrates {
		if msg := Validate("GAME_BITRATE_KBPS", b); msg == "" {
			t.Errorf("expected GAME_BITRATE_KBPS=%q rejected, got empty message", b)
		}
	}

	sanitizeCases := []struct {
		raw      string
		fallback int
		want     int
	}{
		{raw: "500", fallback: DefaultGameBitrateKbps, want: 500},
		{raw: "20000", fallback: 10000, want: 20000},
		{raw: " 150000 ", fallback: DefaultGameBitrateKbps, want: 150000},
		{raw: "499", fallback: DefaultGameBitrateKbps, want: DefaultGameBitrateKbps},
		{raw: "150001", fallback: DefaultGameBitrateKbps, want: DefaultGameBitrateKbps},
		{raw: "0", fallback: DefaultGameBitrateKbps, want: DefaultGameBitrateKbps},
		{raw: "-1000", fallback: DefaultGameBitrateKbps, want: DefaultGameBitrateKbps},
		{raw: "0500", fallback: DefaultGameBitrateKbps, want: DefaultGameBitrateKbps},
		{raw: "", fallback: DefaultGameBitrateKbps, want: DefaultGameBitrateKbps},
		{raw: "   ", fallback: DefaultGameBitrateKbps, want: DefaultGameBitrateKbps},
		{raw: "abc", fallback: DefaultGameBitrateKbps, want: DefaultGameBitrateKbps},
		{raw: "20000; id", fallback: DefaultGameBitrateKbps, want: DefaultGameBitrateKbps},
		{raw: "99999999999999999999999", fallback: DefaultGameBitrateKbps, want: DefaultGameBitrateKbps},
	}
	for _, tc := range sanitizeCases {
		if got := SanitizeBitrateKbps(tc.raw, tc.fallback); got != tc.want {
			t.Errorf("SanitizeBitrateKbps(%q, %d) = %d, want %d", tc.raw, tc.fallback, got, tc.want)
		}
	}
}

func TestValidateCronAndTimezone(t *testing.T) {
	validSharedCrons := []string{
		"",
		"   ",
		"0 4 * * *",
		"30 23 * * 0-5",
		"0 0 1 1 *",
		"5/10 12 * 1-12/2 1,3,5",
	}
	for _, c := range validSharedCrons {
		if msg := Validate("GCP_DAILY_STOP_CRON", c); msg != "" {
			t.Errorf("expected GCP_DAILY_STOP_CRON=%q valid, got %q", c, msg)
		}
		if msg := Validate("AWS_DAILY_STOP_CRON", c); msg != "" {
			t.Errorf("expected AWS_DAILY_STOP_CRON=%q valid, got %q", c, msg)
		}
	}

	// ValidateCron and ValidateAWSCron remain strict on empty/whitespace-only expressions.
	for _, empty := range []string{"", "   "} {
		if msg := ValidateCron(empty); msg == "" {
			t.Errorf("expected ValidateCron(%q) rejected", empty)
		}
		if msg := ValidateAWSCron(empty); msg == "" {
			t.Errorf("expected ValidateAWSCron(%q) rejected", empty)
		}
	}

	// Standard 5-field cron with both day-of-month and day-of-week set is valid
	// for GCP Cloud Scheduler, but must be rejected for AWS EventBridge Scheduler.
	gcpOnlyCrons := []string{
		"*/15 2-4 1,15 * 7",
		"0 4 15 * 1",
	}
	for _, c := range gcpOnlyCrons {
		if msg := Validate("GCP_DAILY_STOP_CRON", c); msg != "" {
			t.Errorf("expected GCP_DAILY_STOP_CRON=%q valid, got %q", c, msg)
		}
		msg := Validate("AWS_DAILY_STOP_CRON", c)
		if msg == "" {
			t.Errorf("expected AWS_DAILY_STOP_CRON=%q rejected when both day-of-month and day-of-week are set", c)
		} else if !strings.Contains(msg, "*") {
			t.Errorf("expected AWS_DAILY_STOP_CRON=%q error to explain '*' requirement, got %q", c, msg)
		}
	}

	invalidCrons := []string{
		"0 4 * *",
		"0 4 * * * *",
		"60 4 * * *",
		"0 24 * * *",
		"0 4 0 * *",
		"0 4 32 * *",
		"0 4 * 0 *",
		"0 4 * 13 *",
		"0 4 * * 8",
		"*/0 4 * * *",
		"0 10-5 * * *",
		"0 4, * * *",
		"0 4 * * MON",
		"@daily",
	}
	for _, c := range invalidCrons {
		if msg := Validate("GCP_DAILY_STOP_CRON", c); msg == "" {
			t.Errorf("expected GCP_DAILY_STOP_CRON=%q rejected", c)
		}
		if msg := Validate("AWS_DAILY_STOP_CRON", c); msg == "" {
			t.Errorf("expected AWS_DAILY_STOP_CRON=%q rejected", c)
		}
	}

	validTZs := []string{
		"",
		"   ",
		"UTC",
		"Asia/Kuala_Lumpur",
		"America/New_York",
		"Europe/London",
		"Etc/UTC",
	}
	for _, tz := range validTZs {
		if msg := Validate("GCP_TIMEZONE", tz); msg != "" {
			t.Errorf("expected GCP_TIMEZONE=%q valid, got %q", tz, msg)
		}
		if msg := Validate("AWS_TIMEZONE", tz); msg != "" {
			t.Errorf("expected AWS_TIMEZONE=%q valid, got %q", tz, msg)
		}
	}

	// ValidateTimezone remains strict on empty/whitespace-only strings.
	for _, empty := range []string{"", "   "} {
		if msg := ValidateTimezone(empty); msg == "" {
			t.Errorf("expected ValidateTimezone(%q) rejected", empty)
		}
	}

	invalidTZs := []string{
		"Local",
		"local",
		"Mars/Olympus_Mons",
		"Not/A_Zone",
		"GMT+8",
	}
	for _, tz := range invalidTZs {
		if msg := Validate("GCP_TIMEZONE", tz); msg == "" {
			t.Errorf("expected GCP_TIMEZONE=%q rejected", tz)
		}
		if msg := Validate("AWS_TIMEZONE", tz); msg == "" {
			t.Errorf("expected AWS_TIMEZONE=%q rejected", tz)
		}
	}
}

func TestValidationGoldenFixtures(t *testing.T) {
	type goldenCase struct {
		Name  string `json:"name"`
		Key   string `json:"key"`
		Value string `json:"value"`
		Valid bool   `json:"valid"`
	}
	type goldenFile struct {
		Cases []goldenCase `json:"cases"`
	}

	raw, err := os.ReadFile(filepath.Join("..", "..", "testdata", "fixtures", "validation_golden.json"))
	if err != nil {
		t.Fatalf("read golden fixture: %v", err)
	}
	var fixture goldenFile
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatalf("parse golden fixture: %v", err)
	}
	if len(fixture.Cases) == 0 {
		t.Fatalf("golden fixture must contain test cases")
	}

	seenKeys := make(map[string]bool)
	for _, tc := range fixture.Cases {
		seenKeys[tc.Key] = true
		var msg string
		switch tc.Key {
		case "GCP_DAILY_STOP_CRON":
			msg = ValidateCron(tc.Value)
		case "AWS_DAILY_STOP_CRON":
			msg = ValidateAWSCron(tc.Value)
		case "GCP_TIMEZONE", "AWS_TIMEZONE":
			msg = ValidateTimezone(tc.Value)
		default:
			msg = Validate(tc.Key, tc.Value)
		}
		gotValid := msg == ""
		if gotValid != tc.Valid {
			t.Errorf("case %q (%s=%q): got valid=%v (msg=%q), want valid=%v", tc.Name, tc.Key, tc.Value, gotValid, msg, tc.Valid)
		}
		if strings.TrimSpace(tc.Value) != "" {
			if validateValid := Validate(tc.Key, tc.Value) == ""; validateValid != tc.Valid {
				t.Errorf("Validate(%q, %q) for case %q: got valid=%v, want valid=%v", tc.Key, tc.Value, tc.Name, validateValid, tc.Valid)
			}
		}
	}

	for _, requiredKey := range []string{
		"GCP_DAILY_STOP_CRON",
		"AWS_DAILY_STOP_CRON",
		"GCP_TIMEZONE",
		"AWS_TIMEZONE",
		"GAME_IDLE_MIN",
		"GAME_MAX_SESSION_HOURS",
	} {
		if !seenKeys[requiredKey] {
			t.Errorf("golden fixture missing required key %q", requiredKey)
		}
	}
}

func TestEmptyEnvHasNoDefaultSunshinePass(t *testing.T) {
	emptyEnv := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(emptyEnv, []byte(""), 0o600); err != nil {
		t.Fatalf("write empty .env: %v", err)
	}
	env := Load(emptyEnv)
	if got := env.Get("SUNSHINE_PASS"); got != "" {
		t.Fatalf("expected empty SUNSHINE_PASS, got %q", got)
	}
	if got := env.Get("WIN_PASSWORD"); got != "" {
		t.Fatalf("expected empty WIN_PASSWORD, got %q", got)
	}
}

func TestGeneratePasswordAndEnsureCredentials(t *testing.T) {
	p1, err := GeneratePassword(24)
	if err != nil {
		t.Fatalf("GeneratePassword: %v", err)
	}
	p2, err := GeneratePassword(24)
	if err != nil {
		t.Fatalf("GeneratePassword: %v", err)
	}
	if len(p1) != 24 || p1 == p2 {
		t.Fatalf("expected unique 24-char passwords, got %q and %q", p1, p2)
	}
	if strings.ContainsAny(p1, "'\"`$\r\n\\ ") {
		t.Fatalf("generated password contains unsafe shell/PowerShell characters: %q", p1)
	}

	envPath := filepath.Join(t.TempDir(), ".env")
	env := Load(envPath)
	if err := env.EnsureProvisioningCredentials(true); err != nil {
		t.Fatalf("EnsureProvisioningCredentials(true): %v", err)
	}
	sunPass := env.Get("SUNSHINE_PASS")
	winPass := env.Get("WIN_PASSWORD")
	if len(sunPass) < 16 || len(winPass) < 16 || sunPass == winPass {
		t.Fatalf("expected distinct strong passwords, got sun=%q win=%q", sunPass, winPass)
	}

	assertOwnerOnlyPermissions(t, envPath)

	// Reloading preserves generated credentials without regenerating.
	reloaded := Load(envPath)
	if err := reloaded.EnsureProvisioningCredentials(true); err != nil {
		t.Fatalf("EnsureProvisioningCredentials on reloaded env: %v", err)
	}
	if reloaded.Get("SUNSHINE_PASS") != sunPass || reloaded.Get("WIN_PASSWORD") != winPass {
		t.Fatalf("expected existing strong passwords to be preserved")
	}

	// Legacy defaults must be rejected.
	for _, bad := range []string{"cloudrig-pass", "CloudRig2026!", "CLOUDRIG-PASS"} {
		badEnv := &Env{Values: map[string]string{"SUNSHINE_PASS": bad}}
		if err := badEnv.EnsureProvisioningCredentials(false); err == nil {
			t.Fatalf("expected legacy SUNSHINE_PASS %q to be rejected", bad)
		}
		badWin := &Env{Values: map[string]string{"SUNSHINE_PASS": sunPass, "WIN_PASSWORD": bad}}
		if err := badWin.EnsureProvisioningCredentials(true); err == nil {
			t.Fatalf("expected legacy WIN_PASSWORD %q to be rejected", bad)
		}
	}
}

func TestIsSecretKey(t *testing.T) {
	for _, k := range []string{"WIN_PASSWORD", "GITHUB_TOKEN", "TAILSCALE_AUTH_KEY", "SUNSHINE_PASS", "github_token", " sunshine_pass "} {
		if !IsSecretKey(k) {
			t.Fatalf("expected IsSecretKey(%q) = true", k)
		}
	}
	for _, k := range []string{"GCP_PROJECT", "SUNSHINE_USER", "TAILSCALE_HOSTNAME", "UNKNOWN_KEY", ""} {
		if IsSecretKey(k) {
			t.Fatalf("expected IsSecretKey(%q) = false", k)
		}
	}
}

func TestValidateIdentifiersHostnamesAndControlChars(t *testing.T) {
	validCases := [][2]string{
		{"AWS_REGION", "ap-southeast-1"},
		{"AWS_REGION", "us-gov-west-1"},
		{"AWS_INSTANCE_TYPE", "g4dn.xlarge"},
		{"AWS_INSTANCE_TYPE", "g6e.2xlarge"},
		{"AWS_CUSTOM_AMI", "ami-0123456789abcdef0"},
		{"AWS_CUSTOM_AMI", "ami-1234abcd"},
		{"AWS_CUSTOM_AMI", ""},
		{"AWS_DISK_TYPE", "gp3"},
		{"AWS_DISK_TYPE", "gp2"},
		{"AWS_DISK_TYPE", "io2"},
		{"AWS_INSTANCE_NAME", "cloudrig-box"},
		{"AWS_INSTANCE_NAME", "My Gaming PC"},
		{"AWS_KEY_NAME", "my-key_pair.pem"},
		{"OWN_HOST", "home-rig"},
		{"OWN_HOST", "cloudrig-box.tailnet.ts.net"},
		{"OWN_HOST", "192.168.1.42"},
		{"OWN_HOST", "100.64.0.5"},
		{"OWN_HOST", "::1"},
		{"OWN_HOST", "[::1]"},
		{"OWN_HOST", "fd7a:115c:a1e0::1"},
		{"TAILSCALE_HOSTNAME", "cloudrig-box"},
	}
	for _, tc := range validCases {
		if msg := Validate(tc[0], tc[1]); msg != "" {
			t.Errorf("Validate(%q, %q) = %q, want empty", tc[0], tc[1], msg)
		}
	}

	invalidCases := [][2]string{
		{"AWS_DISK_TYPE", `gp3","SnapshotId":"snap-test`},
		{"AWS_REGION", "--endpoint-url"},
		{"AWS_REGION", "US-EAST-1"},
		{"AWS_INSTANCE_TYPE", "--dry-run"},
		{"AWS_INSTANCE_TYPE", "g4dn"},
		{"AWS_CUSTOM_AMI", "--image-id"},
		{"AWS_CUSTOM_AMI", "ami-not-hex!"},
		{"AWS_KEY_NAME", "--key"},
		{"AWS_INSTANCE_NAME", "--dry-run"},
		{"AWS_INSTANCE_NAME", "bad\x00name"},
		{"OWN_HOST", "--help"},
		{"OWN_HOST", "-4"},
		{"OWN_HOST", "host with spaces"},
		{"OWN_HOST", "host;id"},
		{"TAILSCALE_HOSTNAME", "--help"},
		{"GCP_PROJECT", "--project"},
		{"AWS_DISK_GB", "not-a-number"},
		{"AWS_DISK_GB", "10"},
		{"SUNSHINE_PASS", "super-secret\x07bell"},
	}
	for _, tc := range invalidCases {
		if msg := Validate(tc[0], tc[1]); msg == "" {
			t.Errorf("Validate(%q, %q) = empty, want error", tc[0], tc[1])
		}
	}
}

func TestValidateGCPIdentifiers(t *testing.T) {
	// Acceptance criteria check
	if msg := Validate("GCP_INSTANCE_NAME", "../../zones/us-central1-a/instances/target-vm"); msg == "" {
		t.Fatalf("expected traversal in GCP_INSTANCE_NAME to be rejected")
	}

	keys := []string{"GCP_PROJECT", "GCP_REGION", "GCP_ZONE", "GCP_INSTANCE_NAME"}
	badVals := []string{
		"../../zones/us-central1-a/instances/target-vm",
		"foo/bar",
		`foo\bar`,
		"a..b",
		"foo?bar=1",
		"foo#frag",
	}
	for _, k := range keys {
		for _, v := range badVals {
			if msg := Validate(k, v); msg == "" {
				t.Errorf("Validate(%q, %q) = empty, want validation error", k, v)
			}
		}
		// Empty values allowed
		if msg := Validate(k, ""); msg != "" {
			t.Errorf("Validate(%q, \"\") = %q, want empty", k, msg)
		}
	}

	// Valid values including "any" for GCP_ZONE and legacy domain project ID
	validCases := [][2]string{
		{"GCP_PROJECT", "demo-proj"},
		{"GCP_PROJECT", "example.com:demo-proj"},
		{"GCP_REGION", "us-central1"},
		{"GCP_ZONE", "us-central1-a"},
		{"GCP_ZONE", "any"},
		{"GCP_ZONE", "Any"},
		{"GCP_INSTANCE_NAME", "cloudrig-box"},
	}
	for _, kv := range validCases {
		if msg := Validate(kv[0], kv[1]); msg != "" {
			t.Errorf("Validate(%q, %q) = %q, want empty", kv[0], kv[1], msg)
		}
	}
}

func TestLoadEnforcesValidationFromFileAndEnv(t *testing.T) {
	tmp := filepath.Join(t.TempDir(), ".env")
	content := "AWS_DISK_TYPE=gp3\",\"SnapshotId\":\"snap-test\n" +
		"AWS_DISK_GB=10\n" +
		"OWN_HOST=--help\n" +
		"SUNSHINE_PASS=top-secret-val\x07\n"
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		t.Fatalf("write .env: %v", err)
	}

	env, err := LoadValidated(tmp)
	if err == nil {
		t.Fatalf("expected LoadValidated to fail on invalid .env")
	}
	for _, key := range []string{"AWS_DISK_TYPE", "AWS_DISK_GB", "OWN_HOST", "SUNSHINE_PASS"} {
		if _, ok := env.LoadErrors[key]; !ok {
			t.Errorf("expected LoadErrors to include %s, got %v", key, env.LoadErrors)
		}
	}
	if strings.Contains(err.Error(), "top-secret-val") {
		t.Fatalf("validation error leaked secret value: %v", err)
	}

	// Environment variable override with invalid choice/number must also be rejected.
	cleanEnv := filepath.Join(t.TempDir(), ".env")
	t.Setenv("AWS_DISK_TYPE", "invalid-disk")
	t.Setenv("GAME_FPS", "abc")
	env2, err2 := LoadValidated(cleanEnv)
	if err2 == nil {
		t.Fatalf("expected LoadValidated to fail on invalid env overrides")
	}
	if _, ok := env2.LoadErrors["AWS_DISK_TYPE"]; !ok {
		t.Errorf("expected LoadErrors to include AWS_DISK_TYPE")
	}
	if _, ok := env2.LoadErrors["GAME_FPS"]; !ok {
		t.Errorf("expected LoadErrors to include GAME_FPS")
	}
}

func TestSavePermissionsAndPredictableTmpNotFollowed(t *testing.T) {
	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")

	// Pre-create a loose .env file to ensure Save tightens it to owner-only permissions.
	if err := os.WriteFile(envPath, []byte("SUNSHINE_PASS=old\n"), 0o644); err != nil {
		t.Fatalf("seed loose .env: %v", err)
	}
	makeLoosePermissions(t, envPath)

	// Pre-create a predictable .env.tmp target pointing to (or containing) a decoy file.
	decoyPath := filepath.Join(dir, "decoy.txt")
	if err := os.WriteFile(decoyPath, []byte("untouched"), 0o644); err != nil {
		t.Fatalf("write decoy: %v", err)
	}
	checkPath := createPredictableTmpTarget(t, envPath, decoyPath)

	env := Load(envPath)
	if err := env.Set("SUNSHINE_PASS", "MARKER_SECRET"); err != nil {
		t.Fatalf("env.Set failed: %v", err)
	}

	assertOwnerOnlyPermissions(t, envPath)

	decoyData, err := os.ReadFile(checkPath)
	if err != nil {
		t.Fatalf("read decoy: %v", err)
	}
	if string(decoyData) != "untouched" {
		t.Fatalf("expected decoy file untouched, got %q", string(decoyData))
	}

	// Verify restrictFilePath tightens a loose file (direct-write fallback path).
	loosePath := filepath.Join(dir, "fallback.env")
	if err := os.WriteFile(loosePath, []byte("SECRET=1\n"), 0o644); err != nil {
		t.Fatalf("write fallback.env: %v", err)
	}
	makeLoosePermissions(t, loosePath)
	if err := restrictFilePath(loosePath); err != nil {
		t.Fatalf("restrictFilePath failed: %v", err)
	}
	assertOwnerOnlyPermissions(t, loosePath)
}

func TestDefaultEnvPath(t *testing.T) {
	origExe := executablePathFunc
	t.Cleanup(func() {
		executablePathFunc = origExe
	})

	t.Run("CLOUDRIG_ENV takes precedence", func(t *testing.T) {
		custom := filepath.Join(t.TempDir(), "custom config", ".env")
		t.Setenv("CLOUDRIG_ENV", custom)
		if got := DefaultEnvPath(); got != custom {
			t.Fatalf("DefaultEnvPath() = %q, want %q", got, custom)
		}
	})

	cfgDir, err := os.UserConfigDir()
	if err != nil {
		t.Fatalf("UserConfigDir: %v", err)
	}
	wantDefault := filepath.Join(cfgDir, "CloudRig", ".env")

	t.Run("cwd .env is ignored in favor of per-user config dir", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("GCP_PROJECT=demo\n"), 0o600); err != nil {
			t.Fatalf("write cwd .env: %v", err)
		}
		t.Chdir(dir)
		t.Setenv("CLOUDRIG_ENV", "")
		executablePathFunc = func() (string, error) {
			return filepath.Join(t.TempDir(), "cloudrig.exe"), nil
		}
		if got := DefaultEnvPath(); got != wantDefault {
			t.Fatalf("DefaultEnvPath() = %q, want %q", got, wantDefault)
		}
	})

	t.Run("executable directory .env used when present", func(t *testing.T) {
		emptyWD := t.TempDir()
		exeDir := filepath.Join(t.TempDir(), "CloudRig Install")
		if err := os.MkdirAll(exeDir, 0o755); err != nil {
			t.Fatalf("mkdir exeDir: %v", err)
		}
		exeEnv := filepath.Join(exeDir, ".env")
		if err := os.WriteFile(exeEnv, []byte("GCP_PROJECT=portable\n"), 0o600); err != nil {
			t.Fatalf("write exe .env: %v", err)
		}
		t.Chdir(emptyWD)
		t.Setenv("CLOUDRIG_ENV", "")
		executablePathFunc = func() (string, error) {
			return filepath.Join(exeDir, "cloudrig.exe"), nil
		}
		if got := DefaultEnvPath(); got != exeEnv {
			t.Fatalf("DefaultEnvPath() = %q, want %q", got, exeEnv)
		}
	})

	t.Run("ignores .env inside CloudRig/bin cache directory", func(t *testing.T) {
		emptyWD := t.TempDir()
		cacheDir := filepath.Join(t.TempDir(), "AppData", "Local", "CloudRig", "bin")
		if err := os.MkdirAll(cacheDir, 0o755); err != nil {
			t.Fatalf("mkdir cacheDir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(cacheDir, ".env"), []byte("GCP_PROJECT=cached\n"), 0o600); err != nil {
			t.Fatalf("write cache .env: %v", err)
		}
		t.Chdir(emptyWD)
		t.Setenv("CLOUDRIG_ENV", "")
		executablePathFunc = func() (string, error) {
			return filepath.Join(cacheDir, "cloudrig-v0.9.7.exe"), nil
		}
		if got := DefaultEnvPath(); got != wantDefault {
			t.Fatalf("DefaultEnvPath() = %q, want %q (must ignore CloudRig/bin cache)", got, wantDefault)
		}
	})

	t.Run("falls back to per-user config dir when no file exists anywhere", func(t *testing.T) {
		emptyWD := t.TempDir()
		t.Chdir(emptyWD)
		t.Setenv("CLOUDRIG_ENV", "")
		executablePathFunc = func() (string, error) {
			return filepath.Join(t.TempDir(), "cloudrig.exe"), nil
		}
		if got := DefaultEnvPath(); got != wantDefault {
			t.Fatalf("DefaultEnvPath() = %q, want %q", got, wantDefault)
		}
	})
}

func TestLoadAndSavePathsWithSpacesAndNonASCII(t *testing.T) {
	nestedDir := filepath.Join(t.TempDir(), "CloudRig User Config", "日本語 профиль café")
	if err := os.MkdirAll(nestedDir, 0o755); err != nil {
		t.Fatalf("mkdir nested non-ASCII path: %v", err)
	}
	envPath := filepath.Join(nestedDir, ".env")

	env := Load(envPath)
	if err := env.SetBatch([][2]string{
		{"GCP_PROJECT", "demo-unicode-proj"},
		{"OWN_HOST", "home-rig.tailnet.ts.net"},
		{"GAME_RES", "2560x1440"},
		{"GAME_FPS", "120"},
		{"SUNSHINE_PASS", "StrongPass_2026_NoQuotes"},
	}); err != nil {
		t.Fatalf("SetBatch on space/non-ASCII path failed: %v", err)
	}

	// Overwrite existing file to exercise atomic rename + permission restriction on Unicode paths.
	if err := env.Set("GITHUB_TOKEN", "github_pat_unicode_test_123"); err != nil {
		t.Fatalf("Set overwrite on space/non-ASCII path failed: %v", err)
	}

	reloaded, err := LoadValidated(envPath)
	if err != nil {
		t.Fatalf("LoadValidated on space/non-ASCII path failed: %v", err)
	}
	if got := reloaded.Get("GCP_PROJECT"); got != "demo-unicode-proj" {
		t.Fatalf("GCP_PROJECT = %q, want demo-unicode-proj", got)
	}
	if got := reloaded.Get("GAME_RES"); got != "2560x1440" {
		t.Fatalf("GAME_RES = %q, want 2560x1440", got)
	}
	if got := reloaded.Get("SUNSHINE_PASS"); got != "StrongPass_2026_NoQuotes" {
		t.Fatalf("SUNSHINE_PASS = %q, want StrongPass_2026_NoQuotes", got)
	}
	if got := reloaded.Get("GITHUB_TOKEN"); got != "github_pat_unicode_test_123" {
		t.Fatalf("GITHUB_TOKEN = %q, want github_pat_unicode_test_123", got)
	}
}

func TestDeriveTailscaleHostname(t *testing.T) {
	reRFC1123Lower := regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

	t.Run("single VM default matches prefix without stuttering", func(t *testing.T) {
		got := DeriveTailscaleHostname("cloudrig-box", "cloudrig-box")
		if got != "cloudrig-box" {
			t.Fatalf("got %q, want %q", got, "cloudrig-box")
		}
	})

	t.Run("distinct VMs produce distinct hostnames", func(t *testing.T) {
		h1 := DeriveTailscaleHostname("cloudrig-box", "rig-a")
		h2 := DeriveTailscaleHostname("cloudrig-box", "rig-b")
		if h1 != "cloudrig-box-rig-a" || h2 != "cloudrig-box-rig-b" {
			t.Fatalf("got (%q, %q), want (cloudrig-box-rig-a, cloudrig-box-rig-b)", h1, h2)
		}
		if h1 == h2 {
			t.Fatalf("expected distinct hostnames for distinct VMs")
		}
	})

	t.Run("sanitizes uppercase underscores spaces punctuation and empty prefix", func(t *testing.T) {
		cases := []struct {
			prefix string
			vm     string
			want   string
		}{
			{"CloudRig_Box", "My Gaming VM #2!", "cloudrig-box-my-gaming-vm-2"},
			{"", "gpu-l4", "cloudrig-box-gpu-l4"},
			{"---", "gpu-t4", "cloudrig-box-gpu-t4"},
			{"rig.local", "win_11", "rig-local-win-11"},
			{"cloudrig-box", "", "cloudrig-box"},
		}
		for _, tc := range cases {
			got := DeriveTailscaleHostname(tc.prefix, tc.vm)
			if got != tc.want {
				t.Errorf("DeriveTailscaleHostname(%q, %q) = %q, want %q", tc.prefix, tc.vm, got, tc.want)
			}
			if !reRFC1123Lower.MatchString(got) {
				t.Errorf("derived hostname %q violates RFC 1123 lowercase label rules", got)
			}
		}
	})

	t.Run("truncates over 63 chars with deterministic hash suffix", func(t *testing.T) {
		longPrefix := "cloudrig-super-long-prefix-name-for-tailnet"
		vm1 := "gaming-vm-with-a-very-long-instance-name-alpha"
		vm2 := "gaming-vm-with-a-very-long-instance-name-beta"

		h1a := DeriveTailscaleHostname(longPrefix, vm1)
		h1b := DeriveTailscaleHostname(longPrefix, vm1)
		h2 := DeriveTailscaleHostname(longPrefix, vm2)

		if h1a != h1b {
			t.Fatalf("expected deterministic output, got %q vs %q", h1a, h1b)
		}
		if h1a == h2 {
			t.Fatalf("expected distinct truncated hostnames for distinct long VM names, both got %q", h1a)
		}
		for _, h := range []string{h1a, h2} {
			if len(h) > 63 || len(h) == 0 {
				t.Errorf("hostname %q length %d out of range [1,63]", h, len(h))
			}
			if !reRFC1123Lower.MatchString(h) {
				t.Errorf("truncated hostname %q violates RFC 1123 lowercase label rules", h)
			}
		}
	})

	t.Run("non-alphanumeric VM names still produce valid distinct hostnames", func(t *testing.T) {
		h1 := DeriveTailscaleHostname("cloudrig-box", "!!!")
		h2 := DeriveTailscaleHostname("cloudrig-box", "???")
		if h1 == h2 {
			t.Fatalf("expected distinct hashed hostnames, both got %q", h1)
		}
		for _, h := range []string{h1, h2} {
			if !reRFC1123Lower.MatchString(h) {
				t.Errorf("hashed hostname %q violates RFC 1123 lowercase label rules", h)
			}
		}
	})
}

func TestResolveEnvPathPrecedenceAndPortableMode(t *testing.T) {
	base := t.TempDir()
	cfgDir := filepath.Join(base, "AppData Roaming", "José Müller テスト")
	exeDir := filepath.Join(base, "Portable Folder", "CloudRig アプリ")
	if err := os.MkdirAll(exeDir, 0o700); err != nil {
		t.Fatalf("mkdir exeDir: %v", err)
	}
	exePath := filepath.Join(exeDir, "cloudrig.exe")

	// 1. Default falls back to per-user OS config directory (never relative ".env"),
	// even if a stray .env exists in CWD.
	cwdDir := filepath.Join(base, "some working dir")
	if err := os.MkdirAll(cwdDir, 0o700); err != nil {
		t.Fatalf("mkdir cwdDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(cwdDir, ".env"), []byte("GCP_PROJECT=stray\n"), 0o600); err != nil {
		t.Fatalf("write stray .env: %v", err)
	}
	origCwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(cwdDir); err != nil {
		t.Fatalf("chdir: %v", err)
	}
	defer func() { _ = os.Chdir(origCwd) }()

	wantDefault := filepath.Join(cfgDir, "CloudRig", ".env")
	if got := resolveEnvPath("   ", exePath, cfgDir); got != wantDefault {
		t.Fatalf("default resolveEnvPath = %q, want %q", got, wantDefault)
	}
	if !filepath.IsAbs(wantDefault) {
		t.Fatalf("expected absolute default path, got %q", wantDefault)
	}

	// 2. Portable mode via .portable marker next to executable.
	portableMarker := filepath.Join(exeDir, ".portable")
	if err := os.WriteFile(portableMarker, []byte(""), 0o600); err != nil {
		t.Fatalf("write .portable: %v", err)
	}
	wantPortable := filepath.Join(exeDir, ".env")
	if got := resolveEnvPath("", exePath, cfgDir); got != wantPortable {
		t.Fatalf("portable (.portable) resolveEnvPath = %q, want %q", got, wantPortable)
	}

	// 3. CLOUDRIG_ENV override takes highest precedence over portable mode and trims whitespace.
	overridePath := filepath.Join(base, "Custom Override", "Ümlaut 空間", "custom.env")
	if got := resolveEnvPath("  "+overridePath+"  ", exePath, cfgDir); got != overridePath {
		t.Fatalf("CLOUDRIG_ENV override = %q, want %q", got, overridePath)
	}

	// 4. Portable mode via .env next to executable (without .portable marker).
	if err := os.Remove(portableMarker); err != nil {
		t.Fatalf("remove .portable: %v", err)
	}
	if err := os.WriteFile(wantPortable, []byte("GCP_PROJECT=portable\n"), 0o600); err != nil {
		t.Fatalf("write portable .env: %v", err)
	}
	if got := resolveEnvPath("", exePath, cfgDir); got != wantPortable {
		t.Fatalf("portable (.env) resolveEnvPath = %q, want %q", got, wantPortable)
	}

	// 5. Extracted backend cache inside CloudRig/bin is excluded from portable detection.
	extractedDir := filepath.Join(base, "LocalAppData", "CloudRig", "bin")
	if err := os.MkdirAll(extractedDir, 0o700); err != nil {
		t.Fatalf("mkdir extractedDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(extractedDir, ".portable"), []byte(""), 0o600); err != nil {
		t.Fatalf("write extracted .portable: %v", err)
	}
	if err := os.WriteFile(filepath.Join(extractedDir, ".env"), []byte("GCP_PROJECT=bad\n"), 0o600); err != nil {
		t.Fatalf("write extracted .env: %v", err)
	}
	extractedExe := filepath.Join(extractedDir, "cloudrig-v1.0.0.exe")
	if got := resolveEnvPath("", extractedExe, cfgDir); got != wantDefault {
		t.Fatalf("extracted cloudrig/bin resolveEnvPath = %q, want %q", got, wantDefault)
	}
}

func TestDefaultEnvPathUsesCloudrigEnvOverride(t *testing.T) {
	target := filepath.Join(t.TempDir(), "folder with spaces", "日本語", ".env")
	t.Setenv("CLOUDRIG_ENV", "  "+target+"  ")
	if got := DefaultEnvPath(); got != target {
		t.Fatalf("DefaultEnvPath() = %q, want %q", got, target)
	}
}

func TestEnvSaveCreatesMissingParentDirectoriesWithSpacesAndUnicode(t *testing.T) {
	target := filepath.Join(t.TempDir(), "User Config", "José テスト", "CloudRig", ".env")
	env := Load(target)
	if err := env.Set("GCP_PROJECT", "first-run-proj"); err != nil {
		t.Fatalf("first-run env.Set failed: %v", err)
	}
	reloaded := Load(target)
	if got := reloaded.Get("GCP_PROJECT"); got != "first-run-proj" {
		t.Fatalf("reloaded GCP_PROJECT = %q, want first-run-proj", got)
	}
	assertOwnerOnlyPermissions(t, target)
}

func TestValidateSafetySettings(t *testing.T) {
	var nilEnv *Env
	if err := nilEnv.ValidateSafetySettings(); err == nil {
		t.Fatal("expected error for nil Env")
	}

	tests := []struct {
		name    string
		values  map[string]string
		wantErr string
	}{
		{
			name:   "empty map passes",
			values: map[string]string{},
		},
		{
			name: "blank and whitespace values skipped",
			values: map[string]string{
				"GAME_IDLE_MIN":          "   ",
				"GAME_MAX_SESSION_HOURS": "\t\n",
			},
		},
		{
			name: "valid values pass",
			values: map[string]string{
				"GAME_IDLE_MIN":          "25",
				"GAME_MAX_SESSION_HOURS": "6",
			},
		},
		{
			name: "invalid GAME_IDLE_MIN returns expected format",
			values: map[string]string{
				"GAME_IDLE_MIN":          "abc",
				"GAME_MAX_SESSION_HOURS": "6",
			},
			wantErr: "invalid safety setting GAME_IDLE_MIN: ",
		},
		{
			name: "invalid GAME_MAX_SESSION_HOURS returns expected format",
			values: map[string]string{
				"GAME_IDLE_MIN":          "25",
				"GAME_MAX_SESSION_HOURS": "-1",
			},
			wantErr: "invalid safety setting GAME_MAX_SESSION_HOURS: ",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := &Env{Values: tc.values}
			err := env.ValidateSafetySettings()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("ValidateSafetySettings() unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("ValidateSafetySettings() = nil, want error prefix %q", tc.wantErr)
			}
			if !strings.HasPrefix(err.Error(), tc.wantErr) {
				t.Fatalf("ValidateSafetySettings() error = %q, want prefix %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestValidateOwnMAC(t *testing.T) {
	valid := []string{
		"",
		"AA:BB:CC:DD:EE:FF",
		"aa:bb:cc:dd:ee:ff",
		"00-11-22-33-44-55",
		"aabb.ccdd.eeff",
	}
	for _, mac := range valid {
		if msg := Validate("OWN_MAC", mac); msg != "" {
			t.Errorf("Validate(OWN_MAC, %q) = %q, want empty", mac, msg)
		}
	}

	invalid := []string{
		"not-a-mac",
		"AA:BB:CC:DD:EE",
		"AA:BB:CC:DD:EE:FF:00",
		"AA:BB:CC:DD:EE:FF:00:11",
		"GG:BB:CC:DD:EE:FF",
		"AA:BB:CC:DD:EE:ZZ",
		"192.168.1.50",
	}
	for _, mac := range invalid {
		msg := Validate("OWN_MAC", mac)
		if msg == "" {
			t.Errorf("Validate(OWN_MAC, %q) = empty, want format error", mac)
		} else if !strings.Contains(msg, "AA:BB:CC:DD:EE:FF") {
			t.Errorf("Validate(OWN_MAC, %q) = %q, want format example AA:BB:CC:DD:EE:FF", mac, msg)
		}
	}
}

func TestSaveCreatesMissingNestedParentDirectories(t *testing.T) {
	nestedPath := filepath.Join(t.TempDir(), "nested", "cloudrig", "config", ".env")
	env := Load(nestedPath)
	if err := env.Set("GCP_PROJECT", "nested-proj"); err != nil {
		t.Fatalf("env.Set with missing nested parent dirs failed: %v", err)
	}

	reloaded := Load(nestedPath)
	if got := reloaded.Get("GCP_PROJECT"); got != "nested-proj" {
		t.Fatalf("GCP_PROJECT = %q, want nested-proj", got)
	}
}

func TestEnvQuoteRoundTripAndLegacyQuotedLoad(t *testing.T) {
	envPath := filepath.Join(t.TempDir(), ".env")
	env := Load(envPath)

	cases := [][2]string{
		{"GITHUB_TOKEN", "github_pat_plain_123"},
		{"GCP_PROJECT", "plain-project"},
		{"GCP_CREDENTIALS_FILE", `C:\Users\Alice Smith\keys\sa.json`},
		{"SUNSHINE_PASS", `  "quoted"#pass\with'chars  `},
		{"WIN_PASSWORD", `'single-quoted-value'`},
		{"AWS_INSTANCE_NAME", `"double-quoted-value"`},
		{"WIN_DD_IMAGE_URL", `trailing-backslash\`},
	}
	if err := env.SetBatch(cases); err != nil {
		t.Fatalf("SetBatch failed: %v", err)
	}

	rawBytes, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatalf("read saved .env: %v", err)
	}
	raw := string(rawBytes)
	if !strings.Contains(raw, "GITHUB_TOKEN=github_pat_plain_123\n") {
		t.Fatalf("expected plain GITHUB_TOKEN to stay unquoted, got:\n%s", raw)
	}
	if !strings.Contains(raw, "GCP_PROJECT=plain-project\n") {
		t.Fatalf("expected plain GCP_PROJECT to stay unquoted, got:\n%s", raw)
	}

	reloaded := Load(envPath)
	for _, tc := range cases {
		if got := reloaded.Get(tc[0]); got != tc[1] {
			t.Errorf("round-trip %s = %q, want %q", tc[0], got, tc[1])
		}
	}

	// Verify legacy manually quoted .env files still parse cleanly.
	legacyPath := filepath.Join(t.TempDir(), "legacy.env")
	legacyContent := strings.Join([]string{
		`GITHUB_TOKEN=ghp_unquoted_token`,
		`GCP_PROJECT="double-quoted-proj"`,
		`AWS_REGION='ap-southeast-1'`,
		`GCP_CREDENTIALS_FILE="C:\Program Files\CloudRig\key.json"`,
		`SUNSHINE_PASS=legacy#unquoted`,
	}, "\n") + "\n"
	if err := os.WriteFile(legacyPath, []byte(legacyContent), 0o600); err != nil {
		t.Fatalf("write legacy .env: %v", err)
	}
	legacy := Load(legacyPath)
	wantLegacy := map[string]string{
		"GITHUB_TOKEN":         "ghp_unquoted_token",
		"GCP_PROJECT":          "double-quoted-proj",
		"AWS_REGION":           "ap-southeast-1",
		"GCP_CREDENTIALS_FILE": `C:\Program Files\CloudRig\key.json`,
		"SUNSHINE_PASS":        "legacy#unquoted",
	}
	for k, want := range wantLegacy {
		if got := legacy.Get(k); got != want {
			t.Errorf("legacy Load %s = %q, want %q", k, got, want)
		}
	}
}

func TestScopedValidationKeysAndGroups(t *testing.T) {
	tmp := filepath.Join(t.TempDir(), ".env")
	content := strings.Join([]string{
		"CLOUD_PROVIDER=gcp",
		"GCP_PROJECT=demo-proj",
		"GCP_INSTANCE_NAME=cloudrig-box",
		"AWS_REGION=NOT_A_REGION",
		"OWN_HOST=--bad-host",
		"SUNSHINE_PASS=top-secret-val\x07",
		"GCP_DAILY_STOP_CRON=",
		"GCP_TIMEZONE=",
	}, "\n") + "\n"
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		t.Fatalf("write .env: %v", err)
	}

	env := Load(tmp)

	// Full Validate() still catches all errors across all providers.
	if err := env.Validate(); err == nil {
		t.Fatalf("expected full env.Validate() to fail")
	}

	// Scoped ValidateKeys on GCP target keys succeeds despite AWS/Own PC/Streaming errors.
	if err := env.ValidateKeys("GCP_PROJECT", "GCP_REGION", "GCP_ZONE", "GCP_INSTANCE_NAME", "GCP_CREDENTIALS_FILE"); err != nil {
		t.Fatalf("expected GCP target ValidateKeys to pass, got: %v", err)
	}

	// ValidateGroups("GCP") succeeds while ValidateGroups("AWS") and ValidateGroups("Own PC") fail.
	if err := env.ValidateGroups("GCP"); err != nil {
		t.Fatalf("expected ValidateGroups(GCP) to pass, got: %v", err)
	}
	if err := env.ValidateGroups("AWS"); err == nil || !strings.Contains(err.Error(), "AWS_REGION") {
		t.Fatalf("expected ValidateGroups(AWS) to fail on AWS_REGION, got: %v", err)
	}
	if err := env.ValidateGroups("Own PC"); err == nil || !strings.Contains(err.Error(), "OWN_HOST") {
		t.Fatalf("expected ValidateGroups(Own PC) to fail on OWN_HOST, got: %v", err)
	}

	// Scoped validation on Streaming fails on SUNSHINE_PASS without leaking secret value.
	err := env.ValidateGroups("Streaming")
	if err == nil || !strings.Contains(err.Error(), "SUNSHINE_PASS") {
		t.Fatalf("expected ValidateGroups(Streaming) to fail on SUNSHINE_PASS, got: %v", err)
	}
	if strings.Contains(err.Error(), "top-secret-val") {
		t.Fatalf("scoped validation leaked secret value: %v", err)
	}

	// Empty GCP_DAILY_STOP_CRON and GCP_TIMEZONE pass Guards validation.
	if err := env.ValidateKeys("GCP_DAILY_STOP_CRON", "GCP_TIMEZONE"); err != nil {
		t.Fatalf("expected empty cron/timezone to pass ValidateKeys, got: %v", err)
	}
}
