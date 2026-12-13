package gcp

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
)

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

func newMockClient(project, region, zone string, fn roundTripFunc) *Client {
	c := &Client{
		Project: project,
		Region:  region,
		Zone:    zone,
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

func TestDeleteInstanceEmptyZoneResolvesAndPolls(t *testing.T) {
	var deleted, polled bool
	c := newMockClient("p1", "us-central1", "", func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "/zones//") {
			t.Fatalf("malformed empty-zone URL issued: %s", req.URL.Path)
		}
		switch {
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/projects/p1/aggregated/instances"):
			return jsonResponse(http.StatusOK, `{"items":{"zones/us-central1-b":{"instances":[{"name":"cloudrig-box","status":"RUNNING"}]}}}`), nil
		case req.Method == http.MethodDelete && strings.HasSuffix(req.URL.Path, "/projects/p1/zones/us-central1-b/instances/cloudrig-box"):
			deleted = true
			return jsonResponse(http.StatusOK, `{"name":"op-del-1"}`), nil
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/projects/p1/zones/us-central1-b/operations/op-del-1"):
			polled = true
			return jsonResponse(http.StatusOK, `{"name":"op-del-1","status":"DONE"}`), nil
		default:
			t.Fatalf("unexpected request: %s %s", req.Method, req.URL.Path)
			return nil, nil
		}
	})

	if err := c.DeleteInstance(context.Background(), "cloudrig-box"); err != nil {
		t.Fatalf("DeleteInstance returned unexpected error: %v", err)
	}
	if c.Zone != "us-central1-b" {
		t.Fatalf("expected c.Zone to be resolved to us-central1-b, got %q", c.Zone)
	}
	if !deleted || !polled {
		t.Fatalf("expected delete (%v) and op poll (%v) to run", deleted, polled)
	}
}

func TestDeleteInstanceEmptyZoneNotFoundReturnsNilWithoutDelete(t *testing.T) {
	c := newMockClient("p1", "us-central1", "", func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/projects/p1/aggregated/instances") {
			return jsonResponse(http.StatusOK, `{"items":{}}`), nil
		}
		t.Fatalf("unexpected request when instance does not exist: %s %s", req.Method, req.URL.Path)
		return nil, nil
	})

	if err := c.DeleteInstance(context.Background(), "cloudrig-box"); err != nil {
		t.Fatalf("expected nil for missing instance, got: %v", err)
	}
	if c.Zone != "" {
		t.Fatalf("expected c.Zone to remain empty, got %q", c.Zone)
	}
}

func TestDeleteInstanceExplicitZone404TreatedAsDeleted(t *testing.T) {
	var deleted bool
	c := newMockClient("p1", "us-central1", "us-central1-b", func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodDelete && strings.HasSuffix(req.URL.Path, "/projects/p1/zones/us-central1-b/instances/cloudrig-box") {
			deleted = true
			return jsonResponse(http.StatusNotFound, `{"error":{"code":404}}`), nil
		}
		t.Fatalf("unexpected request: %s %s", req.Method, req.URL.Path)
		return nil, nil
	})

	if err := c.DeleteInstance(context.Background(), "cloudrig-box"); err != nil {
		t.Fatalf("expected nil on 404 in explicit zone, got: %v", err)
	}
	if !deleted {
		t.Fatalf("expected DELETE request to be sent")
	}
}

