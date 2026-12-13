package gcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
)

func newTestServerClient(srv *httptest.Server, zone, region string) *Client {
	c := &Client{
		Project: "demo-proj",
		Zone:    zone,
		Region:  region,
		HTTP:    srv.Client(),
		BaseURL: srv.URL,
	}
	c.setToken("test-token", time.Now().Add(time.Hour))
	return c
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func newTestClient(fn roundTripFunc) *Client {
	c := &Client{
		Project: "test-project",
		Zone:    "us-central1-a",
		Region:  "us-central1",
		HTTP:    &http.Client{Transport: fn},
	}
	c.setToken("test-token", time.Now().Add(time.Hour))
	return c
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

func extractHeredocB64(t *testing.T, script, marker string) string {
	t.Helper()
	re := regexp.MustCompile(`(?s)<<'` + regexp.QuoteMeta(marker) + `'[^\n]*\n([A-Za-z0-9+/=\r\n]+)\n` + regexp.QuoteMeta(marker))
	m := re.FindStringSubmatch(script)
	if len(m) < 2 {
		t.Fatalf("heredoc marker %s not found in script", marker)
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(m[1]))
	if err != nil {
		t.Fatalf("base64 decode for %s failed: %v", marker, err)
	}
	return string(decoded)
}

func TestBuildWindowsReinstallScriptFirstBootHandoff(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"WIN_PASSWORD":       "WinPass'123\nrm -rf /",
			"TAILSCALE_AUTH_KEY": "tskey-auth-secret'key",
			"TAILSCALE_HOSTNAME": "cloudrig-win",
			"SUNSHINE_USER":      "gamer'1",
			"SUNSHINE_PASS":      "sun'pass!99",
		},
	}

	bootstrap := BuildWindowsBootstrapScript(env)
	script := BuildWindowsReinstallScript(env, true, bootstrap)

	// Must not enable bash xtrace (would leak secrets to /var/log/cloudrig-reinstall.log & serial)
	if strings.Contains(script, "set -euxo pipefail") || strings.Contains(script, "set -x") {
		t.Fatalf("reinstall script must not enable bash xtrace (-x)")
	}
	if !strings.Contains(script, "set -euo pipefail") {
		t.Fatalf("expected strict bash error handling (set -euo pipefail)")
	}

	// Verify WIN_PASSWORD shell escaping strips newlines and escapes single quotes
	if strings.Contains(script, "\nrm -rf /") {
		t.Fatalf("newline injection in WIN_PASSWORD was not stripped")
	}
	if !strings.Contains(script, `--password='WinPass'\''123rm -rf /'`) {
		t.Fatalf("expected shellSingleQuote escaping for WIN_PASSWORD, got:\n%s", script)
	}

	// Verify GCP BIOS boot mode flag
	if !strings.Contains(script, "--force-boot-mode bios") {
		t.Fatalf("expected --force-boot-mode bios for GCP")
	}

	// Verify staging of C:\ProgramData\CloudRig\bootstrap.ps1, boot.ps1, and SetupComplete.cmd
	for _, want := range []string{
		`ProgramData/CloudRig/bootstrap.ps1`,
		`ProgramData/CloudRig/boot.ps1`,
		`Setup/Scripts/SetupComplete.cmd`,
		`stage_cloudrig_windows_handoff`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("expected reinstall script to contain %q", want)
		}
	}

	// Decode staged payloads and verify exact parity & CloudRigBoot registration
	decodedBootstrap := extractHeredocB64(t, script, "CLOUDRIG_BOOTSTRAP_B64")
	if decodedBootstrap != bootstrap {
		t.Fatalf("staged bootstrap.ps1 payload does not match BuildWindowsBootstrapScript output")
	}

	decodedBoot := extractHeredocB64(t, script, "CLOUDRIG_BOOT_B64")
	if !strings.Contains(decodedBoot, "metadata.google.internal") || !strings.Contains(decodedBoot, "169.254.169.254/latest/user-data") {
		t.Fatalf("staged boot.ps1 must support both GCP and AWS metadata polling, got:\n%s", decodedBoot)
	}

	decodedSetup := extractHeredocB64(t, script, "CLOUDRIG_SETUPCOMPLETE_B64")
	for _, want := range []string{
		`C:\ProgramData\CloudRig`,
		`schtasks /Create /TN "CloudRigBoot" /SC ONSTART /RU SYSTEM /RL HIGHEST /F`,
		`bootstrap.ps1`,
		`boot.ps1`,
		`C:\cloudrig-ready`,
	} {
		if !strings.Contains(decodedSetup, want) {
			t.Fatalf("staged SetupComplete.cmd missing %q:\n%s", want, decodedSetup)
		}
	}

	// Verify bash syntax with bash -n when bash is available
	if bashPath, err := exec.LookPath("bash"); err == nil {
		cmd := exec.Command(bashPath, "-n")
		cmd.Stdin = strings.NewReader(script)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("bash -n syntax check failed: %v\n%s", err, string(out))
		}
	}
}

