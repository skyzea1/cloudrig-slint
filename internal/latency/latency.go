// Package latency measures TCP round-trip latency from the local machine to
// public regional GCP and AWS HTTPS endpoints (port 443) using only the Go
// standard library. No cloud credentials or ICMP packets are required.
package latency

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultSamples is the number of TCP handshake probes per region.
	DefaultSamples = 3
	// DefaultSampleTimeout caps each individual TCP dial attempt.
	DefaultSampleTimeout = 1500 * time.Millisecond
	// DefaultOverallTimeout caps the entire regional sweep.
	DefaultOverallTimeout = 5 * time.Second
	// DefaultMaxConcurrency bounds the number of concurrent regional probes.
	DefaultMaxConcurrency = 12
)

// DialFunc matches (*net.Dialer).DialContext for dependency injection in tests.
type DialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// Options configures a regional latency sweep.
type Options struct {
	Provider       string
	Regions        []string
	Samples        int
	SampleTimeout  time.Duration
	OverallTimeout time.Duration
	MaxConcurrency int
	Dial           DialFunc
}

// RegionResult stores the measured TCP round-trip latency for one cloud region.
type RegionResult struct {
	Region    string `json:"region"`
	Endpoint  string `json:"endpoint"`
	Reachable bool   `json:"reachable"`
	MedianMs  int    `json:"median_ms"`
	SamplesMs []int  `json:"samples_ms,omitempty"`
	Error     string `json:"error,omitempty"`
}

// Report is the structured output of a regional latency sweep.
type Report struct {
	Provider          string         `json:"provider"`
	RecommendedRegion string         `json:"recommended_region"`
	RecommendedMs     int            `json:"recommended_ms"`
	MeasuredAt        string         `json:"measured_at"`
	DurationMs        int            `json:"duration_ms"`
	Regions           []RegionResult `json:"regions"`
}

var defaultGCPRegions = []string{
	"asia-southeast1",
	"asia-southeast2",
	"asia-east1",
	"asia-east2",
	"asia-northeast1",
	"asia-northeast2",
	"asia-northeast3",
	"asia-south1",
	"asia-south2",
	"australia-southeast1",
	"australia-southeast2",
	"us-west1",
	"us-west2",
	"us-west3",
	"us-west4",
	"us-central1",
	"us-east1",
	"us-east4",
	"us-east5",
	"us-south1",
	"northamerica-northeast1",
	"northamerica-northeast2",
	"southamerica-east1",
	"europe-west1",
	"europe-west2",
	"europe-west3",
	"europe-west4",
	"europe-west6",
	"europe-west8",
	"europe-west9",
	"europe-north1",
	"europe-central2",
	"me-west1",
	"me-central1",
	"me-central2",
	"africa-south1",
}

var defaultAWSRegions = []string{
	"ap-southeast-1",
	"ap-southeast-2",
	"ap-southeast-3",
	"ap-southeast-4",
	"ap-southeast-5",
	"ap-east-1",
	"ap-northeast-1",
	"ap-northeast-2",
	"ap-northeast-3",
	"ap-south-1",
	"ap-south-2",
	"us-east-1",
	"us-east-2",
	"us-west-1",
	"us-west-2",
	"ca-central-1",
	"ca-west-1",
	"sa-east-1",
	"eu-west-1",
	"eu-west-2",
	"eu-west-3",
	"eu-central-1",
	"eu-central-2",
	"eu-north-1",
	"eu-south-1",
	"eu-south-2",
	"me-south-1",
	"me-central-1",
	"il-central-1",
	"af-south-1",
}

// DefaultRegions returns a copy of the built-in region list for the given provider.
func DefaultRegions(provider string) ([]string, error) {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "gcp":
		out := make([]string, len(defaultGCPRegions))
		copy(out, defaultGCPRegions)
		return out, nil
	case "aws":
		out := make([]string, len(defaultAWSRegions))
		copy(out, defaultAWSRegions)
		return out, nil
	default:
		return nil, fmt.Errorf("unsupported provider %q (expected gcp or aws)", provider)
	}
}

// EndpointForRegion returns the public regional HTTPS endpoint (host:443) for a cloud region.
func EndpointForRegion(provider, region string) (string, error) {
	r := strings.TrimSpace(region)
	if r == "" {
		return "", errors.New("empty region")
	}
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "gcp":
		return net.JoinHostPort(fmt.Sprintf("compute.%s.rep.googleapis.com", r), "443"), nil
	case "aws":
		return net.JoinHostPort(fmt.Sprintf("ec2.%s.amazonaws.com", r), "443"), nil
	default:
		return "", fmt.Errorf("unsupported provider %q (expected gcp or aws)", provider)
	}
}

// MedianInt returns the median of a non-empty integer slice.
func MedianInt(values []int) int {
	if len(values) == 0 {
		return 0
	}
	cp := make([]int, len(values))
	copy(cp, values)
	slices.Sort(cp)
	mid := len(cp) / 2
	if len(cp)%2 == 1 {
		return cp[mid]
	}
	return (cp[mid-1] + cp[mid]) / 2
}