func TestResolveZoneDisambiguationAndRegionPreference(t *testing.T) {
	t.Run("prefers c.Region match over other regions", func(t *testing.T) {
		var stoppedZone string
		c := newMockClient("p1", "us-central1", "", func(req *http.Request) (*http.Response, error) {
			switch {
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/aggregated/instances"):
				return jsonResponse(http.StatusOK, `{"items":{
					"zones/us-central1-a":{"instances":[{"name":"cloudrig-box","status":"RUNNING"}]},
					"zones/us-west1-a":{"instances":[{"name":"cloudrig-box","status":"RUNNING"}]}
				}}`), nil
			case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/zones/us-central1-a/instances/cloudrig-box/stop"):
				stoppedZone = "us-central1-a"
				return jsonResponse(http.StatusOK, `{"name":"op-stop-1"}`), nil
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/zones/us-central1-a/operations/op-stop-1"):
				return jsonResponse(http.StatusOK, `{"name":"op-stop-1","status":"DONE"}`), nil
			default:
				t.Fatalf("unexpected request: %s %s", req.Method, req.URL.Path)
				return nil, nil
			}
		})

		if err := c.StopInstance(context.Background(), "cloudrig-box"); err != nil {
			t.Fatalf("StopInstance failed: %v", err)
		}
		if stoppedZone != "us-central1-a" || c.Zone != "us-central1-a" {
			t.Fatalf("expected us-central1-a, got stoppedZone=%q c.Zone=%q", stoppedZone, c.Zone)
		}
	})

	t.Run("falls back to project-wide match when region has no match", func(t *testing.T) {
		c := newMockClient("p1", "europe-west1", "", func(req *http.Request) (*http.Response, error) {
			switch {
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/aggregated/instances"):
				return jsonResponse(http.StatusOK, `{"items":{"zones/us-west1-b":{"instances":[{"name":"cloudrig-box","status":"RUNNING"}]}}}`), nil
			case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/zones/us-west1-b/instances/cloudrig-box/stop"):
				return jsonResponse(http.StatusOK, `{"name":"op-stop-2"}`), nil
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/zones/us-west1-b/operations/op-stop-2"):
				return jsonResponse(http.StatusOK, `{"name":"op-stop-2","status":"DONE"}`), nil
			default:
				t.Fatalf("unexpected request: %s %s", req.Method, req.URL.Path)
				return nil, nil
			}
		})

		if err := c.StopInstance(context.Background(), "cloudrig-box"); err != nil {
			t.Fatalf("StopInstance failed: %v", err)
		}
		if c.Zone != "us-west1-b" {
			t.Fatalf("expected fallback zone us-west1-b, got %q", c.Zone)
		}
	})

	t.Run("errors on duplicate instance names in same region", func(t *testing.T) {
		c := newMockClient("p1", "us-central1", "", func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/aggregated/instances") {
				return jsonResponse(http.StatusOK, `{"items":{
					"zones/us-central1-a":{"instances":[{"name":"cloudrig-box","status":"RUNNING"}]},
					"zones/us-central1-b":{"instances":[{"name":"cloudrig-box","status":"TERMINATED"}]}
				}}`), nil
			}
			t.Fatalf("unexpected request on ambiguity: %s %s", req.Method, req.URL.Path)
			return nil, nil
		})

		err := c.DeleteInstance(context.Background(), "cloudrig-box")
		if err == nil {
			t.Fatalf("expected ambiguity error, got nil")
		}
		if !strings.Contains(err.Error(), "--zone") || !strings.Contains(err.Error(), "us-central1-a") || !strings.Contains(err.Error(), "us-central1-b") {
			t.Fatalf("expected disambiguation error mentioning --zone and zones, got: %v", err)
		}
	})

	t.Run("errors on duplicate instance names across regions when no region match", func(t *testing.T) {
		c := newMockClient("p1", "", "", func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/aggregated/instances") {
				return jsonResponse(http.StatusOK, `{"items":{
					"zones/us-west1-a":{"instances":[{"name":"cloudrig-box","status":"RUNNING"}]},
					"zones/asia-east1-a":{"instances":[{"name":"cloudrig-box","status":"RUNNING"}]}
				}}`), nil
			}
			t.Fatalf("unexpected request on ambiguity: %s %s", req.Method, req.URL.Path)
			return nil, nil
		})

		err := c.StopInstance(context.Background(), "cloudrig-box")
		if err == nil || !strings.Contains(err.Error(), "--zone") {
			t.Fatalf("expected disambiguation error mentioning --zone, got: %v", err)
		}
	})
}

