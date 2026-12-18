package aws

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/fx"
	"github.com/skyzea1/cloudrig-slint/internal/ledger"
)

const awsSpotCacheTTL = time.Hour

// MachineOption describes an AWS GPU instance type discovered live with Spot and On-Demand pricing.
type MachineOption struct {
	MachineType     string  `json:"machine_type"`
	GPULabel        string  `json:"gpu_label"`
	GPUCount        int     `json:"gpu_count,omitempty"`
	VCPU            int     `json:"vcpu,omitempty"`
	RAMGB           int     `json:"ram_gb,omitempty"`
	EstSpotHour     float64 `json:"est_spot_usd_per_hour"`
	EstOnDemandHour float64 `json:"est_ondemand_usd_per_hour,omitempty"`
	LivePrice       bool    `json:"live_price"`
	InRegion        bool    `json:"in_region,omitempty"`
}

// VMInfo summarizes an existing EC2 instance in the selected region.
type VMInfo struct {
	Name        string `json:"name"`
	InstanceID  string `json:"instance_id"`
	Status      string `json:"status"`
	MachineType string `json:"machine_type"`
	ExternalIP  string `json:"external_ip,omitempty"`
	Spot        bool   `json:"spot"`
}

// DiskInfo summarizes an existing EBS volume.
type DiskInfo struct {
	Name       string `json:"name"`
	Zone       string `json:"zone,omitempty"`
	SizeGB     string `json:"size_gb"`
	Type       string `json:"type"`
	Status     string `json:"status"`
	AttachedTo string `json:"attached_to,omitempty"`
}

// DiscoveryResult holds live AWS account metadata for GUI dropdown selectors.
type DiscoveryResult struct {
	Provider   string          `json:"provider"`
	SyncStatus string          `json:"sync_status"` // "ok" | "partial" | "failed"
	FatalError string          `json:"fatal_error,omitempty"`
	Regions    []string        `json:"regions"`
	Presets    []MachineOption `json:"presets"`
	Instances  []VMInfo        `json:"instances"`
	Disks      []DiskInfo      `json:"disks"`
	Snapshots  []SnapshotInfo  `json:"snapshots,omitempty"`
	USDToMYR   float64         `json:"usd_to_myr,omitempty"`
	FXFallback bool            `json:"fx_fallback,omitempty"`
	Warnings   []string        `json:"warnings,omitempty"`
}

var (
	fetchUSDToMYRFunc       func(context.Context, *http.Client) float64
	fetchUSDToMYRStatusFunc = fx.FetchUSDToMYRWithStatus
)