func TestBuildWindowsBootstrapScriptHardening(t *testing.T) {
	env := &config.Env{
		Values: map[string]string{
			"TAILSCALE_AUTH_KEY": "tskey-auth-'s3cr3t'\nwhoami",
			"TAILSCALE_HOSTNAME": "rig'01",
			"SUNSHINE_USER":      "user'1",
			"SUNSHINE_PASS":      "pass'2\r\nid",
		},
	}

	script := BuildWindowsBootstrapScript(env)

	// Requirement 5: strict error preference and download/installer validation
	if !strings.Contains(script, "$ErrorActionPreference = 'Stop'") {
		t.Fatalf("expected $ErrorActionPreference = 'Stop'")
	}
	if strings.Contains(script, "$ErrorActionPreference = 'Continue'") {
		t.Fatalf("must not use $ErrorActionPreference = 'Continue'")
	}
	for _, want := range []string{
		"function Invoke-CloudRigDownload",
		"function Invoke-CloudRigInstaller",
		"Start-Process -FilePath $FilePath -ArgumentList $ArgumentList -Wait -PassThru",
		"$code -ne 0 -and $code -ne 3010",
		"Invoke-WebRequest -Uri $Uri -OutFile $OutFile -UseBasicParsing -PassThru",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("expected hardened download/installer helper containing %q", want)
		}
	}

	// Requirement 4: immutable Virtual Display Driver URL (no /releases/latest/download/)
	wantVDD := "https://github.com/VirtualDrivers/Virtual-Display-Driver/releases/download/25.5.2/Virtual.Display.Driver-v25.05.03-setup-x64.exe"
	if !strings.Contains(script, wantVDD) {
		t.Fatalf("expected immutable VDD URL %q", wantVDD)
	}
	if strings.Contains(script, "Virtual-Display-Driver/releases/latest/download/") {
		t.Fatalf("must not use broken /releases/latest/download/ URL for Virtual Display Driver")
	}

	// Requirement 6: Sunshine config directory created before writing sunshine.conf
	wantDir := "New-Item -ItemType Directory -Force -Path $sunConfDir"
	wantConf := "Set-Content -Path (Join-Path $sunConfDir 'sunshine.conf')"
	dirIdx := strings.Index(script, wantDir)
	confIdx := strings.Index(script, wantConf)
	if dirIdx < 0 || confIdx < 0 || dirIdx > confIdx {
		t.Fatalf("expected %q before %q", wantDir, wantConf)
	}

	// Requirement 7: Windows Firewall allows inbound TCP 48010 alongside TCP 47984-47990 and UDP 47998-48010
	if !strings.Contains(script, "-Protocol TCP -LocalPort @('47984-47990','48010')") {
		t.Fatalf("expected inbound TCP 47984-47990 and 48010 firewall rule")
	}
	if !strings.Contains(script, "-Protocol UDP -LocalPort '47998-48010'") {
		t.Fatalf("expected inbound UDP 47998-48010 firewall rule")
	}

	// Requirement 8: C:\cloudrig-ready and [cloudrig] Bootstrap complete on success, C:\cloudrig-failed on failure
	for _, want := range []string{
		"Set-Content -Path 'C:\\cloudrig-ready'",
		"Write-CloudRigLog '[cloudrig] Bootstrap complete'",
		"Set-Content -Path 'C:\\cloudrig-failed'",
		"Write-CloudRigLog \"[cloudrig] Bootstrap failed: step=$errStep exit_code=$errCode error=$errMsg\"",
		"Remove-Item -Path 'C:\\cloudrig-ready'",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("expected readiness/failure handling containing %q", want)
		}
	}

	// Secret escaping & no secret printing
	if strings.Contains(script, "\nwhoami") || strings.Contains(script, "\nid") {
		t.Fatalf("newline injection in secrets was not stripped")
	}
	if !strings.Contains(script, "--authkey='tskey-auth-''s3cr3t''whoami'") {
		t.Fatalf("expected escaped TAILSCALE_AUTH_KEY")
	}
	if !strings.Contains(script, "--creds 'user''1' 'pass''2id'") {
		t.Fatalf("expected escaped SUNSHINE_USER and SUNSHINE_PASS")
	}
	// Ensure Write-CloudRigLog never interpolates secret values
	for _, line := range strings.Split(script, "\n") {
		if strings.Contains(line, "Write-CloudRigLog") || strings.Contains(line, "Write-Host") {
			if strings.Contains(line, "tskey-auth-") || strings.Contains(line, "pass''2id") {
				t.Fatalf("secret leaked in log statement: %s", line)
			}
		}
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

func TestGetStatusOffline(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-token" {
			t.Errorf("Authorization header = %q, want Bearer test-token", got)
		}
		switch r.URL.Path {
		case "/projects/demo-proj/zones/asia-southeast1-b/instances/cloudrig-box":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name":        "cloudrig-box",
				"status":      "RUNNING",
				"machineType": "https://compute.googleapis.com/compute/v1/projects/demo-proj/zones/asia-southeast1-b/machineTypes/g2-standard-4",
				"guestAccelerators": []map[string]any{
					{"acceleratorType": "zones/asia-southeast1-b/acceleratorTypes/nvidia-l4"},
				},
				"networkInterfaces": []map[string]any{
					{
						"networkIP": "10.148.0.2",
						"accessConfigs": []map[string]any{
							{"natIP": "34.124.10.20", "networkTier": "STANDARD"},
						},
					},
				},
				"scheduling": map[string]any{
					"provisioningModel": "SPOT",
					"preemptible":       true,
				},
			})
		case "/projects/demo-proj/zones/asia-southeast1-b/instances/missing-vm":
			w.WriteHeader(http.StatusNotFound)
		case "/projects/demo-proj/aggregated/instances":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": map[string]any{
					"zones/asia-southeast1-b": map[string]any{
						"instances": []map[string]any{
							{
								"name":        "cloudrig-box",
								"status":      "RUNNING",
								"machineType": "zones/asia-southeast1-b/machineTypes/g2-standard-4",
							},
						},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	ctx := context.Background()

	t.Run("existing spot instance", func(t *testing.T) {
		c := newTestServerClient(srv, "asia-southeast1-b", "asia-southeast1")
		st, err := c.GetStatus(ctx, "cloudrig-box")
		if err != nil {
			t.Fatalf("GetStatus failed: %v", err)
		}
		if !st.Exists || st.Status != "RUNNING" || st.MachineType != "g2-standard-4" || st.GPUType != "nvidia-l4" || !st.Spot || st.ExternalIP != "34.124.10.20" || st.InternalIP != "10.148.0.2" || st.NetworkTier != "STANDARD" {
			t.Fatalf("unexpected status: %+v", st)
		}
	})

	t.Run("not found instance", func(t *testing.T) {
		c := newTestServerClient(srv, "asia-southeast1-b", "asia-southeast1")
		st, err := c.GetStatus(ctx, "missing-vm")
		if err != nil {
			t.Fatalf("GetStatus missing-vm failed: %v", err)
		}
		if st.Exists || st.Status != "NOT_FOUND" {
			t.Fatalf("expected NOT_FOUND, got %+v", st)
		}
	})

	t.Run("empty zone resolves via aggregated instances", func(t *testing.T) {
		c := newTestServerClient(srv, "", "asia-southeast1")
		st, err := c.GetStatus(ctx, "cloudrig-box")
		if err != nil {
			t.Fatalf("GetStatus with empty zone failed: %v", err)
		}
		if !st.Exists || st.Zone != "asia-southeast1-b" {
			t.Fatalf("expected resolved zone asia-southeast1-b, got %+v", st)
		}
	})
}