func TestDeleteDiskEmptyZoneAndAmbiguity(t *testing.T) {
	t.Run("resolves disk zone and deletes", func(t *testing.T) {
		var deleted, polled bool
		c := newMockClient("p1", "asia-southeast1", "", func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.Path, "/zones//") {
				t.Fatalf("malformed empty-zone URL: %s", req.URL.Path)
			}
			switch {
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/aggregated/disks"):
				return jsonResponse(http.StatusOK, `{"items":{"zones/asia-southeast1-b":{"disks":[{"name":"cloudrig-box-games","sizeGb":"100"}]}}}`), nil
			case req.Method == http.MethodDelete && strings.HasSuffix(req.URL.Path, "/zones/asia-southeast1-b/disks/cloudrig-box-games"):
				deleted = true
				return jsonResponse(http.StatusOK, `{"name":"op-disk-del"}`), nil
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/zones/asia-southeast1-b/operations/op-disk-del"):
				polled = true
				return jsonResponse(http.StatusOK, `{"name":"op-disk-del","status":"DONE"}`), nil
			default:
				t.Fatalf("unexpected request: %s %s", req.Method, req.URL.Path)
				return nil, nil
			}
		})

		if err := c.DeleteDisk(context.Background(), "cloudrig-box-games"); err != nil {
			t.Fatalf("DeleteDisk failed: %v", err)
		}
		if !deleted || !polled || c.Zone != "asia-southeast1-b" {
			t.Fatalf("expected delete (%v), poll (%v), zone=asia-southeast1-b (got %q)", deleted, polled, c.Zone)
		}
	})

	t.Run("missing disk returns nil without DELETE", func(t *testing.T) {
		c := newMockClient("p1", "", "", func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/aggregated/disks") {
				return jsonResponse(http.StatusOK, `{"items":{}}`), nil
			}
			t.Fatalf("unexpected request: %s %s", req.Method, req.URL.Path)
			return nil, nil
		})
		if err := c.DeleteDisk(context.Background(), "cloudrig-box-games"); err != nil {
			t.Fatalf("expected nil for missing disk, got: %v", err)
		}
	})

	t.Run("duplicate disks return disambiguation error", func(t *testing.T) {
		c := newMockClient("p1", "", "", func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/aggregated/disks") {
				return jsonResponse(http.StatusOK, `{"items":{
					"zones/us-central1-a":{"disks":[{"name":"cloudrig-box-games"}]},
					"zones/us-central1-c":{"disks":[{"name":"cloudrig-box-games"}]}
				}}`), nil
			}
			t.Fatalf("unexpected request: %s %s", req.Method, req.URL.Path)
			return nil, nil
		})
		err := c.DeleteDisk(context.Background(), "cloudrig-box-games")
		if err == nil || !strings.Contains(err.Error(), "--zone") {
			t.Fatalf("expected disambiguation error mentioning --zone, got: %v", err)
		}
	})
}