// Discover fetches live AWS regions, dynamically offered GPU instance types,
// live Spot prices, EC2 instances, and EBS volumes.
func Discover(ctx context.Context, env *config.Env) *DiscoveryResult {
	region := cmp.Or(strings.TrimSpace(env.Get("AWS_REGION")), "ap-southeast-1")
	res := &DiscoveryResult{
		Provider: "aws",
	}

	// Run FX rate, enabled regions, GPU preset discovery, instance listing,
	// and volume listing concurrently in Stage 1.
	discoverCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		fxRate      float64
		fxFallback  bool
		rawReg      []byte
		regErr      error
		livePresets []MachineOption
		gpuWarnings []string
		instances   []VMInfo
		instErr     error
		disks       []DiskInfo
		volErr      error
		snapshots   []SnapshotInfo
		wg          sync.WaitGroup
	)
	wg.Add(6)
	go func() {
		defer wg.Done()
		if fetchUSDToMYRFunc != nil {
			fxRate = fetchUSDToMYRFunc(ctx, nil)
		} else {
			fxRate, fxFallback = fetchUSDToMYRStatusFunc(ctx, nil)
		}
	}()
	go func() {
		defer wg.Done()
		rawReg, regErr = runAWSFunc(discoverCtx, region, "ec2", "describe-regions")
		if regErr != nil {
			cancel()
		}
	}()
	go func() {
		defer wg.Done()
		livePresets, gpuWarnings = discoverLiveRegionGPUs(discoverCtx, region)
	}()
	go func() {
		defer wg.Done()
		instances, instErr = listInstances(discoverCtx, region)
	}()
	go func() {
		defer wg.Done()
		disks, volErr = listVolumes(discoverCtx, region)
	}()
	go func() {
		defer wg.Done()
		snapshots = listSnapshots(discoverCtx, region)
	}()
	wg.Wait()
	res.USDToMYR = fxRate
	res.FXFallback = fxFallback

	if regErr != nil {
		res.SyncStatus = "failed"
		res.FatalError = regErr.Error()
		res.Warnings = append(res.Warnings, regErr.Error())
		return res
	}
	var rResp struct {
		Regions []struct {
			RegionName string `json:"RegionName"`
		} `json:"Regions"`
	}
	if json.Unmarshal(rawReg, &rResp) == nil && len(rResp.Regions) > 0 {
		regs := make([]string, 0, len(rResp.Regions))
		for _, r := range rResp.Regions {
			if r.RegionName != "" {
				regs = append(regs, r.RegionName)
			}
		}
		slices.Sort(regs)
		res.Regions = regs
	}

	if len(gpuWarnings) > 0 {
		res.Warnings = append(res.Warnings, gpuWarnings...)
	}
	if len(livePresets) > 0 {
		res.Presets = livePresets
	} else {
		res.Warnings = append(res.Warnings, fmt.Sprintf("no live GPU instance types discovered in AWS region %s", region))
	}
	if instErr != nil {
		res.Warnings = append(res.Warnings, "instances: "+instErr.Error())
	} else {
		res.Instances = instances
	}
	if volErr != nil {
		res.Warnings = append(res.Warnings, "volumes: "+volErr.Error())
	} else {
		res.Disks = disks
	}
	res.Snapshots = snapshots

	if instErr != nil && volErr != nil && len(livePresets) == 0 {
		res.SyncStatus = "failed"
		res.FatalError = instErr.Error()
	} else if instErr != nil || volErr != nil || len(res.Warnings) > 0 {
		res.SyncStatus = "partial"
	} else {
		res.SyncStatus = "ok"
	}

	if len(disks) > 0 {
		usages := make([]ledger.DiskUsage, 0, len(disks))
		for _, d := range disks {
			usages = append(usages, ledger.DiskUsage{
				SizeGB:   ledger.ParseSizeGB(d.SizeGB),
				DiskType: d.Type,
			})
		}
		ledger.UpdateStorageBestEffort("aws", usages, nil, time.Now().UTC())
	}

	return res
}

func listInstances(ctx context.Context, region string) ([]VMInfo, error) {
	raw, err := runAWSFunc(ctx, region, "ec2", "describe-instances",
		"--filters", "Name=instance-state-name,Values=pending,running,stopping,stopped")
	if err != nil {
		return nil, err
	}
	var iResp struct {
		Reservations []struct {
			Instances []struct {
				InstanceId        string `json:"InstanceId"`
				InstanceType      string `json:"InstanceType"`
				PublicIpAddress   string `json:"PublicIpAddress"`
				InstanceLifecycle string `json:"InstanceLifecycle"`
				State             struct {
					Name string `json:"Name"`
				} `json:"State"`
				Tags []struct {
					Key   string `json:"Key"`
					Value string `json:"Value"`
				} `json:"Tags"`
			} `json:"Instances"`
		} `json:"Reservations"`
	}
	if err := json.Unmarshal(raw, &iResp); err != nil {
		return nil, fmt.Errorf("parse describe-instances JSON: %w", err)
	}
	var out []VMInfo
	for _, r := range iResp.Reservations {
		for _, inst := range r.Instances {
			name := inst.InstanceId
			for _, t := range inst.Tags {
				if t.Key == "Name" && t.Value != "" {
					name = t.Value
					break
				}
			}
			out = append(out, VMInfo{
				Name:        name,
				InstanceID:  inst.InstanceId,
				Status:      strings.ToUpper(inst.State.Name),
				MachineType: inst.InstanceType,
				ExternalIP:  inst.PublicIpAddress,
				Spot:        inst.InstanceLifecycle == "spot",
			})
		}
	}
	return out, nil
}