func TestTestConnectionOffline(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/projects/demo-proj/zones/asia-southeast1-b" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"name":"asia-southeast1-b"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	c := newTestServerClient(srv, "asia-southeast1-b", "asia-southeast1")
	if err := c.TestConnection(context.Background()); err != nil {
		t.Fatalf("TestConnection expected nil, got %v", err)
	}

	cMissing := newTestServerClient(srv, "us-unknown1-a", "us-unknown1")
	if err := cMissing.TestConnection(context.Background()); err == nil {
		t.Fatalf("TestConnection expected error for 404 zone")
	}
}

func TestPollOpImmediateDone(t *testing.T) {
	calls := 0
	const wantURL = computeBaseURL + "/projects/test-project/zones/us-central1-a/operations/op-1"
	c := newTestClient(func(req *http.Request) (*http.Response, error) {
		calls++
		if req.Method != http.MethodGet {
			t.Fatalf("expected GET, got %s", req.Method)
		}
		if req.URL.String() != wantURL {
			t.Fatalf("unexpected URL: got %q, want %q", req.URL.String(), wantURL)
		}
		return jsonResponse(http.StatusOK, `{"name":"op-1","status":"DONE"}`), nil
	})

	if err := c.pollOp(context.Background(), wantURL, "op-1", time.Millisecond, "gcp operation"); err != nil {
		t.Fatalf("pollOp returned unexpected error: %v", err)
	}
	if calls != 1 {
		t.Fatalf("expected 1 poll call, got %d", calls)
	}
}

