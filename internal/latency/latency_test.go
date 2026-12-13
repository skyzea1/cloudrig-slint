package latency

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestMedianInt(t *testing.T) {
	cases := []struct {
		in   []int
		want int
	}{
		{[]int{40, 10, 25}, 25},
		{[]int{10, 20}, 15},
		{[]int{42}, 42},
		{[]int{}, 0},
	}
	for _, tc := range cases {
		if got := MedianInt(tc.in); got != tc.want {
			t.Fatalf("MedianInt(%v) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestEndpointForRegion(t *testing.T) {
	gcpEp, err := EndpointForRegion("gcp", "asia-southeast1")
	if err != nil || gcpEp != "compute.asia-southeast1.rep.googleapis.com:443" {
		t.Fatalf("unexpected GCP endpoint: %q, err=%v", gcpEp, err)
	}
	awsEp, err := EndpointForRegion("aws", "ap-southeast-1")
	if err != nil || awsEp != "ec2.ap-southeast-1.amazonaws.com:443" {
		t.Fatalf("unexpected AWS endpoint: %q, err=%v", awsEp, err)
	}
	if _, err := EndpointForRegion("azure", "eastus"); err == nil {
		t.Fatal("expected error for unsupported provider")
	}
}

func TestMeasureSortingMedianAndUnreachable(t *testing.T) {
	delays := map[string][]time.Duration{
		"compute.us-west1.rep.googleapis.com:443":        {45 * time.Millisecond, 50 * time.Millisecond, 55 * time.Millisecond},
		"compute.asia-southeast1.rep.googleapis.com:443": {12 * time.Millisecond, 15 * time.Millisecond, 18 * time.Millisecond},
		"compute.europe-west1.rep.googleapis.com:443":    {30 * time.Millisecond, 32 * time.Millisecond, 34 * time.Millisecond},
	}
	callCounts := &syncMap{m: make(map[string]int)}

	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		seq, ok := delays[addr]
		if !ok {
			return nil, errors.New("connection timed out")
		}
		idx := callCounts.inc(addr) - 1
		if idx >= len(seq) {
			idx = len(seq) - 1
		}
		select {
		case <-time.After(seq[idx]):
			return nil, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	rep, err := Measure(context.Background(), Options{
		Provider:       "gcp",
		Regions:        []string{"us-west1", "me-central1", "asia-southeast1", "africa-south1", "europe-west1"},
		Samples:        3,
		SampleTimeout:  500 * time.Millisecond,
		OverallTimeout: 3 * time.Second,
		MaxConcurrency: 12,
		Dial:           dial,
	})
	if err != nil {
		t.Fatalf("Measure error: %v", err)
	}
	if rep.Provider != "gcp" {
		t.Fatalf("provider = %q, want gcp", rep.Provider)
	}
	if rep.RecommendedRegion != "asia-southeast1" {
		t.Fatalf("recommended_region = %q, want asia-southeast1", rep.RecommendedRegion)
	}
	if len(rep.Regions) != 5 {
		t.Fatalf("len(regions) = %d, want 5", len(rep.Regions))
	}

	// Expected order: reachable by median RTT ascending, then unreachable alphabetically.
	wantOrder := []string{"asia-southeast1", "europe-west1", "us-west1", "africa-south1", "me-central1"}
	for i, want := range wantOrder {
		if rep.Regions[i].Region != want {
			t.Fatalf("regions[%d] = %q, want %q (full=%+v)", i, rep.Regions[i].Region, want, rep.Regions)
		}
	}
	if !rep.Regions[0].Reachable || !rep.Regions[1].Reachable || !rep.Regions[2].Reachable {
		t.Fatal("expected first 3 regions to be reachable")
	}
	if rep.Regions[3].Reachable || rep.Regions[4].Reachable {
		t.Fatal("expected last 2 regions to be unreachable")
	}

	// Verify JSON serialization round-trip.
	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("json.Marshal error: %v", err)
	}
	if !strings.Contains(string(raw), `"recommended_region":"asia-southeast1"`) {
		t.Fatalf("unexpected JSON: %s", string(raw))
	}

	table := FormatTable(rep)
	if !strings.Contains(table, "OK (Best)") || !strings.Contains(table, "Timeout") {
		t.Fatalf("unexpected table output:\n%s", table)
	}
}

func TestMeasureConcurrencyBound(t *testing.T) {
	var inFlight atomic.Int32
	var maxSeen atomic.Int32

	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		cur := inFlight.Add(1)
		for {
			prev := maxSeen.Load()
			if cur <= prev || maxSeen.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
		inFlight.Add(-1)
		return nil, nil
	}

	rep, err := Measure(context.Background(), Options{
		Provider:       "aws",
		Samples:        1,
		SampleTimeout:  500 * time.Millisecond,
		OverallTimeout: 5 * time.Second,
		MaxConcurrency: 12,
		Dial:           dial,
	})
	if err != nil {
		t.Fatalf("Measure error: %v", err)
	}
	if len(rep.Regions) != len(defaultAWSRegions) {
		t.Fatalf("got %d regions, want %d", len(rep.Regions), len(defaultAWSRegions))
	}
	if maxSeen.Load() > 12 {
		t.Fatalf("max concurrent probes = %d, exceeded cap 12", maxSeen.Load())
	}
}

func TestMeasureLocalTCPListener(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	d := &net.Dialer{Timeout: 500 * time.Millisecond}
	rep, err := Measure(context.Background(), Options{
		Provider:       "gcp",
		Regions:        []string{"us-central1"},
		Samples:        3,
		SampleTimeout:  500 * time.Millisecond,
		OverallTimeout: 2 * time.Second,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return d.DialContext(ctx, network, ln.Addr().String())
		},
	})
	if err != nil {
		t.Fatalf("Measure error: %v", err)
	}
	if len(rep.Regions) != 1 || !rep.Regions[0].Reachable {
		t.Fatalf("expected reachable local listener, got %+v", rep.Regions)
	}
	if len(rep.Regions[0].SamplesMs) != 3 {
		t.Fatalf("expected 3 samples, got %v", rep.Regions[0].SamplesMs)
	}
}

type syncMap struct {
	mu sync.Mutex
	m  map[string]int
}

func (s *syncMap) inc(k string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[k]++
	return s.m[k]
}