func listVolumes(ctx context.Context, region string) ([]DiskInfo, error) {
	raw, err := runAWSFunc(ctx, region, "ec2", "describe-volumes")
	if err != nil {
		return nil, err
	}
	var vResp struct {
		Volumes []struct {
			VolumeId         string `json:"VolumeId"`
			AvailabilityZone string `json:"AvailabilityZone"`
			Size             int    `json:"Size"`
			VolumeType       string `json:"VolumeType"`
			State            string `json:"State"`
			Attachments      []struct {
				InstanceId string `json:"InstanceId"`
				State      string `json:"State"`
			} `json:"Attachments"`
		} `json:"Volumes"`
	}
	if err := json.Unmarshal(raw, &vResp); err != nil {
		return nil, fmt.Errorf("parse describe-volumes JSON: %w", err)
	}
	out := make([]DiskInfo, 0, len(vResp.Volumes))
	for _, v := range vResp.Volumes {
		attachedTo := ""
		for _, att := range v.Attachments {
			id := strings.TrimSpace(att.InstanceId)
			if id == "" || strings.EqualFold(strings.TrimSpace(att.State), "detached") {
				continue
			}
			attachedTo = id
			break
		}
		out = append(out, DiskInfo{
			Name:       v.VolumeId,
			Zone:       v.AvailabilityZone,
			SizeGB:     strconv.Itoa(v.Size),
			Type:       v.VolumeType,
			Status:     v.State,
			AttachedTo: attachedTo,
		})
	}
	return out, nil
}