func TestPollOpMultiPollCompletion(t *testing.T) {
	statuses := []string{"PENDING", "RUNNING", "DONE"}
	calls := 0
	const opURL = computeBaseURL + "/projects/test-project/zones/us-central1-a/operations/op-multi"
	c := newTestClient(func(req *http.Request) (*http.Response, error) {
		idx := calls
		if idx >= len(statuses) {
			idx = len(statuses) - 1
		}
		calls++
		return jsonResponse(http.StatusOK, `{"name":"op-multi","status":"`+statuses[idx]+`"}`), nil
	})

	if err := c.pollOp(context.Background(), opURL, "op-multi", time.Millisecond, "gcp operation"); err != nil {
		t.Fatalf("pollOp returned unexpected error: %v", err)
	}
	if calls != 3 {
		t.Fatalf("expected 3 poll calls, got %d", calls)
	}
}

func TestPollOpHTTPErrorPropagation(t *testing.T) {
	const opURL = computeBaseURL + "/projects/test-project/zones/us-central1-a/operations/op-err"
	c := newTestClient(func(req *http.Request) (*http.Response, error) {
		return jsonResponse(http.StatusInternalServerError, `backend failure`), nil
	})

	err := c.pollOp(context.Background(), opURL, "op-err", time.Millisecond, "gcp operation")
	if err == nil {
		t.Fatalf("expected HTTP error, got nil")
	}
	if !strings.Contains(err.Error(), "failed (500)") || !strings.Contains(err.Error(), "backend failure") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestPollOpContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	calls := 0
	const opURL = computeBaseURL + "/projects/test-project/zones/us-central1-a/operations/op-cancel"
	c := newTestClient(func(req *http.Request) (*http.Response, error) {
		calls++
		if calls == 2 {
			cancel()
		}
		return jsonResponse(http.StatusOK, `{"name":"op-cancel","status":"RUNNING"}`), nil
	})

	err := c.pollOp(ctx, opURL, "op-cancel", time.Millisecond, "gcp operation")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestWaitOpSuccessAndErrorPrefix(t *testing.T) {
	const opName = "op-zonal-123"
	const wantURL = computeBaseURL + "/projects/test-project/zones/us-central1-a/operations/" + opName

	t.Run("success", func(t *testing.T) {
		c := newTestClient(func(req *http.Request) (*http.Response, error) {
			if req.Method != http.MethodGet || req.URL.String() != wantURL {
				t.Fatalf("unexpected request: %s %s", req.Method, req.URL.String())
			}
			return jsonResponse(http.StatusOK, `{"name":"`+opName+`","status":"DONE"}`), nil
		})
		if err := c.waitOp(context.Background(), opName); err != nil {
			t.Fatalf("waitOp returned unexpected error: %v", err)
		}
	})

	t.Run("operation error prefix", func(t *testing.T) {
		c := newTestClient(func(req *http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusOK, `{"name":"`+opName+`","status":"DONE","error":{"errors":[{"code":"QUOTA_EXCEEDED","message":"not enough GPUs"}]}}`), nil
		})
		err := c.waitOp(context.Background(), opName)
		const wantErr = "gcp operation op-zonal-123 failed (QUOTA_EXCEEDED): not enough GPUs"
		if err == nil || err.Error() != wantErr {
			t.Fatalf("waitOp error = %v, want %q", err, wantErr)
		}
	})
}

