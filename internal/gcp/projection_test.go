package gcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestComputeURLWithQueryProjections(t *testing.T) {
	c := &Client{Project: "demo-proj", Zone: "us-central1-a"}
	got, err := c.computeURLWithQuery(
		url.Values{"port": {"1"}, "fields": {fieldsSerialPortOutput}},
		"projects", c.Project, "zones", c.Zone, "instances", "vm-1", "serialPort",
	)
	if err != nil {
		t.Fatalf("computeURLWithQuery serialPort: %v", err)
	}
	u, err := url.Parse(got)
	if err != nil {
		t.Fatalf("parse url: %v", err)
	}
	if u.Query().Get("port") != "1" {
		t.Fatalf("expected port=1 preserved, got %q", u.RawQuery)
	}
	if u.Query().Get("fields") != fieldsSerialPortOutput {
		t.Fatalf("expected fields=%q, got %q", fieldsSerialPortOutput, u.Query().Get("fields"))
	}

	got2, err := c.computeURLWithQuery(
		url.Values{"fields": {fieldsItemsNameOnly}, "filter": {"status=UP"}},
		"projects", c.Project, "zones",
	)
	if err != nil {
		t.Fatalf("computeURLWithQuery zones: %v", err)
	}
	u2, err := url.Parse(got2)
	if err != nil {
		t.Fatalf("parse url2: %v", err)
	}
	if u2.Query().Get("fields") != fieldsItemsNameOnly || u2.Query().Get("filter") != "status=UP" {
		t.Fatalf("unexpected query: %q", u2.RawQuery)
	}
}

func TestDoJSONStreamingAndStatusHandling(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"vm-1"}`))
		case "/empty":
			w.WriteHeader(http.StatusOK)
		case "/notfound":
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"message":"not found"}}`))
		case "/error":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`backend failure details`))
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	c := newTestServerClient(srv, "us-central1-a", "us-central1")
	ctx := context.Background()

	var out struct {
		Name string `json:"name"`
	}
	code, err := c.doJSON(ctx, http.MethodGet, srv.URL+"/ok", nil, &out)
	if err != nil || code != http.StatusOK || out.Name != "vm-1" {
		t.Fatalf("ok: code=%d err=%v out=%+v", code, err, out)
	}

	var emptyOut struct {
		Name string `json:"name"`
	}
	code, err = c.doJSON(ctx, http.MethodGet, srv.URL+"/empty", nil, &emptyOut)
	if err != nil || code != http.StatusOK {
		t.Fatalf("empty: code=%d err=%v", code, err)
	}

	code, err = c.doJSON(ctx, http.MethodGet, srv.URL+"/notfound", nil, &out)
	if !IsNotFound(err) || code != http.StatusNotFound {
		t.Fatalf("notfound: code=%d err=%v", code, err)
	}

	code, err = c.doJSON(ctx, http.MethodGet, srv.URL+"/error", nil, &out)
	if err == nil || code != http.StatusInternalServerError || !strings.Contains(err.Error(), "backend failure details") {
		t.Fatalf("error: code=%d err=%v", code, err)
	}
}

func TestTestConnectionProjections(t *testing.T) {
	var lastPath, lastFields, lastMaxResults string
	var statusCode int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lastPath = r.URL.Path
		lastFields = r.URL.Query().Get("fields")
		lastMaxResults = r.URL.Query().Get("maxResults")
		if statusCode != 0 {
			w.WriteHeader(statusCode)
			return
		}
		_, _ = w.Write([]byte(`{"name":"ok"}`))
	}))
	defer srv.Close()

	ctx := context.Background()

	// Zone mode
	c := newTestServerClient(srv, "us-central1-a", "us-central1")
	if err := c.TestConnection(ctx); err != nil {
		t.Fatalf("zone TestConnection: %v", err)
	}
	if lastPath != "/projects/demo-proj/zones/us-central1-a" || lastFields != fieldsNameOnly {
		t.Fatalf("zone request: path=%q fields=%q", lastPath, lastFields)
	}

	// Region mode
	c = newTestServerClient(srv, "", "us-central1")
	if err := c.TestConnection(ctx); err != nil {
		t.Fatalf("region TestConnection: %v", err)
	}
	if lastPath != "/projects/demo-proj/regions/us-central1" || lastFields != fieldsNameOnly {
		t.Fatalf("region request: path=%q fields=%q", lastPath, lastFields)
	}

	// Fallback zone list mode
	c = newTestServerClient(srv, "", "")
	if err := c.TestConnection(ctx); err != nil {
		t.Fatalf("fallback TestConnection: %v", err)
	}
	if lastPath != "/projects/demo-proj/zones" || lastMaxResults != "1" || lastFields != fieldsItemsNameOnly {
		t.Fatalf("fallback request: path=%q maxResults=%q fields=%q", lastPath, lastMaxResults, lastFields)
	}

	// 404 mode
	statusCode = http.StatusNotFound
	c = newTestServerClient(srv, "us-central1-a", "us-central1")
	if err := c.TestConnection(ctx); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected 404 error, got %v", err)
	}
}

func TestGetStatusProjectionAnd404(t *testing.T) {
	var gotFields string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/projects/demo-proj/zones/us-central1-a/instances/rig-1":
			gotFields = r.URL.Query().Get("fields")
			_, _ = w.Write([]byte(`{
				"name":"rig-1",
				"status":"RUNNING",
				"machineType":"https://compute.googleapis.com/compute/v1/projects/demo-proj/zones/us-central1-a/machineTypes/g2-standard-4",
				"networkInterfaces":[{"networkIP":"10.128.0.2","accessConfigs":[{"natIP":"34.1.2.3","networkTier":"STANDARD"}]}],
				"guestAccelerators":[{"acceleratorType":"https://compute.googleapis.com/compute/v1/projects/demo-proj/zones/us-central1-a/acceleratorTypes/nvidia-l4"}],
				"scheduling":{"provisioningModel":"SPOT","preemptible":true}
			}`))
		case "/projects/demo-proj/zones/us-central1-a/instances/missing":
			gotFields = r.URL.Query().Get("fields")
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newTestServerClient(srv, "us-central1-a", "us-central1")
	ctx := context.Background()

	st, err := c.GetStatus(ctx, "rig-1")
	if err != nil {
		t.Fatalf("GetStatus: %v", err)
	}
	if gotFields != fieldsInstanceStatus {
		t.Fatalf("fields = %q, want %q", gotFields, fieldsInstanceStatus)
	}
	if !st.Exists || st.Name != "rig-1" || st.Status != "RUNNING" || st.MachineType != "g2-standard-4" ||
		st.GPUType != "nvidia-l4" || st.ExternalIP != "34.1.2.3" || st.InternalIP != "10.128.0.2" ||
		st.NetworkTier != "STANDARD" || !st.Spot {
		t.Fatalf("unexpected InstanceStatus: %+v", st)
	}

	stMissing, err := c.GetStatus(ctx, "missing")
	if err != nil {
		t.Fatalf("GetStatus missing: %v", err)
	}
	if stMissing.Exists || stMissing.Status != "NOT_FOUND" {
		t.Fatalf("expected NOT_FOUND, got %+v", stMissing)
	}
}