func discoverLiveRegionGPUs(ctx context.Context, region string) ([]MachineOption, []string) {
	// Stage 1: Query offered GPU instance types in this region
	rawOff, err := runAWSFunc(ctx, region, "ec2", "describe-instance-type-offerings",
		"--location-type", "region",
		"--filters", "Name=instance-type,Values=g4dn.*,g5.*,g6.*,g6e.*")
	if err != nil {
		return nil, nil
	}
	var offResp struct {
		InstanceTypeOfferings []struct {
			InstanceType string `json:"InstanceType"`
		} `json:"InstanceTypeOfferings"`
	}
	if json.Unmarshal(rawOff, &offResp) != nil || len(offResp.InstanceTypeOfferings) == 0 {
		return nil, nil
	}

	offered := make([]string, 0, len(offResp.InstanceTypeOfferings))
	for _, o := range offResp.InstanceTypeOfferings {
		// Skip bare metal / ultra-massive multi-GPU shapes for gaming picker
		if strings.HasSuffix(o.InstanceType, ".metal") || strings.Contains(o.InstanceType, "48xlarge") || strings.Contains(o.InstanceType, "24xlarge") {
			continue
		}
		offered = append(offered, o.InstanceType)
	}
	if len(offered) == 0 {
		return nil, nil
	}
	slices.Sort(offered)
	if len(offered) > 25 {
		offered = offered[:25]
	}

	// Stage 2: Query live hardware specs, Spot prices, and On-Demand prices in parallel
	stage2Ctx, cancelStage2 := context.WithCancel(ctx)
	defer cancelStage2()

	var (
		rawTypes       []byte
		typesErr       error
		spotPrices     map[string]float64
		onDemandPrices map[string]float64
		onDemandWarn   string
		wg             sync.WaitGroup
	)
	wg.Add(3)
	go func() {
		defer wg.Done()
		args := append([]string{"ec2", "describe-instance-types", "--instance-types"}, offered...)
		rawTypes, typesErr = runAWSFunc(stage2Ctx, region, args...)
		if typesErr != nil {
			cancelStage2()
		}
	}()
	go func() {
		defer wg.Done()
		spotPrices = fetchSpotPrices(stage2Ctx, region, offered)
	}()
	go func() {
		defer wg.Done()
		onDemandPrices, onDemandWarn = fetchOnDemandPrices(stage2Ctx, region, offered)
	}()
	wg.Wait()

	if typesErr != nil {
		return nil, nil
	}
	var tResp struct {
		InstanceTypes []struct {
			InstanceType string `json:"InstanceType"`
			VCpuInfo     struct {
				DefaultVCpus int `json:"DefaultVCpus"`
			} `json:"VCpuInfo"`
			MemoryInfo struct {
				SizeInMiB int `json:"SizeInMiB"`
			} `json:"MemoryInfo"`
			GpuInfo struct {
				Gpus []struct {
					Name         string `json:"Name"`
					Manufacturer string `json:"Manufacturer"`
					Count        int    `json:"Count"`
					MemoryInfo   struct {
						SizeInMiB int `json:"SizeInMiB"`
					} `json:"MemoryInfo"`
				} `json:"Gpus"`
			} `json:"GpuInfo"`
		} `json:"InstanceTypes"`
	}
	if json.Unmarshal(rawTypes, &tResp) != nil {
		return nil, nil
	}

	presets := make([]MachineOption, 0, len(tResp.InstanceTypes))
	for _, it := range tResp.InstanceTypes {
		if len(it.GpuInfo.Gpus) == 0 {
			continue
		}
		g := it.GpuInfo.Gpus[0]
		gpuCnt := g.Count
		if gpuCnt < 1 {
			gpuCnt = 1
		}
		vramGB := int(math.Round(float64(g.MemoryInfo.SizeInMiB) / 1024.0))
		ramGB := int(math.Round(float64(it.MemoryInfo.SizeInMiB) / 1024.0))
		lbl := fmt.Sprintf("%s %s (%d GB VRAM, %d vCPU / %d GB)", g.Manufacturer, g.Name, vramGB, it.VCpuInfo.DefaultVCpus, ramGB)
		presets = append(presets, MachineOption{
			MachineType: it.InstanceType,
			GPULabel:    strings.TrimSpace(lbl),
			GPUCount:    gpuCnt,
			VCPU:        it.VCpuInfo.DefaultVCpus,
			RAMGB:       ramGB,
			EstSpotHour: 0,
			InRegion:    true,
		})
	}
	if len(presets) == 0 {
		return nil, nil
	}

	// Attach live Spot and On-Demand prices
	for i := range presets {
		mt := presets[i].MachineType
		if p, ok := spotPrices[mt]; ok && p > 0 {
			presets[i].EstSpotHour = p
			presets[i].LivePrice = true
		}
		if p, ok := onDemandPrices[mt]; ok && p > 0 {
			presets[i].EstOnDemandHour = p
			presets[i].LivePrice = true
		}
	}

	var warnings []string
	if onDemandWarn != "" {
		warnings = append(warnings, onDemandWarn)
	}

	slices.SortFunc(presets, func(a, b MachineOption) int {
		if a.LivePrice != b.LivePrice {
			if a.LivePrice {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(a.EstSpotHour, b.EstSpotHour); c != 0 {
			return c
		}
		return cmp.Compare(a.MachineType, b.MachineType)
	})
	return presets, warnings
}

func fetchSpotPrices(ctx context.Context, region string, offered []string) map[string]float64 {
	if len(offered) == 0 {
		return nil
	}

	now := pricingNowFunc()
	entry := loadAWSSpotCacheEntry(region)
	positiveValid := !entry.UpdatedAt.IsZero() && now.Sub(entry.UpdatedAt) <= awsSpotCacheTTL

	best := make(map[string]float64, len(offered))
	var misses []string
	for _, mt := range offered {
		if positiveValid {
			if p, found := entry.Spot[mt]; found && p > 0 {
				best[mt] = math.Round(p*100) / 100
				continue
			}
		}
		if until, found := entry.FailedUntil[mt]; found && now.Before(until) {
			continue
		}
		misses = append(misses, mt)
	}
	if len(misses) == 0 {
		if len(best) == 0 {
			return nil
		}
		return best
	}

	args := make([]string, 0, 7+len(misses))
	args = append(args, "ec2", "describe-spot-price-history", "--product-descriptions", "Linux/UNIX", "--instance-types")
	args = append(args, misses...)
	args = append(args, "--max-items", "60")
	raw, err := runAWSFunc(ctx, region, args...)
	if err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(ctx.Err(), context.Canceled) {
			failed := make(map[string]pricingFailure, len(misses))
			until := pricingNowFunc().Add(pricingBackoffTTL(err))
			errMsg := err.Error()
			for _, mt := range misses {
				failed[mt] = pricingFailure{until: until, lastErr: errMsg}
			}
			saveAWSSpotCacheUpdate(region, nil, failed)
		}
		if len(best) > 0 {
			return best
		}
		return nil
	}
	var pResp struct {
		SpotPriceHistory []struct {
			InstanceType string `json:"InstanceType"`
			SpotPrice    string `json:"SpotPrice"`
		} `json:"SpotPriceHistory"`
	}
	if unmarshalErr := json.Unmarshal(raw, &pResp); unmarshalErr != nil {
		failed := make(map[string]pricingFailure, len(misses))
		until := pricingNowFunc().Add(pricingBackoffTTL(unmarshalErr))
		errMsg := unmarshalErr.Error()
		for _, mt := range misses {
			failed[mt] = pricingFailure{until: until, lastErr: errMsg}
		}
		saveAWSSpotCacheUpdate(region, nil, failed)
		if len(best) > 0 {
			return best
		}
		return nil
	}
	fetched := make(map[string]float64)
	for _, h := range pResp.SpotPriceHistory {
		if p, err := strconv.ParseFloat(h.SpotPrice, 64); err == nil && p > 0 {
			rounded := math.Round(p*100) / 100
			if cur, ok := fetched[h.InstanceType]; !ok || rounded < cur {
				fetched[h.InstanceType] = rounded
			}
		}
	}
	for k, v := range fetched {
		best[k] = v
	}
	if len(fetched) > 0 {
		saveAWSSpotCacheUpdate(region, fetched, nil)
	}
	return best
}

const (
	awsOnDemandCacheTTL            = 6 * time.Hour
	awsPricingTransientBackoffTTL  = 5 * time.Minute
	awsPricingPermissionBackoffTTL = time.Hour
)

var (
	awsPricingCacheDir  = os.TempDir
	awsSpotUserCacheDir = os.UserCacheDir
	pricingNowFunc      = func() time.Time { return time.Now().UTC() }
	awsPricingCacheMu   sync.Mutex
)

type pricingFailure struct {
	until   time.Time
	lastErr string
}

func isAWSPermissionError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "AccessDeniedException") || strings.Contains(msg, "UnauthorizedOperation")
}