func TestWaitGlobalOpSuccessAndErrorPrefix(t *testing.T) {
	const opName = "op-global-456"
	const wantURL = computeBaseURL + "/projects/test-project/global/operations/" + opName

	t.Run("success", func(t *testing.T) {
		c := newTestClient(func(req *http.Request) (*http.Response, error) {
			if req.Method != http.MethodGet || req.URL.String() != wantURL {
				t.Fatalf("unexpected request: %s %s", req.Method, req.URL.String())
			}
			return jsonResponse(http.StatusOK, `{"name":"`+opName+`","status":"DONE"}`), nil
		})
		if err := c.waitGlobalOp(context.Background(), opName); err != nil {
			t.Fatalf("waitGlobalOp returned unexpected error: %v", err)
		}
	})

	t.Run("operation error prefix", func(t *testing.T) {
		c := newTestClient(func(req *http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusOK, `{"name":"`+opName+`","status":"DONE","error":{"errors":[{"code":"INVALID_IMAGE","message":"disk busy"}]}}`), nil
		})
		err := c.waitGlobalOp(context.Background(), opName)
		const wantErr = "gcp global operation op-global-456 failed (INVALID_IMAGE): disk busy"
		if err == nil || err.Error() != wantErr {
			t.Fatalf("waitGlobalOp error = %v, want %q", err, wantErr)
		}
	})
}

func TestPostAndWait(t *testing.T) {
	const targetURL = computeBaseURL + "/projects/test-project/zones/us-central1-a/instances/vm-1/start"

	t.Run("posts payload and waits on operation name", func(t *testing.T) {
		var gotBody map[string]string
		c := newTestClient(func(req *http.Request) (*http.Response, error) {
			if req.Method != http.MethodPost {
				t.Fatalf("expected POST, got %s", req.Method)
			}
			if req.URL.String() != targetURL {
				t.Fatalf("unexpected URL: got %q, want %q", req.URL.String(), targetURL)
			}
			if err := json.NewDecoder(req.Body).Decode(&gotBody); err != nil {
				t.Fatalf("decode request body: %v", err)
			}
			return jsonResponse(http.StatusOK, `{"name":"op-post-789","status":"PENDING"}`), nil
		})

		var waitedOp string
		err := c.postAndWait(context.Background(), targetURL, map[string]string{"k": "v"}, func(ctx context.Context, opName string) error {
			waitedOp = opName
			return nil
		})
		if err != nil {
			t.Fatalf("postAndWait returned unexpected error: %v", err)
		}
		if gotBody["k"] != "v" {
			t.Fatalf("unexpected payload sent: %+v", gotBody)
		}
		if waitedOp != "op-post-789" {
			t.Fatalf("wait callback received %q, want %q", waitedOp, "op-post-789")
		}
	})

	t.Run("propagates POST HTTP error without waiting", func(t *testing.T) {
		c := newTestClient(func(req *http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusBadRequest, `bad request`), nil
		})

		waitCalled := false
		err := c.postAndWait(context.Background(), targetURL, nil, func(ctx context.Context, opName string) error {
			waitCalled = true
			return nil
		})
		if err == nil {
			t.Fatalf("expected error, got nil")
		}
		if waitCalled {
			t.Fatalf("wait callback should not be called on POST error")
		}
		if !strings.Contains(err.Error(), "failed (400)") {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("propagates wait error", func(t *testing.T) {
		c := newTestClient(func(req *http.Request) (*http.Response, error) {
			return jsonResponse(http.StatusOK, `{"name":"op-wait-err","status":"PENDING"}`), nil
		})

		wantErr := errors.New("poll failed")
		err := c.postAndWait(context.Background(), targetURL, nil, func(ctx context.Context, opName string) error {
			return wantErr
		})
		if !errors.Is(err, wantErr) {
			t.Fatalf("postAndWait error = %v, want %v", err, wantErr)
		}
	})
}
