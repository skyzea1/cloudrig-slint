// Package ledger persists a local JSON spend ledger under the CloudRig app data
// directory to track VM session start/stop intervals, hourly rates, and
// discovered monthly storage burn without requiring extra cloud billing IAM roles.
package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/skyzea1/cloudrig-slint/internal/config"
	"github.com/skyzea1/cloudrig-slint/internal/fx"
)

const (
	ledgerVersion = 1

	// GCPSnapshotUSDPerGBMonth is the standard GCP global snapshot storage rate.
	GCPSnapshotUSDPerGBMonth = 0.026
)

// DiskUsage describes one discovered disk or EBS volume for storage burn tracking.
type DiskUsage struct {
	SizeGB   float64
	DiskType string
}

// SnapshotUsage describes one discovered GCP snapshot for storage burn tracking.
type SnapshotUsage struct {
	StorageMB  int64
	DiskSizeGB float64
}

// SessionEntry records one VM session interval and its estimated hourly rate.
type SessionEntry struct {
	ID          string     `json:"id"`
	Provider    string     `json:"provider"`
	VMName      string     `json:"vm_name"`
	Location    string     `json:"location,omitempty"`
	InstanceID  string     `json:"instance_id,omitempty"`
	MachineType string     `json:"machine_type,omitempty"`
	HourlyUSD   float64    `json:"hourly_usd"`
	StartedAt   time.Time  `json:"started_at"`
	StoppedAt   *time.Time `json:"stopped_at,omitempty"`
	StopReason  string     `json:"stop_reason,omitempty"`
}

// StorageSnapshot records the latest discovered monthly storage burn for a provider.
type StorageSnapshot struct {
	UpdatedAt       time.Time `json:"updated_at"`
	MonthlyDiskUSD  float64   `json:"monthly_disk_usd"`
	MonthlySnapUSD  float64   `json:"monthly_snap_usd"`
	MonthlyTotalUSD float64   `json:"monthly_total_usd"`
	DiskCount       int       `json:"disk_count"`
	SnapshotCount   int       `json:"snapshot_count"`
}

// Ledger is the on-disk local spend ledger schema.
type Ledger struct {
	Version  int                        `json:"version"`
	Sessions []SessionEntry             `json:"sessions"`
	Storage  map[string]StorageSnapshot `json:"storage,omitempty"`
}

// MonthSummary summarizes estimated month-to-date compute and storage spend.
type MonthSummary struct {
	Provider              string
	PeriodStart           string
	PeriodEnd             string
	ComputeUSD            float64
	StorageUSD            float64
	MonthlyStorageBurnUSD float64
	TotalUSD              float64
	SessionCount          int
	ActiveSessionUSD      float64
}

// SpendReport is the JSON payload returned by `cloudrig gcp spend --json`.
type SpendReport struct {
	Provider              string  `json:"provider"`
	PeriodStart           string  `json:"period_start"`
	PeriodEnd             string  `json:"period_end"`
	TotalUSD              float64 `json:"total_usd"`
	TotalMYR              float64 `json:"total_myr"`
	ComputeUSD            float64 `json:"compute_usd"`
	StorageUSD            float64 `json:"storage_usd"`
	MonthlyStorageBurnUSD float64 `json:"monthly_storage_burn_usd"`
	FXRate                float64 `json:"fx_rate"`
	FXFallback            bool    `json:"fx_fallback,omitempty"`
	Available             bool    `json:"available"`
	Estimated             bool    `json:"estimated"`
	SessionCount          int     `json:"session_count"`
	Note                  string  `json:"note,omitempty"`
	ConsoleURL            string  `json:"console_url"`
}

// DefaultPath returns the local spend ledger file path under the CloudRig app
// data directory, or CLOUDRIG_LEDGER_PATH if overridden.
func DefaultPath() string {
	if p := strings.TrimSpace(os.Getenv("CLOUDRIG_LEDGER_PATH")); p != "" {
		return p
	}
	if dir, err := os.UserConfigDir(); err == nil && strings.TrimSpace(dir) != "" {
		return filepath.Join(dir, "CloudRig", "spend-ledger.json")
	}
	return filepath.Join(os.TempDir(), "CloudRig", "spend-ledger.json")
}