func pricingBackoffTTL(err error) time.Duration {
	if isAWSPermissionError(err) {
		return awsPricingPermissionBackoffTTL
	}
	return awsPricingTransientBackoffTTL
}

type awsSpotCacheEntry struct {
	UpdatedAt   time.Time            `json:"updated_at"`
	Region      string               `json:"region"`
	Spot        map[string]float64   `json:"spot,omitempty"`
	FailedUntil map[string]time.Time `json:"failed_until,omitempty"`
	LastError   map[string]string    `json:"last_error,omitempty"`
}

func sanitizeCacheRegion(region string) string {
	return strings.Map(func(r rune) rune {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			return r
		}
		return '_'
	}, strings.ToLower(strings.TrimSpace(region)))
}

func awsSpotCacheDir() (string, error) {
	base, err := awsSpotUserCacheDir()
	if err != nil {
		return "", err
	}
	base = strings.TrimSpace(base)
	if base == "" {
		return "", errors.New("empty user cache directory")
	}
	return filepath.Join(base, "cloudrig"), nil
}

func awsSpotCachePath(region string) (string, error) {
	dir, err := awsSpotCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, fmt.Sprintf("cloudrig-aws-spot-%s.json", sanitizeCacheRegion(region))), nil
}

func ensureAWSSpotCacheDir(cacheDir string) error {
	if info, err := os.Lstat(cacheDir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("cache directory %q is not a regular directory", cacheDir)
		}
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(cacheDir)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
		return fmt.Errorf("cache directory %q is not a regular directory", cacheDir)
	}
	return nil
}

func loadAWSSpotCacheEntry(region string) awsSpotCacheEntry {
	awsPricingCacheMu.Lock()
	defer awsPricingCacheMu.Unlock()
	return loadAWSSpotCacheEntryLocked(region)
}

func loadAWSSpotCacheEntryLocked(region string) awsSpotCacheEntry {
	cachePath, err := awsSpotCachePath(region)
	if err != nil {
		return awsSpotCacheEntry{Region: region}
	}
	dirInfo, err := os.Lstat(filepath.Dir(cachePath))
	if err != nil || dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		return awsSpotCacheEntry{Region: region}
	}
	info, err := os.Lstat(cachePath)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return awsSpotCacheEntry{Region: region}
	}
	raw, err := os.ReadFile(cachePath)
	if err != nil {
		return awsSpotCacheEntry{Region: region}
	}
	var entry awsSpotCacheEntry
	if err := json.Unmarshal(raw, &entry); err != nil || entry.Region != region {
		return awsSpotCacheEntry{Region: region}
	}
	return entry
}

func loadAWSSpotCache(region string) (map[string]float64, bool) {
	entry := loadAWSSpotCacheEntry(region)
	if entry.Region != region || entry.UpdatedAt.IsZero() || pricingNowFunc().Sub(entry.UpdatedAt) > awsSpotCacheTTL || len(entry.Spot) == 0 {
		return nil, false
	}
	return entry.Spot, true
}

func saveAWSSpotCache(region string, spot map[string]float64) {
	saveAWSSpotCacheUpdate(region, spot, nil)
}

