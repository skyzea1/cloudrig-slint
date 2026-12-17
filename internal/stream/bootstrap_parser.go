package stream

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
)

// BootstrapStage represents a single provisioning stage reported by a Linux or
// Windows VM bootstrap script.
type BootstrapStage struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Index   int    `json:"index"`
	Total   int    `json:"total"`
	State   string `json:"state"` // "pending" | "running" | "ok" | "warn" | "failed" | "skipped"
	Message string `json:"message,omitempty"`
}

type stageDef struct {
	ID    string
	Name  string
	Index int
	Total int
}

var linuxStageDefs = []stageDef{
	{ID: "tailscale", Name: "Tailscale VPN", Index: 1, Total: 8},
	{ID: "desktop-audio", Name: "Desktop & Audio Packages", Index: 2, Total: 8},
	{ID: "gamer-user", Name: "Gamer User & Permissions", Index: 3, Total: 8},
	{ID: "games-disk", Name: "Persistent Games Disk", Index: 4, Total: 8},
	{ID: "nvidia-display", Name: "NVIDIA Driver & Virtual Display", Index: 5, Total: 8},
	{ID: "sunshine", Name: "Sunshine Streaming Server", Index: 6, Total: 8},
	{ID: "steam", Name: "Steam Client", Index: 7, Total: 8},
	{ID: "watchdog", Name: "Idle & Session Watchdog", Index: 8, Total: 8},
}

var windowsStageDefs = []stageDef{
	{ID: "power-plan", Name: "High Performance Power Plan", Index: 1, Total: 12},
	{ID: "firewall", Name: "Windows Firewall Rules", Index: 2, Total: 12},
	{ID: "nvidia-driver", Name: "NVIDIA GPU Driver", Index: 3, Total: 12},
	{ID: "virtual-display-driver", Name: "Virtual Display Driver", Index: 4, Total: 12},
	{ID: "gaming-runtimes", Name: "Visual C++ & DirectX Runtimes", Index: 5, Total: 12},
	{ID: "vb-audio", Name: "VB-Audio Virtual Cable", Index: 6, Total: 12},
	{ID: "cloudrig-boot-task", Name: "CloudRig Boot Task", Index: 7, Total: 12},
	{ID: "tailscale", Name: "Tailscale VPN", Index: 8, Total: 12},
	{ID: "sunshine", Name: "Sunshine Streaming Server", Index: 9, Total: 12},
	{ID: "steam", Name: "Steam Client", Index: 10, Total: 12},
	{ID: "games-disk", Name: "Persistent Games Disk", Index: 11, Total: 12},
	{ID: "cloudrig-watchdog", Name: "Idle & Session Watchdog", Index: 12, Total: 12},
}

var reinstallStageDefs = []stageDef{
	{ID: "reinstall-stage", Name: "Stage Windows Handoff", Index: 1, Total: 3},
	{ID: "reinstall-convert", Name: "Convert Disk to Windows 11 Pro", Index: 2, Total: 3},
	{ID: "reinstall-handoff", Name: "Inject First-Boot Handoff", Index: 3, Total: 3},
}

var stageSubStepAliases = map[string]string{
	"driver-reboot":                 "cloudrig-boot-task",
	"tailscale-auth":                "tailscale",
	"sunshine-install":              "sunshine",
	"sunshine-config":               "sunshine",
	"sunshine-creds":                "sunshine",
	"verify-sunshine":               "sunshine",
	"virtual-display-driver-config": "virtual-display-driver",
	"vc-redist":                     "gaming-runtimes",
	"directx-runtime":               "gaming-runtimes",
}

type failMeta struct {
	Step     string
	Index    int
	Total    int
	ExitCode string
	Error    string
}

func normalizeStageID(id string) string {
	key := strings.ToLower(strings.TrimSpace(id))
	if mapped, ok := stageSubStepAliases[key]; ok {
		return mapped
	}
	return key
}

func normalizeStageState(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "ok", "done", "success":
		return "ok"
	case "running", "active", "in_progress":
		return "running"
	case "warn", "warning", "degraded":
		return "warn"
	case "failed", "error":
		return "failed"
	case "skipped":
		return "skipped"
	default:
		return "pending"
	}
}