// DiskRateUSD returns the monthly USD/GB storage rate for a provider disk type.
func DiskRateUSD(provider, diskType string) float64 {
	t := strings.ToLower(strings.TrimSpace(diskType))
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "aws":
		switch t {
		case "gp2":
			return 0.10
		case "io2", "io1":
			return 0.125
		default:
			return 0.08 // gp3 default
		}
	default: // gcp
		switch t {
		case "pd-ssd":
			return 0.17
		case "pd-standard":
			return 0.04
		default:
			return 0.10 // pd-balanced default
		}
	}
}

// ParseSizeGB parses a disk size string in GB into a non-negative float64.
func ParseSizeGB(raw string) float64 {
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	return v
}

// ComputeStorageSnapshot calculates ongoing monthly disk and snapshot burn.
func ComputeStorageSnapshot(provider string, disks []DiskUsage, snapshots []SnapshotUsage, now time.Time) StorageSnapshot {
	var diskUSD float64
	for _, d := range disks {
		if d.SizeGB > 0 {
			diskUSD += d.SizeGB * DiskRateUSD(provider, d.DiskType)
		}
	}
	var snapUSD float64
	for _, s := range snapshots {
		var gb float64
		if s.StorageMB > 0 {
			gb = float64(s.StorageMB) / 1024.0
		} else if s.DiskSizeGB > 0 {
			gb = s.DiskSizeGB
		}
		if gb > 0 {
			snapUSD += gb * GCPSnapshotUSDPerGBMonth
		}
	}
	return StorageSnapshot{
		UpdatedAt:       now.UTC(),
		MonthlyDiskUSD:  roundCents(diskUSD),
		MonthlySnapUSD:  roundCents(snapUSD),
		MonthlyTotalUSD: roundCents(diskUSD + snapUSD),
		DiskCount:       len(disks),
		SnapshotCount:   len(snapshots),
	}
}

// Load reads the local spend ledger from path, returning an empty ledger when
// the file does not exist yet.
func Load(path string) (*Ledger, error) {
	if strings.TrimSpace(path) == "" {
		path = DefaultPath()
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &Ledger{
				Version: ledgerVersion,
				Storage: make(map[string]StorageSnapshot),
			}, nil
		}
		return nil, fmt.Errorf("read spend ledger %q: %w", path, err)
	}
	var l Ledger
	if err := json.Unmarshal(raw, &l); err != nil {
		return nil, fmt.Errorf("parse spend ledger %q: %w", path, err)
	}
	if l.Version == 0 {
		l.Version = ledgerVersion
	}
	if l.Storage == nil {
		l.Storage = make(map[string]StorageSnapshot)
	}
	return &l, nil
}