func TestStartStopSerialAndWatchdogEmptyZoneAnd404(t *testing.T) {
	t.Run("StartInstance resolves zone and handles 404 fast", func(t *testing.T) {
		c := newMockClient("p1", "us-central1", "", func(req *http.Request) (*http.Response, error) {
			switch {
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/aggregated/instances"):
				return jsonResponse(http.StatusOK, `{"items":{"zones/us-central1-a":{"instances":[{"name":"box"}]}}}`), nil
			case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/zones/us-central1-a/instances/box/start"):
				return jsonResponse(http.StatusOK, `{"name":"op-start"}`), nil
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/zones/us-central1-a/operations/op-start"):
				return jsonResponse(http.StatusOK, `{"name":"op-start","status":"DONE"}`), nil
			default:
				t.Fatalf("unexpected request: %s %s", req.Method, req.URL.Path)
				return nil, nil
			}
		})
		if err := c.StartInstance(context.Background(), "box"); err != nil {
			t.Fatalf("StartInstance failed: %v", err)
		}

		c404 := newMockClient("p1", "us-central1", "us-central1-a", func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/instances/box/start") {
				return jsonResponse(http.StatusNotFound, `{}`), nil
			}
			t.Fatalf("unexpected request after 404: %s %s", req.Method, req.URL.Path)
			return nil, nil
		})
		if err := c404.StartInstance(context.Background(), "box"); err == nil || !strings.Contains(err.Error(), "not found") {
			t.Fatalf("expected not-found error, got: %v", err)
		}
	})

	t.Run("StopInstance not found in discovery and explicit 404 fail fast", func(t *testing.T) {
		cMissing := newMockClient("p1", "us-central1", "", func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/aggregated/instances") {
				return jsonResponse(http.StatusOK, `{"items":{}}`), nil
			}
			t.Fatalf("unexpected request: %s %s", req.Method, req.URL.Path)
			return nil, nil
		})
		if err := cMissing.StopInstance(context.Background(), "box"); err == nil || !strings.Contains(err.Error(), "not found") {
			t.Fatalf("expected not-found error, got: %v", err)
		}

		c404 := newMockClient("p1", "us-central1", "us-central1-a", func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/instances/box/stop") {
				return jsonResponse(http.StatusNotFound, `{}`), nil
			}
			t.Fatalf("unexpected request after 404: %s %s", req.Method, req.URL.Path)
			return nil, nil
		})
		if err := c404.StopInstance(context.Background(), "box"); err == nil || !strings.Contains(err.Error(), "not found") {
			t.Fatalf("expected not-found error, got: %v", err)
		}
	})

	t.Run("GetSerialPortOutput resolves zone", func(t *testing.T) {
		c := newMockClient("p1", "us-central1", "", func(req *http.Request) (*http.Response, error) {
			switch {
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/aggregated/instances"):
				return jsonResponse(http.StatusOK, `{"items":{"zones/us-central1-c":{"instances":[{"name":"box"}]}}}`), nil
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/zones/us-central1-c/instances/box/serialPort"):
				return jsonResponse(http.StatusOK, `{"contents":"boot ok"}`), nil
			default:
				t.Fatalf("unexpected request: %s %s", req.Method, req.URL.Path)
				return nil, nil
			}
		})
		out, err := c.GetSerialPortOutput(context.Background(), "box")
		if err != nil || out != "boot ok" || c.Zone != "us-central1-c" {
			t.Fatalf("unexpected serial result: out=%q zone=%q err=%v", out, c.Zone, err)
		}
	})

	t.Run("AttachDailyStopSchedule resolves zone and handles not found / 404 fast", func(t *testing.T) {
		c := newMockClient("p1", "us-central1", "", func(req *http.Request) (*http.Response, error) {
			switch {
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/aggregated/instances"):
				return jsonResponse(http.StatusOK, `{"items":{"zones/us-central1-a":{"instances":[{"name":"box"}]}}}`), nil
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/regions/us-central1/resourcePolicies/box-daily-stop"):
				return jsonResponse(http.StatusOK, `{}`), nil
			case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/zones/us-central1-a/instances/box/addResourcePolicies"):
				return jsonResponse(http.StatusOK, `{"name":"op-wd-1"}`), nil
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/zones/us-central1-a/operations/op-wd-1"):
				return jsonResponse(http.StatusOK, `{"name":"op-wd-1","status":"DONE"}`), nil
			default:
				t.Fatalf("unexpected request: %s %s", req.Method, req.URL.Path)
				return nil, nil
			}
		})
		if err := c.AttachDailyStopSchedule(context.Background(), "box", "0 4 * * *", "UTC"); err != nil {
			t.Fatalf("AttachDailyStopSchedule failed: %v", err)
		}

		cMissing := newMockClient("p1", "us-central1", "", func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/aggregated/instances") {
				return jsonResponse(http.StatusOK, `{"items":{}}`), nil
			}
			t.Fatalf("should not create policy or attach when VM missing: %s %s", req.Method, req.URL.Path)
			return nil, nil
		})
		if err := cMissing.AttachDailyStopSchedule(context.Background(), "box", "0 4 * * *", "UTC"); err == nil || !strings.Contains(err.Error(), "not found") {
			t.Fatalf("expected not-found error, got: %v", err)
		}

		c404 := newMockClient("p1", "us-central1", "us-central1-a", func(req *http.Request) (*http.Response, error) {
			switch {
			case req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/resourcePolicies/"):
				return jsonResponse(http.StatusOK, `{}`), nil
			case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/addResourcePolicies"):
				return jsonResponse(http.StatusNotFound, `{}`), nil
			default:
				t.Fatalf("unexpected request after 404: %s %s", req.Method, req.URL.Path)
				return nil, nil
			}
		})
		if err := c404.AttachDailyStopSchedule(context.Background(), "box", "0 4 * * *", "UTC"); err == nil || !strings.Contains(err.Error(), "not found") {
			t.Fatalf("expected not-found error on 404, got: %v", err)
		}
	})
}

