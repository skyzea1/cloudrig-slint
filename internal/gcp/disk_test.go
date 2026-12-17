package gcp

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestEnsureGamesDiskOSLabelGuard(t *testing.T) {
	t.Run("new_disk_writes_os_mode_label", func(t *testing.T) {
		var createPayload map[string]any
		c := newTestClient(func(req *http.Request) (*http.Response, error) {
			switch {
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/disks/rig-games"):
				if got := req.URL.Query().Get("fields"); got != fieldsDiskState {
					t.Errorf("GET disk fields = %q, want %q", got, fieldsDiskState)
				}
				return jsonResponse(http.StatusNotFound, `{"error":{"code":404,"message":"not found"}}`), nil
			case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/zones/us-central1-a/disks"):
				if err := json.NewDecoder(req.Body).Decode(&createPayload); err != nil {
					t.Fatalf("decode disk create payload: %v", err)
				}
				return jsonResponse(http.StatusOK, `{"name":"op-create","status":"DONE"}`), nil
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/operations/op-create"):
				return jsonResponse(http.StatusOK, `{"name":"op-create","status":"DONE"}`), nil
			default:
				return jsonResponse(http.StatusInternalServerError, `{"error":{"code":500,"message":"unexpected request"}}`), nil
			}
		})

		ref, err := c.EnsureGamesDisk(context.Background(), "rig", 150, "pd-balanced", "windows")
		if err != nil {
			t.Fatalf("EnsureGamesDisk failed: %v", err)
		}
		if ref != "zones/us-central1-a/disks/rig-games" {
			t.Fatalf("ref = %q, want zones/us-central1-a/disks/rig-games", ref)
		}
		labels, ok := createPayload["labels"].(map[string]any)
		if !ok {
			t.Fatalf("expected labels map in disk create payload, got %#v", createPayload["labels"])
		}
		if labels["os-mode"] != "windows" {
			t.Fatalf("labels[os-mode] = %v, want %q", labels["os-mode"], "windows")
		}
		if labels["managed-by"] != managedByLabelValue || labels["role"] != "games-library" {
			t.Fatalf("unexpected base labels: %#v", labels)
		}
	})

	t.Run("matching_label_reuses_and_auto_resizes", func(t *testing.T) {
		var resizePayload map[string]any
		c := newTestClient(func(req *http.Request) (*http.Response, error) {
			switch {
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/disks/rig-games"):
				return jsonResponse(http.StatusOK, `{"status":"READY","sizeGb":"100","labels":{"os-mode":"windows","managed-by":"cloudrig-slint"}}`), nil

				return jsonResponse(http.StatusOK, `{"sizeGb":"100","status":"READY","labels":{"os-mode":"windows","managed-by":"cloudrig-slint"}}`), nil
			case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/disks/rig-games/resize"):
				if err := json.NewDecoder(req.Body).Decode(&resizePayload); err != nil {
					t.Fatalf("decode resize payload: %v", err)
				}
				return jsonResponse(http.StatusOK, `{"name":"op-resize","status":"DONE"}`), nil
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/operations/op-resize"):
				return jsonResponse(http.StatusOK, `{"name":"op-resize","status":"DONE"}`), nil
			default:
				return jsonResponse(http.StatusInternalServerError, `{"error":{"code":500,"message":"unexpected request"}}`), nil
			}
		})

		ref, err := c.EnsureGamesDisk(context.Background(), "rig", 200, "pd-balanced", "windows")
		if err != nil {
			t.Fatalf("EnsureGamesDisk failed: %v", err)
		}
		if ref != "zones/us-central1-a/disks/rig-games" {
			t.Fatalf("ref = %q, want zones/us-central1-a/disks/rig-games", ref)
		}
		if resizePayload == nil || resizePayload["sizeGb"] != "200" {
			t.Fatalf("expected auto-resize to 200 GB, got %#v", resizePayload)
		}
	})

	t.Run("mismatched_label_fails_before_resize", func(t *testing.T) {
		resizeCalled := false
		c := newTestClient(func(req *http.Request) (*http.Response, error) {
			switch {
			case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/disks/rig-games"):
				return jsonResponse(http.StatusOK, `{"status":"READY","sizeGb":"100","labels":{"os-mode":"linux"}}`), nil
			case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/disks/rig-games/resize"):
				resizeCalled = true
				return jsonResponse(http.StatusOK, `{"name":"op-resize","status":"DONE"}`), nil
			default:
				return jsonResponse(http.StatusInternalServerError, `{"error":{"code":500,"message":"unexpected request"}}`), nil
			}
		})

		_, err := c.EnsureGamesDisk(context.Background(), "rig", 200, "pd-balanced", "windows")
		if err == nil {
			t.Fatalf("expected error on mismatched os-mode label (linux vs windows)")
		}
		if resizeCalled {
			t.Fatalf("ResizeDisk must not be called when os-mode label mismatches")
		}
		for _, want := range []string{"os-mode=linux", "VM_OS_MODE=windows", "snapshot", "delete"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("error %q missing actionable guidance %q", err.Error(), want)
			}
		}
	})

	t.Run("legacy_unlabeled_disk_is_allowed_to_attach", func(t *testing.T) {
		c := newTestClient(func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/disks/rig-games") {
				return jsonResponse(http.StatusOK, `{"status":"READY","sizeGb":"100"}`), nil
			}
			return jsonResponse(http.StatusInternalServerError, `{"error":{"code":500,"message":"unexpected request"}}`), nil
		})

		ref, err := c.EnsureGamesDisk(context.Background(), "rig", 100, "pd-balanced", "windows")
		if err != nil {
			t.Fatalf("expected legacy unlabeled disk to be allowed, got error: %v", err)
		}
		if ref != "zones/us-central1-a/disks/rig-games" {
			t.Fatalf("ref = %q, want zones/us-central1-a/disks/rig-games", ref)
		}
	})
}