func saveAWSSpotCacheUpdate(region string, spot map[string]float64, failures map[string]pricingFailure) {
	if len(spot) == 0 && len(failures) == 0 {
		return
	}
	awsPricingCacheMu.Lock()
	defer awsPricingCacheMu.Unlock()

	cachePath, err := awsSpotCachePath(region)
	if err != nil {
		return
	}
	cacheDir := filepath.Dir(cachePath)
	if err := ensureAWSSpotCacheDir(cacheDir); err != nil {
		return
	}
	if info, err := os.Lstat(cachePath); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
			return
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return
	}

	now := pricingNowFunc()
	existing := loadAWSSpotCacheEntryLocked(region)

	mergedSpot := map[string]float64{}
	var updatedAt time.Time
	if !existing.UpdatedAt.IsZero() && now.Sub(existing.UpdatedAt) <= awsSpotCacheTTL {
		updatedAt = existing.UpdatedAt
		for k, v := range existing.Spot {
			if v > 0 {
				mergedSpot[k] = math.Round(v*100) / 100
			}
		}
	}

	mergedFailedUntil := map[string]time.Time{}
	mergedLastError := map[string]string{}
	for k, until := range existing.FailedUntil {
		if now.Before(until) {
			mergedFailedUntil[k] = until
			if msg := existing.LastError[k]; msg != "" {
				mergedLastError[k] = msg
			}
		}
	}

	wrotePositive := false
	for k, v := range spot {
		if v > 0 {
			mergedSpot[k] = math.Round(v*100) / 100
			delete(mergedFailedUntil, k)
			delete(mergedLastError, k)
			wrotePositive = true
		}
	}
	if wrotePositive {
		updatedAt = now
	}

	for k, f := range failures {
		if _, hasPositive := mergedSpot[k]; hasPositive {
			continue
		}
		if f.until.After(now) {
			mergedFailedUntil[k] = f.until
			if f.lastErr != "" {
				mergedLastError[k] = f.lastErr
			}
		}
	}

	if len(mergedSpot) == 0 && len(mergedFailedUntil) == 0 {
		return
	}
	entry := awsSpotCacheEntry{
		UpdatedAt:   updatedAt,
		Region:      region,
		Spot:        mergedSpot,
		FailedUntil: mergedFailedUntil,
		LastError:   mergedLastError,
	}
	b, err := json.Marshal(entry)
	if err != nil {
		return
	}
	tmp, err := os.CreateTemp(cacheDir, "cloudrig-aws-spot-*.tmp")
	if err != nil {
		return
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return
	}
	if err := os.Rename(tmpPath, cachePath); err != nil {
		_ = os.Remove(tmpPath)
	}
}

type onDemandPriceCacheEntry struct {
	UpdatedAt   time.Time            `json:"updated_at"`
	Region      string               `json:"region"`
	Prices      map[string]float64   `json:"prices,omitempty"`
	FailedUntil map[string]time.Time `json:"failed_until,omitempty"`
	LastError   map[string]string    `json:"last_error,omitempty"`
}

func onDemandPriceCachePath(region string) string {
	return filepath.Join(awsPricingCacheDir(), fmt.Sprintf("cloudrig-aws-ondemand-%s.json", sanitizeCacheRegion(region)))
}

func loadOnDemandPriceCacheEntry(region string) onDemandPriceCacheEntry {
	awsPricingCacheMu.Lock()
	defer awsPricingCacheMu.Unlock()
	return loadOnDemandPriceCacheEntryLocked(region)
}

func loadOnDemandPriceCacheEntryLocked(region string) onDemandPriceCacheEntry {
	raw, err := os.ReadFile(onDemandPriceCachePath(region))
	if err != nil {
		return onDemandPriceCacheEntry{Region: region}
	}
	var entry onDemandPriceCacheEntry
	if err := json.Unmarshal(raw, &entry); err != nil || entry.Region != region {
		return onDemandPriceCacheEntry{Region: region}
	}
	return entry
}

func loadOnDemandPriceCache(region string) (map[string]float64, bool) {
	entry := loadOnDemandPriceCacheEntry(region)
	if entry.Region != region || entry.UpdatedAt.IsZero() || pricingNowFunc().Sub(entry.UpdatedAt) > awsOnDemandCacheTTL || len(entry.Prices) == 0 {
		return nil, false
	}
	return entry.Prices, true
}