// Save writes the spend ledger atomically via a temp file and rename with retry.
func (l *Ledger) Save(path string) error {
	if l == nil {
		return errors.New("ledger is nil")
	}
	if strings.TrimSpace(path) == "" {
		path = DefaultPath()
	}
	if l.Version == 0 {
		l.Version = ledgerVersion
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create ledger dir %q: %w", dir, err)
	}
	data, err := json.MarshalIndent(l, "", "  ")
	if err != nil {
		return fmt.Errorf("encode spend ledger: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, "spend-ledger.*.tmp")
	if err != nil {
		return fmt.Errorf("create temp ledger file: %w", err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	_ = tmp.Chmod(0o600)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp ledger file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp ledger file: %w", err)
	}

	var renameErr error
	for attempt := 0; attempt < 4; attempt++ {
		if renameErr = os.Rename(tmpPath, path); renameErr == nil {
			break
		}
		time.Sleep(60 * time.Millisecond)
	}
	if renameErr != nil {
		if writeErr := os.WriteFile(path, data, 0o600); writeErr != nil {
			return fmt.Errorf("replace ledger file %q: %w (direct write: %v)", path, renameErr, writeErr)
		}
		_ = os.Remove(tmpPath)
	}
	cleanup = false
	return nil
}

// RecordStart appends a running session entry for the given provider and VM.
// Any prior unclosed session for the same provider+VM is closed at now unless
// it already shares the same start timestamp.
func (l *Ledger) RecordStart(provider, vmName, location, instanceID, machineType string, hourlyUSD float64, now time.Time) {
	p := strings.ToLower(strings.TrimSpace(provider))
	name := strings.TrimSpace(vmName)
	id := strings.TrimSpace(instanceID)
	ts := now.UTC()
	if hourlyUSD < 0 || math.IsNaN(hourlyUSD) || math.IsInf(hourlyUSD, 0) {
		hourlyUSD = 0
	}

	for i := len(l.Sessions) - 1; i >= 0; i-- {
		s := &l.Sessions[i]
		if s.Provider != p || s.StoppedAt != nil {
			continue
		}
		if sameVM(s, name, id) {
			if s.StartedAt.Equal(ts) {
				if hourlyUSD > 0 && s.HourlyUSD <= 0 {
					s.HourlyUSD = hourlyUSD
				}
				return
			}
			stop := ts
			if stop.Before(s.StartedAt) {
				stop = s.StartedAt
			}
			s.StoppedAt = &stop
			if s.StopReason == "" {
				s.StopReason = "superseded"
			}
			break
		}
	}

	l.Sessions = append(l.Sessions, SessionEntry{
		ID:          fmt.Sprintf("%s-%d", p, ts.UnixNano()),
		Provider:    p,
		VMName:      name,
		Location:    strings.TrimSpace(location),
		InstanceID:  id,
		MachineType: strings.TrimSpace(machineType),
		HourlyUSD:   hourlyUSD,
		StartedAt:   ts,
	})
}

// RecordStop closes the most recent open session matching provider and VM.
func (l *Ledger) RecordStop(provider, vmName, instanceID string, now time.Time, reason string) bool {
	p := strings.ToLower(strings.TrimSpace(provider))
	name := strings.TrimSpace(vmName)
	id := strings.TrimSpace(instanceID)
	ts := now.UTC()

	for i := len(l.Sessions) - 1; i >= 0; i-- {
		s := &l.Sessions[i]
		if s.Provider != p || s.StoppedAt != nil {
			continue
		}
		if sameVM(s, name, id) {
			stop := ts
			if stop.Before(s.StartedAt) {
				stop = s.StartedAt
			}
			s.StoppedAt = &stop
			s.StopReason = strings.TrimSpace(reason)
			return true
		}
	}
	return false
}

// UpdateStorage records the latest discovered monthly storage burn for provider.
func (l *Ledger) UpdateStorage(provider string, snap StorageSnapshot) {
	if l.Storage == nil {
		l.Storage = make(map[string]StorageSnapshot)
	}
	l.Storage[strings.ToLower(strings.TrimSpace(provider))] = snap
}

// MonthToDateSummary computes UTC month-to-date compute + pro-rated storage spend.
func (l *Ledger) MonthToDateSummary(provider string, now time.Time) MonthSummary {
	p := strings.ToLower(strings.TrimSpace(provider))
	nowUTC := now.UTC()
	monthStart := time.Date(nowUTC.Year(), nowUTC.Month(), 1, 0, 0, 0, 0, time.UTC)
	nextMonth := monthStart.AddDate(0, 1, 0)

	var computeUSD float64
	var activeUSD float64
	sessionCount := 0

	for _, s := range l.Sessions {
		if s.Provider != p || s.HourlyUSD <= 0 {
			continue
		}
		start := s.StartedAt.UTC()
		end := nowUTC
		isActive := s.StoppedAt == nil
		if s.StoppedAt != nil {
			end = s.StoppedAt.UTC()
		}
		if end.Before(monthStart) || !start.Before(nextMonth) {
			continue
		}
		if start.Before(monthStart) {
			start = monthStart
		}
		if end.After(nowUTC) {
			end = nowUTC
		}
		if end.After(start) {
			cost := end.Sub(start).Hours() * s.HourlyUSD
			computeUSD += cost
			sessionCount++
			if isActive {
				activeUSD += cost
			}
		}
	}

	var monthlyBurn float64
	var storageMTD float64
	if snap, ok := l.Storage[p]; ok && snap.MonthlyTotalUSD > 0 {
		monthlyBurn = snap.MonthlyTotalUSD
		totalMonthSecs := nextMonth.Sub(monthStart).Seconds()
		elapsedSecs := nowUTC.Sub(monthStart).Seconds()
		if totalMonthSecs > 0 && elapsedSecs > 0 {
			frac := math.Min(1.0, math.Max(0.0, elapsedSecs/totalMonthSecs))
			storageMTD = monthlyBurn * frac
		}
	}

	return MonthSummary{
		Provider:              p,
		PeriodStart:           monthStart.Format("2006-01-02"),
		PeriodEnd:             nowUTC.Format("2006-01-02"),
		ComputeUSD:            roundCents(computeUSD),
		StorageUSD:            roundCents(storageMTD),
		MonthlyStorageBurnUSD: roundCents(monthlyBurn),
		TotalUSD:              roundCents(computeUSD + storageMTD),
		SessionCount:          sessionCount,
		ActiveSessionUSD:      roundCents(activeUSD),
	}
}

// BuildSpendReport loads the local ledger and constructs a SpendReport for provider.
func BuildSpendReport(ctx context.Context, env *config.Env, provider string, now time.Time) *SpendReport {
	p := strings.ToLower(strings.TrimSpace(provider))
	l, err := Load(DefaultPath())
	if err != nil {
		l = &Ledger{Version: ledgerVersion, Storage: make(map[string]StorageSnapshot)}
	}
	summary := l.MonthToDateSummary(p, now)
	fxRate, fxFallback := fx.FetchUSDToMYRWithStatus(ctx, nil)

	consoleURL := "https://console.cloud.google.com/billing"
	if p == "gcp" && env != nil {
		if proj := strings.TrimSpace(env.Get("GCP_PROJECT")); proj != "" {
			consoleURL = "https://console.cloud.google.com/billing?project=" + proj
		}
	} else if p == "aws" {
		consoleURL = "https://us-east-1.console.aws.amazon.com/costmanagement/home#/cost-explorer"
	}

	note := "Estimated from local CloudRig session ledger and discovered storage burn (not invoiced cloud billing)."
	if err != nil {
		note = fmt.Sprintf("Estimated local ledger (warning: %v)", err)
	}

	return &SpendReport{
		Provider:              p,
		PeriodStart:           summary.PeriodStart,
		PeriodEnd:             summary.PeriodEnd,
		TotalUSD:              summary.TotalUSD,
		TotalMYR:              roundCents(summary.TotalUSD * fxRate),
		ComputeUSD:            summary.ComputeUSD,
		StorageUSD:            summary.StorageUSD,
		MonthlyStorageBurnUSD: summary.MonthlyStorageBurnUSD,
		FXRate:                fxRate,
		FXFallback:            fxFallback,
		Available:             true,
		Estimated:             true,
		SessionCount:          summary.SessionCount,
		Note:                  note,
		ConsoleURL:            consoleURL,
	}
}

// RecordStartBestEffort loads, records a VM start, and saves the default ledger.
func RecordStartBestEffort(provider, vmName, location, instanceID, machineType string, hourlyUSD float64, now time.Time) {
	path := DefaultPath()
	l, err := Load(path)
	if err != nil {
		l = &Ledger{Version: ledgerVersion, Storage: make(map[string]StorageSnapshot)}
	}
	l.RecordStart(provider, vmName, location, instanceID, machineType, hourlyUSD, now)
	_ = l.Save(path)
}

// RecordStopBestEffort loads, records a VM stop, and saves the default ledger.
func RecordStopBestEffort(provider, vmName, instanceID string, now time.Time, reason string) {
	path := DefaultPath()
	l, err := Load(path)
	if err != nil {
		return
	}
	if l.RecordStop(provider, vmName, instanceID, now, reason) {
		_ = l.Save(path)
	}
}

// UpdateStorageBestEffort loads, updates discovered storage burn, and saves the default ledger.
func UpdateStorageBestEffort(provider string, disks []DiskUsage, snapshots []SnapshotUsage, now time.Time) {
	path := DefaultPath()
	l, err := Load(path)
	if err != nil {
		l = &Ledger{Version: ledgerVersion, Storage: make(map[string]StorageSnapshot)}
	}
	l.UpdateStorage(provider, ComputeStorageSnapshot(provider, disks, snapshots, now))
	_ = l.Save(path)
}

func sameVM(s *SessionEntry, vmName, instanceID string) bool {
	if instanceID != "" && s.InstanceID != "" {
		return strings.EqualFold(s.InstanceID, instanceID)
	}
	if vmName != "" && s.VMName != "" {
		return strings.EqualFold(s.VMName, vmName)
	}
	return vmName == "" && instanceID == ""
}

func roundCents(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return math.Round(v*100) / 100
}