// Measure concurrently probes all target regions for the given provider and returns
// a sorted Report with median RTT per region and the lowest-latency recommendation.
func Measure(ctx context.Context, opts Options) (*Report, error) {
	provider := strings.ToLower(strings.TrimSpace(opts.Provider))
	if provider != "gcp" && provider != "aws" {
		return nil, fmt.Errorf("unsupported provider %q (expected gcp or aws)", opts.Provider)
	}

	regions, err := normalizeRegions(provider, opts.Regions)
	if err != nil {
		return nil, err
	}

	samples := opts.Samples
	if samples <= 0 {
		samples = DefaultSamples
	}
	sampleTimeout := opts.SampleTimeout
	if sampleTimeout <= 0 {
		sampleTimeout = DefaultSampleTimeout
	}
	overallTimeout := opts.OverallTimeout
	if overallTimeout <= 0 {
		overallTimeout = DefaultOverallTimeout
	}
	maxConc := opts.MaxConcurrency
	if maxConc <= 0 {
		maxConc = DefaultMaxConcurrency
	}
	if maxConc > len(regions) && len(regions) > 0 {
		maxConc = len(regions)
	}

	dial := opts.Dial
	if dial == nil {
		d := &net.Dialer{Timeout: sampleTimeout}
		dial = d.DialContext
	}

	sweepCtx, cancel := context.WithTimeout(ctx, overallTimeout)
	defer cancel()

	started := time.Now()
	results := make([]RegionResult, len(regions))

	jobs := make(chan int, len(regions))
	for i := range regions {
		jobs <- i
	}
	close(jobs)

	var wg sync.WaitGroup
	for w := 0; w < maxConc; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range jobs {
				region := regions[idx]
				endpoint, epErr := EndpointForRegion(provider, region)
				if epErr != nil {
					results[idx] = RegionResult{
						Region:    region,
						Reachable: false,
						Error:     epErr.Error(),
					}
					continue
				}
				results[idx] = probeRegion(sweepCtx, region, endpoint, samples, sampleTimeout, dial)
			}
		}()
	}
	wg.Wait()

	slices.SortFunc(results, func(a, b RegionResult) int {
		if a.Reachable != b.Reachable {
			if a.Reachable {
				return -1
			}
			return 1
		}
		if a.Reachable && a.MedianMs != b.MedianMs {
			if a.MedianMs < b.MedianMs {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Region, b.Region)
	})

	rep := &Report{
		Provider:   provider,
		MeasuredAt: time.Now().UTC().Format(time.RFC3339),
		DurationMs: int(time.Since(started).Milliseconds()),
		Regions:    results,
	}
	for _, r := range results {
		if r.Reachable {
			rep.RecommendedRegion = r.Region
			rep.RecommendedMs = r.MedianMs
			break
		}
	}
	return rep, nil
}

func normalizeRegions(provider string, custom []string) ([]string, error) {
	if len(custom) == 0 {
		return DefaultRegions(provider)
	}
	seen := make(map[string]struct{}, len(custom))
	out := make([]string, 0, len(custom))
	for _, raw := range custom {
		r := strings.TrimSpace(raw)
		if r == "" {
			continue
		}
		if _, ok := seen[r]; ok {
			continue
		}
		seen[r] = struct{}{}
		out = append(out, r)
	}
	if len(out) == 0 {
		return DefaultRegions(provider)
	}
	return out, nil
}

func probeRegion(
	ctx context.Context,
	region string,
	endpoint string,
	samples int,
	sampleTimeout time.Duration,
	dial DialFunc,
) RegionResult {
	res := RegionResult{
		Region:   region,
		Endpoint: endpoint,
	}
	var measured []int
	var lastErr error

	for i := 0; i < samples; i++ {
		if ctx.Err() != nil {
			if lastErr == nil {
				lastErr = ctx.Err()
			}
			break
		}
		sampleCtx, cancel := context.WithTimeout(ctx, sampleTimeout)
		start := time.Now()
		conn, err := dial(sampleCtx, "tcp", endpoint)
		elapsed := time.Since(start)
		cancel()
		if err != nil {
			lastErr = err
			if len(measured) == 0 && isTimeoutError(err) {
				break
			}
			continue
		}
		if conn != nil {
			_ = conn.Close()
		}
		ms := int(elapsed.Milliseconds())
		measured = append(measured, ms)
	}

	if len(measured) > 0 {
		res.Reachable = true
		res.SamplesMs = measured
		res.MedianMs = MedianInt(measured)
		return res
	}

	res.Reachable = false
	if lastErr != nil {
		res.Error = lastErr.Error()
	} else {
		res.Error = "timeout"
	}
	return res
}

func isTimeoutError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

// FormatTable renders a human-readable plain-text latency table.
func FormatTable(rep *Report) string {
	if rep == nil {
		return ""
	}
	var b strings.Builder
	rec := "none"
	if rep.RecommendedRegion != "" {
		rec = fmt.Sprintf("%s (%d ms)", rep.RecommendedRegion, rep.RecommendedMs)
	}
	fmt.Fprintf(&b, "Provider: %s | Recommended: %s | Elapsed: %d ms\n\n",
		strings.ToUpper(rep.Provider), rec, rep.DurationMs)
	fmt.Fprintf(&b, "%-26s %-10s %s\n", "REGION", "MEDIAN RTT", "STATUS")
	for _, r := range rep.Regions {
		if r.Reachable {
			status := "OK"
			if r.Region == rep.RecommendedRegion {
				status = "OK (Best)"
			}
			fmt.Fprintf(&b, "%-26s %-10s %s\n", r.Region, fmt.Sprintf("%d ms", r.MedianMs), status)
		} else {
			fmt.Fprintf(&b, "%-26s %-10s %s\n", r.Region, "Timeout", "UNREACHABLE")
		}
	}
	return b.String()
}