func TestWaitOpAndWaitGlobalOpProjections(t *testing.T) {
	var zoneOpFields, globalOpFields string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/projects/demo-proj/zones/us-central1-a/operations/op-1":
			zoneOpFields = r.URL.Query().Get("fields")
			_, _ = w.Write([]byte(`{"name":"op-1","status":"DONE"}`))
		case "/projects/demo-proj/global/operations/gop-1":
			globalOpFields = r.URL.Query().Get("fields")
			_, _ = w.Write([]byte(`{"name":"gop-1","status":"DONE","error":{"errors":[{"code":"QUOTA_EXCEEDED","message":"no quota"}]}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newTestServerClient(srv, "us-central1-a", "us-central1")
	ctx := context.Background()

	if err := c.waitOp(ctx, "op-1"); err != nil {
		t.Fatalf("waitOp: %v", err)
	}
	if zoneOpFields != fieldsOperation {
		t.Fatalf("waitOp fields = %q, want %q", zoneOpFields, fieldsOperation)
	}

	err := c.waitGlobalOp(ctx, "gop-1")
	if err == nil || !strings.Contains(err.Error(), "QUOTA_EXCEEDED") {
		t.Fatalf("expected global op error, got %v", err)
	}
	if globalOpFields != fieldsOperation {
		t.Fatalf("waitGlobalOp fields = %q, want %q", globalOpFields, fieldsOperation)
	}
}

func TestGetSerialPortOutputProjection(t *testing.T) {
	var gotPort, gotFields string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPort = r.URL.Query().Get("port")
		gotFields = r.URL.Query().Get("fields")
		if strings.HasSuffix(r.URL.Path, "/missing/serialPort") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"contents":"boot complete\n"}`))
	}))
	defer srv.Close()

	c := newTestServerClient(srv, "us-central1-a", "us-central1")
	ctx := context.Background()

	out, err := c.GetSerialPortOutput(ctx, "rig-1")
	if err != nil {
		t.Fatalf("GetSerialPortOutput: %v", err)
	}
	if out != "boot complete\n" {
		t.Fatalf("contents = %q", out)
	}
	if gotPort != "1" || gotFields != fieldsSerialPortOutput {
		t.Fatalf("port=%q fields=%q", gotPort, gotFields)
	}

	if _, err := c.GetSerialPortOutput(ctx, "missing"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected not found error, got %v", err)
	}
}