func saveOnDemandPriceCache(region string, prices map[string]float64) {
	saveOnDemandPriceCacheUpdate(region, prices, nil)
}

func saveOnDemandPriceCacheUpdate(region string, prices map[string]float64, failures map[string]pricingFailure) {
	if len(prices) == 0 && len(failures) == 0 {
		return
	}
	awsPricingCacheMu.Lock()
	defer awsPricingCacheMu.Unlock()

	now := pricingNowFunc()
	existing := loadOnDemandPriceCacheEntryLocked(region)

	mergedPrices := make(map[string]float64, len(prices))
	var updatedAt time.Time
	if !existing.UpdatedAt.IsZero() && now.Sub(existing.UpdatedAt) <= awsOnDemandCacheTTL {
		updatedAt = existing.UpdatedAt
		for k, v := range existing.Prices {
			if v > 0 {
				mergedPrices[k] = v
			}
		}
	}

	mergedFailedUntil := map[string]time.Time{}
	mergedLastError := map[string]string{}
	for k, until := range existing.FailedUntil {
		if now.Before(until) {
			mergedFailedUntil[k] = until
			if msg := existing.LastError[k]; msg != "" {
				mergedLastError[k] = msg
			}
		}
	}

	wrotePositive := false
	for k, v := range prices {
		if v > 0 {
			mergedPrices[k] = v
			delete(mergedFailedUntil, k)
			delete(mergedLastError, k)
			wrotePositive = true
		}
	}
	if wrotePositive {
		updatedAt = now
	}

	for k, f := range failures {
		if _, hasPositive := mergedPrices[k]; hasPositive {
			continue
		}
		if f.until.After(now) {
			mergedFailedUntil[k] = f.until
			if f.lastErr != "" {
				mergedLastError[k] = f.lastErr
			}
		}
	}

	if len(mergedPrices) == 0 && len(mergedFailedUntil) == 0 {
		return
	}
	entry := onDemandPriceCacheEntry{
		UpdatedAt:   updatedAt,
		Region:      region,
		Prices:      mergedPrices,
		FailedUntil: mergedFailedUntil,
		LastError:   mergedLastError,
	}
	if b, err := json.Marshal(entry); err == nil {
		_ = os.WriteFile(onDemandPriceCachePath(region), b, 0o600)
	}
}

// estimateInstanceHourlyUSD returns the cached or live hourly USD estimate for an
// AWS EC2 instance type, keeping status checks bounded under 3 seconds and
// degrading gracefully to 0 if pricing APIs are unreachable.
func estimateInstanceHourlyUSD(ctx context.Context, region, instanceType string, spot bool) float64 {
	it := strings.TrimSpace(instanceType)
	if it == "" || strings.TrimSpace(region) == "" {
		return 0
	}
	if spot {
		if cached, ok := loadAWSSpotCache(region); ok {
			if p, found := cached[it]; found && p > 0 {
				return math.Round(p*100) / 100
			}
		}
		pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		best := fetchSpotPrices(pctx, region, []string{it})
		if p, ok := best[it]; ok && p > 0 {
			return math.Round(p*100) / 100
		}
		return 0
	}

	pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	prices, _ := fetchOnDemandPrices(pctx, region, []string{it})
	if p, ok := prices[it]; ok && p > 0 {
		return math.Round(p*100) / 100
	}
	return 0
}

