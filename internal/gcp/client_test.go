package gcp

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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
	cases := []struct {
		name      string
		authKey   string
		hostname  string
		wantKey   string
		wantHost  string
		forbidden []string
	}{
		{
			name:     "ascii_quotes_and_newlines",
			authKey:  "tskey-auth-'evil'\nwhoami",
			hostname: "box'01\r\n",
			wantKey:  "tskey-auth-'evil'\nwhoami",
			wantHost: "box'01",
			forbidden: []string{
				"\nwhoami",
				"--authkey='",
				"--hostname='",
			},
		},
		{
			name:     "unicode_single_quotes_u2018_u2019_u201a_u201b",
			authKey:  "tskey\u2018; Write-Output key_marker; #",
			hostname: "box\u2019\u201a\u201b; Write-Output cloudrig_marker; #",
			wantKey:  "tskey\u2018; Write-Output key_marker; #",
			wantHost: "box\u2019\u201a\u201b; Write-Output cloudrig_marker; #",
			forbidden: []string{
				"Write-Output key_marker",
				"Write-Output cloudrig_marker",
				"--authkey='",
				"--hostname='",
			},
		},
		{
			name:     "ec2_closing_powershell_tag",
			authKey:  "tskey-auth-123",
			hostname: "box</powershell><script>echo cloudrig_marker</script><powershell>",
			wantKey:  "tskey-auth-123",
			wantHost: "box</powershell><script>echo cloudrig_marker</script><powershell>",
			forbidden: []string{
				"</powershell>",
				"<script>",
				"cloudrig_marker",
			},
		},
		{
			name:     "normal_ascii_values",
			authKey:  "tskey-auth-abc123",
			hostname: "my-gaming-rig",
			wantKey:  "tskey-auth-abc123",
			wantHost: "my-gaming-rig",
			forbidden: []string{
				"--authkey='",
				"--hostname='",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := &config.Env{
				Values: map[string]string{
					"TAILSCALE_AUTH_KEY": tc.authKey,
					"TAILSCALE_HOSTNAME": tc.hostname,
				},
			}
			script := BuildWindowsBootScript(env)
			for _, bad := range tc.forbidden {
				if strings.Contains(strings.ToLower(script), strings.ToLower(bad)) {
					t.Fatalf("script must not contain %q:\n%s", bad, script)
				}
			}
			wantKeyLine := fmt.Sprintf("$tsKey = [System.Text.Encoding]::UTF8.GetString([System.Convert]::FromBase64String('%s'))",
				base64.StdEncoding.EncodeToString([]byte(tc.wantKey)))
			wantHostLine := fmt.Sprintf("$tsHost = [System.Text.Encoding]::UTF8.GetString([System.Convert]::FromBase64String('%s'))",
				base64.StdEncoding.EncodeToString([]byte(tc.wantHost)))
			if !strings.Contains(script, wantKeyLine) {
				t.Fatalf("expected Base64 $tsKey assignment %q, got:\n%s", wantKeyLine, script)
			}
			if !strings.Contains(script, wantHostLine) {
				t.Fatalf("expected Base64 $tsHost assignment %q, got:\n%s", wantHostLine, script)
			}
			if !strings.Contains(script, "--authkey=$tsKey --hostname=$tsHost --unattended") {
				t.Fatalf("expected tailscale.exe to receive $tsKey and $tsHost variables, got:\n%s", script)
			}
		})
	}

	t.Run("empty_auth_key_omits_tailscale_up", func(t *testing.T) {
		env := &config.Env{
			Values: map[string]string{
				"TAILSCALE_AUTH_KEY": "   ",
				"TAILSCALE_HOSTNAME": "box\u2019; Write-Output cloudrig_marker; #",
			},
		}
		script := BuildWindowsBootScript(env)
		if strings.Contains(script, "tailscale.exe") || strings.Contains(script, "$tsKey") || strings.Contains(script, "$tsHost") {
			t.Fatalf("expected tailscale.exe up to be omitted when TAILSCALE_AUTH_KEY is empty, got:\n%s", script)
		}
	})
}

func TestBuildWindowsBootstrapScriptEscaping(t *testing.T) {
	authKey := "tskey\u2018\u2019; Write-Output key_marker; #"
	hostname := "box\u201a\u201b</powershell><script>echo host_marker</script>"
	sunUser := "admin\u2019; Write-Output user_marker; #"
	sunPass := "p@ss'\u2018\nWrite-Output pass_marker</PowerShell>"

	env := &config.Env{
		Values: map[string]string{
			"TAILSCALE_AUTH_KEY": authKey,
			"TAILSCALE_HOSTNAME": hostname,
			"SUNSHINE_USER":      sunUser,
			"SUNSHINE_PASS":      sunPass,
		},
	}
	script := BuildWindowsBootstrapScript(env)

	for _, bad := range []string{
		"key_marker",
		"host_marker",
		"user_marker",
		"pass_marker",
		"</powershell>",
		"--authkey='",
		"--hostname='",
		"--creds '",
	} {
		if strings.Contains(strings.ToLower(script), strings.ToLower(bad)) {
			t.Fatalf("bootstrap script must not contain %q:\n%s", bad, script)
		}
	}

	wantLines := []string{
		fmt.Sprintf("$tsKey = [System.Text.Encoding]::UTF8.GetString([System.Convert]::FromBase64String('%s'))",
			base64.StdEncoding.EncodeToString([]byte(authKey))),
		fmt.Sprintf("$tsHost = [System.Text.Encoding]::UTF8.GetString([System.Convert]::FromBase64String('%s'))",
			base64.StdEncoding.EncodeToString([]byte(hostname))),
		"& 'C:\\Program Files\\Tailscale\\tailscale.exe' up --authkey=$tsKey --hostname=$tsHost --unattended 2>$null",
		fmt.Sprintf("  $sunUser = [System.Text.Encoding]::UTF8.GetString([System.Convert]::FromBase64String('%s'))",
			base64.StdEncoding.EncodeToString([]byte(sunUser))),
		fmt.Sprintf("  $sunPass = [System.Text.Encoding]::UTF8.GetString([System.Convert]::FromBase64String('%s'))",
			base64.StdEncoding.EncodeToString([]byte(sunPass))),
		"  & 'C:\\Program Files\\Sunshine\\sunshine.exe' --creds $sunUser $sunPass 2>$null",
	}
	for _, want := range wantLines {
		if !strings.Contains(script, want) {
			t.Fatalf("bootstrap script missing expected line %q", want)
		}
	}

	t.Run("empty_auth_key_omits_tailscale_up", func(t *testing.T) {
		emptyEnv := &config.Env{Values: map[string]string{}}
		s := BuildWindowsBootstrapScript(emptyEnv)
		if strings.Contains(s, "tailscale.exe' up") || strings.Contains(s, "$tsKey") {
			t.Fatalf("expected tailscale.exe up to be omitted when TAILSCALE_AUTH_KEY is empty")
		}
		if !strings.Contains(s, "--creds $sunUser $sunPass") {
			t.Fatalf("expected sunshine --creds $sunUser $sunPass to still be present")
		}
	})
}

func TestEscapePowerShellSingleQuoted(t *testing.T) {
	in := "a'b\u2018c\u2019d\u201ae\u201bf\rg\nh\x00i\u0085j\u2028k\u2029l"
	want := "a''b\u2018\u2018c\u2019\u2019d\u201a\u201ae\u201b\u201bfghijkl"
	if got := escapePowerShellSingleQuoted(in); got != want {
		t.Fatalf("escapePowerShellSingleQuoted(%q) = %q, want %q", in, got, want)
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