func TestResizeSnapshotAndRestoreDiskEmptyZone(t *testing.T) {
	t.Run("ResizeDisk resolves zone", func(t *testing.T) {
		c := newMockClient("p1", "us-central1", "", func(req *http.Request) (*http.Response, error) {
			switch {
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/aggregated/disks"):
				return jsonResponse(http.StatusOK, `{"items":{"zones/us-central1-b":{"disks":[{"name":"box-games","sizeGb":"100"}]}}}`), nil
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/zones/us-central1-b/disks/box-games"):
				return jsonResponse(http.StatusOK, `{"name":"box-games","sizeGb":"100"}`), nil
			case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/zones/us-central1-b/disks/box-games/resize"):
				return jsonResponse(http.StatusOK, `{"name":"op-resize"}`), nil
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/zones/us-central1-b/operations/op-resize"):
				return jsonResponse(http.StatusOK, `{"name":"op-resize","status":"DONE"}`), nil
			default:
				t.Fatalf("unexpected request: %s %s", req.Method, req.URL.Path)
				return nil, nil
			}
		})
		if err := c.ResizeDisk(context.Background(), "box-games", 200); err != nil {
			t.Fatalf("ResizeDisk failed: %v", err)
		}
		if c.Zone != "us-central1-b" {
			t.Fatalf("expected zone us-central1-b, got %q", c.Zone)
		}
	})

	t.Run("CreateGamesSnapshot resolves zone and handles 404 fast", func(t *testing.T) {
		c := newMockClient("p1", "us-central1", "", func(req *http.Request) (*http.Response, error) {
			switch {
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/aggregated/disks"):
				return jsonResponse(http.StatusOK, `{"items":{"zones/us-central1-a":{"disks":[{"name":"box-games"}]}}}`), nil
			case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/zones/us-central1-a/disks/box-games/createSnapshot"):
				return jsonResponse(http.StatusOK, `{"name":"op-snap"}`), nil
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/zones/us-central1-a/operations/op-snap"):
				return jsonResponse(http.StatusOK, `{"name":"op-snap","status":"DONE"}`), nil
			default:
				t.Fatalf("unexpected request: %s %s", req.Method, req.URL.Path)
				return nil, nil
			}
		})
		snap, err := c.CreateGamesSnapshot(context.Background(), "box")
		if err != nil || !strings.HasPrefix(snap, "box-games-") {
			t.Fatalf("CreateGamesSnapshot unexpected result: snap=%q err=%v", snap, err)
		}

		c404 := newMockClient("p1", "us-central1", "us-central1-a", func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/createSnapshot") {
				return jsonResponse(http.StatusNotFound, `{}`), nil
			}
			t.Fatalf("unexpected request after 404: %s %s", req.Method, req.URL.Path)
			return nil, nil
		})
		if _, err := c404.CreateGamesSnapshot(context.Background(), "box"); err == nil || !strings.Contains(err.Error(), "not found") {
			t.Fatalf("expected not-found error on 404, got: %v", err)
		}
	})

	t.Run("RestoreGamesDiskFromSnapshot uses existing instance zone", func(t *testing.T) {
		c := newMockClient("p1", "us-central1", "", func(req *http.Request) (*http.Response, error) {
			switch {
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/aggregated/instances"):
				return jsonResponse(http.StatusOK, `{"items":{"zones/us-west1-b":{"instances":[{"name":"box"}]}}}`), nil
			case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/zones/us-west1-b/disks"):
				return jsonResponse(http.StatusOK, `{"name":"op-restore-1"}`), nil
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/zones/us-west1-b/operations/op-restore-1"):
				return jsonResponse(http.StatusOK, `{"name":"op-restore-1","status":"DONE"}`), nil
			default:
				t.Fatalf("unexpected request: %s %s", req.Method, req.URL.Path)
				return nil, nil
			}
		})
		ref, err := c.RestoreGamesDiskFromSnapshot(context.Background(), "box", "snap-1", 150, "pd-balanced")
		if err != nil || ref != "zones/us-west1-b/disks/box-games" || c.Zone != "us-west1-b" {
			t.Fatalf("unexpected restore result: ref=%q zone=%q err=%v", ref, c.Zone, err)
		}
	})

	t.Run("RestoreGamesDiskFromSnapshot falls back to ResolveZoneForMachine", func(t *testing.T) {
		c := newMockClient("p1", "us-central1", "", func(req *http.Request) (*http.Response, error) {
			switch {
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/aggregated/instances"):
				return jsonResponse(http.StatusOK, `{"items":{}}`), nil
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/projects/p1/zones"):
				return jsonResponse(http.StatusOK, `{"items":[{"name":"us-central1-c","status":"UP"}]}`), nil
			case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/zones/us-central1-c/disks"):
				return jsonResponse(http.StatusOK, `{"name":"op-restore-2"}`), nil
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/zones/us-central1-c/operations/op-restore-2"):
				return jsonResponse(http.StatusOK, `{"name":"op-restore-2","status":"DONE"}`), nil
			default:
				t.Fatalf("unexpected request: %s %s", req.Method, req.URL.Path)
				return nil, nil
			}
		})
		ref, err := c.RestoreGamesDiskFromSnapshot(context.Background(), "box", "snap-1", 150, "")
		if err != nil || ref != "zones/us-central1-c/disks/box-games" || c.Zone != "us-central1-c" {
			t.Fatalf("unexpected restore fallback result: ref=%q zone=%q err=%v", ref, c.Zone, err)
		}
	})

	t.Run("RestoreGamesDiskFromSnapshot handles 404 fast", func(t *testing.T) {
		c := newMockClient("p1", "us-central1", "us-central1-a", func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/zones/us-central1-a/disks") {
				return jsonResponse(http.StatusNotFound, `{}`), nil
			}
			t.Fatalf("unexpected request after 404: %s %s", req.Method, req.URL.Path)
			return nil, nil
		})
		if _, err := c.RestoreGamesDiskFromSnapshot(context.Background(), "box", "missing-snap", 0, ""); err == nil || !strings.Contains(err.Error(), "not found") {
			t.Fatalf("expected not-found error on 404, got: %v", err)
		}
	})
}