func fetchOnDemandPrices(ctx context.Context, region string, instanceTypes []string) (map[string]float64, string) {
	if len(instanceTypes) == 0 {
		return nil, ""
	}

	now := pricingNowFunc()
	entry := loadOnDemandPriceCacheEntry(region)
	positiveValid := !entry.UpdatedAt.IsZero() && now.Sub(entry.UpdatedAt) <= awsOnDemandCacheTTL

	prices := make(map[string]float64, len(instanceTypes))
	var misses []string
	var cachedErr string
	for _, mt := range instanceTypes {
		if positiveValid {
			if p, found := entry.Prices[mt]; found && p > 0 {
				prices[mt] = p
				continue
			}
		}
		if until, found := entry.FailedUntil[mt]; found && now.Before(until) {
			if cachedErr == "" {
				cachedErr = entry.LastError[mt]
			}
			continue
		}
		misses = append(misses, mt)
	}
	if len(misses) == 0 {
		if len(prices) == 0 && cachedErr != "" && ctx.Err() == nil {
			return prices, fmt.Sprintf("AWS On-Demand pricing unavailable (check pricing:GetProducts IAM permission): %s", cachedErr)
		}
		return prices, ""
	}

	const maxWorkers = 6
	sem := make(chan struct{}, maxWorkers)
	var (
		mu       sync.Mutex
		fetched  = make(map[string]float64, len(misses))
		failed   = make(map[string]pricingFailure)
		firstErr error
		wg       sync.WaitGroup
	)
	for _, mt := range misses {
		wg.Add(1)
		go func(instanceType string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				if errors.Is(ctx.Err(), context.DeadlineExceeded) {
					mu.Lock()
					if firstErr == nil {
						firstErr = ctx.Err()
					}
					failed[instanceType] = pricingFailure{
						until:   pricingNowFunc().Add(pricingBackoffTTL(ctx.Err())),
						lastErr: ctx.Err().Error(),
					}
					mu.Unlock()
				}
				return
			}
			p, err := fetchOnDemandPrice(ctx, region, instanceType)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				if !errors.Is(err, context.Canceled) && !errors.Is(ctx.Err(), context.Canceled) {
					failed[instanceType] = pricingFailure{
						until:   pricingNowFunc().Add(pricingBackoffTTL(err)),
						lastErr: err.Error(),
					}
				}
				return
			}
			if p > 0 {
				fetched[instanceType] = p
				prices[instanceType] = p
			}
		}(mt)
	}
	wg.Wait()

	if len(fetched) > 0 || len(failed) > 0 {
		saveOnDemandPriceCacheUpdate(region, fetched, failed)
	}

	if len(prices) == 0 && ctx.Err() == nil {
		if firstErr != nil {
			return prices, fmt.Sprintf("AWS On-Demand pricing unavailable (check pricing:GetProducts IAM permission): %v", firstErr)
		}
		if cachedErr != "" {
			return prices, fmt.Sprintf("AWS On-Demand pricing unavailable (check pricing:GetProducts IAM permission): %s", cachedErr)
		}
	}
	return prices, ""
}

func fetchOnDemandPrice(ctx context.Context, region, instanceType string) (float64, error) {
	raw, err := runAWSFunc(ctx, "us-east-1", "pricing", "get-products",
		"--service-code", "AmazonEC2",
		"--filters",
		"Type=TERM_MATCH,Field=regionCode,Value="+region,
		"Type=TERM_MATCH,Field=instanceType,Value="+instanceType,
		"Type=TERM_MATCH,Field=operatingSystem,Value=Linux",
		"Type=TERM_MATCH,Field=tenancy,Value=Shared",
		"Type=TERM_MATCH,Field=preInstalledSw,Value=NA",
		"Type=TERM_MATCH,Field=capacitystatus,Value=Used",
		"--max-results", "5",
	)
	if err != nil {
		return 0, err
	}
	return parsePricingOnDemandUSD(raw)
}

func parsePricingOnDemandUSD(raw []byte) (float64, error) {
	var resp struct {
		PriceList []json.RawMessage `json:"PriceList"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return 0, err
	}
	var best float64
	for _, entry := range resp.PriceList {
		docBytes := entry
		if len(docBytes) > 0 && docBytes[0] == '"' {
			var s string
			if err := json.Unmarshal(docBytes, &s); err != nil {
				continue
			}
			docBytes = []byte(s)
		}
		var doc struct {
			Terms struct {
				OnDemand map[string]struct {
					PriceDimensions map[string]struct {
						Unit         string            `json:"unit"`
						PricePerUnit map[string]string `json:"pricePerUnit"`
					} `json:"priceDimensions"`
				} `json:"OnDemand"`
			} `json:"terms"`
		}
		if err := json.Unmarshal(docBytes, &doc); err != nil {
			continue
		}
		for _, offer := range doc.Terms.OnDemand {
			for _, dim := range offer.PriceDimensions {
				if dim.Unit != "" && !strings.EqualFold(dim.Unit, "Hrs") {
					continue
				}
				usdStr := strings.TrimSpace(dim.PricePerUnit["USD"])
				if p, err := strconv.ParseFloat(usdStr, 64); err == nil && p > 0 {
					if best == 0 || p < best {
						best = p
					}
				}
			}
		}
	}
	if best == 0 {
		return 0, nil
	}
	return math.Round(best*100) / 100, nil
}