func stageDefsForTotal(total int, seenIDs map[string]bool) []stageDef {
	switch total {
	case 12:
		return windowsStageDefs
	case 8:
		return linuxStageDefs
	case 3:
		return reinstallStageDefs
	}
	for id := range seenIDs {
		for _, d := range windowsStageDefs {
			if d.ID == id && (id == "power-plan" || id == "firewall" || id == "vb-audio" || id == "cloudrig-boot-task" || id == "cloudrig-watchdog" || id == "virtual-display-driver" || id == "gaming-runtimes" || id == "nvidia-driver") {
				return windowsStageDefs
			}
		}
		for _, d := range reinstallStageDefs {
			if d.ID == id {
				return reinstallStageDefs
			}
		}
		for _, d := range linuxStageDefs {
			if d.ID == id && (id == "desktop-audio" || id == "gamer-user" || id == "nvidia-display" || id == "watchdog") {
				return linuxStageDefs
			}
		}
	}
	return nil
}

func lookupStageName(id string, defs []stageDef) string {
	norm := normalizeStageID(id)
	for _, d := range defs {
		if d.ID == norm {
			return d.Name
		}
	}
	for _, group := range [][]stageDef{linuxStageDefs, windowsStageDefs, reinstallStageDefs} {
		for _, d := range group {
			if d.ID == norm {
				return d.Name
			}
		}
	}
	if norm == "" {
		return "Bootstrap"
	}
	parts := strings.Split(norm, "-")
	for i, p := range parts {
		if len(p) > 0 {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
	}
	return strings.Join(parts, " ")
}

func recoveryHintForStep(step, reason string) string {
	norm := normalizeStageID(step)
	lowReason := strings.ToLower(reason)
	switch {
	case norm == "tailscale" || strings.Contains(lowReason, "tailscale"):
		return "Verify TAILSCALE_AUTH_KEY is reusable and not expired in Config, then click Check Bootstrap or recreate the VM."
	case norm == "sunshine" || strings.Contains(lowReason, "sunshine"):
		return "Check network connectivity or Sunshine credentials, then click Check Bootstrap to retry after VM recovery."
	case norm == "nvidia-driver" || norm == "nvidia-display" || strings.Contains(lowReason, "nvidia"):
		return "Verify GPU attachment and NVIDIA driver availability, or recreate the VM in another zone."
	case norm == "virtual-display-driver" || norm == "vb-audio" || norm == "gaming-runtimes":
		return "Check outbound internet access on the VM and retry bootstrap or recreate the VM."
	case strings.HasPrefix(norm, "reinstall"):
		return "Verify Windows ISO/DD image URL and outbound network access, then recreate the VM."
	default:
		return "Inspect the raw console output below or click Check Bootstrap to retry after VM recovery."
	}
}

func parseStructuredStageLine(line string) (BootstrapStage, bool) {
	const prefix = "[cloudrig:stage]"
	pos := strings.Index(line, prefix)
	if pos < 0 {
		return BootstrapStage{}, false
	}
	rest := strings.TrimSpace(line[pos+len(prefix):])
	if rest == "" {
		return BootstrapStage{}, false
	}

	var msg string
	if msgIdx := strings.Index(rest, " msg="); msgIdx >= 0 {
		msg = strings.TrimSpace(rest[msgIdx+5:])
		rest = strings.TrimSpace(rest[:msgIdx])
	} else if strings.HasPrefix(rest, "msg=") {
		msg = strings.TrimSpace(rest[4:])
		rest = ""
	}

	var st BootstrapStage
	st.Message = RedactSecrets(msg)
	for _, tok := range strings.Fields(rest) {
		k, v, ok := strings.Cut(tok, "=")
		if !ok {
			continue
		}
		switch k {
		case "id":
			st.ID = normalizeStageID(v)
		case "index":
			if n, err := strconv.Atoi(v); err == nil {
				st.Index = n
			}
		case "total":
			if n, err := strconv.Atoi(v); err == nil {
				st.Total = n
			}
		case "state":
			st.State = normalizeStageState(v)
		}
	}
	if st.ID == "" && st.Index <= 0 {
		return BootstrapStage{}, false
	}
	if st.State == "" {
		st.State = "running"
	}
	return st, true
}

func parseInlineFailureLine(line string) (failMeta, bool) {
	const marker = "[cloudrig] bootstrap failed:"
	low := strings.ToLower(line)
	pos := strings.Index(low, marker)
	if pos < 0 {
		return failMeta{}, false
	}
	rest := strings.TrimSpace(line[pos+len(marker):])
	var fm failMeta
	if errIdx := strings.Index(rest, " error="); errIdx >= 0 {
		fm.Error = RedactSecrets(strings.TrimSpace(rest[errIdx+7:]))
		rest = strings.TrimSpace(rest[:errIdx])
	}
	for _, tok := range strings.Fields(rest) {
		k, v, ok := strings.Cut(tok, "=")
		if !ok {
			continue
		}
		switch k {
		case "step":
			fm.Step = strings.TrimSpace(v)
		case "index":
			if n, err := strconv.Atoi(v); err == nil {
				fm.Index = n
			}
		case "total":
			if n, err := strconv.Atoi(v); err == nil {
				fm.Total = n
			}
		case "exit_code":
			fm.ExitCode = strings.TrimSpace(v)
		}
	}
	return fm, fm.Step != "" || fm.Error != ""
}

func parseFailMetaLines(lines []string) failMeta {
	var fm failMeta
	for _, raw := range lines {
		l := strings.TrimSpace(raw)
		k, v, ok := strings.Cut(l, "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "step":
			fm.Step = v
		case "index":
			if n, err := strconv.Atoi(v); err == nil {
				fm.Index = n
			}
		case "total":
			if n, err := strconv.Atoi(v); err == nil {
				fm.Total = n
			}
		case "exit_code":
			fm.ExitCode = v
		case "error":
			fm.Error = RedactSecrets(v)
		}
	}
	return fm
}

// parseLegacyStages infers best-effort stage progress from markerless legacy logs.
func parseLegacyStages(lines []string, ready, failed bool, fm failMeta) []BootstrapStage {
	var (
		linuxMax   int
		linuxMsg   = make(map[int]string)
		winMax     int
		winMsg     = make(map[int]string)
		reinstMax  int
		reinstMsg  = make(map[int]string)
		hasWindows bool
		hasLinux   bool
	)

	for _, l := range lines {
		low := strings.ToLower(l)

		// Legacy Linux [1/8]..[8/8]
		if idx := strings.Index(low, "/8]"); idx > 0 {
			start := idx - 1
			if start >= 0 && low[start] >= '1' && low[start] <= '8' && (start == 0 || low[start-1] == '[') {
				n := int(low[start] - '0')
				// Map legacy numbering where [2/8] was duplicated and [5/8] was Tailscale verify
				mapped := n
				if n == 2 && strings.Contains(low, "gamer user") {
					mapped = 3
				} else if n == 3 && strings.Contains(low, "games disk") {
					mapped = 4
				} else if n == 4 && strings.Contains(low, "nvidia") {
					mapped = 5
				} else if n == 5 && strings.Contains(low, "tailscale") {
					mapped = 5
				}
				hasLinux = true
				if mapped > linuxMax {
					linuxMax = mapped
				}
				linuxMsg[mapped] = strings.TrimSpace(l)
			}
		}

		// Legacy Windows installer lines: "[cloudrig] Downloading <step>..." / "[cloudrig] Installing <step>..."
		for _, verb := range []string{"[cloudrig] downloading ", "[cloudrig] installing "} {
			if pos := strings.Index(low, verb); pos >= 0 {
				step := strings.TrimSpace(low[pos+len(verb):])
				step = strings.TrimRight(step, ".")
				norm := normalizeStageID(step)
				for _, d := range windowsStageDefs {
					if d.ID == norm {
						hasWindows = true
						if d.Index > winMax {
							winMax = d.Index
						}
						winMsg[d.Index] = strings.TrimSpace(l)
					}
				}
			}
		}

		// Legacy Windows reinstall lines
		if strings.Contains(low, "starting windows 11 pro conversion") {
			if reinstMax < 1 {
				reinstMax = 1
			}
			reinstMsg[1] = strings.TrimSpace(l)
		} else if strings.Contains(low, "running reinstall.sh") {
			if reinstMax < 2 {
				reinstMax = 2
			}
			reinstMsg[2] = strings.TrimSpace(l)
		} else if strings.Contains(low, "reinstall.sh staged successfully") {
			if reinstMax < 3 {
				reinstMax = 3
			}
			reinstMsg[3] = strings.TrimSpace(l)
		}
	}

	if fm.Step != "" {
		norm := normalizeStageID(fm.Step)
		for _, d := range windowsStageDefs {
			if d.ID == norm {
				hasWindows = true
				if d.Index > winMax {
					winMax = d.Index
				}
			}
		}
		for _, d := range linuxStageDefs {
			if d.ID == norm && !hasWindows {
				hasLinux = true
				if d.Index > linuxMax {
					linuxMax = d.Index
				}
			}
		}
	}

	var (
		defs   []stageDef
		maxIdx int
		msgs   map[int]string
	)
	switch {
	case hasWindows:
		defs, maxIdx, msgs = windowsStageDefs, winMax, winMsg
	case hasLinux:
		defs, maxIdx, msgs = linuxStageDefs, linuxMax, linuxMsg
	case reinstMax > 0:
		defs, maxIdx, msgs = reinstallStageDefs, reinstMax, reinstMsg
	default:
		return nil
	}

	failIdx := 0
	if failed && fm.Step != "" {
		norm := normalizeStageID(fm.Step)
		for _, d := range defs {
			if d.ID == norm {
				failIdx = d.Index
				break
			}
		}
	}
	if failed && failIdx == 0 {
		failIdx = maxIdx
	}

	stages := make([]BootstrapStage, 0, len(defs))
	for _, d := range defs {
		st := BootstrapStage{
			ID:      d.ID,
			Name:    d.Name,
			Index:   d.Index,
			Total:   d.Total,
			State:   "pending",
			Message: RedactSecrets(msgs[d.Index]),
		}
		switch {
		case ready && !failed:
			st.State = "ok"
		case failed && failIdx > 0:
			if d.Index < failIdx {
				st.State = "ok"
			} else if d.Index == failIdx {
				st.State = "failed"
				if fm.Error != "" {
					st.Message = fm.Error
				}
			} else {
				st.State = "skipped"
			}
		case d.Index < maxIdx:
			st.State = "ok"
		case d.Index == maxIdx:
			st.State = "running"
		}
		stages = append(stages, st)
	}
	return stages
}

func finalizeBootstrapStatus(host, source string, ready, failed bool, stageLines, allLines []string, fm failMeta, lines []string) *BootstrapStatus {
	byID := make(map[string]BootstrapStage)
	byIndex := make(map[int]BootstrapStage)
	seenIDs := make(map[string]bool)
	maxTotal := 0

	// Scan both dedicated stageLines and allLines for [cloudrig:stage] markers and inline failures.
	processLine := func(l string) {
		if st, ok := parseStructuredStageLine(l); ok {
			if st.Total > maxTotal {
				maxTotal = st.Total
			}
			if st.ID != "" {
				seenIDs[st.ID] = true
				byID[st.ID] = st
			}
			if st.Index > 0 {
				byIndex[st.Index] = st
			}
			if st.State == "failed" {
				failed = true
				ready = false
				if fm.Step == "" {
					fm.Step = st.ID
				}
				if fm.Index == 0 && st.Index > 0 {
					fm.Index = st.Index
				}
				if fm.Total == 0 && st.Total > 0 {
					fm.Total = st.Total
				}
				if fm.Error == "" && st.Message != "" {
					fm.Error = st.Message
				}
			}
		}
		if inlineFM, ok := parseInlineFailureLine(l); ok {
			failed = true
			ready = false
			if inlineFM.Step != "" {
				fm.Step = inlineFM.Step
			}
			if inlineFM.Index > 0 {
				fm.Index = inlineFM.Index
			}
			if inlineFM.Total > 0 {
				fm.Total = inlineFM.Total
			}
			if inlineFM.ExitCode != "" {
				fm.ExitCode = inlineFM.ExitCode
			}
			if inlineFM.Error != "" {
				fm.Error = inlineFM.Error
			}
		}
	}

	for _, l := range stageLines {
		processLine(l)
	}
	for _, l := range allLines {
		processLine(l)
	}

	var stages []BootstrapStage
	if len(byID) > 0 || len(byIndex) > 0 {
		if fm.Total > maxTotal {
			maxTotal = fm.Total
		}
		defs := stageDefsForTotal(maxTotal, seenIDs)
		if len(defs) > 0 {
			// Find failed stage index (if any) so subsequent stages become "skipped".
			failIdx := 0
			if failed {
				if fm.Index > 0 {
					failIdx = fm.Index
				}
				if failIdx == 0 && fm.Step != "" {
					norm := normalizeStageID(fm.Step)
					for _, d := range defs {
						if d.ID == norm {
							failIdx = d.Index
							break
						}
					}
				}
				if failIdx == 0 {
					for _, d := range defs {
						if s, ok := byID[d.ID]; ok && s.State == "failed" {
							failIdx = d.Index
							break
						}
						if s, ok := byIndex[d.Index]; ok && s.State == "failed" {
							failIdx = d.Index
							break
						}
					}
				}
			}

			stages = make([]BootstrapStage, 0, len(defs))
			for _, d := range defs {
				st := BootstrapStage{
					ID:    d.ID,
					Name:  d.Name,
					Index: d.Index,
					Total: d.Total,
					State: "pending",
				}
				if parsed, ok := byID[d.ID]; ok {
					st.State = parsed.State
					st.Message = parsed.Message
				} else if parsed, ok := byIndex[d.Index]; ok {
					st.State = parsed.State
					st.Message = parsed.Message
				}

				if failed && failIdx > 0 {
					if d.Index == failIdx {
						st.State = "failed"
						if fm.Error != "" {
							st.Message = fm.Error
						}
					} else if d.Index > failIdx && (st.State == "pending" || st.State == "") {
						st.State = "skipped"
					}
				} else if ready && !failed && (st.State == "pending" || st.State == "running") {
					st.State = "ok"
				}
				stages = append(stages, st)
			}
		} else {
			// Unknown custom stage set: preserve deterministic order by Index then ID.
			for _, st := range byID {
				st.Name = lookupStageName(st.ID, nil)
				stages = append(stages, st)
			}
			slices.SortFunc(stages, func(a, b BootstrapStage) int {
				if a.Index != b.Index {
					return a.Index - b.Index
				}
				return strings.Compare(a.ID, b.ID)
			})
		}
	} else {
		stages = parseLegacyStages(allLines, ready, failed, fm)
	}

	hasWarn := false
	var failedStageObj *BootstrapStage
	for i := range stages {
		if stages[i].State == "warn" {
			hasWarn = true
		}
		if stages[i].State == "failed" {
			failed = true
			ready = false
			failedStageObj = &stages[i]
		}
	}

	overall := "installing"
	if failed {
		overall = "failed"
		ready = false
	} else if ready {
		if hasWarn {
			overall = "degraded"
		} else {
			overall = "ready"
		}
	}

	bs := &BootstrapStatus{
		Host:         host,
		Ready:        ready && !failed,
		Failed:       failed,
		OverallState: overall,
		Source:       source,
		Stages:       stages,
		Lines:        lines,
	}

	if failed {
		if failedStageObj != nil {
			if failedStageObj.Index > 0 && failedStageObj.Total > 0 {
				bs.FailedStage = fmt.Sprintf("Stage %d of %d failed: %s", failedStageObj.Index, failedStageObj.Total, failedStageObj.Name)
			} else {
				bs.FailedStage = fmt.Sprintf("Stage failed: %s", failedStageObj.Name)
			}
			if fm.Error != "" {
				bs.FailureReason = fm.Error
			} else if failedStageObj.Message != "" {
				bs.FailureReason = failedStageObj.Message
			}
			bs.RecoveryHint = recoveryHintForStep(failedStageObj.ID, bs.FailureReason)
		} else {
			stepName := lookupStageName(fm.Step, nil)
			if fm.Index > 0 && fm.Total > 0 {
				bs.FailedStage = fmt.Sprintf("Stage %d of %d failed: %s", fm.Index, fm.Total, stepName)
			} else if fm.Step != "" {
				bs.FailedStage = fmt.Sprintf("Stage failed: %s", stepName)
			} else {
				bs.FailedStage = "Bootstrap failed"
			}
			bs.FailureReason = fm.Error
			bs.RecoveryHint = recoveryHintForStep(fm.Step, fm.Error)
		}
		if bs.FailureReason == "" {
			if fm.ExitCode != "" {
				bs.FailureReason = fmt.Sprintf("Provisioning failed with exit code %s. Ready marker was skipped.", fm.ExitCode)
			} else {
				bs.FailureReason = "Provisioning failed. Ready marker was skipped."
			}
		}
	}

	return bs
}

// containsASCIIFold reports whether s contains substr using ASCII case-folding.
func containsASCIIFold(s, substr string) bool {
	n := len(substr)
	if n == 0 {
		return true
	}
	if len(s) < n {
		return false
	}
	for i := 0; i <= len(s)-n; i++ {
		matched := true
		for j := 0; j < n; j++ {
			a := s[i+j]
			b := substr[j]
			if a >= 'A' && a <= 'Z' {
				a += 'a' - 'A'
			}
			if b >= 'A' && b <= 'Z' {
				b += 'a' - 'A'
			}
			if a != b {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

// ParseConsoleBootstrapStatus parses raw GCP Serial Port 1 or AWS EC2 console
// output into a structured BootstrapStatus with stages, failure metadata, and
// up to 40 relevant redacted console lines.
func ParseConsoleBootstrapStatus(host, source, raw string) *BootstrapStatus {
	const maxLines = 40
	var (
		relevant    []string
		nonEmpty    []string
		allRelevant []string
		statusKnown bool
		ready       bool
		failed      bool
	)

	// Pass 1 (reverse): determine latest ready/failed status and trailing 40 relevant lines.
	rem := raw
	for {
		var line string
		if idx := strings.LastIndexByte(rem, '\n'); idx >= 0 {
			line = rem[idx+1:]
			rem = rem[:idx]
		} else {
			line = rem
			rem = ""
		}

		t := strings.TrimSpace(line)
		if t != "" {
			if strings.IndexByte(t, '\r') >= 0 {
				t = strings.ReplaceAll(t, "\r", "")
			}

			if !statusKnown && containsASCIIFold(t, "cloudrig") {
				isFailureLine := containsASCIIFold(t, "[cloudrig] bootstrap failed") ||
					containsASCIIFold(t, "cloudrig-failed") ||
					(containsASCIIFold(t, "[cloudrig:stage]") && containsASCIIFold(t, "state=failed"))
				isReadyLine := !isFailureLine && (containsASCIIFold(t, "[cloudrig] bootstrap complete") ||
					(containsASCIIFold(t, "cloudrig-ready") &&
						!containsASCIIFold(t, "remove-item") &&
						!containsASCIIFold(t, "if not exist") &&
						!containsASCIIFold(t, "not created") &&
						!containsASCIIFold(t, "skipping")))
				if isFailureLine {
					failed = true
					statusKnown = true
				} else if isReadyLine {
					ready = true
					statusKnown = true
				}
			}

			isRelevant := containsASCIIFold(t, "[cloudrig]") ||
				containsASCIIFold(t, "[cloudrig:stage]") ||
				containsASCIIFold(t, "cloudrig-failed") ||
				containsASCIIFold(t, "startup-script") ||
				containsASCIIFold(t, "reinstall") ||
				containsASCIIFold(t, "setupcomplete") ||
				containsASCIIFold(t, "tailscale") ||
				containsASCIIFold(t, "sunshine") ||
				containsASCIIFold(t, "nvidia") ||
				containsASCIIFold(t, "gcemetadatascripts") ||
				containsASCIIFold(t, "cloud-init") ||
				containsASCIIFold(t, "ec2launch")

			if isRelevant {
				allRelevant = append(allRelevant, t)
				if len(relevant) < maxLines {
					if relevant == nil {
						relevant = make([]string, 0, maxLines)
					}
					relevant = append(relevant, t)
				}
			} else if len(relevant) == 0 && len(nonEmpty) < maxLines {
				if nonEmpty == nil {
					nonEmpty = make([]string, 0, maxLines)
				}
				nonEmpty = append(nonEmpty, t)
			}
		}

		if len(rem) == 0 {
			break
		}
	}

	chosen := relevant
	if len(chosen) == 0 {
		chosen = nonEmpty
	}
	if len(chosen) == 0 {
		chosen = []string{"VM is booting — waiting for first-boot startup script output on Serial Port 1..."}
	} else {
		slices.Reverse(chosen)
	}
	for i, line := range chosen {
		chosen[i] = RedactSecrets(line)
	}

	slices.Reverse(allRelevant)
	return finalizeBootstrapStatus(host, source, ready && !failed, failed, nil, allRelevant, failMeta{}, chosen)
}