func TestWaitOpAndWaitGlobalOpFailFast(t *testing.T) {
	t.Run("waitOp empty zone fails immediately", func(t *testing.T) {
		calls := 0
		c := newMockClient("p1", "us-central1", "", func(req *http.Request) (*http.Response, error) {
			calls++
			return jsonResponse(http.StatusOK, `{}`), nil
		})
		start := time.Now()
		err := c.waitOp(context.Background(), "op-1")
		if err == nil {
			t.Fatalf("expected error for empty zone, got nil")
		}
		if calls != 0 || time.Since(start) > 500*time.Millisecond {
			t.Fatalf("expected immediate failure without HTTP calls; calls=%d elapsed=%v", calls, time.Since(start))
		}
	})

	t.Run("waitOp empty opName fails immediately", func(t *testing.T) {
		calls := 0
		c := newMockClient("p1", "us-central1", "us-central1-a", func(req *http.Request) (*http.Response, error) {
			calls++
			return jsonResponse(http.StatusOK, `{}`), nil
		})
		start := time.Now()
		err := c.waitOp(context.Background(), "")
		if err == nil {
			t.Fatalf("expected error for empty opName, got nil")
		}
		if calls != 0 || time.Since(start) > 500*time.Millisecond {
			t.Fatalf("expected immediate failure without HTTP calls; calls=%d elapsed=%v", calls, time.Since(start))
		}
	})

	t.Run("waitOp HTTP 404 fails immediately without sleeping", func(t *testing.T) {
		calls := 0
		c := newMockClient("p1", "us-central1", "us-central1-a", func(req *http.Request) (*http.Response, error) {
			calls++
			return jsonResponse(http.StatusNotFound, `{}`), nil
		})
		start := time.Now()
		err := c.waitOp(context.Background(), "op-missing")
		if err == nil || !strings.Contains(err.Error(), "not found") {
			t.Fatalf("expected not-found error, got: %v", err)
		}
		if calls != 1 || time.Since(start) > 500*time.Millisecond {
			t.Fatalf("expected immediate failure after 1 poll; calls=%d elapsed=%v", calls, time.Since(start))
		}
	})

	t.Run("waitGlobalOp empty opName fails immediately", func(t *testing.T) {
		calls := 0
		c := newMockClient("p1", "us-central1", "", func(req *http.Request) (*http.Response, error) {
			calls++
			return jsonResponse(http.StatusOK, `{}`), nil
		})
		start := time.Now()
		err := c.waitGlobalOp(context.Background(), "")
		if err == nil {
			t.Fatalf("expected error for empty opName, got nil")
		}
		if calls != 0 || time.Since(start) > 500*time.Millisecond {
			t.Fatalf("expected immediate failure without HTTP calls; calls=%d elapsed=%v", calls, time.Since(start))
		}
	})

	t.Run("waitGlobalOp HTTP 404 fails immediately without sleeping", func(t *testing.T) {
		calls := 0
		c := newMockClient("p1", "us-central1", "", func(req *http.Request) (*http.Response, error) {
			calls++
			return jsonResponse(http.StatusNotFound, `{}`), nil
		})
		start := time.Now()
		err := c.waitGlobalOp(context.Background(), "op-global-missing")
		if err == nil || !strings.Contains(err.Error(), "not found") {
			t.Fatalf("expected not-found error, got: %v", err)
		}
		if calls != 1 || time.Since(start) > 500*time.Millisecond {
			t.Fatalf("expected immediate failure after 1 poll; calls=%d elapsed=%v", calls, time.Since(start))
		}
	})
}