func TestResolveZoneForMachineAggregatedProjections(t *testing.T) {
	var mu sync.Mutex
	var zonesFields, zonesFilter string
	var mtFields, mtFilter string
	var accelFields, accelFilter string
	var singleAccelFields string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		switch r.URL.Path {
		case "/projects/demo-proj/zones":
			zonesFields = r.URL.Query().Get("fields")
			zonesFilter = r.URL.Query().Get("filter")
			_, _ = w.Write([]byte(`{"items":[{"name":"us-central1-a"},{"name":"us-central1-b"}]}`))
		case "/projects/demo-proj/aggregated/machineTypes":
			mtFields = r.URL.Query().Get("fields")
			mtFilter = r.URL.Query().Get("filter")
			_, _ = w.Write([]byte(`{"items":{"zones/us-central1-b":{"machineTypes":[{"name":"n1-standard-4"}]}}}`))
		case "/projects/demo-proj/aggregated/acceleratorTypes":
			accelFields = r.URL.Query().Get("fields")
			accelFilter = r.URL.Query().Get("filter")
			_, _ = w.Write([]byte(`{"items":{"zones/us-central1-b":{"acceleratorTypes":[{"name":"nvidia-tesla-t4","description":"NVIDIA T4","maximumCardsPerInstance":4}]}}}`))
		case "/projects/demo-proj/zones/us-central1-b/acceleratorTypes/nvidia-tesla-t4":
			singleAccelFields = r.URL.Query().Get("fields")
			_, _ = w.Write([]byte(`{"name":"nvidia-tesla-t4","description":"NVIDIA T4","maximumCardsPerInstance":4}`))
		case "/projects/demo-proj/zones/us-central1-a/machineTypes",
			"/projects/demo-proj/zones/us-central1-b/machineTypes":
			t.Errorf("ResolveZoneForMachine should not list all zone machine types: %s", r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newTestServerClient(srv, "", "us-central1")
	z, err := c.ResolveZoneForMachine(context.Background(), "n1-standard-4", "nvidia-tesla-t4")
	if err != nil {
		t.Fatalf("ResolveZoneForMachine: %v", err)
	}
	if z != "us-central1-b" || c.Zone != "us-central1-b" {
		t.Fatalf("resolved zone = %q (client.Zone=%q), want us-central1-b", z, c.Zone)
	}
	if zonesFields != fieldsItemsNameOnly || zonesFilter != "status=UP" {
		t.Fatalf("listZones query: fields=%q filter=%q", zonesFields, zonesFilter)
	}
	if mtFields != fieldsAggregatedMachineTypes || mtFilter != `name="n1-standard-4"` {
		t.Fatalf("aggregated machineTypes query: fields=%q filter=%q", mtFields, mtFilter)
	}
	if accelFields != fieldsAggregatedAcceleratorTypes || accelFilter != `name="nvidia-tesla-t4"` {
		t.Fatalf("aggregated acceleratorTypes query: fields=%q filter=%q", accelFields, accelFilter)
	}
	info, ok := c.getAcceleratorTypeInZone(context.Background(), "us-central1-b", "nvidia-tesla-t4")
	if !ok || info.MaxCards != 4 {
		t.Fatalf("getAcceleratorTypeInZone = (%+v, %v), want ok with MaxCards=4", info, ok)
	}
	if singleAccelFields != fieldsAcceleratorType {
		t.Fatalf("getAcceleratorTypeInZone fields = %q, want %q", singleAccelFields, fieldsAcceleratorType)
	}
}

func TestDiscoverEndpointsProjectionsAndPagination(t *testing.T) {
	var (
		gotZonesFields, gotZonesFilter string
		gotAggInstFields               string
		gotZoneInstFields              string
		gotAggDiskFields               string
		gotZoneDiskFields              string
		gotFWFields                    string
		accelPages                     int
		mtPages                        int
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch r.URL.Path {
		case "/projects/demo-proj/zones":
			gotZonesFields = q.Get("fields")
			gotZonesFilter = q.Get("filter")
			_, _ = w.Write([]byte(`{"items":[{"name":"us-central1-a"},{"name":"asia-southeast1-b"}]}`))
		case "/projects/demo-proj/aggregated/instances":
			gotAggInstFields = q.Get("fields")
			_, _ = w.Write([]byte(`{
				"items":{
					"zones/us-central1-a":{
						"instances":[{
							"name":"rig-a",
							"status":"RUNNING",
							"machineType":"zones/us-central1-a/machineTypes/g2-standard-4",
							"networkInterfaces":[{"accessConfigs":[{"natIP":"1.2.3.4"}]}],
							"guestAccelerators":[{"acceleratorType":"zones/us-central1-a/acceleratorTypes/nvidia-l4","acceleratorCount":4}],
							"scheduling":{"provisioningModel":"SPOT"}
						}]
					}
				}
			}`))
		case "/projects/demo-proj/zones/us-central1-a/instances":
			gotZoneInstFields = q.Get("fields")
			_, _ = w.Write([]byte(`{
				"items":[{
					"name":"rig-z",
					"status":"TERMINATED",
					"machineType":"zones/us-central1-a/machineTypes/n1-standard-4",
					"networkInterfaces":[{"accessConfigs":[{"natIP":"5.6.7.8"}]}],
					"guestAccelerators":[{"acceleratorType":"zones/us-central1-a/acceleratorTypes/nvidia-tesla-t4","acceleratorCount":2}]
				}]
			}`))
		case "/projects/demo-proj/aggregated/disks":
			gotAggDiskFields = q.Get("fields")
			_, _ = w.Write([]byte(`{
				"items":{
					"zones/us-central1-a":{
						"disks":[{"name":"rig-a-games","sizeGb":"500","type":"zones/us-central1-a/diskTypes/pd-balanced","status":"READY","users":["zones/us-central1-a/instances/rig-a"]}]
					}
				}
			}`))
		case "/projects/demo-proj/zones/us-central1-a/disks":
			gotZoneDiskFields = q.Get("fields")
			_, _ = w.Write([]byte(`{
				"items":[{"name":"rig-z-games","sizeGb":"250","type":"zones/us-central1-a/diskTypes/pd-ssd","status":"READY"}]
			}`))
		case "/projects/demo-proj/global/firewalls":
			gotFWFields = q.Get("fields")
			_, _ = w.Write([]byte(`{
				"items":[
					{"name":"default-allow-ssh","network":"global/networks/default","allowed":[{"IPProtocol":"tcp","ports":["22"]}]},
					{"name":"allow-sunshine","network":"global/networks/default","allowed":[{"IPProtocol":"udp","ports":["47998-48000"]}]}
				]
			}`))
		case "/projects/demo-proj/zones/us-central1-a/acceleratorTypes":
			if q.Get("fields") != fieldsAcceleratorTypesList {
				t.Errorf("acceleratorTypes fields = %q, want %q", q.Get("fields"), fieldsAcceleratorTypesList)
			}
			if q.Get("maxResults") != "500" {
				t.Errorf("acceleratorTypes maxResults = %q, want 500", q.Get("maxResults"))
			}
			accelPages++
			if q.Get("pageToken") == "" {
				_, _ = w.Write([]byte(`{"items":[{"name":"nvidia-tesla-t4","description":"NVIDIA T4","maximumCardsPerInstance":4}],"nextPageToken":"tok-2"}`))
			} else if q.Get("pageToken") == "tok-2" {
				_, _ = w.Write([]byte(`{"items":[{"name":"nvidia-l4","description":"NVIDIA L4","maximumCardsPerInstance":8}]}`))
			}
		case "/projects/demo-proj/zones/us-central1-a/machineTypes":
			if q.Get("fields") != fieldsMachineTypesList {
				t.Errorf("machineTypes fields = %q, want %q", q.Get("fields"), fieldsMachineTypesList)
			}
			if q.Get("filter") != "" {
				t.Errorf("machineTypes must not hardcode a filter, got %q", q.Get("filter"))
			}
			if q.Get("maxResults") != "500" {
				t.Errorf("machineTypes maxResults = %q, want 500", q.Get("maxResults"))
			}
			mtPages++
			if q.Get("pageToken") == "" {
				_, _ = w.Write([]byte(`{"items":[{"name":"g2-standard-4","guestCpus":4,"memoryMb":16384,"accelerators":[{"guestAcceleratorType":"nvidia-l4","guestAcceleratorCount":1}]}],"nextPageToken":"mt-2"}`))
			} else if q.Get("pageToken") == "mt-2" {
				_, _ = w.Write([]byte(`{"items":[{"name":"g9-standard-8","guestCpus":8,"memoryMb":32768,"accelerators":[{"guestAcceleratorType":"nvidia-future","guestAcceleratorCount":1}]}]}`))
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newTestServerClient(srv, "us-central1-a", "us-central1")
	ctx := context.Background()

	zones := c.listZones(ctx)
	if len(zones) != 2 || gotZonesFields != fieldsItemsNameOnly || gotZonesFilter != "status=UP" {
		t.Fatalf("listZones: zones=%v fields=%q filter=%q", zones, gotZonesFields, gotZonesFilter)
	}

	vms, err := c.listAllInstances(ctx)
	if err != nil || len(vms) != 1 || !vms[0].Spot || vms[0].GPUType != "nvidia-l4" || vms[0].GPUCount != 4 ||
		gotAggInstFields != fieldsAggregatedInstances || !strings.Contains(gotAggInstFields, "acceleratorCount") {
		t.Fatalf("listAllInstances: err=%v vms=%+v fields=%q", err, vms, gotAggInstFields)
	}

	zvms, err := c.listInstances(ctx)
	if err != nil || len(zvms) != 1 || zvms[0].ExternalIP != "5.6.7.8" || zvms[0].GPUType != "nvidia-tesla-t4" || zvms[0].GPUCount != 2 ||
		gotZoneInstFields != fieldsZoneInstances || !strings.Contains(gotZoneInstFields, "acceleratorCount") {
		t.Fatalf("listInstances: err=%v zvms=%+v fields=%q", err, zvms, gotZoneInstFields)
	}

	disks, err := c.listAllDisks(ctx)
	if err != nil || len(disks) != 1 || !disks[0].InUse || disks[0].SizeGB != "500" || gotAggDiskFields != fieldsAggregatedDisks {
		t.Fatalf("listAllDisks: err=%v disks=%+v fields=%q", err, disks, gotAggDiskFields)
	}

	zdisks, err := c.listDisks(ctx)
	if err != nil || len(zdisks) != 1 || zdisks[0].InUse || zdisks[0].Type != "pd-ssd" || gotZoneDiskFields != fieldsZoneDisks {
		t.Fatalf("listDisks: err=%v zdisks=%+v fields=%q", err, zdisks, gotZoneDiskFields)
	}

	fws := c.listFirewalls(ctx)
	if len(fws) != 1 || fws[0].Name != "allow-sunshine" || fws[0].Ports != "udp:47998-48000" || gotFWFields != fieldsFirewallsList {
		t.Fatalf("listFirewalls: fws=%+v fields=%q", fws, gotFWFields)
	}

	accels := c.listAcceleratorTypesInZone(ctx, "us-central1-a")
	if accelPages != 2 || len(accels) != 2 || accels["nvidia-l4"].MaxCards != 8 {
		t.Fatalf("listAcceleratorTypesInZone: pages=%d accels=%+v", accelPages, accels)
	}

	mts := c.listMachineTypesInZone(ctx, "us-central1-a")
	if mtPages != 2 || len(mts) != 2 || mts[1].Name != "g9-standard-8" {
		t.Fatalf("listMachineTypesInZone: pages=%d mts=%+v", mtPages, mts)
	}
}

func TestDiskAndSnapshotProjections(t *testing.T) {
	var (
		diskGetFields string
		snapFields    string
		snapFilter    string
		resizedCalled bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/projects/demo-proj/zones/us-central1-a/disks/rig-1-games":
			diskGetFields = r.URL.Query().Get("fields")
			_, _ = w.Write([]byte(`{"sizeGb":"200","status":"READY"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/demo-proj/zones/us-central1-a/disks/missing-disk":
			diskGetFields = r.URL.Query().Get("fields")
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/projects/demo-proj/zones/us-central1-a/disks/rig-1-games/resize":
			resizedCalled = true
			_, _ = w.Write([]byte(`{"name":"op-resize","status":"DONE"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/demo-proj/zones/us-central1-a/operations/op-resize":
			if r.URL.Query().Get("fields") != fieldsOperation {
				t.Errorf("waitOp fields = %q, want %q", r.URL.Query().Get("fields"), fieldsOperation)
			}
			_, _ = w.Write([]byte(`{"name":"op-resize","status":"DONE"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/demo-proj/global/snapshots":
			snapFields = r.URL.Query().Get("fields")
			snapFilter = r.URL.Query().Get("filter")
			_, _ = w.Write([]byte(`{
				"items":[{
					"name":"rig-1-games-20260101",
					"status":"READY",
					"diskSizeGb":"200",
					"storageBytes":"104857600",
					"creationTimestamp":"2026-01-01T00:00:00Z",
					"sourceDisk":"projects/demo-proj/zones/us-central1-a/disks/rig-1-games"
				}]
			}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newTestServerClient(srv, "us-central1-a", "us-central1")
	ctx := context.Background()

	ref, err := c.EnsureGamesDisk(ctx, "rig-1", 200, "pd-balanced", "linux")
	if err != nil || ref != "zones/us-central1-a/disks/rig-1-games" || diskGetFields != fieldsDiskState {
		t.Fatalf("EnsureGamesDisk: ref=%q err=%v fields=%q (want %q)", ref, err, diskGetFields, fieldsDiskState)
	}
	if fieldsDiskState != "sizeGb,status,users,labels" {
		t.Fatalf("fieldsDiskState = %q, want %q", fieldsDiskState, "sizeGb,status,users,labels")
	}

	if err := c.ResizeDisk(ctx, "missing-disk", 300); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("ResizeDisk missing: expected not found, got %v", err)
	}

	if err := c.ResizeDisk(ctx, "rig-1-games", 300); err != nil || !resizedCalled || diskGetFields != fieldsDiskResize {
		t.Fatalf("ResizeDisk: err=%v resized=%v fields=%q", err, resizedCalled, diskGetFields)
	}

	snaps, err := c.ListSnapshots(ctx)
	if err != nil || len(snaps) != 1 || snaps[0].StorageMB != 100 || snaps[0].SourceDisk != "rig-1-games" {
		t.Fatalf("ListSnapshots: err=%v snaps=%+v", err, snaps)
	}
	if snapFields != fieldsSnapshotsList || snapFilter != "labels.managed-by="+managedByLabelValue {
		t.Fatalf("ListSnapshots query: fields=%q filter=%q", snapFields, snapFilter)
	}
}

func TestCheckGPUQuotasProjections(t *testing.T) {
	var projFields, regFields string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/projects/demo-proj":
			projFields = r.URL.Query().Get("fields")
			_, _ = w.Write([]byte(`{"quotas":[{"metric":"GPUS_ALL_REGIONS","limit":2,"usage":0}]}`))
		case "/projects/demo-proj/regions/us-central1":
			regFields = r.URL.Query().Get("fields")
			_, _ = w.Write([]byte(`{"quotas":[{"metric":"PREEMPTIBLE_NVIDIA_L4_GPUS","limit":1,"usage":0}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newTestServerClient(srv, "us-central1-a", "us-central1")
	rep, err := c.CheckGPUQuotas(context.Background())
	if err != nil {
		t.Fatalf("CheckGPUQuotas: %v", err)
	}
	if projFields != fieldsQuotas || regFields != fieldsQuotas {
		t.Fatalf("quota fields: proj=%q reg=%q want=%q", projFields, regFields, fieldsQuotas)
	}
	if !rep.AllOK || len(rep.Quotas) != 2 {
		t.Fatalf("unexpected QuotaReport: %+v", rep)
	}
}

func TestWatchdogProjections(t *testing.T) {
	var (
		mu         sync.Mutex
		getFields  string
		opFields   string
		listFields string
		postCalled bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/projects/demo-proj/regions/us-central1/resourcePolicies/rig-existing-daily-stop":
			getFields = r.URL.Query().Get("fields")
			_, _ = w.Write([]byte(`{
				"name":"rig-existing-daily-stop",
				"instanceSchedulePolicy":{
					"timeZone":"UTC",
					"vmStopSchedule":{"schedule":"0 4 * * *"}
				}
			}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/demo-proj/regions/us-central1/resourcePolicies/rig-new-daily-stop":
			getFields = r.URL.Query().Get("fields")
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/projects/demo-proj/regions/us-central1/resourcePolicies":
			postCalled = true
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"name":"op-create-rig-new","status":"RUNNING"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/demo-proj/regions/us-central1/operations/op-create-rig-new":
			opFields = r.URL.Query().Get("fields")
			_, _ = w.Write([]byte(`{"name":"op-create-rig-new","status":"DONE"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/demo-proj/regions/us-central1/resourcePolicies":
			listFields = r.URL.Query().Get("fields")
			_, _ = w.Write([]byte(`{
				"items":[{
					"name":"rig-existing-daily-stop",
					"instanceSchedulePolicy":{
						"timeZone":"UTC",
						"vmStopSchedule":{"schedule":"0 4 * * *"}
					}
				}]
			}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newTestServerClient(srv, "us-central1-a", "us-central1")
	c.PollInterval = time.Millisecond
	ctx := context.Background()

	ref, err := c.EnsureDailyStopSchedule(ctx, "rig-existing", "0 4 * * *", "UTC")
	mu.Lock()
	gotGetFields := getFields
	mu.Unlock()
	if err != nil || ref == "" || gotGetFields != fieldsResourcePolicy {
		t.Fatalf("EnsureDailyStopSchedule existing: ref=%q err=%v fields=%q", ref, err, gotGetFields)
	}

	ref2, err := c.EnsureDailyStopSchedule(ctx, "rig-new", "0 4 * * *", "UTC")
	mu.Lock()
	gotGetFields2 := getFields
	gotOpFields := opFields
	gotPostCalled := postCalled
	mu.Unlock()
	if err != nil || ref2 == "" || !gotPostCalled || gotGetFields2 != fieldsResourcePolicy || gotOpFields != fieldsOperation {
		t.Fatalf("EnsureDailyStopSchedule new: ref=%q err=%v postCalled=%v fields=%q opFields=%q", ref2, err, gotPostCalled, gotGetFields2, gotOpFields)
	}

	policies, err := c.ListResourcePolicies(ctx)
	mu.Lock()
	gotListFields := listFields
	mu.Unlock()
	if err != nil || len(policies) != 1 || policies[0].Schedule != "0 4 * * *" || policies[0].TimeZone != "UTC" || gotListFields != fieldsResourcePoliciesList {
		t.Fatalf("ListResourcePolicies: err=%v policies=%+v fields=%q", err, policies, gotListFields)
	}
}

// TestRegressionRequiredFieldsProjections fails if any of the key Compute Engine
// GET endpoints omits its explicit fields query parameter.
func TestRegressionRequiredFieldsProjections(t *testing.T) {
	expectedByPath := map[string]string{
		"/projects/demo-proj/zones/us-central1-a/instances/rig-1": fieldsInstanceStatus,
		"/projects/demo-proj/aggregated/instances":                fieldsAggregatedInstances,
		"/projects/demo-proj/aggregated/disks":                    fieldsAggregatedDisks,
		"/projects/demo-proj":                                     fieldsQuotas,
		"/projects/demo-proj/regions/us-central1":                 fieldsQuotas,
		"/projects/demo-proj/zones/us-central1-a/machineTypes":    fieldsMachineTypesList,
	}
	seen := make(map[string]bool)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotFields := r.URL.Query().Get("fields")
		if gotFields == "" {
			t.Errorf("REGRESSION: GET %s omitted fields query parameter", r.URL.Path)
		}
		if want, ok := expectedByPath[r.URL.Path]; ok {
			if gotFields != want {
				t.Errorf("GET %s fields = %q, want %q", r.URL.Path, gotFields, want)
			}
			seen[r.URL.Path] = true
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	c := newTestServerClient(srv, "us-central1-a", "us-central1")
	ctx := context.Background()

	if _, err := c.GetStatus(ctx, "rig-1"); err != nil {
		t.Fatalf("GetStatus: %v", err)
	}
	if _, err := c.listAllInstances(ctx); err != nil {
		t.Fatalf("listAllInstances: %v", err)
	}
	if _, err := c.listAllDisks(ctx); err != nil {
		t.Fatalf("listAllDisks: %v", err)
	}
	if _, err := c.CheckGPUQuotas(ctx); err != nil {
		t.Fatalf("CheckGPUQuotas: %v", err)
	}
	_ = c.listMachineTypesInZone(ctx, "us-central1-a")

	for path := range expectedByPath {
		if !seen[path] {
			t.Errorf("expected regression check to exercise GET %s", path)
		}
	}
}

func TestWave3ProjectionAndURLCompatibility(t *testing.T) {
	// #15: Cloud Billing catalog field mask must retain resourceFamily.
	if !strings.Contains(billingCatalogFields, "resourceFamily") {
		t.Fatalf("billingCatalogFields missing resourceFamily: %q", billingCatalogFields)
	}

	// #72: GetStatus projection must retain lastStartTimestamp, labels, and guestAccelerators.acceleratorCount.
	for _, want := range []string{"lastStartTimestamp", "labels", "guestAccelerators(acceleratorType,acceleratorCount)"} {
		if !strings.Contains(fieldsInstanceStatus, want) {
			t.Fatalf("fieldsInstanceStatus missing %q: %q", want, fieldsInstanceStatus)
		}
	}

	// #20: computeURL / computeURLWithQuery must accept aggregated/machineTypes,
	// aggregated/acceleratorTypes, and zones/<zone>/acceleratorTypes/<gpu>.
	c := &Client{Project: "demo-proj", Zone: "us-central1-a"}
	q := url.Values{"filter": {`name="g2-standard-4"`}, "returnPartialSuccess": {"true"}}
	if got, err := c.computeURLWithQuery(q, "projects", c.Project, "aggregated", "machineTypes"); err != nil || !strings.Contains(got, "/aggregated/machineTypes?") {
		t.Fatalf("aggregated/machineTypes failed: got=%q err=%v", got, err)
	}
	if got, err := c.computeURLWithQuery(q, "projects", c.Project, "aggregated", "acceleratorTypes"); err != nil || !strings.Contains(got, "/aggregated/acceleratorTypes?") {
		t.Fatalf("aggregated/acceleratorTypes failed: got=%q err=%v", got, err)
	}
	if got, err := c.computeURL("projects", c.Project, "zones", "us-central1-a", "acceleratorTypes", "nvidia-l4"); err != nil || !strings.HasSuffix(got, "/zones/us-central1-a/acceleratorTypes/nvidia-l4") {
		t.Fatalf("zones/.../acceleratorTypes/<gpu> failed: got=%q err=%v", got, err)
	}
}

func TestGetStatusEmptyZoneSingleFilteredRequest(t *testing.T) {
	origDir := billingCacheDir
	billingCacheDir = t.TempDir()
	t.Cleanup(func() { billingCacheDir = origDir })
	saveBillingCache(map[string]regionBillingRates{
		"us-central1": {
			Spot:     map[string]float64{"nvidia-l4": 0.25},
			OnDemand: map[string]float64{"nvidia-l4": 0.70},
		},
	})

	var (
		mu             sync.Mutex
		aggGETs        int
		zonalGETs      int
		gotFilter      string
		gotFields      string
		gotMaxResults  string
		returnNotFound bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/projects/demo-proj/aggregated/instances":
			aggGETs++
			gotFilter = r.URL.Query().Get("filter")
			gotFields = r.URL.Query().Get("fields")
			gotMaxResults = r.URL.Query().Get("maxResults")
			if returnNotFound {
				_, _ = w.Write([]byte(`{"items":{}}`))
				return
			}
			_, _ = w.Write([]byte(`{
				"items":{
					"zones/us-central1-a":{
						"instances":[{
							"name":"rig-1",
							"status":"RUNNING",
							"machineType":"https://compute.googleapis.com/compute/v1/projects/demo-proj/zones/us-central1-a/machineTypes/g2-standard-4",
							"lastStartTimestamp":"2026-01-01T00:05:00.000-08:00",
							"networkInterfaces":[{"networkIP":"10.128.0.2","accessConfigs":[{"natIP":"34.1.2.3","networkTier":"STANDARD"}]}],
							"guestAccelerators":[{"acceleratorType":"https://compute.googleapis.com/compute/v1/projects/demo-proj/zones/us-central1-a/acceleratorTypes/nvidia-l4","acceleratorCount":1}],
							"scheduling":{"provisioningModel":"SPOT","preemptible":true}
						}]
					}
				}
			}`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/projects/demo-proj/zones/") && strings.Contains(r.URL.Path, "/instances/"):
			zonalGETs++
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newTestServerClient(srv, "", "us-central1")
	ctx := context.Background()

	st, err := c.GetStatus(ctx, "rig-1")
	if err != nil {
		t.Fatalf("GetStatus: %v", err)
	}
	if aggGETs != 1 || zonalGETs != 0 {
		t.Fatalf("expected 1 aggregated GET and 0 zonal GETs, got agg=%d zonal=%d", aggGETs, zonalGETs)
	}
	if gotFilter != `name="rig-1"` || gotFields != fieldsAggregatedInstanceStatus || gotMaxResults != "500" {
		t.Fatalf("unexpected query: filter=%q fields=%q maxResults=%q", gotFilter, gotFields, gotMaxResults)
	}
	if c.Zone != "us-central1-a" {
		t.Fatalf("expected c.Zone mutated to us-central1-a, got %q", c.Zone)
	}
	if !st.Exists || st.Name != "rig-1" || st.Zone != "us-central1-a" || st.Status != "RUNNING" ||
		st.MachineType != "g2-standard-4" || st.GPUType != "nvidia-l4" || st.ExternalIP != "34.1.2.3" ||
		st.InternalIP != "10.128.0.2" || st.NetworkTier != "STANDARD" || !st.Spot || st.LastStartTime != "2026-01-01T08:05:00Z" {
		t.Fatalf("unexpected InstanceStatus: %+v", st)
	}

	// Missing instance returns NOT_FOUND in 1 aggregated GET and 0 zonal GETs.
	mu.Lock()
	aggGETs = 0
	zonalGETs = 0
	returnNotFound = true
	mu.Unlock()
	c.Zone = ""

	stMissing, err := c.GetStatus(ctx, "missing-vm")
	if err != nil {
		t.Fatalf("GetStatus missing: %v", err)
	}
	if aggGETs != 1 || zonalGETs != 0 {
		t.Fatalf("missing expected 1 aggregated GET and 0 zonal GETs, got agg=%d zonal=%d", aggGETs, zonalGETs)
	}
	if gotFilter != `name="missing-vm"` {
		t.Fatalf("missing filter = %q, want name=\"missing-vm\"", gotFilter)
	}
	if stMissing.Exists || stMissing.Status != "NOT_FOUND" || stMissing.Zone != "" {
		t.Fatalf("unexpected missing InstanceStatus: %+v", stMissing)
	}
}

func TestResizeDiskEmptyZoneSingleFilteredRequest(t *testing.T) {
	var (
		mu             sync.Mutex
		aggGETs        int
		zonalGETs      int
		resizePOSTs    int
		gotFilter      string
		gotFields      string
		gotMaxResults  string
		returnNotFound bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/projects/demo-proj/aggregated/disks":
			aggGETs++
			gotFilter = r.URL.Query().Get("filter")
			gotFields = r.URL.Query().Get("fields")
			gotMaxResults = r.URL.Query().Get("maxResults")
			if returnNotFound {
				_, _ = w.Write([]byte(`{"items":{}}`))
				return
			}
			_, _ = w.Write([]byte(`{
				"items":{
					"zones/us-central1-a":{
						"disks":[{"name":"rig-1-games","sizeGb":"200","status":"READY"}]
					}
				}
			}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/demo-proj/zones/us-central1-a/disks/rig-1-games":
			zonalGETs++
			w.WriteHeader(http.StatusInternalServerError)
		case r.Method == http.MethodPost && r.URL.Path == "/projects/demo-proj/zones/us-central1-a/disks/rig-1-games/resize":
			resizePOSTs++
			_, _ = w.Write([]byte(`{"name":"op-resize","status":"DONE"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/demo-proj/zones/us-central1-a/operations/op-resize":
			_, _ = w.Write([]byte(`{"name":"op-resize","status":"DONE"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newTestServerClient(srv, "", "us-central1")
	c.PollInterval = time.Millisecond
	ctx := context.Background()

	if err := c.ResizeDisk(ctx, "rig-1-games", 300); err != nil {
		t.Fatalf("ResizeDisk: %v", err)
	}
	if aggGETs != 1 || zonalGETs != 0 || resizePOSTs != 1 {
		t.Fatalf("expected 1 agg GET, 0 zonal GETs, 1 resize POST; got agg=%d zonal=%d post=%d", aggGETs, zonalGETs, resizePOSTs)
	}
	if gotFilter != `name="rig-1-games"` || gotFields != fieldsAggregatedDiskResize || gotMaxResults != "500" {
		t.Fatalf("unexpected query: filter=%q fields=%q maxResults=%q", gotFilter, gotFields, gotMaxResults)
	}
	if c.Zone != "us-central1-a" {
		t.Fatalf("expected c.Zone mutated to us-central1-a, got %q", c.Zone)
	}

	// Requesting the same size is a clean no-op without zonal GET or resize POST.
	mu.Lock()
	aggGETs = 0
	zonalGETs = 0
	resizePOSTs = 0
	mu.Unlock()
	c.Zone = ""

	if err := c.ResizeDisk(ctx, "rig-1-games", 200); err != nil {
		t.Fatalf("expected same-size no-op nil error, got %v", err)
	}
	if aggGETs != 1 || zonalGETs != 0 || resizePOSTs != 0 {
		t.Fatalf("same-size check expected 1 agg GET, 0 zonal GETs, 0 POSTs; got agg=%d zonal=%d post=%d", aggGETs, zonalGETs, resizePOSTs)
	}

	// Requesting < current size fails directly from aggregated sizeGb without zonal GET or resize POST.
	mu.Lock()
	aggGETs = 0
	zonalGETs = 0
	resizePOSTs = 0
	mu.Unlock()
	c.Zone = ""

	if err := c.ResizeDisk(ctx, "rig-1-games", 150); err == nil || !strings.Contains(err.Error(), "already 200 GB") {
		t.Fatalf("expected already-200-GB error, got %v", err)
	}
	if aggGETs != 1 || zonalGETs != 0 || resizePOSTs != 0 {
		t.Fatalf("shrink check expected 1 agg GET, 0 zonal GETs, 0 POSTs; got agg=%d zonal=%d post=%d", aggGETs, zonalGETs, resizePOSTs)
	}

	// Missing disk returns not found in project without zonal GET.
	mu.Lock()
	aggGETs = 0
	zonalGETs = 0
	returnNotFound = true
	mu.Unlock()
	c.Zone = ""

	if err := c.ResizeDisk(ctx, "missing-games", 300); err == nil || !strings.Contains(err.Error(), "not found in project") {
		t.Fatalf("expected not found in project error, got %v", err)
	}
	if aggGETs != 1 || zonalGETs != 0 {
		t.Fatalf("missing disk expected 1 agg GET, 0 zonal GETs; got agg=%d zonal=%d", aggGETs, zonalGETs)
	}
}

func TestZoneOnlyCallersFilteredMinimalProjections(t *testing.T) {
	type capturedQuery struct {
		path       string
		filter     string
		fields     string
		maxResults string
	}
	var (
		mu      sync.Mutex
		queries []capturedQuery
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if r.URL.Path == "/projects/demo-proj/aggregated/instances" || r.URL.Path == "/projects/demo-proj/aggregated/disks" {
			queries = append(queries, capturedQuery{
				path:       r.URL.Path,
				filter:     r.URL.Query().Get("filter"),
				fields:     r.URL.Query().Get("fields"),
				maxResults: r.URL.Query().Get("maxResults"),
			})
		}
		mu.Unlock()

		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/projects/demo-proj/aggregated/instances":
			_, _ = w.Write([]byte(`{"items":{"zones/us-central1-a":{"instances":[{"name":"rig-1"}]}}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/demo-proj/aggregated/disks":
			_, _ = w.Write([]byte(`{"items":{"zones/us-central1-a":{"disks":[{"name":"rig-1-games"}]}}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/demo-proj/zones":
			_, _ = w.Write([]byte(`{"items":[{"name":"us-central1-a"}]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/demo-proj/zones/us-central1-a/instances/rig-1/serialPort":
			_, _ = w.Write([]byte(`{"contents":"serial ok"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/demo-proj/regions/us-central1/resourcePolicies/rig-1-daily-stop":
			_, _ = w.Write([]byte(`{"name":"rig-1-daily-stop","instanceSchedulePolicy":{"timeZone":"UTC","vmStopSchedule":{"schedule":"0 4 * * *"}}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/projects/demo-proj/zones/us-central1-a/disks/rig-1-games":
			_, _ = w.Write([]byte(`{"name":"rig-1-games","status":"READY"}`))
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/projects/demo-proj/global/snapshots/"):
			_, _ = w.Write([]byte(`{"name":"rig-1-games-snap","status":"READY","diskSizeGb":"100"}`))
		case r.Method == http.MethodPost || r.Method == http.MethodDelete:
			_, _ = w.Write([]byte(`{"name":"op-1","status":"DONE"}`))
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/operations/"):
			_, _ = w.Write([]byte(`{"name":"op-1","status":"DONE"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newTestServerClient(srv, "", "us-central1")
	c.PollInterval = time.Millisecond
	ctx := context.Background()

	assertLastAgg := func(caller, wantPath, wantFilter, wantFields string) {
		t.Helper()
		mu.Lock()
		defer mu.Unlock()
		if len(queries) == 0 {
			t.Fatalf("%s: expected aggregated query, got none", caller)
		}
		got := queries[len(queries)-1]
		if got.path != wantPath || got.filter != wantFilter || got.fields != wantFields || got.maxResults != "500" {
			t.Fatalf("%s: got %+v, want path=%q filter=%q fields=%q maxResults=500", caller, got, wantPath, wantFilter, wantFields)
		}
	}

	c.Zone = ""
	if err := c.StartInstance(ctx, "rig-1"); err != nil {
		t.Fatalf("StartInstance: %v", err)
	}
	assertLastAgg("StartInstance", "/projects/demo-proj/aggregated/instances", `name="rig-1"`, fieldsAggregatedInstanceName)

	c.Zone = ""
	if err := c.StopInstance(ctx, "rig-1"); err != nil {
		t.Fatalf("StopInstance: %v", err)
	}
	assertLastAgg("StopInstance", "/projects/demo-proj/aggregated/instances", `name="rig-1"`, fieldsAggregatedInstanceName)

	c.Zone = ""
	if err := c.DeleteInstance(ctx, "rig-1"); err != nil {
		t.Fatalf("DeleteInstance: %v", err)
	}
	assertLastAgg("DeleteInstance", "/projects/demo-proj/aggregated/instances", `name="rig-1"`, fieldsAggregatedInstanceName)

	c.Zone = ""
	if out, err := c.GetSerialPortOutput(ctx, "rig-1"); err != nil || out != "serial ok" {
		t.Fatalf("GetSerialPortOutput: out=%q err=%v", out, err)
	}
	assertLastAgg("GetSerialPortOutput", "/projects/demo-proj/aggregated/instances", `name="rig-1"`, fieldsAggregatedInstanceName)

	c.Zone = ""
	if err := c.AttachDailyStopSchedule(ctx, "rig-1", "0 4 * * *", "UTC"); err != nil {
		t.Fatalf("AttachDailyStopSchedule: %v", err)
	}
	assertLastAgg("AttachDailyStopSchedule", "/projects/demo-proj/aggregated/instances", `name="rig-1"`, fieldsAggregatedInstanceName)

	c.Zone = ""
	if err := c.DeleteDisk(ctx, "rig-1-games"); err != nil {
		t.Fatalf("DeleteDisk: %v", err)
	}
	assertLastAgg("DeleteDisk", "/projects/demo-proj/aggregated/disks", `name="rig-1-games"`, fieldsAggregatedDiskName)

	c.Zone = ""
	if snap, err := c.CreateGamesSnapshot(ctx, "rig-1"); err != nil || snap == "" {
		t.Fatalf("CreateGamesSnapshot: snap=%q err=%v", snap, err)
	}
	assertLastAgg("CreateGamesSnapshot", "/projects/demo-proj/aggregated/disks", `name="rig-1-games"`, fieldsAggregatedDiskName)

	c.Zone = ""
	if z, err := c.ResolveInstanceZone(ctx, "rig-1"); err != nil || z != "us-central1-a" {
		t.Fatalf("ResolveInstanceZone: z=%q err=%v", z, err)
	}
	assertLastAgg("ResolveInstanceZone", "/projects/demo-proj/aggregated/instances", `name="rig-1"`, fieldsAggregatedInstanceName)

	c.Zone = ""
	if z, err := c.ResolveDiskZone(ctx, "rig-1-games"); err != nil || z != "us-central1-a" {
		t.Fatalf("ResolveDiskZone: z=%q err=%v", z, err)
	}
	assertLastAgg("ResolveDiskZone", "/projects/demo-proj/aggregated/disks", `name="rig-1-games"`, fieldsAggregatedDiskName)

	c.Zone = ""
	if _, diskZone, err := c.ResolveCandidateZones(ctx, "rig-1", "", ""); err != nil || diskZone != "us-central1-a" {
		t.Fatalf("ResolveCandidateZones: diskZone=%q err=%v", diskZone, err)
	}
	assertLastAgg("ResolveCandidateZones", "/projects/demo-proj/aggregated/disks", `name="rig-1-games"`, fieldsAggregatedDiskName)
}

func buildFullInstanceFixture() []byte {
	bootstrapScript := strings.Repeat("# bootstrap line setting up GPU drivers, sunshine, and tailscale\n", 200) // ~13 KB
	payload := map[string]any{
		"kind":               "compute#instance",
		"id":                 "1234567890123456789",
		"creationTimestamp":  "2026-01-01T00:00:00.000-08:00",
		"lastStartTimestamp": "2026-01-01T00:05:00.000-08:00",
		"name":               "rig-1",
		"status":             "RUNNING",
		"machineType":        "https://compute.googleapis.com/compute/v1/projects/demo-proj/zones/us-central1-a/machineTypes/g2-standard-4",
		"networkInterfaces": []map[string]any{
			{
				"network":   "https://compute.googleapis.com/compute/v1/projects/demo-proj/global/networks/default",
				"networkIP": "10.128.0.2",
				"accessConfigs": []map[string]any{
					{"type": "ONE_TO_ONE_NAT", "name": "External NAT", "natIP": "34.1.2.3", "networkTier": "STANDARD"},
				},
			},
		},
		"guestAccelerators": []map[string]any{
			{"acceleratorType": "https://compute.googleapis.com/compute/v1/projects/demo-proj/zones/us-central1-a/acceleratorTypes/nvidia-l4", "acceleratorCount": 1},
		},
		"scheduling": map[string]any{
			"onHostMaintenance": "TERMINATE",
			"automaticRestart":  false,
			"preemptible":       true,
			"provisioningModel": "SPOT",
		},
		"metadata": map[string]any{
			"kind":        "compute#metadata",
			"fingerprint": "abcdef123456",
			"items": []map[string]string{
				{"key": "startup-script", "value": bootstrapScript},
			},
		},
		"disks": []map[string]any{
			{"type": "PERSISTENT", "mode": "READ_WRITE", "source": "projects/demo-proj/zones/us-central1-a/disks/rig-1", "boot": true, "autoDelete": true},
		},
	}
	b, _ := json.Marshal(payload)
	return b
}

func buildProjectedInstanceFixture() []byte {
	return []byte(`{"name":"rig-1","status":"RUNNING","machineType":"https://compute.googleapis.com/compute/v1/projects/demo-proj/zones/us-central1-a/machineTypes/g2-standard-4","lastStartTimestamp":"2026-01-01T00:05:00.000-08:00","networkInterfaces":[{"networkIP":"10.128.0.2","accessConfigs":[{"natIP":"34.1.2.3","networkTier":"STANDARD"}]}],"guestAccelerators":[{"acceleratorType":"https://compute.googleapis.com/compute/v1/projects/demo-proj/zones/us-central1-a/acceleratorTypes/nvidia-l4","acceleratorCount":1}],"scheduling":{"provisioningModel":"SPOT","preemptible":true}}`)
}

func buildFullAggregatedInstancesFixture() []byte {
	items := make(map[string]any, 116)
	for i := 0; i < 115; i++ {
		zone := fmt.Sprintf("zones/region-%d-a", i)
		items[zone] = map[string]any{
			"warning": map[string]any{
				"code":    "NO_RESULTS_ON_PAGE",
				"message": fmt.Sprintf("There are no results for scope '%s' on this page.", zone),
				"data":    []map[string]string{{"key": "scope", "value": zone}},
			},
		}
	}
	var fullInst map[string]any
	_ = json.Unmarshal(buildFullInstanceFixture(), &fullInst)
	items["zones/us-central1-a"] = map[string]any{
		"instances": []any{fullInst},
	}
	b, _ := json.Marshal(map[string]any{
		"kind":     "compute#instanceAggregatedList",
		"id":       "projects/demo-proj/aggregated/instances",
		"selfLink": "https://compute.googleapis.com/compute/v1/projects/demo-proj/aggregated/instances",
		"items":    items,
	})
	return b
}

func buildProjectedAggregatedInstancesFixture() []byte {
	return []byte(`{"items":{"zones/us-central1-a":{"instances":[{"name":"rig-1","status":"RUNNING","machineType":"https://compute.googleapis.com/compute/v1/projects/demo-proj/zones/us-central1-a/machineTypes/g2-standard-4","networkInterfaces":[{"accessConfigs":[{"natIP":"34.1.2.3"}]}],"guestAccelerators":[{"acceleratorType":"https://compute.googleapis.com/compute/v1/projects/demo-proj/zones/us-central1-a/acceleratorTypes/nvidia-l4"}],"scheduling":{"provisioningModel":"SPOT","preemptible":true}}]}}}`)
}

func BenchmarkDecodeGetStatus(b *testing.B) {
	full := buildFullInstanceFixture()
	proj := buildProjectedInstanceFixture()

	b.Run("Unprojected_Buffered", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(full)))
		for i := 0; i < b.N; i++ {
			raw, err := io.ReadAll(io.LimitReader(bytes.NewReader(full), maxGCPResponseBytes))
			if err != nil {
				b.Fatal(err)
			}
			var inst gceInstanceResp
			if err := json.Unmarshal(raw, &inst); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("Projected_Streamed", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(proj)))
		for i := 0; i < b.N; i++ {
			var inst gceInstanceResp
			if err := json.NewDecoder(io.LimitReader(bytes.NewReader(proj), maxGCPResponseBytes)).Decode(&inst); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkDecodeAggregatedInstances(b *testing.B) {
	full := buildFullAggregatedInstancesFixture()
	proj := buildProjectedAggregatedInstancesFixture()

	type aggResp struct {
		Items map[string]struct {
			Instances []gceInstanceResp `json:"instances"`
		} `json:"items"`
	}

	b.Run("Unprojected_Buffered", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(full)))
		for i := 0; i < b.N; i++ {
			raw, err := io.ReadAll(io.LimitReader(bytes.NewReader(full), maxGCPResponseBytes))
			if err != nil {
				b.Fatal(err)
			}
			var resp aggResp
			if err := json.Unmarshal(raw, &resp); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("Projected_Streamed", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(int64(len(proj)))
		for i := 0; i < b.N; i++ {
			var resp aggResp
			if err := json.NewDecoder(io.LimitReader(bytes.NewReader(proj), maxGCPResponseBytes)).Decode(&resp); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func buildMockAggregatedInstancesPayload(totalVMs int, targetName string, filtered bool) []byte {
	targetInst := map[string]any{
		"name":               targetName,
		"status":             "RUNNING",
		"machineType":        "https://compute.googleapis.com/compute/v1/projects/demo-proj/zones/us-central1-a/machineTypes/g2-standard-4",
		"lastStartTimestamp": "2026-01-01T00:05:00.000-08:00",
		"networkInterfaces": []map[string]any{
			{
				"networkIP": "10.128.0.2",
				"accessConfigs": []map[string]any{
					{"natIP": "34.1.2.3", "networkTier": "STANDARD"},
				},
			},
		},
		"guestAccelerators": []map[string]any{
			{"acceleratorType": "https://compute.googleapis.com/compute/v1/projects/demo-proj/zones/us-central1-a/acceleratorTypes/nvidia-l4", "acceleratorCount": 1},
		},
		"scheduling": map[string]any{
			"provisioningModel": "SPOT",
			"preemptible":       true,
		},
	}

	items := make(map[string]any)
	if filtered {
		items["zones/us-central1-a"] = map[string]any{
			"instances": []any{targetInst},
		}
	} else {
		zoneBuckets := make(map[string][]any)
		zoneBuckets["zones/us-central1-a"] = append(zoneBuckets["zones/us-central1-a"], targetInst)
		for i := 1; i < totalVMs; i++ {
			z := fmt.Sprintf("zones/us-central1-%c", 'a'+(i%4))
			zoneBuckets[z] = append(zoneBuckets[z], map[string]any{
				"name":        fmt.Sprintf("other-vm-%04d", i),
				"status":      "TERMINATED",
				"machineType": "https://compute.googleapis.com/compute/v1/projects/demo-proj/" + z + "/machineTypes/n2-standard-8",
				"networkInterfaces": []map[string]any{
					{
						"networkIP": fmt.Sprintf("10.128.%d.%d", i/250, (i%250)+1),
						"accessConfigs": []map[string]any{
							{"natIP": fmt.Sprintf("34.1.%d.%d", i/250, (i%250)+1), "networkTier": "STANDARD"},
						},
					},
				},
				"guestAccelerators": []map[string]any{
					{"acceleratorType": "https://compute.googleapis.com/compute/v1/projects/demo-proj/" + z + "/acceleratorTypes/nvidia-l4", "acceleratorCount": 1},
				},
				"scheduling": map[string]any{
					"provisioningModel": "SPOT",
					"preemptible":       true,
				},
			})
		}
		for z, list := range zoneBuckets {
			items[z] = map[string]any{"instances": list}
		}
	}
	b, _ := json.Marshal(map[string]any{"items": items})
	return b
}

func buildMockAggregatedDisksPayload(totalDisks int, targetName string, filtered bool) []byte {
	targetDisk := map[string]any{
		"name":   targetName,
		"sizeGb": "200",
	}
	items := make(map[string]any)
	if filtered {
		items["zones/us-central1-a"] = map[string]any{
			"disks": []any{targetDisk},
		}
	} else {
		zoneBuckets := make(map[string][]any)
		zoneBuckets["zones/us-central1-a"] = append(zoneBuckets["zones/us-central1-a"], map[string]any{
			"name":   targetName,
			"sizeGb": "200",
			"type":   "zones/us-central1-a/diskTypes/pd-balanced",
			"status": "READY",
			"users":  []string{"zones/us-central1-a/instances/rig-1"},
		})
		for i := 1; i < totalDisks; i++ {
			z := fmt.Sprintf("zones/us-central1-%c", 'a'+(i%4))
			zoneBuckets[z] = append(zoneBuckets[z], map[string]any{
				"name":   fmt.Sprintf("other-disk-%04d", i),
				"sizeGb": "500",
				"type":   z + "/diskTypes/pd-balanced",
				"status": "READY",
				"users":  []string{fmt.Sprintf("%s/instances/other-vm-%04d", z, i)},
			})
		}
		for z, list := range zoneBuckets {
			items[z] = map[string]any{"disks": list}
		}
	}
	b, _ := json.Marshal(map[string]any{"items": items})
	return b
}

func BenchmarkGetStatusEmptyZone(b *testing.B) {
	origDir := billingCacheDir
	billingCacheDir = b.TempDir()
	b.Cleanup(func() { billingCacheDir = origDir })
	saveBillingCache(map[string]regionBillingRates{
		"us-central1": {
			Spot:     map[string]float64{"nvidia-l4": 0.25},
			OnDemand: map[string]float64{"nvidia-l4": 0.70},
		},
	})

	for _, totalVMs := range []int{100, 500} {
		b.Run(fmt.Sprintf("%d_VMs", totalVMs), func(b *testing.B) {
			unfilteredBody := buildMockAggregatedInstancesPayload(totalVMs, "rig-1", false)
			filteredBody := buildMockAggregatedInstancesPayload(totalVMs, "rig-1", true)
			zonalBody := buildProjectedInstanceFixture()

			var mu sync.Mutex
			var totalGETs int64
			var totalBytes int64

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body []byte
				switch r.URL.Path {
				case "/projects/demo-proj/aggregated/instances":
					if r.URL.Query().Get("filter") == `name="rig-1"` {
						body = filteredBody
					} else {
						body = unfilteredBody
					}
				case "/projects/demo-proj/zones/us-central1-a/instances/rig-1":
					body = zonalBody
				default:
					w.WriteHeader(http.StatusNotFound)
					return
				}
				mu.Lock()
				if r.Method == http.MethodGet {
					totalGETs++
				}
				totalBytes += int64(len(body))
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(body)
			}))
			defer srv.Close()

			c := newTestServerClient(srv, "", "us-central1")
			ctx := context.Background()

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				c.Zone = ""
				st, err := c.GetStatus(ctx, "rig-1")
				if err != nil || !st.Exists || st.Zone != "us-central1-a" {
					b.Fatalf("GetStatus: st=%+v err=%v", st, err)
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(totalGETs)/float64(b.N), "gets/op")
			b.ReportMetric(float64(totalBytes)/float64(b.N), "resp-bytes/op")
		})
	}
}

func BenchmarkResizeDiskEmptyZone(b *testing.B) {
	for _, totalDisks := range []int{100, 500} {
		b.Run(fmt.Sprintf("%d_Disks", totalDisks), func(b *testing.B) {
			unfilteredBody := buildMockAggregatedDisksPayload(totalDisks, "rig-1-games", false)
			filteredBody := buildMockAggregatedDisksPayload(totalDisks, "rig-1-games", true)
			zonalBody := []byte(`{"sizeGb":"200"}`)
			opDone := []byte(`{"name":"op-resize","status":"DONE"}`)

			var mu sync.Mutex
			var totalGETs int64
			var totalLookupBytes int64

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var body []byte
				isLookupGET := false
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/projects/demo-proj/aggregated/disks":
					isLookupGET = true
					if r.URL.Query().Get("filter") == `name="rig-1-games"` {
						body = filteredBody
					} else {
						body = unfilteredBody
					}
				case r.Method == http.MethodGet && r.URL.Path == "/projects/demo-proj/zones/us-central1-a/disks/rig-1-games":
					isLookupGET = true
					body = zonalBody
				case r.Method == http.MethodPost && r.URL.Path == "/projects/demo-proj/zones/us-central1-a/disks/rig-1-games/resize":
					body = opDone
				case r.Method == http.MethodGet && r.URL.Path == "/projects/demo-proj/zones/us-central1-a/operations/op-resize":
					body = opDone
				default:
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if isLookupGET {
					mu.Lock()
					totalGETs++
					totalLookupBytes += int64(len(body))
					mu.Unlock()
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write(body)
			}))
			defer srv.Close()

			c := newTestServerClient(srv, "", "us-central1")
			c.PollInterval = time.Microsecond
			ctx := context.Background()

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				c.Zone = ""
				if err := c.ResizeDisk(ctx, "rig-1-games", 300); err != nil {
					b.Fatalf("ResizeDisk: %v", err)
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(totalGETs)/float64(b.N), "lookup-gets/op")
			b.ReportMetric(float64(totalLookupBytes)/float64(b.N), "resp-bytes/op")
		})
	}
}
