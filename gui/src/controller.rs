use crate::backend;
use crate::display;
use crate::regions::{
    aws_region_label, format_region_label_with_latency, gcp_region_from_zone, gcp_region_label,
    gcp_zone_label, latency_tier, sort_regions_by_latency,
};
use crate::settings;
use crate::state::{
    self, AwsDiscovery, AwsSpendReport, BackendEvent, BootstrapStatus, BoxStatus,
    ClipboardCopyKind, CloudVmInfo, Currency, DepStatus, ErrorRecovery, GcpDiscovery, GcpPreset,
    GcpSpendReport, LatencyReport, OwnStatus, Provider, QuotaItem, QuotaReport, SessionPhase,
    SnapshotInfo, UpdateCapability, UpdateError, UpdateErrorKind, UpdateInfo,
};
use crate::updater;
use crate::validation;
use crate::{
    ActiveVmRow, AppLogic, AppState, AppWindow, BootstrapStageRow, DepRow, DiskRow, GpuPresetRow,
    LogRow, QuotaRow, ResourceRow, SnapshotRow, APP_VERSION,
};
use slint::{ComponentHandle, Model, ModelRc, SharedString, Timer, TimerMode, VecModel, Weak};
use std::cell::RefCell;
use std::collections::{BTreeMap, HashMap, VecDeque};
use std::rc::{Rc, Weak as RcWeak};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::mpsc::{self, Receiver, Sender};
use std::sync::{Arc, Mutex};
use std::thread;
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

const MAX_LOG_LINES: usize = 600;
const LOGS_TAB_INDEX: i32 = 6;
const DEFAULT_FX_RATE: f64 = 4.45;
const FAST_POLL_INTERVAL: Duration = Duration::from_secs(5);
const STEADY_POLL_INTERVAL: Duration = Duration::from_secs(30);
const MAX_CONSECUTIVE_STATUS_ERRORS: u32 = 3;
const DEFAULT_TOAST_TIMEOUT_SECS: u64 = 4;
const SESSION_TIMER_INTERVAL: Duration = Duration::from_secs(1);
const BOOTSTRAP_POLL_INTERVAL: Duration = Duration::from_secs(15);
const BOOTSTRAP_POLL_MAX_DURATION: Duration = Duration::from_secs(10 * 60);

pub(crate) fn is_create_vm_action_message(message: &str) -> bool {
    if message.contains("Snapshot") {
        return false;
    }
    message.contains("Create Cloud VM")
        || message.contains("Create Box")
        || message.contains("Retry Spot Create")
        || message.contains("Launch On-Demand")
}

pub(crate) fn is_start_and_play_readiness_timeout(was_boot_wait: bool, message: &str) -> bool {
    let lower = message.to_ascii_lowercase();
    (was_boot_wait || lower.contains("start & play"))
        && (lower.contains("timed out")
            || lower.contains("last completed stage")
            || lower.contains("not listening on port 47989")
            || lower.contains("not online yet"))
}

pub(crate) fn is_vm_stopped_or_deleted_state(state: &str) -> bool {
    let upper = state.trim().to_ascii_uppercase();
    matches!(
        upper.as_str(),
        "" | "STOPPED"
            | "TERMINATED"
            | "STOPPING"
            | "SHUTTING-DOWN"
            | "SUSPENDED"
            | "NOT_FOUND"
            | "NOT_CREATED"
    )
}

#[cfg(test)]
pub(crate) fn is_valid_pair_pin(pin: &str) -> bool {
    validation::validate_pair_pin(pin).is_none()
}

const SESSION_WARN_10M_SECS: u64 = 10 * 60;
const SESSION_WARN_2M_SECS: u64 = 2 * 60;

#[derive(Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord)]
enum SessionWarningLevel {
    None = 0,
    Warn10m = 1,
    Crit2m = 2,
}

pub(crate) fn status_poll_interval(
    boot_wait_active: bool,
    setup_incomplete: bool,
    status: &BoxStatus,
) -> Option<Duration> {
    if boot_wait_active || setup_incomplete {
        return None;
    }
    let state_upper = status.state.trim().to_ascii_uppercase();
    if matches!(
        state_upper.as_str(),
        "" | "STOPPED" | "TERMINATED" | "NOT_FOUND"
    ) {
        return None;
    }
    let transitional = matches!(
        state_upper.as_str(),
        "PROVISIONING"
            | "STAGING"
            | "PENDING"
            | "STARTING"
            | "STOPPING"
            | "REPAIRING"
            | "SHUTTING-DOWN"
    );
    if transitional || (state_upper == "RUNNING" && !status.sunshine_ready) {
        Some(FAST_POLL_INTERVAL)
    } else {
        Some(STEADY_POLL_INTERVAL)
    }
}

pub(crate) fn extract_parenthesized_value(text: &str) -> Option<String> {
    let start = text.find('(')?;
    let rest = &text[start + 1..];
    let end = rest.find(')')?;
    let val = rest[..end].trim();
    if val.is_empty() {
        None
    } else {
        Some(val.to_string())
    }
}

pub(crate) fn format_elapsed_mm_ss(elapsed: Duration) -> String {
    let secs = elapsed.as_secs();
    format!("{:02}:{:02}", secs / 60, secs % 60)
}

fn toast_timeout_secs_from_index(idx: i32) -> u64 {
    match idx {
        1 => 10,
        2 => 20,
        3 => 0,
        _ => DEFAULT_TOAST_TIMEOUT_SECS,
    }
}

fn toast_timeout_index_from_secs(secs: u64) -> i32 {
    match secs {
        0 => 3,
        10 => 1,
        20 => 2,
        _ => 0,
    }
}

fn parse_toast_timeout_secs(raw: &str) -> u64 {
    match raw.trim().parse::<u64>() {
        Ok(0) => 0,
        Ok(10) => 10,
        Ok(20) => 20,
        Ok(4) => 4,
        _ => DEFAULT_TOAST_TIMEOUT_SECS,
    }
}

struct ToastTimer {
    expires_at: Option<Instant>,
    remaining: Option<Duration>,
    paused: bool,
    timeout_secs: u64,
}

impl ToastTimer {
    fn new() -> Self {
        Self {
            expires_at: None,
            remaining: None,
            paused: false,
            timeout_secs: DEFAULT_TOAST_TIMEOUT_SECS,
        }
    }

    fn timeout_secs(&self) -> u64 {
        self.timeout_secs
    }

    fn set_timeout_secs(&mut self, secs: u64) {
        self.timeout_secs = secs;
        if secs == 0 {
            self.expires_at = None;
            self.remaining = None;
        }
    }

    fn show(&mut self, ok: bool, already_paused: bool, now: Instant) {
        self.paused = already_paused;
        self.remaining = None;
        if !ok || self.timeout_secs == 0 {
            // Error toasts and disabled auto-dismiss stay visible until dismissed.
            self.expires_at = None;
        } else {
            let duration = Duration::from_secs(self.timeout_secs);
            if already_paused {
                self.expires_at = None;
                self.remaining = Some(duration);
            } else {
                self.expires_at = Some(now + duration);
            }
        }
    }

    fn set_paused(&mut self, paused: bool, now: Instant) {
        if self.paused == paused {
            return;
        }
        self.paused = paused;
        if paused {
            if let Some(exp) = self.expires_at.take() {
                self.remaining = Some(exp.saturating_duration_since(now));
            }
        } else if let Some(rem) = self.remaining.take() {
            if self.timeout_secs > 0 {
                self.expires_at = Some(now + rem);
            }
        }
    }

    fn dismiss(&mut self) {
        self.expires_at = None;
        self.remaining = None;
        self.paused = false;
    }

    fn next_timeout(&self, now: Instant) -> Option<Duration> {
        if self.paused {
            return None;
        }
        self.expires_at
            .map(|exp| exp.saturating_duration_since(now))
    }

    fn check_expired(&mut self, now: Instant) -> bool {
        if self.paused {
            return false;
        }
        if let Some(exp) = self.expires_at {
            if now >= exp {
                self.expires_at = None;
                self.remaining = None;
                return true;
            }
        }
        false
    }
}

thread_local! {
    static ACTIVE_CONTROLLER: RefCell<Option<RcWeak<RefCell<AppController>>>> =
        const { RefCell::new(None) };
}

pub(crate) struct CoalescingEventQueue<T> {
    queue: Mutex<VecDeque<T>>,
    wakeup_scheduled: AtomicBool,
}

impl<T> CoalescingEventQueue<T> {
    pub(crate) fn new() -> Self {
        Self {
            queue: Mutex::new(VecDeque::new()),
            wakeup_scheduled: AtomicBool::new(false),
        }
    }

    /// Pushes an event into the shared queue and returns `true` only when the
    /// wakeup flag transitions from `false` to `true`, coalescing burst events
    /// into a single UI-thread wakeup.
    pub(crate) fn push(&self, event: T) -> bool {
        let mut q = self.queue.lock().unwrap_or_else(|e| e.into_inner());
        q.push_back(event);
        !self.wakeup_scheduled.swap(true, Ordering::AcqRel)
    }

    /// Resets the wakeup flag if scheduling a UI-thread wakeup failed.
    pub(crate) fn reset_wakeup(&self) {
        let _q = self.queue.lock().unwrap_or_else(|e| e.into_inner());
        self.wakeup_scheduled.store(false, Ordering::Release);
    }

    /// Drains all queued events until empty, clearing the wakeup flag under
    /// the queue lock so concurrent pushes cannot lose a wakeup.
    pub(crate) fn drain(&self, mut handle: impl FnMut(T)) {
        loop {
            let batch = {
                let mut q = self.queue.lock().unwrap_or_else(|e| e.into_inner());
                if q.is_empty() {
                    self.wakeup_scheduled.store(false, Ordering::Release);
                    break;
                }
                std::mem::take(&mut *q)
            };
            for ev in batch {
                handle(ev);
            }
        }
    }
}

fn spawn_event_relay<T, F>(
    rx: Receiver<T>,
    event_queue: Arc<CoalescingEventQueue<T>>,
    mut wake_ui: F,
) -> thread::JoinHandle<()>
where
    T: Send + 'static,
    F: FnMut() -> bool + Send + 'static,
{
    thread::Builder::new()
        .name("backend-event-relay".into())
        .spawn(move || {
            while let Ok(ev) = rx.recv() {
                if event_queue.push(ev) && !wake_ui() {
                    event_queue.reset_wakeup();
                }
            }
        })
        .expect("failed to spawn backend-event-relay thread")
}

const PRESET_TIMEZONES: &[&str] = &[
    "Asia/Kuala_Lumpur",
    "Asia/Singapore",
    "Asia/Tokyo",
    "Asia/Seoul",
    "Asia/Hong_Kong",
    "Asia/Bangkok",
    "Asia/Jakarta",
    "Asia/Kolkata",
    "Australia/Sydney",
    "Europe/London",
    "Europe/Berlin",
    "America/New_York",
    "America/Chicago",
    "America/Los_Angeles",
    "UTC",
];
const CUSTOM_TIMEZONE_INDEX: i32 = 15;

#[derive(Debug, Clone)]
struct ActiveVmTarget {
    name: String,
    location: String,
    instance_id: String,
    is_selected: bool,
    discovered: Option<CloudVmInfo>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum PostSaveAction {
    None,
    RefreshCloud,
    CreateBox,
    StartBox,
    SyncWatchdogLimits,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum RecoveryKind {
    None,
    Stockout,
    Bootstrap,
    Auth,
    Generic,
}

impl RecoveryKind {
    fn as_str(self) -> &'static str {
        match self {
            Self::None => "none",
            Self::Stockout => "stockout",
            Self::Bootstrap => "bootstrap",
            Self::Auth => "auth",
            Self::Generic => "generic",
        }
    }

    fn from_error_str(raw: &str) -> Self {
        match backend::classify_error_kind(raw) {
            "stockout" => Self::Stockout,
            "bootstrap" => Self::Bootstrap,
            "auth" => Self::Auth,
            _ => Self::Generic,
        }
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
struct PendingAction {
    args: Vec<String>,
    label: String,
}

#[derive(Debug, Clone, PartialEq, Eq)]
enum PendingConfirmAction {
    StartAndPlay,
    CreateOrStartBox,
    SaveAndCreateBox,
    StopBox,
    StopSpecificVm {
        name: String,
        location: String,
        instance_id: String,
    },
    BakeGcpImage,
    DestroyBox,
    CreateGcpSnapshot,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum ActiveActionKind {
    DepInstall,
    CloudInventory,
    CloudVmState,
    LocalStream,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
struct PostActionRefresh {
    fetch_status: bool,
    fetch_discover: bool,
    fetch_deps: bool,
    fetch_config: bool,
}

impl PostActionRefresh {
    fn for_action(kind: ActiveActionKind, ok: bool, message: &str) -> Self {
        match kind {
            ActiveActionKind::DepInstall => Self {
                fetch_status: false,
                fetch_discover: false,
                fetch_deps: true,
                fetch_config: false,
            },
            ActiveActionKind::CloudInventory => Self {
                fetch_status: true,
                fetch_discover: true,
                fetch_deps: false,
                fetch_config: ok
                    && (message.contains("Custom")
                        || message.contains("Create")
                        || message.contains("On-Demand")),
            },
            ActiveActionKind::CloudVmState => Self {
                fetch_status: true,
                fetch_discover: false,
                fetch_deps: false,
                fetch_config: false,
            },
            ActiveActionKind::LocalStream => Self {
                fetch_status: false,
                fetch_discover: false,
                fetch_deps: false,
                fetch_config: false,
            },
        }
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum PendingNav {
    Tab(i32),
    ConfigSection(i32),
    Provider(Provider),
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum ConfigSection {
    Gcp,
    Aws,
    Windows,
    Own,
    Streaming,
    Safety,
}

#[derive(Debug, Clone, Copy, Default)]
struct DirtySections {
    gcp: bool,
    aws: bool,
    windows: bool,
    own: bool,
    streaming: bool,
    safety: bool,
}

impl DirtySections {
    fn from_state(state: &AppState<'_>) -> Self {
        Self {
            gcp: state.get_gcp_dirty(),
            aws: state.get_aws_dirty(),
            windows: state.get_windows_dirty(),
            own: state.get_own_dirty(),
            streaming: state.get_streaming_dirty(),
            safety: state.get_safety_dirty(),
        }
    }

    fn any(self) -> bool {
        self.gcp || self.aws || self.windows || self.own || self.streaming || self.safety
    }

    fn is_dirty(self, section: ConfigSection) -> bool {
        match section {
            ConfigSection::Gcp => self.gcp,
            ConfigSection::Aws => self.aws,
            ConfigSection::Windows => self.windows,
            ConfigSection::Own => self.own,
            ConfigSection::Streaming => self.streaming,
            ConfigSection::Safety => self.safety,
        }
    }

    fn dirty_labels(self) -> Vec<&'static str> {
        let mut labels = Vec::new();
        if self.gcp {
            labels.push("GCP");
        }
        if self.aws {
            labels.push("AWS");
        }
        if self.windows {
            labels.push("Windows");
        }
        if self.own {
            labels.push("Own PC");
        }
        if self.streaming {
            labels.push("Streaming");
        }
        if self.safety {
            labels.push("Safety");
        }
        labels
    }
}

#[derive(Clone, Debug)]
struct StoredLog {
    text: SharedString,
    level: SharedString,
    is_error: bool,
    is_warn_or_error: bool,
    is_ui_or_config: bool,
}

impl StoredLog {
    fn from_formatted(line: String) -> Self {
        let is_error = line.contains("[ERROR]") || line.contains("[ERR]");
        let is_warn = line.contains("[WARN]");
        let is_ui_or_config = line.contains("[UI]") || line.contains("[CONFIG]");
        let level = if is_error {
            "error"
        } else if line.contains("[OK]") {
            "ok"
        } else if is_warn {
            "warn"
        } else if is_ui_or_config {
            "ui"
        } else {
            "info"
        };
        Self {
            text: SharedString::from(line),
            level: SharedString::from(level),
            is_error,
            is_warn_or_error: is_error || is_warn,
            is_ui_or_config,
        }
    }

    fn matches_filter(&self, filter_index: i32) -> bool {
        match filter_index {
            1 => self.is_warn_or_error,
            2 => self.is_ui_or_config,
            3 => !self.is_ui_or_config,
            _ => true,
        }
    }

    fn to_log_row(&self) -> LogRow {
        LogRow {
            text: self.text.clone(),
            level: self.level.clone(),
        }
    }
}

#[derive(Clone, Debug)]
struct AppendDelta {
    appended: StoredLog,
    evicted: Option<StoredLog>,
}

fn apply_all_logs_delta(
    all_logs_model: &VecModel<LogRow>,
    delta: &AppendDelta,
    filter_index: i32,
    newest_first: bool,
) -> bool {
    let mut changed = false;
    if let Some(evicted) = &delta.evicted {
        if evicted.matches_filter(filter_index) {
            let count = all_logs_model.row_count();
            if count > 0 {
                let remove_idx = if newest_first { count - 1 } else { 0 };
                all_logs_model.remove(remove_idx);
                changed = true;
            }
        }
    }
    if delta.appended.matches_filter(filter_index) {
        let row = delta.appended.to_log_row();
        if newest_first {
            all_logs_model.insert(0, row);
        } else {
            all_logs_model.push(row);
        }
        changed = true;
    }
    changed
}

struct LogBuffer {
    entries: VecDeque<StoredLog>,
    recent_log_dedup: HashMap<String, Instant>,
    error_count: usize,
    max_lines: usize,
}

impl LogBuffer {
    fn new(max_lines: usize) -> Self {
        Self {
            entries: VecDeque::with_capacity(max_lines.min(MAX_LOG_LINES)),
            recent_log_dedup: HashMap::new(),
            error_count: 0,
            max_lines,
        }
    }

    fn append(&mut self, line: String) -> Option<AppendDelta> {
        self.append_at(line, Instant::now(), AppController::utc_hms)
    }

    fn append_at(
        &mut self,
        line: String,
        now: Instant,
        utc_hms: impl FnOnce() -> String,
    ) -> Option<AppendDelta> {
        let (has_ts, body) = parse_log_line(&line);
        if body.is_empty() {
            return None;
        }

        // Deduplicate identical messages arriving within 5 seconds (e.g., overlapping status + discovery warnings)
        if let Some(&prev) = self.recent_log_dedup.get(&body) {
            if now.duration_since(prev) < Duration::from_secs(5) {
                return None;
            }
        }
        self.recent_log_dedup.insert(body.clone(), now);
        if self.recent_log_dedup.len() > 200 {
            self.recent_log_dedup
                .retain(|_, ts| now.duration_since(*ts) < Duration::from_secs(15));
        }
        if self.max_lines == 0 {
            return None;
        }

        let formatted = if has_ts {
            line
        } else {
            format!("[{}] {}", utc_hms(), body)
        };
        let entry = StoredLog::from_formatted(formatted);
        if entry.is_error {
            self.error_count += 1;
        }
        let appended = entry.clone();
        self.entries.push_back(entry);
        let mut evicted = None;
        while self.entries.len() > self.max_lines {
            if let Some(old) = self.entries.pop_front() {
                if old.is_error {
                    self.error_count = self.error_count.saturating_sub(1);
                }
                evicted = Some(old);
            }
        }
        Some(AppendDelta { appended, evicted })
    }

    #[cfg(test)]
    fn clear(&mut self) {
        self.entries.clear();
        self.error_count = 0;
    }

    fn take_entries(&mut self) -> VecDeque<StoredLog> {
        self.error_count = 0;
        std::mem::take(&mut self.entries)
    }

    fn restore_prefix(&mut self, mut backup: VecDeque<StoredLog>) {
        backup.append(&mut self.entries);
        while backup.len() > self.max_lines {
            backup.pop_front();
        }
        self.error_count = backup.iter().filter(|e| e.is_error).count();
        self.entries = backup;
    }

    fn len(&self) -> usize {
        self.entries.len()
    }

    fn is_empty(&self) -> bool {
        self.entries.is_empty()
    }

    fn error_count(&self) -> usize {
        self.error_count
    }

    fn iter_texts(&self) -> impl Iterator<Item = &str> {
        self.entries.iter().map(|entry| entry.text.as_str())
    }

    fn collect_rows(&self, filter_index: i32, newest_first: bool) -> Vec<LogRow> {
        let mut filtered = Vec::with_capacity(self.entries.len());

        for entry in &self.entries {
            if entry.matches_filter(filter_index) {
                filtered.push(entry.to_log_row());
            }
        }

        if newest_first {
            filtered.reverse();
        }

        filtered
    }
}

pub struct AppController {
    provider: Provider,
    provider_generation: u64,
    target_generation: u64,
    status_target_generation: Option<u64>,
    currency: Currency,
    backend_ok: bool,
    config_loaded: bool,
    checking_backend: bool,
    backend_bin_path: String,
    copying_logs: bool,
    pairing_in_flight: bool,
    last_action_is_pair: bool,
    pending_pairing_recovery: Option<String>,
    action_in_flight: bool,
    active_action_ui_kind: String,
    cloud_synced: bool,
    cloud_syncing: bool,
    status_synced: bool,
    discovery_synced: bool,
    saving_config_count: usize,
    pending_save_entries: VecDeque<(String, Vec<(String, String)>)>,
    dep_installing: bool,
    post_save_action: PostSaveAction,
    pending_action: Option<PendingAction>,
    pending_action_boot_wait: bool,
    pending_confirm_action: Option<PendingConfirmAction>,
    updating: bool,
    testing_latency: bool,
    testing_credentials: bool,
    preflight_in_flight: bool,
    pending_start_and_play: Option<(Vec<String>, String)>,
    update_check_manual: bool,
    gpu_filter_index: i32,
    selected_gpu_type_index: i32,
    selected_gpu_count: f64,
    aws_selected_gpu_count: f64,
    gpu_count_options: Vec<String>,
    gpu_type_options: Vec<String>,
    selected_vm_name: Option<String>,

    status: BoxStatus,
    own_status: OwnStatus,
    own_status_checking: bool,
    own_check_manual: bool,
    own_waking: bool,
    config: BTreeMap<String, String>,
    cached_secret_values: Vec<String>,
    deps: Vec<DepStatus>,
    bootstrap: BootstrapStatus,
    snapshots: Vec<SnapshotInfo>,
    gcp_disc: Option<GcpDiscovery>,
    aws_disc: Option<AwsDiscovery>,
    quota_report: Option<QuotaReport>,
    aws_spend: Option<AwsSpendReport>,
    gcp_spend: Option<GcpSpendReport>,
    gcp_latency: Option<LatencyReport>,
    aws_latency: Option<LatencyReport>,
    update_info: Option<UpdateInfo>,
    detected_display: Option<display::DisplayMode>,

    gcp_all_zones: Vec<String>,
    region_codes: Vec<String>,
    zone_codes: Vec<String>,
    hours_per_week: f32,
    running_since: Option<Instant>,
    running_started_unix: Option<i64>,
    boot_wait_active: bool,
    boot_wait_started_at: Option<Instant>,
    active_process: Option<Arc<backend::ActiveProcess>>,
    next_action_id: u64,
    active_action_id: Option<u64>,
    active_action_kind: Option<ActiveActionKind>,
    session_id: Option<u64>,
    session_process: Option<Arc<backend::ActiveProcess>>,
    session_phase: SessionPhase,
    session_target: String,
    force_close_confirmed: bool,
    status_in_flight_gen: [Option<(u64, u64)>; 2],
    consecutive_status_errors: u32,
    status_poll_timer: Timer,
    boot_elapsed_timer: Timer,
    checking_bootstrap: bool,
    bootstrap_polling: bool,
    bootstrap_poll_started_at: Option<Instant>,
    bootstrap_poll_timer: Timer,
    ui_weak: Option<Weak<AppWindow>>,
    last_rendered_session_sec: Option<u64>,
    session_warning_level: SessionWarningLevel,
    session_warning_toast_level: SessionWarningLevel,
    session_warning_dismissed: bool,
    session_timer: Timer,
    env_path: String,
    log_filter_index: i32,
    log_newest_first: bool,
    toast_timer: ToastTimer,
    toast_slint_timer: Timer,
    logs: LogBuffer,
    cleared_logs_backup: VecDeque<StoredLog>,
    all_logs_model: Rc<VecModel<LogRow>>,
    all_logs_model_dirty: bool,
    pending_nav: Option<PendingNav>,
    active_error_recovery: Option<ErrorRecovery>,
    pending_budget_override: Option<(Vec<String>, String, bool)>,
    session_budget_alert_shown: bool,
    session_budget_stop_triggered: bool,

    self_weak: Option<RcWeak<RefCell<Self>>>,
    tx: Sender<BackendEvent>,
    rx: Option<Receiver<BackendEvent>>,
    event_queue: Arc<CoalescingEventQueue<BackendEvent>>,
}

impl AppController {
    pub fn new() -> Self {
        let (tx, rx) = mpsc::channel();
        Self {
            provider: Provider::Gcp,
            provider_generation: 1,
            target_generation: 1,
            status_target_generation: Some(1),
            currency: Currency::Myr,
            backend_ok: false,
            config_loaded: false,
            checking_backend: true,
            backend_bin_path: String::new(),
            copying_logs: false,
            pairing_in_flight: false,
            last_action_is_pair: false,
            pending_pairing_recovery: None,
            action_in_flight: false,
            active_action_ui_kind: String::new(),
            cloud_synced: false,
            cloud_syncing: true,
            status_synced: false,
            discovery_synced: false,
            saving_config_count: 0,
            pending_save_entries: VecDeque::new(),
            dep_installing: false,
            post_save_action: PostSaveAction::None,
            pending_action: None,
            pending_action_boot_wait: false,
            pending_confirm_action: None,
            updating: false,
            testing_latency: false,
            testing_credentials: false,
            preflight_in_flight: false,
            pending_start_and_play: None,
            update_check_manual: false,
            gpu_filter_index: 0,
            selected_gpu_type_index: 0,
            selected_gpu_count: 1.0,
            aws_selected_gpu_count: 1.0,
            gpu_count_options: Vec::new(),
            gpu_type_options: vec!["All GPUs".into()],
            selected_vm_name: None,
            status: BoxStatus::default(),
            own_status: OwnStatus::default(),
            own_status_checking: false,
            own_check_manual: false,
            own_waking: false,
            config: BTreeMap::new(),
            cached_secret_values: Vec::new(),
            deps: Vec::new(),
            bootstrap: BootstrapStatus::default(),
            snapshots: Vec::new(),
            gcp_disc: None,
            aws_disc: None,
            quota_report: None,
            aws_spend: None,
            gcp_spend: None,
            gcp_latency: None,
            aws_latency: None,
            update_info: None,
            detected_display: display::detect_primary_display(),
            gcp_all_zones: Vec::new(),
            region_codes: Vec::new(),
            zone_codes: Vec::new(),
            hours_per_week: 10.0,
            running_since: None,
            running_started_unix: None,
            boot_wait_active: false,
            boot_wait_started_at: None,
            active_process: None,
            next_action_id: 0,
            active_action_id: None,
            active_action_kind: None,
            session_id: None,
            session_process: None,
            session_phase: SessionPhase::Idle,
            session_target: String::new(),
            force_close_confirmed: false,
            status_in_flight_gen: [None, None],
            consecutive_status_errors: 0,
            status_poll_timer: Timer::default(),
            boot_elapsed_timer: Timer::default(),
            checking_bootstrap: false,
            bootstrap_polling: false,
            bootstrap_poll_started_at: None,
            bootstrap_poll_timer: Timer::default(),
            ui_weak: None,
            last_rendered_session_sec: None,
            session_warning_level: SessionWarningLevel::None,
            session_warning_toast_level: SessionWarningLevel::None,
            session_warning_dismissed: false,
            session_timer: Timer::default(),
            env_path: updater::env_file_path().display().to_string(),
            log_filter_index: 0,
            log_newest_first: true,
            toast_timer: ToastTimer::new(),
            toast_slint_timer: Timer::default(),
            logs: LogBuffer::new(MAX_LOG_LINES),
            cleared_logs_backup: VecDeque::new(),
            all_logs_model: Rc::new(VecModel::default()),
            all_logs_model_dirty: false,
            pending_nav: None,
            active_error_recovery: None,
            pending_budget_override: None,
            session_budget_alert_shown: false,
            session_budget_stop_triggered: false,
            self_weak: None,
            tx,
            rx: Some(rx),
            event_queue: Arc::new(CoalescingEventQueue::new()),
        }
    }

    pub fn init_and_bind(ui: &AppWindow) -> Rc<RefCell<Self>> {
        let controller = Rc::new(RefCell::new(Self::new()));
        let ctrl_weak = Rc::downgrade(&controller);
        controller.borrow_mut().self_weak = Some(ctrl_weak.clone());
        ACTIVE_CONTROLLER.with(|slot| {
            *slot.borrow_mut() = Some(ctrl_weak);
        });

        {
            let mut ctrl = controller.borrow_mut();
            ctrl.ui_weak = Some(ui.as_weak());
            match updater::migrate_legacy_env_if_needed() {
                Ok(Some(dest)) => {
                    ctrl.env_path = updater::env_file_path().display().to_string();
                    ctrl.push_log(
                        ui,
                        format!("[INFO] Migrated legacy .env to {}", dest.display()),
                    );
                }
                Ok(None) => {}
                Err(err) => {
                    ctrl.push_log(ui, format!("[WARN] Could not migrate legacy .env: {err}"));
                }
            }
            let state = ui.global::<AppState>();
            state.set_all_logs(ModelRc::from(Rc::clone(&ctrl.all_logs_model)));
            state.set_app_version(APP_VERSION.into());
            state.set_env_path(ctrl.env_path.clone().into());
            state.set_backend_ok(ctrl.backend_ok);
            state.set_checking_backend(true);
            state.set_backend_check_done(false);
            state.set_cloud_synced(ctrl.cloud_synced);
            state.set_cloud_syncing(ctrl.cloud_syncing);
            ctrl.sync_busy_state(ui);
            state.set_provider_index(ctrl.provider.to_index());
            state.set_currency_index(0);
            state.set_hours_per_week(ctrl.hours_per_week);
            state.set_github_token(updater::read_github_token().into());

            state.set_banner_ok(true);
            state.set_banner_text("Checking CloudRig backend...".into());
            backend::check_backend_async(ctrl.tx.clone());

            updater::check_for_updates(
                ctrl.tx.clone(),
                APP_VERSION.to_string(),
                updater::read_github_token(),
            );

            ctrl.update_setup_incomplete(ui);
            ctrl.sync_region_model(ui);
            ctrl.sync_disk_type_options(ui);
            ctrl.sync_hero_metrics(ui);
            ctrl.sync_vm_specs(ui);
            ctrl.sync_cost_estimator(ui);
            ctrl.sync_safety_schedule_preview(ui);
        }

        Self::bind_callbacks(ui, &controller);

        let (rx, event_queue) = {
            let mut ctrl = controller.borrow_mut();
            (ctrl.rx.take(), Arc::clone(&ctrl.event_queue))
        };
        if let Some(rx) = rx {
            let ui_weak = ui.as_weak();
            let _ = spawn_event_relay(rx, event_queue, move || {
                let ui_weak = ui_weak.clone();
                slint::invoke_from_event_loop(move || {
                    if let Some(window) = ui_weak.upgrade() {
                        let ctrl = ACTIVE_CONTROLLER
                            .with(|slot| slot.borrow().as_ref().and_then(|w| w.upgrade()));
                        if let Some(ctrl_rc) = ctrl {
                            ctrl_rc.borrow_mut().poll_events(&window);
                        }
                    }
                })
                .is_ok()
            });
        }

        controller
    }

    fn bind_callbacks(ui: &AppWindow, ctrl_rc: &Rc<RefCell<Self>>) {
        let logic = ui.global::<AppLogic>();

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_select_provider(move |idx| {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut()
                        .select_provider(&ui, Provider::from_index(idx));
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_request_tab_switch(move |tab| {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().request_tab_switch(&ui, tab);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_request_config_section(move |section| {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().request_config_section(&ui, section);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_discard_unsaved_changes(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().discard_unsaved_changes(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_unsaved_modal_save(move || {
                if let Some(ui) = weak.upgrade() {
                    let mut c = ctrl.borrow_mut();
                    ui.global::<AppState>().set_unsaved_modal_open(false);
                    if !c.validate_all_inputs(&ui) {
                        c.pending_nav = None;
                        let msg = "Fix invalid settings before saving.";
                        let state = ui.global::<AppState>();
                        state.set_banner_ok(false);
                        state.set_banner_text(msg.into());
                        c.show_toast(&ui, false, msg);
                        return;
                    }
                    if c.backend_ok {
                        c.save_all_settings(&ui);
                    } else {
                        c.pending_nav = None;
                        c.show_toast(
                            &ui,
                            false,
                            "Backend binary unavailable — cannot save changes.",
                        );
                    }
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_unsaved_modal_discard(move || {
                if let Some(ui) = weak.upgrade() {
                    let mut c = ctrl.borrow_mut();
                    ui.global::<AppState>().set_unsaved_modal_open(false);
                    c.discard_unsaved_changes(&ui);
                    c.execute_pending_nav(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_unsaved_modal_cancel(move || {
                if let Some(ui) = weak.upgrade() {
                    let mut c = ctrl.borrow_mut();
                    c.pending_nav = None;
                    ui.global::<AppState>().set_unsaved_modal_open(false);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_select_currency(move |idx| {
                if let Some(ui) = weak.upgrade() {
                    let mut c = ctrl.borrow_mut();
                    c.currency = Currency::from_index(idx);
                    ui.global::<AppState>().set_currency_index(idx);
                    c.push_ui_log(
                        &ui,
                        "ui",
                        format!(
                            "Switched display currency to {}",
                            if idx == 1 { "USD ($)" } else { "MYR (RM)" }
                        ),
                    );
                    c.sync_disk_type_options(&ui);
                    c.sync_hero_metrics(&ui);
                    c.sync_gpu_presets(&ui);
                    c.sync_multi_vm_and_inventory(&ui);
                    c.sync_cost_estimator(&ui);
                    c.sync_aws_spend(&ui);
                    c.sync_gcp_spend(&ui);
                    c.sync_budget_progress(&ui);
                    c.sync_storage_models(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_sync_cloud(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().refresh_all(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_refresh_status(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().refresh_status_now(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_cancel_close_with_session(move || {
                if let Some(ui) = weak.upgrade() {
                    let mut c = ctrl.borrow_mut();
                    c.force_close_confirmed = false;
                    ui.global::<AppState>().set_close_session_modal_open(false);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_confirm_close_with_session(move || {
                if let Some(ui) = weak.upgrade() {
                    let mut c = ctrl.borrow_mut();
                    c.force_close_confirmed = true;
                    ui.global::<AppState>().set_close_session_modal_open(false);
                    c.push_ui_log(
                        &ui,
                        "warn",
                        "Closing CloudRig during active Moonlight session (auto-stop monitoring stopped).",
                    );
                    let _ = ui.hide();
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_retry_backend(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().retry_backend(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_start_update(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().start_update(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_check_updates(move || {
                if let Some(ui) = weak.upgrade() {
                    let mut c = ctrl.borrow_mut();
                    c.update_check_manual = true;
                    let state = ui.global::<AppState>();
                    let token = updater::sanitize_token(&state.get_github_token());
                    state.set_update_failed(false);
                    state.set_update_failure_text(SharedString::default());
                    state.set_update_status_level("info".into());
                    state.set_update_status_text("Checking GitHub releases...".into());
                    state.set_github_auth_status("checking".into());
                    state.set_github_auth_text("Checking GitHub connection...".into());
                    state.set_banner_ok(true);
                    state.set_banner_text("Checking GitHub releases...".into());
                    updater::check_for_updates(c.tx.clone(), APP_VERSION.to_string(), token);
                }
            });
        }

        {
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_open_releases(move || {
                let c = ctrl.borrow();
                let url = c
                    .update_info
                    .as_ref()
                    .map(|u| u.release_url.as_str())
                    .filter(|s| updater::validate_release_url(s).is_ok())
                    .unwrap_or(updater::RELEASES_PAGE_URL);
                backend::open_url(url);
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_dismiss_error_hint(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().clear_error_hint(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_invoke_error_recovery(move |action| {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut()
                        .invoke_error_recovery(&ui, action.as_str());
                }
            });
        }

        {
            let weak = ui.as_weak();
            logic.on_dismiss_preflight_error(move || {
                if let Some(ui) = weak.upgrade() {
                    ui.global::<AppState>()
                        .set_preflight_error(SharedString::default());
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_dismiss_session_warning(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().dismiss_session_warning(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_retry_spot_create(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().retry_spot_create(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_launch_on_demand(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().launch_on_demand(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_dismiss_toast(move || {
                if let Some(ui) = weak.upgrade() {
                    let mut c = ctrl.borrow_mut();
                    c.toast_timer.dismiss();
                    c.toast_slint_timer.stop();
                    let state = ui.global::<AppState>();
                    state.set_toast_visible(false);
                    state.set_toast_paused(false);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_set_toast_paused(move |paused| {
                if let Some(ui) = weak.upgrade() {
                    let now = Instant::now();
                    ui.global::<AppState>().set_toast_paused(paused);
                    let mut c = ctrl.borrow_mut();
                    c.toast_timer.set_paused(paused, now);
                    c.sync_toast_slint_timer(&ui, now);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_select_toast_timeout(move |idx| {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().select_toast_timeout(&ui, idx);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_set_text_scale(move |scale| {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().set_text_scale(&ui, scale);
                }
            });
        }

        // Home actions
        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_start_and_play(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut()
                        .open_confirm_modal(&ui, PendingConfirmAction::StartAndPlay);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_confirm_budget_override(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().confirm_budget_override(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_cancel_budget_override(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().cancel_budget_override(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_cancel_wait(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().cancel_wait(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_stop_box(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut()
                        .open_confirm_modal(&ui, PendingConfirmAction::StopBox);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_create_box(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut()
                        .open_confirm_modal(&ui, PendingConfirmAction::CreateOrStartBox);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_start_box(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().start_box(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_request_destroy_box(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut()
                        .open_confirm_modal(&ui, PendingConfirmAction::DestroyBox);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_confirm_action_confirm(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().execute_confirmed_action(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_confirm_action_cancel(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().cancel_confirm_action(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_confirm_destroy_box(move |include_resources| {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut()
                        .dispatch_destroy_box(&ui, include_resources);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_stop_specific_vm(move |name, location, instance_id| {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().open_confirm_modal(
                        &ui,
                        PendingConfirmAction::StopSpecificVm {
                            name: name.to_string(),
                            location: location.to_string(),
                            instance_id: instance_id.to_string(),
                        },
                    );
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_select_active_vm(move |name| {
                if let Some(ui) = weak.upgrade() {
                    let mut c = ctrl.borrow_mut();
                    let name_str = name.to_string();
                    let next = if name_str.is_empty() {
                        None
                    } else {
                        Some(name_str)
                    };
                    c.select_active_vm(&ui, next);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_play_own_pc(move || {
                if let Some(ui) = weak.upgrade() {
                    let mut c = ctrl.borrow_mut();
                    let state = ui.global::<AppState>();
                    if !state.get_own_reachable() && !state.get_own_mac().trim().is_empty() {
                        c.own_waking = true;
                        state.set_own_status("WAKING".into());
                    }
                    c.start_action(&ui, vec!["own".into(), "open".into()], "Play Own PC");
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_wake_own_pc(move || {
                if let Some(ui) = weak.upgrade() {
                    let mut c = ctrl.borrow_mut();
                    let state = ui.global::<AppState>();
                    let mac = state.get_own_mac().trim().to_string();
                    if mac.is_empty() {
                        let msg = "Configure a Wake-on-LAN MAC address in Config -> Own PC first (same local network required).";
                        state.set_banner_ok(false);
                        state.set_banner_text(msg.into());
                        c.show_toast(&ui, false, msg);
                        return;
                    }
                    c.own_waking = true;
                    state.set_own_status("WAKING".into());
                    c.start_action(
                        &ui,
                        vec!["own".into(), "wake".into()],
                        "Wake Own PC",
                    );
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_check_own_status(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().request_own_status(&ui, true);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_copy_tailscale_ip(move || {
                if let Some(ui) = weak.upgrade() {
                    let ip = ui
                        .global::<AppState>()
                        .get_vm_tailscale_ip()
                        .trim()
                        .to_string();
                    if ip.is_empty() {
                        return;
                    }
                    let c = ctrl.borrow();
                    let label = format!("Tailscale IP ({ip})");
                    backend::copy_labeled_text_to_clipboard_async(c.tx.clone(), ip, label);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_pair_own_pc(move |pin| {
                if let Some(ui) = weak.upgrade() {
                    let trimmed = pin.trim().to_string();
                    let mut c = ctrl.borrow_mut();
                    let state = ui.global::<AppState>();
                    if state.get_own_host().trim().is_empty() {
                        let msg = "Configure Own PC Host / IP in Config before pairing.";
                        state.set_banner_ok(false);
                        state.set_banner_text(msg.into());
                        c.show_toast(&ui, false, msg);
                    } else if trimmed.len() == 4 && trimmed.bytes().all(|b| b.is_ascii_digit()) {
                        c.start_action(
                            &ui,
                            vec!["own".into(), "pair".into(), trimmed],
                            "Pair Own PC",
                        );
                    } else {
                        let msg =
                            "Enter the 4-digit PIN shown in Moonlight before clicking Pair Own PC.";
                        state.set_banner_ok(false);
                        state.set_banner_text(msg.into());
                        c.show_toast(&ui, false, msg);
                    }
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_open_moonlight(move || {
                if let Some(ui) = weak.upgrade() {
                    let mut c = ctrl.borrow_mut();
                    c.last_action_is_pair = false;
                    c.start_action(&ui, vec!["moonlight".into()], "Open Moonlight");
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_validate_own_mac(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow().validate_own_mac_input(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_dismiss_pairing_recovery(move || {
                if let Some(ui) = weak.upgrade() {
                    let mut c = ctrl.borrow_mut();
                    c.pending_pairing_recovery = None;
                    ui.global::<AppState>()
                        .set_pairing_recovery_text(SharedString::default());
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_pair_sunshine(move |pin| {
                if let Some(ui) = weak.upgrade() {
                    let trimmed = pin.trim().to_string();
                    let mut c = ctrl.borrow_mut();
                    let state = ui.global::<AppState>();
                    if let Some(err) = validation::validate_pair_pin(&trimmed) {
                        state.set_pair_pin_error(err.clone().into());
                        state.set_banner_ok(false);
                        state.set_banner_text(err.clone().into());
                        c.show_toast(&ui, false, &err);
                    } else {
                        state.set_pair_pin_error("".into());
                        c.last_action_is_pair = true;
                        let target = c.active_vm_target();
                        let args = c.build_pair_args(&trimmed, &target);
                        let label = if target.name.is_empty() {
                            "Moonlight PIN Pairing".to_string()
                        } else {
                            format!("Moonlight PIN Pairing ({})", target.name)
                        };
                        c.start_action(&ui, args, &label);
                    }
                }
            });
        }

        {
            let weak = ui.as_weak();
            logic.on_validate_pair_pin(move || {
                if let Some(ui) = weak.upgrade() {
                    let state = ui.global::<AppState>();
                    let pin = state.get_pair_pin().to_string();
                    if pin.trim().is_empty() {
                        state.set_pair_pin_error("".into());
                    } else {
                        let err = validation::validate_pair_pin(&pin).unwrap_or_default();
                        state.set_pair_pin_error(err.into());
                    }
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_check_bootstrap(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().request_bootstrap_check(&ui, false);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_copy_vm_public_ip(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().copy_vm_public_ip(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_copy_vm_tailscale_ip(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().copy_vm_tailscale_ip(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_copy_sunshine_password(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().copy_sunshine_password(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_copy_win_password(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().copy_win_password(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_open_vm_rdp(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().open_vm_rdp(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_open_vm_ssh(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().open_vm_ssh(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_open_sunshine_ui(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().open_sunshine_ui(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_bake_gcp_image(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut()
                        .open_confirm_modal(&ui, PendingConfirmAction::BakeGcpImage);
                }
            });
        }

        // Machine actions
        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_select_region(move |idx| {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().select_region(&ui, idx);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_select_zone(move |idx| {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().select_zone(&ui, idx);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_test_latency(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().test_latency(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_use_fastest_region(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().use_fastest_region(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_select_gpu_filter(move |idx| {
                if let Some(ui) = weak.upgrade() {
                    let mut c = ctrl.borrow_mut();
                    c.gpu_filter_index = idx;
                    ui.global::<AppState>().set_gpu_filter_index(idx);
                    let lbl = match idx {
                        1 => "NVIDIA",
                        2 => "Google / Other",
                        _ => "All",
                    };
                    c.push_ui_log(&ui, "ui", format!("GPU vendor filter set to {lbl}"));
                    c.sync_gpu_presets(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_select_gpu_type(move |idx| {
                if let Some(ui) = weak.upgrade() {
                    let mut c = ctrl.borrow_mut();
                    c.selected_gpu_type_index = idx;
                    ui.global::<AppState>().set_selected_gpu_type_index(idx);
                    let fam = c
                        .gpu_type_options
                        .get(idx as usize)
                        .cloned()
                        .unwrap_or_else(|| "All GPUs".into());
                    c.push_ui_log(&ui, "ui", format!("GPU type filter set to {fam}"));
                    c.sync_gpu_presets(&ui);
                    c.sync_hero_metrics(&ui);
                    c.sync_vm_specs(&ui);
                    c.sync_cost_estimator(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_select_gpu_count(move |idx| {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().select_gpu_count(&ui, idx);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_select_gpu_preset(move |machine_type, gpu_type| {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().select_gpu_preset(
                        &ui,
                        machine_type.to_string(),
                        gpu_type.to_string(),
                    );
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_select_vm_os_mode(move |idx| {
                if let Some(ui) = weak.upgrade() {
                    let mut c = ctrl.borrow_mut();
                    let val = settings::vm_os_mode_to_env(idx);
                    let os_label = if idx == 1 {
                        "Windows 11 Pro (Automated Setup)"
                    } else {
                        "Linux (Ubuntu 22.04 + Steam)"
                    };
                    c.config.insert("VM_OS_MODE".into(), val.into());
                    ui.global::<AppState>().set_vm_os_mode_index(idx);
                    c.validate_all_inputs(&ui);
                    c.push_ui_log(&ui, "ui", format!("Operating system set to {os_label}"));
                    c.sync_vm_specs(&ui);
                    c.save_entries(
                        &ui,
                        "machine",
                        "VM OS Mode",
                        vec![("VM_OS_MODE".into(), val.into())],
                        false,
                    );
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_select_disk_type(move |idx| {
                if let Some(ui) = weak.upgrade() {
                    let mut c = ctrl.borrow_mut();
                    let key = settings::disk_type_key(c.provider);
                    let val = settings::disk_type_to_env(c.provider, idx);
                    let tier_label = settings::disk_display_label(c.provider, idx);
                    match c.provider {
                        Provider::Gcp => ui.global::<AppState>().set_gcp_disk_type_index(idx),
                        Provider::Aws => ui.global::<AppState>().set_aws_disk_type_index(idx),
                    }
                    c.config.insert(key.into(), val.into());
                    c.push_ui_log(&ui, "ui", format!("Storage tier changed to {tier_label}"));
                    c.sync_vm_specs(&ui);
                    c.sync_cost_estimator(&ui);
                    c.save_entries(
                        &ui,
                        "machine",
                        "Storage Tier",
                        vec![(key.into(), val.into())],
                        false,
                    );
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_edit_disk_size(move || {
                if let Some(ui) = weak.upgrade() {
                    let c = ctrl.borrow();
                    let state = ui.global::<AppState>();
                    match c.provider {
                        Provider::Gcp => state.set_gcp_dirty(true),
                        Provider::Aws => state.set_aws_dirty(true),
                    }
                    c.sync_vm_specs(&ui);
                    c.sync_cost_estimator(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_toggle_spot(move |enabled| {
                if let Some(ui) = weak.upgrade() {
                    let mut c = ctrl.borrow_mut();
                    let key = settings::spot_key(c.provider);
                    let val = settings::bool_to_env(enabled);
                    c.config.insert(key.into(), val.into());
                    ui.global::<AppState>().set_use_spot(enabled);
                    c.push_ui_log(
                        &ui,
                        "ui",
                        format!(
                            "Provisioning model set to {}",
                            if enabled { "Spot" } else { "On-Demand" }
                        ),
                    );
                    c.sync_hero_metrics(&ui);
                    c.sync_vm_specs(&ui);
                    c.sync_cost_estimator(&ui);
                    c.save_entries(
                        &ui,
                        "machine",
                        "Provisioning Mode",
                        vec![(key.into(), val.into())],
                        false,
                    );
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_select_gcp_network_tier(move |idx| {
                if let Some(ui) = weak.upgrade() {
                    let mut c = ctrl.borrow_mut();
                    let tier = settings::gcp_network_tier_to_env(idx);
                    let norm_idx = settings::gcp_network_tier_from_env(tier);
                    c.config.insert("GCP_NETWORK_TIER".into(), tier.into());
                    ui.global::<AppState>().set_gcp_network_tier_index(norm_idx);
                    c.push_ui_log(&ui, "ui", format!("GCP network tier set to {tier}"));
                    c.sync_vm_specs(&ui);
                    c.sync_cost_estimator(&ui);
                    c.save_entries(
                        &ui,
                        "machine",
                        "GCP Network Tier",
                        vec![("GCP_NETWORK_TIER".into(), tier.into())],
                        false,
                    );
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_save_machine_settings(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().save_machine_settings(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_save_all_settings(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().save_all_settings(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_save_and_create_box(move || {
                if let Some(ui) = weak.upgrade() {
                    let mut c = ctrl.borrow_mut();
                    if !c.validate_all_inputs(&ui) {
                        let msg = "Fix invalid settings before creating a Cloud VM.";
                        let state = ui.global::<AppState>();
                        state.set_banner_ok(false);
                        state.set_banner_text(msg.into());
                        c.show_toast(&ui, false, msg);
                        return;
                    }
                    c.open_confirm_modal(&ui, PendingConfirmAction::SaveAndCreateBox);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_save_and_start_box(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().save_and_start_box(&ui);
                }
            });
        }

        // Safety actions
        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_select_daily_stop_time(move |idx| {
                if let Some(ui) = weak.upgrade() {
                    let hour = idx.clamp(0, 23);
                    let cron = format!("0 {hour} * * *");
                    let state = ui.global::<AppState>();
                    state.set_daily_stop_time_index(hour);
                    let c = ctrl.borrow();
                    match c.provider {
                        Provider::Gcp => state.set_gcp_daily_stop_cron(cron.into()),
                        Provider::Aws => state.set_aws_daily_stop_cron(cron.into()),
                    }
                    state.set_safety_dirty(true);
                    c.sync_safety_schedule_preview(&ui);
                    c.validate_safety_inputs(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_select_daily_stop_timezone(move |idx| {
                if let Some(ui) = weak.upgrade() {
                    let state = ui.global::<AppState>();
                    state.set_daily_stop_timezone_index(idx);
                    let c = ctrl.borrow();
                    if let Some(&tz) = PRESET_TIMEZONES.get(idx as usize) {
                        match c.provider {
                            Provider::Gcp => state.set_gcp_timezone(tz.into()),
                            Provider::Aws => state.set_aws_timezone(tz.into()),
                        }
                    }
                    state.set_safety_dirty(true);
                    c.sync_safety_schedule_preview(&ui);
                    c.validate_safety_inputs(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_toggle_custom_cron(move |enabled| {
                if let Some(ui) = weak.upgrade() {
                    let state = ui.global::<AppState>();
                    state.set_use_custom_cron(enabled);
                    let c = ctrl.borrow();
                    if !enabled {
                        let (raw_cron, raw_tz) = match c.provider {
                            Provider::Gcp => (
                                state.get_gcp_daily_stop_cron().to_string(),
                                state.get_gcp_timezone().to_string(),
                            ),
                            Provider::Aws => (
                                state.get_aws_daily_stop_cron().to_string(),
                                state.get_aws_timezone().to_string(),
                            ),
                        };
                        if let Some(hour) = parse_standard_daily_hour(&raw_cron) {
                            state.set_daily_stop_time_index(hour);
                        } else {
                            let hour = state.get_daily_stop_time_index().clamp(0, 23);
                            let cron = format!("0 {hour} * * *");
                            match c.provider {
                                Provider::Gcp => state.set_gcp_daily_stop_cron(cron.into()),
                                Provider::Aws => state.set_aws_daily_stop_cron(cron.into()),
                            }
                        }
                        state.set_daily_stop_timezone_index(timezone_index_from_iana(&raw_tz));
                    }
                    state.set_safety_dirty(true);
                    c.sync_safety_schedule_preview(&ui);
                    c.validate_safety_inputs(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_update_schedule_preview(move || {
                if let Some(ui) = weak.upgrade() {
                    let c = ctrl.borrow();
                    c.sync_safety_schedule_preview(&ui);
                    c.validate_safety_inputs(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_validate_safety_fields(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow().validate_safety_inputs(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_validate_form_fields(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow().validate_all_inputs(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_save_safety_settings(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().save_safety_settings(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_sync_watchdog_limits(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().trigger_watchdog_limits_sync(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            logic.on_toggle_auto_stop(move |enabled| {
                if let Some(ui) = weak.upgrade() {
                    let state = ui.global::<AppState>();
                    state.set_auto_stop_on_exit(enabled);
                    state.set_safety_dirty(true);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_arm_daily_stop(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().arm_daily_stop(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_check_quotas(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow().check_quotas(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            logic.on_open_quotas_console(move || {
                if let Some(ui) = weak.upgrade() {
                    let url = ui.global::<AppState>().get_quota_console_url().to_string();
                    if !url.is_empty() {
                        backend::open_url(&url);
                    }
                }
            });
        }

        // Spending actions
        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_select_estimator_vm(move |idx| {
                if let Some(ui) = weak.upgrade() {
                    let mut c = ctrl.borrow_mut();
                    let next = if idx <= 0 {
                        None
                    } else {
                        let target_idx = (idx - 1) as usize;
                        match c.provider {
                            Provider::Gcp => c
                                .gcp_disc
                                .as_ref()
                                .and_then(|d| d.instances.get(target_idx))
                                .map(|v| v.name.clone()),
                            Provider::Aws => c
                                .aws_disc
                                .as_ref()
                                .and_then(|d| d.instances.get(target_idx))
                                .map(|v| v.name.clone()),
                        }
                    };
                    ui.global::<AppState>().set_selected_estimator_vm_index(idx);
                    c.select_active_vm(&ui, next);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_set_hours_per_week(move |hrs| {
                if let Some(ui) = weak.upgrade() {
                    let mut c = ctrl.borrow_mut();
                    c.hours_per_week = hrs.clamp(1.0, 40.0);
                    ui.global::<AppState>().set_hours_per_week(c.hours_per_week);
                    c.sync_cost_estimator(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_refresh_aws_spend(move || {
                if let Some(ui) = weak.upgrade() {
                    let c = ctrl.borrow();
                    ui.global::<AppState>().set_checking_spend(true);
                    backend::fetch_aws_spend(c.tx.clone());
                }
            });
        }

        {
            let weak = ui.as_weak();
            logic.on_open_aws_billing(move || {
                if let Some(ui) = weak.upgrade() {
                    let url = ui.global::<AppState>().get_aws_billing_url().to_string();
                    let target = if url.is_empty() {
                        "https://console.aws.amazon.com/billing/home#/"
                    } else {
                        url.as_str()
                    };
                    backend::open_url(target);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_refresh_gcp_spend(move || {
                if let Some(ui) = weak.upgrade() {
                    let c = ctrl.borrow();
                    ui.global::<AppState>().set_checking_spend(true);
                    backend::fetch_gcp_spend(c.tx.clone());
                }
            });
        }

        {
            let weak = ui.as_weak();
            logic.on_open_gcp_billing(move || {
                if let Some(ui) = weak.upgrade() {
                    let url = ui.global::<AppState>().get_gcp_billing_url().to_string();
                    let target = if url.is_empty() {
                        "https://console.cloud.google.com/billing"
                    } else {
                        url.as_str()
                    };
                    backend::open_url(target);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_create_gcp_snapshot(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut()
                        .open_confirm_modal(&ui, PendingConfirmAction::CreateGcpSnapshot);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_snapshot_disk(move |disk_name, location| {
                if let Some(ui) = weak.upgrade() {
                    let disk_name = disk_name.trim().to_string();
                    let location = location.trim().to_string();
                    let (args, label) = ctrl
                        .borrow()
                        .build_snapshot_disk_args(&disk_name, &location);
                    ctrl.borrow_mut().start_action(&ui, args, label);
                }
            });
        }

        {
            let weak = ui.as_weak();
            logic.on_open_resize_disk_modal(move |name, location, current_size_gb, disk_type| {
                if let Some(ui) = weak.upgrade() {
                    let state = ui.global::<AppState>();
                    let suggested = if current_size_gb > 0 {
                        current_size_gb.saturating_add(50)
                    } else {
                        100
                    };
                    state.set_storage_modal_mode("resize".into());
                    state.set_storage_modal_name(name);
                    state.set_storage_modal_location(location);
                    state.set_storage_modal_current_size_gb(current_size_gb);
                    state.set_storage_modal_new_size_gb(suggested.to_string().into());
                    state.set_storage_modal_detail(disk_type);
                    state.set_storage_modal_error(SharedString::default());
                    state.set_storage_modal_open(true);
                }
            });
        }

        {
            let weak = ui.as_weak();
            logic.on_open_delete_disk_modal(move |name, location, detail| {
                if let Some(ui) = weak.upgrade() {
                    let state = ui.global::<AppState>();
                    state.set_storage_modal_mode("delete-disk".into());
                    state.set_storage_modal_name(name);
                    state.set_storage_modal_location(location);
                    state.set_storage_modal_current_size_gb(0);
                    state.set_storage_modal_new_size_gb(SharedString::default());
                    state.set_storage_modal_detail(detail);
                    state.set_storage_modal_error(SharedString::default());
                    state.set_storage_modal_open(true);
                }
            });
        }

        {
            let weak = ui.as_weak();
            logic.on_open_delete_snapshot_modal(move |name, detail| {
                if let Some(ui) = weak.upgrade() {
                    let state = ui.global::<AppState>();
                    state.set_storage_modal_mode("delete-snapshot".into());
                    state.set_storage_modal_name(name);
                    state.set_storage_modal_location(SharedString::default());
                    state.set_storage_modal_current_size_gb(0);
                    state.set_storage_modal_new_size_gb(SharedString::default());
                    state.set_storage_modal_detail(detail);
                    state.set_storage_modal_error(SharedString::default());
                    state.set_storage_modal_open(true);
                }
            });
        }

        {
            let weak = ui.as_weak();
            logic.on_open_restore_snapshot_modal(move |name, disk_size_gb| {
                if let Some(ui) = weak.upgrade() {
                    let state = ui.global::<AppState>();
                    state.set_storage_modal_mode("restore-snapshot".into());
                    state.set_storage_modal_name(name);
                    state.set_storage_modal_location(SharedString::default());
                    state.set_storage_modal_current_size_gb(disk_size_gb);
                    state.set_storage_modal_new_size_gb(SharedString::default());
                    state.set_storage_modal_detail(format!("{disk_size_gb} GB").into());
                    state.set_storage_modal_error(SharedString::default());
                    state.set_storage_modal_open(true);
                }
            });
        }

        {
            let weak = ui.as_weak();
            logic.on_validate_storage_resize(move |raw| {
                if let Some(ui) = weak.upgrade() {
                    let state = ui.global::<AppState>();
                    let cur = state.get_storage_modal_current_size_gb();
                    match validate_disk_resize_input(raw.as_str(), cur) {
                        Ok(_) => state.set_storage_modal_error(SharedString::default()),
                        Err(msg) => state.set_storage_modal_error(msg.into()),
                    }
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_confirm_storage_modal(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().confirm_storage_modal(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            logic.on_cancel_storage_modal(move || {
                if let Some(ui) = weak.upgrade() {
                    let state = ui.global::<AppState>();
                    state.set_storage_modal_open(false);
                    state.set_storage_modal_error(SharedString::default());
                }
            });
        }

        // Config & Wizard actions
        {
            let weak = ui.as_weak();
            logic.on_browse_gcp_credentials(move || {
                if let Some(path) = rfd::FileDialog::new()
                    .add_filter("GCP Service Account JSON", &["json"])
                    .pick_file()
                {
                    if let Some(ui) = weak.upgrade() {
                        let path_str = path.display().to_string();
                        let state = ui.global::<AppState>();
                        state.set_gcp_credentials_file(path_str.into());
                        if let Ok(raw) = std::fs::read_to_string(&path) {
                            if let Ok(v) = serde_json::from_str::<serde_json::Value>(&raw) {
                                if let Some(pid) = v.get("project_id").and_then(|x| x.as_str()) {
                                    if state.get_gcp_project().trim().is_empty() {
                                        state.set_gcp_project(pid.into());
                                    }
                                }
                            }
                        }
                        state.set_gcp_dirty(true);
                    }
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_test_gcp_connection(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().start_credential_test(&ui, Provider::Gcp);
                }
            });
        }

        {
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_run_aws_configure(move || {
                backend::run_aws_configure(ctrl.borrow().tx.clone());
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_test_aws_credentials(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().start_credential_test(&ui, Provider::Aws);
                }
            });
        }

        {
            logic.on_open_tailscale_keys(|| {
                backend::open_url("https://login.tailscale.com/admin/settings/keys");
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_save_and_check_updates(move || {
                if let Some(ui) = weak.upgrade() {
                    let mut c = ctrl.borrow_mut();
                    c.update_check_manual = true;
                    let state = ui.global::<AppState>();
                    let token = updater::sanitize_token(&state.get_github_token());
                    state.set_github_token(token.clone().into());
                    c.config.insert("GITHUB_TOKEN".into(), token.clone());
                    if c.backend_ok {
                        c.save_entries(
                            &ui,
                            "github",
                            "GitHub Token",
                            vec![("GITHUB_TOKEN".into(), token.clone())],
                            false,
                        );
                    } else if let Err(err) = updater::save_github_token(&token) {
                        c.push_log(
                            &ui,
                            format!("[WARN] Could not save GitHub token to .env: {err}"),
                        );
                    } else {
                        state.set_github_dirty(false);
                    }
                    state.set_update_failed(false);
                    state.set_update_failure_text(SharedString::default());
                    state.set_update_status_level("info".into());
                    state.set_update_status_text(
                        "Verifying GitHub token & checking releases...".into(),
                    );
                    state.set_github_auth_status("checking".into());
                    state.set_github_auth_text(
                        "Verifying GitHub token & checking releases...".into(),
                    );
                    state.set_banner_ok(true);
                    state
                        .set_banner_text("Verifying GitHub token & checking for updates...".into());
                    updater::check_for_updates(c.tx.clone(), APP_VERSION.to_string(), token);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_save_and_sync_cloud(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().save_all_settings(&ui);
                }
            });
        }

        {
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_recheck_deps(move || {
                backend::fetch_deps(ctrl.borrow().tx.clone());
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_install_dep(move |winget_id, name, force_reinstall| {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().install_dep(
                        &ui,
                        winget_id.to_string(),
                        name.to_string(),
                        force_reinstall,
                    );
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_cancel_dep_install(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().cancel_dep_install(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_select_game_res(move |idx| {
                if let Some(ui) = weak.upgrade() {
                    let mut c = ctrl.borrow_mut();
                    let state = ui.global::<AppState>();
                    state.set_game_res_index(idx);
                    state.set_streaming_dirty(true);
                    if let Some(val) = Self::res_preset_from_index(idx) {
                        state.set_game_res(val.into());
                        c.push_ui_log(&ui, "ui", format!("Resolution preset selected: {val}"));
                        c.sync_vm_specs(&ui);
                    } else {
                        c.push_ui_log(&ui, "ui", "Resolution set to Custom");
                        c.sync_vm_specs(&ui);
                    }
                    c.validate_streaming_inputs(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_select_game_fps(move |idx| {
                if let Some(ui) = weak.upgrade() {
                    let mut c = ctrl.borrow_mut();
                    let state = ui.global::<AppState>();
                    state.set_game_fps_index(idx);
                    state.set_streaming_dirty(true);
                    if let Some(val) = Self::fps_preset_from_index(idx) {
                        state.set_game_fps(val.into());
                        let log_label = if val.eq_ignore_ascii_case("auto") {
                            "Frame rate preset selected: Auto (Match Client)".to_string()
                        } else {
                            format!("Frame rate preset selected: {val} FPS")
                        };
                        c.push_ui_log(&ui, "ui", log_label);
                        c.sync_vm_specs(&ui);
                    } else {
                        c.push_ui_log(&ui, "ui", "Frame rate set to Custom");
                        c.sync_vm_specs(&ui);
                    }
                    c.validate_streaming_inputs(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_redetect_display(move || {
                if let Some(ui) = weak.upgrade() {
                    let mut c = ctrl.borrow_mut();
                    c.detected_display = display::detect_primary_display();
                    c.sync_display_preview(&ui);
                    let summary = display::format_local_monitor(c.detected_display);
                    c.push_ui_log(&ui, "ui", format!("Re-detected local display: {summary}"));
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_update_display_preview(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow().sync_display_preview(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_select_game_bitrate(move |idx| {
                if let Some(ui) = weak.upgrade() {
                    let mut c = ctrl.borrow_mut();
                    let state = ui.global::<AppState>();
                    state.set_game_bitrate_index(idx);
                    state.set_streaming_dirty(true);
                    if let Some(val) = Self::bitrate_preset_from_index(idx) {
                        state.set_game_bitrate_kbps(val.into());
                        let mbps: f64 = val.parse::<f64>().unwrap_or(20000.0) / 1000.0;
                        state.set_game_bitrate_mbps_label(format!("{mbps:.1} Mbps").into());
                        c.push_ui_log(
                            &ui,
                            "ui",
                            format!("Bitrate preset selected: {mbps:.0} Mbps ({val} kbps)"),
                        );
                        c.sync_vm_specs(&ui);
                        c.sync_cost_estimator(&ui);
                    } else {
                        let kbps: f64 = state
                            .get_game_bitrate_kbps()
                            .trim()
                            .parse()
                            .unwrap_or(20000.0);
                        state.set_game_bitrate_mbps_label(
                            format!("{:.1} Mbps", kbps / 1000.0).into(),
                        );
                        c.push_ui_log(&ui, "ui", "Bitrate set to Custom");
                        c.sync_vm_specs(&ui);
                        c.sync_cost_estimator(&ui);
                    }
                    c.validate_streaming_inputs(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_select_log_filter(move |idx| {
                if let Some(ui) = weak.upgrade() {
                    let mut c = ctrl.borrow_mut();
                    c.log_filter_index = idx;
                    ui.global::<AppState>().set_log_filter_index(idx);
                    c.rebuild_all_logs_model(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_toggle_log_order(move || {
                if let Some(ui) = weak.upgrade() {
                    let mut c = ctrl.borrow_mut();
                    c.log_newest_first = !c.log_newest_first;
                    ui.global::<AppState>()
                        .set_log_newest_first(c.log_newest_first);
                    c.rebuild_all_logs_model(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_copy_logs(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().copy_logs(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_copy_log_line(move |line| {
                if weak.upgrade().is_some() {
                    ctrl.borrow_mut().copy_log_line(line.as_str());
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_download_logs(move || {
                if let Some(ui) = weak.upgrade() {
                    ctrl.borrow_mut().download_logs(&ui);
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_clear_logs(move || {
                if let Some(ui) = weak.upgrade() {
                    let mut c = ctrl.borrow_mut();
                    if c.logs.is_empty() {
                        return;
                    }
                    c.cleared_logs_backup = c.logs.take_entries();
                    c.sync_log_models(&ui);
                    let state = ui.global::<AppState>();
                    state.set_confirm_clear_logs(false);
                    state.set_can_undo_clear_logs(true);
                    state.set_banner_ok(true);
                    state.set_banner_text("Logs cleared. Click Undo Clear to restore.".into());
                    c.show_toast(&ui, true, "Logs cleared. Use Undo Clear to restore.");
                }
            });
        }

        {
            let weak = ui.as_weak();
            let ctrl = Rc::clone(ctrl_rc);
            logic.on_undo_clear_logs(move || {
                if let Some(ui) = weak.upgrade() {
                    let mut c = ctrl.borrow_mut();
                    if c.cleared_logs_backup.is_empty() {
                        ui.global::<AppState>().set_can_undo_clear_logs(false);
                        return;
                    }
                    let backup = std::mem::take(&mut c.cleared_logs_backup);
                    c.logs.restore_prefix(backup);
                    c.sync_log_models(&ui);
                    let state = ui.global::<AppState>();
                    state.set_confirm_clear_logs(false);
                    state.set_can_undo_clear_logs(false);
                    state.set_banner_ok(true);
                    state.set_banner_text("Restored cleared logs.".into());
                    c.show_toast(&ui, true, "Restored cleared logs.");
                }
            });
        }
    }

    pub fn poll_events(&mut self, ui: &AppWindow) {
        if let Some(rx) = &self.rx {
            while let Ok(ev) = rx.try_recv() {
                let _ = self.event_queue.push(ev);
            }
        }
        let queue = Arc::clone(&self.event_queue);
        queue.drain(|ev| {
            self.handle_backend_event(ui, ev);
        });
        if ui.global::<AppState>().get_active_tab() == LOGS_TAB_INDEX && self.all_logs_model_dirty {
            self.rebuild_all_logs_model(ui);
        }
    }

    fn retry_backend(&mut self, ui: &AppWindow) {
        if self.checking_backend || self.backend_ok {
            return;
        }
        self.checking_backend = true;
        let state = ui.global::<AppState>();
        state.set_checking_backend(true);
        state.set_banner_text("Retrying CloudRig backend...".into());
        self.push_ui_log(
            ui,
            "ui",
            "Retrying CloudRig backend extraction and health check...",
        );
        backend::retry_backend_async(self.tx.clone());
    }

    fn handle_backend_event(&mut self, ui: &AppWindow, ev: BackendEvent) {
        match ev {
            BackendEvent::BackendChecked {
                available,
                bin_path,
                source,
                extract_error,
                error,
            } => {
                self.checking_backend = false;
                self.backend_ok = available;
                self.backend_bin_path = bin_path;
                let state = ui.global::<AppState>();
                state.set_checking_backend(false);
                state.set_backend_check_done(true);
                state.set_backend_ok(available);
                if !available {
                    self.cloud_syncing = false;
                    state.set_cloud_syncing(false);
                    state.set_deps_loading(false);
                    state.set_deps_error(
                        "Backend binary (cloudrig.exe) not found next to GUI or on PATH.".into(),
                    );
                    state.set_deps_all_ready(false);
                    state.set_deps_status_text("Unavailable".into());
                    self.sync_busy_state(ui);
                    state.set_banner_ok(false);
                    if let Some(ref err) = extract_error {
                        state.set_banner_text(
                            format!(
                                "Failed to extract embedded backend ({err}). Check permissions, disk space, or antivirus exclusions for %LOCALAPPDATA%\\CloudRig\\bin. Retry to repair."
                            )
                            .into(),
                        );
                    } else if let Some(ref err) = error {
                        state.set_banner_text(err.clone().into());
                    } else {
                        let msg = if cfg!(windows) {
                            "Backend binary (cloudrig.exe) not found next to GUI or on PATH. Retry to repair."
                        } else {
                            "Backend binary (cloudrig) not found next to GUI or on PATH. Retry to repair."
                        };
                        state.set_banner_text(msg.into());
                    }
                } else {
                    self.cloud_syncing = true;
                    state.set_cloud_syncing(true);
                    self.sync_busy_state(ui);
                    state.set_banner_ok(true);
                    state.set_banner_text("Syncing cloud status & configuration...".into());
                    backend::fetch_config(self.tx.clone());
                    backend::fetch_deps(self.tx.clone());
                }
                let startup_level = if self.backend_ok { "ui" } else { "error" };
                let startup_msg = if let Some(ref err) = extract_error {
                    format!(
                        "CloudRig {} started (provider={}, backend=extract_failed, source={}, bin={}, error={}) - check permissions, disk space, or antivirus exclusions for %LOCALAPPDATA%\\CloudRig\\bin",
                        APP_VERSION,
                        self.provider.short_label(),
                        source.as_str(),
                        self.backend_bin_path,
                        err
                    )
                } else if let Some(ref err) = error {
                    format!(
                        "CloudRig {} started (provider={}, backend=incompatible, source={}, bin={}): {}",
                        APP_VERSION,
                        self.provider.short_label(),
                        source.as_str(),
                        self.backend_bin_path,
                        err
                    )
                } else {
                    format!(
                        "CloudRig {} started (provider={}, backend={}, source={}, bin={})",
                        APP_VERSION,
                        self.provider.short_label(),
                        if self.backend_ok { "ready" } else { "missing" },
                        source.as_str(),
                        self.backend_bin_path
                    )
                };
                self.push_ui_log_deferred(ui, startup_level, startup_msg);
            }
            BackendEvent::ClipboardCopied {
                kind,
                ok,
                line_count,
                error,
            } => {
                let state = ui.global::<AppState>();
                match kind {
                    ClipboardCopyKind::FullLogs => {
                        self.copying_logs = false;
                        if ok {
                            state.set_banner_ok(true);
                            state.set_banner_text(
                                "Copied system & backend logs to clipboard.".into(),
                            );
                            self.push_ui_log_deferred(
                                ui,
                                "ok",
                                format!("Copied {line_count} log lines to clipboard."),
                            );
                        } else {
                            let err = error.unwrap_or_else(|| "unknown clipboard error".into());
                            state.set_banner_ok(false);
                            state.set_banner_text(format!("Failed to copy logs: {err}").into());
                            self.push_ui_log_deferred(
                                ui,
                                "error",
                                format!("Clipboard copy failed: {err}"),
                            );
                        }
                    }
                    ClipboardCopyKind::SingleLine => {
                        if ok {
                            state.set_banner_ok(true);
                            state.set_banner_text("Copied log entry to clipboard.".into());
                            self.show_toast(ui, true, "Copied log entry to clipboard.");
                        } else {
                            let err = error.unwrap_or_else(|| "unknown clipboard error".into());
                            state.set_banner_ok(false);
                            state
                                .set_banner_text(format!("Failed to copy log entry: {err}").into());
                            self.show_toast(ui, false, format!("Clipboard copy failed: {err}"));
                        }
                    }
                }
            }
            BackendEvent::TextCopied { label, ok, error } => {
                let state = ui.global::<AppState>();
                if ok {
                    let msg = format!("Copied {label} to clipboard.");
                    state.set_banner_ok(true);
                    state.set_banner_text(msg.clone().into());
                    self.show_toast(ui, true, msg.clone());
                    self.push_ui_log_deferred(ui, "ok", msg);
                } else {
                    let err = error.unwrap_or_else(|| "unknown clipboard error".into());
                    let msg = format!("Failed to copy {label}: {err}");
                    state.set_banner_ok(false);
                    state.set_banner_text(msg.clone().into());
                    self.show_toast(ui, false, msg.clone());
                    self.push_ui_log_deferred(ui, "error", msg);
                }
            }
            BackendEvent::ConfigPathLoaded(path) => {
                self.env_path = path.clone();
                ui.global::<AppState>().set_env_path(path.into());
            }
            BackendEvent::ConfigLoaded(map) => {
                let first_load = !self.config_loaded;
                self.config_loaded = true;
                let key_count = map.len();
                let dirty = DirtySections::from_state(&ui.global::<AppState>());
                Self::merge_config_respecting_dirty(&mut self.config, map, dirty);
                self.refresh_cached_secret_values();
                let configured_provider = self
                    .config
                    .get("CLOUD_PROVIDER")
                    .map(|s| Provider::from_env(s))
                    .unwrap_or(Provider::Gcp);
                let provider_changed = self.switch_provider_state(configured_provider);
                if provider_changed {
                    let state = ui.global::<AppState>();
                    state.set_cloud_synced(false);
                    state.set_cloud_syncing(self.backend_ok);
                    state.set_has_quota_report(false);
                    state.set_checking_quota(false);
                    self.clear_error_hint(ui);
                }
                let toast_secs = parse_toast_timeout_secs(
                    self.config
                        .get("UI_TOAST_TIMEOUT_SEC")
                        .map(|s| s.as_str())
                        .unwrap_or("4"),
                );
                self.toast_timer.set_timeout_secs(toast_secs);
                self.sync_toast_slint_timer(ui, Instant::now());
                if !dirty.gcp {
                    self.selected_gpu_count = Self::parse_gpu_count(
                        self.config
                            .get("GCP_GPU_COUNT")
                            .map(|s| s.as_str())
                            .unwrap_or("1"),
                    );
                }
                self.push_config_to_ui(ui);
                self.update_setup_incomplete(ui);
                self.schedule_status_poll_timer();
                self.sync_region_model(ui);
                self.sync_gpu_presets(ui);
                self.sync_hero_metrics(ui);
                self.sync_vm_specs(ui);
                self.sync_cost_estimator(ui);
                if provider_changed {
                    self.sync_disk_type_options(ui);
                    self.sync_storage_models(ui);
                    self.sync_multi_vm_and_inventory(ui);
                    self.sync_safety_schedule_controls(ui);
                }
                self.request_own_status(ui, false);
                let skipped = dirty.dirty_labels();
                if !skipped.is_empty() {
                    self.push_ui_log_deferred(
                        ui,
                        "ui",
                        format!(
                            "Preserved unsaved edits in dirty section(s) during config reload: {}.",
                            skipped.join(", ")
                        ),
                    );
                }
                let env_path = self.env_path.clone();
                self.push_ui_log_deferred(
                    ui,
                    "ui",
                    format!("Configuration loaded ({key_count} keys from {env_path})."),
                );
                if first_load || provider_changed {
                    self.refresh_all(ui);
                    self.schedule_status_poll_timer();
                }
            }
            BackendEvent::SettingsSaved {
                section,
                ok,
                message,
                detail,
                refresh_cloud,
            } => {
                self.finish_save_settings();
                self.sync_busy_state(ui);
                let pending_entries = self
                    .pending_save_entries
                    .iter()
                    .position(|(s, _)| s == &section)
                    .and_then(|pos| self.pending_save_entries.remove(pos))
                    .map(|(_, entries)| entries);
                let state = ui.global::<AppState>();
                if !self.is_action_busy() {
                    state.set_banner_ok(ok);
                    state.set_banner_text(message.clone().into());
                }
                if ok {
                    if let Some(entries) = pending_entries {
                        self.apply_config_entries(&entries);
                    }
                    match section.as_str() {
                        "streaming" => {
                            state.set_streaming_dirty(false);
                            let saved_ts = self
                                .config
                                .get("TAILSCALE_AUTH_KEY")
                                .map(|s| s.trim())
                                .unwrap_or("");
                            state.set_saved_tailscale_auth_key(saved_ts.into());
                        }
                        "safety" => state.set_safety_dirty(false),
                        "github" => state.set_github_dirty(false),
                        "machine" => self.reconcile_machine_dirty_flags(ui),
                        "all" => {
                            self.clear_all_dirty_flags(ui);
                            if let Some(saved_gh) = self.config.get("GITHUB_TOKEN") {
                                state.set_github_token(saved_gh.clone().into());
                            }
                            let saved_ts = self
                                .config
                                .get("TAILSCALE_AUTH_KEY")
                                .map(|s| s.trim())
                                .unwrap_or("");
                            state.set_saved_tailscale_auth_key(saved_ts.into());
                            state.set_own_mac_error(SharedString::default());
                            self.request_own_status(ui, false);
                        }
                        _ => {}
                    }
                    state.set_last_saved_section(section.clone().into());
                    self.update_setup_incomplete(ui);
                    if matches!(
                        section.as_str(),
                        "gcp" | "aws" | "windows" | "streaming" | "all"
                    ) {
                        self.sync_vm_specs(ui);
                        self.sync_cost_estimator(ui);
                    }
                } else {
                    self.pending_nav = None;
                    if section == "all"
                        && matches!(
                            self.post_save_action,
                            PostSaveAction::CreateBox | PostSaveAction::StartBox
                        )
                    {
                        self.post_save_action = PostSaveAction::None;
                    }
                    if section == "safety"
                        && self.post_save_action == PostSaveAction::SyncWatchdogLimits
                    {
                        self.post_save_action = PostSaveAction::None;
                        state.set_watchdog_syncing(false);
                        state.set_watchdog_sync_state("failed".into());
                        state.set_watchdog_sync_message(
                            format!("Save failed before VM sync: {message}").into(),
                        );
                    }
                }
                self.show_toast(ui, ok, message.clone());
                self.push_log_deferred(
                    ui,
                    format!("{} [CONFIG] {detail}", if ok { "[OK]" } else { "[ERROR]" }),
                );
                let had_pending_nav = ok
                    && section == "all"
                    && self.saving_config_count == 0
                    && self.pending_nav.is_some();
                if had_pending_nav {
                    self.execute_pending_nav(ui);
                }
                let post_action = if self.saving_config_count == 0 {
                    std::mem::replace(&mut self.post_save_action, PostSaveAction::None)
                } else {
                    PostSaveAction::None
                };
                if self.pending_action.is_some() && (!ok || self.saving_config_count == 0) {
                    if let Some(pending) = self.pending_action.take() {
                        let boot_wait = std::mem::take(&mut self.pending_action_boot_wait);
                        if !ok {
                            self.active_action_ui_kind.clear();
                        }
                        self.sync_busy_state(ui);
                        if ok {
                            if boot_wait {
                                self.start_session_action(ui, pending.args, &pending.label);
                            } else {
                                self.start_action(ui, pending.args, &pending.label);
                            }
                        } else {
                            let err_msg = format!(
                                "Aborted {} because saving settings failed: {message}",
                                pending.label
                            );
                            state.set_banner_ok(false);
                            state.set_banner_text(err_msg.clone().into());
                            self.show_toast(ui, false, err_msg.clone());
                            self.push_log_deferred(ui, format!("[ERROR] [CONFIG] {err_msg}"));
                        }
                    }
                } else if self.pending_action.is_none()
                    && self.saving_config_count == 0
                    && ok
                    && !had_pending_nav
                {
                    match post_action {
                        PostSaveAction::CreateBox => {
                            self.create_box(ui);
                        }
                        PostSaveAction::StartBox => {
                            self.start_box(ui);
                        }
                        PostSaveAction::RefreshCloud => {
                            self.refresh_all(ui);
                        }
                        PostSaveAction::SyncWatchdogLimits => {
                            self.sync_watchdog_limits(ui);
                        }
                        PostSaveAction::None => {
                            if refresh_cloud {
                                self.refresh_all(ui);
                            }
                        }
                    }
                }
            }
            BackendEvent::StatusLoaded {
                provider,
                generation,
                target_generation,
                status: st,
            } => {
                let slot = provider.to_index() as usize;
                if self.status_in_flight_gen[slot] == Some((generation, target_generation)) {
                    self.status_in_flight_gen[slot] = None;
                }
                // Discard stale status responses from an older provider or target generation.
                if !self.is_current_status_event(provider, generation, target_generation) {
                    return;
                }
                self.status = st;
                self.status_synced = true;
                self.status_target_generation = Some(target_generation);
                self.consecutive_status_errors = 0;
                self.update_setup_incomplete(ui);
                self.update_running_since_for_active_target(ui);
                self.maybe_finish_cloud_sync(ui);
                self.sync_hero_metrics(ui);
                if self.bootstrap_polling
                    && (self.active_vm_is_missing()
                        || is_vm_stopped_or_deleted_state(&self.status.state))
                {
                    self.stop_bootstrap_polling(ui);
                }
                self.maybe_refresh_pairing_status(ui);
                self.schedule_status_poll_timer();
            }
            BackendEvent::StatusError {
                provider,
                generation,
                target_generation,
                error,
            } => {
                let slot = provider.to_index() as usize;
                if self.status_in_flight_gen[slot] == Some((generation, target_generation)) {
                    self.status_in_flight_gen[slot] = None;
                }
                if !self.is_current_status_event(provider, generation, target_generation) {
                    return;
                }
                self.consecutive_status_errors = self.consecutive_status_errors.saturating_add(1);
                let clean = backend::clean_log_message(&error.message);
                let msg = format!("{} status sync failed: {clean}", provider.short_label());
                self.set_banner_status(ui, "error", msg.clone());
                self.apply_structured_error_hint(ui, &error);
                self.show_toast(ui, false, msg.clone());
                self.push_ui_log_deferred(ui, "warn", msg);
                self.status_synced = true;
                self.maybe_finish_cloud_sync(ui);
                self.sync_hero_metrics(ui);
                self.schedule_status_poll_timer();
            }
            BackendEvent::OwnStatusLoaded(own_st) => {
                let manual = self.own_check_manual;
                self.own_status_checking = false;
                self.own_check_manual = false;
                self.own_status = own_st.clone();
                let state = ui.global::<AppState>();
                state.set_own_checking(false);
                state.set_own_resolved_ip(own_st.resolved_ip.clone().into());
                state.set_own_transport(own_st.transport.clone().into());
                state.set_own_reachable(own_st.reachable);
                if !self.own_waking {
                    let status_label = if own_st.reachable {
                        "ONLINE"
                    } else {
                        "OFFLINE"
                    };
                    state.set_own_status(status_label.into());
                }
                if manual {
                    let msg = if own_st.reachable {
                        format!(
                            "Own PC is ONLINE on {}:47989 ({}).",
                            own_st.resolved_ip, own_st.transport
                        )
                    } else {
                        format!(
                            "Own PC is OFFLINE on {}:47989 ({}).",
                            own_st.resolved_ip, own_st.transport
                        )
                    };
                    state.set_banner_ok(own_st.reachable);
                    state.set_banner_text(msg.clone().into());
                    self.push_ui_log_deferred(
                        ui,
                        if own_st.reachable { "ok" } else { "warn" },
                        msg,
                    );
                }
            }
            BackendEvent::OwnStatusError(err) => {
                let manual = self.own_check_manual;
                self.own_status_checking = false;
                self.own_check_manual = false;
                let state = ui.global::<AppState>();
                state.set_own_checking(false);
                state.set_own_reachable(false);
                if !self.own_waking {
                    state.set_own_status(if state.get_own_host().trim().is_empty() {
                        SharedString::default()
                    } else {
                        "OFFLINE".into()
                    });
                }
                if manual {
                    let msg = format!("Own PC status check failed: {err}");
                    state.set_banner_ok(false);
                    state.set_banner_text(msg.clone().into());
                    self.show_toast(ui, false, msg.clone());
                    self.push_ui_log_deferred(ui, "warn", msg);
                }
            }
            BackendEvent::StageEvent {
                action_id,
                id,
                state,
                text,
            } => {
                if self.is_active_action(action_id) {
                    self.apply_stage_event(ui, &id, &state, &text);
                }
            }
            BackendEvent::SessionStageEvent {
                session_id,
                id,
                state,
                text,
            } => {
                if self.session_id == Some(session_id) {
                    self.apply_stage_event(ui, &id, &state, &text);
                }
            }
            BackendEvent::SessionPhaseChanged {
                session_id,
                phase,
                target,
                text,
            } => {
                if self.session_id != Some(session_id) {
                    return;
                }
                self.session_phase = phase;
                if let Some(t) = target.filter(|s| !s.trim().is_empty()) {
                    self.session_target = t;
                } else if self.session_target.is_empty() {
                    if !self.status.tailscale_ip.is_empty() {
                        self.session_target = self.status.tailscale_ip.clone();
                    } else if !self.status.external_ip.is_empty() {
                        self.session_target = self.status.external_ip.clone();
                    }
                }
                match phase {
                    SessionPhase::Streaming => {
                        if self.boot_wait_active {
                            self.reset_boot_stepper(ui, false);
                        }
                        self.status.sunshine_ready = true;
                        self.sync_session_state(ui);
                        self.sync_busy_state(ui);
                        let state = ui.global::<AppState>();
                        state.set_sunshine_ready(true);
                        let banner = if state.get_auto_stop_on_exit() {
                            "Moonlight session active — Auto-Stop armed (no 20m timeout)"
                        } else {
                            "Moonlight session active"
                        };
                        state.set_banner_ok(true);
                        state.set_banner_text(banner.into());
                        self.push_ui_log_deferred(
                            ui,
                            "ok",
                            if text.is_empty() {
                                banner.to_string()
                            } else {
                                text
                            },
                        );
                        self.force_status_poll();
                    }
                    SessionPhase::Stopping => {
                        self.sync_session_state(ui);
                        let state = ui.global::<AppState>();
                        state.set_banner_ok(true);
                        let banner = if text.is_empty() {
                            "Moonlight closed — auto-stopping VM to halt GPU billing...".to_string()
                        } else {
                            text
                        };
                        state.set_banner_text(banner.into());
                    }
                    SessionPhase::Booting | SessionPhase::Idle => {
                        self.sync_session_state(ui);
                    }
                }
            }
            BackendEvent::SessionFinished {
                session_id,
                ok,
                cancelled,
                message,
                error_hint,
                error_recovery,
            } => {
                if self.session_id != Some(session_id) {
                    return;
                }
                self.finish_session();
                if self.boot_wait_active {
                    self.reset_boot_stepper(ui, false);
                }
                self.sync_session_state(ui);
                self.sync_busy_state(ui);
                let state = ui.global::<AppState>();
                state.set_banner_ok(ok || cancelled);
                state.set_banner_text(message.clone().into());
                if ok || cancelled {
                    self.clear_error_hint(ui);
                } else {
                    let err = crate::state::StructuredError {
                        message: message.clone(),
                        code: None,
                        category: None,
                        hint: error_hint,
                        recovery: error_recovery,
                    };
                    self.apply_structured_error_hint(ui, &err);
                }
                let log_prefix = if cancelled {
                    "[WARN]"
                } else if ok {
                    "[OK]"
                } else {
                    "[ERROR]"
                };
                self.push_log_deferred(ui, format!("{log_prefix} {message}"));
                let gen = self.provider_generation;
                self.force_status_poll();
                match self.provider {
                    Provider::Gcp => {
                        backend::fetch_gcp_discover(self.tx.clone(), gen);
                    }
                    Provider::Aws => {
                        backend::fetch_aws_discover(self.tx.clone(), gen);
                    }
                }
            }
            BackendEvent::DepsLoaded(deps) => {
                self.deps = deps;
                let state = ui.global::<AppState>();
                state.set_deps_loading(false);
                state.set_deps_error("".into());
                self.sync_deps_model(ui);
            }
            BackendEvent::DepsError(err) => {
                let state = ui.global::<AppState>();
                state.set_deps_loading(false);
                state.set_deps_error(err.clone().into());
                state.set_deps_all_ready(false);
                state.set_deps_status_text("Check Failed".into());
                self.push_log_deferred(
                    ui,
                    format!("[ERROR] [DEPS] Dependency check failed: {err}"),
                );
            }
            BackendEvent::AwsConfigureResult { ok, message } => {
                if ok {
                    self.push_log_deferred(ui, format!("[INFO] {message}"));
                    self.show_toast(ui, true, message);
                } else {
                    self.push_log_deferred(ui, format!("[ERROR] {message}"));
                    let state = ui.global::<AppState>();
                    if !self.is_action_busy() {
                        state.set_banner_ok(false);
                        state.set_banner_text(message.clone().into());
                    }
                    self.show_toast(ui, false, message);
                }
            }
            BackendEvent::PairingStatusLoaded { generation, status } => {
                self.pairing_in_flight = false;
                if generation != self.provider_generation {
                    return;
                }
                let normalized = match status.status.as_str() {
                    "paired" => "paired",
                    "unpaired" => "unpaired",
                    _ if status.paired => "paired",
                    _ => "unknown",
                };
                let state = ui.global::<AppState>();
                state.set_pairing_status(normalized.into());
                state.set_pairing_client_count(status.client_count as i32);
                if normalized == "paired" {
                    self.pending_pairing_recovery = None;
                    state.set_pairing_recovery_text(SharedString::default());
                }
            }
            BackendEvent::BootstrapLoaded(bs) => {
                self.checking_bootstrap = false;
                self.bootstrap = bs;
                let state = ui.global::<AppState>();
                state.set_checking_bootstrap(false);

                let overall_state = if !self.bootstrap.overall_state.trim().is_empty() {
                    self.bootstrap.overall_state.trim().to_ascii_lowercase()
                } else if self.bootstrap.failed {
                    "failed".to_string()
                } else if self.bootstrap.ready {
                    "ready".to_string()
                } else {
                    "installing".to_string()
                };
                let is_failed = self.bootstrap.failed || overall_state == "failed";
                let is_ready = self.bootstrap.ready && !is_failed;

                state.set_bootstrap_ready(is_ready);
                state.set_bootstrap_failed(is_failed);
                state.set_bootstrap_overall_state(overall_state.as_str().into());
                state.set_bootstrap_source(self.bootstrap.source.as_str().into());
                state.set_bootstrap_failed_stage(self.bootstrap.failed_stage.as_str().into());
                state.set_bootstrap_failure_reason(self.bootstrap.failure_reason.as_str().into());
                state.set_bootstrap_recovery_hint(self.bootstrap.recovery_hint.as_str().into());

                let stage_rows: Vec<BootstrapStageRow> = self
                    .bootstrap
                    .stages
                    .iter()
                    .enumerate()
                    .map(|(i, s)| {
                        let norm_state = match s.state.trim().to_ascii_lowercase().as_str() {
                            "ok" | "done" => "ok",
                            "running" => "running",
                            "warn" | "warning" => "warn",
                            "failed" | "error" => "failed",
                            "skipped" => "skipped",
                            _ => "pending",
                        };
                        let label = match norm_state {
                            "ok" => "Done",
                            "running" => "Running",
                            "warn" => "Warn",
                            "failed" => "Failed",
                            "skipped" => "Skipped",
                            _ => "Pending",
                        };
                        BootstrapStageRow {
                            index: if s.index > 0 { s.index } else { (i + 1) as i32 },
                            total: s.total,
                            name: if !s.name.is_empty() {
                                s.name.as_str().into()
                            } else {
                                s.id.as_str().into()
                            },
                            state: norm_state.into(),
                            state_label: label.into(),
                            message: s.message.as_str().into(),
                        }
                    })
                    .collect();

                let mut left_rows = Vec::with_capacity(stage_rows.len().div_ceil(2));
                let mut right_rows = Vec::with_capacity(stage_rows.len() / 2);
                for (idx, row) in stage_rows.iter().cloned().enumerate() {
                    if idx % 2 == 0 {
                        left_rows.push(row);
                    } else {
                        right_rows.push(row);
                    }
                }
                state.set_bootstrap_stages(ModelRc::new(VecModel::from(stage_rows)));
                state.set_bootstrap_stages_left(ModelRc::new(VecModel::from(left_rows)));
                state.set_bootstrap_stages_right(ModelRc::new(VecModel::from(right_rows)));

                let tail: Vec<SharedString> = self
                    .bootstrap
                    .last_lines
                    .iter()
                    .rev()
                    .take(40)
                    .rev()
                    .map(|s| SharedString::from(s.as_str()))
                    .collect();
                let count = tail.len();
                let last_non_empty = tail
                    .iter()
                    .rev()
                    .find(|l| !l.trim().is_empty())
                    .map(|l| l.to_string());
                state.set_bootstrap_lines(ModelRc::new(VecModel::from(tail)));
                if is_failed || is_ready || overall_state == "degraded" {
                    self.stop_bootstrap_polling(ui);
                }

                let (_banner_ok, log_level, status_msg) = if is_failed {
                    let detail = if !self.bootstrap.failed_stage.is_empty() {
                        self.bootstrap.failed_stage.clone()
                    } else if let Some(line) = last_non_empty {
                        format!("VM bootstrap failed: {line}")
                    } else {
                        "VM bootstrap failed".to_string()
                    };
                    let msg = if !self.bootstrap.failure_reason.is_empty() {
                        format!(
                            "{detail} — {} ({count} recent console line(s))",
                            self.bootstrap.failure_reason
                        )
                    } else {
                        format!("{detail} ({count} recent console line(s))")
                    };
                    self.show_toast(ui, false, msg.clone());
                    (false, "error", msg)
                } else if overall_state == "degraded" {
                    (
                        true,
                        "warn",
                        "VM bootstrap complete with warnings — streaming ready.".to_string(),
                    )
                } else if is_ready {
                    (
                        true,
                        "ok",
                        "VM bootstrap complete — ready for Start & Play!".to_string(),
                    )
                } else {
                    (
                        true,
                        "ui",
                        format!(
                            "VM bootstrap still running — loaded {count} recent console line(s)."
                        ),
                    )
                };
                self.set_banner_status(
                    ui,
                    if is_failed {
                        "error"
                    } else if overall_state == "degraded" {
                        "warn"
                    } else {
                        "ok"
                    },
                    status_msg.clone(),
                );
                if overall_state == "degraded" && !is_failed {
                    state.set_banner_ok(true);
                }
                if is_failed {
                    self.show_toast(ui, false, status_msg.clone());
                }
                self.push_ui_log_deferred(ui, log_level, status_msg);
            }
            BackendEvent::BootstrapError(error) => {
                self.checking_bootstrap = false;
                let state = ui.global::<AppState>();
                state.set_checking_bootstrap(false);
                if self.bootstrap_polling {
                    let msg = format!(
                        "Transient bootstrap poll error (will retry): {}",
                        error.message
                    );
                    self.push_ui_log_deferred(ui, "warn", msg);
                } else {
                    let clean = backend::clean_log_message(&error.message);
                    let msg = format!("Bootstrap check failed: {clean}");
                    self.set_banner_status(ui, "error", msg.clone());
                    let mut boot_err = error.clone();
                    if boot_err.hint.is_none() {
                        boot_err.hint = Some(msg.clone());
                    }
                    if boot_err.recovery.is_none() {
                        boot_err.recovery = Some(ErrorRecovery::BootTimeout);
                    }
                    self.apply_structured_error_hint(ui, &boot_err);
                    self.show_toast(ui, false, msg.clone());
                    self.push_ui_log_deferred(ui, "warn", msg);
                }
            }
            BackendEvent::GcpDiscovered {
                generation,
                discovery: disc,
            } => {
                if !self.is_current_provider_event(Provider::Gcp, generation) {
                    return;
                }
                let sync_status = disc.effective_sync_status();
                let fatal_error = disc.fatal_error.clone();
                let warnings = disc.warnings.clone();
                for w in &warnings {
                    let clean = backend::clean_log_message(w);
                    self.push_log_deferred(ui, format!("[WARN] [BACKEND] {clean}"));
                }
                self.snapshots = disc.snapshots.clone();
                self.gcp_disc = Some(disc);
                self.update_setup_incomplete(ui);
                self.discovery_synced = true;
                self.maybe_finish_cloud_sync(ui);
                self.sync_multi_vm_and_inventory(ui);
                self.update_running_since_for_active_target(ui);
                self.sync_region_model(ui);
                self.sync_disk_type_options(ui);
                self.sync_gpu_presets(ui);
                self.sync_hero_metrics(ui);
                self.sync_vm_specs(ui);
                self.sync_cost_estimator(ui);
                self.sync_storage_models(ui);
                self.sync_budget_progress(ui);
                if self.backend_ok {
                    backend::fetch_gcp_spend(self.tx.clone());
                }
                if let Some(d) = &self.gcp_disc {
                    let summary = format!(
                        "GCP discovery synced ({sync_status}): {} VM(s), {} disk(s), {} snapshot(s), {} GPU preset(s).",
                        d.instances.len(),
                        d.disks.len(),
                        self.snapshots.len(),
                        d.presets.len()
                    );
                    self.push_ui_log_deferred(
                        ui,
                        if sync_status == "ok" { "ui" } else { "warn" },
                        summary,
                    );
                }
                self.apply_discovery_status(
                    ui,
                    Provider::Gcp,
                    sync_status,
                    &fatal_error,
                    &warnings,
                );
            }
            BackendEvent::GcpDiscoverError { generation, error } => {
                if !self.is_current_provider_event(Provider::Gcp, generation) {
                    return;
                }
                self.discovery_synced = true;
                self.maybe_finish_cloud_sync(ui);
                self.sync_multi_vm_and_inventory(ui);
                self.sync_hero_metrics(ui);
                let clean = backend::clean_log_message(&error.message);
                let msg = format!("GCP sync failed: {clean}");
                self.apply_discovery_error(ui, Provider::Gcp, &error.message, &clean);
                self.apply_structured_error_code(ui, &error);
                self.show_toast(ui, false, msg.clone());
                self.push_ui_log_deferred(ui, "warn", msg);
            }
            BackendEvent::AwsDiscovered {
                generation,
                discovery: disc,
            } => {
                if !self.is_current_provider_event(Provider::Aws, generation) {
                    return;
                }
                let sync_status = disc.effective_sync_status();
                let fatal_error = disc.fatal_error.clone();
                let warnings = disc.warnings.clone();
                for w in &warnings {
                    let clean = backend::clean_log_message(w);
                    self.push_log_deferred(ui, format!("[WARN] [BACKEND] {clean}"));
                }
                self.snapshots = disc.snapshots.clone();
                self.aws_disc = Some(disc);
                self.update_setup_incomplete(ui);
                self.discovery_synced = true;
                self.maybe_finish_cloud_sync(ui);
                self.sync_multi_vm_and_inventory(ui);
                self.update_running_since_for_active_target(ui);
                self.sync_region_model(ui);
                self.sync_disk_type_options(ui);
                self.sync_gpu_presets(ui);
                self.sync_hero_metrics(ui);
                self.sync_vm_specs(ui);
                self.sync_cost_estimator(ui);
                self.sync_storage_models(ui);
                self.sync_budget_progress(ui);
                if let Some(d) = &self.aws_disc {
                    let summary = format!(
                        "AWS discovery synced ({sync_status}): {} VM(s), {} volume(s), {} snapshot(s), {} GPU preset(s).",
                        d.instances.len(),
                        d.disks.len(),
                        d.snapshots.len(),
                        d.presets.len()
                    );
                    self.push_ui_log_deferred(
                        ui,
                        if sync_status == "ok" { "ui" } else { "warn" },
                        summary,
                    );
                }
                self.apply_discovery_status(
                    ui,
                    Provider::Aws,
                    sync_status,
                    &fatal_error,
                    &warnings,
                );
            }
            BackendEvent::AwsDiscoverError { generation, error } => {
                if !self.is_current_provider_event(Provider::Aws, generation) {
                    return;
                }
                self.update_setup_incomplete(ui);
                self.discovery_synced = true;
                self.maybe_finish_cloud_sync(ui);
                self.sync_multi_vm_and_inventory(ui);
                self.sync_hero_metrics(ui);
                let clean = backend::clean_log_message(&error.message);
                let msg = format!("AWS sync failed: {clean}");
                self.apply_discovery_error(ui, Provider::Aws, &error.message, &clean);
                self.apply_structured_error_code(ui, &error);
                self.show_toast(ui, false, msg.clone());
                self.push_ui_log_deferred(ui, "warn", msg);
            }
            BackendEvent::QuotaLoaded {
                provider,
                generation,
                report: rep,
            } => {
                if !self.is_current_provider_event(provider, generation) {
                    return;
                }
                ui.global::<AppState>().set_checking_quota(false);
                self.quota_report = Some(rep);
                self.sync_quota_model(ui);
            }
            BackendEvent::QuotaError {
                provider,
                generation,
                error,
            } => {
                if !self.is_current_provider_event(provider, generation) {
                    return;
                }
                let state = ui.global::<AppState>();
                state.set_checking_quota(false);
                let clean = backend::clean_log_message(&error.message);
                let msg = format!("{} quota check failed: {clean}", provider.short_label());
                self.set_banner_status(ui, "error", msg.clone());
                let mut qerr = error.clone();
                if qerr.hint.is_none() {
                    let classified = backend::classify_structured_error(&error.message);
                    if classified.hint.is_none() {
                        qerr.hint = Some(format!(
                            "{} quota check failed: {clean}. Verify credentials in Setup or retry.",
                            provider.short_label()
                        ));
                    }
                }
                self.apply_structured_error_hint(ui, &qerr);
                self.show_toast(ui, false, msg.clone());
                self.push_ui_log_deferred(ui, "warn", msg);
            }
            BackendEvent::AwsSpendLoaded(rep) => {
                ui.global::<AppState>().set_checking_spend(false);
                self.aws_spend = Some(rep);
                self.sync_disk_type_options(ui);
                self.sync_cost_estimator(ui);
                self.sync_aws_spend(ui);
                self.sync_budget_progress(ui);
            }
            BackendEvent::AwsSpendError(error) => {
                let state = ui.global::<AppState>();
                state.set_checking_spend(false);
                let clean = backend::clean_log_message(&error.message);
                let msg = format!("AWS spend check failed: {clean}");
                self.set_banner_status(ui, "error", msg.clone());
                let mut serr = error.clone();
                if serr.hint.is_none() {
                    let classified = backend::classify_structured_error(&error.message);
                    if classified.hint.is_none() {
                        serr.hint = Some(format!(
                            "AWS spend check failed: {clean}. Verify AWS Cost Explorer permissions in Setup."
                        ));
                    }
                }
                self.apply_structured_error_hint(ui, &serr);
                self.show_toast(ui, false, msg.clone());
                self.push_ui_log_deferred(ui, "warn", msg);
            }
            BackendEvent::GcpSpendLoaded(rep) => {
                ui.global::<AppState>().set_checking_spend(false);
                self.gcp_spend = Some(rep);
                self.sync_disk_type_options(ui);
                self.sync_cost_estimator(ui);
                self.sync_gcp_spend(ui);
                self.sync_budget_progress(ui);
            }
            BackendEvent::GcpSpendError(error) => {
                let state = ui.global::<AppState>();
                state.set_checking_spend(false);
                let msg = format!("GCP local spend check failed: {error}");
                state.set_banner_ok(false);
                state.set_banner_text(msg.clone().into());
                self.show_toast(ui, false, msg.clone());
                self.push_ui_log_deferred(ui, "warn", msg);
            }
            BackendEvent::LatencyLoaded(rep) => {
                self.testing_latency = false;
                let state = ui.global::<AppState>();
                state.set_testing_latency(false);
                let rep_provider = if rep.provider.eq_ignore_ascii_case("aws") {
                    Provider::Aws
                } else {
                    Provider::Gcp
                };
                let rec = rep.recommended_region.clone();
                let rec_ms = rep.recommended_ms;
                let reachable_count = rep.regions.iter().filter(|r| r.reachable).count();
                let total_count = rep.regions.len();
                let dur_ms = rep.duration_ms;

                match rep_provider {
                    Provider::Gcp => self.gcp_latency = Some(rep),
                    Provider::Aws => self.aws_latency = Some(rep),
                }
                if rep_provider == self.provider {
                    self.sync_region_model(ui);
                }
                let msg = if !rec.is_empty() {
                    format!(
                            "{} latency test complete ({reachable_count}/{total_count} reachable in {dur_ms} ms) — fastest: {rec} ({rec_ms} ms).",
                            rep_provider.short_label()
                        )
                } else {
                    format!(
                            "{} latency test complete ({total_count} regions timed out in {dur_ms} ms).",
                            rep_provider.short_label()
                        )
                };
                if !self.is_action_busy() {
                    state.set_banner_ok(reachable_count > 0);
                    state.set_banner_text(msg.clone().into());
                }
                self.push_ui_log_deferred(ui, if reachable_count > 0 { "ok" } else { "warn" }, msg);
            }
            BackendEvent::LatencyError(error) => {
                self.testing_latency = false;
                let state = ui.global::<AppState>();
                state.set_testing_latency(false);
                let clean = backend::clean_log_message(&error.message);
                let msg = format!("Latency test failed: {clean}");
                if !self.is_action_busy() {
                    self.set_banner_status(ui, "error", msg.clone());
                }
                self.apply_structured_error_hint(ui, &error);
                self.show_toast(ui, false, msg.clone());
                self.push_ui_log_deferred(ui, "warn", msg);
            }
            BackendEvent::CredentialsTested {
                provider,
                ok,
                message,
            } => {
                self.testing_credentials = false;
                let state = ui.global::<AppState>();
                state.set_testing_credentials(false);
                if provider == self.provider {
                    let mut display_msg = message.clone();
                    if !ok && provider == Provider::Gcp && state.get_gcp_dirty() {
                        display_msg.push_str(
                            " (Click Save & Sync Cloud to persist your newly selected JSON key first.)",
                        );
                    }
                    state.set_cred_test_status(if ok { "ok" } else { "error" }.into());
                    state.set_cred_test_message(display_msg.clone().into());
                    if !self.is_action_busy() {
                        state.set_banner_ok(ok);
                        state.set_banner_text(display_msg.clone().into());
                    }
                    self.show_toast(ui, ok, display_msg.clone());
                }
                self.push_ui_log_deferred(
                    ui,
                    if ok { "ok" } else { "error" },
                    format!("{} credential test: {message}", provider.short_label()),
                );
            }
            BackendEvent::PreflightCompleted { provider, result } => {
                self.preflight_in_flight = false;
                let state = ui.global::<AppState>();
                state.set_preflight_running(false);
                let pending = self.pending_start_and_play.take();
                if provider != self.provider {
                    return;
                }
                match result {
                    Ok(report) if report.ok => {
                        state.set_preflight_error(SharedString::default());
                        self.push_ui_log_deferred(
                            ui,
                            "ok",
                            format!(
                                "{} preflight checks passed — launching VM.",
                                provider.short_label()
                            ),
                        );
                        if let Some((args, label)) = pending {
                            self.start_boot_wait_action(ui, args, &label);
                        }
                    }
                    Ok(report) => {
                        let summary = Self::format_preflight_banner(&report);
                        state.set_preflight_error(summary.clone().into());
                        state.set_banner_ok(false);
                        state.set_banner_text(
                            "Preflight failed — VM was not started. Open Setup to fix.".into(),
                        );
                        self.push_ui_log_deferred(ui, "error", summary);
                    }
                    Err(err) => {
                        let summary = format!("Preflight check failed — VM was not started: {err}");
                        state.set_preflight_error(summary.clone().into());
                        state.set_banner_ok(false);
                        state.set_banner_text(summary.clone().into());
                        self.push_ui_log_deferred(ui, "error", summary);
                    }
                }
            }
            BackendEvent::UpdateChecked(info) => {
                self.update_info = Some(info);
                self.sync_update_ui(ui);
            }
            BackendEvent::UpdateProgress {
                percent,
                downloaded_bytes,
                total_bytes,
                stage,
            } => {
                let state = ui.global::<AppState>();
                let frac = (percent as f32 / 100.0).clamp(0.0, 1.0);
                state.set_update_progress(frac);
                let pct = percent as i32;
                if state.get_update_progress_percent() != pct {
                    state.set_update_progress_percent(pct);
                }
                let detail = if total_bytes > 0 {
                    let dl_mb = downloaded_bytes as f64 / (1024.0 * 1024.0);
                    let tot_mb = total_bytes as f64 / (1024.0 * 1024.0);
                    format!("{stage} ({dl_mb:.1} / {tot_mb:.1} MB)")
                } else if downloaded_bytes > 0 {
                    let dl_mb = downloaded_bytes as f64 / (1024.0 * 1024.0);
                    format!("{stage} ({dl_mb:.1} MB)")
                } else {
                    stage
                };
                state.set_update_progress_text(detail.clone().into());
                state.set_banner_ok(true);
                state.set_banner_text(detail.into());
            }
            BackendEvent::UpdateApplied {
                ok,
                message,
                error_kind,
                restart_exe,
            } => {
                self.updating = false;
                let state = ui.global::<AppState>();
                state.set_updating(false);
                self.push_log_deferred(
                    ui,
                    format!("{} {message}", if ok { "[OK]" } else { "[ERROR]" }),
                );
                if !ok {
                    if let (Some(kind), Some(info)) = (error_kind, self.update_info.as_mut()) {
                        info.error = Some(UpdateError::new(kind, message.clone()));
                    }
                    self.apply_update_failure_ui(ui, &message);
                } else {
                    state.set_update_progress(1.0);
                    state.set_update_progress_percent(100);
                    state.set_update_failed(false);
                    state.set_update_failure_text(SharedString::default());
                    state.set_update_status_level("ok".into());
                    state.set_update_status_text(message.clone().into());
                    state.set_banner_ok(true);
                    state.set_banner_text(message.clone().into());
                    if let Some(exe_path) = restart_exe {
                        updater::release_app_mutex();
                        match restart_or_rollback(&exe_path, |p| {
                            build_restart_command(p).spawn().map(|_| ())
                        }) {
                            Ok(()) => {
                                let _ = ui.hide();
                            }
                            Err(err_msg) => {
                                updater::reacquire_app_mutex();
                                updater::sync_uninstall_registry_version(
                                    &exe_path,
                                    crate::APP_VERSION,
                                );
                                self.apply_update_failure_ui(ui, &err_msg);
                                self.push_log_deferred(ui, format!("[ERROR] {err_msg}"));
                            }
                        }
                    }
                }
            }
            BackendEvent::DepInstallProgress {
                action_id,
                tool_name,
                percent,
                stage,
            } => {
                if !self.is_active_action(action_id) {
                    return;
                }
                self.dep_installing = true;
                if self.active_action_kind.is_none() {
                    self.active_action_kind = Some(ActiveActionKind::DepInstall);
                }
                self.sync_busy_state(ui);
                let state = ui.global::<AppState>();
                let frac = (percent as f32 / 100.0).clamp(0.0, 1.0);
                state.set_dep_installing_name(tool_name.into());
                state.set_dep_install_progress(frac);
                let pct = percent as i32;
                if state.get_dep_install_percent() != pct {
                    state.set_dep_install_percent(pct);
                }
                state.set_dep_install_text(stage.clone().into());
                state.set_banner_ok(true);
                state.set_banner_text(stage.into());
            }
            BackendEvent::LogLine(line) => {
                self.push_log_deferred(ui, line);
            }
            BackendEvent::WatchdogLimitsSynced {
                provider,
                generation,
                ok,
                vm_name,
                vm_running,
                message,
            } => {
                if !self.is_current_provider_event(provider, generation) {
                    return;
                }
                let state = ui.global::<AppState>();
                state.set_watchdog_syncing(false);
                if ok {
                    if vm_running {
                        state.set_watchdog_sync_state("synced".into());
                        state.set_watchdog_sync_message(
                            format!(
                                "Synced to running VM ({vm_name}) — New limits apply within 2 minutes without restarting."
                            )
                            .into(),
                        );
                        let toast_msg = format!("Watchdog limits synced to running VM {vm_name}");
                        self.show_toast(ui, true, toast_msg);
                    } else {
                        state.set_watchdog_sync_state("pending-start".into());
                        state.set_watchdog_sync_message(
                            format!("Synced to stopped VM ({vm_name}) — Applies on next start.")
                                .into(),
                        );
                        let toast_msg =
                            format!("Watchdog limits synced to stopped VM {vm_name} (applies on next start)");
                        self.show_toast(ui, true, toast_msg);
                    }
                    self.push_log_deferred(ui, format!("[OK] [WATCHDOG] {message}"));
                } else {
                    state.set_watchdog_sync_state("failed".into());
                    state.set_watchdog_sync_message(
                        format!("Sync failed for {vm_name}: {message} (saved locally to .env)")
                            .into(),
                    );
                    self.show_toast(
                        ui,
                        false,
                        format!("Saved locally, but VM watchdog sync failed: {message}"),
                    );
                    self.push_log_deferred(
                        ui,
                        format!("[ERROR] [WATCHDOG] Failed to sync limits to {vm_name}: {message}"),
                    );
                }
            }
            BackendEvent::WarnEvent { action_id, message } => {
                if self.is_active_action(action_id) {
                    let state = ui.global::<AppState>();
                    state.set_banner_ok(false);
                    state.set_banner_text(message.clone().into());
                    self.show_toast(ui, false, message);
                }
            }
            BackendEvent::ActionFinished {
                action_id,
                ok,
                cancelled,
                message,
                error,
            } => {
                // Ignore late ActionFinished events from previously cancelled actions
                // so they cannot clobber `action_in_flight` or state for a newly started action.
                if !self.is_active_action(action_id) {
                    return;
                }
                let was_dep_install = self.dep_installing;
                self.own_waking = false;
                let was_boot_wait = self.boot_wait_active;
                let was_pair_action = std::mem::take(&mut self.last_action_is_pair);
                let pairing_recovery = self.pending_pairing_recovery.take();
                let action_kind = self.active_action_kind.unwrap_or(if was_dep_install {
                    ActiveActionKind::DepInstall
                } else {
                    ActiveActionKind::CloudInventory
                });
                self.finish_action();
                if self.boot_wait_active {
                    self.reset_boot_stepper(ui, false);
                }
                self.sync_busy_state(ui);
                let state = ui.global::<AppState>();
                state.set_dep_installing_name(SharedString::default());
                state.set_dep_install_progress(0.0);
                state.set_dep_install_percent(0);
                state.set_dep_install_text(SharedString::default());
                if let Some(recovery_msg) = pairing_recovery {
                    state.set_pairing_recovery_text(recovery_msg.clone().into());
                    self.set_banner_status(ui, "error", recovery_msg.clone());
                    self.show_toast(ui, false, recovery_msg);
                } else {
                    self.set_banner_status(
                        ui,
                        if ok || cancelled { "ok" } else { "error" },
                        message.clone(),
                    );
                }
                if ok || cancelled {
                    self.clear_error_hint(ui);
                } else if let Some(err) = error.as_ref() {
                    let mut effective = err.clone();
                    if effective.message.trim().is_empty() {
                        effective.message = message.clone();
                    }
                    self.apply_structured_error_hint(ui, &effective);
                } else {
                    let fallback = backend::classify_structured_error(&message);
                    self.apply_structured_error_hint(ui, &fallback);
                }

                if was_dep_install
                    || (ok && (message.contains("resized") || message.contains("Resize")))
                    || (!ok && !cancelled && message.contains("Open Moonlight"))
                {
                    self.show_toast(ui, ok, message.clone());
                }
                if was_pair_action && ok && !cancelled {
                    state.set_pair_pin(SharedString::default());
                    state.set_pairing_recovery_text(SharedString::default());
                    self.show_toast(ui, true, "Moonlight paired with Sunshine!");
                    self.refresh_pairing_status(true);
                }
                let log_prefix = if cancelled {
                    "[WARN]"
                } else if ok {
                    "[OK]"
                } else {
                    "[ERROR]"
                };
                self.push_log_deferred(ui, format!("{log_prefix} {message}"));
                let refresh = PostActionRefresh::for_action(action_kind, ok, &message);
                let gen = self.provider_generation;
                if refresh.fetch_status {
                    self.request_status_poll();
                }
                if refresh.fetch_discover {
                    match self.provider {
                        Provider::Gcp => {
                            backend::fetch_gcp_discover(self.tx.clone(), gen);
                        }
                        Provider::Aws => {
                            backend::fetch_aws_discover(self.tx.clone(), gen);
                        }
                    }
                }
                if refresh.fetch_deps {
                    backend::fetch_deps(self.tx.clone());
                }
                if !ui.global::<AppState>().get_own_host().trim().is_empty() {
                    self.request_own_status(ui, false);
                }
                if refresh.fetch_config
                    || (ok
                        && (message.contains("Resize")
                            || message.contains("resized")
                            || message.contains("Restore")
                            || message.contains("Restored")))
                {
                    backend::fetch_config(self.tx.clone());
                }
                if (ok && is_create_vm_action_message(&message))
                    || (!ok
                        && !cancelled
                        && is_start_and_play_readiness_timeout(was_boot_wait, &message))
                {
                    self.start_bootstrap_polling(ui);
                } else if message.contains("Stop VM") || message.contains("Delete VM") {
                    self.stop_bootstrap_polling(ui);
                    if ok {
                        self.bootstrap.failed = false;
                        state.set_bootstrap_failed(false);
                    }
                }
            }
        }
    }

    fn start_session_timer(&mut self, ui: &AppWindow) {
        if self.session_timer.running() {
            return;
        }
        let ui_weak = ui.as_weak();
        let Some(ctrl_weak) = self.self_weak.clone() else {
            return;
        };
        self.session_timer
            .start(TimerMode::Repeated, SESSION_TIMER_INTERVAL, move || {
                if let (Some(window), Some(ctrl_rc)) = (ui_weak.upgrade(), ctrl_weak.upgrade()) {
                    ctrl_rc.borrow_mut().sync_session_timer(&window, false);
                }
            });
    }

    fn stop_session_timer(&mut self) {
        self.running_since = None;
        self.running_started_unix = None;
        self.last_rendered_session_sec = None;
        self.session_warning_level = SessionWarningLevel::None;
        self.session_warning_toast_level = SessionWarningLevel::None;
        self.session_warning_dismissed = false;
        self.session_budget_alert_shown = false;
        self.session_budget_stop_triggered = false;
        self.session_timer.stop();
    }

    fn dismiss_session_warning(&mut self, ui: &AppWindow) {
        self.session_warning_dismissed = true;
        ui.global::<AppState>().set_session_warning_dismissed(true);
    }

    fn clear_all_dirty_flags(&self, ui: &AppWindow) {
        let state = ui.global::<AppState>();
        state.set_gcp_dirty(false);
        state.set_aws_dirty(false);
        state.set_windows_dirty(false);
        state.set_own_dirty(false);
        state.set_streaming_dirty(false);
        state.set_safety_dirty(false);
        state.set_github_dirty(false);
    }

    fn activate_tab(&mut self, ui: &AppWindow, target_tab: i32) {
        if target_tab == LOGS_TAB_INDEX && self.all_logs_model_dirty {
            self.rebuild_all_logs_model(ui);
        }
        ui.global::<AppState>().set_active_tab(target_tab);
    }

    fn request_tab_switch(&mut self, ui: &AppWindow, target_tab: i32) {
        let state = ui.global::<AppState>();
        if state.get_active_tab() == target_tab {
            return;
        }
        if state.get_has_unsaved_changes() {
            self.pending_nav = Some(PendingNav::Tab(target_tab));
            state.set_unsaved_modal_message(
                "You have unsaved configuration changes. Save them before switching tabs, or discard your edits?".into(),
            );
            state.set_unsaved_modal_open(true);
            return;
        }
        self.activate_tab(ui, target_tab);
    }

    fn request_config_section(&mut self, ui: &AppWindow, target_section: i32) {
        let state = ui.global::<AppState>();
        if state.get_config_section() == target_section {
            return;
        }
        if state.get_has_unsaved_changes() {
            self.pending_nav = Some(PendingNav::ConfigSection(target_section));
            state.set_unsaved_modal_message(
                "You have unsaved configuration changes. Save them before switching Config sections, or discard your edits?".into(),
            );
            state.set_unsaved_modal_open(true);
            return;
        }
        state.set_config_section(target_section);
    }

    fn discard_unsaved_changes(&mut self, ui: &AppWindow) {
        self.clear_all_dirty_flags(ui);
        self.push_config_to_ui(ui);
        self.update_setup_incomplete(ui);
        self.sync_vm_specs(ui);
        self.sync_cost_estimator(ui);
        self.sync_safety_schedule_controls(ui);
        self.validate_all_inputs(ui);
        self.show_toast(ui, true, "Unsaved changes discarded.");
        self.push_ui_log(ui, "ui", "Discarded unsaved configuration edits.");
    }

    fn start_deps_check(&self, ui: &AppWindow) {
        let state = ui.global::<AppState>();
        state.set_deps_loading(true);
        state.set_deps_error("".into());
        if self.deps.is_empty() {
            state.set_deps_status_text("Checking...".into());
        }
        backend::fetch_deps(self.tx.clone());
    }

    #[allow(dead_code)]
    fn apply_selected_gcp_credentials(&mut self, ui: &AppWindow, path: &std::path::Path) {
        let path_str = path.display().to_string();
        let state = ui.global::<AppState>();
        state.set_gcp_credentials_file(path_str.into());
        match validation::validate_gcp_credentials_file(path) {
            Ok(creds) => {
                state.set_gcp_credentials_error("".into());
                if state.get_gcp_project().trim().is_empty() {
                    state.set_gcp_project(creds.project_id.into());
                }
                state.set_gcp_dirty(true);
                self.sync_has_form_errors(&state);
            }
            Err(err) => {
                state.set_gcp_credentials_error(err.clone().into());
                self.sync_has_form_errors(&state);
                self.update_setup_incomplete(ui);
                self.push_ui_log(
                    ui,
                    "warn",
                    format!("Rejected GCP credentials file {}: {err}", path.display()),
                );
            }
        }
    }

    fn execute_pending_nav(&mut self, ui: &AppWindow) {
        let Some(nav) = self.pending_nav.take() else {
            return;
        };
        match nav {
            PendingNav::Tab(tab) => {
                self.activate_tab(ui, tab);
            }
            PendingNav::ConfigSection(section) => {
                ui.global::<AppState>().set_config_section(section);
            }
            PendingNav::Provider(provider) => {
                self.apply_provider_switch(ui, provider);
            }
        }
    }

    pub fn handle_window_close_requested(&mut self, ui: &AppWindow) -> slint::CloseRequestResponse {
        if self.force_close_confirmed || !self.has_live_session() {
            return slint::CloseRequestResponse::HideWindow;
        }
        ui.global::<AppState>().set_close_session_modal_open(true);
        self.push_ui_log(
            ui,
            "warn",
            "Window close paused: active Moonlight session is still being monitored for Auto-Stop.",
        );
        slint::CloseRequestResponse::KeepWindowShown
    }

    fn is_session_booting(&self) -> bool {
        self.session_phase == SessionPhase::Booting
    }

    pub(crate) fn is_session_active(&self) -> bool {
        matches!(
            self.session_phase,
            SessionPhase::Streaming | SessionPhase::Stopping
        )
    }

    pub(crate) fn has_live_session(&self) -> bool {
        self.session_phase != SessionPhase::Idle
    }

    fn sync_session_state(&self, ui: &AppWindow) {
        let state = ui.global::<AppState>();
        state.set_session_active(self.is_session_active());
        state.set_session_phase(self.session_phase.as_str().into());
        state.set_session_target(self.session_target.clone().into());
        if !self.has_live_session() {
            state.set_close_session_modal_open(false);
        }
    }

    fn finish_session(&mut self) {
        self.session_id = None;
        self.session_process = None;
        self.session_phase = SessionPhase::Idle;
        self.session_target.clear();
        self.force_close_confirmed = false;
    }

    fn is_action_busy(&self) -> bool {
        self.action_in_flight || self.dep_installing || self.is_session_booting()
    }

    fn effective_busy(&self) -> bool {
        self.is_action_busy() || self.saving_config_count > 0
    }

    fn action_kind_for_args(args: &[String]) -> &'static str {
        let first = args.first().map(|s| s.as_str()).unwrap_or("");
        let second = args.get(1).map(|s| s.as_str()).unwrap_or("");
        match (first, second) {
            ("gcp" | "aws", "open") => "start-play",
            ("gcp" | "aws", "create") => "create-vm",
            ("gcp" | "aws", "start") => "start-vm",
            ("gcp" | "aws", "stop") => "stop-vm",
            ("gcp" | "aws", "destroy") => "delete-vm",
            ("gcp", "snapshot") => "create-snapshot",
            ("gcp", "image") => "bake-image",
            ("gcp" | "aws", "watchdog") => "arm-daily-stop",
            ("own", "open") => "play-own-pc",
            ("pair", _) => "pair-sunshine",
            _ => "action",
        }
    }

    fn sync_busy_state(&self, ui: &AppWindow) {
        let state = ui.global::<AppState>();
        let vm_busy =
            self.action_in_flight || self.pending_action.is_some() || self.is_session_booting();
        state.set_busy(vm_busy || self.dep_installing);
        state.set_vm_action_busy(vm_busy);
        state.set_cloud_sync_busy(self.cloud_syncing);
        state.set_active_action_kind(self.active_action_ui_kind.as_str().into());
        state.set_saving_config(self.saving_config_count > 0);
        state.set_dep_installing(self.dep_installing);
    }

    fn allocate_action_id(&mut self) -> u64 {
        self.next_action_id = self.next_action_id.wrapping_add(1);
        if self.next_action_id == 0 {
            self.next_action_id = 1;
        }
        self.next_action_id
    }

    pub(crate) fn is_active_action(&self, action_id: u64) -> bool {
        self.active_action_id == Some(action_id)
    }

    pub(crate) fn is_current_provider_event(&self, provider: Provider, generation: u64) -> bool {
        provider == self.provider && generation == self.provider_generation
    }

    pub(crate) fn is_current_status_event(
        &self,
        provider: Provider,
        generation: u64,
        target_generation: u64,
    ) -> bool {
        self.is_current_provider_event(provider, generation)
            && target_generation == self.target_generation
    }

    fn select_active_vm(&mut self, ui: &AppWindow, new_selection: Option<String>) {
        if self.selected_vm_name != new_selection {
            self.selected_vm_name = new_selection;
            self.target_generation = self.target_generation.wrapping_add(1);
            self.status_target_generation = None;
            self.reset_bootstrap_state(ui);
            ui.global::<AppState>().set_sunshine_ready(false);
            self.update_running_since_for_active_target(ui);
            self.sync_multi_vm_and_inventory(ui);
            self.sync_hero_metrics(ui);
            self.sync_cost_estimator(ui);
            self.request_status_poll();
        } else {
            self.update_running_since_for_active_target(ui);
            self.sync_multi_vm_and_inventory(ui);
            self.sync_hero_metrics(ui);
            self.sync_cost_estimator(ui);
        }
    }

    fn begin_action(&mut self) -> u64 {
        let action_id = self.allocate_action_id();
        self.active_action_id = Some(action_id);
        self.action_in_flight = true;
        action_id
    }

    fn finish_action(&mut self) {
        self.active_action_id = None;
        self.active_action_kind = None;
        self.action_in_flight = false;
        self.active_action_ui_kind.clear();
        self.dep_installing = false;
        self.active_process = None;
    }

    fn begin_save_settings(&mut self) {
        self.saving_config_count = self.saving_config_count.saturating_add(1);
    }

    fn finish_save_settings(&mut self) {
        self.saving_config_count = self.saving_config_count.saturating_sub(1);
    }

    fn switch_provider_state(&mut self, provider: Provider) -> bool {
        if self.provider == provider {
            return false;
        }
        self.provider = provider;
        self.provider_generation = self.provider_generation.wrapping_add(1);
        self.target_generation = self.target_generation.wrapping_add(1);
        self.status_target_generation = None;
        self.selected_vm_name = None;
        self.status = BoxStatus::default();
        self.consecutive_status_errors = 0;
        self.stop_session_timer();
        self.quota_report = None;
        self.cloud_synced = false;
        self.cloud_syncing = self.backend_ok;
        self.status_synced = false;
        self.discovery_synced = false;
        self.pairing_in_flight = false;
        self.pending_pairing_recovery = None;
        true
    }

    fn maybe_finish_cloud_sync(&mut self, ui: &AppWindow) {
        if self.status_synced && self.discovery_synced {
            self.cloud_synced = true;
            self.cloud_syncing = false;
            let state = ui.global::<AppState>();
            state.set_cloud_synced(true);
            state.set_cloud_syncing(false);
            self.sync_busy_state(ui);
            self.sync_cost_estimator(ui);
        }
    }
    fn select_provider(&mut self, ui: &AppWindow, provider: Provider) {
        if self.provider == provider {
            return;
        }
        let state = ui.global::<AppState>();
        if state.get_has_unsaved_changes() {
            self.pending_nav = Some(PendingNav::Provider(provider));
            state.set_unsaved_modal_message(
                format!(
                    "You have unsaved configuration changes. Save them before switching to {} Spot GPU, or discard your edits?",
                    provider.short_label()
                )
                .into(),
            );
            state.set_unsaved_modal_open(true);
            return;
        }
        self.apply_provider_switch(ui, provider);
    }

    fn apply_provider_switch(&mut self, ui: &AppWindow, provider: Provider) {
        if !self.switch_provider_state(provider) {
            return;
        }
        self.config
            .insert("CLOUD_PROVIDER".into(), provider.as_str().into());
        self.push_ui_log(
            ui,
            "ui",
            format!(
                "Switched active cloud provider to {}",
                provider.short_label()
            ),
        );
        let state = ui.global::<AppState>();
        state.set_cloud_synced(false);
        state.set_cloud_syncing(self.backend_ok);
        self.sync_busy_state(ui);
        self.set_cloud_sync_state(ui, "syncing", "");
        state.set_provider_index(provider.to_index());
        state.set_use_spot(self.is_spot_enabled());
        state.set_provider_short(provider.short_label().into());
        state.set_has_quota_report(false);
        state.set_checking_quota(false);
        self.reset_bootstrap_state(ui);
        state.set_watchdog_syncing(false);
        state.set_watchdog_sync_state(SharedString::default());
        state.set_watchdog_sync_message(SharedString::default());
        state.set_cred_test_status(SharedString::default());
        state.set_cred_test_message(SharedString::default());
        state.set_preflight_running(false);
        state.set_preflight_error(SharedString::default());
        self.preflight_in_flight = false;
        self.pending_start_and_play = None;
        state.set_pairing_status("unknown".into());
        state.set_pairing_client_count(0);
        state.set_pairing_recovery_text(SharedString::default());
        self.clear_error_hint(ui);
        self.update_setup_incomplete(ui);
        self.sync_region_model(ui);
        self.sync_gpu_presets(ui);
        self.sync_hero_metrics(ui);
        self.sync_vm_specs(ui);
        self.sync_cost_estimator(ui);
        self.sync_storage_models(ui);
        self.sync_gcp_spend(ui);
        self.sync_aws_spend(ui);
        self.sync_budget_progress(ui);
        self.sync_multi_vm_and_inventory(ui);
        self.sync_safety_schedule_controls(ui);
        self.validate_all_inputs(ui);
        self.save_entries(
            ui,
            "provider",
            "Cloud Provider",
            vec![("CLOUD_PROVIDER".into(), provider.as_str().into())],
            true,
        );
        self.schedule_status_poll_timer();
    }

    fn refresh_all(&mut self, ui: &AppWindow) {
        self.update_setup_incomplete(ui);
        if !self.backend_ok {
            return;
        }
        self.provider_generation = self.provider_generation.wrapping_add(1);
        self.target_generation = self.target_generation.wrapping_add(1);
        self.status_target_generation = None;
        self.consecutive_status_errors = 0;
        self.status_synced = false;
        self.discovery_synced = false;
        self.cloud_syncing = true;
        let gen = self.provider_generation;
        self.push_ui_log(
            ui,
            "ui",
            format!(
                "Syncing {} cloud status, resources & live pricing...",
                self.provider.short_label()
            ),
        );
        let state = ui.global::<AppState>();
        state.set_cloud_syncing(true);
        self.sync_busy_state(ui);
        self.set_cloud_sync_state(ui, "syncing", "");
        self.set_banner_status(
            ui,
            "ok",
            format!(
                "Syncing {} cloud status & live Spot pricing...",
                self.provider.short_label()
            ),
        );
        self.sync_hero_metrics(ui);
        self.request_status_poll();
        self.request_own_status(ui, false);
        match self.provider {
            Provider::Gcp => {
                backend::fetch_gcp_discover(self.tx.clone(), gen);
            }
            Provider::Aws => {
                backend::fetch_aws_discover(self.tx.clone(), gen);
            }
        }
    }

    fn open_confirm_modal(&mut self, ui: &AppWindow, action: PendingConfirmAction) {
        let state = ui.global::<AppState>();
        let provider_short = self.provider.short_label();
        let loc_label = if self.provider == Provider::Gcp {
            "Zone:"
        } else {
            "Region:"
        };
        let target = self.active_vm_target();
        let target_name = if !target.name.is_empty() {
            target.name.clone()
        } else {
            state.get_active_target_name().to_string()
        };
        let target_location = if !target.location.is_empty() {
            target.location.clone()
        } else {
            let loc = state.get_active_target_location().to_string();
            if !loc.is_empty() {
                loc
            } else {
                state.get_vm_location().to_string()
            }
        };
        let target_source = state.get_active_target_source().to_string();
        let target_is_selected = state.get_active_target_is_selected();
        let target_instance_id = if !target.instance_id.is_empty() {
            target.instance_id.clone()
        } else {
            state.get_active_target_instance_id().to_string()
        };
        let shape = state.get_vm_shape().to_string();
        let spot_rate = state.get_vm_spot_rate().to_string();
        let rate_summary =
            if !shape.is_empty() && shape != "—" && !spot_rate.is_empty() && spot_rate != "—" {
                format!("{shape} · {spot_rate}")
            } else if !spot_rate.is_empty() && spot_rate != "—" {
                spot_rate.clone()
            } else if !shape.is_empty() && shape != "—" {
                shape.clone()
            } else {
                "Hourly cloud GPU compute rate".to_string()
            };

        // Reset optional fields
        state.set_confirm_action_target_source("".into());
        state.set_confirm_action_target_is_selected(false);
        state.set_confirm_action_target_location_label(loc_label.into());
        state.set_confirm_action_target_location(target_location.clone().into());
        state.set_confirm_action_target_rate_label("Estimated Rate:".into());
        state.set_confirm_action_target_rate("".into());
        state.set_confirm_action_target_instance_id("".into());
        state.set_confirm_action_impact_checked("".into());
        state.set_confirm_action_confirm_label_checked("".into());
        state.set_confirm_action_show_checkbox(false);
        state.set_confirm_action_checkbox_label("".into());
        state.set_confirm_action_checkbox_checked(false);

        match &action {
            PendingConfirmAction::StartAndPlay => {
                let is_missing = self.active_vm_is_missing();
                state.set_confirm_action_title(
                    if is_missing {
                        "Confirm Create & Play Cloud VM"
                    } else {
                        "Confirm Start Cloud VM"
                    }
                    .into(),
                );
                state.set_confirm_action_target_header("TARGET CLOUD VM".into());
                state.set_confirm_action_target_name(target_name.into());
                state.set_confirm_action_target_source(target_source.into());
                state.set_confirm_action_target_is_selected(target_is_selected);
                let auto_stop_note = if state.get_auto_stop_on_exit() {
                    format!("{rate_summary} (Layer 1 auto-stop enabled)")
                } else {
                    rate_summary
                };
                state.set_confirm_action_target_rate(auto_stop_note.into());
                state.set_confirm_action_impact(
                    "Starting this cloud VM begins hourly GPU compute billing until stopped. CloudRig will wait for Sunshine and launch Moonlight automatically."
                        .into(),
                );
                state.set_confirm_action_confirm_label("Yes, Start & Play".into());
                state.set_confirm_action_variant("success".into());
            }
            PendingConfirmAction::CreateOrStartBox => {
                let is_missing = self.active_vm_is_missing();
                state.set_confirm_action_title(
                    if is_missing {
                        "Confirm Create Cloud VM"
                    } else {
                        "Confirm Start Cloud VM"
                    }
                    .into(),
                );
                state.set_confirm_action_target_header("TARGET CLOUD VM".into());
                state.set_confirm_action_target_name(target_name.into());
                state.set_confirm_action_target_source(target_source.into());
                state.set_confirm_action_target_is_selected(target_is_selected);
                state.set_confirm_action_target_rate(rate_summary.into());
                state.set_confirm_action_impact(
                    "This begins hourly cloud GPU compute billing until the VM is stopped.".into(),
                );
                state.set_confirm_action_confirm_label(
                    if is_missing {
                        "Yes, Create VM"
                    } else {
                        "Yes, Start VM"
                    }
                    .into(),
                );
                state.set_confirm_action_variant("success".into());
            }
            PendingConfirmAction::SaveAndCreateBox => {
                let configured_name = match self.provider {
                    Provider::Gcp => state.get_gcp_instance_name().to_string(),
                    Provider::Aws => state.get_aws_instance_name().to_string(),
                };
                let display_name = if !configured_name.trim().is_empty() {
                    configured_name
                } else {
                    target_name
                };
                state.set_confirm_action_title("Confirm Create Cloud VM".into());
                state.set_confirm_action_target_header("TARGET CLOUD VM".into());
                state.set_confirm_action_target_name(display_name.into());
                state.set_confirm_action_target_rate(rate_summary.into());
                state.set_confirm_action_impact(
                    "CloudRig will save your machine configuration to .env and create/start this cloud VM, starting hourly GPU compute billing until stopped."
                        .into(),
                );
                state.set_confirm_action_confirm_label("Yes, Save & Create VM".into());
                state.set_confirm_action_variant("success".into());
            }
            PendingConfirmAction::StopBox => {
                state.set_confirm_action_title("Confirm Stop Cloud VM".into());
                state.set_confirm_action_target_header("TARGET CLOUD VM".into());
                state.set_confirm_action_target_name(target_name.into());
                state.set_confirm_action_target_source(target_source.into());
                state.set_confirm_action_target_is_selected(target_is_selected);
                state.set_confirm_action_target_rate_label("Billing Impact:".into());
                state.set_confirm_action_target_rate(
                    "Halts hourly GPU compute billing (disks remain stored)".into(),
                );
                if self.provider == Provider::Aws || !target_instance_id.is_empty() {
                    state.set_confirm_action_target_instance_id(target_instance_id.into());
                }
                state.set_confirm_action_impact(
                    "Stopping this VM ends your active Moonlight stream and halts hourly GPU compute billing. Unsaved in-VM work may be lost."
                        .into(),
                );
                state.set_confirm_action_confirm_label("Yes, Stop VM".into());
                state.set_confirm_action_variant("danger".into());
            }
            PendingConfirmAction::StopSpecificVm {
                name,
                location,
                instance_id,
            } => {
                state.set_confirm_action_title("Confirm Stop Cloud VM".into());
                state.set_confirm_action_target_header("TARGET CLOUD VM".into());
                state.set_confirm_action_target_name(name.clone().into());
                state.set_confirm_action_target_location(location.clone().into());
                state.set_confirm_action_target_rate_label("Billing Impact:".into());
                state.set_confirm_action_target_rate(
                    "Halts hourly GPU compute billing (disks remain stored)".into(),
                );
                if !instance_id.is_empty() {
                    state.set_confirm_action_target_instance_id(instance_id.clone().into());
                }
                state.set_confirm_action_impact(
                    "Stopping this VM disconnects any active session on it and halts hourly GPU compute billing."
                        .into(),
                );
                state.set_confirm_action_confirm_label("Yes, Stop VM".into());
                state.set_confirm_action_variant("danger".into());
            }
            PendingConfirmAction::BakeGcpImage => {
                state.set_confirm_action_title("Confirm Save Custom Image".into());
                state.set_confirm_action_target_header("TARGET GCP VM".into());
                state.set_confirm_action_target_name(target_name.into());
                state.set_confirm_action_target_source(target_source.into());
                state.set_confirm_action_target_is_selected(target_is_selected);
                state.set_confirm_action_target_rate_label("Storage Cost:".into());
                state.set_confirm_action_target_rate(
                    "Billable GCP custom image storage (~$0.05/GB/mo)".into(),
                );
                state.set_confirm_action_impact(
                    "Saving a custom GCP image stops the VM (if running) to capture its boot disk and incurs monthly GCP image storage charges."
                        .into(),
                );
                state.set_confirm_action_confirm_label("Yes, Save Custom Image".into());
                state.set_confirm_action_variant("primary".into());
            }
            PendingConfirmAction::DestroyBox => {
                state.set_confirm_action_title("Confirm Delete Cloud VM".into());
                state.set_confirm_action_target_header("TARGET VM TO DELETE".into());
                state.set_confirm_action_target_name(target_name.into());
                state.set_confirm_action_target_source(target_source.into());
                state.set_confirm_action_target_is_selected(target_is_selected);
                if self.provider == Provider::Aws || !target_instance_id.is_empty() {
                    state.set_confirm_action_target_instance_id(target_instance_id.into());
                }
                state.set_confirm_action_impact(
                    format!(
                        "This permanently deletes your {provider_short} cloud VM (boot disk auto-deletes). Persistent games disks, snapshots, and schedules are preserved unless you check the option below (global snapshots are always kept)."
                    )
                    .into(),
                );
                state.set_confirm_action_impact_checked(
                    if self.provider == Provider::Gcp {
                        format!(
                            "This permanently deletes your {provider_short} cloud VM AND related CloudRig resources (persistent games disk and daily stop schedule). Global snapshots are kept. This cannot be undone."
                        )
                    } else {
                        format!(
                            "This permanently deletes your {provider_short} cloud VM AND detached CloudRig EBS volumes and related resources. This cannot be undone."
                        )
                    }
                    .into(),
                );
                state.set_confirm_action_show_checkbox(true);
                state.set_confirm_action_checkbox_label(
                    if self.provider == Provider::Gcp {
                        "Include disks and related resources (games disk, daily schedule; keeps snapshots)"
                    } else {
                        "Include detached CloudRig EBS volumes and related resources"
                    }
                    .into(),
                );
                state.set_confirm_action_confirm_label("Yes, Delete VM".into());
                state.set_confirm_action_confirm_label_checked("Yes, Delete VM & Resources".into());
                state.set_confirm_action_variant("danger".into());
            }
            PendingConfirmAction::CreateGcpSnapshot => {
                let disk_name = if !target_name.is_empty() {
                    format!("{target_name}-games")
                } else {
                    "cloudrig-games".to_string()
                };
                state.set_confirm_action_title("Confirm Create GCP Snapshot".into());
                state.set_confirm_action_target_header("TARGET GCP DISK".into());
                state.set_confirm_action_target_name(disk_name.into());
                state.set_confirm_action_target_rate_label("Storage Cost:".into());
                state.set_confirm_action_target_rate(
                    "Billable GCP snapshot storage (~$0.026/GB/mo)".into(),
                );
                state.set_confirm_action_impact(
                    "Creating an on-demand GCP disk snapshot incurs monthly snapshot storage charges in GCP until deleted."
                        .into(),
                );
                state.set_confirm_action_confirm_label("Yes, Create Snapshot".into());
                state.set_confirm_action_variant("primary".into());
            }
        }

        self.pending_confirm_action = Some(action);
        state.set_confirm_action_open(true);
    }

    fn cancel_confirm_action(&mut self, ui: &AppWindow) {
        self.pending_confirm_action = None;
        let state = ui.global::<AppState>();
        state.set_confirm_action_open(false);
        state.set_confirm_action_checkbox_checked(false);
    }

    fn execute_confirmed_action(&mut self, ui: &AppWindow) {
        let state = ui.global::<AppState>();
        let include_resources = state.get_confirm_action_checkbox_checked();
        state.set_confirm_action_open(false);
        state.set_confirm_action_checkbox_checked(false);

        let Some(action) = self.pending_confirm_action.take() else {
            return;
        };

        match action {
            PendingConfirmAction::StartAndPlay => {
                self.begin_start_and_play(ui);
            }
            PendingConfirmAction::CreateOrStartBox => {
                self.create_or_start_box(ui);
            }
            PendingConfirmAction::SaveAndCreateBox => {
                self.save_and_create_box(ui);
            }
            PendingConfirmAction::StopBox => {
                self.stop_box(ui);
            }
            PendingConfirmAction::StopSpecificVm {
                name,
                location,
                instance_id,
            } => {
                if name.as_str() == self.active_vm_target().name {
                    self.stop_bootstrap_polling(ui);
                }
                let args = match self.provider {
                    Provider::Gcp => {
                        let mut a =
                            vec!["gcp".into(), "stop".into(), "--name".into(), name.clone()];
                        if !location.is_empty() {
                            a.push("--zone".into());
                            a.push(location);
                        }
                        a
                    }
                    Provider::Aws => {
                        let mut a = vec!["aws".into(), "stop".into()];
                        if !instance_id.is_empty() {
                            a.push("--instance-id".into());
                            a.push(instance_id);
                        }
                        a
                    }
                };
                self.start_action(ui, args, &format!("Stop VM {name}"));
            }
            PendingConfirmAction::BakeGcpImage => {
                let target = self.active_vm_target();
                let mut args = vec!["gcp".into(), "image".into(), "create".into()];
                self.append_target_flags(&mut args, &target);
                let label = format!("Save Custom GCP Image ({})", target.name);
                self.start_action(ui, args, &label);
            }
            PendingConfirmAction::DestroyBox => {
                self.dispatch_destroy_box(ui, include_resources);
            }
            PendingConfirmAction::CreateGcpSnapshot => {
                let target = self.active_vm_target();
                let args = self.build_gcp_snapshot_create_args(None, None);
                let label = if target.name.is_empty() {
                    "Create GCP Snapshot".to_string()
                } else {
                    format!("Create GCP Snapshot ({})", target.name)
                };
                self.start_action(ui, args, &label);
            }
        }
    }

    fn dispatch_destroy_box(&mut self, ui: &AppWindow, include_resources: bool) {
        self.stop_bootstrap_polling(ui);
        if self.has_live_session() {
            self.push_ui_log(
                ui,
                "warn",
                "Ignored Delete VM: an active Moonlight session is still running.",
            );
            return;
        }
        let p = self.provider.as_str().to_string();
        let target = self.active_vm_target();
        let mut args = vec![p, "destroy".into()];
        let label = if include_resources {
            args.push("--include-disks".into());
            format!("Delete VM & Related Resources ({})", target.name)
        } else {
            format!("Delete VM ({})", target.name)
        };
        self.append_target_flags(&mut args, &target);
        self.start_action(ui, args, &label);
    }

    fn create_or_start_box(&mut self, ui: &AppWindow) {
        if self.active_vm_is_missing() {
            self.create_box(ui);
        } else {
            self.start_box(ui);
        }
    }

    fn create_box(&mut self, ui: &AppWindow) {
        if self.has_live_session() {
            self.push_ui_log(
                ui,
                "warn",
                "Ignored VM create/start: an active Moonlight session is still running.",
            );
            return;
        }
        let p = self.provider.as_str().to_string();
        self.start_action(ui, vec![p, "create".into()], "Create Cloud VM");
    }

    fn start_box(&mut self, ui: &AppWindow) {
        if self.has_live_session() {
            self.push_ui_log(
                ui,
                "warn",
                "Ignored VM start: an active Moonlight session is still running.",
            );
            return;
        }
        let p = self.provider.as_str().to_string();
        let target = self.active_vm_target();
        let mut args = vec![p, "start".into()];
        self.append_target_flags(&mut args, &target);
        let label = format!("Start VM ({})", target.name);
        self.request_budget_checked_launch(ui, args, &label, false);
    }

    fn monthly_budget_usd(&self) -> f64 {
        self.config
            .get("MONTHLY_BUDGET_USD")
            .and_then(|s| s.trim().parse::<f64>().ok())
            .filter(|v| v.is_finite() && *v > 0.0)
            .unwrap_or(0.0)
    }

    fn session_budget_usd(&self) -> f64 {
        self.config
            .get("SESSION_BUDGET_USD")
            .and_then(|s| s.trim().parse::<f64>().ok())
            .filter(|v| v.is_finite() && *v > 0.0)
            .unwrap_or(0.0)
    }

    fn budget_alert_pct(&self) -> f64 {
        self.config
            .get("BUDGET_ALERT_PCT")
            .and_then(|s| s.trim().parse::<f64>().ok())
            .filter(|v| v.is_finite() && *v > 0.0 && *v <= 100.0)
            .unwrap_or(80.0)
    }

    fn current_provider_mtd_spend_usd(&self) -> Option<f64> {
        match self.provider {
            Provider::Gcp => self.gcp_spend.as_ref().map(|r| r.total_usd),
            Provider::Aws => self
                .aws_spend
                .as_ref()
                .filter(|r| r.available)
                .map(|r| r.total_usd),
        }
    }

    fn request_budget_checked_launch(
        &mut self,
        ui: &AppWindow,
        args: Vec<String>,
        label: &str,
        boot_wait: bool,
    ) {
        let monthly_cap = self.monthly_budget_usd();
        if monthly_cap > 0.0 && !self.active_vm_is_running() {
            if let Some(mtd_usd) = self.current_provider_mtd_spend_usd() {
                if mtd_usd >= monthly_cap {
                    let msg = format!(
                        "Your {} month-to-date spend ({}) has reached or exceeded your monthly budget cap ({}). Launch anyway?",
                        self.provider.short_label(),
                        self.format_money(mtd_usd),
                        self.format_money(monthly_cap),
                    );
                    self.pending_budget_override = Some((args, label.to_string(), boot_wait));
                    let state = ui.global::<AppState>();
                    state.set_budget_override_message(msg.clone().into());
                    state.set_budget_override_modal_open(true);
                    self.push_ui_log(ui, "warn", msg);
                    return;
                }
                let alert_pct = self.budget_alert_pct();
                if alert_pct > 0.0 {
                    let pct = (mtd_usd / monthly_cap) * 100.0;
                    if pct >= alert_pct {
                        let warn = format!(
                            "Monthly budget alert ({}): {} / {} ({:.0}% of cap).",
                            self.provider.short_label(),
                            self.format_money(mtd_usd),
                            self.format_money(monthly_cap),
                            pct
                        );
                        self.show_toast(ui, false, warn.clone());
                        self.push_ui_log(ui, "warn", warn);
                    }
                }
            }
        }
        if boot_wait {
            self.start_boot_wait_action(ui, args, label);
        } else {
            self.start_action(ui, args, label);
        }
    }

    fn confirm_budget_override(&mut self, ui: &AppWindow) {
        let state = ui.global::<AppState>();
        state.set_budget_override_modal_open(false);
        if let Some((mut args, label, boot_wait)) = self.pending_budget_override.take() {
            args.push("--override-budget".into());
            self.push_ui_log(
                ui,
                "warn",
                format!("Monthly budget cap override confirmed for {label}."),
            );
            if boot_wait {
                self.start_boot_wait_action(ui, args, &label);
            } else {
                self.start_action(ui, args, &label);
            }
        }
    }

    fn cancel_budget_override(&mut self, ui: &AppWindow) {
        self.pending_budget_override = None;
        ui.global::<AppState>()
            .set_budget_override_modal_open(false);
        self.push_ui_log(ui, "ui", "Launch cancelled due to monthly budget cap.");
    }

    fn save_and_create_box(&mut self, ui: &AppWindow) {
        if !self.backend_ok {
            self.push_ui_log(
                ui,
                "warn",
                "Ignored Create Cloud VM: backend binary is not available.",
            );
            return;
        }
        if self.has_live_session() {
            self.push_ui_log(
                ui,
                "warn",
                "Ignored Create Cloud VM: an active Moonlight session is still running.",
            );
            return;
        }
        if self.is_action_busy() || self.pending_action.is_some() {
            self.push_ui_log(
                ui,
                "warn",
                "Ignored Create Cloud VM: another cloud action or dependency install is already running.",
            );
            return;
        }
        ui.global::<AppState>().set_active_tab(0);
        self.save_all_settings_with_action(ui, PostSaveAction::CreateBox);
    }

    fn save_and_start_box(&mut self, ui: &AppWindow) {
        if !self.backend_ok {
            self.push_ui_log(
                ui,
                "warn",
                "Ignored Start Existing VM: backend binary is not available.",
            );
            return;
        }
        if self.is_action_busy() || self.pending_action.is_some() {
            self.push_ui_log(
                ui,
                "warn",
                "Ignored Start Existing VM: another cloud action or dependency install is already running.",
            );
            return;
        }
        ui.global::<AppState>().set_active_tab(0);
        self.save_all_settings_with_action(ui, PostSaveAction::StartBox);
    }

    fn force_status_poll(&mut self) {
        let slot = self.provider.to_index() as usize;
        self.status_in_flight_gen[slot] = None;
        self.request_status_poll();
    }

    fn refresh_status_now(&mut self, ui: &AppWindow) {
        if !self.backend_ok {
            return;
        }
        self.push_ui_log(
            ui,
            "ui",
            format!(
                "Refreshing live {} VM status...",
                self.provider.short_label()
            ),
        );
        self.force_status_poll();
    }

    fn request_status_poll(&mut self) {
        if !self.backend_ok || self.boot_wait_active {
            return;
        }
        let slot = self.provider.to_index() as usize;
        let gen = self.provider_generation;
        let target_gen = self.target_generation;
        if self.status_in_flight_gen[slot] == Some((gen, target_gen)) {
            return;
        }
        let target = self.active_vm_target();
        let mut target_args = Vec::new();
        self.append_target_flags(&mut target_args, &target);
        self.status_in_flight_gen[slot] = Some((gen, target_gen));
        backend::fetch_status(self.tx.clone(), self.provider, gen, target_gen, target_args);
    }

    fn request_own_status(&mut self, ui: &AppWindow, manual: bool) {
        let state = ui.global::<AppState>();
        let host = self
            .config
            .get("OWN_HOST")
            .map(|s| s.trim().to_string())
            .unwrap_or_default();
        if host.is_empty() {
            self.own_status = OwnStatus::default();
            self.own_status_checking = false;
            self.own_check_manual = false;
            state.set_own_checking(false);
            state.set_own_reachable(false);
            state.set_own_status(SharedString::default());
            state.set_own_resolved_ip(SharedString::default());
            state.set_own_transport(SharedString::default());
            return;
        }
        if !self.backend_ok {
            return;
        }
        if manual {
            self.own_check_manual = true;
        }
        if self.own_status_checking {
            return;
        }
        self.own_status_checking = true;
        state.set_own_checking(true);
        if !self.own_waking {
            state.set_own_status("CHECKING".into());
        }
        if manual {
            state.set_banner_ok(true);
            state.set_banner_text(format!("Checking Own PC Sunshine readiness ({host})...").into());
        }
        backend::fetch_own_status(self.tx.clone());
    }

    /// Schedules the dedicated adaptive status polling `slint::Timer` (5s in
    /// transitional states / unready running VMs, 30s in steady running state),
    /// and stops it during boot waits, incomplete setup, idle states, or after
    /// repeated status failures.
    fn schedule_status_poll_timer(&self) {
        if !self.backend_ok || self.consecutive_status_errors >= MAX_CONSECUTIVE_STATUS_ERRORS {
            self.status_poll_timer.stop();
            return;
        }
        let Some(interval) = status_poll_interval(
            self.boot_wait_active,
            self.is_setup_incomplete(),
            &self.status,
        ) else {
            self.status_poll_timer.stop();
            return;
        };
        let Some(ctrl_weak) = self.self_weak.clone() else {
            return;
        };
        self.status_poll_timer
            .start(TimerMode::SingleShot, interval, move || {
                if let Some(ctrl_rc) = ctrl_weak.upgrade() {
                    let mut ctrl = ctrl_rc.borrow_mut();
                    ctrl.request_status_poll();
                    ctrl.schedule_status_poll_timer();
                }
            });
    }

    fn request_bootstrap_check(&mut self, ui: &AppWindow, silent: bool) -> bool {
        if !self.backend_ok {
            return false;
        }
        let state = ui.global::<AppState>();
        if self.checking_bootstrap || state.get_checking_bootstrap() {
            return false;
        }
        let target = self.active_vm_target();
        let mut target_args = Vec::new();
        self.append_target_flags(&mut target_args, &target);
        self.checking_bootstrap = true;
        state.set_checking_bootstrap(true);
        if !silent {
            state.set_banner_ok(true);
            state.set_banner_text(
                format!("Checking live VM bootstrap logs for {}...", target.name).into(),
            );
            self.push_ui_log(
                ui,
                "ui",
                format!("Checking live VM bootstrap status for {}...", target.name),
            );
        }
        backend::fetch_bootstrap(self.tx.clone(), self.provider, target_args);
        true
    }

    fn start_bootstrap_polling(&mut self, ui: &AppWindow) {
        if !self.backend_ok {
            return;
        }
        self.bootstrap.ready = false;
        self.bootstrap.failed = false;
        self.bootstrap_polling = true;
        self.bootstrap_poll_started_at = Some(Instant::now());
        let state = ui.global::<AppState>();
        state.set_bootstrap_ready(false);
        state.set_bootstrap_failed(false);
        state.set_bootstrap_polling(true);
        self.push_ui_log(
            ui,
            "ui",
            "Started automatic VM bootstrap polling (every 15s, up to 10 min).",
        );
        self.request_bootstrap_check(ui, true);
        if let (Some(ctrl_weak), Some(ui_weak)) = (self.self_weak.clone(), self.ui_weak.clone()) {
            self.bootstrap_poll_timer.start(
                TimerMode::Repeated,
                BOOTSTRAP_POLL_INTERVAL,
                move || {
                    if let (Some(ctrl_rc), Some(window)) = (ctrl_weak.upgrade(), ui_weak.upgrade())
                    {
                        ctrl_rc
                            .borrow_mut()
                            .poll_bootstrap_tick(&window, Instant::now());
                    }
                },
            );
        }
    }

    fn stop_bootstrap_polling(&mut self, ui: &AppWindow) {
        self.bootstrap_poll_timer.stop();
        self.bootstrap_polling = false;
        self.bootstrap_poll_started_at = None;
        ui.global::<AppState>().set_bootstrap_polling(false);
    }

    fn reset_bootstrap_state(&mut self, ui: &AppWindow) {
        self.stop_bootstrap_polling(ui);
        self.checking_bootstrap = false;
        self.bootstrap = BootstrapStatus::default();
        let state = ui.global::<AppState>();
        state.set_checking_bootstrap(false);
        state.set_bootstrap_ready(false);
        state.set_bootstrap_failed(false);
        state.set_bootstrap_lines(ModelRc::new(VecModel::default()));
    }

    fn poll_bootstrap_tick(&mut self, ui: &AppWindow, now: Instant) -> bool {
        if !self.bootstrap_polling || !self.backend_ok {
            self.stop_bootstrap_polling(ui);
            return false;
        }
        if let Some(started_at) = self.bootstrap_poll_started_at {
            if now.saturating_duration_since(started_at) >= BOOTSTRAP_POLL_MAX_DURATION {
                self.stop_bootstrap_polling(ui);
                self.push_ui_log(
                    ui,
                    "warn",
                    "Automatic VM bootstrap polling stopped after 10 minutes. Click Check Bootstrap to refresh manually.",
                );
                return false;
            }
        }
        self.request_bootstrap_check(ui, true)
    }

    fn sync_boot_elapsed_timer(&self, active: bool) {
        if !active {
            self.boot_elapsed_timer.stop();
            return;
        }
        let (Some(ctrl_weak), Some(ui_weak)) = (self.self_weak.clone(), self.ui_weak.clone())
        else {
            return;
        };
        self.boot_elapsed_timer
            .start(TimerMode::Repeated, Duration::from_secs(1), move || {
                if let (Some(ctrl_rc), Some(ui)) = (ctrl_weak.upgrade(), ui_weak.upgrade()) {
                    let ctrl = ctrl_rc.borrow();
                    if ctrl.boot_wait_active {
                        ctrl.sync_boot_elapsed(&ui);
                    }
                }
            });
    }

    fn reset_boot_stepper(&mut self, ui: &AppWindow, active: bool) {
        self.boot_wait_active = active;
        self.boot_wait_started_at = if active { Some(Instant::now()) } else { None };
        let state = ui.global::<AppState>();
        state.set_boot_wait_active(active);
        state.set_boot_elapsed_text("00:00".into());
        state.set_boot_step_1_state(if active { "running" } else { "pending" }.into());
        state.set_boot_step_1_detail(if active { "Starting..." } else { "Waiting..." }.into());
        state.set_boot_step_2_state("pending".into());
        state.set_boot_step_2_title("IP Assigned".into());
        state.set_boot_step_2_detail("Waiting...".into());
        state.set_boot_step_3_state("pending".into());
        state.set_boot_step_3_detail("Waiting...".into());
        state.set_boot_step_4_state("pending".into());
        state.set_boot_step_4_title("Waiting for Sunshine (47989)...".into());
        state.set_boot_step_4_detail("Pending".into());
        self.sync_boot_elapsed_timer(active);
        self.schedule_status_poll_timer();
    }

    fn sync_boot_elapsed(&self, ui: &AppWindow) {
        if let Some(started) = self.boot_wait_started_at {
            let formatted = format_elapsed_mm_ss(started.elapsed());
            ui.global::<AppState>()
                .set_boot_elapsed_text(formatted.into());
        }
    }

    fn refresh_pairing_status(&mut self, force: bool) {
        if !self.backend_ok {
            return;
        }
        if self.pairing_in_flight && !force {
            return;
        }
        self.pairing_in_flight = true;
        backend::fetch_pairing_status(self.tx.clone(), self.provider_generation);
    }

    fn maybe_refresh_pairing_status(&mut self, ui: &AppWindow) {
        let vm_running =
            self.status.exists && self.status.state.trim().eq_ignore_ascii_case("RUNNING");
        if vm_running && (self.status.sunshine_ready || !self.status.tailscale_ip.is_empty()) {
            self.refresh_pairing_status(false);
        } else {
            self.pairing_in_flight = false;
            let state = ui.global::<AppState>();
            state.set_pairing_status("unknown".into());
            state.set_pairing_client_count(0);
        }
    }

    fn apply_stage_event(&mut self, ui: &AppWindow, id: &str, step_state: &str, text: &str) {
        let state = ui.global::<AppState>();
        if !text.is_empty() {
            state.set_banner_ok(true);
            state.set_banner_text(text.into());
        }
        if id == "pairing-required" {
            let msg = if text.trim().is_empty() {
                "Moonlight pairing is required before streaming. Copy the Tailscale IP, open Moonlight, and enter the 4-digit PIN.".to_string()
            } else {
                text.trim().to_string()
            };
            self.pending_pairing_recovery = Some(msg.clone());
            state.set_pairing_recovery_text(msg.into());
            if text.to_ascii_lowercase().contains("pairing required") {
                state.set_pairing_status("unpaired".into());
                state.set_pairing_client_count(0);
            }
            return;
        }
        if id == "pairing-check" && step_state.eq_ignore_ascii_case("ok") {
            self.pending_pairing_recovery = None;
            state.set_pairing_status("paired".into());
            state.set_pairing_recovery_text(SharedString::default());
        }

        let is_ok = step_state.eq_ignore_ascii_case("ok");
        match id {
            "own-wol" => {
                self.own_waking = true;
                state.set_own_status("WAKING".into());
                return;
            }
            "own-sunshine-probe" => {
                if is_ok {
                    self.own_waking = false;
                    state.set_own_reachable(true);
                    state.set_own_status("ONLINE".into());
                } else if self.own_waking {
                    state.set_own_status("WAKING".into());
                } else {
                    state.set_own_status("CHECKING".into());
                }
                return;
            }
            _ => {}
        }
        if !self.boot_wait_active {
            return;
        }
        match id {
            "vm-start" | "gcp-start" | "aws-start" => {
                if is_ok {
                    state.set_boot_step_1_state("ok".into());
                    state.set_boot_step_1_detail("Completed".into());
                } else {
                    state.set_boot_step_1_state("running".into());
                    state.set_boot_step_1_detail("Starting VM...".into());
                }
            }
            "ip-refresh" => {
                if is_ok {
                    state.set_boot_step_1_state("ok".into());
                    state.set_boot_step_1_detail("Completed".into());
                    state.set_boot_step_2_state("ok".into());
                    state.set_boot_step_2_detail("Completed".into());
                    if let Some(ip) = extract_parenthesized_value(text) {
                        state.set_boot_step_2_title(format!("IP Assigned ({ip})").into());
                        self.status.external_ip = ip.clone();
                        state.set_vm_public_ip(ip.into());
                    }
                } else {
                    state.set_boot_step_2_state("running".into());
                    state.set_boot_step_2_detail("Fetching IP...".into());
                }
            }
            "network-wait" => {
                if is_ok {
                    state.set_boot_step_2_state("ok".into());
                    state.set_boot_step_3_state("ok".into());
                    state.set_boot_step_3_detail("Connected".into());
                    if text.to_ascii_lowercase().contains("tailscale") {
                        if let Some(ts_ip) = extract_parenthesized_value(text) {
                            self.status.tailscale_ip = ts_ip.clone();
                            state.set_vm_tailscale_ip(ts_ip.into());
                        }
                    }
                } else {
                    state.set_boot_step_3_state("running".into());
                    state.set_boot_step_3_detail("Connecting...".into());
                }
            }
            "sunshine-probe" => {
                if is_ok {
                    state.set_boot_step_3_state("ok".into());
                    state.set_boot_step_4_state("ok".into());
                    state.set_boot_step_4_title("Sunshine Ready (47989)".into());
                    state.set_boot_step_4_detail("Connected".into());
                    self.status.sunshine_ready = true;
                    state.set_sunshine_ready(true);
                } else {
                    state.set_boot_step_4_state("running".into());
                    state.set_boot_step_4_title("Waiting for Sunshine (47989)...".into());
                    state.set_boot_step_4_detail(
                        "Auto-polling every 3s · Moonlight will launch automatically".into(),
                    );
                }
            }
            "pairing-check" => {
                state.set_boot_step_4_state("ok".into());
                state.set_boot_step_4_title("Checking Moonlight Pairing...".into());
                state.set_boot_step_4_detail(if is_ok {
                    "Paired".into()
                } else {
                    "Verifying Sunshine clients...".into()
                });
                self.status.sunshine_ready = true;
                state.set_sunshine_ready(true);
            }
            "moonlight" => {
                state.set_boot_step_4_state("ok".into());
                state.set_boot_step_4_title("Launching Moonlight...".into());
                state.set_boot_step_4_detail("Stream starting".into());
                self.status.sunshine_ready = true;
                state.set_sunshine_ready(true);
            }
            _ => {}
        }
    }

    fn begin_start_and_play(&mut self, ui: &AppWindow) {
        if !self.backend_ok
            || self.effective_busy()
            || self.pending_action.is_some()
            || self.preflight_in_flight
        {
            return;
        }
        let p = self.provider.as_str().to_string();
        let target = self.active_vm_target();
        let mut args = vec![p, "open".into()];
        self.append_target_flags(&mut args, &target);
        let label = format!("Start & Play ({})", target.name);

        self.clear_error_hint(ui);
        let state = ui.global::<AppState>();
        state.set_preflight_error(SharedString::default());
        state.set_preflight_running(true);
        state.set_banner_ok(true);
        state.set_banner_text(
            format!(
                "Running {} preflight checks before booting VM...",
                self.provider.short_label()
            )
            .into(),
        );
        self.preflight_in_flight = true;
        self.pending_start_and_play = Some((args, label));
        backend::run_preflight(self.tx.clone(), self.provider);
    }

    fn start_credential_test(&mut self, ui: &AppWindow, provider: Provider) {
        if !self.backend_ok || self.testing_credentials {
            return;
        }
        self.testing_credentials = true;
        let state = ui.global::<AppState>();
        state.set_testing_credentials(true);
        state.set_cred_test_status(SharedString::default());
        state.set_cred_test_message(
            format!("Testing {} credentials...", provider.short_label()).into(),
        );
        self.push_ui_log(
            ui,
            "ui",
            format!("Testing {} credentials...", provider.short_label()),
        );
        backend::test_credentials(self.tx.clone(), provider);
    }

    fn format_preflight_banner(report: &crate::state::PreflightReport) -> String {
        let failed: Vec<String> = report
            .checks
            .iter()
            .filter(|c| !c.ok)
            .map(|c| {
                let mut part = if c.label.is_empty() {
                    c.detail.clone()
                } else {
                    format!("{}: {}", c.label, c.detail)
                };
                if !c.hint.is_empty() {
                    part.push_str(&format!(" ({})", c.hint));
                }
                part
            })
            .collect();
        if failed.is_empty() {
            "Preflight checks failed — VM was not started. Open Setup to review your configuration."
                .to_string()
        } else {
            format!(
                "Preflight failed — VM was not started: {}",
                failed.join(" • ")
            )
        }
    }

    fn report_blocked_action(&mut self, ui: &AppWindow, label: &str) {
        let msg = if self.saving_config_count > 0
            && !self.is_action_busy()
            && self.pending_action.is_none()
        {
            format!(
                "Settings are still saving; wait for the save to finish before running {label}."
            )
        } else {
            format!(
                "Cannot run {label}: another cloud action, config save, or dependency install is already running."
            )
        };
        let state = ui.global::<AppState>();
        state.set_banner_ok(false);
        state.set_banner_text(msg.clone().into());
        self.show_toast(ui, false, msg.clone());
        self.push_ui_log(ui, "warn", format!("Ignored action '{label}': {msg}"));
    }

    fn start_boot_wait_action(&mut self, ui: &AppWindow, args: Vec<String>, label: &str) {
        self.start_session_action(ui, args, label);
    }

    fn start_session_action(&mut self, ui: &AppWindow, args: Vec<String>, label: &str) {
        if !self.backend_ok {
            self.push_ui_log(
                ui,
                "warn",
                format!("Ignored session '{label}': backend binary is not available."),
            );
            return;
        }
        if self.has_live_session() {
            self.push_ui_log(
                ui,
                "warn",
                format!("Ignored session '{label}': a Moonlight session is already active."),
            );
            return;
        }
        if self.effective_busy() || self.pending_action.is_some() {
            self.report_blocked_action(ui, label);
            return;
        }
        if DirtySections::from_state(&ui.global::<AppState>()).any() {
            self.pending_action_boot_wait = true;
            self.pending_action = Some(PendingAction {
                args,
                label: label.to_string(),
            });
            self.push_ui_log(
                ui,
                "ui",
                format!("Saving unsaved settings before running {label}..."),
            );
            self.save_all_settings_with_action(ui, PostSaveAction::None);
            if self.saving_config_count == 0 {
                self.pending_action = None;
                self.pending_action_boot_wait = false;
                self.sync_busy_state(ui);
            }
            return;
        }
        let action_kind = self.classify_action_args(&args);
        let session_id = self.allocate_action_id();
        self.active_action_kind = Some(action_kind);
        self.session_id = Some(session_id);
        self.session_phase = SessionPhase::Booting;
        self.session_target.clear();
        self.force_close_confirmed = false;
        self.reset_boot_stepper(ui, true);
        self.sync_session_state(ui);
        self.sync_busy_state(ui);
        self.push_ui_log(
            ui,
            "ui",
            format!("Session started: {label} (cloudrig {})", args.join(" ")),
        );
        let state = ui.global::<AppState>();
        state.set_banner_ok(true);
        state.set_banner_text(format!("Running {label}...").into());
        self.clear_error_hint(ui);
        self.session_process = Some(backend::run_session(
            self.tx.clone(),
            session_id,
            args,
            label,
        ));
    }

    fn cancel_wait(&mut self, ui: &AppWindow) {
        // Disassociate the cancelled session/action immediately so its late finished event
        // cannot clobber state if the user starts a new action right away.
        self.session_id = None;
        if let Some(proc_handle) = self.session_process.take() {
            proc_handle.cancel();
        }
        self.session_phase = SessionPhase::Idle;
        self.session_target.clear();
        self.force_close_confirmed = false;
        self.active_action_id = None;
        self.active_action_kind = None;
        if let Some(proc_handle) = self.active_process.take() {
            proc_handle.cancel();
        }
        self.reset_boot_stepper(ui, false);
        self.action_in_flight = false;
        self.active_action_ui_kind.clear();
        self.sync_session_state(ui);
        self.sync_busy_state(ui);
        let state = ui.global::<AppState>();
        state.set_banner_ok(true);
        state.set_banner_text("Boot wait cancelled — refreshing VM status...".into());
        self.push_ui_log(ui, "warn", "User cancelled Start & Play boot wait.");
        self.force_status_poll();
    }

    fn cancel_dep_install(&mut self, ui: &AppWindow) {
        if !self.dep_installing {
            return;
        }
        let state = ui.global::<AppState>();
        let tool_name = state.get_dep_installing_name().to_string();
        let label = if tool_name.is_empty() {
            "dependency".to_string()
        } else {
            tool_name
        };
        // Disassociate the cancelled action immediately so late DepInstallProgress
        // or ActionFinished events cannot re-lock `dep_installing` or overwrite UI state.
        self.active_action_id = None;
        if let Some(proc_handle) = self.active_process.take() {
            proc_handle.cancel();
        }
        self.dep_installing = false;
        self.sync_busy_state(ui);
        state.set_dep_installing_name(SharedString::default());
        state.set_dep_install_progress(0.0);
        state.set_dep_install_percent(0);
        state.set_dep_install_text(SharedString::default());
        state.set_banner_ok(true);
        state.set_banner_text(
            format!("Cancelled {label} installation — refreshing tool check...").into(),
        );
        self.push_ui_log(ui, "warn", format!("User cancelled {label} installation."));
        backend::fetch_deps(self.tx.clone());
    }

    fn config_key_section(key: &str) -> Option<ConfigSection> {
        match key {
            "GCP_CREDENTIALS_FILE"
            | "GCP_PROJECT"
            | "GCP_INSTANCE_NAME"
            | "GCP_NETWORK_TIER"
            | "GCP_CUSTOM_IMAGE"
            | "GCP_VWS_GPU"
            | "GCP_GPU_COUNT"
            | "GCP_DISK_GB"
            | "GCP_GAMES_DISK_GB"
            | "GCP_DISK_TYPE"
            | "GCP_SPOT" => Some(ConfigSection::Gcp),
            "AWS_INSTANCE_NAME" | "AWS_CUSTOM_AMI" | "AWS_DISK_GB" | "AWS_GAMES_DISK_GB"
            | "AWS_DISK_TYPE" | "AWS_SPOT" => Some(ConfigSection::Aws),
            "VM_OS_MODE" | "WIN_DD_IMAGE_URL" | "WIN_PASSWORD" => Some(ConfigSection::Windows),
            "OWN_HOST" | "OWN_MAC" => Some(ConfigSection::Own),
            "TAILSCALE_AUTH_KEY" | "TAILSCALE_HOSTNAME" | "SUNSHINE_USER" | "SUNSHINE_PASS"
            | "GAME_RES" | "GAME_FPS" | "GAME_BITRATE_KBPS" | "GAME_DISPLAY_MODE"
            | "GAME_VIDEO_CODEC" | "GAME_PERF_OVERLAY" => Some(ConfigSection::Streaming),
            "GAME_AUTO_STOP_ON_EXIT"
            | "GAME_IDLE_MIN"
            | "GAME_MAX_SESSION_HOURS"
            | "GCP_DAILY_STOP_CRON"
            | "GCP_TIMEZONE"
            | "AWS_DAILY_STOP_CRON"
            | "AWS_TIMEZONE" => Some(ConfigSection::Safety),
            _ => None,
        }
    }

    fn merge_config_respecting_dirty(
        current: &mut BTreeMap<String, String>,
        incoming: BTreeMap<String, String>,
        dirty: DirtySections,
    ) {
        current.retain(|k, _| Self::config_key_section(k).is_some_and(|sec| dirty.is_dirty(sec)));
        for (k, v) in incoming {
            if !Self::config_key_section(&k).is_some_and(|sec| dirty.is_dirty(sec)) {
                current.insert(k, v);
            }
        }
    }
    fn flag_value<'a>(args: &'a [String], flag: &str) -> Option<&'a str> {
        args.windows(2)
            .find(|pair| pair[0] == flag)
            .map(|pair| pair[1].as_str())
    }

    fn classify_action_args(&self, args: &[String]) -> ActiveActionKind {
        let first = args.first().map(String::as_str).unwrap_or("");
        let second = args.get(1).map(String::as_str).unwrap_or("");
        match first {
            "own" | "pair" => ActiveActionKind::LocalStream,
            "gcp" | "aws" => match second {
                "create" | "destroy" | "image" | "snapshot" => ActiveActionKind::CloudInventory,
                "stop" => {
                    let active = self.active_vm_target();
                    let stops_other_vm = match first {
                        "gcp" => Self::flag_value(args, "--name")
                            .is_some_and(|name| !name.is_empty() && name != active.name),
                        "aws" => Self::flag_value(args, "--instance-id")
                            .is_some_and(|id| !id.is_empty() && id != active.instance_id),
                        _ => false,
                    };
                    if stops_other_vm {
                        ActiveActionKind::CloudInventory
                    } else {
                        ActiveActionKind::CloudVmState
                    }
                }
                "start" | "open" | "watchdog" => ActiveActionKind::CloudVmState,
                _ => ActiveActionKind::CloudInventory,
            },
            _ => ActiveActionKind::CloudInventory,
        }
    }

    fn start_action(&mut self, ui: &AppWindow, args: Vec<String>, label: &str) {
        if !self.backend_ok {
            self.push_ui_log(
                ui,
                "warn",
                format!("Ignored action '{label}': backend binary is not available."),
            );
            return;
        }
        if self.effective_busy() || self.pending_action.is_some() {
            self.report_blocked_action(ui, label);
            return;
        }
        if ui.global::<AppState>().get_has_unsaved_changes() {
            self.active_action_ui_kind = Self::action_kind_for_args(&args).to_string();
            self.pending_action = Some(PendingAction {
                args,
                label: label.to_string(),
            });
            self.push_ui_log(
                ui,
                "ui",
                format!("Saving unsaved settings before running {label}..."),
            );
            self.save_all_settings_with_action(ui, PostSaveAction::None);
            if self.saving_config_count == 0 {
                self.pending_action = None;
                self.active_action_ui_kind.clear();
                self.sync_busy_state(ui);
            }
            return;
        }
        let action_kind = self.classify_action_args(&args);
        let action_id = self.begin_action();
        self.active_action_kind = Some(action_kind);
        self.active_action_ui_kind = Self::action_kind_for_args(&args).to_string();
        self.push_ui_log(
            ui,
            "ui",
            format!("Action started: {label} (cloudrig {})", args.join(" ")),
        );
        self.sync_busy_state(ui);
        let state = ui.global::<AppState>();
        state.set_banner_ok(true);
        state.set_banner_text(format!("Running {label}...").into());
        self.clear_error_hint(ui);
        self.active_process = Some(backend::run_action(self.tx.clone(), action_id, args, label));
    }

    fn apply_structured_error_code(&self, ui: &AppWindow, err: &crate::state::StructuredError) {
        let code = err
            .code
            .clone()
            .or_else(|| backend::classify_structured_error(&err.message).code)
            .unwrap_or_default();
        ui.global::<AppState>().set_error_hint_code(code.into());
    }

    fn apply_structured_error_hint(&mut self, ui: &AppWindow, err: &crate::state::StructuredError) {
        let fallback = if err.hint.is_none() || err.code.is_none() || err.recovery.is_none() {
            Some(backend::classify_structured_error(&err.message))
        } else {
            None
        };
        let hint = err
            .hint
            .clone()
            .or_else(|| fallback.as_ref().and_then(|f| f.hint.clone()));
        let code = err
            .code
            .clone()
            .or_else(|| fallback.as_ref().and_then(|f| f.code.clone()));
        let recovery = err
            .recovery
            .clone()
            .or_else(|| fallback.as_ref().and_then(|f| f.recovery.clone()));

        if hint.is_some() || recovery.is_some() {
            self.set_error_hint_with_recovery(ui, hint, recovery);
            let final_code = code.unwrap_or_else(|| {
                if matches!(
                    self.active_error_recovery,
                    Some(ErrorRecovery::SpotStockout { .. })
                ) {
                    "SPOT_STOCKOUT".to_string()
                } else {
                    String::new()
                }
            });
            ui.global::<AppState>()
                .set_error_hint_code(final_code.into());
        } else {
            self.clear_error_hint(ui);
        }
    }

    fn clear_error_hint(&mut self, ui: &AppWindow) {
        self.active_error_recovery = None;
        let state = ui.global::<AppState>();
        state.set_error_hint(SharedString::default());
        state.set_error_hint_code(SharedString::default());
        state.set_error_hint_primary_label(SharedString::default());
        state.set_error_hint_secondary_label(SharedString::default());
        state.set_error_hint_primary_action(SharedString::default());
        state.set_error_hint_secondary_action(SharedString::default());
        state.set_error_hint_kind(RecoveryKind::None.as_str().into());
        state.set_error_hint_severity("error".into());
        state.set_error_hint_ondemand_label(SharedString::default());
    }

    fn set_error_hint_with_recovery(
        &mut self,
        ui: &AppWindow,
        error_hint: Option<String>,
        error_recovery: Option<ErrorRecovery>,
    ) {
        if error_hint.is_none() && error_recovery.is_none() {
            self.clear_error_hint(ui);
            return;
        }

        let (message, primary_label, primary_action, secondary_label, secondary_action) =
            match &error_recovery {
                Some(ErrorRecovery::SpotStockout { exhausted_zones }) => (
                    self.format_stockout_message(exhausted_zones, error_hint),
                    self.current_ondemand_button_label(),
                    "launch_on_demand".to_string(),
                    "Retry Spot".to_string(),
                    "retry_spot_create".to_string(),
                ),
                Some(ErrorRecovery::QuotaExceeded) => (
                    error_hint.unwrap_or_default(),
                    "Check Quotas".to_string(),
                    "check_quotas".to_string(),
                    "Open Quota Console".to_string(),
                    "open_quotas_console".to_string(),
                ),
                Some(ErrorRecovery::TailscaleAuthKey) => (
                    error_hint.unwrap_or_default(),
                    "Open Tailscale Keys".to_string(),
                    "open_tailscale_keys".to_string(),
                    "Open Config".to_string(),
                    "open_config_cloud".to_string(),
                ),
                Some(ErrorRecovery::MoonlightMissing) => (
                    error_hint.unwrap_or_default(),
                    "Install Moonlight".to_string(),
                    "install_moonlight".to_string(),
                    "Open Tools".to_string(),
                    "open_config_tools".to_string(),
                ),
                Some(ErrorRecovery::BootTimeout) => (
                    error_hint.unwrap_or_default(),
                    "Check Bootstrap".to_string(),
                    "check_bootstrap".to_string(),
                    "Stop VM".to_string(),
                    "stop_box".to_string(),
                ),
                Some(ErrorRecovery::CloudPermissionDenied) => (
                    error_hint.unwrap_or_default(),
                    "Open Config".to_string(),
                    "open_config_cloud".to_string(),
                    "Sync Cloud".to_string(),
                    "sync_cloud".to_string(),
                ),
                Some(ErrorRecovery::WingetInstallFailed { winget_missing, .. }) => {
                    let (primary_lbl, primary_act) = if *winget_missing {
                        (
                            "Get App Installer".to_string(),
                            "open_app_installer".to_string(),
                        )
                    } else {
                        (
                            "Retry Install".to_string(),
                            "retry_winget_install".to_string(),
                        )
                    };
                    (
                        error_hint.unwrap_or_default(),
                        primary_lbl,
                        primary_act,
                        "Open Tools".to_string(),
                        "open_config_tools".to_string(),
                    )
                }
                None => (
                    error_hint.unwrap_or_default(),
                    String::new(),
                    String::new(),
                    String::new(),
                    String::new(),
                ),
            };

        let hint_kind = match error_recovery.as_ref() {
            Some(ErrorRecovery::SpotStockout { .. }) => RecoveryKind::Stockout,
            Some(ErrorRecovery::BootTimeout) => RecoveryKind::Bootstrap,
            Some(ErrorRecovery::CloudPermissionDenied) => RecoveryKind::Auth,
            _ => match RecoveryKind::from_error_str(&message) {
                RecoveryKind::Stockout | RecoveryKind::Bootstrap => RecoveryKind::Generic,
                other => other,
            },
        };
        let ondemand_label = if hint_kind == RecoveryKind::Stockout {
            primary_label.clone()
        } else {
            String::new()
        };
        self.active_error_recovery = error_recovery;
        let state = ui.global::<AppState>();
        state.set_error_hint_kind(hint_kind.as_str().into());
        state.set_error_hint_severity("error".into());
        state.set_error_hint_ondemand_label(ondemand_label.into());
        state.set_error_hint(message.into());
        state.set_error_hint_primary_label(primary_label.into());
        state.set_error_hint_primary_action(primary_action.into());
        state.set_error_hint_secondary_label(secondary_label.into());
        state.set_error_hint_secondary_action(secondary_action.into());
    }

    fn retry_spot_create(&mut self, ui: &AppWindow) {
        let p = self.provider.as_str().to_string();
        self.start_action(ui, vec![p, "create".into()], "Retry Spot Create");
    }

    fn launch_on_demand(&mut self, ui: &AppWindow) {
        let p = self.provider.as_str().to_string();
        self.start_action(
            ui,
            vec![p, "create".into(), "--on-demand".into()],
            "Launch On-Demand",
        );
    }

    fn stop_box(&mut self, ui: &AppWindow) {
        self.stop_bootstrap_polling(ui);
        let p = self.provider.as_str().to_string();
        let target = self.active_vm_target();
        let mut args = vec![p, "stop".into()];
        self.append_target_flags(&mut args, &target);
        let label = format!("Stop VM ({})", target.name);
        self.start_action(ui, args, &label);
    }

    fn check_bootstrap(&mut self, ui: &AppWindow) {
        self.request_bootstrap_check(ui, false);
    }

    fn check_quotas(&self, ui: &AppWindow) {
        ui.global::<AppState>().set_checking_quota(true);
        backend::fetch_quota(self.tx.clone(), self.provider, self.provider_generation);
    }

    fn quota_console_url_for_recovery(&self, ui: &AppWindow) -> String {
        let existing = ui.global::<AppState>().get_quota_console_url().to_string();
        if !existing.is_empty() {
            return existing;
        }
        match self.provider {
            Provider::Gcp => {
                let project = self
                    .config
                    .get("GCP_PROJECT")
                    .map(|s| s.trim())
                    .unwrap_or("");
                if project.is_empty()
                    || !project
                        .bytes()
                        .all(|b| b.is_ascii_alphanumeric() || b == b'-' || b == b'_')
                {
                    "https://console.cloud.google.com/iam-admin/quotas".to_string()
                } else {
                    format!("https://console.cloud.google.com/iam-admin/quotas?project={project}")
                }
            }
            Provider::Aws => {
                "https://console.aws.amazon.com/servicequotas/home/services/ec2/quotas".to_string()
            }
        }
    }

    fn install_dep(
        &mut self,
        ui: &AppWindow,
        winget_id: String,
        name: String,
        force_reinstall: bool,
    ) {
        if self.is_action_busy() {
            self.push_ui_log(
                ui,
                "warn",
                format!(
                    "Ignored dependency install '{name}': another cloud action or dependency install is already running."
                ),
            );
            return;
        }
        let action_id = self.allocate_action_id();
        self.active_action_id = Some(action_id);
        self.active_action_kind = Some(ActiveActionKind::DepInstall);
        self.dep_installing = true;
        let verb = if force_reinstall {
            "Reinstalling"
        } else {
            "Installing"
        };
        let status = format!("{verb} {name} via winget...");
        self.sync_busy_state(ui);
        let state = ui.global::<AppState>();
        state.set_dep_installing_name(name.clone().into());
        state.set_dep_install_progress(0.05);
        state.set_dep_install_percent(5);
        state.set_dep_install_text(status.clone().into());
        state.set_banner_ok(true);
        state.set_banner_text(status.into());
        let proc_handle = backend::run_winget_install(
            self.tx.clone(),
            action_id,
            winget_id,
            name,
            force_reinstall,
        );
        self.active_process = Some(proc_handle);
    }

    fn open_config_section_from_recovery(&mut self, ui: &AppWindow, section: i32) {
        self.request_tab_switch(ui, 5);
        if ui.global::<AppState>().get_active_tab() == 5 {
            self.request_config_section(ui, section);
        }
    }

    fn invoke_error_recovery(&mut self, ui: &AppWindow, action: &str) {
        match action {
            "launch_on_demand" => self.launch_on_demand(ui),
            "retry_spot_create" => self.retry_spot_create(ui),
            "check_quotas" => {
                self.request_tab_switch(ui, 3);
                self.check_quotas(ui);
            }
            "open_quotas_console" => {
                let url = self.quota_console_url_for_recovery(ui);
                backend::open_url(&url);
            }
            "open_tailscale_keys" => {
                backend::open_url("https://login.tailscale.com/admin/settings/keys");
            }
            "open_config_cloud" => self.open_config_section_from_recovery(ui, 0),
            "open_config_tools" => self.open_config_section_from_recovery(ui, 1),
            "install_moonlight" => self.install_dep(
                ui,
                "MoonlightGameStreamingProject.Moonlight".to_string(),
                "Moonlight".to_string(),
                false,
            ),
            "check_bootstrap" => self.check_bootstrap(ui),
            "stop_box" => self.stop_box(ui),
            "sync_cloud" => self.refresh_all(ui),
            "retry_winget_install" => {
                if let Some(ErrorRecovery::WingetInstallFailed {
                    winget_id,
                    tool_name,
                    force_reinstall,
                    ..
                }) = self.active_error_recovery.clone()
                {
                    self.install_dep(ui, winget_id, tool_name, force_reinstall);
                } else {
                    self.open_config_section_from_recovery(ui, 1);
                }
            }
            "open_app_installer" => {
                backend::open_url("https://apps.microsoft.com/detail/9NBLGGH4NNS1");
            }
            _ => {}
        }
    }

    fn set_banner_status(&self, ui: &AppWindow, level: &str, text: impl Into<String>) {
        let state = ui.global::<AppState>();
        let normalized = match level {
            "warn" => "warn",
            "error" => "error",
            _ => "ok",
        };
        state.set_banner_level(normalized.into());
        state.set_banner_ok(normalized == "ok");
        state.set_banner_text(text.into().into());
    }

    fn set_cloud_sync_state(
        &self,
        ui: &AppWindow,
        sync_state: &str,
        error_summary: impl Into<String>,
    ) {
        let state = ui.global::<AppState>();
        state.set_cloud_sync_state(sync_state.into());
        state.set_cloud_sync_error(error_summary.into().into());
    }

    fn set_recovery_banner(
        &mut self,
        ui: &AppWindow,
        kind: RecoveryKind,
        message: impl Into<String>,
        ondemand_label: Option<String>,
        is_warning: bool,
    ) {
        let msg = message.into();
        if kind == RecoveryKind::None || msg.trim().is_empty() {
            self.clear_error_hint(ui);
            return;
        }
        let recovery = match kind {
            RecoveryKind::Stockout => Some(ErrorRecovery::SpotStockout {
                exhausted_zones: Vec::new(),
            }),
            RecoveryKind::Bootstrap => Some(ErrorRecovery::BootTimeout),
            RecoveryKind::Auth => Some(ErrorRecovery::CloudPermissionDenied),
            RecoveryKind::Generic | RecoveryKind::None => None,
        };
        self.set_error_hint_with_recovery(ui, Some(msg), recovery);
        let state = ui.global::<AppState>();
        state.set_error_hint_kind(kind.as_str().into());
        state.set_error_hint_severity(if is_warning { "warn" } else { "error" }.into());
        if kind == RecoveryKind::Stockout {
            if let Some(lbl) = ondemand_label {
                state.set_error_hint_primary_label(lbl.clone().into());
                state.set_error_hint_ondemand_label(lbl.into());
            }
        } else if is_warning && state.get_error_hint_primary_label().is_empty() {
            state.set_error_hint_primary_label("Retry Sync".into());
            state.set_error_hint_primary_action("retry_sync".into());
        }
    }

    fn apply_discovery_error(
        &mut self,
        ui: &AppWindow,
        provider: Provider,
        raw_error: &str,
        clean_error: &str,
    ) {
        let short = provider.short_label();
        let kind = match RecoveryKind::from_error_str(raw_error) {
            RecoveryKind::Auth => RecoveryKind::Auth,
            _ => RecoveryKind::Generic,
        };
        let hint = if kind == RecoveryKind::Auth {
            format!(
                "{short} credentials expired or missing. Re-authenticate in Setup, then retry cloud sync."
            )
        } else {
            backend::translate_error_hint(raw_error)
                .unwrap_or_else(|| format!("{short} sync failed: {clean_error}"))
        };
        let inline_err = if kind == RecoveryKind::Auth {
            format!(
                "Could not load {short} VMs because authentication failed. Your running instances are not hidden or deleted."
            )
        } else {
            format!(
                "Could not load {short} VMs: {clean_error}. Your running instances are not hidden or deleted."
            )
        };
        self.set_cloud_sync_state(ui, "error", inline_err);
        self.set_banner_status(ui, "error", format!("{short} sync failed: {clean_error}"));
        let classified = backend::classify_structured_error(raw_error);
        if let Some(rec) = classified.recovery {
            self.set_error_hint_with_recovery(ui, classified.hint.or(Some(hint)), Some(rec));
        } else {
            self.set_recovery_banner(ui, kind, hint, None, false);
        }
    }

    fn apply_discovery_status(
        &mut self,
        ui: &AppWindow,
        provider: Provider,
        sync_status: &str,
        fatal_error: &str,
        warnings: &[String],
    ) {
        let short = provider.short_label();
        match sync_status {
            "failed" => {
                let raw = if !fatal_error.trim().is_empty() {
                    fatal_error
                } else {
                    warnings
                        .first()
                        .map(String::as_str)
                        .unwrap_or("cloud discovery failed")
                };
                let clean = backend::clean_log_message(raw);
                self.apply_discovery_error(ui, provider, raw, &clean);
            }
            "partial" => {
                let summary = warnings
                    .iter()
                    .take(2)
                    .map(|w| backend::clean_log_message(w))
                    .filter(|w| !w.is_empty())
                    .collect::<Vec<_>>()
                    .join("; ");
                let summary = if summary.is_empty() {
                    format!("Some {short} cloud data could not be refreshed.")
                } else {
                    summary
                };
                self.set_cloud_sync_state(ui, "partial", summary.clone());
                self.set_banner_status(
                    ui,
                    "warn",
                    format!("{short} synced with warnings: {summary}"),
                );
                self.set_recovery_banner(
                    ui,
                    RecoveryKind::Generic,
                    format!("{short} partial sync: {summary}"),
                    None,
                    true,
                );
            }
            _ => {
                self.set_cloud_sync_state(ui, "ok", "");
                self.set_banner_status(
                    ui,
                    "ok",
                    format!("{short} cloud state & live Spot pricing synced."),
                );
                let state = ui.global::<AppState>();
                let kind = state.get_error_hint_kind();
                let sev = state.get_error_hint_severity();
                if kind == "auth" || sev == "warn" {
                    self.clear_error_hint(ui);
                }
            }
        }
    }

    fn current_ondemand_usd_per_hr(&self) -> f64 {
        match self.provider {
            Provider::Gcp => {
                let mt = self
                    .config
                    .get("GCP_MACHINE_TYPE")
                    .map(|s| s.as_str())
                    .unwrap_or("");
                let gpu = self
                    .config
                    .get("GCP_GPU_TYPE")
                    .map(|s| s.as_str())
                    .unwrap_or("");
                if let Some(disc) = &self.gcp_disc {
                    let matched = disc
                        .presets
                        .iter()
                        .find(|p| p.machine_type == mt && (gpu.is_empty() || p.gpu_type == gpu))
                        .or_else(|| disc.presets.iter().find(|p| p.machine_type == mt));
                    if let Some(p) = matched {
                        let (_, ondemand_usd) = if p.effective_built_in() {
                            (p.est_spot_usd_per_hour, p.est_ondemand_usd_per_hour)
                        } else {
                            self.attachable_preset_prices(p, self.selected_gpu_count.max(1.0))
                        };
                        return ondemand_usd;
                    }
                }
                0.0
            }
            Provider::Aws => {
                let mt = self
                    .config
                    .get("AWS_INSTANCE_TYPE")
                    .map(|s| s.as_str())
                    .unwrap_or("");
                if let Some(disc) = &self.aws_disc {
                    if let Some(p) = disc.presets.iter().find(|p| p.machine_type == mt) {
                        return p.est_ondemand_usd_per_hour;
                    }
                }
                0.0
            }
        }
    }

    fn current_ondemand_button_label(&self) -> String {
        let usd = self.current_ondemand_usd_per_hr();
        if usd <= 0.0 {
            return "Launch On-Demand".to_string();
        }
        let rate = match self.currency {
            Currency::Myr => format!("RM {:.2}/hr", usd * self.fx_rate()),
            Currency::Usd => format!("${:.2}/hr", usd),
        };
        format!("Launch On-Demand ({rate})")
    }

    fn format_stockout_message(
        &self,
        exhausted_zones: &[String],
        fallback_hint: Option<String>,
    ) -> String {
        let shape = match self.provider {
            Provider::Gcp => {
                let mt = self
                    .config
                    .get("GCP_MACHINE_TYPE")
                    .map(|s| s.trim())
                    .unwrap_or("");
                let gpu = self
                    .config
                    .get("GCP_GPU_TYPE")
                    .map(|s| s.trim())
                    .unwrap_or("");
                if mt.is_empty() {
                    "selected GPU machine".to_string()
                } else if state::is_built_in_gpu_machine_type(mt) || gpu.is_empty() {
                    mt.to_string()
                } else {
                    let short_gpu = gpu
                        .strip_prefix("nvidia-tesla-")
                        .or_else(|| gpu.strip_prefix("nvidia-"))
                        .unwrap_or(gpu)
                        .to_uppercase();
                    format!("{mt} + {short_gpu}")
                }
            }
            Provider::Aws => self
                .config
                .get("AWS_INSTANCE_TYPE")
                .map(|s| s.trim())
                .filter(|s| !s.is_empty())
                .unwrap_or("selected GPU instance")
                .to_string(),
        };

        if let Some(ref h) = fallback_hint {
            if h.to_ascii_lowercase().contains("existing games disk") {
                return h.clone();
            }
        }

        if !exhausted_zones.is_empty() {
            let zones_str = match exhausted_zones.len() {
                1 => exhausted_zones[0].clone(),
                2 => format!("{} and {}", exhausted_zones[0], exhausted_zones[1]),
                _ => format!(
                    "{}, and {}",
                    exhausted_zones[..exhausted_zones.len() - 1].join(", "),
                    exhausted_zones[exhausted_zones.len() - 1]
                ),
            };
            return format!("Spot capacity exhausted across {zones_str} for {shape}.");
        }

        if let Some(h) = fallback_hint {
            if !h.trim().is_empty() {
                return h;
            }
        }
        format!("Spot capacity exhausted for {shape}.")
    }

    fn start_update(&mut self, ui: &AppWindow) {
        if self.updating {
            return;
        }
        let Some((
            capability,
            asset_url,
            asset_name,
            checksums_url,
            signature_url,
            release_url,
            latest_ver,
            asset_size,
        )) = self.update_info.as_ref().map(|info| {
            (
                info.capability.clone(),
                info.asset_api_url.clone(),
                info.asset_name.clone(),
                info.checksums_api_url.clone(),
                info.signature_api_url.clone(),
                info.release_url.clone(),
                info.latest_version.clone(),
                info.asset_size,
            )
        })
        else {
            return;
        };
        if !matches!(capability, UpdateCapability::VerifiedOneClickReady)
            || asset_url.is_empty()
            || checksums_url.is_empty()
            || signature_url.is_empty()
        {
            let safe_url = if updater::validate_release_url(&release_url).is_ok() {
                release_url.as_str()
            } else {
                updater::RELEASES_PAGE_URL
            };
            backend::open_url(safe_url);
            return;
        }
        self.updating = true;
        let state = ui.global::<AppState>();
        state.set_updating(true);
        state.set_update_failed(false);
        state.set_update_failure_text(SharedString::default());
        state.set_update_progress(0.0);
        state.set_update_progress_percent(0);
        let init_msg = format!("Downloading CloudRig {latest_ver}...");
        state.set_update_progress_text(init_msg.clone().into());
        state.set_banner_ok(true);
        state.set_banner_text(init_msg.into());
        let token = state.get_github_token().to_string();
        self.push_ui_log(
            ui,
            "ui",
            format!("Starting verified update download for CloudRig {latest_ver}..."),
        );
        updater::apply_update(
            self.tx.clone(),
            asset_url,
            asset_name,
            checksums_url,
            signature_url,
            latest_ver,
            asset_size,
            token,
        );
    }

    fn apply_update_failure_ui(&mut self, ui: &AppWindow, err_msg: &str) {
        let state = ui.global::<AppState>();
        state.set_update_progress(0.0);
        state.set_update_progress_percent(0);
        state.set_update_progress_text(SharedString::default());
        state.set_update_status_level("error".into());
        state.set_update_status_text(err_msg.into());
        state.set_update_failed(true);
        state.set_update_failure_text(err_msg.into());
        state.set_banner_ok(false);
        state.set_banner_text(err_msg.into());
        self.show_toast(ui, false, err_msg.to_string());
    }

    fn res_preset_from_index(idx: i32) -> Option<&'static str> {
        match idx {
            0 => Some("auto"),
            1 => Some("1280x720"),
            2 => Some("1920x1080"),
            3 => Some("2560x1440"),
            4 => Some("3840x2160"),
            5 => Some("2560x1080"),
            6 => Some("3440x1440"),
            _ => None,
        }
    }

    fn res_index_from_value(val: &str) -> i32 {
        match val.trim().to_ascii_lowercase().as_str() {
            "auto" => 0,
            "1280x720" => 1,
            "1920x1080" => 2,
            "2560x1440" => 3,
            "3840x2160" => 4,
            "2560x1080" => 5,
            "3440x1440" => 6,
            _ => 7,
        }
    }

    fn fps_preset_from_index(idx: i32) -> Option<&'static str> {
        match idx {
            0 => Some("auto"),
            1 => Some("30"),
            2 => Some("60"),
            3 => Some("90"),
            4 => Some("120"),
            5 => Some("144"),
            _ => None,
        }
    }

    fn fps_index_from_value(val: &str) -> i32 {
        match val.trim().to_ascii_lowercase().as_str() {
            "auto" => 0,
            "30" => 1,
            "60" => 2,
            "90" => 3,
            "120" => 4,
            "144" => 5,
            _ => 6,
        }
    }

    fn bitrate_preset_from_index(idx: i32) -> Option<&'static str> {
        match idx {
            0 => Some("5000"),
            1 => Some("10000"),
            2 => Some("15000"),
            3 => Some("20000"),
            4 => Some("30000"),
            5 => Some("50000"),
            6 => Some("80000"),
            7 => Some("100000"),
            8 => Some("150000"),
            _ => None,
        }
    }

    fn bitrate_index_from_value(val: &str) -> i32 {
        match val.trim() {
            "5000" => 0,
            "10000" => 1,
            "15000" => 2,
            "20000" => 3,
            "30000" => 4,
            "50000" => 5,
            "80000" => 6,
            "100000" => 7,
            "150000" => 8,
            _ => 9,
        }
    }

    fn parse_gpu_count(code: &str) -> f64 {
        match code.trim() {
            "1/8" => 0.125,
            "1/4" => 0.25,
            "1/2" => 0.5,
            other => other
                .parse::<f64>()
                .ok()
                .filter(|v| *v > 0.0 && v.is_finite())
                .unwrap_or(1.0),
        }
    }

    fn format_gpu_count(count: f64) -> String {
        if (count - 0.125).abs() < 0.001 {
            "1/8".into()
        } else if (count - 0.25).abs() < 0.001 {
            "1/4".into()
        } else if (count - 0.5).abs() < 0.001 {
            "1/2".into()
        } else if count <= 0.0 {
            "1".into()
        } else {
            let rounded = count.round();
            if (count - rounded).abs() < 0.001 {
                (rounded as i32).to_string()
            } else {
                format!("{count:.3}")
            }
        }
    }

    fn gpu_count_eq(a: f64, b: f64) -> bool {
        (a - b).abs() < 0.001
    }

    fn attachable_preset_prices(&self, p: &GcpPreset, gpu_count: f64) -> (f64, f64) {
        attachable_preset_prices(p, gpu_count)
    }

    fn sync_gpu_count_options(&mut self, ui: &AppWindow) {
        let mut counts: Vec<f64> = Vec::new();
        let push_unique = |list: &mut Vec<f64>, val: f64| {
            if !list.iter().any(|&x| Self::gpu_count_eq(x, val)) {
                list.push(val);
            }
        };
        match self.provider {
            Provider::Gcp => {
                if let Some(disc) = &self.gcp_disc {
                    for p in &disc.presets {
                        if !self.matches_gpu_filter(&p.gpu_type, &p.gpu_label) {
                            continue;
                        }
                        if p.effective_built_in() {
                            push_unique(&mut counts, p.effective_gpu_count());
                        } else {
                            let max_c = p.effective_max_gpu_count();
                            for c in [1, 2, 4, 8] {
                                if c <= max_c {
                                    push_unique(&mut counts, c as f64);
                                }
                            }
                        }
                    }
                }
            }
            Provider::Aws => {
                if let Some(disc) = &self.aws_disc {
                    for p in &disc.presets {
                        if !self.matches_gpu_filter("", &p.gpu_label) {
                            continue;
                        }
                        push_unique(&mut counts, p.gpu_count.max(1) as f64);
                    }
                }
            }
        }
        let state = ui.global::<AppState>();
        if counts.is_empty() {
            self.gpu_count_options.clear();
            state.set_gpu_count_options(ModelRc::new(VecModel::from(Vec::<SharedString>::new())));
            state.set_selected_gpu_count_index(-1);
            return;
        }
        counts.sort_by(|a, b| a.total_cmp(b));
        let active_count = match self.provider {
            Provider::Gcp => {
                if !counts
                    .iter()
                    .any(|&c| Self::gpu_count_eq(c, self.selected_gpu_count))
                {
                    let snapped = counts
                        .iter()
                        .copied()
                        .rfind(|&c| c <= self.selected_gpu_count + 0.001)
                        .unwrap_or(counts[0]);
                    self.selected_gpu_count = snapped;
                    self.config
                        .insert("GCP_GPU_COUNT".into(), Self::format_gpu_count(snapped));
                }
                self.selected_gpu_count
            }
            Provider::Aws => {
                if !counts
                    .iter()
                    .any(|&c| Self::gpu_count_eq(c, self.aws_selected_gpu_count))
                {
                    let snapped = counts
                        .iter()
                        .copied()
                        .rfind(|&c| c <= self.aws_selected_gpu_count + 0.001)
                        .unwrap_or(counts[0]);
                    self.aws_selected_gpu_count = snapped;
                }
                self.aws_selected_gpu_count
            }
        };
        let opts: Vec<String> = counts.iter().map(|&c| Self::format_gpu_count(c)).collect();
        let next_idx = counts
            .iter()
            .position(|&c| Self::gpu_count_eq(c, active_count))
            .unwrap_or(0) as i32;
        self.gpu_count_options = opts.clone();
        let labels: Vec<SharedString> = opts.into_iter().map(SharedString::from).collect();
        state.set_gpu_count_options(ModelRc::new(VecModel::from(labels)));
        state.set_selected_gpu_count_index(next_idx);
    }

    fn select_gpu_count(&mut self, ui: &AppWindow, idx: i32) {
        let code = self
            .gpu_count_options
            .get(idx as usize)
            .cloned()
            .unwrap_or_else(|| "1".into());
        let parsed = Self::parse_gpu_count(&code);
        let formatted = Self::format_gpu_count(parsed);
        ui.global::<AppState>().set_selected_gpu_count_index(idx);
        match self.provider {
            Provider::Gcp => {
                self.selected_gpu_count = parsed;
                self.config
                    .insert("GCP_GPU_COUNT".into(), formatted.clone());
                self.push_ui_log(ui, "ui", format!("GPU count changed to {formatted}"));
                self.sync_gpu_presets(ui);
                self.sync_hero_metrics(ui);
                self.sync_vm_specs(ui);
                self.sync_cost_estimator(ui);
                self.save_entries(
                    ui,
                    "machine",
                    "GPU Count",
                    vec![("GCP_GPU_COUNT".into(), formatted)],
                    false,
                );
            }
            Provider::Aws => {
                self.aws_selected_gpu_count = parsed;
                self.push_ui_log(
                    ui,
                    "ui",
                    format!("AWS GPU count filter changed to {formatted}"),
                );
                self.sync_gpu_presets(ui);
                self.sync_hero_metrics(ui);
                self.sync_vm_specs(ui);
                self.sync_cost_estimator(ui);
            }
        }
    }

    fn select_region(&mut self, ui: &AppWindow, idx: i32) {
        let Some(code) = self.region_codes.get(idx as usize).cloned() else {
            return;
        };
        match self.provider {
            Provider::Gcp => {
                ui.global::<AppState>().set_selected_region_index(idx);
                // Default zone to "Any" (empty GCP_ZONE) so all zones in the region are discovered.
                self.config.insert("GCP_REGION".into(), code.clone());
                self.config.insert("GCP_ZONE".into(), String::new());
                self.push_ui_log(
                    ui,
                    "ui",
                    format!("GCP Region changed to {code} (Zone: Any)"),
                );
                self.sync_zone_dropdown(ui, &code, "");
                self.sync_latency_ui(ui);
                self.sync_hero_metrics(ui);
                self.save_entries(
                    ui,
                    "machine",
                    "GCP Region",
                    vec![
                        ("GCP_REGION".into(), code),
                        ("GCP_ZONE".into(), String::new()),
                    ],
                    true,
                );
            }
            Provider::Aws => {
                self.config.insert("AWS_REGION".into(), code.clone());
                self.push_ui_log(ui, "ui", format!("AWS Region changed to {code}"));
                ui.global::<AppState>().set_selected_region_index(idx);
                self.sync_latency_ui(ui);
                self.sync_hero_metrics(ui);
                self.save_entries(
                    ui,
                    "machine",
                    "AWS Region",
                    vec![("AWS_REGION".into(), code)],
                    true,
                );
            }
        }
    }

    fn select_zone(&mut self, ui: &AppWindow, idx: i32) {
        if self.provider != Provider::Gcp {
            return;
        }
        let Some(code) = self.zone_codes.get(idx as usize).cloned() else {
            return;
        };
        let active_region = if !code.is_empty() {
            gcp_region_from_zone(&code)
        } else {
            let r_idx = ui.global::<AppState>().get_selected_region_index();
            self.region_codes
                .get(r_idx as usize)
                .cloned()
                .or_else(|| {
                    self.config
                        .get("GCP_REGION")
                        .cloned()
                        .filter(|s| !s.is_empty())
                })
                .unwrap_or_default()
        };
        if !active_region.is_empty() {
            self.config
                .insert("GCP_REGION".into(), active_region.clone());
        }
        self.config.insert("GCP_ZONE".into(), code.clone());
        let label = if code.is_empty() {
            "Any"
        } else {
            code.as_str()
        };
        self.push_ui_log(ui, "ui", format!("GCP Zone changed to {label}"));
        ui.global::<AppState>().set_selected_zone_index(idx);
        self.sync_hero_metrics(ui);
        let mut entries = vec![("GCP_ZONE".into(), code)];
        if !active_region.is_empty() {
            entries.insert(0, ("GCP_REGION".into(), active_region));
        }
        self.save_entries(ui, "machine", "GCP Zone", entries, true);
    }

    fn select_gpu_preset(&mut self, ui: &AppWindow, machine_type: String, gpu_type: String) {
        let mut entries = Vec::new();
        match self.provider {
            Provider::Gcp => {
                self.config
                    .insert("GCP_MACHINE_TYPE".into(), machine_type.clone());
                self.config.insert("GCP_GPU_TYPE".into(), gpu_type.clone());
                if let Some(fixed_count) = self
                    .gcp_disc
                    .as_ref()
                    .and_then(|d| d.presets.iter().find(|p| p.machine_type == machine_type))
                    .filter(|p| p.effective_built_in())
                    .map(|p| p.effective_gpu_count())
                {
                    let formatted = Self::format_gpu_count(fixed_count);
                    self.selected_gpu_count = fixed_count;
                    self.config
                        .insert("GCP_GPU_COUNT".into(), formatted.clone());
                    entries.push(("GCP_GPU_COUNT".into(), formatted));
                }
                entries.push(("GCP_MACHINE_TYPE".into(), machine_type.clone()));
                entries.push(("GCP_GPU_TYPE".into(), gpu_type.clone()));
            }
            Provider::Aws => {
                self.config
                    .insert("AWS_INSTANCE_TYPE".into(), machine_type.clone());
                entries.push(("AWS_INSTANCE_TYPE".into(), machine_type.clone()));
            }
        }
        let log_msg = match self.provider {
            Provider::Gcp => {
                let gpu_clean = gpu_type.trim();
                if gpu_clean.is_empty() {
                    format!("Selected machine: {machine_type}")
                } else if Self::gpu_count_eq(self.selected_gpu_count, 1.0) {
                    format!("Selected machine: {machine_type} ({gpu_clean})")
                } else {
                    let cnt = Self::format_gpu_count(self.selected_gpu_count);
                    format!("Selected machine: {machine_type} ({cnt}x {gpu_clean})")
                }
            }
            Provider::Aws => format!("Selected instance: {machine_type}"),
        };
        self.push_ui_log(ui, "ui", log_msg);
        self.sync_gpu_presets(ui);
        self.sync_hero_metrics(ui);
        self.sync_vm_specs(ui);
        self.sync_cost_estimator(ui);
        self.save_entries(ui, "machine", "Machine Preset", entries, false);
    }

    fn show_toast(&mut self, ui: &AppWindow, ok: bool, message: impl Into<String>) {
        let state = ui.global::<AppState>();
        let already_paused = state.get_toast_visible() && state.get_toast_paused();
        state.set_toast_ok(ok);
        state.set_toast_text(message.into().into());
        state.set_toast_visible(true);
        let now = Instant::now();
        state.set_toast_paused(already_paused);
        self.toast_timer.show(ok, already_paused, now);
        self.sync_toast_slint_timer(ui, now);
    }

    fn sync_toast_slint_timer(&mut self, ui: &AppWindow, now: Instant) {
        let Some(delay) = self.toast_timer.next_timeout(now) else {
            self.toast_slint_timer.stop();
            return;
        };
        if delay.is_zero() {
            self.handle_toast_timer_fired(ui);
            return;
        }
        let ui_weak = ui.as_weak();
        let Some(ctrl_weak) = self.self_weak.clone() else {
            return;
        };
        self.toast_slint_timer
            .start(TimerMode::SingleShot, delay, move || {
                if let (Some(window), Some(ctrl_rc)) = (ui_weak.upgrade(), ctrl_weak.upgrade()) {
                    ctrl_rc.borrow_mut().handle_toast_timer_fired(&window);
                }
            });
    }

    fn handle_toast_timer_fired(&mut self, ui: &AppWindow) {
        let now = Instant::now();
        if self.toast_timer.check_expired(now) {
            self.toast_slint_timer.stop();
            let state = ui.global::<AppState>();
            state.set_toast_visible(false);
            state.set_toast_paused(false);
        } else {
            self.sync_toast_slint_timer(ui, now);
        }
    }

    fn select_toast_timeout(&mut self, ui: &AppWindow, idx: i32) {
        let secs = toast_timeout_secs_from_index(idx);
        let normalized_idx = toast_timeout_index_from_secs(secs);
        self.toast_timer.set_timeout_secs(secs);
        self.sync_toast_slint_timer(ui, Instant::now());
        ui.global::<AppState>()
            .set_toast_timeout_index(normalized_idx);
        let val = secs.to_string();
        self.config
            .insert("UI_TOAST_TIMEOUT_SEC".into(), val.clone());
        let label = if secs == 0 {
            "Off (manual dismiss)".to_string()
        } else {
            format!("{secs}s")
        };
        self.push_ui_log(
            ui,
            "ui",
            format!("Notification auto-dismiss timeout set to {label}."),
        );
        self.save_entries(
            ui,
            "notifications",
            "Notification Settings",
            vec![("UI_TOAST_TIMEOUT_SEC".into(), val)],
            false,
        );
    }

    fn set_text_scale(&mut self, ui: &AppWindow, scale: f32) {
        let normalized = settings::normalize_text_scale(scale);
        let idx = settings::text_scale_index_from_scale(normalized);
        let state = ui.global::<AppState>();
        state.set_text_scale(normalized);
        state.set_text_scale_index(idx);
        let val = settings::format_text_scale(normalized);
        self.config.insert("UI_TEXT_SCALE".into(), val.clone());
        let pct = (normalized * 100.0).round() as i32;
        self.push_ui_log(ui, "ui", format!("Interface text size set to {pct}%."));
        self.save_entries(
            ui,
            "display",
            "Display Settings",
            vec![("UI_TEXT_SCALE".into(), val)],
            false,
        );
    }

    fn save_entries(
        &mut self,
        ui: &AppWindow,
        section: &str,
        section_label: &str,
        entries: Vec<(String, String)>,
        refresh_cloud: bool,
    ) {
        if !self.backend_ok || entries.is_empty() {
            return;
        }
        self.pending_save_entries
            .push_back((section.to_string(), entries.clone()));
        self.begin_save_settings();
        self.sync_busy_state(ui);
        if !self.is_action_busy() {
            let state = ui.global::<AppState>();
            state.set_banner_ok(true);
            state.set_banner_text(format!("Saving {section_label} to .env...").into());
        }
        backend::save_config_batch(
            self.tx.clone(),
            section.to_string(),
            section_label.to_string(),
            entries,
            refresh_cloud,
        );
    }

    fn apply_config_entries(&mut self, entries: &[(String, String)]) {
        for (k, v) in entries {
            self.config.insert(k.clone(), v.clone());
        }
        self.refresh_cached_secret_values();
    }

    fn gcp_settings_from_state(state: &AppState<'_>) -> settings::GcpSettings {
        settings::GcpSettings {
            credentials_file: state.get_gcp_credentials_file().to_string(),
            project: state.get_gcp_project().to_string(),
            instance_name: state.get_gcp_instance_name().to_string(),
            network_tier_index: state.get_gcp_network_tier_index(),
            custom_image: state.get_gcp_custom_image().to_string(),
            vws_gpu: state.get_gcp_vws_gpu(),
            disk_gb: state.get_gcp_disk_gb().to_string(),
            games_disk_gb: state.get_gcp_games_disk_gb().to_string(),
            disk_type_index: state.get_gcp_disk_type_index(),
        }
    }

    fn aws_settings_from_state(state: &AppState<'_>) -> settings::AwsSettings {
        settings::AwsSettings {
            instance_name: state.get_aws_instance_name().to_string(),
            custom_ami: state.get_aws_windows_ami().to_string(),
            disk_gb: state.get_aws_disk_gb().to_string(),
            games_disk_gb: state.get_aws_games_disk_gb().to_string(),
            disk_type_index: state.get_aws_disk_type_index(),
        }
    }

    fn windows_settings_from_state(state: &AppState<'_>) -> settings::WindowsSettings {
        settings::WindowsSettings {
            dd_image_url: state.get_win_dd_image_url().to_string(),
            password: state.get_win_password().to_string(),
        }
    }

    fn own_pc_settings_from_state(state: &AppState<'_>) -> settings::OwnPcSettings {
        settings::OwnPcSettings {
            host: state.get_own_host().to_string(),
            mac: state.get_own_mac().to_string(),
        }
    }

    fn streaming_settings_from_state(state: &AppState<'_>) -> settings::StreamingSettings {
        settings::StreamingSettings {
            tailscale_auth_key: state.get_tailscale_auth_key().to_string(),
            tailscale_hostname: state.get_tailscale_hostname().to_string(),
            sunshine_user: state.get_sunshine_user().to_string(),
            sunshine_pass: state.get_sunshine_pass().to_string(),
            game_res: state.get_game_res().to_string(),
            game_fps: state.get_game_fps().to_string(),
            game_bitrate_kbps: state.get_game_bitrate_kbps().to_string(),
            display_mode_index: state.get_display_mode_index(),
            video_codec_index: state.get_video_codec_index(),
            perf_overlay: state.get_game_perf_overlay(),
        }
    }

    fn safety_settings_from_state(state: &AppState<'_>) -> settings::SafetySettings {
        settings::SafetySettings {
            auto_stop_on_exit: state.get_auto_stop_on_exit(),
            idle_min: state.get_game_idle_min().to_string(),
            max_session_hours: state.get_game_max_session_hours().to_string(),
            monthly_budget_usd: state.get_monthly_budget_usd().to_string(),
            session_budget_usd: state.get_session_budget_usd().to_string(),
            budget_alert_pct: state.get_budget_alert_pct().to_string(),
            gcp_daily_stop_cron: state.get_gcp_daily_stop_cron().to_string(),
            gcp_timezone: state.get_gcp_timezone().to_string(),
            aws_daily_stop_cron: state.get_aws_daily_stop_cron().to_string(),
            aws_timezone: state.get_aws_timezone().to_string(),
        }
    }

    fn sync_has_form_errors(&self, state: &AppState<'_>) -> bool {
        let provider_disk_err = match self.provider {
            Provider::Gcp => {
                !state.get_gcp_disk_gb_error().is_empty()
                    || !state.get_gcp_games_disk_gb_error().is_empty()
            }
            Provider::Aws => {
                !state.get_aws_disk_gb_error().is_empty()
                    || !state.get_aws_games_disk_gb_error().is_empty()
            }
        };
        let win_err =
            state.get_vm_os_mode_index() == 1 && !state.get_win_dd_image_url_error().is_empty();
        let has_errors = provider_disk_err
            || win_err
            || !state.get_own_host_error().is_empty()
            || !state.get_own_mac_error().is_empty()
            || !state.get_tailscale_auth_key_error().is_empty()
            || !state.get_game_res_error().is_empty()
            || !state.get_game_fps_error().is_empty()
            || !state.get_game_bitrate_kbps_error().is_empty()
            || state.get_safety_has_errors();
        state.set_has_form_errors(has_errors);
        has_errors
    }

    fn validate_gcp_inputs(&self, ui: &AppWindow) -> bool {
        let state = ui.global::<AppState>();
        let boot_err = validation::validate_gcp_disk_gb(&state.get_gcp_disk_gb());
        let games_err = validation::validate_gcp_games_disk_gb(&state.get_gcp_games_disk_gb());
        let ok = boot_err.is_none() && games_err.is_none();
        state.set_gcp_disk_gb_error(boot_err.unwrap_or_default().into());
        state.set_gcp_games_disk_gb_error(games_err.unwrap_or_default().into());
        self.sync_has_form_errors(&state);
        ok
    }

    fn validate_aws_inputs(&self, ui: &AppWindow) -> bool {
        let state = ui.global::<AppState>();
        let boot_err = validation::validate_aws_disk_gb(&state.get_aws_disk_gb());
        let games_err = validation::validate_aws_games_disk_gb(&state.get_aws_games_disk_gb());
        let ok = boot_err.is_none() && games_err.is_none();
        state.set_aws_disk_gb_error(boot_err.unwrap_or_default().into());
        state.set_aws_games_disk_gb_error(games_err.unwrap_or_default().into());
        self.sync_has_form_errors(&state);
        ok
    }

    fn validate_windows_inputs(&self, ui: &AppWindow) -> bool {
        let state = ui.global::<AppState>();
        let url_err = if state.get_vm_os_mode_index() == 1 {
            validation::validate_custom_image_url(&state.get_win_dd_image_url())
        } else {
            None
        };
        let ok = url_err.is_none();
        state.set_win_dd_image_url_error(url_err.unwrap_or_default().into());
        self.sync_has_form_errors(&state);
        ok
    }

    fn validate_own_pc_inputs(&self, ui: &AppWindow) -> bool {
        let state = ui.global::<AppState>();
        let host_err = validation::validate_own_host(&state.get_own_host());
        let mac_err = validation::validate_mac_address(&state.get_own_mac());
        let ok = host_err.is_none() && mac_err.is_none();
        state.set_own_host_error(host_err.unwrap_or_default().into());
        state.set_own_mac_error(mac_err.unwrap_or_default().into());
        self.sync_has_form_errors(&state);
        ok
    }

    fn validate_own_mac_input(&self, ui: &AppWindow) -> bool {
        let state = ui.global::<AppState>();
        let err = validation::validate_mac(&state.get_own_mac());
        let ok = err.is_none();
        state.set_own_mac_error(err.unwrap_or_default().into());
        self.sync_has_form_errors(&state);
        ok
    }

    fn machine_settings_from_state(&self, state: &AppState<'_>) -> settings::MachineSettings {
        settings::MachineSettings {
            provider: self.provider,
            vm_os_mode_index: state.get_vm_os_mode_index(),
            win_dd_image_url: state.get_win_dd_image_url().to_string(),
            use_spot: state.get_use_spot(),
            gcp_disk_gb: state.get_gcp_disk_gb().to_string(),
            gcp_games_disk_gb: state.get_gcp_games_disk_gb().to_string(),
            gcp_disk_type_index: state.get_gcp_disk_type_index(),
            gcp_network_tier_index: state.get_gcp_network_tier_index(),
            gcp_gpu_count: Self::format_gpu_count(self.selected_gpu_count),
            aws_disk_gb: state.get_aws_disk_gb().to_string(),
            aws_games_disk_gb: state.get_aws_games_disk_gb().to_string(),
            aws_disk_type_index: state.get_aws_disk_type_index(),
        }
    }

    fn save_machine_settings(&mut self, ui: &AppWindow) {
        let state = ui.global::<AppState>();
        let entries =
            settings::serialize_machine_settings(&self.machine_settings_from_state(&state));
        self.apply_config_entries(&entries);
        self.sync_vm_specs(ui);
        self.sync_cost_estimator(ui);
        self.save_entries(ui, "machine", "Machine settings", entries, false);
    }

    fn reconcile_machine_dirty_flags(&self, ui: &AppWindow) {
        let state = ui.global::<AppState>();
        let matches_config = |k: &str, default: &str, ui_val: &str| -> bool {
            let ui_trim = ui_val.trim();
            match self.config.get(k).map(|s| s.trim()) {
                Some("") => ui_trim.is_empty() || ui_trim == default,
                Some(saved) => ui_trim == saved,
                None => ui_trim == default,
            }
        };
        let config_or_default = |k: &str, default: &'static str| -> &str {
            self.config
                .get(k)
                .map(|s| s.trim())
                .filter(|s| !s.is_empty())
                .unwrap_or(default)
        };

        if state.get_gcp_dirty() {
            let gcp_vws_saved = matches!(
                config_or_default("GCP_VWS_GPU", "0"),
                "1" | "true" | "TRUE" | "yes"
            );
            let gcp_clean = matches_config(
                "GCP_CREDENTIALS_FILE",
                "",
                &state.get_gcp_credentials_file(),
            ) && matches_config("GCP_PROJECT", "", &state.get_gcp_project())
                && matches_config(
                    "GCP_INSTANCE_NAME",
                    "cloudrig-box",
                    &state.get_gcp_instance_name(),
                )
                && matches_config("GCP_CUSTOM_IMAGE", "", &state.get_gcp_custom_image())
                && state.get_gcp_vws_gpu() == gcp_vws_saved
                && state.get_gcp_network_tier_index()
                    == settings::gcp_network_tier_from_env(config_or_default(
                        "GCP_NETWORK_TIER",
                        "STANDARD",
                    ))
                && matches_config("GCP_DISK_GB", "60", &state.get_gcp_disk_gb())
                && matches_config("GCP_GAMES_DISK_GB", "100", &state.get_gcp_games_disk_gb())
                && state.get_gcp_disk_type_index()
                    == settings::gcp_disk_type_from_env(config_or_default(
                        "GCP_DISK_TYPE",
                        "pd-balanced",
                    ));
            if gcp_clean {
                state.set_gcp_dirty(false);
            }
        }

        if state.get_aws_dirty() {
            let aws_clean = matches_config(
                "AWS_INSTANCE_NAME",
                "cloudrig-box",
                &state.get_aws_instance_name(),
            ) && matches_config("AWS_CUSTOM_AMI", "", &state.get_aws_windows_ami())
                && matches_config("AWS_DISK_GB", "80", &state.get_aws_disk_gb())
                && matches_config("AWS_GAMES_DISK_GB", "100", &state.get_aws_games_disk_gb())
                && state.get_aws_disk_type_index()
                    == settings::aws_disk_type_from_env(config_or_default("AWS_DISK_TYPE", "gp3"));
            if aws_clean {
                state.set_aws_dirty(false);
            }
        }

        if state.get_windows_dirty() {
            let windows_clean =
                matches_config("WIN_DD_IMAGE_URL", "", &state.get_win_dd_image_url())
                    && matches_config("WIN_PASSWORD", "", &state.get_win_password())
                    && state.get_vm_os_mode_index()
                        == settings::vm_os_mode_from_env(config_or_default("VM_OS_MODE", "linux"));
            if windows_clean {
                state.set_windows_dirty(false);
            }
        }
    }

    fn validate_streaming_inputs(&self, ui: &AppWindow) -> bool {
        let state = ui.global::<AppState>();
        let ts_err = validation::validate_tailscale_auth_key(&state.get_tailscale_auth_key());
        let res_err = if state.get_game_res_index() == 7 {
            validation::validate_game_res(&state.get_game_res())
        } else {
            None
        };
        let fps_err = if state.get_game_fps_index() == 6 {
            validation::validate_game_fps(&state.get_game_fps())
        } else {
            None
        };
        let bitrate_err = if state.get_game_bitrate_index() == 9 {
            validation::validate_game_bitrate_kbps(&state.get_game_bitrate_kbps())
        } else {
            None
        };
        let ok =
            ts_err.is_none() && res_err.is_none() && fps_err.is_none() && bitrate_err.is_none();
        state.set_tailscale_auth_key_error(ts_err.unwrap_or_default().into());
        state.set_game_res_error(res_err.unwrap_or_default().into());
        state.set_game_fps_error(fps_err.unwrap_or_default().into());
        state.set_game_bitrate_kbps_error(bitrate_err.unwrap_or_default().into());
        self.sync_has_form_errors(&state);
        ok
    }

    fn validate_all_inputs(&self, ui: &AppWindow) -> bool {
        let provider_ok = match self.provider {
            Provider::Gcp => self.validate_gcp_inputs(ui),
            Provider::Aws => self.validate_aws_inputs(ui),
        };
        let win_ok = self.validate_windows_inputs(ui);
        let own_ok = self.validate_own_pc_inputs(ui);
        let stream_ok = self.validate_streaming_inputs(ui);
        let safety_ok = self.validate_safety_inputs(ui);
        provider_ok && win_ok && own_ok && stream_ok && safety_ok
    }

    fn reject_invalid_save(&mut self, ui: &AppWindow, msg: &str) {
        let state = ui.global::<AppState>();
        state.set_banner_ok(false);
        state.set_banner_text(msg.into());
        self.show_toast(ui, false, msg);
    }
    fn validate_safety_inputs(&self, ui: &AppWindow) -> bool {
        let state = ui.global::<AppState>();
        let idle_err = validation::validate_idle_min(&state.get_game_idle_min());
        let max_err = validation::validate_max_session_hours(&state.get_game_max_session_hours());
        let monthly_budget_err =
            validation::validate_budget_usd(&state.get_monthly_budget_usd(), "Monthly budget cap");
        let session_budget_err =
            validation::validate_budget_usd(&state.get_session_budget_usd(), "Session budget cap");
        let alert_pct_err = validation::validate_budget_alert_pct(&state.get_budget_alert_pct());
        let (cron_val, tz_val, is_aws) = match self.provider {
            Provider::Gcp => (
                state.get_gcp_daily_stop_cron().to_string(),
                state.get_gcp_timezone().to_string(),
                false,
            ),
            Provider::Aws => (
                state.get_aws_daily_stop_cron().to_string(),
                state.get_aws_timezone().to_string(),
                true,
            ),
        };
        let cron_err = validation::validate_cron(&cron_val, is_aws);
        let tz_err = validation::validate_timezone(&tz_val);

        let has_errors = idle_err.is_some()
            || max_err.is_some()
            || monthly_budget_err.is_some()
            || session_budget_err.is_some()
            || alert_pct_err.is_some()
            || cron_err.is_some()
            || tz_err.is_some();
        state.set_safety_idle_error(idle_err.unwrap_or_default().into());
        state.set_safety_max_session_error(max_err.unwrap_or_default().into());
        state.set_safety_monthly_budget_error(monthly_budget_err.unwrap_or_default().into());
        state.set_safety_session_budget_error(session_budget_err.unwrap_or_default().into());
        state.set_safety_budget_alert_error(alert_pct_err.unwrap_or_default().into());
        state.set_safety_cron_error(cron_err.unwrap_or_default().into());
        state.set_safety_timezone_error(tz_err.unwrap_or_default().into());
        state.set_safety_has_errors(has_errors);
        self.sync_has_form_errors(&state);
        !has_errors
    }

    fn validate_inactive_provider_schedule(&self, ui: &AppWindow) -> Option<String> {
        let state = ui.global::<AppState>();
        let (provider_label, cron_key, cron_val, tz_key, tz_val, is_aws) = match self.provider {
            Provider::Gcp => (
                "AWS",
                "AWS_DAILY_STOP_CRON",
                state.get_aws_daily_stop_cron().to_string(),
                "AWS_TIMEZONE",
                state.get_aws_timezone().to_string(),
                true,
            ),
            Provider::Aws => (
                "GCP",
                "GCP_DAILY_STOP_CRON",
                state.get_gcp_daily_stop_cron().to_string(),
                "GCP_TIMEZONE",
                state.get_gcp_timezone().to_string(),
                false,
            ),
        };
        if let Some(err) = validation::validate_cron(&cron_val, is_aws) {
            return Some(format!(
                "Fix invalid {provider_label} schedule ({cron_key}): {err}"
            ));
        }
        if let Some(err) = validation::validate_timezone(&tz_val) {
            return Some(format!(
                "Fix invalid {provider_label} schedule ({tz_key}): {err}"
            ));
        }
        None
    }

    fn collect_safety_entries(&self, ui: &AppWindow) -> Vec<(String, String)> {
        let state = ui.global::<AppState>();
        settings::serialize_safety_settings(
            &Self::safety_settings_from_state(&state),
            self.provider == Provider::Gcp,
            self.provider == Provider::Aws,
        )
    }

    fn save_safety_settings(&mut self, ui: &AppWindow) {
        if !self.validate_safety_inputs(ui) {
            let msg = "Fix invalid Safety settings before saving.";
            let state = ui.global::<AppState>();
            state.set_banner_ok(false);
            state.set_banner_text(msg.into());
            self.show_toast(ui, false, msg);
            return;
        }
        let entries = self.collect_safety_entries(ui);
        let has_existing_vm = self.cloud_synced && !self.active_vm_is_missing();
        let state = ui.global::<AppState>();
        if has_existing_vm && self.backend_ok {
            let target = self.active_vm_target();
            self.post_save_action = PostSaveAction::SyncWatchdogLimits;
            state.set_watchdog_syncing(true);
            state.set_watchdog_sync_state("syncing".into());
            state.set_watchdog_sync_message(
                format!("Syncing Layer 2 watchdog limits to {}...", target.name).into(),
            );
        } else {
            state.set_watchdog_syncing(false);
            state.set_watchdog_sync_state("pending-start".into());
            state.set_watchdog_sync_message(
                "Applies on Next Start — No existing VM detected yet; limits will apply automatically on launch.".into(),
            );
        }
        self.sync_budget_progress(ui);
        self.save_entries(ui, "safety", "Safety settings", entries, false);
    }

    fn trigger_watchdog_limits_sync(&mut self, ui: &AppWindow) {
        if !self.validate_safety_inputs(ui) {
            let msg = "Fix invalid Safety settings before syncing watchdog limits.";
            let state = ui.global::<AppState>();
            state.set_banner_ok(false);
            state.set_banner_text(msg.into());
            self.show_toast(ui, false, msg);
            return;
        }
        let state = ui.global::<AppState>();
        if state.get_safety_dirty() {
            self.save_safety_settings(ui);
            return;
        }
        self.sync_watchdog_limits(ui);
    }

    fn sync_watchdog_limits(&mut self, ui: &AppWindow) {
        if !self.backend_ok {
            return;
        }
        let state = ui.global::<AppState>();
        if !self.cloud_synced || self.active_vm_is_missing() {
            state.set_watchdog_syncing(false);
            state.set_watchdog_sync_state("pending-start".into());
            state.set_watchdog_sync_message(
                "Applies on Next Start — No existing VM detected yet; limits will apply automatically on launch.".into(),
            );
            return;
        }
        let target = self.active_vm_target();
        let vm_name = target.name.clone();
        let vm_running = self.active_vm_is_running();
        let mut target_args = Vec::new();
        self.append_target_flags(&mut target_args, &target);

        state.set_watchdog_syncing(true);
        state.set_watchdog_sync_state("syncing".into());
        state.set_watchdog_sync_message(
            format!("Syncing Layer 2 watchdog limits to {vm_name}...").into(),
        );
        backend::sync_watchdog_limits(
            self.tx.clone(),
            self.provider,
            self.provider_generation,
            target_args,
            vm_name,
            vm_running,
        );
    }

    fn arm_daily_stop(&mut self, ui: &AppWindow) {
        if !self.validate_safety_inputs(ui) {
            let msg = "Fix invalid Safety settings before arming the daily stop schedule.";
            let state = ui.global::<AppState>();
            state.set_banner_ok(false);
            state.set_banner_text(msg.into());
            self.show_toast(ui, false, msg);
            return;
        }
        let label = format!("Arm {} Daily Stop", self.provider.short_label());
        if !self.backend_ok {
            self.push_ui_log(
                ui,
                "warn",
                format!("Ignored action '{label}': backend binary is not available."),
            );
            return;
        }
        if self.effective_busy() || self.pending_action.is_some() {
            self.report_blocked_action(ui, &label);
            return;
        }
        let target = self.active_vm_target();
        let mut args = vec![self.provider.as_str().to_string(), "watchdog".into()];
        self.append_target_flags(&mut args, &target);
        let label = if target.name.is_empty() {
            format!("Arm {} Daily Stop", self.provider.short_label())
        } else {
            format!(
                "Arm {} Daily Stop ({})",
                self.provider.short_label(),
                target.name
            )
        };
        let entries = self.collect_safety_entries(ui);
        let state = ui.global::<AppState>();
        let has_unsaved_diff = state.get_safety_dirty()
            || entries
                .iter()
                .any(|(k, v)| self.config.get(k).map(|s| s.trim()) != Some(v.as_str()));

        if has_unsaved_diff {
            state.set_safety_dirty(true);
        }
        self.start_action(ui, args, &label);
    }

    fn save_all_settings(&mut self, ui: &AppWindow) {
        self.save_all_settings_with_action(ui, PostSaveAction::RefreshCloud);
    }

    #[cfg(test)]
    fn save_all_settings_with_refresh(&mut self, ui: &AppWindow, refresh_cloud: bool) {
        let post_action = if refresh_cloud {
            PostSaveAction::RefreshCloud
        } else {
            PostSaveAction::None
        };
        self.save_all_settings_with_action(ui, post_action);
    }

    fn save_all_settings_with_action(&mut self, ui: &AppWindow, post_action: PostSaveAction) {
        if !self.validate_all_inputs(ui) {
            self.pending_nav = None;
            self.reject_invalid_save(ui, "Fix invalid settings before saving.");
            return;
        }
        if !self.validate_own_mac_input(ui) {
            let err = ui.global::<AppState>().get_own_mac_error().to_string();
            let msg = format!("Invalid Wake-on-LAN MAC: {err}");
            let state = ui.global::<AppState>();
            state.set_banner_ok(false);
            state.set_banner_text(msg.clone().into());
            self.show_toast(ui, false, msg.clone());
            self.push_ui_log(ui, "warn", msg);
            return;
        }
        if let Some(msg) = self.validate_inactive_provider_schedule(ui) {
            let state = ui.global::<AppState>();
            state.set_banner_ok(false);
            state.set_banner_text(msg.clone().into());
            self.show_toast(ui, false, msg);
            return;
        }
        let state = ui.global::<AppState>();
        let clean_gh = updater::sanitize_token(&state.get_github_token());
        let all = settings::AllSettings {
            provider: self.provider,
            gcp: Self::gcp_settings_from_state(&state),
            gcp_gpu_count: Self::format_gpu_count(self.selected_gpu_count),
            aws: Self::aws_settings_from_state(&state),
            use_spot: state.get_use_spot(),
            vm_os_mode_index: state.get_vm_os_mode_index(),
            windows: Self::windows_settings_from_state(&state),
            own_pc: Self::own_pc_settings_from_state(&state),
            streaming: Self::streaming_settings_from_state(&state),
            safety: Self::safety_settings_from_state(&state),
            github_token: clean_gh,
            ui_toast_timeout_sec: self.toast_timer.timeout_secs().to_string(),
            ui_text_scale: settings::format_text_scale(state.get_text_scale()),
        };
        let entries = settings::serialize_all_settings(&all);
        if self.backend_ok && !entries.is_empty() {
            self.post_save_action = post_action;
        }
        let refresh_cloud = matches!(post_action, PostSaveAction::RefreshCloud);
        self.save_entries(ui, "all", "All settings", entries, refresh_cloud);
    }

    fn push_config_to_ui(&self, ui: &AppWindow) {
        let state = ui.global::<AppState>();
        state.set_provider_index(self.provider.to_index());
        state.set_provider_short(self.provider.short_label().into());
        let dirty = DirtySections::from_state(&state);
        let get = |k: &str, default: &str| -> String {
            self.config
                .get(k)
                .map(|s| s.trim().to_string())
                .filter(|s| !s.is_empty())
                .unwrap_or_else(|| default.to_string())
        };

        if !dirty.gcp {
            state.set_gcp_credentials_file(get("GCP_CREDENTIALS_FILE", "").into());
            state.set_gcp_project(get("GCP_PROJECT", "").into());
            state.set_gcp_instance_name(get("GCP_INSTANCE_NAME", "cloudrig-box").into());
            state.set_gcp_network_tier_index(settings::gcp_network_tier_from_env(&get(
                "GCP_NETWORK_TIER",
                "STANDARD",
            )));
            state.set_gcp_custom_image(get("GCP_CUSTOM_IMAGE", "").into());
            state.set_gcp_vws_gpu(matches!(
                get("GCP_VWS_GPU", "0").as_str(),
                "1" | "true" | "TRUE" | "yes"
            ));
            if self.provider == Provider::Gcp {
                let gpu_cnt = Self::parse_gpu_count(&get("GCP_GPU_COUNT", "1"));
                let cnt_idx = self
                    .gpu_count_options
                    .iter()
                    .position(|o| Self::gpu_count_eq(Self::parse_gpu_count(o), gpu_cnt))
                    .unwrap_or(0) as i32;
                state.set_selected_gpu_count_index(cnt_idx);
            }
            state.set_gcp_disk_gb(get("GCP_DISK_GB", "60").into());
            state.set_gcp_games_disk_gb(get("GCP_GAMES_DISK_GB", "100").into());
            state.set_gcp_disk_type_index(settings::gcp_disk_type_from_env(&get(
                "GCP_DISK_TYPE",
                "pd-balanced",
            )));
        }

        if !dirty.aws {
            state.set_aws_instance_name(get("AWS_INSTANCE_NAME", "cloudrig-box").into());
            state.set_aws_windows_ami(get("AWS_CUSTOM_AMI", "").into());
            state.set_aws_disk_gb(get("AWS_DISK_GB", "80").into());
            state.set_aws_games_disk_gb(get("AWS_GAMES_DISK_GB", "100").into());
            state.set_aws_disk_type_index(settings::aws_disk_type_from_env(&get(
                "AWS_DISK_TYPE",
                "gp3",
            )));
        }

        let active_provider_dirty = match self.provider {
            Provider::Gcp => dirty.gcp,
            Provider::Aws => dirty.aws,
        };
        if !active_provider_dirty {
            state.set_use_spot(self.is_spot_enabled());
        }

        if !dirty.windows {
            state.set_vm_os_mode_index(settings::vm_os_mode_from_env(&get("VM_OS_MODE", "linux")));
            state.set_win_dd_image_url(get("WIN_DD_IMAGE_URL", "").into());
            state.set_win_password(get("WIN_PASSWORD", "").into());
        }

        if !dirty.own {
            state.set_own_host(get("OWN_HOST", "").into());
            state.set_own_mac(get("OWN_MAC", "").into());
            state.set_own_mac_error(SharedString::default());
        }

        let saved_ts_key = get("TAILSCALE_AUTH_KEY", "");
        state.set_saved_tailscale_auth_key(saved_ts_key.clone().into());
        if !dirty.streaming {
            state.set_tailscale_auth_key(saved_ts_key.into());
            state.set_tailscale_hostname(get("TAILSCALE_HOSTNAME", "cloudrig-box").into());
            state.set_sunshine_user(get("SUNSHINE_USER", "cloudrig").into());
            state.set_sunshine_pass(get("SUNSHINE_PASS", "").into());
            let res_val = get("GAME_RES", "1920x1080");
            state.set_game_res(res_val.clone().into());
            state.set_game_res_index(Self::res_index_from_value(&res_val));
            let fps_val = get("GAME_FPS", "60");
            state.set_game_fps(fps_val.clone().into());
            state.set_game_fps_index(Self::fps_index_from_value(&fps_val));
            let br_val = get("GAME_BITRATE_KBPS", "20000");
            state.set_game_bitrate_kbps(br_val.clone().into());
            state.set_game_bitrate_index(Self::bitrate_index_from_value(&br_val));
            let br_mbps: f64 = br_val.parse::<f64>().unwrap_or(20000.0) / 1000.0;
            state.set_game_bitrate_mbps_label(format!("{br_mbps:.1} Mbps").into());

            state.set_display_mode_index(settings::game_display_mode_from_env(&get(
                "GAME_DISPLAY_MODE",
                "fullscreen",
            )));
            state.set_video_codec_index(settings::game_video_codec_from_env(&get(
                "GAME_VIDEO_CODEC",
                "auto",
            )));
            state.set_game_perf_overlay(matches!(
                get("GAME_PERF_OVERLAY", "0").as_str(),
                "1" | "true" | "TRUE" | "yes"
            ));
        }

        if !dirty.safety {
            state.set_auto_stop_on_exit(!matches!(
                get("GAME_AUTO_STOP_ON_EXIT", "1").as_str(),
                "0" | "false" | "FALSE" | "no"
            ));
            state.set_game_idle_min(get("GAME_IDLE_MIN", "15").into());
            state.set_game_max_session_hours(get("GAME_MAX_SESSION_HOURS", "6").into());
            state.set_monthly_budget_usd(get("MONTHLY_BUDGET_USD", "0").into());
            state.set_session_budget_usd(get("SESSION_BUDGET_USD", "0").into());
            state.set_budget_alert_pct(get("BUDGET_ALERT_PCT", "80").into());
            state.set_gcp_daily_stop_cron(get("GCP_DAILY_STOP_CRON", "0 4 * * *").into());
            state.set_gcp_timezone(get("GCP_TIMEZONE", "Asia/Kuala_Lumpur").into());
            state.set_aws_daily_stop_cron(get("AWS_DAILY_STOP_CRON", "0 4 * * *").into());
            state.set_aws_timezone(get("AWS_TIMEZONE", "Asia/Kuala_Lumpur").into());
            self.sync_safety_schedule_controls(ui);
            self.sync_budget_progress(ui);
        }
        if !state.get_github_dirty() {
            let gh = updater::sanitize_token(&get("GITHUB_TOKEN", ""));
            if !gh.is_empty() {
                state.set_github_token(gh.into());
            } else if self.config.contains_key("GITHUB_TOKEN") {
                state.set_github_token(SharedString::default());
            } else {
                state.set_github_token(updater::read_github_token().into());
            }
        }
        let toast_secs = parse_toast_timeout_secs(&get("UI_TOAST_TIMEOUT_SEC", "4"));
        state.set_toast_timeout_index(toast_timeout_index_from_secs(toast_secs));
        let text_scale = settings::parse_text_scale(&get("UI_TEXT_SCALE", "1.0"));
        state.set_text_scale(text_scale);
        state.set_text_scale_index(settings::text_scale_index_from_scale(text_scale));
    }

    fn fx_rate(&self) -> f64 {
        if let Some(d) = &self.gcp_disc {
            if d.usd_to_myr > 0.5 {
                return d.usd_to_myr;
            }
        }
        if let Some(d) = &self.aws_disc {
            if d.usd_to_myr > 0.5 {
                return d.usd_to_myr;
            }
        }
        if let Some(s) = &self.aws_spend {
            if s.fx_rate > 0.5 {
                return s.fx_rate;
            }
        }
        if let Some(s) = &self.gcp_spend {
            if s.fx_rate > 0.5 {
                return s.fx_rate;
            }
        }
        DEFAULT_FX_RATE
    }

    fn fx_is_fallback(&self) -> bool {
        if let Some(d) = &self.gcp_disc {
            if d.usd_to_myr > 0.5 {
                return d.fx_fallback;
            }
        }
        if let Some(d) = &self.aws_disc {
            if d.usd_to_myr > 0.5 {
                return d.fx_fallback;
            }
        }
        if let Some(s) = &self.aws_spend {
            if s.fx_rate > 0.5 {
                return s.fx_fallback;
            }
        }
        if let Some(s) = &self.gcp_spend {
            if s.fx_rate > 0.5 {
                return s.fx_fallback;
            }
        }
        false
    }

    fn format_money(&self, usd: f64) -> String {
        format_money_value(self.currency, self.fx_rate(), usd)
    }

    fn format_total_money(&self, usd: f64) -> String {
        format_total_money_value(self.currency, self.fx_rate(), usd, None)
    }

    fn format_total_with_myr(&self, usd: f64, myr_override: Option<f64>) -> String {
        format_total_money_value(self.currency, self.fx_rate(), usd, myr_override)
    }

    fn format_gb_rate(&self, usd_per_gb: f64) -> String {
        format_gb_rate_value(self.currency, self.fx_rate(), usd_per_gb)
    }

    fn format_rate(&self, usd_per_hr: f64) -> String {
        if usd_per_hr <= 0.0 {
            return "—".into();
        }
        match self.currency {
            Currency::Myr => format!("RM {:.2}/hr", usd_per_hr * self.fx_rate()),
            Currency::Usd => format!("${:.3}/hr", usd_per_hr),
        }
    }

    fn sync_disk_type_options(&self, ui: &AppWindow) {
        let fx = self.fx_rate();
        let gcp_opts: Vec<SharedString> = gcp_disk_type_options_for(self.currency, fx)
            .into_iter()
            .map(SharedString::from)
            .collect();
        let aws_opts: Vec<SharedString> = aws_disk_type_options_for(self.currency, fx)
            .into_iter()
            .map(SharedString::from)
            .collect();
        let state = ui.global::<AppState>();
        state.set_gcp_disk_type_options(ModelRc::new(VecModel::from(gcp_opts)));
        state.set_aws_disk_type_options(ModelRc::new(VecModel::from(aws_opts)));
    }

    fn vm_is_missing(&self) -> bool {
        let s = self.status.state.to_ascii_uppercase();
        !self.status.exists
            || s.is_empty()
            || s == "NOT_FOUND"
            || s == "NOT_CREATED"
            || s == "UNKNOWN"
    }

    fn configured_vm_name(&self) -> String {
        let key = match self.provider {
            Provider::Gcp => "GCP_INSTANCE_NAME",
            Provider::Aws => "AWS_INSTANCE_NAME",
        };
        self.config
            .get(key)
            .map(|s| s.trim())
            .filter(|s| !s.is_empty())
            .unwrap_or("cloudrig-box")
            .to_string()
    }

    fn active_vm_target(&self) -> ActiveVmTarget {
        if let Some(sel_name) = self.selected_vm_name.as_deref() {
            let found = match self.provider {
                Provider::Gcp => self
                    .gcp_disc
                    .as_ref()
                    .and_then(|d| d.instances.iter().find(|v| v.name == sel_name))
                    .cloned(),
                Provider::Aws => self
                    .aws_disc
                    .as_ref()
                    .and_then(|d| d.instances.iter().find(|v| v.name == sel_name))
                    .cloned(),
            };
            if let Some(vm) = found {
                let location = match self.provider {
                    Provider::Gcp => vm.zone.clone(),
                    Provider::Aws => {
                        if !vm.zone.is_empty() {
                            vm.zone.clone()
                        } else {
                            self.config
                                .get("AWS_REGION")
                                .map(|s| s.trim())
                                .unwrap_or("")
                                .to_string()
                        }
                    }
                };
                return ActiveVmTarget {
                    name: vm.name.clone(),
                    location,
                    instance_id: vm.instance_id.clone(),
                    is_selected: true,
                    discovered: Some(vm),
                };
            }
        }

        let default_name = if !self.status.name.is_empty() {
            self.status.name.clone()
        } else {
            self.configured_vm_name()
        };
        match self.provider {
            Provider::Gcp => {
                let location = if !self.status.zone.is_empty() {
                    self.status.zone.clone()
                } else {
                    self.config
                        .get("GCP_ZONE")
                        .map(|s| s.trim())
                        .filter(|s| !s.is_empty() && !s.eq_ignore_ascii_case("any"))
                        .unwrap_or("")
                        .to_string()
                };
                let discovered = self
                    .gcp_disc
                    .as_ref()
                    .and_then(|d| d.instances.iter().find(|v| v.name == default_name).cloned());
                ActiveVmTarget {
                    name: default_name,
                    location,
                    instance_id: String::new(),
                    is_selected: false,
                    discovered,
                }
            }
            Provider::Aws => {
                let location = if !self.status.region.is_empty() {
                    self.status.region.clone()
                } else {
                    self.config
                        .get("AWS_REGION")
                        .map(|s| s.trim())
                        .unwrap_or("")
                        .to_string()
                };
                let discovered = self
                    .aws_disc
                    .as_ref()
                    .and_then(|d| d.instances.iter().find(|v| v.name == default_name).cloned());
                let instance_id = if !self.status.instance_id.is_empty() {
                    self.status.instance_id.clone()
                } else {
                    discovered
                        .as_ref()
                        .map(|v| v.instance_id.clone())
                        .unwrap_or_default()
                };
                ActiveVmTarget {
                    name: default_name,
                    location,
                    instance_id,
                    is_selected: false,
                    discovered,
                }
            }
        }
    }

    fn active_vm_is_missing(&self) -> bool {
        let target = self.active_vm_target();
        if target.is_selected {
            if let Some(vm) = &target.discovered {
                let s = vm.status.to_ascii_uppercase();
                return s.is_empty() || s == "NOT_FOUND" || s == "NOT_CREATED" || s == "UNKNOWN";
            }
        }
        self.vm_is_missing()
    }

    fn active_vm_is_running(&self) -> bool {
        let target = self.active_vm_target();
        if target.is_selected {
            if let Some(vm) = &target.discovered {
                return vm.status.eq_ignore_ascii_case("RUNNING");
            }
        }
        self.status.state.eq_ignore_ascii_case("RUNNING")
    }

    fn update_running_since_for_active_target(&mut self, ui: &AppWindow) {
        if self.active_vm_is_running() {
            let target = self.active_vm_target();
            let matches_default_status = !target.is_selected
                || (!self.status.name.is_empty() && target.name == self.status.name)
                || target.name == self.configured_vm_name();
            let parsed_unix = if matches_default_status {
                parse_rfc3339_to_unix_secs(&self.status.last_start_time)
            } else {
                None
            };
            if self.running_started_unix != parsed_unix {
                self.running_started_unix = parsed_unix;
                self.last_rendered_session_sec = None;
            }
            if self.running_since.is_none() {
                self.running_since = Some(Instant::now());
                self.last_rendered_session_sec = None;
            }
            self.start_session_timer(ui);
        } else {
            self.stop_session_timer();
        }
    }

    fn active_target_hourly_usd(&self) -> f64 {
        let target = self.active_vm_target();
        if target.is_selected {
            if let Some(vm) = &target.discovered {
                return self.estimate_vm_hourly_usd(
                    &vm.machine_type,
                    &vm.gpu_type,
                    vm.gpu_count as f64,
                    vm.spot,
                );
            }
        }
        self.live_vm_hourly_usd()
    }

    fn build_pair_args(&self, pin: &str, target: &ActiveVmTarget) -> Vec<String> {
        let mut args = vec![
            "pair".into(),
            pin.to_string(),
            "--provider".into(),
            self.provider.as_str().into(),
        ];
        self.append_target_flags(&mut args, target);
        args
    }

    fn append_target_flags(&self, args: &mut Vec<String>, target: &ActiveVmTarget) {
        match self.provider {
            Provider::Gcp => {
                if !target.name.is_empty() {
                    args.push("--name".into());
                    args.push(target.name.clone());
                }
                if !target.location.is_empty() {
                    args.push("--zone".into());
                    args.push(target.location.clone());
                }
            }
            Provider::Aws => {
                if !target.instance_id.is_empty() {
                    args.push("--instance-id".into());
                    args.push(target.instance_id.clone());
                }
            }
        }
    }

    fn is_spot_enabled(&self) -> bool {
        settings::is_spot_enabled(self.provider, &self.config)
    }

    fn sync_safety_schedule_controls(&self, ui: &AppWindow) {
        let state = ui.global::<AppState>();
        let (cron_val, tz_val) = match self.provider {
            Provider::Gcp => (
                state.get_gcp_daily_stop_cron().to_string(),
                state.get_gcp_timezone().to_string(),
            ),
            Provider::Aws => (
                state.get_aws_daily_stop_cron().to_string(),
                state.get_aws_timezone().to_string(),
            ),
        };
        if let Some(hour) = parse_standard_daily_hour(&cron_val) {
            state.set_use_custom_cron(false);
            state.set_daily_stop_time_index(hour);
        } else {
            state.set_use_custom_cron(true);
        }
        state.set_daily_stop_timezone_index(timezone_index_from_iana(&tz_val));
        self.sync_safety_schedule_preview(ui);
        self.validate_safety_inputs(ui);
    }

    fn sync_safety_schedule_preview(&self, ui: &AppWindow) {
        let state = ui.global::<AppState>();
        let (cron, tz, is_aws) = match self.provider {
            Provider::Gcp => (
                state.get_gcp_daily_stop_cron().to_string(),
                state.get_gcp_timezone().to_string(),
                false,
            ),
            Provider::Aws => (
                state.get_aws_daily_stop_cron().to_string(),
                state.get_aws_timezone().to_string(),
                true,
            ),
        };
        let preview =
            format_schedule_preview_for_provider(&cron, &tz, self.provider.short_label(), is_aws);
        state.set_schedule_preview(preview.into());
    }

    fn disk_rate_and_label(&self, ui: &AppWindow) -> (f64, &'static str) {
        let state = ui.global::<AppState>();
        let idx = match self.provider {
            Provider::Gcp => state.get_gcp_disk_type_index(),
            Provider::Aws => state.get_aws_disk_type_index(),
        };
        let (rate, _) = settings::disk_rate_and_label(self.provider, idx);
        (rate, settings::disk_display_label(self.provider, idx))
    }

    fn estimate_vm_hourly_usd(
        &self,
        machine_type: &str,
        gpu_type: &str,
        gpu_count: f64,
        spot: bool,
    ) -> f64 {
        estimate_vm_hourly_usd(
            self.provider,
            self.gcp_disc.as_ref(),
            self.aws_disc.as_ref(),
            machine_type,
            gpu_type,
            gpu_count,
            spot,
        )
    }

    fn live_vm_hourly_usd(&self) -> f64 {
        if self.status.exists && self.status.est_hourly_usd > 0.0 {
            return self.status.est_hourly_usd;
        }
        self.draft_configured_hourly_usd()
    }

    fn draft_configured_hourly_usd(&self) -> f64 {
        let spot = self.is_spot_enabled();
        match self.provider {
            Provider::Gcp => {
                let mt = self
                    .config
                    .get("GCP_MACHINE_TYPE")
                    .map(|s| s.as_str())
                    .unwrap_or("");
                if mt.is_empty() {
                    return 0.0;
                }
                let gpu = self
                    .config
                    .get("GCP_GPU_TYPE")
                    .map(|s| s.as_str())
                    .unwrap_or("");
                if state::is_built_in_gpu_machine_type(mt) {
                    self.estimate_vm_hourly_usd(mt, gpu, self.selected_gpu_count, spot)
                } else if let Some(p) = self.gcp_disc.as_ref().and_then(|d| {
                    d.presets
                        .iter()
                        .find(|p| p.machine_type == mt && (gpu.is_empty() || p.gpu_type == gpu))
                        .or_else(|| d.presets.iter().find(|p| p.machine_type == mt))
                }) {
                    let (spot_usd, ondemand_usd) =
                        self.attachable_preset_prices(p, self.selected_gpu_count);
                    if spot {
                        spot_usd
                    } else {
                        ondemand_usd
                    }
                } else {
                    0.0
                }
            }
            Provider::Aws => {
                let mt = self
                    .config
                    .get("AWS_INSTANCE_TYPE")
                    .map(|s| s.as_str())
                    .unwrap_or("");
                if mt.is_empty() {
                    return 0.0;
                }
                self.estimate_vm_hourly_usd(mt, "", 1.0, spot)
            }
        }
    }

    fn sync_hero_metrics(&mut self, ui: &AppWindow) {
        let state = ui.global::<AppState>();
        let target = self.active_vm_target();
        state.set_provider_short(self.provider.short_label().into());
        state.set_active_target_name(target.name.clone().into());
        state.set_active_target_location(target.location.clone().into());
        state.set_active_target_instance_id(target.instance_id.clone().into());
        state.set_active_target_source(
            if target.is_selected {
                "Selected VM"
            } else {
                ".env default"
            }
            .into(),
        );
        state.set_active_target_is_selected(target.is_selected);

        if !self.cloud_synced || self.cloud_syncing {
            state.set_vm_state("SYNCING".into());
            state.set_vm_running(false);
            state.set_vm_missing(true);
            state.set_vm_location("Syncing...".into());
            state.set_vm_shape("—".into());
            state.set_vm_spot_rate("—".into());
            state.set_vm_public_ip(SharedString::default());
            state.set_vm_tailscale_ip(SharedString::default());
            state.set_sunshine_ready(false);
            self.sync_session_timer(ui, true);
            return;
        }

        let status_matches_target = self.status_target_generation == Some(self.target_generation);

        if target.is_selected {
            if let Some(vm) = &target.discovered {
                let raw_state = if status_matches_target && !self.status.state.is_empty() {
                    self.status.state.as_str()
                } else if vm.status.is_empty() {
                    "UNKNOWN"
                } else {
                    vm.status.as_str()
                };
                let running = raw_state.eq_ignore_ascii_case("RUNNING");
                state.set_vm_state(raw_state.to_ascii_uppercase().into());
                state.set_vm_running(running);
                state.set_vm_missing(self.active_vm_is_missing());

                let loc_pretty = match self.provider {
                    Provider::Gcp => {
                        if !vm.zone.is_empty() {
                            gcp_zone_label(&vm.zone)
                        } else {
                            "—".into()
                        }
                    }
                    Provider::Aws => {
                        if !target.location.is_empty() {
                            aws_region_label(&target.location)
                        } else {
                            "—".into()
                        }
                    }
                };
                state.set_vm_location(loc_pretty.into());
                state.set_vm_shape(vm.machine_type.clone().into());
                let hr_usd = self.estimate_vm_hourly_usd(
                    &vm.machine_type,
                    &vm.gpu_type,
                    vm.gpu_count as f64,
                    vm.spot,
                );
                state.set_vm_spot_rate(self.format_rate(hr_usd).into());
                let public_ip = if status_matches_target && !self.status.external_ip.is_empty() {
                    self.status.external_ip.clone()
                } else {
                    vm.external_ip.clone()
                };
                state.set_vm_public_ip(public_ip.into());
                if status_matches_target {
                    state.set_vm_tailscale_ip(self.status.tailscale_ip.clone().into());
                    state.set_sunshine_ready(running && self.status.sunshine_ready);
                } else {
                    state.set_vm_tailscale_ip(SharedString::default());
                    state.set_sunshine_ready(false);
                }
                self.sync_session_timer(ui, true);
                return;
            }
        }

        let raw_state = if self.status.state.is_empty() {
            if !state.get_cloud_auth_ready() {
                "SETUP NEEDED"
            } else {
                "NOT CREATED"
            }
        } else {
            self.status.state.as_str()
        };
        let running = raw_state.eq_ignore_ascii_case("RUNNING");
        state.set_vm_state(raw_state.to_ascii_uppercase().into());
        state.set_vm_running(running);
        state.set_vm_missing(self.vm_is_missing());

        let loc_pretty = match self.provider {
            Provider::Gcp => {
                if !self.status.zone.is_empty() {
                    gcp_zone_label(&self.status.zone)
                } else {
                    let cfg_zone = self.config.get("GCP_ZONE").map(|s| s.trim()).unwrap_or("");
                    if !cfg_zone.is_empty() && !cfg_zone.eq_ignore_ascii_case("any") {
                        gcp_zone_label(cfg_zone)
                    } else {
                        let cfg_region = self
                            .config
                            .get("GCP_REGION")
                            .map(|s| s.trim())
                            .unwrap_or("");
                        if !cfg_region.is_empty() {
                            format!("{} — Any zone", gcp_region_label(cfg_region))
                        } else {
                            "Sync required".into()
                        }
                    }
                }
            }
            Provider::Aws => {
                let code = if !self.status.region.is_empty() {
                    self.status.region.as_str()
                } else {
                    self.config
                        .get("AWS_REGION")
                        .map(|s| s.trim())
                        .unwrap_or("")
                };
                if code.is_empty() {
                    "Sync required".into()
                } else {
                    aws_region_label(code)
                }
            }
        };
        state.set_vm_location(loc_pretty.into());

        let shape = if !self.status.machine_type.is_empty() {
            self.status.machine_type.clone()
        } else {
            match self.provider {
                Provider::Gcp => self
                    .config
                    .get("GCP_MACHINE_TYPE")
                    .cloned()
                    .unwrap_or_else(|| "n1-standard-4".into()),
                Provider::Aws => self
                    .config
                    .get("AWS_INSTANCE_TYPE")
                    .cloned()
                    .unwrap_or_else(|| "g4dn.xlarge".into()),
            }
        };
        state.set_vm_shape(shape.into());
        state.set_vm_spot_rate(self.format_rate(self.live_vm_hourly_usd()).into());
        state.set_vm_public_ip(self.status.external_ip.clone().into());
        if status_matches_target {
            state.set_vm_tailscale_ip(self.status.tailscale_ip.clone().into());
            state.set_sunshine_ready(running && self.status.sunshine_ready);
        } else {
            state.set_vm_tailscale_ip(SharedString::default());
            state.set_sunshine_ready(false);
        }
        self.sync_session_timer(ui, true);
    }

    fn max_session_hours(&self) -> u64 {
        self.config
            .get("GAME_MAX_SESSION_HOURS")
            .map(|s| s.trim())
            .filter(|s| !s.is_empty())
            .and_then(|s| s.parse::<u64>().ok())
            .unwrap_or(6)
    }

    fn session_remaining_and_level(&self, elapsed_secs: u64) -> (Option<u64>, SessionWarningLevel) {
        let max_hours = self.max_session_hours();
        if max_hours == 0 {
            return (None, SessionWarningLevel::None);
        }
        let limit_secs = max_hours.saturating_mul(3600);
        let remaining_secs = limit_secs.saturating_sub(elapsed_secs);
        let level = if remaining_secs <= SESSION_WARN_2M_SECS {
            SessionWarningLevel::Crit2m
        } else if remaining_secs <= SESSION_WARN_10M_SECS {
            SessionWarningLevel::Warn10m
        } else {
            SessionWarningLevel::None
        };
        (Some(remaining_secs), level)
    }

    fn format_session_timer_text_at(
        &mut self,
        now: Instant,
        now_unix: Option<i64>,
        force: bool,
    ) -> Option<String> {
        let elapsed_secs = if let Some(start_unix) = self.running_started_unix {
            let current_unix = now_unix.unwrap_or(start_unix);
            Some(current_unix.saturating_sub(start_unix).max(0) as u64)
        } else {
            self.running_since
                .map(|started| now.saturating_duration_since(started).as_secs())
        };

        if let Some(secs) = elapsed_secs {
            if !force && self.last_rendered_session_sec == Some(secs) {
                return None;
            }
            self.last_rendered_session_sec = Some(secs);
            let (remaining_opt, level) = self.session_remaining_and_level(secs);
            self.session_warning_level = level;
            let usd = (secs as f64 / 3600.0) * self.active_target_hourly_usd();
            if level == SessionWarningLevel::None {
                self.session_warning_toast_level = SessionWarningLevel::None;
                self.session_warning_dismissed = false;
                let hrs = secs / 3600;
                let mins = (secs % 3600) / 60;
                let rem = secs % 60;
                Some(format!(
                    "{hrs:02}:{mins:02}:{rem:02} ({})",
                    self.format_money(usd)
                ))
            } else {
                let remaining_secs = remaining_opt.unwrap_or(0);
                let rem_m = remaining_secs / 60;
                let rem_s = remaining_secs % 60;
                Some(format!(
                    "{rem_m:02}:{rem_s:02} left ({})",
                    self.format_money(usd)
                ))
            }
        } else {
            self.last_rendered_session_sec = None;
            self.session_warning_level = SessionWarningLevel::None;
            self.session_warning_toast_level = SessionWarningLevel::None;
            self.session_warning_dismissed = false;
            Some(format!("Idle ({})", self.format_money(0.0)))
        }
    }

    fn sync_session_timer(&mut self, ui: &AppWindow, force: bool) {
        let now_unix = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .ok()
            .map(|d| d.as_secs() as i64);
        self.sync_session_timer_at(ui, Instant::now(), now_unix, force);
    }

    fn sync_session_timer_at(
        &mut self,
        ui: &AppWindow,
        now: Instant,
        now_unix: Option<i64>,
        force: bool,
    ) {
        let state = ui.global::<AppState>();
        if !self.cloud_synced || self.cloud_syncing {
            self.last_rendered_session_sec = None;
            self.session_warning_level = SessionWarningLevel::None;
            self.session_warning_toast_level = SessionWarningLevel::None;
            self.session_warning_dismissed = false;
            state.set_vm_session_timer(format!("Idle ({})", self.format_money(0.0)).into());
            state.set_vm_session_timer_subtext(SharedString::default());
            state.set_session_warning_level(0);
            state.set_session_warning_text(SharedString::default());
            state.set_session_warning_dismissed(false);
            return;
        }
        if let Some(text) = self.format_session_timer_text_at(now, now_unix, force) {
            state.set_vm_session_timer(text.into());
            if self.session_warning_level == SessionWarningLevel::None {
                state.set_vm_session_timer_subtext(SharedString::default());
                state.set_session_warning_level(0);
                state.set_session_warning_text(SharedString::default());
                state.set_session_warning_dismissed(false);
            } else {
                let secs = self.last_rendered_session_sec.unwrap_or(0);
                let hrs = secs / 3600;
                let mins = (secs % 3600) / 60;
                let rem = secs % 60;
                state.set_vm_session_timer_subtext(
                    format!("Elapsed {hrs:02}:{mins:02}:{rem:02}").into(),
                );

                let (remaining_opt, _) = self.session_remaining_and_level(secs);
                let remaining_secs = remaining_opt.unwrap_or(0);
                let max_hours = self.max_session_hours();
                let banner_msg = if remaining_secs == 0 {
                    format!(
                        "Max session cap ({max_hours}h) reached. The in-VM watchdog is scheduling a 2-minute shutdown — save your game now!"
                    )
                } else {
                    let rem_m = remaining_secs / 60;
                    let rem_s = remaining_secs % 60;
                    if self.session_warning_level == SessionWarningLevel::Crit2m {
                        format!(
                            "Session cap ({max_hours}h) in {rem_m:02}:{rem_s:02} — save your game now before the VM shuts down!"
                        )
                    } else {
                        format!(
                            "Session cap ({max_hours}h) in {rem_m:02}:{rem_s:02} — finish your match and save your game soon."
                        )
                    }
                };

                if self.session_warning_level > self.session_warning_toast_level {
                    self.session_warning_toast_level = self.session_warning_level;
                    self.session_warning_dismissed = false;
                    let toast_msg = if self.session_warning_level == SessionWarningLevel::Crit2m {
                        format!("Session cap ({max_hours}h) in <= 2 min — save your game now!")
                    } else {
                        format!("Session cap ({max_hours}h) in <= 10 min — save your game soon.")
                    };
                    self.show_toast(ui, false, toast_msg);
                }

                state.set_session_warning_level(self.session_warning_level as i32);
                state.set_session_warning_text(banner_msg.into());
                state.set_session_warning_dismissed(self.session_warning_dismissed);
            }
        }
        if let Some(secs) = self.last_rendered_session_sec {
            let session_usd = (secs as f64 / 3600.0) * self.active_target_hourly_usd();
            self.enforce_session_budget(ui, session_usd);
        }
    }

    fn enforce_session_budget(&mut self, ui: &AppWindow, session_usd: f64) {
        let session_cap = self.session_budget_usd();
        if session_cap <= 0.0 || session_usd <= 0.0 {
            return;
        }
        let alert_pct = self.budget_alert_pct();
        if !self.session_budget_alert_shown
            && alert_pct > 0.0
            && (session_usd / session_cap) * 100.0 >= alert_pct
            && session_usd < session_cap
        {
            self.session_budget_alert_shown = true;
            let warn = format!(
                "Session budget alert: {} / {} ({:.0}% of session cap).",
                self.format_money(session_usd),
                self.format_money(session_cap),
                (session_usd / session_cap) * 100.0
            );
            self.show_toast(ui, false, warn.clone());
            self.push_ui_log(ui, "warn", warn);
        }
        if !self.session_budget_stop_triggered && session_usd >= session_cap {
            self.session_budget_stop_triggered = true;
            let target = self.active_vm_target();
            let reason = format!(
                "Session budget cap reached ({} / {}) — triggering automated VM stop for {}.",
                self.format_money(session_usd),
                self.format_money(session_cap),
                target.name
            );
            let state = ui.global::<AppState>();
            state.set_banner_ok(false);
            state.set_banner_text(reason.clone().into());
            self.show_toast(ui, false, reason.clone());
            self.push_ui_log(ui, "warn", reason);
            if self.backend_ok && !self.is_action_busy() && self.pending_action.is_none() {
                let p = self.provider.as_str().to_string();
                let mut args = vec![p, "stop".into()];
                self.append_target_flags(&mut args, &target);
                let label = format!("Budget Auto-Stop ({})", target.name);
                self.start_action(ui, args, &label);
            }
        }
    }

    fn sync_zone_dropdown(&mut self, ui: &AppWindow, region: &str, current_zone: &str) {
        let mut zones: Vec<String> = self
            .gcp_all_zones
            .iter()
            .filter(|z| gcp_region_from_zone(z) == region)
            .cloned()
            .collect();
        if !current_zone.is_empty()
            && gcp_region_from_zone(current_zone) == region
            && !zones.iter().any(|z| z == current_zone)
        {
            zones.push(current_zone.to_string());
            zones.sort();
        }
        if zones.is_empty() {
            self.zone_codes.clear();
            let state = ui.global::<AppState>();
            state.set_zone_options(ModelRc::new(VecModel::from(Vec::<SharedString>::new())));
            state.set_selected_zone_index(-1);
            return;
        }

        let mut codes = Vec::with_capacity(zones.len() + 1);
        let mut labels: Vec<SharedString> = Vec::with_capacity(zones.len() + 1);
        codes.push(String::new());
        labels.push("Any".into());
        for z in zones {
            labels.push(SharedString::from(z.clone()));
            codes.push(z);
        }

        let selected_idx =
            if current_zone.trim().is_empty() || current_zone.eq_ignore_ascii_case("any") {
                0
            } else {
                codes
                    .iter()
                    .position(|z| !z.is_empty() && z == current_zone)
                    .unwrap_or(0) as i32
            };
        self.zone_codes = codes;
        let state = ui.global::<AppState>();
        state.set_zone_options(ModelRc::new(VecModel::from(labels)));
        state.set_selected_zone_index(selected_idx);
    }

    fn active_latency_report(&self) -> Option<&LatencyReport> {
        match self.provider {
            Provider::Gcp => self.gcp_latency.as_ref(),
            Provider::Aws => self.aws_latency.as_ref(),
        }
    }

    fn test_latency(&mut self, ui: &AppWindow) {
        if !self.backend_ok || self.testing_latency {
            return;
        }
        self.testing_latency = true;
        let state = ui.global::<AppState>();
        state.set_testing_latency(true);
        let msg = format!(
            "Testing TCP latency across {} regions...",
            self.provider.short_label()
        );
        state.set_banner_ok(true);
        state.set_banner_text(msg.clone().into());
        self.push_ui_log(ui, "ui", msg);
        backend::fetch_latency(self.tx.clone(), self.provider, self.region_codes.clone());
    }

    fn use_fastest_region(&mut self, ui: &AppWindow) {
        let Some(fastest) = self
            .active_latency_report()
            .map(|r| r.recommended_region.clone())
            .filter(|s| !s.is_empty())
        else {
            return;
        };
        if let Some(pos) = self.region_codes.iter().position(|r| r == &fastest) {
            self.select_region(ui, pos as i32);
        }
    }

    fn sync_latency_ui(&self, ui: &AppWindow) {
        let state = ui.global::<AppState>();
        let Some(rep) = self.active_latency_report() else {
            state.set_has_latency_report(false);
            state.set_fastest_region_label(SharedString::default());
            state.set_selected_region_latency_text(SharedString::default());
            state.set_selected_region_latency_tier(SharedString::default());
            state.set_can_use_fastest_region(false);
            return;
        };

        state.set_has_latency_report(true);

        let is_gcp = self.provider == Provider::Gcp;
        if !rep.recommended_region.is_empty() {
            let place = if is_gcp {
                gcp_region_label(&rep.recommended_region)
            } else {
                aws_region_label(&rep.recommended_region)
            };
            state.set_fastest_region_label(
                format!("Fastest: {place} · {} ms", rep.recommended_ms).into(),
            );
        } else {
            state.set_fastest_region_label("No reachable regions".into());
        }

        let sel_idx = state.get_selected_region_index();
        let active_region = self
            .region_codes
            .get(sel_idx as usize)
            .cloned()
            .unwrap_or_default();

        if let Some(entry) = rep.regions.iter().find(|r| r.region == active_region) {
            let (tier, tier_label) = latency_tier(entry.reachable, entry.median_ms);
            let text = if entry.reachable {
                format!("Current: {} ms ({tier_label})", entry.median_ms)
            } else {
                "Current: Timeout".to_string()
            };
            state.set_selected_region_latency_text(text.into());
            state.set_selected_region_latency_tier(tier.into());
        } else {
            state.set_selected_region_latency_text(SharedString::default());
            state.set_selected_region_latency_tier(SharedString::default());
        }

        let can_use_fastest = !rep.recommended_region.is_empty()
            && !active_region.is_empty()
            && active_region != rep.recommended_region
            && self
                .region_codes
                .iter()
                .any(|r| r == &rep.recommended_region);
        state.set_can_use_fastest_region(can_use_fastest);
    }

    fn sync_region_model(&mut self, ui: &AppWindow) {
        let latency_map: HashMap<String, (bool, i32)> = self
            .active_latency_report()
            .map(|rep| {
                rep.regions
                    .iter()
                    .map(|r| (r.region.clone(), (r.reachable, r.median_ms)))
                    .collect()
            })
            .unwrap_or_default();
        let best_region = self
            .active_latency_report()
            .map(|rep| rep.recommended_region.clone())
            .unwrap_or_default();

        match self.provider {
            Provider::Gcp => {
                let mut zones = self
                    .gcp_disc
                    .as_ref()
                    .map(|d| d.zones.clone())
                    .unwrap_or_default();
                let raw_zone = self
                    .config
                    .get("GCP_ZONE")
                    .map(|s| s.trim().to_string())
                    .unwrap_or_default();
                let cur_zone = if raw_zone.eq_ignore_ascii_case("any") {
                    String::new()
                } else {
                    raw_zone
                };
                if !cur_zone.is_empty() && !zones.iter().any(|z| z == &cur_zone) {
                    zones.push(cur_zone.clone());
                }
                zones.sort();
                zones.dedup();
                self.gcp_all_zones = zones.clone();

                let mut regions: Vec<String> = Vec::new();
                for z in &zones {
                    let r = gcp_region_from_zone(z);
                    if !regions.iter().any(|x| x == &r) {
                        regions.push(r);
                    }
                }
                if regions.is_empty() {
                    if let Some(rep) = &self.gcp_latency {
                        for r in &rep.regions {
                            if !regions.iter().any(|x| x == &r.region) {
                                regions.push(r.region.clone());
                            }
                        }
                    }
                }
                let cfg_region = self
                    .config
                    .get("GCP_REGION")
                    .map(|s| s.trim().to_string())
                    .unwrap_or_default();
                if !cfg_region.is_empty() && !regions.iter().any(|r| r == &cfg_region) {
                    regions.push(cfg_region.clone());
                }
                if !latency_map.is_empty() {
                    sort_regions_by_latency(&mut regions, &latency_map);
                }
                let cur_region = if !cur_zone.is_empty() {
                    gcp_region_from_zone(&cur_zone)
                } else if !cfg_region.is_empty() {
                    cfg_region
                } else {
                    regions.first().cloned().unwrap_or_default()
                };
                let selected_region_idx = if regions.is_empty() {
                    -1
                } else {
                    regions.iter().position(|r| r == &cur_region).unwrap_or(0) as i32
                };
                let region_labels: Vec<SharedString> = regions
                    .iter()
                    .map(|r| {
                        let lat = latency_map.get(r).copied();
                        let is_best = !best_region.is_empty() && r == &best_region;
                        SharedString::from(format_region_label_with_latency(true, r, lat, is_best))
                    })
                    .collect();
                self.region_codes = regions;

                let state = ui.global::<AppState>();
                state.set_region_options(ModelRc::new(VecModel::from(region_labels)));
                state.set_selected_region_index(selected_region_idx);

                self.sync_zone_dropdown(ui, &cur_region, &cur_zone);
                self.sync_latency_ui(ui);
            }
            Provider::Aws => {
                let mut list = self
                    .aws_disc
                    .as_ref()
                    .map(|d| d.regions.clone())
                    .unwrap_or_default();
                if list.is_empty() {
                    if let Some(rep) = &self.aws_latency {
                        for r in &rep.regions {
                            if !list.iter().any(|x| x == &r.region) {
                                list.push(r.region.clone());
                            }
                        }
                    }
                }
                let current = self.config.get("AWS_REGION").cloned().unwrap_or_default();
                if !current.is_empty() && !list.iter().any(|c| c == &current) {
                    list.insert(0, current.clone());
                }
                if !latency_map.is_empty() {
                    sort_regions_by_latency(&mut list, &latency_map);
                }
                let selected_idx = if list.is_empty() {
                    -1
                } else {
                    list.iter().position(|c| c == &current).unwrap_or(0) as i32
                };
                let labels: Vec<SharedString> = list
                    .iter()
                    .map(|c| {
                        let lat = latency_map.get(c).copied();
                        let is_best = !best_region.is_empty() && c == &best_region;
                        SharedString::from(format_region_label_with_latency(false, c, lat, is_best))
                    })
                    .collect();
                self.region_codes = list;
                self.zone_codes.clear();

                let state = ui.global::<AppState>();
                state.set_region_options(ModelRc::new(VecModel::from(labels)));
                state.set_selected_region_index(selected_idx);
                state.set_zone_options(ModelRc::new(VecModel::from(Vec::<SharedString>::new())));
                state.set_selected_zone_index(-1);
                self.sync_latency_ui(ui);
            }
        }
    }

    fn is_nvidia_gpu(gpu_type: &str, gpu_label: &str) -> bool {
        let s = format!("{gpu_type} {gpu_label}").to_ascii_lowercase();
        s.contains("nvidia")
            || s.contains("rtx")
            || s.contains("tesla")
            || s.contains("a10g")
            || s.contains(" l4")
            || s.contains(" t4")
            || s.contains(" p4")
            || s.contains("v100")
            || s.contains("a100")
            || s.contains("h100")
    }

    fn gpu_display_family(gpu_type: &str, gpu_label: &str) -> String {
        let raw = if !gpu_label.is_empty() {
            gpu_label
                .split('(')
                .next()
                .unwrap_or(gpu_label)
                .trim()
                .to_string()
        } else {
            gpu_type.to_string()
        };
        let lower = raw.to_ascii_lowercase();
        if lower.contains("h100") {
            "NVIDIA H100 80GB".into()
        } else if lower.contains("a100") && lower.contains("80") {
            "NVIDIA A100 80GB".into()
        } else if lower.contains("a100") {
            "NVIDIA A100 40GB".into()
        } else if lower.contains("rtx-pro-6000") || lower.contains("rtx pro 6000") {
            "NVIDIA RTX PRO 6000".into()
        } else if lower.contains("v100") {
            "NVIDIA V100".into()
        } else if lower.contains("p4") {
            "NVIDIA Tesla P4".into()
        } else if lower.contains("l4") {
            "NVIDIA L4".into()
        } else if lower.contains("t4") {
            "NVIDIA T4".into()
        } else if lower.contains("a10g") {
            "NVIDIA A10G".into()
        } else if !raw.is_empty() {
            raw
        } else {
            "Other GPU".into()
        }
    }

    fn matches_gpu_filter(&self, gpu_type: &str, gpu_label: &str) -> bool {
        let vendor_ok = match self.gpu_filter_index {
            1 => Self::is_nvidia_gpu(gpu_type, gpu_label),
            2 => !Self::is_nvidia_gpu(gpu_type, gpu_label),
            _ => true,
        };
        if !vendor_ok {
            return false;
        }
        if self.selected_gpu_type_index > 0 {
            if let Some(target) = self
                .gpu_type_options
                .get(self.selected_gpu_type_index as usize)
            {
                let family = Self::gpu_display_family(gpu_type, gpu_label);
                if !family.eq_ignore_ascii_case(target) {
                    return false;
                }
            }
        }
        true
    }

    fn sync_gpu_type_options(&mut self, ui: &AppWindow) {
        let prev_selected = self
            .gpu_type_options
            .get(self.selected_gpu_type_index as usize)
            .cloned()
            .unwrap_or_else(|| "All GPUs".into());

        let mut opts: Vec<String> = vec!["All GPUs".into()];
        match self.provider {
            Provider::Gcp => {
                if let Some(disc) = &self.gcp_disc {
                    for p in &disc.presets {
                        let fam = Self::gpu_display_family(&p.gpu_type, &p.gpu_label);
                        if !opts.iter().any(|x| x.eq_ignore_ascii_case(&fam)) {
                            opts.push(fam);
                        }
                    }
                }
            }
            Provider::Aws => {
                if let Some(disc) = &self.aws_disc {
                    for p in &disc.presets {
                        let fam = Self::gpu_display_family("", &p.gpu_label);
                        if !opts.iter().any(|x| x.eq_ignore_ascii_case(&fam)) {
                            opts.push(fam);
                        }
                    }
                }
            }
        }

        let next_idx = opts
            .iter()
            .position(|x| x.eq_ignore_ascii_case(&prev_selected))
            .unwrap_or(0) as i32;
        self.gpu_type_options = opts.clone();
        self.selected_gpu_type_index = next_idx;

        let labels: Vec<SharedString> = opts.into_iter().map(SharedString::from).collect();
        let state = ui.global::<AppState>();
        state.set_gpu_type_options(ModelRc::new(VecModel::from(labels)));
        state.set_selected_gpu_type_index(next_idx);
    }

    fn sync_gpu_presets(&mut self, ui: &AppWindow) {
        self.sync_gpu_type_options(ui);
        self.sync_gpu_count_options(ui);
        let mut rows: Vec<GpuPresetRow> = Vec::new();
        let count = match self.provider {
            Provider::Gcp => self.selected_gpu_count,
            Provider::Aws => self.aws_selected_gpu_count,
        };

        match self.provider {
            Provider::Gcp => {
                let active_mt = self
                    .config
                    .get("GCP_MACHINE_TYPE")
                    .map(|s| s.as_str())
                    .unwrap_or("");
                if let Some(disc) = &self.gcp_disc {
                    for p in &disc.presets {
                        if !self.matches_gpu_filter(&p.gpu_type, &p.gpu_label) {
                            continue;
                        }
                        if p.effective_built_in() {
                            if !Self::gpu_count_eq(p.effective_gpu_count(), count) {
                                continue;
                            }
                        } else if count < 0.999
                            || count > p.effective_max_gpu_count() as f64 + 0.001
                        {
                            continue;
                        }
                        let (spot_usd, ondemand_usd) = if p.effective_built_in() {
                            (p.est_spot_usd_per_hour, p.est_ondemand_usd_per_hour)
                        } else {
                            self.attachable_preset_prices(p, count)
                        };
                        let cnt_lbl = Self::format_gpu_count(count);
                        let label = if Self::gpu_count_eq(count, 1.0) {
                            p.gpu_label.clone()
                        } else {
                            format!("{cnt_lbl}x {}", p.gpu_label)
                        };
                        rows.push(GpuPresetRow {
                            machine_type: p.machine_type.clone().into(),
                            gpu_type: p.gpu_type.clone().into(),
                            gpu_label: label.into(),
                            spot_price: self.format_rate(spot_usd).into(),
                            ondemand_price: if ondemand_usd > 0.0 {
                                self.format_rate(ondemand_usd).into()
                            } else {
                                "—".into()
                            },
                            source_label: if p.live_price { "LIVE" } else { "—" }.into(),
                            live_price: p.live_price,
                            selected: p.machine_type == active_mt,
                        });
                    }
                }
            }
            Provider::Aws => {
                let active_mt = self
                    .config
                    .get("AWS_INSTANCE_TYPE")
                    .map(|s| s.as_str())
                    .unwrap_or("");
                if let Some(disc) = &self.aws_disc {
                    for p in &disc.presets {
                        if !self.matches_gpu_filter("", &p.gpu_label) {
                            continue;
                        }
                        let gpu_cnt = p.gpu_count.max(1);
                        if count > 0.0 && !Self::gpu_count_eq(gpu_cnt as f64, count) {
                            continue;
                        }
                        let label = if gpu_cnt == 1 {
                            p.gpu_label.clone()
                        } else {
                            format!("{gpu_cnt}x {}", p.gpu_label)
                        };
                        rows.push(GpuPresetRow {
                            machine_type: p.machine_type.clone().into(),
                            gpu_type: SharedString::default(),
                            gpu_label: label.into(),
                            spot_price: self.format_rate(p.est_spot_usd_per_hour).into(),
                            ondemand_price: if p.est_ondemand_usd_per_hour > 0.0 {
                                self.format_rate(p.est_ondemand_usd_per_hour).into()
                            } else {
                                "—".into()
                            },
                            source_label: if p.live_price { "LIVE" } else { "—" }.into(),
                            live_price: p.live_price,
                            selected: p.machine_type == active_mt,
                        });
                    }
                }
            }
        }
        ui.global::<AppState>()
            .set_gpu_presets(ModelRc::new(VecModel::from(rows)));
    }

    fn sync_vm_specs(&self, ui: &AppWindow) {
        let state = ui.global::<AppState>();
        let is_win = state.get_vm_os_mode_index() == 1;
        let os_text = if is_win {
            let dd_url = state.get_win_dd_image_url().trim().to_string();
            let reinstall_label = if dd_url.is_empty() {
                "Windows 11 Pro (Automated Setup + Gaming Drivers)".to_string()
            } else {
                "Windows 11 Pro (Custom Image + Gaming Drivers)".to_string()
            };
            match self.provider {
                Provider::Gcp => {
                    let img = state.get_gcp_custom_image().trim().to_string();
                    if img.is_empty() {
                        reinstall_label
                    } else {
                        format!("Windows Custom ({img})")
                    }
                }
                Provider::Aws => {
                    let ami = state.get_aws_windows_ami().trim().to_string();
                    if ami.is_empty() {
                        reinstall_label
                    } else {
                        format!("Windows Custom ({ami})")
                    }
                }
            }
        } else {
            "Linux (Ubuntu 22.04 + NVIDIA + Steam)".to_string()
        };

        let prov_mode = if self.is_spot_enabled() {
            "Spot"
        } else {
            "On-Demand"
        };
        let machine_text = match self.provider {
            Provider::Gcp => {
                let mt = self
                    .config
                    .get("GCP_MACHINE_TYPE")
                    .map(|s| s.trim())
                    .unwrap_or("");
                if mt.is_empty() {
                    "Not selected (sync & pick in Machine)".to_string()
                } else {
                    let disc_preset = self
                        .gcp_disc
                        .as_ref()
                        .and_then(|d| d.presets.iter().find(|p| p.machine_type == mt));
                    let gpu = self
                        .config
                        .get("GCP_GPU_TYPE")
                        .map(|s| s.trim())
                        .filter(|s| !s.is_empty())
                        .or_else(|| disc_preset.map(|p| p.gpu_type.as_str()))
                        .unwrap_or("");
                    let cnt = disc_preset
                        .filter(|p| p.effective_built_in())
                        .map(|p| p.effective_gpu_count())
                        .unwrap_or_else(|| {
                            if self.selected_gpu_count > 0.0 {
                                self.selected_gpu_count
                            } else {
                                1.0
                            }
                        });
                    if gpu.is_empty() {
                        format!("{mt} ({prov_mode})")
                    } else if Self::gpu_count_eq(cnt, 1.0) {
                        format!("{mt} · {gpu} ({prov_mode})")
                    } else {
                        let cnt_lbl = Self::format_gpu_count(cnt);
                        format!("{mt} · {cnt_lbl}x {gpu} ({prov_mode})")
                    }
                }
            }
            Provider::Aws => {
                let mt = self
                    .config
                    .get("AWS_INSTANCE_TYPE")
                    .map(|s| s.trim())
                    .unwrap_or("");
                if mt.is_empty() {
                    "Not selected (sync & pick in Machine)".to_string()
                } else {
                    format!("{mt} (EC2 {prov_mode})")
                }
            }
        };

        let (_, disk_type_lbl) = self.disk_rate_and_label(ui);
        let storage_text = match self.provider {
            Provider::Gcp => {
                let boot = state.get_gcp_disk_gb();
                let games = state.get_gcp_games_disk_gb();
                if games.trim() == "0" || games.trim().is_empty() {
                    format!("{boot} GB Boot ({disk_type_lbl})")
                } else {
                    format!("{boot} GB Boot + {games} GB Games ({disk_type_lbl})")
                }
            }
            Provider::Aws => {
                let root = state.get_aws_disk_gb();
                let games = state.get_aws_games_disk_gb();
                if games.trim() == "0" || games.trim().is_empty() {
                    format!("{root} GB Root EBS ({disk_type_lbl})")
                } else {
                    format!("{root} GB Root EBS + {games} GB Games ({disk_type_lbl})")
                }
            }
        };

        let tier = settings::gcp_network_tier_to_env(state.get_gcp_network_tier_index());
        let kbps: f64 = state
            .get_game_bitrate_kbps()
            .trim()
            .parse()
            .unwrap_or(20000.0);
        state.set_game_bitrate_mbps_label(format!("{:.1} Mbps", kbps / 1000.0).into());
        let raw_res = state.get_game_res();
        let res_label = if raw_res.trim().eq_ignore_ascii_case("auto") {
            "Auto (Match Client)"
        } else {
            raw_res.as_str()
        };
        let raw_fps = state.get_game_fps();
        let fps_label = if raw_fps.trim().eq_ignore_ascii_case("auto") {
            "Auto (Match Client)".to_string()
        } else {
            format!("{} FPS", raw_fps.trim())
        };
        let stream_text = format!(
            "{} · {} @ {} · {:.1} Mbps ({:.0} kbps)",
            if self.provider == Provider::Gcp {
                tier
            } else {
                "EC2"
            },
            res_label,
            fps_label,
            kbps / 1000.0,
            kbps
        );

        state.set_spec_os_text(os_text.into());
        state.set_spec_machine_text(machine_text.into());
        state.set_spec_storage_text(storage_text.into());
        state.set_spec_stream_text(stream_text.into());
        self.sync_display_preview(ui);
    }

    fn sync_display_preview(&self, ui: &AppWindow) {
        let state = ui.global::<AppState>();
        let raw_res = state.get_game_res();
        let raw_fps = state.get_game_fps();
        state
            .set_detected_display_text(display::format_local_monitor(self.detected_display).into());
        state.set_effective_launch_target_text(
            display::format_launch_target(
                raw_res.as_str(),
                raw_fps.as_str(),
                self.detected_display,
            )
            .into(),
        );
    }

    fn build_active_vm_rows(
        &self,
        instances: &[CloudVmInfo],
        configured_shape: &str,
    ) -> (i32, i32, Vec<SharedString>, Vec<ActiveVmRow>) {
        let mut running_count: i32 = 0;
        let mut selected_est_idx: i32 = 0;
        let mut est_options: Vec<SharedString> = Vec::with_capacity(instances.len() + 1);
        est_options.push(format!("Configured VM ({configured_shape})").into());
        let mut vm_rows: Vec<ActiveVmRow> = Vec::with_capacity(instances.len());
        let aws_region = self
            .config
            .get("AWS_REGION")
            .map(String::as_str)
            .unwrap_or("ap-southeast-1");

        for (idx, v) in instances.iter().enumerate() {
            let running = v.status.eq_ignore_ascii_case("RUNNING");
            if running {
                running_count += 1;
            }
            let is_selected = self.selected_vm_name.as_deref() == Some(v.name.as_str());
            if is_selected {
                selected_est_idx = (idx + 1) as i32;
            }
            let (gpu_arg, location, instance_id, machine_type) = match self.provider {
                Provider::Gcp => {
                    let shape = if !v.gpu_type.is_empty() {
                        format!("{} · {}", v.machine_type, v.gpu_type)
                    } else {
                        v.machine_type.clone()
                    };
                    (
                        v.gpu_type.as_str(),
                        v.zone.as_str(),
                        SharedString::default(),
                        shape,
                    )
                }
                Provider::Aws => (
                    "",
                    aws_region,
                    SharedString::from(v.instance_id.as_str()),
                    v.machine_type.clone(),
                ),
            };
            let hr_usd =
                self.estimate_vm_hourly_usd(&v.machine_type, gpu_arg, v.gpu_count as f64, v.spot);
            let rate_lbl = format!(
                "{} {}",
                self.format_rate(hr_usd),
                if v.spot { "Spot" } else { "On-Demand" }
            );
            let status_upper = v.status.to_ascii_uppercase();
            est_options.push(format!("{} ({} · {})", v.name, v.machine_type, status_upper).into());
            vm_rows.push(ActiveVmRow {
                name: v.name.as_str().into(),
                location: location.into(),
                instance_id,
                machine_type: machine_type.into(),
                status: status_upper.into(),
                running,
                ip: v.external_ip.as_str().into(),
                hourly_rate: rate_lbl.into(),
                selected: is_selected,
            });
        }

        (running_count, selected_est_idx, est_options, vm_rows)
    }

    fn sync_multi_vm_and_inventory(&mut self, ui: &AppWindow) {
        let state = ui.global::<AppState>();
        let mut res_rows: Vec<ResourceRow> = Vec::new();

        let configured_shape = match self.provider {
            Provider::Gcp => self
                .config
                .get("GCP_MACHINE_TYPE")
                .cloned()
                .unwrap_or_else(|| "n1-standard-4".into()),
            Provider::Aws => self
                .config
                .get("AWS_INSTANCE_TYPE")
                .cloned()
                .unwrap_or_else(|| "g4dn.xlarge".into()),
        };

        let instances = match self.provider {
            Provider::Gcp => self.gcp_disc.as_ref().map(|d| d.instances.as_slice()),
            Provider::Aws => self.aws_disc.as_ref().map(|d| d.instances.as_slice()),
        }
        .unwrap_or(&[]);

        // Clear stale selection if the VM no longer exists
        if let Some(sel) = self.selected_vm_name.as_deref() {
            if !instances.iter().any(|v| v.name == sel) {
                self.selected_vm_name = None;
                self.target_generation = self.target_generation.wrapping_add(1);
                self.status_target_generation = None;
            }
        }

        let (running_count, selected_est_idx, est_options, vm_rows) =
            self.build_active_vm_rows(instances, &configured_shape);

        match self.provider {
            Provider::Gcp => {
                if let Some(disc) = &self.gcp_disc {
                    for d in &disc.disks {
                        let status_lbl = if d.in_use {
                            "Attached"
                        } else {
                            "Unattached (Billed)"
                        };
                        res_rows.push(ResourceRow {
                            kind: "Disk".into(),
                            name: d.name.clone().into(),
                            location: d.zone.clone().into(),
                            detail: format!("{} GB · {} · {}", d.size_gb, d.r#type, d.zone).into(),
                            status: status_lbl.into(),
                            warn: !d.in_use,
                            can_delete: !d.in_use,
                        });
                    }
                    for s in &disc.snapshots {
                        res_rows.push(ResourceRow {
                            kind: "Snapshot".into(),
                            name: s.name.clone().into(),
                            location: SharedString::default(),
                            detail: format!("{} GB · {}", s.disk_size_gb, s.created_at).into(),
                            status: s.status.clone().into(),
                            warn: false,
                            can_delete: true,
                        });
                    }
                    for fw in &disc.firewalls {
                        res_rows.push(ResourceRow {
                            kind: "Firewall".into(),
                            name: fw.name.clone().into(),
                            location: SharedString::default(),
                            detail: format!("Network: {} · {}", fw.network, fw.ports).into(),
                            status: "Active".into(),
                            warn: false,
                            can_delete: false,
                        });
                    }
                    for sc in &disc.schedules {
                        res_rows.push(ResourceRow {
                            kind: "Schedule".into(),
                            name: sc.name.clone().into(),
                            location: SharedString::default(),
                            detail: format!("{} · {} ({})", sc.region, sc.schedule, sc.time_zone)
                                .into(),
                            status: "Armed".into(),
                            warn: false,
                            can_delete: false,
                        });
                    }
                }
            }
            Provider::Aws => {
                if let Some(disc) = &self.aws_disc {
                    let aws_region = self
                        .config
                        .get("AWS_REGION")
                        .cloned()
                        .unwrap_or_else(|| "ap-southeast-1".into());
                    for d in &disc.disks {
                        let unattached = d.status.eq_ignore_ascii_case("available");
                        let loc = if !d.zone.is_empty() {
                            d.zone.clone()
                        } else {
                            aws_region.clone()
                        };
                        res_rows.push(ResourceRow {
                            kind: "EBS".into(),
                            name: d.name.clone().into(),
                            location: loc.into(),
                            detail: format!("{} GB · {}", d.size_gb, d.r#type).into(),
                            status: if unattached {
                                "Unattached (Billed)".into()
                            } else {
                                d.status.clone().into()
                            },
                            warn: unattached,
                            can_delete: unattached,
                        });
                    }
                    for s in &disc.snapshots {
                        res_rows.push(ResourceRow {
                            kind: "Snapshot".into(),
                            name: s.name.clone().into(),
                            location: aws_region.clone().into(),
                            detail: format!("{} GB · {}", s.disk_size_gb, s.created_at).into(),
                            status: s.status.clone().into(),
                            warn: false,
                            can_delete: true,
                        });
                    }
                }
            }
        }

        state.set_active_vm_count(running_count);
        state.set_active_vms(ModelRc::new(VecModel::from(vm_rows)));
        state.set_estimator_vm_options(ModelRc::new(VecModel::from(est_options)));
        state.set_selected_estimator_vm_index(selected_est_idx);
        state.set_resource_inventory(ModelRc::new(VecModel::from(res_rows)));
    }

    fn attached_disks_monthly_cost(&self, vm: &CloudVmInfo) -> Option<(f64, String)> {
        let mut total_gb = 0.0;
        let mut monthly_usd = 0.0;
        let mut count = 0usize;
        let mut single_rate: Option<f64> = None;
        let mut type_labels: Vec<String> = Vec::new();

        let mut accumulate = |size_str: &str, raw_type: &str| {
            let gb: f64 = size_str.trim().parse().unwrap_or(0.0);
            if gb <= 0.0 {
                return;
            }
            let (rate_usd, display_label) =
                settings::disk_rate_and_display_for_type(self.provider, raw_type);
            total_gb += gb;
            monthly_usd += gb * rate_usd;
            count += 1;
            if single_rate.is_none() {
                single_rate = Some(rate_usd);
            }
            if !type_labels.iter().any(|l| l == &display_label) {
                type_labels.push(display_label);
            }
        };

        match self.provider {
            Provider::Gcp => {
                if let Some(disc) = self.gcp_disc.as_ref() {
                    for d in &disc.disks {
                        if !d.attached_to.is_empty()
                            && d.attached_to == vm.name
                            && (d.zone.is_empty() || vm.zone.is_empty() || d.zone == vm.zone)
                        {
                            accumulate(&d.size_gb, &d.r#type);
                        }
                    }
                }
            }
            Provider::Aws => {
                if let Some(disc) = self.aws_disc.as_ref() {
                    for d in &disc.disks {
                        let matches_vm = !d.attached_to.is_empty()
                            && ((!vm.instance_id.is_empty() && d.attached_to == vm.instance_id)
                                || d.attached_to == vm.name);
                        if matches_vm {
                            accumulate(&d.size_gb, &d.r#type);
                        }
                    }
                }
            }
        }

        if count == 0 {
            return None;
        }

        let subtext = if type_labels.len() == 1 {
            let rate = single_rate.unwrap_or(0.0);
            let attached_tag = if count == 1 {
                "attached".to_string()
            } else {
                format!("{count} attached")
            };
            format!(
                "{:.0} GB {} ({}) · {}",
                total_gb,
                type_labels[0],
                attached_tag,
                self.format_gb_rate(rate)
            )
        } else {
            format!(
                "{:.0} GB ({} · {} attached)",
                total_gb,
                type_labels.join(" + "),
                count
            )
        };

        Some((monthly_usd, subtext))
    }

    fn sync_cost_estimator(&self, ui: &AppWindow) {
        let state = ui.global::<AppState>();
        let monthly_hours = (self.hours_per_week as f64) * 4.33;
        state.set_monthly_hours_label(format!("({:.0} hrs/month)", monthly_hours).into());

        if !self.cloud_synced {
            state.set_monthly_compute_text("--".into());
            state.set_monthly_compute_sub("Sync cloud to estimate".into());
            state.set_monthly_disk_text("--".into());
            state.set_monthly_disk_sub("Sync cloud to estimate".into());
            state.set_monthly_egress_text("--".into());
            state.set_monthly_egress_free(true);
            state.set_monthly_egress_sub("Sync cloud to estimate".into());
            state.set_monthly_total_text("--".into());
            state.set_fx_rate_sub("Sync cloud to estimate".into());
            return;
        }

        // Check if a specific VM from the Multi-VM tracker is selected
        let selected_vm =
            self.selected_vm_name
                .as_deref()
                .and_then(|sel_name| match self.provider {
                    Provider::Gcp => self
                        .gcp_disc
                        .as_ref()
                        .and_then(|d| d.instances.iter().find(|v| v.name == sel_name)),
                    Provider::Aws => self
                        .aws_disc
                        .as_ref()
                        .and_then(|d| d.instances.iter().find(|v| v.name == sel_name)),
                });

        let (hourly_usd, pricing_tag) = if let Some(vm) = selected_vm {
            let rate = self.estimate_vm_hourly_usd(
                &vm.machine_type,
                &vm.gpu_type,
                vm.gpu_count as f64,
                vm.spot,
            );
            let tag = if vm.spot { "Spot" } else { "On-Demand" };
            (rate, tag)
        } else {
            let rate = self.draft_configured_hourly_usd();
            let tag = if self.is_spot_enabled() {
                "Spot"
            } else {
                "On-Demand"
            };
            (rate, tag)
        };

        let monthly_compute_usd = monthly_hours * hourly_usd;

        let total_disk_gb: f64 = match self.provider {
            Provider::Gcp => {
                let os_gb: f64 = state.get_gcp_disk_gb().trim().parse().unwrap_or(60.0);
                let games_gb: f64 = state
                    .get_gcp_games_disk_gb()
                    .trim()
                    .parse()
                    .unwrap_or(100.0);
                os_gb + games_gb
            }
            Provider::Aws => {
                let root_gb: f64 = state.get_aws_disk_gb().trim().parse().unwrap_or(80.0);
                let games_gb: f64 = state
                    .get_aws_games_disk_gb()
                    .trim()
                    .parse()
                    .unwrap_or(100.0);
                root_gb + games_gb
            }
        };
        let (disk_rate_usd, disk_type_lbl) = self.disk_rate_and_label(ui);
        let (monthly_disk_usd, monthly_disk_sub) = if let Some(vm) = selected_vm {
            if let Some((attached_usd, attached_sub)) = self.attached_disks_monthly_cost(vm) {
                (attached_usd, attached_sub)
            } else {
                (
                    total_disk_gb * disk_rate_usd,
                    format!(
                        "{:.0} GB {} (draft fallback — no attached disks found)",
                        total_disk_gb, disk_type_lbl
                    ),
                )
            }
        } else {
            (
                total_disk_gb * disk_rate_usd,
                format!(
                    "{:.0} GB {} · {}",
                    total_disk_gb,
                    disk_type_lbl,
                    self.format_gb_rate(disk_rate_usd)
                ),
            )
        };

        let bitrate_kbps: f64 = state
            .get_game_bitrate_kbps()
            .trim()
            .parse()
            .unwrap_or(20000.0);
        let gb_per_hr = bitrate_kbps * 3600.0 / 8.0 / 1_000_000.0;
        let monthly_gb = gb_per_hr * monthly_hours;

        let monthly_egress_usd = match self.provider {
            Provider::Gcp => {
                if state.get_gcp_network_tier_index() == 1 {
                    monthly_gb * 0.12
                } else {
                    (monthly_gb - 200.0).max(0.0) * 0.085
                }
            }
            Provider::Aws => monthly_gb * 0.09,
        };
        let total_usd = monthly_compute_usd + monthly_disk_usd + monthly_egress_usd;
        let fx = self.fx_rate();

        state.set_monthly_hours_label(format!("({:.0} hrs/month)", monthly_hours).into());
        state.set_monthly_compute_text(self.format_money(monthly_compute_usd).into());
        state.set_monthly_compute_sub(
            format!("{} {}", self.format_rate(hourly_usd), pricing_tag).into(),
        );
        state.set_monthly_disk_text(self.format_money(monthly_disk_usd).into());
        state.set_monthly_disk_sub(monthly_disk_sub.into());
        state.set_monthly_egress_text(self.format_money(monthly_egress_usd).into());
        state.set_monthly_egress_free(monthly_egress_usd < 0.01);
        state.set_monthly_egress_sub(
            format!(
                "{:.1} GB/hr ({:.0} GB/mo @ {:.0} Mbps)",
                gb_per_hr,
                monthly_gb,
                bitrate_kbps / 1000.0
            )
            .into(),
        );
        state.set_monthly_total_text(self.format_total_money(total_usd).into());
        let fx_fallback = self.fx_is_fallback();
        state.set_fx_is_fallback(fx_fallback);
        let fx_sub = match self.currency {
            Currency::Myr => {
                if fx_fallback {
                    format!("FX: 1 USD = RM {:.2} (offline fallback estimate)", fx)
                } else {
                    format!("FX: 1 USD = RM {:.2}", fx)
                }
            }
            Currency::Usd => {
                if fx_fallback {
                    "Display currency: USD (FX offline — fallback rate active)".to_string()
                } else {
                    "Display currency: USD".to_string()
                }
            }
        };
        state.set_fx_rate_sub(fx_sub.into());
        let tip = match self.provider {
            Provider::Gcp => {
                if state.get_gcp_network_tier_index() == 1 {
                    format!(
                        "GCP Premium Network Tier has no free egress allowance (~{}). Switch to Standard Tier in Machine Wizard for 200 GiB/month free egress.",
                        self.format_gb_rate(0.12)
                    )
                } else {
                    format!(
                        "GCP Standard Network Tier includes 200 GiB/month free internet egress (then ~{}). Lower Moonlight bitrate in Config to stay inside the free tier.",
                        self.format_gb_rate(0.085)
                    )
                }
            }
            Provider::Aws => format!(
                "AWS charges ~{} internet egress. Lowering Moonlight bitrate in Config directly reduces monthly AWS egress cost.",
                self.format_gb_rate(0.09)
            ),
        };
        state.set_egress_tip(tip.into());

        // Populate HomeTab inline Selected VM Cost Estimate panel
        if let Some(vm) = selected_vm {
            let running = vm.status.eq_ignore_ascii_case("RUNNING");
            let shape = if !vm.gpu_type.is_empty() {
                format!("{} · {}", vm.machine_type, vm.gpu_type)
            } else {
                vm.machine_type.clone()
            };
            let loc = if !vm.zone.is_empty() {
                vm.zone.clone()
            } else {
                self.config
                    .get("AWS_REGION")
                    .cloned()
                    .unwrap_or_else(|| "ap-southeast-1".into())
            };
            let usage_note = if running {
                format!("RUNNING ({} live)", self.format_rate(hourly_usd))
            } else {
                format!(
                    "{} (Disk only: {}/mo)",
                    vm.status.to_ascii_uppercase(),
                    self.format_money(monthly_disk_usd)
                )
            };
            state.set_selected_vm_name(vm.name.clone().into());
            state.set_selected_vm_summary(
                format!("{shape} · {loc} · {pricing_tag} · {total_disk_gb:.0} GB {disk_type_lbl}")
                    .into(),
            );
            state.set_selected_vm_hourly_text(
                format!("{} ({pricing_tag})", self.format_rate(hourly_usd)).into(),
            );
            state.set_selected_vm_usage_note(usage_note.into());
            state.set_selected_vm_monthly_text(self.format_total_money(total_usd).into());
        } else {
            state.set_selected_vm_name(SharedString::default());
            state.set_selected_vm_summary(SharedString::default());
            state.set_selected_vm_hourly_text(SharedString::default());
            state.set_selected_vm_usage_note(SharedString::default());
            state.set_selected_vm_monthly_text(SharedString::default());
        }
    }

    fn sync_quota_model(&self, ui: &AppWindow) {
        let state = ui.global::<AppState>();
        let Some(rep) = &self.quota_report else {
            state.set_has_quota_report(false);
            return;
        };
        state.set_has_quota_report(true);
        state.set_quota_all_ok(rep.all_ok);
        state.set_quota_console_url(rep.console_url.clone().into());
        let warnings: Vec<SharedString> = rep
            .warnings
            .iter()
            .map(|w| SharedString::from(w.as_str()))
            .collect();
        state.set_quota_warnings(ModelRc::new(VecModel::from(warnings)));

        let rows: Vec<QuotaRow> = rep.quotas.iter().map(map_quota_row).collect();
        state.set_quota_rows(ModelRc::new(VecModel::from(rows)));
    }

    fn sync_aws_spend(&self, ui: &AppWindow) {
        let state = ui.global::<AppState>();
        let Some(rep) = &self.aws_spend else {
            state.set_has_aws_spend(false);
            return;
        };
        state.set_has_aws_spend(true);
        state.set_aws_spend_available(rep.available);
        let myr_override = (rep.total_myr > 0.0).then_some(rep.total_myr);
        let total = self.format_total_with_myr(rep.total_usd, myr_override);
        state.set_aws_spend_total(total.into());
        state.set_aws_spend_period(format!("{} -> {}", rep.period_start, rep.period_end).into());
        state.set_aws_spend_note(rep.note.clone().into());
        state.set_aws_billing_url(rep.console_url.clone().into());
    }

    fn build_gcp_snapshot_create_args(
        &self,
        disk_override: Option<&str>,
        zone_override: Option<&str>,
    ) -> Vec<String> {
        let mut args = vec!["gcp".into(), "snapshot".into(), "create".into()];
        if let Some(disk) = disk_override.map(str::trim).filter(|s| !s.is_empty()) {
            args.push("--disk".into());
            args.push(disk.to_string());
            if let Some(zone) = zone_override.map(str::trim).filter(|s| !s.is_empty()) {
                args.push("--zone".into());
                args.push(zone.to_string());
            }
            return args;
        }
        let target = self.active_vm_target();
        if !target.name.trim().is_empty() {
            args.push("--name".into());
            args.push(target.name);
        }
        let zone = zone_override
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .map(str::to_string)
            .unwrap_or(target.location);
        if !zone.trim().is_empty() {
            args.push("--zone".into());
            args.push(zone);
        }
        args
    }

    fn build_snapshot_disk_args(
        &self,
        disk_name: &str,
        location: &str,
    ) -> (Vec<String>, &'static str) {
        match self.provider {
            Provider::Gcp => (
                self.build_gcp_snapshot_create_args(Some(disk_name), Some(location)),
                "Create GCP Disk Snapshot",
            ),
            Provider::Aws => (
                vec![
                    "aws".into(),
                    "snapshot".into(),
                    "create".into(),
                    disk_name.to_string(),
                ],
                "Create AWS EBS Snapshot",
            ),
        }
    }

    fn confirm_storage_modal(&mut self, ui: &AppWindow) {
        let state = ui.global::<AppState>();
        let mode = state.get_storage_modal_mode().to_string();
        let name = state.get_storage_modal_name().trim().to_string();
        let location = state.get_storage_modal_location().trim().to_string();
        let current_size_gb = state.get_storage_modal_current_size_gb();
        let new_size_raw = state.get_storage_modal_new_size_gb().to_string();

        if name.is_empty() {
            state.set_storage_modal_open(false);
            return;
        }

        let (args, label): (Vec<String>, &str) = match mode.as_str() {
            "resize" => {
                let new_size = match validate_disk_resize_input(&new_size_raw, current_size_gb) {
                    Ok(sz) => sz,
                    Err(msg) => {
                        state.set_storage_modal_error(msg.into());
                        return;
                    }
                };
                match self.provider {
                    Provider::Gcp => {
                        let mut a = vec![
                            "gcp".into(),
                            "disk".into(),
                            "resize".into(),
                            new_size.to_string(),
                            "--name".into(),
                            name,
                        ];
                        if !location.is_empty() {
                            a.push("--zone".into());
                            a.push(location);
                        }
                        (a, "Resize GCP Disk")
                    }
                    Provider::Aws => (
                        vec![
                            "aws".into(),
                            "disk".into(),
                            "resize".into(),
                            name,
                            new_size.to_string(),
                        ],
                        "Resize AWS EBS Volume",
                    ),
                }
            }
            "delete-disk" => match self.provider {
                Provider::Gcp => {
                    let mut a = vec!["gcp".into(), "disk".into(), "delete".into(), name];
                    if !location.is_empty() {
                        a.push("--zone".into());
                        a.push(location);
                    }
                    (a, "Delete GCP Disk")
                }
                Provider::Aws => (
                    vec!["aws".into(), "disk".into(), "delete".into(), name],
                    "Delete AWS EBS Volume",
                ),
            },
            "delete-snapshot" => match self.provider {
                Provider::Gcp => (
                    vec!["gcp".into(), "snapshot".into(), "delete".into(), name],
                    "Delete GCP Snapshot",
                ),
                Provider::Aws => (
                    vec!["aws".into(), "snapshot".into(), "delete".into(), name],
                    "Delete AWS EBS Snapshot",
                ),
            },
            "restore-snapshot" => {
                let target = self.active_vm_target();
                let mut a = vec!["gcp".into(), "disk".into(), "restore".into(), name];
                if !target.name.trim().is_empty() {
                    a.push("--name".into());
                    a.push(target.name);
                }
                if !target.location.trim().is_empty() {
                    a.push("--zone".into());
                    a.push(target.location);
                }
                (a, "Restore GCP Games Disk")
            }
            _ => {
                state.set_storage_modal_open(false);
                return;
            }
        };

        state.set_storage_modal_open(false);
        state.set_storage_modal_error(SharedString::default());
        self.start_action(ui, args, label);
    }

    fn sync_gcp_spend(&self, ui: &AppWindow) {
        let state = ui.global::<AppState>();
        let Some(rep) = &self.gcp_spend else {
            state.set_has_gcp_spend(false);
            let default_url = self
                .config
                .get("GCP_PROJECT")
                .map(|p| p.trim())
                .filter(|p| !p.is_empty())
                .map(|p| format!("https://console.cloud.google.com/billing?project={p}"))
                .unwrap_or_else(|| "https://console.cloud.google.com/billing".to_string());
            state.set_gcp_billing_url(default_url.into());
            return;
        };
        state.set_has_gcp_spend(rep.available);
        let myr_override = (rep.total_myr > 0.0).then_some(rep.total_myr);
        let total = self.format_total_with_myr(rep.total_usd, myr_override);
        state.set_gcp_spend_total(total.into());
        state.set_gcp_spend_period(
            format!("{} -> {} (Estimated)", rep.period_start, rep.period_end).into(),
        );
        let breakdown = format!(
            "Compute: {} ({} session{})  ·  Storage MTD: {}  ·  Ongoing storage: {}/mo",
            self.format_money(rep.compute_usd),
            rep.session_count,
            if rep.session_count == 1 { "" } else { "s" },
            self.format_money(rep.storage_usd),
            self.format_money(rep.monthly_storage_burn_usd),
        );
        state.set_gcp_spend_breakdown(breakdown.into());
        state.set_gcp_spend_note(rep.note.clone().into());
        let url = if rep.console_url.is_empty() {
            "https://console.cloud.google.com/billing".to_string()
        } else {
            rep.console_url.clone()
        };
        state.set_gcp_billing_url(url.into());
    }

    fn sync_budget_progress(&self, ui: &AppWindow) {
        let state = ui.global::<AppState>();
        let monthly_cap = self.monthly_budget_usd();
        if monthly_cap <= 0.0 {
            state.set_has_monthly_budget(false);
            state.set_budget_progress(0.0);
            state.set_budget_percent(0);
            state.set_budget_progress_text(SharedString::default());
            state.set_budget_progress_level("ok".into());
            return;
        }
        let mtd_usd = self.current_provider_mtd_spend_usd().unwrap_or(0.0);
        let ratio = (mtd_usd / monthly_cap).clamp(0.0, 1.0);
        let pct_exact = (mtd_usd / monthly_cap) * 100.0;
        let pct_int = pct_exact.round().clamp(0.0, 999.0) as i32;
        let alert_pct = self.budget_alert_pct();
        let level = if mtd_usd >= monthly_cap {
            "error"
        } else if alert_pct > 0.0 && pct_exact >= alert_pct {
            "warn"
        } else {
            "ok"
        };
        state.set_has_monthly_budget(true);
        state.set_budget_progress(ratio as f32);
        state.set_budget_percent(pct_int.min(100));
        state.set_budget_progress_text(
            format!(
                "{} / {} ({}%)",
                self.format_money(mtd_usd),
                self.format_money(monthly_cap),
                pct_int
            )
            .into(),
        );
        state.set_budget_progress_level(level.into());
    }

    fn sync_storage_models(&self, ui: &AppWindow) {
        let state = ui.global::<AppState>();
        let aws_region = self
            .config
            .get("AWS_REGION")
            .cloned()
            .unwrap_or_else(|| "ap-southeast-1".into());
        let mut total_disk_usd = 0.0_f64;
        let mut disk_count = 0_usize;
        let disk_rows: Vec<DiskRow> = match self.provider {
            Provider::Gcp => self
                .gcp_disc
                .as_ref()
                .map(|d| {
                    d.disks
                        .iter()
                        .map(|dk| {
                            disk_count += 1;
                            let gb = dk.size_gb.trim().parse::<f64>().unwrap_or(0.0).max(0.0);
                            let rate = settings::disk_rate_usd_for_type(Provider::Gcp, &dk.r#type);
                            let monthly_usd = gb * rate;
                            total_disk_usd += monthly_usd;
                            DiskRow {
                                summary: format!(
                                    "{}  |  {} GB  |  {}  |  {}  |  ~{}/mo",
                                    dk.name,
                                    dk.size_gb,
                                    dk.r#type,
                                    dk.status,
                                    self.format_money(monthly_usd)
                                )
                                .into(),
                                name: dk.name.clone().into(),
                                location: dk.zone.clone().into(),
                                size_gb: dk.size_gb.trim().parse::<i32>().unwrap_or(0),
                                disk_type: dk.r#type.clone().into(),
                                status: dk.status.clone().into(),
                                in_use: dk.in_use,
                                can_delete: !dk.in_use,
                            }
                        })
                        .collect()
                })
                .unwrap_or_default(),
            Provider::Aws => self
                .aws_disc
                .as_ref()
                .map(|d| {
                    d.disks
                        .iter()
                        .map(|dk| {
                            let in_use = dk.status.eq_ignore_ascii_case("in-use");
                            let can_delete = dk.status.eq_ignore_ascii_case("available");
                            let loc = if !dk.zone.is_empty() {
                                dk.zone.clone()
                            } else {
                                aws_region.clone()
                            };
                            disk_count += 1;
                            let gb = dk.size_gb.trim().parse::<f64>().unwrap_or(0.0).max(0.0);
                            let rate = settings::disk_rate_usd_for_type(Provider::Aws, &dk.r#type);
                            let monthly_usd = gb * rate;
                            total_disk_usd += monthly_usd;
                            DiskRow {
                                summary: format!(
                                    "{}  |  {} GB  |  {}  |  {}  |  ~{}/mo",
                                    dk.name,
                                    dk.size_gb,
                                    dk.r#type,
                                    dk.status,
                                    self.format_money(monthly_usd)
                                )
                                .into(),
                                name: dk.name.clone().into(),
                                location: loc.into(),
                                size_gb: dk.size_gb.trim().parse::<i32>().unwrap_or(0),
                                disk_type: dk.r#type.clone().into(),
                                status: dk.status.clone().into(),
                                in_use,
                                can_delete,
                            }
                        })
                        .collect()
                })
                .unwrap_or_default(),
        };
        state.set_disk_rows(ModelRc::new(VecModel::from(disk_rows)));

        let mut total_snap_usd = 0.0_f64;
        let provider_snaps: &[crate::state::SnapshotInfo] = match self.provider {
            Provider::Gcp => self
                .gcp_disc
                .as_ref()
                .map(|d| d.snapshots.as_slice())
                .filter(|s| !s.is_empty())
                .unwrap_or(self.snapshots.as_slice()),
            Provider::Aws => self
                .aws_disc
                .as_ref()
                .map(|d| d.snapshots.as_slice())
                .unwrap_or(&[]),
        };
        let snap_count = if self.provider == Provider::Gcp {
            provider_snaps.len()
        } else {
            0
        };
        let snap_rows: Vec<SnapshotRow> = provider_snaps
            .iter()
            .map(|s| {
                let (stored_gb, size_label) = if s.storage_mb > 0 {
                    let gb = s.storage_mb as f64 / 1024.0;
                    (gb, format!("{gb:.1} GB stored"))
                } else {
                    let gb = s.disk_size_gb.trim().parse::<f64>().unwrap_or(0.0).max(0.0);
                    (gb, format!("{} GB", s.disk_size_gb))
                };
                let monthly_usd = stored_gb * settings::GCP_SNAPSHOT_USD_PER_GB_MO;
                if self.provider == Provider::Gcp {
                    total_snap_usd += monthly_usd;
                }
                let storage_size_text = if s.storage_mb >= 1024 {
                    format!("{:.1} GB", s.storage_mb as f64 / 1024.0)
                } else if s.storage_mb > 0 {
                    format!("{} MB", s.storage_mb)
                } else {
                    String::new()
                };
                SnapshotRow {
                    summary: format!(
                        "{}  |  {}  |  {}  |  ~{}/mo  |  {}",
                        s.name,
                        size_label,
                        s.status,
                        self.format_money(monthly_usd),
                        s.created_at
                    )
                    .into(),
                    name: s.name.clone().into(),
                    status: s.status.clone().into(),
                    disk_size_gb: s.disk_size_gb.trim().parse::<i32>().unwrap_or(0),
                    storage_size_text: storage_size_text.into(),
                    created_at: s.created_at.clone().into(),
                    source_disk: s.source_disk.clone().into(),
                }
            })
            .collect();
        state.set_snapshot_rows(ModelRc::new(VecModel::from(snap_rows)));

        let total_storage_usd = total_disk_usd + total_snap_usd;
        if disk_count > 0 || snap_count > 0 {
            state.set_storage_burn_total_text(
                format!(
                    "Ongoing Monthly Storage Burn: {}/mo",
                    self.format_total_money(total_storage_usd)
                )
                .into(),
            );
            let detail = match self.provider {
                Provider::Gcp => format!(
                    "{disk_count} disk{} · {snap_count} snapshot{}",
                    if disk_count == 1 { "" } else { "s" },
                    if snap_count == 1 { "" } else { "s" }
                ),
                Provider::Aws => format!(
                    "{disk_count} EBS volume{}",
                    if disk_count == 1 { "" } else { "s" }
                ),
            };
            state.set_storage_burn_detail_text(detail.into());
        } else {
            state.set_storage_burn_total_text(SharedString::default());
            state.set_storage_burn_detail_text(SharedString::default());
        }
    }

    fn sync_deps_model(&self, ui: &AppWindow) {
        let rows: Vec<DepRow> = self
            .deps
            .iter()
            .map(|d| {
                let winget_id = match d.name.to_ascii_lowercase().as_str() {
                    "moonlight" => "MoonlightGameStreamingProject.Moonlight",
                    "tailscale" => "tailscale.tailscale",
                    "aws" => "Amazon.AWSCLI",
                    "gcloud" => "Google.CloudSDK",
                    _ => "",
                };
                let detail = if d.broken {
                    if !d.error.is_empty() && !d.path.is_empty() {
                        format!("{} ({})", d.error, d.path)
                    } else if !d.error.is_empty() {
                        d.error.clone()
                    } else {
                        format!("Broken executable ({})", d.path)
                    }
                } else if d.installed {
                    if d.path.is_empty() {
                        "Installed".to_string()
                    } else {
                        d.path.clone()
                    }
                } else if !d.required_for.is_empty() {
                    d.required_for.clone()
                } else {
                    "Not installed".to_string()
                };
                DepRow {
                    name: d.name.clone().into(),
                    installed: d.installed,
                    broken: d.broken,
                    detail: detail.into(),
                    winget_id: winget_id.into(),
                }
            })
            .collect();
        let (all_ready, status_text) = compute_deps_readiness(&self.deps);
        let state = ui.global::<AppState>();
        state.set_dep_rows(ModelRc::new(VecModel::from(rows)));
        state.set_deps_all_ready(all_ready);
        state.set_deps_status_text(status_text.into());
        self.update_setup_incomplete(ui);
    }

    fn format_release_notes(raw: &str) -> String {
        let mut out = Vec::new();
        for line in raw.lines() {
            let trimmed = line.trim();
            if trimmed.is_empty() {
                if out.last().map(|l: &String| !l.is_empty()).unwrap_or(false) {
                    out.push(String::new());
                }
                continue;
            }
            let cleaned = trimmed
                .trim_start_matches('#')
                .trim()
                .replace("**", "")
                .replace('`', "");
            if let Some(item) = cleaned.strip_prefix("- ") {
                out.push(format!("• {item}"));
            } else {
                out.push(cleaned);
            }
        }
        out.join("\n").trim().to_string()
    }

    fn sync_update_ui(&mut self, ui: &AppWindow) {
        let state = ui.global::<AppState>();
        let Some(info) = &self.update_info else {
            return;
        };
        state.set_update_failed(false);
        state.set_update_failure_text(SharedString::default());
        state.set_latest_version(info.latest_version.clone().into());
        state.set_release_notes(Self::format_release_notes(&info.release_notes).into());

        let (action_mode, manual_reason) = if info.error.is_some() || info.private_hint.is_some() {
            ("none", String::new())
        } else {
            match &info.capability {
                UpdateCapability::VerifiedOneClickReady => ("one-click", String::new()),
                UpdateCapability::ManualDownloadOnly { reason } => ("manual", reason.clone()),
                UpdateCapability::UpToDate => ("none", String::new()),
            }
        };
        state.set_update_action_mode(action_mode.into());
        state.set_update_manual_reason(manual_reason.into());
        state.set_update_available(action_mode != "none");

        let (github_auth_status, github_auth_text) = if let Some(err) = &info.error {
            match err.kind {
                UpdateErrorKind::AuthInvalid | UpdateErrorKind::AuthForbidden => {
                    ("auth-error", err.message.clone())
                }
                UpdateErrorKind::RateLimited => ("rate-limited", err.message.clone()),
                UpdateErrorKind::Network => ("offline", err.message.clone()),
                UpdateErrorKind::ReleaseInvalid | UpdateErrorKind::VerifyFailed => (
                    "connected",
                    format!("Connected to GitHub — {}", err.message),
                ),
            }
        } else if let Some(hint) = &info.private_hint {
            ("token-needed", hint.clone())
        } else {
            (
                "connected",
                format!(
                    "Connected to GitHub — latest release {}.",
                    info.latest_version
                ),
            )
        };
        state.set_github_auth_status(github_auth_status.into());
        state.set_github_auth_text(github_auth_text.into());

        let (msg, level, ok) = if let Some(err) = &info.error {
            let lvl = match err.kind {
                UpdateErrorKind::RateLimited => "warn",
                UpdateErrorKind::AuthInvalid
                | UpdateErrorKind::AuthForbidden
                | UpdateErrorKind::Network
                | UpdateErrorKind::ReleaseInvalid
                | UpdateErrorKind::VerifyFailed => "error",
            };
            (err.message.clone(), lvl, false)
        } else if let Some(hint) = &info.private_hint {
            (hint.clone(), "warn", true)
        } else {
            match &info.capability {
                UpdateCapability::VerifiedOneClickReady => {
                    let mb = info.asset_size as f64 / (1024.0 * 1024.0);
                    let m = if info.asset_size > 0 {
                        format!("Update available: {} ({:.1} MB)", info.latest_version, mb)
                    } else {
                        format!("Update available: {}", info.latest_version)
                    };
                    (m, "ok", true)
                }
                UpdateCapability::ManualDownloadOnly { .. } => (
                    format!(
                        "Update available: {} (manual download required)",
                        info.latest_version
                    ),
                    "warn",
                    true,
                ),
                UpdateCapability::UpToDate => (
                    format!(
                        "Connected to GitHub — up to date ({}).",
                        info.latest_version
                    ),
                    "ok",
                    true,
                ),
            }
        };

        state.set_update_status_text(msg.clone().into());
        state.set_update_status_level(level.into());

        let cur_banner = state.get_banner_text().to_string();
        if self.update_check_manual
            || cur_banner.contains("GitHub")
            || cur_banner.contains("checking for updates")
        {
            state.set_banner_ok(ok);
            state.set_banner_text(msg.into());
            self.update_check_manual = false;
        }
    }

    fn is_setup_incomplete(&self) -> bool {
        let (deps_all_ready, _) = compute_deps_readiness(&self.deps);
        let (cloud_auth_ready, _) = self.resolve_cloud_auth();
        let tailscale_key_ready = self
            .config
            .get("TAILSCALE_AUTH_KEY")
            .map(|s| !s.trim().is_empty())
            .unwrap_or(false);
        !deps_all_ready || !cloud_auth_ready || !tailscale_key_ready
    }

    fn update_setup_incomplete(&self, ui: &AppWindow) {
        let (deps_all_ready, _) = compute_deps_readiness(&self.deps);
        let (cloud_auth_ready, cloud_auth_source) = self.resolve_cloud_auth();
        let tailscale_key_ready = self
            .config
            .get("TAILSCALE_AUTH_KEY")
            .map(|s| !s.trim().is_empty())
            .unwrap_or(false);
        let missing_summary = build_setup_missing_summary(
            self.provider,
            deps_all_ready,
            cloud_auth_ready,
            tailscale_key_ready,
        );

        let state = ui.global::<AppState>();
        state.set_deps_all_ready(deps_all_ready);
        state.set_cloud_auth_ready(cloud_auth_ready);
        state.set_cloud_auth_source(cloud_auth_source.into());
        state.set_tailscale_key_ready(tailscale_key_ready);
        state.set_setup_missing_summary(missing_summary.into());
    }

    fn resolve_cloud_auth(&self) -> (bool, &'static str) {
        match self.provider {
            Provider::Gcp => {
                let env_google_creds = std::env::var("GOOGLE_APPLICATION_CREDENTIALS").ok();
                resolve_gcp_cloud_auth(
                    &self.config,
                    env_google_creds.as_deref(),
                    self.status.exists,
                    self.gcp_disc.as_ref(),
                    &self.deps,
                    detect_gcloud_on_path(),
                )
            }
            Provider::Aws => self.resolve_aws_auth(),
        }
    }

    fn resolve_aws_auth(&self) -> (bool, &'static str) {
        let (detected, source) = detect_aws_credentials_source(&self.config);
        if detected {
            return (true, source);
        }
        if self.status.exists {
            return (true, "AWS CLI");
        }
        if let Some(disc) = &self.aws_disc {
            let has_auth_warn = disc.warnings.iter().any(|w| {
                let low = w.to_ascii_lowercase();
                low.contains("credential")
                    || low.contains("unable to locate")
                    || low.contains("no credentials")
                    || low.contains("auth")
                    || low.contains("access key")
            });
            if !has_auth_warn && (!disc.instances.is_empty() || !disc.disks.is_empty()) {
                return (true, "AWS CLI");
            }
        }
        (false, "")
    }

    fn utc_hms() -> String {
        let secs = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .map(|d| d.as_secs())
            .unwrap_or(0);
        let day_secs = secs % 86_400;
        let h = day_secs / 3600;
        let m = (day_secs % 3600) / 60;
        let s = day_secs % 60;
        format!("{h:02}:{m:02}:{s:02}")
    }

    fn append_ui_log(&mut self, level: &str, message: impl AsRef<str>) -> Option<AppendDelta> {
        let msg = message.as_ref();
        let tag = match level {
            "error" => "[ERROR] [UI]",
            "warn" => "[WARN] [UI]",
            "ok" => "[OK] [UI]",
            _ => "[UI]",
        };
        let ts = Self::utc_hms();
        self.append_log(format!("[{ts}] {tag} {msg}"))
    }

    fn push_ui_log(&mut self, ui: &AppWindow, level: &str, message: impl AsRef<str>) {
        if let Some(delta) = self.append_ui_log(level, message) {
            self.apply_log_delta(ui, &delta);
        }
    }

    fn push_ui_log_deferred(&mut self, ui: &AppWindow, level: &str, message: impl AsRef<str>) {
        if let Some(delta) = self.append_ui_log(level, message) {
            self.apply_log_delta_inner(ui, &delta, true);
        }
    }

    fn ascii_safe(s: &str) -> String {
        s.replace(['—', '–'], "-")
            .replace('·', "|")
            .replace('•', "*")
    }

    fn refresh_cached_secret_values(&mut self) {
        self.cached_secret_values = crate::redact::collect_secret_values(&self.config);
    }

    fn copy_log_line(&mut self, line: &str) {
        if line.is_empty() {
            return;
        }
        let clean = crate::redact::redact_secrets_with_values(
            &Self::ascii_safe(line),
            &self.cached_secret_values,
        );
        backend::copy_text_to_clipboard_async(
            self.tx.clone(),
            clean,
            1,
            ClipboardCopyKind::SingleLine,
        );
    }

    fn copy_ip_value(&mut self, ui: &AppWindow, label: &str, value: &str) {
        let trimmed = value.trim();
        let state = ui.global::<AppState>();
        if trimmed.is_empty() {
            let msg = format!("{label} is not available yet.");
            state.set_banner_ok(false);
            state.set_banner_text(msg.clone().into());
            self.show_toast(ui, false, msg);
            return;
        }
        match backend::copy_text_to_clipboard(trimmed) {
            Ok(()) => {
                let msg = format!("Copied {label} ({trimmed}) to clipboard.");
                state.set_banner_ok(true);
                state.set_banner_text(msg.clone().into());
                self.show_toast(ui, true, msg);
                self.push_ui_log(
                    ui,
                    "ui",
                    format!("Copied {label} ({trimmed}) to clipboard."),
                );
            }
            Err(err) => {
                let msg = format!("Failed to copy {label}: {err}");
                state.set_banner_ok(false);
                state.set_banner_text(msg.into());
                self.show_toast(ui, false, format!("Clipboard copy failed: {err}"));
            }
        }
    }

    fn copy_vm_public_ip(&mut self, ui: &AppWindow) {
        let ip = ui.global::<AppState>().get_vm_public_ip().to_string();
        self.copy_ip_value(ui, "Public IP", &ip);
    }

    fn copy_vm_tailscale_ip(&mut self, ui: &AppWindow) {
        let ip = ui.global::<AppState>().get_vm_tailscale_ip().to_string();
        self.copy_ip_value(ui, "Tailscale IP", &ip);
    }

    fn copy_secret_value(&mut self, ui: &AppWindow, label: &str, value: &str, empty_hint: &str) {
        let trimmed = value.trim();
        let state = ui.global::<AppState>();
        if trimmed.is_empty() {
            state.set_banner_ok(false);
            state.set_banner_text(empty_hint.into());
            self.show_toast(ui, false, empty_hint);
            return;
        }
        match backend::copy_text_to_clipboard(trimmed) {
            Ok(()) => {
                let msg = format!("Copied {label} to clipboard.");
                state.set_banner_ok(true);
                state.set_banner_text(msg.clone().into());
                self.show_toast(ui, true, msg);
                self.push_ui_log(ui, "ui", format!("Copied {label} to clipboard."));
            }
            Err(err) => {
                let msg = format!("Failed to copy {label}: {err}");
                state.set_banner_ok(false);
                state.set_banner_text(msg.into());
                self.show_toast(ui, false, format!("Clipboard copy failed: {err}"));
            }
        }
    }

    fn copy_sunshine_password(&mut self, ui: &AppWindow) {
        let pass = ui.global::<AppState>().get_sunshine_pass().to_string();
        self.copy_secret_value(
            ui,
            "Sunshine password",
            &pass,
            "Sunshine password is empty — set one in Config or create a VM to auto-generate it.",
        );
    }

    fn copy_win_password(&mut self, ui: &AppWindow) {
        let pass = ui.global::<AppState>().get_win_password().to_string();
        self.copy_secret_value(
            ui,
            "Windows Admin password",
            &pass,
            "Windows Admin password is empty — set one in Config or create a Windows VM to auto-generate it.",
        );
    }

    fn open_vm_rdp(&mut self, ui: &AppWindow) {
        let state = ui.global::<AppState>();
        if state.get_vm_os_mode_index() != 1 {
            let msg = "Remote Desktop (RDP) is only available for Windows VMs.";
            state.set_banner_ok(false);
            state.set_banner_text(msg.into());
            self.show_toast(ui, false, msg);
            return;
        }
        let ts_ip = state.get_vm_tailscale_ip().to_string();
        let pub_ip = state.get_vm_public_ip().to_string();
        let target = if !ts_ip.trim().is_empty() {
            ts_ip
        } else if !pub_ip.trim().is_empty() {
            pub_ip
        } else {
            let msg = "Tailscale IP is not ready yet — wait for Tailscale to come online before opening RDP.";
            state.set_banner_ok(false);
            state.set_banner_text(msg.into());
            self.show_toast(ui, false, msg);
            return;
        };
        match backend::launch_rdp(&target) {
            Ok(host) => {
                let msg = format!("Launched Remote Desktop (mstsc.exe) to {host}.");
                state.set_banner_ok(true);
                state.set_banner_text(msg.clone().into());
                self.show_toast(ui, true, msg);
                self.push_ui_log(ui, "ui", format!("Launched RDP to {host}."));
            }
            Err(err) => {
                let msg = format!("Cannot open RDP: {err}");
                state.set_banner_ok(false);
                state.set_banner_text(msg.clone().into());
                self.show_toast(ui, false, msg);
                self.push_ui_log(ui, "warn", format!("Blocked or failed RDP launch: {err}"));
            }
        }
    }

    fn open_vm_ssh(&mut self, ui: &AppWindow) {
        let state = ui.global::<AppState>();
        let ts_ip = state.get_vm_tailscale_ip().to_string();
        let pub_ip = state.get_vm_public_ip().to_string();
        let host = if !ts_ip.trim().is_empty() {
            ts_ip
        } else if !pub_ip.trim().is_empty() {
            pub_ip
        } else {
            let msg = "No VM IP is available yet — wait for the VM to start before opening SSH.";
            state.set_banner_ok(false);
            state.set_banner_text(msg.into());
            self.show_toast(ui, false, msg);
            return;
        };
        let windows_mode = state.get_vm_os_mode_index() == 1;
        match backend::launch_ssh_terminal(&host, windows_mode) {
            Ok(target) => {
                let msg = format!("Opened SSH terminal for {target}.");
                state.set_banner_ok(true);
                state.set_banner_text(msg.clone().into());
                self.show_toast(ui, true, msg);
                self.push_ui_log(ui, "ui", format!("Opened SSH terminal for {target}."));
            }
            Err(err) => {
                let msg = format!("Cannot open SSH terminal: {err}");
                state.set_banner_ok(false);
                state.set_banner_text(msg.clone().into());
                self.show_toast(ui, false, msg);
                self.push_ui_log(ui, "warn", format!("Failed to open SSH terminal: {err}"));
            }
        }
    }

    fn open_sunshine_ui(&mut self, ui: &AppWindow) {
        let state = ui.global::<AppState>();
        let ts_ip = state.get_vm_tailscale_ip().to_string();
        let pub_ip = state.get_vm_public_ip().to_string();
        let host = if !ts_ip.trim().is_empty() {
            ts_ip
        } else if !pub_ip.trim().is_empty() {
            pub_ip
        } else {
            let msg = "Tailscale IP is not ready yet — wait for Tailscale to come online before opening Sunshine UI.";
            state.set_banner_ok(false);
            state.set_banner_text(msg.into());
            self.show_toast(ui, false, msg);
            return;
        };
        match backend::open_sunshine_web_ui(&host) {
            Ok(url) => {
                let msg = format!("Opened Sunshine web UI ({url}) in default browser.");
                state.set_banner_ok(true);
                state.set_banner_text(msg.clone().into());
                self.show_toast(ui, true, msg);
                self.push_ui_log(ui, "ui", format!("Opened Sunshine web UI: {url}"));
            }
            Err(err) => {
                let msg = format!("Cannot open Sunshine UI: {err}");
                state.set_banner_ok(false);
                state.set_banner_text(msg.clone().into());
                self.show_toast(ui, false, msg);
                self.push_ui_log(
                    ui,
                    "warn",
                    format!("Blocked or failed Sunshine UI launch: {err}"),
                );
            }
        }
    }

    #[allow(clippy::too_many_arguments)]
    fn format_diagnostics_bundle_with_secrets<'a>(
        app_version: &str,
        env_path: &str,
        backend_bin: &str,
        provider_label: &str,
        vm_state: &str,
        vm_location: &str,
        machine: &str,
        os_mode: &str,
        storage: &str,
        streaming: &str,
        log_count: usize,
        logs: impl IntoIterator<Item = &'a str>,
        secret_values: &[String],
    ) -> String {
        let mut out = String::with_capacity(512 + log_count.saturating_mul(96));
        out.push_str("=== CloudRig Diagnostics Log ===\n");
        out.push_str(&format!("App Version : {}\n", app_version));
        out.push_str(&format!("Config File : {}\n", env_path));
        out.push_str(&format!("Backend Bin : {}\n", backend_bin));
        out.push_str(&format!("Provider    : {}\n", provider_label));
        out.push_str(&format!("VM State    : {}\n", vm_state));
        out.push_str(&format!(
            "Location    : {}\n",
            Self::ascii_safe(vm_location)
        ));
        out.push_str(&format!("Machine     : {}\n", Self::ascii_safe(machine)));
        out.push_str(&format!("OS Mode     : {}\n", Self::ascii_safe(os_mode)));
        out.push_str(&format!("Storage     : {}\n", Self::ascii_safe(storage)));
        out.push_str(&format!("Streaming   : {}\n", Self::ascii_safe(streaming)));
        out.push_str(&format!("Log Entries : {}\n", log_count));
        out.push_str("================================\n\n");
        for line in logs {
            out.push_str(&Self::ascii_safe(line));
            out.push('\n');
        }
        crate::redact::redact_secrets_with_values(&out, secret_values)
    }

    #[cfg(test)]
    #[allow(clippy::too_many_arguments)]
    fn format_diagnostics_bundle_from_fields(
        app_version: &str,
        env_path: &str,
        backend_bin: &str,
        provider_label: &str,
        vm_state: &str,
        vm_location: &str,
        machine: &str,
        os_mode: &str,
        storage: &str,
        streaming: &str,
        logs: &[String],
        config: &BTreeMap<String, String>,
    ) -> String {
        let secret_values = crate::redact::collect_secret_values(config);
        Self::format_diagnostics_bundle_with_secrets(
            app_version,
            env_path,
            backend_bin,
            provider_label,
            vm_state,
            vm_location,
            machine,
            os_mode,
            storage,
            streaming,
            logs.len(),
            logs.iter().map(String::as_str),
            &secret_values,
        )
    }

    fn format_diagnostics_bundle(&self, ui: &AppWindow) -> String {
        let state = ui.global::<AppState>();
        let backend_bin = if self.backend_bin_path.is_empty() {
            "unknown"
        } else {
            self.backend_bin_path.as_str()
        };
        Self::format_diagnostics_bundle_with_secrets(
            APP_VERSION,
            &self.env_path,
            backend_bin,
            self.provider.short_label(),
            &state.get_vm_state(),
            &state.get_vm_location(),
            &state.get_spec_machine_text(),
            &state.get_spec_os_text(),
            &state.get_spec_storage_text(),
            &state.get_spec_stream_text(),
            self.logs.len(),
            self.logs.iter_texts(),
            &self.cached_secret_values,
        )
    }

    fn copy_logs(&mut self, ui: &AppWindow) {
        if self.logs.is_empty() || self.copying_logs {
            return;
        }
        self.copying_logs = true;
        let bundle = self.format_diagnostics_bundle(ui);
        let line_count = self.logs.len();
        let state = ui.global::<AppState>();
        state.set_banner_ok(true);
        state.set_banner_text("Copying system & backend logs to clipboard...".into());
        backend::copy_text_to_clipboard_async(
            self.tx.clone(),
            bundle,
            line_count,
            ClipboardCopyKind::FullLogs,
        );
    }

    fn download_logs(&mut self, ui: &AppWindow) {
        if self.logs.is_empty() {
            return;
        }
        let default_name = format!("cloudrig-logs-{}.txt", Self::utc_hms().replace(':', ""));
        let Some(path) = rfd::FileDialog::new()
            .add_filter("Log / Text File", &["txt", "log"])
            .set_file_name(&default_name)
            .save_file()
        else {
            return;
        };
        let bundle = self.format_diagnostics_bundle(ui);
        let state = ui.global::<AppState>();
        match std::fs::write(&path, bundle) {
            Ok(()) => {
                let p_str = path.display().to_string();
                state.set_banner_ok(true);
                state.set_banner_text(format!("Saved diagnostic logs to {p_str}").into());
                self.push_ui_log(
                    ui,
                    "ok",
                    format!("Exported {} log lines to {p_str}", self.logs.len()),
                );
            }
            Err(err) => {
                state.set_banner_ok(false);
                state.set_banner_text(format!("Failed to save logs: {err}").into());
                self.push_ui_log(ui, "error", format!("Log export failed: {err}"));
            }
        }
    }

    fn append_log(&mut self, line: String) -> Option<AppendDelta> {
        let redacted = crate::redact::redact_secrets_with_values(&line, &self.cached_secret_values);
        self.logs.append(redacted)
    }

    fn push_log(&mut self, ui: &AppWindow, line: String) {
        if let Some(delta) = self.append_log(line) {
            self.apply_log_delta(ui, &delta);
        }
    }

    fn push_log_deferred(&mut self, ui: &AppWindow, line: String) {
        if let Some(delta) = self.append_log(line) {
            self.apply_log_delta_inner(ui, &delta, true);
        }
    }

    fn apply_log_delta(&mut self, ui: &AppWindow, delta: &AppendDelta) {
        self.apply_log_delta_inner(ui, delta, false);
    }

    fn apply_log_delta_inner(
        &mut self,
        ui: &AppWindow,
        delta: &AppendDelta,
        defer_dirty_rebuild: bool,
    ) {
        let state = ui.global::<AppState>();
        state.set_log_total_count(self.logs.len() as i32);
        state.set_log_error_count(self.logs.error_count() as i32);

        if state.get_active_tab() != LOGS_TAB_INDEX {
            self.all_logs_model_dirty = true;
            return;
        }

        if self.all_logs_model_dirty {
            if !defer_dirty_rebuild {
                self.rebuild_all_logs_model(ui);
            }
            return;
        }

        if apply_all_logs_delta(
            &self.all_logs_model,
            delta,
            self.log_filter_index,
            self.log_newest_first,
        ) {
            state.set_log_shown_count(self.all_logs_model.row_count() as i32);
        }
    }

    fn rebuild_all_logs_model(&mut self, ui: &AppWindow) {
        let filtered = self
            .logs
            .collect_rows(self.log_filter_index, self.log_newest_first);
        let shown_count = filtered.len() as i32;
        self.all_logs_model.set_vec(filtered);
        self.all_logs_model_dirty = false;

        let state = ui.global::<AppState>();
        state.set_log_total_count(self.logs.len() as i32);
        state.set_log_shown_count(shown_count);
        state.set_log_error_count(self.logs.error_count() as i32);
    }

    fn sync_log_models(&mut self, ui: &AppWindow) {
        self.rebuild_all_logs_model(ui);
    }
}

fn map_quota_row(q: &QuotaItem) -> QuotaRow {
    let label = if !q.name.is_empty() {
        q.name.clone()
    } else if !q.metric.is_empty() {
        q.metric.clone()
    } else {
        q.code.clone()
    };
    let scope = if !q.scope.is_empty() {
        q.scope.clone()
    } else {
        q.code.clone()
    };
    QuotaRow {
        label: label.into(),
        scope: scope.into(),
        limit_text: format!("{:.0} {}", q.limit, q.unit).trim().into(),
        usage_text: format!("{:.0}", q.usage).into(),
        ok: q.ok,
        note: q.note.clone().into(),
    }
}

fn format_money_value(currency: Currency, fx: f64, usd: f64) -> String {
    match currency {
        Currency::Myr => format!("RM {:.2}", usd * fx),
        Currency::Usd => format!("${:.2}", usd),
    }
}

fn format_total_money_value(
    currency: Currency,
    fx: f64,
    usd: f64,
    myr_override: Option<f64>,
) -> String {
    match currency {
        Currency::Myr => {
            let myr = myr_override.filter(|&v| v > 0.0).unwrap_or(usd * fx);
            format!("RM {:.2} (${:.2})", myr, usd)
        }
        Currency::Usd => format!("${:.2}", usd),
    }
}

fn format_gb_rate_value(currency: Currency, fx: f64, usd_per_gb: f64) -> String {
    match currency {
        Currency::Myr => format!("RM {:.2}/GB", usd_per_gb * fx),
        Currency::Usd => {
            if (usd_per_gb * 100.0).fract().abs() > 1e-6 {
                format!("${:.3}/GB", usd_per_gb)
            } else {
                format!("${:.2}/GB", usd_per_gb)
            }
        }
    }
}

fn gcp_disk_type_options_for(currency: Currency, fx: f64) -> Vec<String> {
    vec![
        format!(
            "Balanced SSD ({}/mo)",
            format_gb_rate_value(currency, fx, 0.10)
        ),
        format!(
            "Fast Performance SSD ({}/mo)",
            format_gb_rate_value(currency, fx, 0.17)
        ),
        format!(
            "Budget HDD ({}/mo)",
            format_gb_rate_value(currency, fx, 0.04)
        ),
    ]
}

fn aws_disk_type_options_for(currency: Currency, fx: f64) -> Vec<String> {
    vec![
        format!(
            "General Purpose SSD ({}/mo)",
            format_gb_rate_value(currency, fx, 0.08)
        ),
        format!(
            "Standard SSD ({}/mo)",
            format_gb_rate_value(currency, fx, 0.10)
        ),
        format!(
            "High-Speed IOPS SSD ({}/mo)",
            format_gb_rate_value(currency, fx, 0.125)
        ),
    ]
}

fn parse_standard_daily_hour(cron: &str) -> Option<i32> {
    let parts: Vec<&str> = cron.split_whitespace().collect();
    if parts.len() != 5 {
        return None;
    }
    let min: u32 = parts[0].parse().ok()?;
    let hour: i32 = parts[1].parse().ok()?;
    if min == 0 && (0..=23).contains(&hour) && parts[2] == "*" && parts[3] == "*" && parts[4] == "*"
    {
        Some(hour)
    } else {
        None
    }
}

fn timezone_index_from_iana(tz: &str) -> i32 {
    let trimmed = tz.trim();
    PRESET_TIMEZONES
        .iter()
        .position(|&p| p.eq_ignore_ascii_case(trimmed))
        .map(|i| i as i32)
        .unwrap_or(CUSTOM_TIMEZONE_INDEX)
}

fn format_12h_time(hour: i32, minute: u32) -> String {
    let h24 = hour.rem_euclid(24);
    let (h12, meridiem) = match h24 {
        0 => (12, "AM"),
        1..=11 => (h24, "AM"),
        12 => (12, "PM"),
        _ => (h24 - 12, "PM"),
    };
    format!("{h12}:{minute:02} {meridiem}")
}

fn format_schedule_preview_for_provider(
    cron: &str,
    tz: &str,
    provider_label: &str,
    is_aws: bool,
) -> String {
    let tz_clean = tz.trim();
    let tz_display = if tz_clean.is_empty() {
        "timezone not set"
    } else {
        tz_clean
    };
    let trimmed = cron.trim();
    if validation::validate_cron(trimmed, is_aws).is_some() {
        return "Schedule preview: Enter a valid 5-field cron expression (e.g. 0 4 * * *).".into();
    }
    let parts: Vec<&str> = trimmed.split_whitespace().collect();
    if let (Ok(min), Ok(hour)) = (parts[0].parse::<u32>(), parts[1].parse::<i32>()) {
        if parts[2] == "*"
            && parts[3] == "*"
            && parts[4] == "*"
            && min <= 59
            && (0..=23).contains(&hour)
        {
            let t = format_12h_time(hour, min);
            return format!(
                "Schedule preview: Stops your {provider_label} VM every day at {t} ({tz_display})."
            );
        }
    }
    format!("Schedule preview: Custom schedule ({trimmed}) in {tz_display}.")
}

pub(crate) fn validate_disk_resize_input(raw: &str, current_size_gb: i32) -> Result<i32, String> {
    let trimmed = raw.trim();
    if trimmed.is_empty() {
        return Err("Enter a new size in GB.".to_string());
    }
    let parsed = trimmed
        .parse::<i32>()
        .map_err(|_| "Enter a whole number of GB (e.g. 200).".to_string())?;
    if parsed <= 0 {
        return Err("Disk size must be greater than 0 GB.".to_string());
    }
    if current_size_gb > 0 && parsed <= current_size_gb {
        return Err(format!(
            "New size must be larger than the current {current_size_gb} GB (cloud disks cannot be shrunk)."
        ));
    }
    Ok(parsed)
}

#[cfg(test)]
fn format_schedule_preview(cron: &str, tz: &str) -> String {
    format_schedule_preview_for_provider(cron, tz, "GCP", false)
}

pub(crate) fn compute_deps_readiness(deps: &[DepStatus]) -> (bool, String) {
    if deps.is_empty() {
        return (false, "Checking...".to_string());
    }
    let required: Vec<&DepStatus> = deps
        .iter()
        .filter(|d| {
            let name = d.name.to_ascii_lowercase();
            name == "moonlight" || name == "tailscale"
        })
        .collect();
    let check_set: Vec<&DepStatus> = if required.is_empty() {
        deps.iter().collect()
    } else {
        required
    };
    let total = check_set.len();
    let broken_count = check_set.iter().filter(|d| d.broken).count();
    let ready_count = check_set
        .iter()
        .filter(|d| d.installed && !d.broken)
        .count();

    if ready_count == total {
        (true, format!("✓ {ready_count}/{total} Ready"))
    } else if broken_count > 0 {
        (
            false,
            format!("{ready_count}/{total} Ready · Repair Needed"),
        )
    } else {
        (false, format!("{ready_count}/{total} Required Installed"))
    }
}

pub(crate) fn resolve_aws_shared_paths(
    is_windows: bool,
    shared_creds_env: Option<&str>,
    shared_cfg_env: Option<&str>,
    home_env: Option<&str>,
    userprofile_env: Option<&str>,
) -> (Option<std::path::PathBuf>, Option<std::path::PathBuf>) {
    let non_empty = |v: Option<&str>| {
        v.filter(|s| !s.trim().is_empty())
            .map(std::path::PathBuf::from)
    };
    let home_dir = if is_windows {
        non_empty(userprofile_env).or_else(|| non_empty(home_env))
    } else {
        non_empty(home_env).or_else(|| non_empty(userprofile_env))
    };
    let shared_creds = non_empty(shared_creds_env).or_else(|| {
        home_dir
            .as_ref()
            .map(|h| h.join(".aws").join("credentials"))
    });
    let shared_cfg = non_empty(shared_cfg_env)
        .or_else(|| home_dir.as_ref().map(|h| h.join(".aws").join("config")));
    (shared_creds, shared_cfg)
}

pub(crate) fn resolve_aws_profile<'a>(
    aws_profile_env: Option<&'a str>,
    aws_default_profile_env: Option<&'a str>,
) -> &'a str {
    aws_profile_env
        .map(str::trim)
        .filter(|s| !s.is_empty())
        .or_else(|| {
            aws_default_profile_env
                .map(str::trim)
                .filter(|s| !s.is_empty())
        })
        .unwrap_or("default")
}

fn parse_ini_section_header(line: &str) -> Option<&str> {
    let rest = line.strip_prefix('[')?;
    let end = rest.find(']')?;
    let trailing = rest[end + 1..].trim();
    if !trailing.is_empty() && !trailing.starts_with('#') && !trailing.starts_with(';') {
        return None;
    }
    Some(rest[..end].trim())
}

fn config_section_matches_profile(header: &str, profile: &str) -> bool {
    if profile == "default" && header == "default" {
        return true;
    }
    if let Some(rest) = header.strip_prefix("profile") {
        if rest.starts_with(char::is_whitespace) && rest.trim() == profile {
            return true;
        }
    }
    false
}

pub(crate) fn detect_gcloud_on_path() -> bool {
    let Some(path_var) = std::env::var_os("PATH") else {
        return false;
    };
    for dir in std::env::split_paths(&path_var) {
        for bin in ["gcloud", "gcloud.cmd", "gcloud.exe"] {
            if dir.join(bin).is_file() {
                return true;
            }
        }
    }
    false
}

fn ini_profile_has_aws_credentials(content: &str, profile: &str, is_config: bool) -> bool {
    let mut in_active_section = false;
    let mut has_access_key = false;
    let mut has_secret_key = false;
    let mut has_cred_process = false;
    let mut has_sso_start_url = false;
    let mut has_sso_session = false;
    let mut has_role_arn = false;

    for raw_line in content.trim_start_matches('\u{feff}').lines() {
        let l = raw_line.trim();
        if l.is_empty() || l.starts_with('#') || l.starts_with(';') {
            continue;
        }
        if let Some(header) = parse_ini_section_header(l) {
            in_active_section = if is_config {
                config_section_matches_profile(header, profile)
            } else {
                header == profile
            };
            continue;
        }
        if !in_active_section {
            continue;
        }
        if let Some((k, v)) = l.split_once('=') {
            let key = k.trim().to_ascii_lowercase();
            let non_empty = !v.trim().is_empty();
            match key.as_str() {
                "aws_access_key_id" => has_access_key = non_empty,
                "aws_secret_access_key" => has_secret_key = non_empty,
                "credential_process" => has_cred_process = non_empty,
                "sso_start_url" if is_config => has_sso_start_url = non_empty,
                "sso_session" if is_config => has_sso_session = non_empty,
                "role_arn" if is_config => has_role_arn = non_empty,
                _ => {}
            }
        }
    }

    (has_access_key && has_secret_key)
        || has_cred_process
        || (is_config && (has_sso_start_url || has_sso_session || has_role_arn))
}

pub(crate) fn resolve_gcp_cloud_auth(
    config: &BTreeMap<String, String>,
    env_google_creds: Option<&str>,
    status_exists: bool,
    gcp_disc: Option<&GcpDiscovery>,
    deps: &[DepStatus],
    gcloud_on_path: bool,
) -> (bool, &'static str) {
    let has_project = config
        .get("GCP_PROJECT")
        .map(|s| !s.trim().is_empty())
        .unwrap_or(false);
    if !has_project {
        return (false, "");
    }

    if config
        .get("GCP_CREDENTIALS_FILE")
        .map(|s| !s.trim().is_empty())
        .unwrap_or(false)
    {
        return (true, "Service Account JSON");
    }

    if env_google_creds
        .map(|s| !s.trim().is_empty())
        .unwrap_or(false)
    {
        return (true, "Env Credentials");
    }

    if status_exists {
        return (true, "gcloud CLI");
    }

    if let Some(disc) = gcp_disc {
        let has_auth_warn = disc.warnings.iter().any(|w| {
            let low = w.to_ascii_lowercase();
            low.contains("credential")
                || low.contains("auth")
                || low.contains("token")
                || low.contains("gcloud")
                || low.contains("permission")
                || low.contains("unauthenticated")
                || low.contains("401")
        });
        if has_auth_warn {
            return (false, "");
        }
        if !disc.zones.is_empty()
            || !disc.presets.is_empty()
            || !disc.instances.is_empty()
            || !disc.disks.is_empty()
            || !disc.snapshots.is_empty()
        {
            return (true, "gcloud CLI");
        }
    }

    if let Some(gcloud_dep) = deps.iter().find(|d| d.name.eq_ignore_ascii_case("gcloud")) {
        if gcloud_dep.installed && !gcloud_dep.broken {
            return (true, "gcloud CLI");
        }
        return (false, "");
    }

    if gcloud_on_path {
        return (true, "gcloud CLI");
    }

    (false, "")
}

pub(crate) fn build_setup_missing_summary(
    provider: Provider,
    deps_all_ready: bool,
    cloud_auth_ready: bool,
    tailscale_key_ready: bool,
) -> String {
    let mut missing: Vec<String> = Vec::new();
    if !deps_all_ready {
        missing.push("install required local tools (Moonlight & Tailscale)".to_string());
    }
    if !cloud_auth_ready {
        missing.push(format!(
            "connect {} cloud credentials",
            provider.short_label()
        ));
    }
    if !tailscale_key_ready {
        missing.push("add a Tailscale Auth Key".to_string());
    }
    match missing.len() {
        0 => String::new(),
        1 => format!("Finish setup to get started: {}.", missing[0]),
        2 => format!(
            "Finish setup to get started: {} and {}.",
            missing[0], missing[1]
        ),
        _ => format!(
            "Finish setup to get started: {}, {}, and {}.",
            missing[0], missing[1], missing[2]
        ),
    }
}

pub(crate) fn detect_aws_credentials_source(
    config: &BTreeMap<String, String>,
) -> (bool, &'static str) {
    let env_key = std::env::var("AWS_ACCESS_KEY_ID").ok();
    let env_secret = std::env::var("AWS_SECRET_ACCESS_KEY").ok();
    let shared_creds_env = std::env::var("AWS_SHARED_CREDENTIALS_FILE").ok();
    let shared_cfg_env = std::env::var("AWS_CONFIG_FILE").ok();
    let home_env = std::env::var("HOME").ok();
    let userprofile_env = std::env::var("USERPROFILE").ok();
    let (shared_creds, shared_cfg) = resolve_aws_shared_paths(
        cfg!(windows),
        shared_creds_env.as_deref(),
        shared_cfg_env.as_deref(),
        home_env.as_deref(),
        userprofile_env.as_deref(),
    );
    let aws_profile_env = std::env::var("AWS_PROFILE").ok();
    let aws_default_profile_env = std::env::var("AWS_DEFAULT_PROFILE").ok();
    let active_profile = resolve_aws_profile(
        aws_profile_env.as_deref(),
        aws_default_profile_env.as_deref(),
    );
    resolve_aws_credentials_in(
        config,
        env_key.as_deref(),
        env_secret.as_deref(),
        shared_creds.as_deref(),
        shared_cfg.as_deref(),
        active_profile,
    )
}

#[cfg(test)]
pub(crate) fn has_aws_credentials_in(
    config: &BTreeMap<String, String>,
    env_key: Option<&str>,
    env_secret: Option<&str>,
    credentials_path: Option<&std::path::Path>,
    config_path: Option<&std::path::Path>,
    profile: &str,
) -> bool {
    resolve_aws_credentials_in(
        config,
        env_key,
        env_secret,
        credentials_path,
        config_path,
        profile,
    )
    .0
}

pub(crate) fn resolve_aws_credentials_in(
    config: &BTreeMap<String, String>,
    env_key: Option<&str>,
    env_secret: Option<&str>,
    credentials_path: Option<&std::path::Path>,
    config_path: Option<&std::path::Path>,
    profile: &str,
) -> (bool, &'static str) {
    let cfg_key = config
        .get("AWS_ACCESS_KEY_ID")
        .map(|s| s.trim())
        .unwrap_or("");
    let cfg_secret = config
        .get("AWS_SECRET_ACCESS_KEY")
        .map(|s| s.trim())
        .unwrap_or("");
    if !cfg_key.is_empty() && !cfg_secret.is_empty() {
        return (true, "Access Keys");
    }
    if env_key.map(|s| !s.trim().is_empty()).unwrap_or(false)
        && env_secret.map(|s| !s.trim().is_empty()).unwrap_or(false)
    {
        return (true, "Env Keys");
    }
    let active_profile = {
        let trimmed = profile.trim();
        if trimmed.is_empty() {
            "default"
        } else {
            trimmed
        }
    };
    if let Some(path) = credentials_path {
        if let Ok(content) = std::fs::read_to_string(path) {
            if ini_profile_has_aws_credentials(&content, active_profile, false) {
                return (true, "AWS CLI");
            }
        }
    }
    if let Some(path) = config_path {
        if let Ok(content) = std::fs::read_to_string(path) {
            if ini_profile_has_aws_credentials(&content, active_profile, true) {
                return (true, "AWS CLI");
            }
        }
    }
    (false, "")
}

/// Parses an RFC 3339 timestamp (e.g. `2026-12-12T18:15:30Z`,
/// `2026-12-12T10:15:30.123-08:00`) into Unix epoch seconds (UTC).
pub(crate) fn parse_rfc3339_to_unix_secs(raw: &str) -> Option<i64> {
    let s = raw.trim();
    if s.len() < 20 {
        return None;
    }
    let bytes = s.as_bytes();
    if bytes[4] != b'-'
        || bytes[7] != b'-'
        || (bytes[10] != b'T' && bytes[10] != b't' && bytes[10] != b' ')
    {
        return None;
    }
    if bytes[13] != b':' || bytes[16] != b':' {
        return None;
    }
    let year: i64 = s.get(0..4)?.parse().ok()?;
    let month: u32 = s.get(5..7)?.parse().ok()?;
    let day: u32 = s.get(8..10)?.parse().ok()?;
    let hour: u32 = s.get(11..13)?.parse().ok()?;
    let min: u32 = s.get(14..16)?.parse().ok()?;
    let sec: u32 = s.get(17..19)?.parse().ok()?;

    if !(1..=12).contains(&month) || !(1..=31).contains(&day) || hour > 23 || min > 59 || sec > 60 {
        return None;
    }

    let mut rest = &s[19..];
    // Skip optional fractional seconds (.123456)
    if let Some(after_dot) = rest.strip_prefix('.') {
        let frac_len = after_dot.bytes().take_while(|b| b.is_ascii_digit()).count();
        if frac_len == 0 {
            return None;
        }
        rest = &after_dot[frac_len..];
    }

    let offset_secs: i64 = if rest == "Z" || rest == "z" {
        0
    } else if rest.len() == 6
        && (rest.starts_with('+') || rest.starts_with('-'))
        && rest.as_bytes()[3] == b':'
    {
        let sign = if rest.starts_with('-') { -1 } else { 1 };
        let oh: i64 = rest.get(1..3)?.parse().ok()?;
        let om: i64 = rest.get(4..6)?.parse().ok()?;
        if oh > 23 || om > 59 {
            return None;
        }
        sign * (oh * 3600 + om * 60)
    } else {
        return None;
    };

    // Howard Hinnant's civil-to-days algorithm (days since 1970-01-01)
    let y = year - if month <= 2 { 1 } else { 0 };
    let era = if y >= 0 { y } else { y - 399 } / 400;
    let yoe = (y - era * 400) as u32;
    let m = month;
    let doy = (153 * (if m > 2 { m - 3 } else { m + 9 }) + 2) / 5 + day - 1;
    let doe = yoe * 365 + yoe / 4 - yoe / 100 + doy;
    let days = era * 146_097 + (doe as i64) - 719_468;

    let utc_secs =
        days * 86_400 + (hour as i64) * 3600 + (min as i64) * 60 + (sec as i64) - offset_secs;
    Some(utc_secs)
}

fn build_restart_command(exe_path: &std::path::Path) -> std::process::Command {
    let mut cmd = std::process::Command::new(exe_path);
    if let Some(dir) = exe_path.parent().filter(|d| !d.as_os_str().is_empty()) {
        cmd.current_dir(dir);
    }
    cmd
}

fn restart_or_rollback(
    exe_path: &std::path::Path,
    spawn_fn: impl FnOnce(&std::path::Path) -> std::io::Result<()>,
) -> Result<(), String> {
    match spawn_fn(exe_path) {
        Ok(()) => Ok(()),
        Err(spawn_err) => {
            let old_path = updater::append_path_suffix(exe_path, ".old");
            if old_path.exists() {
                match updater::replace_file_atomic(&old_path, exe_path) {
                    Ok(()) => Err(format!(
                        "Failed to restart updated CloudRig ({spawn_err}). Restored previous binary."
                    )),
                    Err(rb_err) => Err(format!(
                        "Failed to restart updated CloudRig ({spawn_err}) and failed to restore backup ({rb_err})."
                    )),
                }
            } else {
                Err(format!(
                    "Failed to restart updated CloudRig ({spawn_err}); no .old backup found."
                ))
            }
        }
    }
}

pub(crate) fn parse_log_line(line: &str) -> (bool, String) {
    let bytes = line.as_bytes();
    let has_ts = bytes.len() >= 10
        && bytes[0] == b'['
        && bytes[1].is_ascii_digit()
        && bytes[2].is_ascii_digit()
        && bytes[3] == b':'
        && bytes[4].is_ascii_digit()
        && bytes[5].is_ascii_digit()
        && bytes[6] == b':'
        && bytes[7].is_ascii_digit()
        && bytes[8].is_ascii_digit()
        && bytes[9] == b']'
        && line.is_char_boundary(10);
    let body = if has_ts {
        line.get(10..).unwrap_or("").trim().to_string()
    } else {
        line.trim().to_string()
    };
    (has_ts, body)
}

fn attachable_preset_prices(p: &GcpPreset, gpu_count: f64) -> (f64, f64) {
    if gpu_count <= 1.001 || p.effective_built_in() {
        return (p.est_spot_usd_per_hour, p.est_ondemand_usd_per_hour);
    }
    if p.gpu_spot_usd_per_hour <= 0.0 || p.est_spot_usd_per_hour <= 0.0 {
        return (0.0, 0.0);
    }
    let gpu_spot = p.gpu_spot_usd_per_hour;
    let cpu_ram_spot = (p.est_spot_usd_per_hour - gpu_spot).max(0.0);
    let spot_usd = cpu_ram_spot + gpu_spot * gpu_count;
    let ondemand_usd = if p.est_ondemand_usd_per_hour > 0.0 {
        p.est_ondemand_usd_per_hour * (spot_usd / p.est_spot_usd_per_hour)
    } else {
        0.0
    };
    (spot_usd, ondemand_usd)
}

pub(crate) fn estimate_vm_hourly_usd(
    provider: Provider,
    gcp_disc: Option<&GcpDiscovery>,
    aws_disc: Option<&AwsDiscovery>,
    machine_type: &str,
    gpu_type: &str,
    gpu_count: f64,
    spot: bool,
) -> f64 {
    match provider {
        Provider::Gcp => {
            if let Some(disc) = gcp_disc {
                let matched = disc
                    .presets
                    .iter()
                    .find(|p| {
                        p.machine_type == machine_type
                            && (gpu_type.is_empty() || p.gpu_type == gpu_type)
                    })
                    .or_else(|| disc.presets.iter().find(|p| p.machine_type == machine_type));
                if let Some(p) = matched {
                    let effective_gpu_count = if gpu_count > 0.0 { gpu_count } else { 1.0 };
                    let (spot_usd, ondemand_usd) = attachable_preset_prices(p, effective_gpu_count);
                    return if spot { spot_usd } else { ondemand_usd };
                }
            }
            0.0
        }
        Provider::Aws => {
            if let Some(disc) = aws_disc {
                if let Some(p) = disc.presets.iter().find(|p| p.machine_type == machine_type) {
                    return if spot {
                        p.est_spot_usd_per_hour
                    } else {
                        p.est_ondemand_usd_per_hour
                    };
                }
            }
            0.0
        }
    }
}

#[cfg(test)]
pub(crate) use tests::run_on_slint_thread;

#[cfg(test)]
mod tests {
    use super::*;
    use crate::state::StructuredError;
    use crate::state::{AwsPreset, GcpPreset};
    use slint::platform::software_renderer::{MinimalSoftwareWindow, RepaintBufferType};
    use slint::platform::{Platform, WindowAdapter};
    use slint::Model;
    use std::fs;
    use std::panic::{catch_unwind, resume_unwind, AssertUnwindSafe};
    use std::path::PathBuf;
    use std::sync::atomic::{AtomicU64, AtomicUsize, Ordering};
    use std::sync::{mpsc as std_mpsc, OnceLock};
    use std::time::{SystemTime, UNIX_EPOCH};

    static TEMP_COUNTER: AtomicU64 = AtomicU64::new(0);

    #[test]
    fn app_controller_new_is_non_blocking_and_initializes_async_fields() {
        let start = Instant::now();
        let ctrl = AppController::new();
        let elapsed = start.elapsed();

        assert!(
            elapsed < Duration::from_millis(50),
            "AppController::new() blocked for {:?}",
            elapsed
        );
        assert!(!ctrl.backend_ok);
        assert!(ctrl.backend_bin_path.is_empty());
        assert!(!ctrl.copying_logs);
    }

    struct HeadlessPlatform;

    impl Platform for HeadlessPlatform {
        fn create_window_adapter(&self) -> Result<Rc<dyn WindowAdapter>, slint::PlatformError> {
            Ok(MinimalSoftwareWindow::new(RepaintBufferType::ReusedBuffer))
        }
    }

    type UiJob = Box<dyn FnOnce() + Send + 'static>;

    fn run_on_ui_thread<F: FnOnce() + Send + 'static>(f: F) {
        static UI_TX: OnceLock<std_mpsc::Sender<UiJob>> = OnceLock::new();
        let tx = UI_TX.get_or_init(|| {
            let (job_tx, job_rx) = std_mpsc::channel::<UiJob>();
            std::thread::spawn(move || {
                let _ = slint::platform::set_platform(Box::new(HeadlessPlatform));
                while let Ok(job) = job_rx.recv() {
                    job();
                }
            });
            job_tx
        });
        let (done_tx, done_rx) = std_mpsc::channel::<std::thread::Result<()>>();
        tx.send(Box::new(move || {
            let res = catch_unwind(AssertUnwindSafe(f));
            let _ = done_tx.send(res);
        }))
        .expect("UI test thread stopped");
        if let Err(payload) = done_rx.recv().expect("UI test thread panicked") {
            resume_unwind(payload);
        }
    }

    pub(crate) fn run_on_slint_thread<F>(f: F)
    where
        F: FnOnce(AppWindow) + Send + 'static,
    {
        run_on_ui_thread(move || {
            let ui = AppWindow::new().expect("create headless AppWindow");
            f(ui);
        });
    }

    fn new_test_controller() -> AppController {
        let mut ctrl = AppController::new();
        ctrl.backend_ok = true;
        ctrl
    }

    fn setup_ui_and_controller() -> (AppWindow, AppController) {
        let ui = AppWindow::new().expect("headless AppWindow should initialize");
        let mut ctrl = AppController::new();
        ctrl.backend_ok = true;
        ui.global::<AppState>().set_backend_ok(true);
        (ui, ctrl)
    }

    #[test]
    fn settings_saved_never_clears_action_in_flight_or_busy() {
        run_on_ui_thread(|| {
            let (ui, mut ctrl) = setup_ui_and_controller();

            ctrl.action_in_flight = true;
            ctrl.saving_config_count = 1;
            ctrl.sync_busy_state(&ui);
            assert!(ui.global::<AppState>().get_busy());
            assert!(ui.global::<AppState>().get_saving_config());

            ctrl.tx
                .send(BackendEvent::SettingsSaved {
                    section: "machine".into(),
                    ok: true,
                    message: "Provisioning Mode saved to .env".into(),
                    detail: "Saved 1 key".into(),
                    refresh_cloud: false,
                })
                .unwrap();
            ctrl.poll_events(&ui);

            assert!(ctrl.action_in_flight);
            assert_eq!(ctrl.saving_config_count, 0);
            assert!(ui.global::<AppState>().get_busy());
            assert!(!ui.global::<AppState>().get_saving_config());
        });
    }

    #[test]
    fn save_and_create_box_starts_action_only_when_save_succeeds() {
        run_on_ui_thread(|| {
            let (ui, mut ctrl) = setup_ui_and_controller();

            // Simulate failure first: post_save_action should clear and NOT start an action.
            ctrl.saving_config_count = 1;
            ctrl.post_save_action = PostSaveAction::CreateBox;
            ctrl.sync_busy_state(&ui);

            ctrl.tx
                .send(BackendEvent::SettingsSaved {
                    section: "all".into(),
                    ok: false,
                    message: "Failed to save All settings".into(),
                    detail: "disk full".into(),
                    refresh_cloud: false,
                })
                .unwrap();
            ctrl.poll_events(&ui);

            assert!(!ctrl.action_in_flight);
            assert!(!ui.global::<AppState>().get_busy());
            assert!(!ui.global::<AppState>().get_saving_config());
            assert_eq!(ctrl.post_save_action, PostSaveAction::None);
            assert!(!ui.global::<AppState>().get_banner_ok());
            assert!(ui.global::<AppState>().get_toast_visible());

            // Simulate success: post_save_action should trigger create_box -> start_action.
            ctrl.saving_config_count = 1;
            ctrl.post_save_action = PostSaveAction::CreateBox;
            ctrl.sync_busy_state(&ui);

            ctrl.tx
                .send(BackendEvent::SettingsSaved {
                    section: "all".into(),
                    ok: true,
                    message: "All settings saved to .env".into(),
                    detail: "Saved".into(),
                    refresh_cloud: false,
                })
                .unwrap();
            ctrl.poll_events(&ui);

            assert!(ctrl.action_in_flight);
            assert!(ui.global::<AppState>().get_busy());
            assert!(!ui.global::<AppState>().get_saving_config());
            assert_eq!(ctrl.post_save_action, PostSaveAction::None);
        });
    }

    #[test]
    fn start_action_and_install_dep_log_warning_when_rejected_by_busy_lanes() {
        run_on_ui_thread(|| {
            let (ui, mut ctrl) = setup_ui_and_controller();

            ctrl.dep_installing = true;
            ctrl.sync_busy_state(&ui);
            let before = ctrl.logs.len();

            ctrl.start_action(&ui, vec!["gcp".into(), "create".into()], "Create Box");

            assert!(!ctrl.action_in_flight);
            assert_eq!(ctrl.logs.len(), before + 1);
            let last_log = ctrl.logs.iter_texts().last().unwrap();
            assert!(last_log.contains("[WARN]"));
            assert!(last_log.contains("Ignored action 'Create Box'"));

            // Also verify on_install_dep rejects when action_in_flight is true.
            ctrl.dep_installing = false;
            ctrl.action_in_flight = true;
            ctrl.sync_busy_state(&ui);
            let ctrl_rc = Rc::new(RefCell::new(ctrl));
            AppController::bind_callbacks(&ui, &ctrl_rc);
            let before_dep = ctrl_rc.borrow().logs.len();
            ui.global::<AppLogic>().invoke_install_dep(
                "MoonlightGameStreamingProject.Moonlight".into(),
                "Moonlight".into(),
                false,
            );
            let c = ctrl_rc.borrow();
            assert!(!c.dep_installing);
            assert_eq!(c.logs.len(), before_dep + 1);
            let last_dep_log = c.logs.iter_texts().last().unwrap();
            assert!(last_dep_log.contains("[WARN]"));
            assert!(last_dep_log.contains("Ignored dependency install 'Moonlight'"));
        });
    }

    #[test]
    fn cancel_dep_install_clears_busy_state_and_drops_stale_events() {
        run_on_ui_thread(|| {
            let (ui, mut ctrl) = setup_ui_and_controller();
            let action_id = ctrl.allocate_action_id();
            let proc_handle = backend::ActiveProcess::new();
            ctrl.active_action_id = Some(action_id);
            ctrl.dep_installing = true;
            ctrl.active_process = Some(std::sync::Arc::clone(&proc_handle));
            ctrl.sync_busy_state(&ui);
            {
                let state = ui.global::<AppState>();
                state.set_dep_installing_name("Moonlight".into());
                state.set_dep_install_progress(0.35);
                state.set_dep_install_percent(35);
                state.set_dep_install_text("Downloading Moonlight (35%)...".into());
                state.set_banner_text("Downloading Moonlight (35%)...".into());
            }

            let ctrl_rc = Rc::new(RefCell::new(ctrl));
            AppController::bind_callbacks(&ui, &ctrl_rc);
            let before_logs = ctrl_rc.borrow().logs.len();

            ui.global::<AppLogic>().invoke_cancel_dep_install();

            assert!(proc_handle.is_cancelled());
            {
                let c = ctrl_rc.borrow();
                assert!(!c.dep_installing);
                assert!(c.active_action_id.is_none());
                assert!(c.active_process.is_none());
                assert_eq!(c.logs.len(), before_logs + 1);
                let last_log = c.logs.iter_texts().last().unwrap();
                assert!(last_log.contains("[WARN]"));
                assert!(last_log.contains("Cancelled") || last_log.contains("cancelled"));
            }
            {
                let state = ui.global::<AppState>();
                assert!(!state.get_dep_installing());
                assert!(!state.get_busy());
                assert_eq!(state.get_dep_installing_name().as_str(), "");
                assert_eq!(state.get_dep_install_percent(), 0);
                assert_eq!(state.get_dep_install_progress(), 0.0);
                assert_eq!(state.get_dep_install_text().as_str(), "");
                assert!(state
                    .get_banner_text()
                    .as_str()
                    .contains("Cancelled Moonlight installation"));
            }

            // Late DepInstallProgress and ActionFinished events for the cancelled action
            // must be ignored so they cannot re-lock `dep_installing` or clobber the banner.
            {
                let mut c = ctrl_rc.borrow_mut();
                c.tx.send(BackendEvent::DepInstallProgress {
                    action_id,
                    tool_name: "Moonlight".into(),
                    percent: 80,
                    stage: "Installing Moonlight...".into(),
                })
                .unwrap();
                c.tx.send(BackendEvent::ActionFinished {
                    action_id,
                    ok: false,
                    cancelled: true,
                    message: "Stale cancelled event".into(),
                    error: Some(StructuredError {
                        message: String::new(),

                        code: None,

                        category: None,

                        hint: Some("Should be dropped".into()),

                        recovery: None,
                    }),
                })
                .unwrap();
                c.poll_events(&ui);
                assert!(!c.dep_installing);
            }
            let state = ui.global::<AppState>();
            assert!(!state.get_dep_installing());
            assert!(!state.get_busy());
            assert_eq!(state.get_dep_install_percent(), 0);
            assert!(state
                .get_banner_text()
                .as_str()
                .contains("Cancelled Moonlight installation"));
            assert_eq!(state.get_error_hint().as_str(), "");
        });
    }

    #[test]
    fn save_and_sync_cloud_defers_refresh_until_settings_saved() {
        run_on_ui_thread(|| {
            let (ui, ctrl) = setup_ui_and_controller();
            let ctrl_rc = Rc::new(RefCell::new(ctrl));
            AppController::bind_callbacks(&ui, &ctrl_rc);

            ui.global::<AppLogic>().invoke_save_and_sync_cloud();

            let c = ctrl_rc.borrow();
            assert_eq!(c.saving_config_count, 1);
            assert_eq!(c.post_save_action, PostSaveAction::RefreshCloud);
            assert!(!c.action_in_flight);
            assert!(!ui.global::<AppState>().get_busy());
            assert!(ui.global::<AppState>().get_saving_config());
            // refresh_all must NOT have run yet before SettingsSaved arrives.
            assert!(
                !c.logs
                    .iter_texts()
                    .any(|l| l.contains("Syncing GCP cloud status")),
                "refresh_all should wait for SettingsSaved"
            );
        });
    }

    struct FakeBackend {
        dir: PathBuf,
        slots_dir: PathBuf,
    }

    impl FakeBackend {
        fn new() -> Self {
            let id = TEMP_COUNTER.fetch_add(1, Ordering::Relaxed);
            let dir = std::env::temp_dir().join(format!(
                "cloudrig-gui-test-{}-{}",
                std::process::id(),
                id
            ));
            let slots_dir = dir.join("slots");
            std::fs::create_dir_all(&slots_dir).expect("create temp slots dir");

            #[cfg(unix)]
            let script_path = {
                use std::os::unix::fs::PermissionsExt;
                let p = dir.join("cloudrig");
                let script = format!(
                    r#"#!/bin/sh
if [ "$1" = "--version" ]; then
    echo "cloudrig test"
    exit 0
fi
if [ "$1" = "--contract" ]; then
    echo '{{"events_version":7,"commands":[]}}'
    exit 0
fi
if [ ! -d "{slots}" ]; then
    exit 0
fi
n=0
while [ "$n" -lt 500 ]; do
    n=$((n + 1))
    slot="{slots}/s$n"
    if mkdir "$slot" 2>/dev/null; then
        printf '%s\n' "$*" > "$slot/cmd.tmp"
        mv "$slot/cmd.tmp" "$slot/cmd.txt"
        break
    fi
done
if [ "$1" = "gcp" ] && [ "$2" = "status" ]; then
    echo '{{"state":"STOPPED"}}'
    exit 0
fi
if [ "$1" = "gcp" ] && [ "$2" = "discover" ]; then
    echo '{{"zones":[],"presets":[],"instances":[],"disks":[],"snapshots":[]}}'
    exit 0
fi
if [ "$1" = "config" ] && [ "$2" = "set" ]; then
    exit 0
fi
if [ "$1" = "config" ] && [ "$2" = "path" ]; then
    echo ".env"
    exit 0
fi
if [ "$1" = "config" ] && [ "$2" = "list" ]; then
    echo '{{}}'
    exit 0
fi
if [ "$1" = "deps" ]; then
    echo '[]'
    exit 0
fi
exit 0
"#,
                    slots = slots_dir.display()
                );
                std::fs::write(&p, script).expect("write fake backend script");
                let mut perms = std::fs::metadata(&p).unwrap().permissions();
                perms.set_mode(0o755);
                std::fs::set_permissions(&p, perms).expect("chmod fake backend");
                p
            };

            #[cfg(windows)]
            let script_path = {
                let p = dir.join("cloudrig.cmd");
                let script = format!(
                    "@echo off\r\n\
if \"%1\"==\"--version\" (echo cloudrig test & exit /b 0)\r\n\
if \"%1\"==\"--contract\" (echo {{\"events_version\":7,\"commands\":[]}} & exit /b 0)\r\n\
if not exist \"{slots}\" exit /b 0\r\n\
set /a _n=0\r\n\
:pick_slot\r\n\
set /a _n+=1\r\n\
mkdir \"{slots}\\s%_n%\" 2>nul\r\n\
if not errorlevel 1 goto got_slot\r\n\
if %_n% LSS 500 goto pick_slot\r\n\
exit /b 0\r\n\
:got_slot\r\n\
>\"{slots}\\s%_n%\\cmd.tmp\" echo %*\r\n\
move /y \"{slots}\\s%_n%\\cmd.tmp\" \"{slots}\\s%_n%\\cmd.txt\" >nul\r\n\
if \"%1\"==\"gcp\" if \"%2\"==\"status\" (echo {{\"state\":\"STOPPED\"}} & exit /b 0)\r\n\
if \"%1\"==\"gcp\" if \"%2\"==\"discover\" (echo {{\"zones\":[],\"presets\":[],\"instances\":[],\"disks\":[],\"snapshots\":[]}} & exit /b 0)\r\n\
if \"%1\"==\"config\" if \"%2\"==\"set\" (exit /b 0)\r\n\
if \"%1\"==\"config\" if \"%2\"==\"path\" (echo .env & exit /b 0)\r\n\
if \"%1\"==\"config\" if \"%2\"==\"list\" (echo {{}} & exit /b 0)\r\n\
if \"%1\"==\"deps\" (echo [] & exit /b 0)\r\n\
exit /b 0\r\n",
                    slots = slots_dir.display()
                );
                std::fs::write(&p, script).expect("write fake backend cmd");
                p
            };

            backend::set_test_backend_override(Some(script_path));
            Self { dir, slots_dir }
        }

        fn clear_log(&self) {
            if let Ok(entries) = std::fs::read_dir(&self.slots_dir) {
                for entry in entries.flatten() {
                    let _ = std::fs::remove_dir_all(entry.path());
                }
            }
        }

        fn invocations(&self) -> Vec<String> {
            let mut entries: Vec<(u64, PathBuf)> = std::fs::read_dir(&self.slots_dir)
                .ok()
                .into_iter()
                .flatten()
                .flatten()
                .filter_map(|entry| {
                    let name = entry.file_name();
                    let s = name.to_string_lossy();
                    let idx = s.strip_prefix('s')?.parse::<u64>().ok()?;
                    Some((idx, entry.path().join("cmd.txt")))
                })
                .collect();
            entries.sort_by_key(|(idx, _)| *idx);
            entries
                .into_iter()
                .filter_map(|(_, path)| std::fs::read_to_string(path).ok())
                .map(|s| s.trim().to_string())
                .filter(|s| !s.is_empty())
                .collect()
        }

        fn wait_for_invocations(&self, expected: usize, timeout: Duration) -> Vec<String> {
            let start = Instant::now();
            loop {
                let list = self.invocations();
                if list.len() >= expected || start.elapsed() >= timeout {
                    return list;
                }
                std::thread::sleep(Duration::from_millis(15));
            }
        }
    }

    impl Drop for FakeBackend {
        fn drop(&mut self) {
            backend::set_test_backend_override(None);
            let _ = std::fs::remove_dir_all(&self.dir);
        }
    }

    #[test]
    fn gcp_discovered_replaces_snapshots_unconditionally_on_empty_list() {
        run_on_slint_thread(|ui| {
            let mut ctrl = AppController::new();
            ctrl.provider = Provider::Gcp;

            let initial_disc = GcpDiscovery {
                snapshots: vec![SnapshotInfo {
                    name: "snap-old".into(),
                    disk_size_gb: "100".into(),
                    storage_mb: 0,
                    status: "READY".into(),
                    created_at: "2026-01-01".into(),
                    ..Default::default()
                }],
                ..Default::default()
            };
            ctrl.tx
                .send(BackendEvent::GcpDiscovered {
                    generation: ctrl.provider_generation,
                    discovery: initial_disc,
                })
                .unwrap();
            ctrl.poll_events(&ui);

            let state = ui.global::<AppState>();
            assert_eq!(ctrl.snapshots.len(), 1);
            assert_eq!(state.get_snapshot_rows().row_count(), 1);
            assert_eq!(
                state
                    .get_resource_inventory()
                    .iter()
                    .filter(|r| r.kind.as_str() == "Snapshot")
                    .count(),
                1
            );

            let empty_disc = GcpDiscovery {
                snapshots: Vec::new(),
                ..Default::default()
            };
            ctrl.tx
                .send(BackendEvent::GcpDiscovered {
                    generation: ctrl.provider_generation,
                    discovery: empty_disc,
                })
                .unwrap();
            ctrl.poll_events(&ui);

            assert!(
                ctrl.snapshots.is_empty(),
                "empty GcpDiscovery.snapshots should clear stale snapshots"
            );
            assert_eq!(state.get_snapshot_rows().row_count(), 0);
            assert_eq!(
                state
                    .get_resource_inventory()
                    .iter()
                    .filter(|r| r.kind.as_str() == "Snapshot")
                    .count(),
                0
            );
        });
    }

    #[test]
    fn gcp_refresh_all_spawns_two_subprocesses_and_no_snapshot_list() {
        run_on_slint_thread(|ui| {
            let fake = FakeBackend::new();

            let mut ctrl = new_test_controller();
            ctrl.provider = Provider::Gcp;
            fake.clear_log();

            ctrl.refresh_all(&ui);

            let _ = fake.wait_for_invocations(2, Duration::from_secs(10));
            // Brief settle window to ensure no redundant 3rd subprocess is spawned
            std::thread::sleep(Duration::from_millis(150));
            let cmds = fake.invocations();
            ctrl.poll_events(&ui);

            assert_eq!(
                cmds.len(),
                2,
                "GCP refresh_all should spawn exactly 2 subprocesses (status + discover), got: {cmds:?}"
            );
            assert!(cmds
                .iter()
                .any(|c| c == "gcp status --json --name cloudrig-box"));
            assert!(cmds.iter().any(|c| c == "gcp discover --json"));
            assert!(
                !cmds.iter().any(|c| c.contains("snapshot")),
                "GCP refresh_all must not spawn gcp snapshot list, got: {cmds:?}"
            );
        });
    }

    #[test]
    fn settings_saved_gates_single_refresh_wave() {
        run_on_slint_thread(|ui| {
            let fake = FakeBackend::new();

            let mut ctrl = new_test_controller();
            ctrl.provider = Provider::Gcp;
            fake.clear_log();

            // Failed save must not trigger cloud refresh
            ctrl.tx
                .send(BackendEvent::SettingsSaved {
                    section: "all".into(),
                    ok: false,
                    message: "Failed to save".into(),
                    detail: "exit status 1".into(),
                    refresh_cloud: false,
                })
                .unwrap();
            ctrl.poll_events(&ui);
            std::thread::sleep(Duration::from_millis(100));
            assert!(
                fake.invocations().is_empty(),
                "failed SettingsSaved must not trigger refresh_all"
            );

            // Successful save with refresh_cloud=false must not trigger cloud refresh
            ctrl.tx
                .send(BackendEvent::SettingsSaved {
                    section: "windows".into(),
                    ok: true,
                    message: "Saved".into(),
                    detail: "Saved".into(),
                    refresh_cloud: false,
                })
                .unwrap();
            ctrl.poll_events(&ui);
            std::thread::sleep(Duration::from_millis(100));
            assert!(
                fake.invocations().is_empty(),
                "SettingsSaved with refresh_cloud=false must not trigger refresh_all"
            );

            // Successful save with refresh_cloud=true triggers exactly one refresh wave (2 subprocesses)
            ctrl.tx
                .send(BackendEvent::SettingsSaved {
                    section: "all".into(),
                    ok: true,
                    message: "All settings saved to .env".into(),
                    detail: "Saved".into(),
                    refresh_cloud: true,
                })
                .unwrap();
            ctrl.poll_events(&ui);

            let _ = fake.wait_for_invocations(2, Duration::from_secs(10));
            std::thread::sleep(Duration::from_millis(150));
            let cmds = fake.invocations();
            ctrl.poll_events(&ui);

            assert_eq!(
                cmds.len(),
                2,
                "SettingsSaved(ok=true, refresh_cloud=true) should trigger 1 refresh wave (2 subprocesses), got: {cmds:?}"
            );
            assert!(cmds
                .iter()
                .any(|c| c == "gcp status --json --name cloudrig-box"));
            assert!(cmds.iter().any(|c| c == "gcp discover --json"));
            assert!(!cmds.iter().any(|c| c.contains("snapshot")));
        });
    }

    #[test]
    fn save_and_sync_cloud_runs_single_sync_wave_after_save() {
        run_on_slint_thread(|ui| {
            let fake = FakeBackend::new();

            let ctrl = Rc::new(RefCell::new(new_test_controller()));
            ctrl.borrow_mut().provider = Provider::Gcp;
            AppController::bind_callbacks(&ui, &ctrl);
            fake.clear_log();

            // Trigger the wizard's Save & Sync Cloud callback
            ui.global::<AppLogic>().invoke_save_and_sync_cloud();

            // Wait for the async `config set --json ...` subprocess to run
            let pre_poll_cmds = fake.wait_for_invocations(1, Duration::from_secs(10));
            std::thread::sleep(Duration::from_millis(150));
            let pre_poll_cmds = if fake.invocations().len() > pre_poll_cmds.len() {
                fake.invocations()
            } else {
                pre_poll_cmds
            };

            assert_eq!(
                pre_poll_cmds.len(),
                1,
                "on_save_and_sync_cloud must not start a pre-save sync wave before SettingsSaved, got: {pre_poll_cmds:?}"
            );
            assert!(
                pre_poll_cmds[0].starts_with("config set --json"),
                "expected config set command, got: {:?}",
                pre_poll_cmds[0]
            );

            // Now poll events so SettingsSaved triggers the single post-save refresh_all wave
            let start = Instant::now();
            while start.elapsed() < Duration::from_secs(10) {
                ctrl.borrow_mut().poll_events(&ui);
                if fake.invocations().len() >= 4 {
                    break;
                }
                std::thread::sleep(Duration::from_millis(15));
            }
            std::thread::sleep(Duration::from_millis(150));
            ctrl.borrow_mut().poll_events(&ui);

            let all_cmds = fake.invocations();
            assert_eq!(
                all_cmds.len(),
                4,
                "Save & Sync Cloud should run 1 config set + 1 sync wave (status + discover + spend), got: {all_cmds:?}"
            );
            assert_eq!(
                all_cmds
                    .iter()
                    .filter(|c| c.starts_with("config set --json"))
                    .count(),
                1
            );
            assert_eq!(
                all_cmds
                    .iter()
                    .filter(|c| *c == "gcp status --json --name cloudrig-box")
                    .count(),
                1
            );
            assert_eq!(
                all_cmds
                    .iter()
                    .filter(|c| *c == "gcp discover --json")
                    .count(),
                1
            );
            assert!(
                !all_cmds.iter().any(|c| c.contains("snapshot")),
                "Save & Sync Cloud must not spawn gcp snapshot list, got: {all_cmds:?}"
            );
        });
    }

    fn fixed_ts() -> String {
        "12:00:00".to_string()
    }

    fn unique_temp_dir(label: &str) -> PathBuf {
        let nanos = SystemTime::now()
            .duration_since(UNIX_EPOCH)
            .map(|d| d.as_nanos())
            .unwrap_or(0);
        let dir = std::env::temp_dir().join(format!(
            "cloudrig-controller-test-{label}-{}-{nanos}",
            std::process::id()
        ));
        fs::create_dir_all(&dir).unwrap();
        dir
    }

    #[test]
    fn restart_or_rollback_restores_old_binary_on_spawn_error() {
        let dir = unique_temp_dir("rollback");
        let exe = dir.join("cloudrig-gui.exe");
        let old = dir.join("cloudrig-gui.exe.old");
        fs::write(&exe, b"broken-new-binary").unwrap();
        fs::write(&old, b"working-old-binary").unwrap();

        let err = restart_or_rollback(&exe, |_| {
            Err(std::io::Error::new(
                std::io::ErrorKind::PermissionDenied,
                "simulated spawn failure",
            ))
        })
        .unwrap_err();

        assert!(err.contains("simulated spawn failure"));
        assert!(err.contains("Restored previous binary"));
        assert_eq!(fs::read(&exe).unwrap(), b"working-old-binary");
        assert!(!old.exists());

        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn restart_or_rollback_preserves_paths_with_spaces_and_native_os_segments() {
        let dir = unique_temp_dir("rollback spaces");
        #[cfg(unix)]
        let exe = {
            use std::ffi::OsString;
            use std::os::unix::ffi::OsStringExt;
            let mut raw = dir.as_os_str().as_encoded_bytes().to_vec();
            raw.extend_from_slice(b"/cloudrig-\xff-gui.exe");
            PathBuf::from(OsString::from_vec(raw))
        };
        #[cfg(not(unix))]
        let exe = dir.join("CloudRig App").join("cloudrig-gui.exe");

        if let Some(parent) = exe.parent() {
            fs::create_dir_all(parent).unwrap();
        }
        let old = updater::append_path_suffix(&exe, ".old");
        fs::write(&exe, b"broken-new").unwrap();
        fs::write(&old, b"good-old").unwrap();

        let err = restart_or_rollback(&exe, |p| {
            assert_eq!(p, exe.as_path());
            Err(std::io::Error::new(
                std::io::ErrorKind::PermissionDenied,
                "spawn failed",
            ))
        })
        .unwrap_err();

        assert!(err.contains("Restored previous binary"));
        assert_eq!(fs::read(&exe).unwrap(), b"good-old");
        assert!(!old.exists());

        let _ = fs::remove_dir_all(&dir);
    }

    #[test]
    fn build_restart_command_sets_current_dir_to_exe_directory() {
        let dir = unique_temp_dir("restart-cwd").join("Folder With Spaces テスト");
        let exe = dir.join("cloudrig-slint-gui.exe");
        let cmd = build_restart_command(&exe);
        assert_eq!(cmd.get_current_dir(), Some(dir.as_path()));
        let _ = fs::remove_dir_all(dir.parent().unwrap());
    }

    #[test]
    fn total_money_formats_rm_and_usd_without_duplication() {
        assert_eq!(
            format_total_money_value(Currency::Myr, 4.45, 22.92, None),
            "RM 101.99 ($22.92)"
        );
        assert_eq!(
            format_total_money_value(Currency::Usd, 4.45, 22.92, None),
            "$22.92"
        );
        // AWS spend with backend MYR override
        assert_eq!(
            format_total_money_value(Currency::Myr, 4.45, 12.34, Some(55.00)),
            "RM 55.00 ($12.34)"
        );
        assert_eq!(
            format_total_money_value(Currency::Usd, 4.45, 12.34, Some(55.00)),
            "$12.34"
        );
    }

    #[test]
    fn gb_rate_formats_rm_and_usd_including_three_decimal_io2() {
        assert_eq!(format_gb_rate_value(Currency::Usd, 4.45, 0.10), "$0.10/GB");
        assert_eq!(
            format_gb_rate_value(Currency::Usd, 4.45, 0.125),
            "$0.125/GB"
        );
        assert_eq!(
            format_gb_rate_value(Currency::Myr, 4.45, 0.10),
            "RM 0.45/GB"
        );
        assert_eq!(
            format_gb_rate_value(Currency::Myr, 4.45, 0.125),
            "RM 0.56/GB"
        );
    }

    #[test]
    fn disk_type_options_update_with_currency_and_strip_rm_in_usd() {
        let gcp_usd = gcp_disk_type_options_for(Currency::Usd, 4.45);
        assert_eq!(
            gcp_usd,
            vec![
                "Balanced SSD ($0.10/GB/mo)",
                "Fast Performance SSD ($0.17/GB/mo)",
                "Budget HDD ($0.04/GB/mo)",
            ]
        );
        assert!(gcp_usd
            .iter()
            .all(|s| !s.contains("RM ") && !s.contains("pd-")));

        let aws_usd = aws_disk_type_options_for(Currency::Usd, 4.45);
        assert_eq!(
            aws_usd,
            vec![
                "General Purpose SSD ($0.08/GB/mo)",
                "Standard SSD ($0.10/GB/mo)",
                "High-Speed IOPS SSD ($0.125/GB/mo)",
            ]
        );
        assert!(aws_usd
            .iter()
            .all(|s| !s.contains("RM ") && !s.contains("gp3")));

        let gcp_myr = gcp_disk_type_options_for(Currency::Myr, 4.45);
        assert!(gcp_myr.iter().all(|s| s.contains("RM ")));
    }

    #[test]
    fn ui_currency_logs_and_modal_keyboard_flow() {
        use slint::platform::{Key, WindowEvent};
        use slint::PhysicalSize;

        run_on_slint_thread(|ui| {
            ui.window().set_size(PhysicalSize::new(920, 620));
            let ctrl = AppController::init_and_bind(&ui);
            let state = ui.global::<AppState>();
            let logic = ui.global::<AppLogic>();

            // Populate realistic cloud state for functional verification
            {
                let mut c = ctrl.borrow_mut();
                c.backend_ok = true;
                c.cloud_synced = true;
                c.cloud_syncing = false;
                state.set_backend_ok(true);
                state.set_cloud_synced(true);
                state.set_cloud_syncing(false);
                c.sync_busy_state(&ui);
                c.status = BoxStatus {
                    exists: true,
                    state: "RUNNING".into(),
                    zone: "asia-southeast1-a".into(),
                    machine_type: "n1-standard-4".into(),
                    external_ip: "34.87.12.45".into(),
                    tailscale_ip: "100.92.14.8".into(),
                    est_hourly_usd: 0.161,
                    ..Default::default()
                };
                c.aws_spend = Some(AwsSpendReport {
                    available: true,
                    total_usd: 12.34,
                    total_myr: 54.91,
                    fx_rate: 4.45,
                    fx_fallback: false,
                    period_start: "2026-12-01".into(),
                    period_end: "2026-12-12".into(),
                    note: String::new(),
                    console_url: "https://console.aws.amazon.com/billing".into(),
                });
                c.sync_hero_metrics(&ui);
                c.sync_cost_estimator(&ui);
                c.sync_aws_spend(&ui);
                for i in 1..=20 {
                    let tag = match i % 4 {
                        0 => "[ERROR]",
                        1 => "[OK]",
                        2 => "[WARN]",
                        _ => "[UI]",
                    };
                    c.push_log(
                        &ui,
                        format!("[18:52:{i:02}] {tag} Sample diagnostic log line #{i} for verifying single ScrollView and per-line copy."),
                    );
                }
            }

            // 1. Switch to USD and verify zero RM prefixes and zero duplicate AWS USD strings
            logic.invoke_select_currency(1);
            assert_eq!(state.get_currency_index(), 1);
            assert!(!state.get_monthly_total_text().contains("RM "));
            assert!(!state.get_monthly_disk_sub().contains("RM "));
            assert!(state.get_monthly_disk_sub().contains("$0.10/GB"));
            assert!(!state.get_fx_rate_sub().contains("RM "));
            assert_eq!(state.get_aws_spend_total().as_str(), "$12.34");
            let gcp_opts = state.get_gcp_disk_type_options();
            assert_eq!(gcp_opts.row_count(), 3);
            for i in 0..gcp_opts.row_count() {
                let opt = gcp_opts.row_data(i).unwrap();
                assert!(
                    !opt.contains("RM "),
                    "unexpected RM in GCP disk option: {opt}"
                );
                assert!(opt.contains('$'), "expected $ in GCP disk option: {opt}");
            }
            let aws_opts = state.get_aws_disk_type_options();
            assert_eq!(aws_opts.row_count(), 3);
            assert!(aws_opts.row_data(2).unwrap().contains("$0.125/GB"));

            // 2. Verify LogsTab (tab 6) clear confirmation & undo restore
            state.set_active_tab(6);
            let before_count = state.get_log_total_count();
            assert!(before_count >= 20);
            state.set_confirm_clear_logs(true);

            logic.invoke_clear_logs();
            assert_eq!(state.get_log_total_count(), 0);
            assert!(state.get_can_undo_clear_logs());
            assert!(!state.get_confirm_clear_logs());

            logic.invoke_undo_clear_logs();
            assert_eq!(state.get_log_total_count(), before_count);
            assert!(!state.get_can_undo_clear_logs());

            // 3. Verify Confirm Delete Cloud VM modal focus & Escape close
            state.set_active_tab(0);
            logic.invoke_request_destroy_box();
            assert!(state.get_confirm_action_open());
            slint::platform::update_timers_and_animations();

            ui.window().dispatch_event(WindowEvent::KeyPressed {
                text: Key::Escape.into(),
            });
            assert!(
                !state.get_confirm_action_open(),
                "Pressing Escape must close Confirm Delete Cloud VM modal"
            );
        });
    }

    #[test]
    fn parses_standard_hourly_daily_cron() {
        assert_eq!(parse_standard_daily_hour("0 4 * * *"), Some(4));
        assert_eq!(parse_standard_daily_hour("0 0 * * *"), Some(0));
        assert_eq!(parse_standard_daily_hour("0 23 * * *"), Some(23));
        assert_eq!(parse_standard_daily_hour("30 4 * * *"), None);
        assert_eq!(parse_standard_daily_hour("0 4 * * 1-5"), None);
        assert_eq!(parse_standard_daily_hour("0 24 * * *"), None);
        assert_eq!(parse_standard_daily_hour("invalid"), None);
    }

    #[test]
    fn maps_preset_and_custom_timezones() {
        assert_eq!(timezone_index_from_iana("Asia/Kuala_Lumpur"), 0);
        assert_eq!(timezone_index_from_iana("UTC"), 14);
        assert_eq!(timezone_index_from_iana("America/New_York"), 11);
        assert_eq!(
            timezone_index_from_iana("Europe/Paris"),
            CUSTOM_TIMEZONE_INDEX
        );
    }

    #[test]
    fn formats_schedule_preview_for_standard_and_custom_cron() {
        assert_eq!(
            format_schedule_preview("0 4 * * *", "Asia/Kuala_Lumpur"),
            "Schedule preview: Stops your GCP VM every day at 4:00 AM (Asia/Kuala_Lumpur)."
        );
        assert_eq!(
            format_schedule_preview("30 22 * * *", "America/Los_Angeles"),
            "Schedule preview: Stops your GCP VM every day at 10:30 PM (America/Los_Angeles)."
        );
        assert_eq!(
            format_schedule_preview("0 3 * * 1-5", "UTC"),
            "Schedule preview: Custom schedule (0 3 * * 1-5) in UTC."
        );
        assert!(format_schedule_preview("bad", "UTC").contains("valid 5-field cron"));
    }

    #[test]
    fn validates_cron_and_timezone_inputs() {
        assert!(validation::validate_cron("0 4 * * *", false).is_none());
        assert!(validation::validate_cron("15 2 * * 1-5", false).is_none());
        assert!(validation::validate_cron("0 4 * * *", true).is_none());
        assert!(validation::validate_cron("0 4 * *", false).is_some());
        assert!(validation::validate_cron("60 4 * * *", false).is_some());
        assert!(validation::validate_cron("0 25 * * *", false).is_some());
        assert!(validation::validate_cron("0 4 * * MON;rm", false).is_some());

        assert!(validation::validate_timezone("Asia/Kuala_Lumpur").is_none());
        assert!(validation::validate_timezone("UTC").is_none());
        assert!(validation::validate_timezone("America/Argentina/Buenos_Aires").is_none());
        assert!(validation::validate_timezone("").is_some());
        assert!(validation::validate_timezone("Kuala Lumpur").is_some());
        assert!(validation::validate_timezone("PST").is_some());
    }

    #[test]
    fn aws_credentials_missing_returns_false() {
        let cfg = BTreeMap::new();
        assert!(!has_aws_credentials_in(
            &cfg, None, None, None, None, "default"
        ));
        assert!(!has_aws_credentials_in(
            &cfg,
            Some("AKIAONLYKEY"),
            None,
            None,
            None,
            "default"
        ));
    }

    #[test]
    fn aws_credentials_env_or_config_returns_true() {
        let mut cfg = BTreeMap::new();
        assert!(has_aws_credentials_in(
            &cfg,
            Some("AKIA123456"),
            Some("secret123"),
            None,
            None,
            "default"
        ));
        cfg.insert("AWS_ACCESS_KEY_ID".into(), "AKIA999".into());
        cfg.insert("AWS_SECRET_ACCESS_KEY".into(), "sec999".into());
        assert!(has_aws_credentials_in(
            &cfg, None, None, None, None, "default"
        ));
    }

    #[test]
    fn aws_credentials_file_detection() {
        let cfg = BTreeMap::new();
        let tmp = std::env::temp_dir().join("cloudrig_test_aws_creds");
        std::fs::write(
            &tmp,
            "[default]\naws_access_key_id = AKIATEST\naws_secret_access_key = SECRET\n",
        )
        .unwrap();
        assert!(has_aws_credentials_in(
            &cfg,
            None,
            None,
            Some(&tmp),
            None,
            "default"
        ));

        std::fs::write(&tmp, "[default]\n# commented out\naws_access_key_id =\n").unwrap();
        assert!(!has_aws_credentials_in(
            &cfg,
            None,
            None,
            Some(&tmp),
            None,
            "default"
        ));
        let _ = std::fs::remove_file(&tmp);
    }

    #[test]
    fn aws_shared_path_resolution_windows_and_non_windows() {
        // Windows prefers USERPROFILE over HOME (even when HOME is set or empty).
        let (creds, cfg) = resolve_aws_shared_paths(
            true,
            None,
            None,
            Some("/home/wrong"),
            Some("C:\\Users\\Alice"),
        );
        assert_eq!(
            creds,
            Some(
                std::path::PathBuf::from("C:\\Users\\Alice")
                    .join(".aws")
                    .join("credentials")
            )
        );
        assert_eq!(
            cfg,
            Some(
                std::path::PathBuf::from("C:\\Users\\Alice")
                    .join(".aws")
                    .join("config")
            )
        );

        // Windows ignores empty/whitespace HOME and falls back to HOME if USERPROFILE is blank.
        let (creds, cfg) = resolve_aws_shared_paths(
            true,
            Some("  "),
            Some(""),
            Some("   "),
            Some("C:\\Users\\Bob"),
        );
        assert_eq!(
            creds,
            Some(
                std::path::PathBuf::from("C:\\Users\\Bob")
                    .join(".aws")
                    .join("credentials")
            )
        );
        assert_eq!(
            cfg,
            Some(
                std::path::PathBuf::from("C:\\Users\\Bob")
                    .join(".aws")
                    .join("config")
            )
        );

        let (creds, _) =
            resolve_aws_shared_paths(true, None, None, Some("D:\\HomeFallback"), Some("   "));
        assert_eq!(
            creds,
            Some(
                std::path::PathBuf::from("D:\\HomeFallback")
                    .join(".aws")
                    .join("credentials")
            )
        );

        // Non-Windows prefers HOME over USERPROFILE, falling back when HOME is empty/blank.
        let (creds, cfg) = resolve_aws_shared_paths(
            false,
            None,
            None,
            Some("/home/alice"),
            Some("/mnt/userprofile"),
        );
        assert_eq!(
            creds,
            Some(std::path::PathBuf::from("/home/alice/.aws/credentials"))
        );
        assert_eq!(
            cfg,
            Some(std::path::PathBuf::from("/home/alice/.aws/config"))
        );

        let (creds, _) =
            resolve_aws_shared_paths(false, None, None, Some("  "), Some("/mnt/userprofile"));
        assert_eq!(
            creds,
            Some(std::path::PathBuf::from(
                "/mnt/userprofile/.aws/credentials"
            ))
        );

        // Explicit AWS_SHARED_CREDENTIALS_FILE and AWS_CONFIG_FILE take top priority.
        let (creds, cfg) = resolve_aws_shared_paths(
            true,
            Some("E:\\custom\\creds"),
            Some("E:\\custom\\config"),
            Some("/home/alice"),
            Some("C:\\Users\\Alice"),
        );
        assert_eq!(creds, Some(std::path::PathBuf::from("E:\\custom\\creds")));
        assert_eq!(cfg, Some(std::path::PathBuf::from("E:\\custom\\config")));

        // All empty/unset -> None.
        assert_eq!(
            resolve_aws_shared_paths(true, Some(""), Some(" "), Some(""), Some(" ")),
            (None, None)
        );
    }

    #[test]
    fn aws_profile_resolution_precedence() {
        assert_eq!(resolve_aws_profile(Some("dev"), Some("staging")), "dev");
        assert_eq!(resolve_aws_profile(Some("  dev  "), Some("staging")), "dev");
        assert_eq!(resolve_aws_profile(Some("   "), Some("staging")), "staging");
        assert_eq!(resolve_aws_profile(None, Some("  staging ")), "staging");
        assert_eq!(resolve_aws_profile(None, Some("")), "default");
        assert_eq!(resolve_aws_profile(None, None), "default");
    }

    #[test]
    fn aws_ini_profile_scoping_and_secret_key_pairing() {
        let cfg = BTreeMap::new();
        let pid = std::process::id();
        let creds_path = std::env::temp_dir().join(format!("cloudrig_test_aws_creds_scoped_{pid}"));
        let config_path =
            std::env::temp_dir().join(format!("cloudrig_test_aws_config_scoped_{pid}"));

        // Partial static key in [default] must return false; complete key in [work] must only match "work".
        std::fs::write(
            &creds_path,
            "\u{feff}[default]\naws_access_key_id = AKIAONLY\n; aws_secret_access_key = COMMENTED\n\n[work] # active work profile\naws_access_key_id = AKIAWORK\naws_secret_access_key = SECRETWORK\n\n[proc]\ncredential_process = /usr/local/bin/get-creds\n",
        )
        .unwrap();
        assert!(!has_aws_credentials_in(
            &cfg,
            None,
            None,
            Some(&creds_path),
            None,
            "default"
        ));
        assert!(has_aws_credentials_in(
            &cfg,
            None,
            None,
            Some(&creds_path),
            None,
            "work"
        ));
        assert!(has_aws_credentials_in(
            &cfg,
            None,
            None,
            Some(&creds_path),
            None,
            "proc"
        ));
        assert!(!has_aws_credentials_in(
            &cfg,
            None,
            None,
            Some(&creds_path),
            None,
            "other"
        ));

        // Config file: [default] and [profile <name>] matching, including sso_start_url, sso_session, role_arn, credential_process, static keys.
        std::fs::write(
            &config_path,
            "[sso-session corp]\nsso_start_url = https://corp.awsapps.com/start\n\n[default]\nregion = us-east-1\naws_access_key_id = AKIAINCOMPLETE\n\n[profile sso-direct]\nsso_start_url = https://example.awsapps.com/start\n\n[profile sso-ref]\nsso_session = corp\n\n[profile assumed]\nrole_arn = arn:aws:iam::123456789012:role/Dev\n\n[profile proc-cfg]\ncredential_process = /usr/bin/aws-vault\n\n[profile static-cfg]\naws_access_key_id = AKIACFG\naws_secret_access_key = SECRETCFG\n\n[missing-prefix]\nrole_arn = arn:aws:iam::123456789012:role/Ignored\n",
        )
        .unwrap();
        assert!(!has_aws_credentials_in(
            &cfg,
            None,
            None,
            None,
            Some(&config_path),
            "default"
        ));
        assert!(has_aws_credentials_in(
            &cfg,
            None,
            None,
            None,
            Some(&config_path),
            "sso-direct"
        ));
        assert!(has_aws_credentials_in(
            &cfg,
            None,
            None,
            None,
            Some(&config_path),
            "sso-ref"
        ));
        assert!(has_aws_credentials_in(
            &cfg,
            None,
            None,
            None,
            Some(&config_path),
            "assumed"
        ));
        assert!(has_aws_credentials_in(
            &cfg,
            None,
            None,
            None,
            Some(&config_path),
            "proc-cfg"
        ));
        assert!(has_aws_credentials_in(
            &cfg,
            None,
            None,
            None,
            Some(&config_path),
            "static-cfg"
        ));
        assert!(!has_aws_credentials_in(
            &cfg,
            None,
            None,
            None,
            Some(&config_path),
            "missing-prefix"
        ));

        let _ = std::fs::remove_file(&creds_path);
        let _ = std::fs::remove_file(&config_path);
    }

    #[test]
    fn aws_setup_incomplete_refreshes_on_sync_status_and_discover_error() {
        let ready_deps = || {
            vec![
                DepStatus {
                    name: "Moonlight".into(),
                    installed: true,
                    required_for: "all".into(),
                    ..Default::default()
                },
                DepStatus {
                    name: "Tailscale".into(),
                    installed: true,
                    required_for: "all".into(),
                    ..Default::default()
                },
            ]
        };
        run_on_ui_thread(move || {
            // 1. refresh_all immediately refreshes setup_incomplete.
            let (ui, mut ctrl) = setup_ui_and_controller();
            ctrl.provider = Provider::Aws;
            ctrl.backend_ok = false; // avoid spawning background processes during unit test
            ctrl.deps = ready_deps();
            ctrl.config
                .insert("TAILSCALE_AUTH_KEY".into(), "tskey-auth-sync".into());
            ui.global::<AppState>().set_cloud_auth_ready(false);
            ctrl.config
                .insert("AWS_ACCESS_KEY_ID".into(), "AKIA_SYNC".into());
            ctrl.config
                .insert("AWS_SECRET_ACCESS_KEY".into(), "SECRET_SYNC".into());
            ctrl.refresh_all(&ui);
            assert!(
                !ui.global::<AppState>().get_setup_incomplete(),
                "refresh_all should immediately refresh setup_incomplete"
            );

            // 2. StatusLoaded refreshes setup_incomplete when status.exists is true.
            let (ui, mut ctrl) = setup_ui_and_controller();
            ctrl.provider = Provider::Aws;
            ctrl.provider_generation = 1;
            ctrl.deps = ready_deps();
            ctrl.config
                .insert("TAILSCALE_AUTH_KEY".into(), "tskey-auth-status".into());
            ui.global::<AppState>().set_cloud_auth_ready(false);
            ctrl.tx
                .send(BackendEvent::StatusLoaded {
                    provider: Provider::Aws,
                    generation: 1,
                    target_generation: 1,
                    status: BoxStatus {
                        exists: true,
                        ..Default::default()
                    },
                })
                .unwrap();
            ctrl.poll_events(&ui);
            assert!(
                !ui.global::<AppState>().get_setup_incomplete(),
                "StatusLoaded should refresh setup_incomplete"
            );

            // 3. AwsDiscoverError refreshes setup_incomplete even when cloud discovery fails.
            let (ui, mut ctrl) = setup_ui_and_controller();
            ctrl.provider = Provider::Aws;
            ctrl.provider_generation = 2;
            ctrl.deps = ready_deps();
            ctrl.config
                .insert("TAILSCALE_AUTH_KEY".into(), "tskey-auth-err".into());
            ui.global::<AppState>().set_cloud_auth_ready(false);
            ctrl.config
                .insert("AWS_ACCESS_KEY_ID".into(), "AKIA_ERR".into());
            ctrl.config
                .insert("AWS_SECRET_ACCESS_KEY".into(), "SECRET_ERR".into());
            ctrl.tx
                .send(BackendEvent::AwsDiscoverError {
                    generation: 2,
                    error: "offline".into(),
                })
                .unwrap();
            ctrl.poll_events(&ui);
            assert!(
                !ui.global::<AppState>().get_setup_incomplete(),
                "AwsDiscoverError should refresh setup_incomplete"
            );
        });
    }

    #[test]
    fn deps_readiness_computes_required_tools() {
        assert_eq!(
            compute_deps_readiness(&[]),
            (false, "Checking...".to_string())
        );

        let deps = vec![
            DepStatus {
                name: "Moonlight".into(),
                installed: true,
                broken: false,
                ..Default::default()
            },
            DepStatus {
                name: "Tailscale".into(),
                installed: true,
                broken: false,
                ..Default::default()
            },
            DepStatus {
                name: "aws".into(),
                installed: false,
                broken: false,
                ..Default::default()
            },
        ];
        assert_eq!(
            compute_deps_readiness(&deps),
            (true, "✓ 2/2 Ready".to_string())
        );

        let missing = vec![
            DepStatus {
                name: "Moonlight".into(),
                installed: true,
                broken: false,
                ..Default::default()
            },
            DepStatus {
                name: "Tailscale".into(),
                installed: false,
                broken: false,
                ..Default::default()
            },
        ];
        assert_eq!(
            compute_deps_readiness(&missing),
            (false, "1/2 Required Installed".to_string())
        );

        let broken = vec![
            DepStatus {
                name: "Moonlight".into(),
                installed: true,
                broken: true,
                ..Default::default()
            },
            DepStatus {
                name: "Tailscale".into(),
                installed: true,
                broken: false,
                ..Default::default()
            },
        ];
        assert_eq!(
            compute_deps_readiness(&broken),
            (false, "1/2 Ready · Repair Needed".to_string())
        );
    }

    #[test]
    fn dirty_state_navigation_guard_and_provider_switch_flows() {
        run_on_slint_thread(|ui| {
            let ctrl = Rc::new(RefCell::new(new_test_controller()));
            AppController::bind_callbacks(&ui, &ctrl);

            let state = ui.global::<AppState>();
            let logic = ui.global::<AppLogic>();

            assert!(!state.get_has_unsaved_changes());
            logic.invoke_request_tab_switch(5); // Config tab
            assert_eq!(state.get_active_tab(), 5);

            // Simulate editing a GitHub token -> github-dirty & has-unsaved-changes
            state.set_github_dirty(true);
            assert!(state.get_has_unsaved_changes());

            // Attempt tab switch -> blocked by modal
            logic.invoke_request_tab_switch(0);
            assert!(state.get_unsaved_modal_open());
            assert_eq!(state.get_active_tab(), 5);

            // Cancel -> stays on Config
            logic.invoke_unsaved_modal_cancel();
            assert!(!state.get_unsaved_modal_open());
            assert_eq!(state.get_active_tab(), 5);

            // Attempt config section switch -> blocked by modal
            logic.invoke_request_config_section(1);
            assert!(state.get_unsaved_modal_open());
            assert_eq!(state.get_config_section(), 0);
            logic.invoke_unsaved_modal_cancel();

            // Attempt provider switch -> blocked by modal
            logic.invoke_select_provider(1);
            assert!(state.get_unsaved_modal_open());
            assert_eq!(state.get_provider_index(), 0);

            // Discard -> clears dirty flags & completes provider switch to AWS
            logic.invoke_unsaved_modal_discard();
            assert!(!state.get_unsaved_modal_open());
            assert!(!state.get_has_unsaved_changes());
            assert_eq!(state.get_provider_index(), 1);
            assert!(state.get_setup_incomplete());
        });
    }

    #[test]
    fn unsaved_changes_modal_keyboard_trap_escape_and_activation() {
        run_on_slint_thread(|ui| {
            use slint::platform::{Key, WindowEvent};

            let ctrl = Rc::new(RefCell::new(new_test_controller()));
            AppController::bind_callbacks(&ui, &ctrl);

            let state = ui.global::<AppState>();
            let logic = ui.global::<AppLogic>();
            let win = ui.window();
            win.set_size(slint::LogicalSize::new(1140.0, 760.0));

            let press = |key: Key| {
                let text: SharedString = key.into();
                win.dispatch_event(WindowEvent::KeyPressed { text: text.clone() });
                win.dispatch_event(WindowEvent::KeyReleased { text });
            };

            // Open Config tab, dirty a field, and trigger Unsaved Changes modal
            logic.invoke_request_tab_switch(5);
            state.set_gcp_dirty(true);
            logic.invoke_request_tab_switch(0);
            assert!(state.get_unsaved_modal_open());

            // Escape dismisses modal without switching tabs or clearing dirty flag
            press(Key::Escape);
            assert!(!state.get_unsaved_modal_open());
            assert_eq!(state.get_active_tab(), 5);
            assert!(state.get_gcp_dirty());

            // Re-open modal -> initial focus is on Cancel; Backtab wraps to Save Changes,
            // then Backtab moves to Discard, then Return activates Discard
            logic.invoke_request_tab_switch(0);
            assert!(state.get_unsaved_modal_open());
            press(Key::Backtab); // Cancel -> Save Changes
            press(Key::Backtab); // Save Changes -> Discard
            press(Key::Tab); // Discard -> Save Changes
            press(Key::Tab); // Save Changes -> Cancel
            press(Key::Tab); // Cancel -> Discard
            press(Key::Return);
            assert!(!state.get_unsaved_modal_open());
            assert!(!state.get_gcp_dirty());
            assert_eq!(state.get_active_tab(), 0);
        });
    }

    #[test]
    fn active_vm_target_prefers_selected_gcp_vm_and_builds_flags() {
        let mut ctrl = AppController::new();
        ctrl.provider = Provider::Gcp;
        ctrl.config
            .insert("GCP_INSTANCE_NAME".into(), "cloudrig-box".into());
        ctrl.config
            .insert("GCP_ZONE".into(), "asia-southeast1-a".into());
        ctrl.gcp_disc = Some(GcpDiscovery {
            instances: vec![
                CloudVmInfo {
                    name: "cloudrig-box".into(),
                    zone: "asia-southeast1-a".into(),
                    status: "TERMINATED".into(),
                    machine_type: "n1-standard-4".into(),
                    ..Default::default()
                },
                CloudVmInfo {
                    name: "cloudrig-dev-l4".into(),
                    zone: "asia-southeast1-b".into(),
                    status: "RUNNING".into(),
                    machine_type: "g2-standard-4".into(),
                    ..Default::default()
                },
            ],
            ..Default::default()
        });
        ctrl.selected_vm_name = Some("cloudrig-dev-l4".into());

        let target = ctrl.active_vm_target();
        assert!(target.is_selected);
        assert_eq!(target.name, "cloudrig-dev-l4");
        assert_eq!(target.location, "asia-southeast1-b");
        assert!(ctrl.active_vm_is_running());
        assert!(!ctrl.active_vm_is_missing());

        let mut args = vec!["gcp".into(), "stop".into()];
        ctrl.append_target_flags(&mut args, &target);
        assert_eq!(
            args,
            vec![
                "gcp",
                "stop",
                "--name",
                "cloudrig-dev-l4",
                "--zone",
                "asia-southeast1-b"
            ]
        );

        let gcp_pair_args = ctrl.build_pair_args("4321", &target);
        assert_eq!(
            gcp_pair_args,
            vec![
                "pair",
                "4321",
                "--provider",
                "gcp",
                "--name",
                "cloudrig-dev-l4",
                "--zone",
                "asia-southeast1-b",
            ]
        );

        ctrl.provider = Provider::Aws;
        ctrl.aws_disc = Some(AwsDiscovery {
            instances: vec![
                CloudVmInfo {
                    name: "aws-rig-1".into(),
                    instance_id: "i-01111111111111111".into(),
                    zone: "ap-southeast-1".into(),
                    status: "RUNNING".into(),
                    machine_type: "g4dn.xlarge".into(),
                    ..Default::default()
                },
                CloudVmInfo {
                    name: "aws-rig-2".into(),
                    instance_id: "i-02222222222222222".into(),
                    zone: "ap-southeast-1".into(),
                    status: "RUNNING".into(),
                    machine_type: "g5.xlarge".into(),
                    ..Default::default()
                },
            ],
            ..Default::default()
        });
        ctrl.selected_vm_name = Some("aws-rig-2".into());

        let aws_target = ctrl.active_vm_target();
        assert_eq!(aws_target.instance_id, "i-02222222222222222");
        let aws_pair_args = ctrl.build_pair_args("9876", &aws_target);
        assert_eq!(
            aws_pair_args,
            vec![
                "pair",
                "9876",
                "--provider",
                "aws",
                "--instance-id",
                "i-02222222222222222",
            ]
        );
    }

    #[test]
    fn res_preset_index_roundtrip_includes_auto_and_custom() {
        assert_eq!(AppController::res_preset_from_index(0), Some("auto"));
        assert_eq!(AppController::res_preset_from_index(1), Some("1280x720"));
        assert_eq!(AppController::res_preset_from_index(2), Some("1920x1080"));
        assert_eq!(AppController::res_preset_from_index(3), Some("2560x1440"));
        assert_eq!(AppController::res_preset_from_index(4), Some("3840x2160"));
        assert_eq!(AppController::res_preset_from_index(5), Some("2560x1080"));
        assert_eq!(AppController::res_preset_from_index(6), Some("3440x1440"));
        assert_eq!(AppController::res_preset_from_index(7), None);

        assert_eq!(AppController::res_index_from_value("auto"), 0);
        assert_eq!(AppController::res_index_from_value("AUTO"), 0);
        assert_eq!(AppController::res_index_from_value("1920x1080"), 2);
        assert_eq!(AppController::res_index_from_value("3440x1440"), 6);
        assert_eq!(AppController::res_index_from_value("1920x1200"), 7);
    }

    #[test]
    fn fps_preset_index_roundtrip_includes_auto_and_custom() {
        assert_eq!(AppController::fps_preset_from_index(0), Some("auto"));
        assert_eq!(AppController::fps_preset_from_index(1), Some("30"));
        assert_eq!(AppController::fps_preset_from_index(2), Some("60"));
        assert_eq!(AppController::fps_preset_from_index(3), Some("90"));
        assert_eq!(AppController::fps_preset_from_index(4), Some("120"));
        assert_eq!(AppController::fps_preset_from_index(5), Some("144"));
        assert_eq!(AppController::fps_preset_from_index(6), None);

        assert_eq!(AppController::fps_index_from_value("auto"), 0);
        assert_eq!(AppController::fps_index_from_value("AUTO"), 0);
        assert_eq!(AppController::fps_index_from_value("30"), 1);
        assert_eq!(AppController::fps_index_from_value("60"), 2);
        assert_eq!(AppController::fps_index_from_value("120"), 4);
        assert_eq!(AppController::fps_index_from_value("75"), 6);
    }

    #[test]
    fn sync_vm_specs_formats_auto_and_explicit_fps_and_display_preview() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            ctrl.detected_display = Some(display::DisplayMode {
                width: 3024,
                height: 1964,
                refresh_hz: 120,
            });
            let state = ui.global::<AppState>();

            state.set_game_res("auto".into());
            state.set_game_fps("60".into());
            ctrl.sync_vm_specs(&ui);
            assert!(state
                .get_spec_stream_text()
                .contains("Auto (Match Client) @ 60 FPS"));
            assert_eq!(
                state.get_detected_display_text().as_str(),
                "3024x1964 @ 120 Hz"
            );
            assert_eq!(
                state.get_effective_launch_target_text().as_str(),
                "3024x1964 @ 60 FPS"
            );

            state.set_game_fps("auto".into());
            ctrl.sync_vm_specs(&ui);
            assert!(state
                .get_spec_stream_text()
                .contains("Auto (Match Client) @ Auto (Match Client)"));
            assert_eq!(
                state.get_effective_launch_target_text().as_str(),
                "3024x1964 @ 120 FPS"
            );
        });
    }

    #[test]
    fn settings_saved_keeps_busy_true_while_action_active() {
        let mut ctrl = AppController::new();
        assert!(!ctrl.effective_busy());

        let _action_id = ctrl.begin_action();
        assert!(ctrl.action_in_flight);
        assert!(ctrl.effective_busy());

        ctrl.begin_save_settings();
        assert_eq!(ctrl.saving_config_count, 1);
        assert!(ctrl.effective_busy());

        ctrl.finish_save_settings();
        assert_eq!(ctrl.saving_config_count, 0);
        assert!(
            ctrl.action_in_flight,
            "SettingsSaved must not clear active action lock"
        );
        assert!(ctrl.effective_busy());

        ctrl.finish_action();
        assert!(!ctrl.action_in_flight);
        assert!(!ctrl.effective_busy());
    }

    #[test]
    fn provider_switch_increments_generation_and_rejects_stale_events() {
        let mut ctrl = AppController::new();
        assert_eq!(ctrl.provider, Provider::Gcp);
        let gcp_gen = ctrl.provider_generation;

        assert!(ctrl.is_current_provider_event(Provider::Gcp, gcp_gen));
        assert!(ctrl.switch_provider_state(Provider::Aws));
        assert_eq!(ctrl.provider, Provider::Aws);
        assert_eq!(ctrl.provider_generation, gcp_gen + 1);

        // Late responses from the previous provider/generation must be discarded.
        assert!(!ctrl.is_current_provider_event(Provider::Gcp, gcp_gen));
        assert!(!ctrl.is_current_provider_event(Provider::Aws, gcp_gen));
        assert!(ctrl.is_current_provider_event(Provider::Aws, ctrl.provider_generation));

        // Switching back to GCP must still reject the original GCP generation.
        assert!(ctrl.switch_provider_state(Provider::Gcp));
        assert!(!ctrl.is_current_provider_event(Provider::Gcp, gcp_gen));
        assert!(ctrl.is_current_provider_event(Provider::Gcp, ctrl.provider_generation));
    }

    #[test]
    fn adaptive_poll_interval_fast_for_transitional_and_unready_running() {
        let mut st = BoxStatus::default();
        for state in [
            "PROVISIONING",
            "STAGING",
            "PENDING",
            "STARTING",
            "STOPPING",
            "REPAIRING",
            "SHUTTING-DOWN",
        ] {
            st.state = state.into();
            st.sunshine_ready = false;
            assert_eq!(
                status_poll_interval(false, false, &st),
                Some(Duration::from_secs(5)),
                "state {state} should use 5s fast polling"
            );
        }

        // Running but Sunshine not ready yet -> 5s fast polling
        st.state = "RUNNING".into();
        st.sunshine_ready = false;
        assert_eq!(
            status_poll_interval(false, false, &st),
            Some(Duration::from_secs(5))
        );

        // Boot wait active -> paused (None) even when VM is RUNNING or STOPPED
        assert_eq!(status_poll_interval(true, false, &st), None);
        st.state = "STOPPED".into();
        assert_eq!(status_poll_interval(true, false, &st), None);
    }

    #[test]
    fn adaptive_poll_interval_paused_for_idle_and_incomplete_setup_steady_for_ready() {
        let mut st = BoxStatus::default();
        for state in ["STOPPED", "TERMINATED", "NOT_FOUND", ""] {
            st.state = state.into();
            st.sunshine_ready = false;
            assert_eq!(
                status_poll_interval(false, false, &st),
                None,
                "idle state {state:?} should pause polling"
            );
        }

        // Running AND Sunshine ready -> 30s steady polling
        st.state = "RUNNING".into();
        st.sunshine_ready = true;
        assert_eq!(
            status_poll_interval(false, false, &st),
            Some(Duration::from_secs(30))
        );

        // Incomplete setup -> paused (None) even if status reports RUNNING or STARTING
        assert_eq!(status_poll_interval(false, true, &st), None);
        st.state = "STARTING".into();
        st.sunshine_ready = false;
        assert_eq!(status_poll_interval(false, true, &st), None);
    }

    #[test]
    fn boot_wait_stops_status_poll_timer_and_skips_status_subprocess() {
        run_on_slint_thread(|ui| {
            let fake = FakeBackend::new();
            let ctrl = Rc::new(RefCell::new(new_test_controller()));
            ctrl.borrow_mut().self_weak = Some(Rc::downgrade(&ctrl));
            {
                let mut c = ctrl.borrow_mut();
                c.provider = Provider::Gcp;
                c.deps = vec![
                    DepStatus {
                        name: "Moonlight".into(),
                        installed: true,
                        required_for: "all".into(),
                        ..Default::default()
                    },
                    DepStatus {
                        name: "Tailscale".into(),
                        installed: true,
                        required_for: "all".into(),
                        ..Default::default()
                    },
                ];
                c.config.insert("GCP_PROJECT".into(), "demo-proj".into());
                c.config
                    .insert("TAILSCALE_AUTH_KEY".into(), "tskey-auth-test".into());
                c.config
                    .insert("GCP_CREDENTIALS_FILE".into(), "/tmp/creds.json".into());
                c.status.state = "RUNNING".into();
                c.status.sunshine_ready = true;
                c.schedule_status_poll_timer();
                assert!(
                    c.status_poll_timer.running(),
                    "active RUNNING VM should arm status_poll_timer"
                );
            }

            fake.clear_log();
            {
                let mut c = ctrl.borrow_mut();
                c.reset_boot_stepper(&ui, true);
                assert!(
                    !c.status_poll_timer.running(),
                    "boot wait must stop status_poll_timer"
                );
                c.request_status_poll();
            }

            std::thread::sleep(Duration::from_millis(120));
            let cmds = fake.invocations();
            assert!(
                cmds.is_empty(),
                "request_status_poll must not spawn status subprocess while boot_wait_active is true, got: {cmds:?}"
            );

            // Ending boot wait resumes timer for an active VM and allows status polling again.
            {
                let mut c = ctrl.borrow_mut();
                c.reset_boot_stepper(&ui, false);
                assert!(
                    c.status_poll_timer.running(),
                    "ending boot wait for RUNNING VM should re-arm status_poll_timer"
                );
                c.request_status_poll();
            }
            let _ = fake.wait_for_invocations(1, Duration::from_secs(10));
            let cmds_after = fake.invocations();
            assert!(
                cmds_after
                    .iter()
                    .any(|cmd| cmd.starts_with("gcp status --json")),
                "ending boot wait should allow fresh status poll, got: {cmds_after:?}"
            );
        });
    }

    #[test]
    fn idle_status_loaded_stops_status_poll_timer() {
        run_on_slint_thread(|ui| {
            let ctrl = Rc::new(RefCell::new(new_test_controller()));
            ctrl.borrow_mut().self_weak = Some(Rc::downgrade(&ctrl));
            {
                let mut c = ctrl.borrow_mut();
                c.provider = Provider::Gcp;
                c.deps = vec![
                    DepStatus {
                        name: "Moonlight".into(),
                        installed: true,
                        required_for: "all".into(),
                        ..Default::default()
                    },
                    DepStatus {
                        name: "Tailscale".into(),
                        installed: true,
                        required_for: "all".into(),
                        ..Default::default()
                    },
                ];
                c.config.insert("GCP_PROJECT".into(), "demo-proj".into());
                c.config
                    .insert("TAILSCALE_AUTH_KEY".into(), "tskey-auth-test".into());
                c.config
                    .insert("GCP_CREDENTIALS_FILE".into(), "/tmp/creds.json".into());
                c.status.state = "RUNNING".into();
                c.status.sunshine_ready = true;
                c.schedule_status_poll_timer();
                assert!(c.status_poll_timer.running());
            }

            for idle_state in ["STOPPED", "TERMINATED", "NOT_FOUND", ""] {
                let mut c = ctrl.borrow_mut();
                c.status.state = "RUNNING".into();
                c.status.sunshine_ready = true;
                c.schedule_status_poll_timer();
                assert!(c.status_poll_timer.running());

                let gen = c.provider_generation;
                let provider = c.provider;
                let _ = c.tx.send(BackendEvent::StatusLoaded {
                    provider,
                    generation: gen,
                    target_generation: 1,
                    status: BoxStatus {
                        exists: idle_state == "STOPPED",
                        state: idle_state.into(),
                        ..Default::default()
                    },
                });
                c.poll_events(&ui);
                assert!(
                    !c.status_poll_timer.running(),
                    "StatusLoaded with idle state {idle_state:?} must stop status_poll_timer"
                );
            }
        });
    }

    #[test]
    fn status_error_pauses_on_incomplete_setup_and_consecutive_failures_and_resets() {
        run_on_slint_thread(|ui| {
            let _fake = FakeBackend::new();
            let ctrl = Rc::new(RefCell::new(new_test_controller()));
            ctrl.borrow_mut().self_weak = Some(Rc::downgrade(&ctrl));

            // 1. Incomplete setup: StatusError immediately keeps status_poll_timer stopped.
            {
                let mut c = ctrl.borrow_mut();
                c.provider = Provider::Gcp;
                c.status.state = "RUNNING".into();
                c.status.sunshine_ready = true;
                let gen = c.provider_generation;
                let _ = c.tx.send(BackendEvent::StatusError {
                    provider: Provider::Gcp,
                    generation: gen,
                    target_generation: 1,
                    error: "missing project".into(),
                });
                c.poll_events(&ui);
                assert_eq!(c.consecutive_status_errors, 1);
                assert!(
                    !c.status_poll_timer.running(),
                    "StatusError with incomplete setup must keep status_poll_timer stopped"
                );
            }

            // 2. Complete setup with RUNNING VM: pauses after MAX_CONSECUTIVE_STATUS_ERRORS.
            {
                let mut c = ctrl.borrow_mut();
                c.deps = vec![
                    DepStatus {
                        name: "Moonlight".into(),
                        installed: true,
                        required_for: "all".into(),
                        ..Default::default()
                    },
                    DepStatus {
                        name: "Tailscale".into(),
                        installed: true,
                        required_for: "all".into(),
                        ..Default::default()
                    },
                ];
                c.config.insert("GCP_PROJECT".into(), "demo-proj".into());
                c.config
                    .insert("TAILSCALE_AUTH_KEY".into(), "tskey-auth-test".into());
                c.config
                    .insert("GCP_CREDENTIALS_FILE".into(), "/tmp/creds.json".into());
                c.consecutive_status_errors = 0;
                c.status.state = "RUNNING".into();
                c.status.sunshine_ready = true;
                c.schedule_status_poll_timer();
                assert!(c.status_poll_timer.running());

                for attempt in 1..MAX_CONSECUTIVE_STATUS_ERRORS {
                    let gen = c.provider_generation;
                    let _ = c.tx.send(BackendEvent::StatusError {
                        provider: Provider::Gcp,
                        generation: gen,
                        target_generation: 1,
                        error: format!("transient error {attempt}").into(),
                    });
                    c.poll_events(&ui);
                    assert_eq!(c.consecutive_status_errors, attempt);
                    assert!(
                        c.status_poll_timer.running(),
                        "timer should remain armed before reaching {MAX_CONSECUTIVE_STATUS_ERRORS} consecutive errors"
                    );
                }

                let gen = c.provider_generation;
                let _ = c.tx.send(BackendEvent::StatusError {
                    provider: Provider::Gcp,
                    generation: gen,
                    target_generation: 1,
                    error: "final error".into(),
                });
                c.poll_events(&ui);
                assert_eq!(c.consecutive_status_errors, MAX_CONSECUTIVE_STATUS_ERRORS);
                assert!(
                    !c.status_poll_timer.running(),
                    "timer must stop after {MAX_CONSECUTIVE_STATUS_ERRORS} consecutive StatusError events"
                );

                // 3. StatusLoaded resets the consecutive error counter and re-arms for RUNNING VM.
                let gen = c.provider_generation;
                let _ = c.tx.send(BackendEvent::StatusLoaded {
                    provider: Provider::Gcp,
                    generation: gen,
                    target_generation: 1,
                    status: BoxStatus {
                        exists: true,
                        state: "RUNNING".into(),
                        sunshine_ready: true,
                        ..Default::default()
                    },
                });
                c.poll_events(&ui);
                assert_eq!(c.consecutive_status_errors, 0);
                assert!(
                    c.status_poll_timer.running(),
                    "StatusLoaded for RUNNING VM should reset errors and re-arm timer"
                );

                // 4. Manual refresh_all also resets the consecutive error counter.
                c.consecutive_status_errors = MAX_CONSECUTIVE_STATUS_ERRORS;
                c.refresh_all(&ui);
                assert_eq!(c.consecutive_status_errors, 0);
            }
        });
    }

    #[test]
    fn extract_parenthesized_ip_and_format_elapsed() {
        assert_eq!(
            extract_parenthesized_value("IP Assigned (54.169.42.18)"),
            Some("54.169.42.18".into())
        );
        assert_eq!(
            extract_parenthesized_value("Tailscale Online (100.88.14.9)"),
            Some("100.88.14.9".into())
        );
        assert_eq!(extract_parenthesized_value("No parens"), None);
        assert_eq!(format_elapsed_mm_ss(Duration::from_secs(42)), "00:42");
        assert_eq!(format_elapsed_mm_ss(Duration::from_secs(125)), "02:05");
    }

    #[test]
    fn action_id_guards_against_late_cancelled_action_finished() {
        let mut ctrl = AppController::new();
        let first_id = ctrl.allocate_action_id();
        ctrl.active_action_id = Some(first_id);
        ctrl.action_in_flight = true;
        assert!(ctrl.is_active_action(first_id));

        // Simulate cancel_wait clearing active_action_id, followed immediately by a new action.
        ctrl.active_action_id = None;
        assert!(!ctrl.is_active_action(first_id));

        let second_id = ctrl.allocate_action_id();
        assert_ne!(first_id, second_id);
        ctrl.active_action_id = Some(second_id);
        assert!(!ctrl.is_active_action(first_id));
        assert!(ctrl.is_active_action(second_id));
    }

    #[test]
    fn provider_generation_rejects_stale_response_after_roundtrip_switch() {
        let mut ctrl = AppController::new();
        let initial_gen = ctrl.provider_generation;
        assert!(ctrl.is_current_provider_event(Provider::Gcp, initial_gen));

        // Rapid GCP -> AWS -> GCP switch bumps generation twice.
        ctrl.provider = Provider::Aws;
        ctrl.provider_generation += 1;
        ctrl.provider = Provider::Gcp;
        ctrl.provider_generation += 1;

        assert!(!ctrl.is_current_provider_event(Provider::Gcp, initial_gen));
        assert!(ctrl.is_current_provider_event(Provider::Gcp, ctrl.provider_generation));
    }

    #[test]
    fn redact_secrets_masks_flags_env_vars_tokens_and_active_config() {
        let mut config = BTreeMap::new();
        config.insert("SUNSHINE_PASS".into(), "ActiveSunPass".into());
        config.insert("WIN_PASSWORD".into(), "ActiveSunPassExtended!".into());
        config.insert(
            "GITHUB_TOKEN".into(),
            "github_pat_11ACTIVESECRET_XYZ".into(),
        );
        config.insert("GCP_PROJECT".into(), "my-safe-project".into());

        let input = concat!(
            "reinstall.sh windows --password='MARKER_WIN_PASS_12345' --allow-ping\n",
            "tailscale.exe up --authkey='MARKER_TS_KEY_67890' --hostname='cloudrig-box'\n",
            "sunshine.exe --creds 'cloudrig' 'MARKER_SUN_PASS_54321' 2>$null\n",
            "aws ec2 run-instances --user-data IyEvdXNyL2Jpbi9lbnYgYmFzaAo= --image-id ami-123\n",
            "export CLOUDRIG_TS_AUTH_KEY=\"tskey-auth-k123456CNTRL-abcdef987654\"\n",
            "export CLOUDRIG_SUNSHINE_PASS=\"SuperSecretSun99\"\n",
            "token seen: tskey-auth-k99999CNTRL-zyxwvu123456 and ghp_AbCdEf0123456789 in serial log\n",
            "active creds ActiveSunPassExtended! and ActiveSunPass and github_pat_11ACTIVESECRET_XYZ in my-safe-project\n",
            "[cloudrig] Bootstrap complete"
        );
        let redacted = crate::redact::redact_secrets(input, &config);

        for secret in [
            "MARKER_WIN_PASS_12345",
            "MARKER_TS_KEY_67890",
            "MARKER_SUN_PASS_54321",
            "IyEvdXNyL2Jpbi9lbnYgYmFzaAo=",
            "tskey-auth-k123456CNTRL-abcdef987654",
            "SuperSecretSun99",
            "tskey-auth-k99999CNTRL-zyxwvu123456",
            "ghp_AbCdEf0123456789",
            "ActiveSunPassExtended!",
            "ActiveSunPass",
            "github_pat_11ACTIVESECRET_XYZ",
        ] {
            assert!(
                !redacted.contains(secret),
                "expected secret {secret} to be redacted, got:\n{redacted}"
            );
        }

        assert!(redacted.contains("--password=[REDACTED] --allow-ping"));
        assert!(redacted.contains("--authkey=[REDACTED] --hostname='cloudrig-box'"));
        assert!(redacted.contains("--creds [REDACTED] 2>$null"));
        assert!(redacted.contains("--user-data [REDACTED] --image-id ami-123"));
        assert!(redacted.contains("CLOUDRIG_TS_AUTH_KEY=[REDACTED]"));
        assert!(redacted.contains("CLOUDRIG_SUNSHINE_PASS=[REDACTED]"));
        assert!(redacted.contains("token seen: [REDACTED] and [REDACTED] in serial log"));
        assert!(redacted
            .contains("active creds [REDACTED] and [REDACTED] and [REDACTED] in my-safe-project"));
        assert!(redacted.contains("[cloudrig] Bootstrap complete"));
    }

    #[test]
    fn format_diagnostics_bundle_redacts_secrets_in_logs() {
        let mut config = BTreeMap::new();
        config.insert("SUNSHINE_PASS".into(), "ActiveBundlePass99!".into());
        config.insert("WIN_PASSWORD".into(), "WinAdmin#2026Pass".into());

        let logs = vec![
            "[12:00:00] + bash /root/reinstall.sh dd --password=MARKER_WIN_PASS_12345 --allow-ping"
                .to_string(),
            "[12:00:01] tailscale up --authkey tskey-auth-k111-secret222 --ssh".to_string(),
            "[12:00:02] su - gamer -c \"sunshine --creds 'cloudrig' 'MARKER_SUN_PASS_54321'\""
                .to_string(),
            "[12:00:03] active values ActiveBundlePass99! and WinAdmin#2026Pass".to_string(),
            "[12:00:04] [cloudrig] Bootstrap complete".to_string(),
        ];

        let bundle = AppController::format_diagnostics_bundle_from_fields(
            "v0.5.0",
            ".env",
            "cloudrig",
            "GCP",
            "RUNNING",
            "asia-southeast1-b",
            "g2-standard-4",
            "Windows 11 Pro",
            "100 GB",
            "Sunshine",
            &logs,
            &config,
        );

        assert!(!bundle.contains("MARKER_WIN_PASS_12345"));
        assert!(!bundle.contains("tskey-auth-k111-secret222"));
        assert!(!bundle.contains("MARKER_SUN_PASS_54321"));
        assert!(!bundle.contains("ActiveBundlePass99!"));
        assert!(!bundle.contains("WinAdmin#2026Pass"));
        assert!(bundle.contains("--password=[REDACTED] --allow-ping"));
        assert!(bundle.contains("--authkey [REDACTED] --ssh"));
        assert!(bundle.contains("sunshine --creds [REDACTED]\""));
        assert!(bundle.contains("active values [REDACTED] and [REDACTED]"));
        assert!(bundle.contains("[cloudrig] Bootstrap complete"));
    }

    #[test]
    fn cached_secret_values_refresh_on_config_loaded_and_apply_config_entries() {
        run_on_ui_thread(|| {
            let (ui, mut ctrl) = setup_ui_and_controller();

            // Log line containing a value that is not yet configured as a secret.
            ctrl.append_log("pre-existing log with LaterSavedSecret#42".into());

            let mut loaded = BTreeMap::new();
            loaded.insert("SUNSHINE_PASS".into(), "LoadedSecret#1".into());
            loaded.insert("GCP_PROJECT".into(), "my-safe-project".into());
            ctrl.tx.send(BackendEvent::ConfigLoaded(loaded)).unwrap();
            ctrl.poll_events(&ui);

            assert_eq!(ctrl.cached_secret_values, vec!["LoadedSecret#1"]);
            ctrl.append_log("streamed line with LoadedSecret#1 in my-safe-project".into());
            assert!(ctrl
                .logs
                .iter_texts()
                .any(|line| line.ends_with("streamed line with [REDACTED] in my-safe-project")));
            assert!(ctrl
                .logs
                .iter_texts()
                .all(|line| !line.contains("LoadedSecret#1")));

            // Apply a new secret entry; cache must refresh and export must retroactively mask earlier lines.
            ctrl.apply_config_entries(&[("WIN_PASSWORD".into(), "LaterSavedSecret#42".into())]);
            assert_eq!(
                ctrl.cached_secret_values,
                vec!["LaterSavedSecret#42", "LoadedSecret#1"]
            );

            let bundle = ctrl.format_diagnostics_bundle(&ui);
            assert!(!bundle.contains("LoadedSecret#1"));
            assert!(!bundle.contains("LaterSavedSecret#42"));
            assert!(bundle.contains("pre-existing log with [REDACTED]"));
            assert!(bundle.contains("streamed line with [REDACTED] in my-safe-project"));

            // Clearing a secret removes it from the cache.
            ctrl.apply_config_entries(&[("SUNSHINE_PASS".into(), "   ".into())]);
            assert_eq!(ctrl.cached_secret_values, vec!["LaterSavedSecret#42"]);
        });
    }

    #[test]
    fn benchmark_redaction_and_export_600_lines_with_37_plus_config_keys() {
        let mut config = BTreeMap::new();
        for idx in 0..35 {
            config.insert(
                format!("CLOUDRIG_SETTING_{idx:02}"),
                format!("value-{idx:02}"),
            );
        }
        config.insert("SUNSHINE_PASS".into(), "BenchSunPass!99".into());
        config.insert("WIN_PASSWORD".into(), "BenchSunPass!99Extended".into());
        config.insert(
            "TAILSCALE_AUTH_KEY".into(),
            "tskey-auth-kBench12345-xyz".into(),
        );
        config.insert("GITHUB_TOKEN".into(), "github_pat_BenchToken987654".into());
        config.insert("CUSTOM_API_KEY".into(), "bench_api_secret_value".into());
        assert!(config.len() >= 37);

        let raw_lines: Vec<String> = (0..MAX_LOG_LINES)
            .map(|i| match i % 10 {
                0 => format!(
                    "[12:00:{:02}] ssh --password=BenchSunPass!99Extended --allow-ping",
                    i % 60
                ),
                3 => format!(
                    "[12:00:{:02}] active key BenchSunPass!99 and bench_api_secret_value",
                    i % 60
                ),
                7 => format!(
                    "[12:00:{:02}] tailscale up --authkey tskey-auth-kBench12345-xyz",
                    i % 60
                ),
                _ => format!(
                    "[12:00:{:02}] [cloudrig] Provisioning step {i} completed normally",
                    i % 60
                ),
            })
            .collect();

        let cached_start = Instant::now();
        let secret_values = crate::redact::collect_secret_values(&config);
        let cached_lines: Vec<String> = raw_lines
            .iter()
            .map(|line| crate::redact::redact_secrets_with_values(line, &secret_values))
            .collect();
        let cached_bundle = AppController::format_diagnostics_bundle_with_secrets(
            "v0.5.0",
            ".env",
            "cloudrig",
            "GCP",
            "RUNNING",
            "us-central1-a",
            "g2-standard-4",
            "Windows 11 Pro",
            "100 GB",
            "Sunshine",
            cached_lines.len(),
            cached_lines.iter().map(String::as_str),
            &secret_values,
        );
        let cached_elapsed = cached_start.elapsed();

        let uncached_start = Instant::now();
        let uncached_lines: Vec<String> = raw_lines
            .iter()
            .map(|line| crate::redact::redact_secrets(line, &config))
            .collect();
        let uncached_bundle = AppController::format_diagnostics_bundle_from_fields(
            "v0.5.0",
            ".env",
            "cloudrig",
            "GCP",
            "RUNNING",
            "us-central1-a",
            "g2-standard-4",
            "Windows 11 Pro",
            "100 GB",
            "Sunshine",
            &uncached_lines,
            &config,
        );
        let uncached_elapsed = uncached_start.elapsed();

        eprintln!(
            "benchmark 600 lines ({} config keys): cached+single-pass={:?}, uncached-lines+single-pass={:?}",
            config.len(),
            cached_elapsed,
            uncached_elapsed
        );

        assert_eq!(cached_lines, uncached_lines);
        assert_eq!(cached_bundle, uncached_bundle);
        assert!(!cached_bundle.contains("BenchSunPass!99"));
        assert!(!cached_bundle.contains("BenchSunPass!99Extended"));
        assert!(!cached_bundle.contains("tskey-auth-kBench12345-xyz"));
        assert!(!cached_bundle.contains("bench_api_secret_value"));
        assert!(cached_bundle.contains("Log Entries : 600"));
    }

    #[test]
    fn append_log_and_diagnostics_bundle_redact_full_secret_catalog() {
        let mut ctrl = AppController::new();
        ctrl.config
            .insert("SUNSHINE_PASS".into(), "ActiveCatalogPass42!".into());
        ctrl.refresh_cached_secret_values();

        let lines = vec![
            "[12:00:00] pem:\n-----BEGIN PRIVATE KEY-----\nFAKE_CTRL_PEM_BODY\n-----END PRIVATE KEY-----".to_string(),
            "[12:00:01] {\"private_key\": \"-----BEGIN PRIVATE KEY-----\\nFAKE_CTRL_JSON_PEM\\n-----END PRIVATE KEY-----\\n\"}".to_string(),
            "[12:00:02] aws AKIAIOSFODNN7EXAMPLE ASIAIOSFODNN7EXAMPLE AWS_SECRET_ACCESS_KEY=CtrlAwsSecret AWS_SESSION_TOKEN=CtrlAwsSession".to_string(),
            "[12:00:03] Authorization: Bearer eyJctrlBearer.part.sig ya29.a0CtrlOAuthToken_123".to_string(),
            "[12:00:04] ghp_Ctrl1 gho_Ctrl2 ghu_Ctrl3 ghs_Ctrl4 ghr_Ctrl5 github_pat_11Ctrl6 tskey-api-k123-abc".to_string(),
            "[12:00:05] active ActiveCatalogPass42! C:\\cloudrig-ready".to_string(),
        ];

        for line in &lines {
            assert!(ctrl.append_log(line.clone()).is_some());
        }

        let stored: Vec<String> = ctrl.logs.iter_texts().map(str::to_string).collect();
        let bundle = AppController::format_diagnostics_bundle_from_fields(
            "v0.5.0",
            ".env",
            "cloudrig",
            "GCP",
            "RUNNING",
            "asia-southeast1-b",
            "g2-standard-4",
            "Windows 11 Pro",
            "100 GB",
            "Sunshine",
            &lines,
            &ctrl.config,
        );

        let forbidden = [
            "FAKE_CTRL_PEM_BODY",
            "FAKE_CTRL_JSON_PEM",
            "AKIAIOSFODNN7EXAMPLE",
            "ASIAIOSFODNN7EXAMPLE",
            "CtrlAwsSecret",
            "CtrlAwsSession",
            "eyJctrlBearer.part.sig",
            "ya29.a0CtrlOAuthToken_123",
            "ghp_Ctrl1",
            "gho_Ctrl2",
            "ghu_Ctrl3",
            "ghs_Ctrl4",
            "ghr_Ctrl5",
            "github_pat_11Ctrl6",
            "tskey-api-k123-abc",
            "ActiveCatalogPass42!",
        ];

        let joined_stored = stored.join("\n");
        for secret in forbidden {
            assert!(
                !joined_stored.contains(secret),
                "append_log leaked secret {secret} in:\n{joined_stored}"
            );
            assert!(
                !bundle.contains(secret),
                "format_diagnostics_bundle_from_fields leaked secret {secret} in:\n{bundle}"
            );
        }
        assert!(joined_stored.contains("C:\\cloudrig-ready"));
        assert!(bundle.contains("C:\\cloudrig-ready"));
    }

    #[test]
    fn test_parse_rfc3339_to_unix_secs() {
        assert_eq!(parse_rfc3339_to_unix_secs("1970-01-01T00:00:00Z"), Some(0));
        assert_eq!(
            parse_rfc3339_to_unix_secs("2026-12-12T18:15:30Z"),
            parse_rfc3339_to_unix_secs("2026-12-12T10:15:30.123-08:00")
        );
        assert_eq!(
            parse_rfc3339_to_unix_secs("2026-12-13T02:15:30+08:00"),
            parse_rfc3339_to_unix_secs("2026-12-12T18:15:30Z")
        );
        assert_eq!(parse_rfc3339_to_unix_secs(""), None);
        assert_eq!(parse_rfc3339_to_unix_secs("not-a-timestamp"), None);
    }

    #[test]
    fn test_box_status_deserializes_last_start_time_and_hourly_cost() {
        let raw = r#"{
            "exists": true,
            "status": "RUNNING",
            "machine_type": "g4dn.xlarge",
            "region": "ap-southeast-1",
            "external_ip": "1.2.3.4",
            "est_hourly_usd": 0.19,
            "last_start_time": "2026-12-12T18:15:30Z"
        }"#;
        let st: BoxStatus = serde_json::from_str(raw).expect("valid BoxStatus JSON");
        assert!(st.exists);
        assert_eq!(st.state, "RUNNING");
        assert_eq!(st.est_hourly_usd, 0.19);
        assert_eq!(st.last_start_time, "2026-12-12T18:15:30Z");
        assert!(parse_rfc3339_to_unix_secs(&st.last_start_time).is_some());
    }

    #[test]
    fn test_controller_session_timer_restoration() {
        run_on_slint_thread(|ui| {
            let mut ctrl = AppController::new();

            // Verify StatusLoaded restores elapsed session timer & accumulated cost from last_start_time
            ctrl.currency = Currency::Usd;
            ctrl.discovery_synced = true;
            let now_unix = SystemTime::now()
                .duration_since(UNIX_EPOCH)
                .unwrap()
                .as_secs() as i64;
            let one_hour_ago = now_unix - 3600;
            let days = one_hour_ago.div_euclid(86_400);
            let rem = one_hour_ago.rem_euclid(86_400);
            let z = days + 719_468;
            let era = if z >= 0 { z } else { z - 146_096 } / 146_097;
            let doe = (z - era * 146_097) as u64;
            let yoe = (doe - doe / 1460 + doe / 36524 - doe / 146096) / 365;
            let y = (yoe as i64) + era * 400;
            let doy = doe - (365 * yoe + yoe / 4 - yoe / 100);
            let mp = (5 * doy + 2) / 153;
            let d = doy - (153 * mp + 2) / 5 + 1;
            let m = if mp < 10 { mp + 3 } else { mp - 9 };
            let year = y + if m <= 2 { 1 } else { 0 };
            let h = rem / 3600;
            let min = (rem % 3600) / 60;
            let sec = rem % 60;
            let ts = format!("{year:04}-{m:02}-{d:02}T{h:02}:{min:02}:{sec:02}Z");

            let _ = ctrl.tx.send(BackendEvent::StatusLoaded {
                provider: ctrl.provider,
                generation: ctrl.provider_generation,
                target_generation: ctrl.target_generation,
                status: BoxStatus {
                    exists: true,
                    state: "RUNNING".into(),
                    machine_type: "g2-standard-4".into(),
                    zone: "asia-southeast1-b".into(),
                    region: "asia-southeast1".into(),
                    external_ip: "34.1.2.3".into(),
                    tailscale_ip: String::new(),
                    sunshine_ready: false,
                    est_hourly_usd: 0.40,
                    last_start_time: ts,
                    ..Default::default()
                },
            });
            ctrl.poll_events(&ui);

            let timer_text = ui.global::<AppState>().get_vm_session_timer().to_string();
            assert!(
                timer_text.starts_with("01:00:"),
                "expected restored ~1h session timer, got {timer_text}"
            );
            assert!(
                timer_text.contains("$0.40"),
                "expected accumulated session cost ~$0.40, got {timer_text}"
            );
        });
    }

    #[test]
    fn dedup_within_5_seconds_and_prune_after_15_seconds() {
        let mut buf = LogBuffer::new(MAX_LOG_LINES);
        let t0 = Instant::now();

        assert!(buf.append_at("   ".to_string(), t0, fixed_ts).is_none());
        assert!(buf
            .append_at("[12:00:00]   ".to_string(), t0, fixed_ts)
            .is_none());
        assert!(buf.is_empty());

        // First append succeeds; duplicate within 5s is ignored
        assert!(buf
            .append_at("[WARN] disk low".to_string(), t0, fixed_ts)
            .is_some());
        assert!(buf
            .append_at(
                "[WARN] disk low".to_string(),
                t0 + Duration::from_secs(4),
                fixed_ts
            )
            .is_none());
        assert!(buf
            .append_at(
                "[12:00:04] [WARN] disk low".to_string(),
                t0 + Duration::from_secs(4),
                fixed_ts
            )
            .is_none());
        assert_eq!(buf.len(), 1);

        // Same message at >= 5s is accepted again
        assert!(buf
            .append_at(
                "[WARN] disk low".to_string(),
                t0 + Duration::from_secs(5),
                fixed_ts
            )
            .is_some());
        assert_eq!(buf.len(), 2);

        // Exceed 200 distinct entries to trigger 15s dedup map pruning
        for i in 0..205 {
            assert!(buf.append_at(format!("msg-{i}"), t0, fixed_ts).is_some());
        }
        assert!(buf.recent_log_dedup.len() > 200);

        // At t0 + 16s, adding one more entry prunes all t0 entries (16s >= 15s)
        // while keeping "[WARN] disk low" (inserted at t0 + 5s, 11s < 15s) and "fresh-msg".
        let t16 = t0 + Duration::from_secs(16);
        assert!(buf
            .append_at("fresh-msg".to_string(), t16, fixed_ts)
            .is_some());
        assert_eq!(buf.recent_log_dedup.len(), 2);
        assert!(buf.recent_log_dedup.contains_key("[WARN] disk low"));
        assert!(buf.recent_log_dedup.contains_key("fresh-msg"));
    }

    #[test]
    fn ring_buffer_eviction_and_error_count_tracking() {
        let mut buf = LogBuffer::new(4);
        let t0 = Instant::now();

        assert!(buf
            .append_at("[ERROR] err-1".to_string(), t0, fixed_ts)
            .is_some());
        assert!(buf
            .append_at("[INFO] info-2".to_string(), t0, fixed_ts)
            .is_some());
        assert!(buf
            .append_at("[ERR] err-3".to_string(), t0, fixed_ts)
            .is_some());
        assert!(buf
            .append_at("[OK] ok-4".to_string(), t0, fixed_ts)
            .is_some());
        assert_eq!(buf.len(), 4);
        assert_eq!(buf.error_count(), 2);

        // Pushing 5th evicts err-1 -> error_count drops to 1
        let delta5 = buf
            .append_at("[WARN] warn-5".to_string(), t0, fixed_ts)
            .expect("5th append should produce delta");
        assert!(delta5
            .evicted
            .as_ref()
            .expect("5th append should evict err-1")
            .text
            .contains("err-1"));
        assert_eq!(buf.len(), 4);
        assert_eq!(buf.error_count(), 1);
        let texts: Vec<&str> = buf.iter_texts().collect();
        assert!(texts[0].contains("info-2"));
        assert!(texts[3].contains("warn-5"));

        // Pushing 6th evicts info-2 -> error_count stays 1
        let delta6 = buf
            .append_at("[INFO] info-6".to_string(), t0, fixed_ts)
            .expect("6th append should produce delta");
        assert!(delta6
            .evicted
            .as_ref()
            .expect("6th append should evict info-2")
            .text
            .contains("info-2"));
        assert_eq!(buf.error_count(), 1);

        // Pushing 7th evicts err-3 -> error_count drops to 0
        let delta7 = buf
            .append_at("[INFO] info-7".to_string(), t0, fixed_ts)
            .expect("7th append should produce delta");
        assert!(delta7
            .evicted
            .as_ref()
            .expect("7th append should evict err-3")
            .text
            .contains("err-3"));
        assert_eq!(buf.error_count(), 0);

        // Push an error then clear() -> error_count resets to 0
        assert!(buf
            .append_at("[ERROR] err-8".to_string(), t0, fixed_ts)
            .is_some());
        assert_eq!(buf.error_count(), 1);
        buf.clear();
        assert!(buf.is_empty());
        assert_eq!(buf.error_count(), 0);
    }

    #[test]
    fn filter_modes_and_ordering() {
        let mut buf = LogBuffer::new(MAX_LOG_LINES);
        let t0 = Instant::now();

        let lines = [
            "[12:00:01] [UI] ui-one",
            "[12:00:02] [WARN] [BACKEND] warn-two",
            "[12:00:03] [ERROR] [CONFIG] err-three",
            "[12:00:04] [OK] [BACKEND] ok-four",
            "[12:00:05] [ERR] backend-err-five",
            "[12:00:06] plain-info-six",
            "[12:00:07] [OK] [UI] ui-ok-seven",
        ];
        for l in lines {
            assert!(buf.append_at(l.to_string(), t0, fixed_ts).is_some());
        }
        assert_eq!(buf.error_count(), 2);

        // Mode 0: All, oldest-first
        let all_oldest = buf.collect_rows(0, false);
        assert_eq!(all_oldest.len(), 7);
        assert_eq!(all_oldest[0].text.as_str(), lines[0]);
        assert_eq!(all_oldest[0].level.as_str(), "ui");
        assert_eq!(all_oldest[1].level.as_str(), "warn");
        assert_eq!(all_oldest[2].level.as_str(), "error");
        assert_eq!(all_oldest[3].level.as_str(), "ok");
        assert_eq!(all_oldest[4].level.as_str(), "error");
        assert_eq!(all_oldest[5].level.as_str(), "info");
        assert_eq!(all_oldest[6].level.as_str(), "ok");

        // Mode 0: All, newest-first
        let all_newest = buf.collect_rows(0, true);
        assert_eq!(all_newest[0].text.as_str(), lines[6]);
        assert_eq!(all_newest[6].text.as_str(), lines[0]);

        // Mode 1: Warn / Error
        let warn_err = buf.collect_rows(1, false);
        let warn_err_texts: Vec<&str> = warn_err.iter().map(|r| r.text.as_str()).collect();
        assert_eq!(warn_err_texts, vec![lines[1], lines[2], lines[4]]);

        // Mode 2: UI & Config
        let ui_cfg = buf.collect_rows(2, false);
        let ui_cfg_texts: Vec<&str> = ui_cfg.iter().map(|r| r.text.as_str()).collect();
        assert_eq!(ui_cfg_texts, vec![lines[0], lines[2], lines[6]]);

        // Mode 3: Backend CLI
        let backend_only = buf.collect_rows(3, false);
        let backend_texts: Vec<&str> = backend_only.iter().map(|r| r.text.as_str()).collect();
        assert_eq!(backend_texts, vec![lines[1], lines[3], lines[4], lines[5]]);
    }

    #[test]
    fn burst_drain_performs_single_sync_and_linear_work() {
        let mut buf = LogBuffer::new(MAX_LOG_LINES);
        let all_model = Rc::new(VecModel::<LogRow>::default());
        let t0 = Instant::now();

        // Simulate one poll_events drain pass of 600 distinct lines
        let mut logs_dirty = false;
        let mut sync_calls = 0usize;
        for i in 0..MAX_LOG_LINES {
            let line = if i % 10 == 0 {
                format!("[ERROR] burst line {i}")
            } else {
                format!("[BACKEND] burst line {i}")
            };
            logs_dirty |= buf.append_at(line, t0, fixed_ts).is_some();
        }
        if logs_dirty {
            let filtered = buf.collect_rows(0, true);
            all_model.set_vec(filtered);
            sync_calls += 1;
        }

        assert_eq!(sync_calls, 1);
        assert_eq!(buf.len(), MAX_LOG_LINES);
        assert_eq!(buf.error_count(), MAX_LOG_LINES / 10);
        assert_eq!(all_model.row_count(), MAX_LOG_LINES);
        assert!(all_model
            .row_data(0)
            .unwrap()
            .text
            .contains("burst line 599"));

        // A second drain pass containing only duplicates and empty lines should NOT trigger a sync
        let mut dup_dirty = false;
        dup_dirty |= buf
            .append_at("   ".to_string(), t0 + Duration::from_secs(1), fixed_ts)
            .is_some();
        dup_dirty |= buf
            .append_at(
                "[ERROR] burst line 0".to_string(),
                t0 + Duration::from_secs(1),
                fixed_ts,
            )
            .is_some();
        assert!(!dup_dirty);
    }

    #[test]
    fn burst_600_lines_before_vs_after_timing() {
        let lines: Vec<String> = (0..MAX_LOG_LINES)
            .map(|i| {
                if i % 20 == 0 {
                    format!("[ERROR] [BACKEND] streaming step {i}")
                } else if i % 10 == 0 {
                    format!("[WARN] [BACKEND] streaming step {i}")
                } else {
                    format!("[BACKEND] streaming step {i}")
                }
            })
            .collect();

        // Baseline: naive O(M * N) Vec<String> + per-line double-scan + VecModel replacement
        let before_start = Instant::now();
        let mut naive_logs: Vec<String> = Vec::new();
        let mut naive_all = ModelRc::new(VecModel::<LogRow>::default());
        let mut naive_errors = 0i32;
        for line in &lines {
            naive_logs.push(format!("[12:00:00] {line}"));
            if naive_logs.len() > MAX_LOG_LINES {
                let excess = naive_logs.len() - MAX_LOG_LINES;
                naive_logs.drain(0..excess);
            }
            let to_row = |l: &String| LogRow {
                text: SharedString::from(l.as_str()),
                level: SharedString::from(if l.contains("[ERROR]") || l.contains("[ERR]") {
                    "error"
                } else if l.contains("[OK]") {
                    "ok"
                } else if l.contains("[WARN]") {
                    "warn"
                } else if l.contains("[UI]") || l.contains("[CONFIG]") {
                    "ui"
                } else {
                    "info"
                }),
            };
            naive_errors = naive_logs
                .iter()
                .filter(|l| l.contains("[ERROR]") || l.contains("[ERR]"))
                .count() as i32;
            let mut filtered: Vec<LogRow> = naive_logs.iter().map(to_row).collect();
            filtered.reverse();
            naive_all = ModelRc::new(VecModel::from(filtered));
        }
        let before_elapsed = before_start.elapsed();

        // Optimized: O(M + N) LogBuffer ring buffer + single batched sync into persistent VecModel
        let after_start = Instant::now();
        let mut buf = LogBuffer::new(MAX_LOG_LINES);
        let opt_all = Rc::new(VecModel::<LogRow>::default());
        let t0 = Instant::now();
        let mut dirty = false;
        for line in &lines {
            dirty |= buf.append_at(line.clone(), t0, fixed_ts).is_some();
        }
        if dirty {
            let filtered = buf.collect_rows(0, true);
            opt_all.set_vec(filtered);
        }
        let opt_errors = buf.error_count() as i32;
        let after_elapsed = after_start.elapsed();

        assert_eq!(opt_errors, naive_errors);
        assert_eq!(opt_all.row_count(), naive_all.row_count());
        assert!(
            after_elapsed < before_elapsed,
            "expected batched ring buffer ({after_elapsed:?}) to be faster than naive per-line sync ({before_elapsed:?})"
        );
        eprintln!(
            "600-line burst timing: before={before_elapsed:?}, after={after_elapsed:?} ({:.1}x faster)",
            before_elapsed.as_secs_f64() / after_elapsed.as_secs_f64().max(1e-9)
        );
    }

    fn model_rows(model: &VecModel<LogRow>) -> Vec<(String, String)> {
        (0..model.row_count())
            .map(|idx| {
                let row = model.row_data(idx).unwrap();
                (row.text.to_string(), row.level.to_string())
            })
            .collect()
    }

    fn vec_rows(rows: &[LogRow]) -> Vec<(String, String)> {
        rows.iter()
            .map(|row| (row.text.to_string(), row.level.to_string()))
            .collect()
    }

    #[test]
    fn incremental_log_updates_match_collect_rows_across_filters_orders_and_eviction() {
        let t0 = Instant::now();
        let make_line = |i: usize| match i % 6 {
            0 => format!("[UI] ui event {i}"),
            1 => format!("[WARN] [BACKEND] warn event {i}"),
            2 => format!("[ERROR] [CONFIG] config err {i}"),
            3 => format!("[OK] [BACKEND] ok event {i}"),
            4 => format!("[ERR] backend err {i}"),
            _ => format!("plain info {i}"),
        };

        // Test all 4 filter modes x both sort orders x small and medium capacities
        for max_lines in [4usize, 12usize] {
            for filter_index in 0..=3 {
                for newest_first in [false, true] {
                    let mut buf = LogBuffer::new(max_lines);
                    let all_model = Rc::new(VecModel::<LogRow>::default());

                    for i in 0..(max_lines * 3 + 5) {
                        let line = make_line(i);
                        if let Some(delta) = buf.append_at(line.clone(), t0, fixed_ts) {
                            apply_all_logs_delta(&all_model, &delta, filter_index, newest_first);
                        }
                        // Duplicate within 5s should produce None and leave models untouched
                        assert!(buf
                            .append_at(line, t0 + Duration::from_secs(1), fixed_ts)
                            .is_none());

                        let expected_all = buf.collect_rows(filter_index, newest_first);
                        assert_eq!(
                            model_rows(&all_model),
                            vec_rows(&expected_all),
                            "all_logs parity mismatch (max_lines={max_lines}, filter={filter_index}, newest_first={newest_first}, step={i})"
                        );
                    }
                }
            }
        }

        // Verify MAX_LOG_LINES eviction parity at full capacity
        let mut buf = LogBuffer::new(MAX_LOG_LINES);
        let all_model = Rc::new(VecModel::<LogRow>::default());
        for i in 0..(MAX_LOG_LINES + 40) {
            let delta = buf
                .append_at(make_line(i), t0, fixed_ts)
                .expect("distinct line should append");
            apply_all_logs_delta(&all_model, &delta, 1, true);
        }
        let expected_all = buf.collect_rows(1, true);
        assert_eq!(model_rows(&all_model), vec_rows(&expected_all));
    }

    #[test]
    fn lazy_logs_tab_sync_skips_hidden_mutations_and_syncs_on_tab_open() {
        run_on_slint_thread(|ui| {
            let ctrl = AppController::init_and_bind(&ui);
            let state = ui.global::<AppState>();
            let logic = ui.global::<AppLogic>();

            // Start on Home tab (0): LogsTab (6) is hidden.
            assert_eq!(state.get_active_tab(), 0);

            {
                let mut c = ctrl.borrow_mut();
                // Detach from background startup threads spawned by init_and_bind
                // so startup events cannot race with deterministic log assertions.
                c.event_queue = Arc::new(CoalescingEventQueue::new());
                c.logs.clear();
                c.sync_log_models(&ui);
                assert!(!c.all_logs_model_dirty);
                assert_eq!(c.all_logs_model.row_count(), 0);

                // Push 8 lines while LogsTab is hidden (mixing push_log, push_ui_log, and poll_events)
                for i in 0..4 {
                    c.push_log(&ui, format!("[12:00:0{i}] [BACKEND] hidden line {i}"));
                }
                c.push_ui_log(&ui, "error", "hidden ui error");
                for i in 5..8 {
                    let _ = c.event_queue.push(BackendEvent::LogLine(format!(
                        "[12:00:0{i}] [WARN] [BACKEND] hidden warn {i}"
                    )));
                }
                c.poll_events(&ui);

                // all_logs_model MUST remain untouched while hidden, but dirty flag and counts update
                assert!(c.all_logs_model_dirty);
                assert_eq!(c.all_logs_model.row_count(), 0);
                assert_eq!(state.get_log_total_count(), 8);
                assert_eq!(state.get_log_error_count(), 1);
            }

            // Open LogsTab via AppLogic.request-tab-switch(6): lazy sync must populate all_logs_model before activating tab 6
            logic.invoke_request_tab_switch(LOGS_TAB_INDEX);
            assert_eq!(state.get_active_tab(), LOGS_TAB_INDEX);
            {
                let c = ctrl.borrow();
                assert!(!c.all_logs_model_dirty);
                let expected_all = c.logs.collect_rows(c.log_filter_index, c.log_newest_first);
                assert_eq!(model_rows(&c.all_logs_model), vec_rows(&expected_all));
                assert_eq!(state.get_log_shown_count(), expected_all.len() as i32);
            }

            // While on LogsTab (newest-first, filter=0), streaming lines update incrementally
            {
                let mut c = ctrl.borrow_mut();
                let _ = c.event_queue.push(BackendEvent::LogLine(
                    "[12:01:00] [ERROR] active stream err".into(),
                ));
                c.poll_events(&ui);
                assert!(!c.all_logs_model_dirty);
                assert_eq!(c.all_logs_model.row_count(), 9);
                assert_eq!(state.get_log_shown_count(), 9);
                assert_eq!(state.get_log_total_count(), 9);
                assert_eq!(state.get_log_error_count(), 2);
                assert!(c
                    .all_logs_model
                    .row_data(0)
                    .unwrap()
                    .text
                    .contains("active stream err"));
            }

            // Filter change rebuilds all_logs_model
            logic.invoke_select_log_filter(1); // Warn / Error only
            {
                let c = ctrl.borrow();
                let expected_filtered = c.logs.collect_rows(1, c.log_newest_first);
                assert_eq!(model_rows(&c.all_logs_model), vec_rows(&expected_filtered));
                assert_eq!(state.get_log_shown_count(), expected_filtered.len() as i32);
            }

            // Non-matching line while on LogsTab skips all_logs_model mutation
            let shown_before_non_match = state.get_log_shown_count();
            {
                let mut c = ctrl.borrow_mut();
                c.push_ui_log(&ui, "ui", "non-matching info on warn filter");
                assert_eq!(c.all_logs_model.row_count() as i32, shown_before_non_match);
                assert_eq!(state.get_log_shown_count(), shown_before_non_match);
                assert_eq!(state.get_log_total_count(), 10);
            }

            // Order toggle reverses all_logs_model
            logic.invoke_toggle_log_order();
            {
                let c = ctrl.borrow();
                assert!(!c.log_newest_first);
                let expected_filtered = c.logs.collect_rows(1, false);
                assert_eq!(model_rows(&c.all_logs_model), vec_rows(&expected_filtered));
            }

            // Test PendingNav::Tab(LOGS_TAB_INDEX) via unsaved changes modal discard
            logic.invoke_select_log_filter(0);
            logic.invoke_request_tab_switch(5); // Config tab
            assert_eq!(state.get_active_tab(), 5);
            state.set_gcp_dirty(true);
            logic.invoke_request_tab_switch(LOGS_TAB_INDEX);
            assert!(state.get_unsaved_modal_open());
            assert_eq!(state.get_active_tab(), 5);
            {
                let mut c = ctrl.borrow_mut();
                c.push_log(
                    &ui,
                    "[12:02:00] [BACKEND] queued before modal discard".into(),
                );
                assert!(c.all_logs_model_dirty);
            }
            logic.invoke_unsaved_modal_discard();
            assert_eq!(state.get_active_tab(), LOGS_TAB_INDEX);
            {
                let c = ctrl.borrow();
                assert!(!c.all_logs_model_dirty);
                let expected_all = c.logs.collect_rows(c.log_filter_index, c.log_newest_first);
                assert_eq!(model_rows(&c.all_logs_model), vec_rows(&expected_all));
                assert_eq!(state.get_log_shown_count(), expected_all.len() as i32);
            }

            // Test dirty fallback on tab 6 when poll_events drains a burst after direct set_active_tab
            logic.invoke_request_tab_switch(0);
            {
                let mut c = ctrl.borrow_mut();
                c.push_log(
                    &ui,
                    "[12:03:00] [BACKEND] hidden before direct tab set".into(),
                );
                assert!(c.all_logs_model_dirty);
            }
            state.set_active_tab(LOGS_TAB_INDEX);
            {
                let mut c = ctrl.borrow_mut();
                for i in 0..5 {
                    let _ = c.event_queue.push(BackendEvent::LogLine(format!(
                        "[12:03:0{}] [BACKEND] dirty burst line {i}",
                        i + 1
                    )));
                }
                c.poll_events(&ui);
                assert!(!c.all_logs_model_dirty);
                let expected_all = c.logs.collect_rows(c.log_filter_index, c.log_newest_first);
                assert_eq!(model_rows(&c.all_logs_model), vec_rows(&expected_all));
                assert_eq!(state.get_log_shown_count(), expected_all.len() as i32);
            }
        });
    }

    #[test]
    fn single_line_600_wakeups_before_vs_after_timing() {
        let lines: Vec<String> = (0..MAX_LOG_LINES)
            .map(|i| {
                if i % 20 == 0 {
                    format!("[ERROR] [BACKEND] streaming wakeup {i}")
                } else if i % 10 == 0 {
                    format!("[WARN] [BACKEND] streaming wakeup {i}")
                } else {
                    format!("[BACKEND] streaming wakeup {i}")
                }
            })
            .collect();
        let t0 = Instant::now();

        // Before: full collect_rows + VecModel::set_vec on every single-line wakeup
        let before_start = Instant::now();
        let mut before_buf = LogBuffer::new(MAX_LOG_LINES);
        let before_all = Rc::new(VecModel::<LogRow>::default());
        for line in &lines {
            if before_buf.append_at(line.clone(), t0, fixed_ts).is_some() {
                let filtered = before_buf.collect_rows(0, true);
                before_all.set_vec(filtered);
            }
        }
        let before_elapsed = before_start.elapsed();

        // After (hidden LogsTab): dirty flag only while hidden, then single lazy sync on tab open
        let hidden_start = Instant::now();
        let mut hidden_buf = LogBuffer::new(MAX_LOG_LINES);
        let hidden_all = Rc::new(VecModel::<LogRow>::default());
        let mut hidden_dirty = false;
        for line in &lines {
            if hidden_buf.append_at(line.clone(), t0, fixed_ts).is_some() {
                hidden_dirty = true;
            }
        }
        if hidden_dirty {
            hidden_all.set_vec(hidden_buf.collect_rows(0, true));
        }
        let hidden_elapsed = hidden_start.elapsed();

        // After (active LogsTab): incremental all_logs_model update on every wakeup
        let active_start = Instant::now();
        let mut active_buf = LogBuffer::new(MAX_LOG_LINES);
        let active_all = Rc::new(VecModel::<LogRow>::default());
        for line in &lines {
            if let Some(delta) = active_buf.append_at(line.clone(), t0, fixed_ts) {
                apply_all_logs_delta(&active_all, &delta, 0, true);
            }
        }
        let active_elapsed = active_start.elapsed();

        assert_eq!(model_rows(&hidden_all), model_rows(&before_all));
        assert_eq!(model_rows(&active_all), model_rows(&before_all));
        assert!(
            hidden_elapsed < before_elapsed,
            "expected hidden LogsTab lazy sync ({hidden_elapsed:?}) to be faster than full set_vec rebuilds ({before_elapsed:?})"
        );
        assert!(
            active_elapsed < before_elapsed,
            "expected active LogsTab incremental updates ({active_elapsed:?}) to be faster than full set_vec rebuilds ({before_elapsed:?})"
        );
        eprintln!(
            "600 single-line wakeups: before={before_elapsed:?}, hidden_lazy={hidden_elapsed:?} ({:.1}x faster), active_incremental={active_elapsed:?} ({:.1}x faster)",
            before_elapsed.as_secs_f64() / hidden_elapsed.as_secs_f64().max(1e-9),
            before_elapsed.as_secs_f64() / active_elapsed.as_secs_f64().max(1e-9),
        );
    }

    #[test]
    fn error_toast_never_auto_dismisses() {
        let mut timer = ToastTimer::new();
        let t0 = Instant::now();
        timer.show(false, false, t0);
        assert!(!timer.check_expired(t0 + Duration::from_secs(4)));
        assert!(!timer.check_expired(t0 + Duration::from_secs(3600)));
    }

    #[test]
    fn success_toast_auto_dismisses_after_configured_timeout() {
        let mut timer = ToastTimer::new();
        let t0 = Instant::now();
        timer.show(true, false, t0);
        assert!(!timer.check_expired(t0 + Duration::from_secs(3)));
        assert!(timer.check_expired(t0 + Duration::from_secs(4)));
        assert!(!timer.check_expired(t0 + Duration::from_secs(5)));
    }

    #[test]
    fn success_toast_pauses_and_resumes_remaining_duration() {
        let mut timer = ToastTimer::new();
        let t0 = Instant::now();
        timer.show(true, false, t0);

        // Hover/focus after 1 second -> 3 seconds remain
        let t1 = t0 + Duration::from_secs(1);
        timer.set_paused(true, t1);
        assert!(!timer.check_expired(t0 + Duration::from_secs(10)));

        // Unhover/blur at t=10s -> should expire at t=13s
        let t2 = t0 + Duration::from_secs(10);
        timer.set_paused(false, t2);
        assert!(!timer.check_expired(t2 + Duration::from_secs(2)));
        assert!(timer.check_expired(t2 + Duration::from_secs(3)));
    }

    #[test]
    fn success_toast_shown_while_already_paused_waits_for_resume() {
        let mut timer = ToastTimer::new();
        let t0 = Instant::now();
        timer.show(true, true, t0);
        assert!(!timer.check_expired(t0 + Duration::from_secs(20)));

        let t1 = t0 + Duration::from_secs(20);
        timer.set_paused(false, t1);
        assert!(!timer.check_expired(t1 + Duration::from_secs(3)));
        assert!(timer.check_expired(t1 + Duration::from_secs(4)));
    }

    #[test]
    fn disabling_auto_dismiss_keeps_success_toasts_persistent() {
        let mut timer = ToastTimer::new();
        timer.set_timeout_secs(0);
        let t0 = Instant::now();
        timer.show(true, false, t0);
        assert!(!timer.check_expired(t0 + Duration::from_secs(3600)));

        // Also cancels expiration if toggled off while active
        timer.set_timeout_secs(10);
        timer.show(true, false, t0);
        timer.set_timeout_secs(0);
        assert!(!timer.check_expired(t0 + Duration::from_secs(60)));
    }

    #[test]
    fn dismiss_resets_timer_state() {
        let mut timer = ToastTimer::new();
        let t0 = Instant::now();
        timer.show(true, false, t0);
        timer.set_paused(true, t0 + Duration::from_secs(1));
        timer.dismiss();
        assert!(!timer.paused);
        assert!(timer.expires_at.is_none());
        assert!(timer.remaining.is_none());
        assert!(!timer.check_expired(t0 + Duration::from_secs(100)));
    }

    #[test]
    fn next_timeout_tracks_active_paused_and_disabled_states() {
        let mut timer = ToastTimer::new();
        let t0 = Instant::now();
        assert_eq!(timer.next_timeout(t0), None);

        // Error toast has no scheduled timeout
        timer.show(false, false, t0);
        assert_eq!(timer.next_timeout(t0), None);

        // Success toast schedules configured duration
        timer.show(true, false, t0);
        assert_eq!(timer.next_timeout(t0), Some(Duration::from_secs(4)));
        assert_eq!(
            timer.next_timeout(t0 + Duration::from_secs(1)),
            Some(Duration::from_secs(3))
        );

        // Pausing stops the scheduled timeout; resuming returns remaining duration
        timer.set_paused(true, t0 + Duration::from_secs(1));
        assert_eq!(timer.next_timeout(t0 + Duration::from_secs(2)), None);
        timer.set_paused(false, t0 + Duration::from_secs(10));
        assert_eq!(
            timer.next_timeout(t0 + Duration::from_secs(10)),
            Some(Duration::from_secs(3))
        );

        // Disabling auto-dismiss cancels any pending timeout
        timer.set_timeout_secs(0);
        assert_eq!(timer.next_timeout(t0 + Duration::from_secs(10)), None);
    }

    #[test]
    fn timeout_index_mapping_round_trips() {
        for (idx, secs) in [(0, 4), (1, 10), (2, 20), (3, 0)] {
            assert_eq!(toast_timeout_secs_from_index(idx), secs);
            assert_eq!(toast_timeout_index_from_secs(secs), idx);
            assert_eq!(parse_toast_timeout_secs(&secs.to_string()), secs);
        }
        assert_eq!(
            parse_toast_timeout_secs("invalid"),
            DEFAULT_TOAST_TIMEOUT_SECS
        );
    }

    #[test]
    fn active_vm_target_falls_back_to_env_when_selection_stale() {
        let mut ctrl = AppController::new();
        ctrl.provider = Provider::Gcp;
        ctrl.config
            .insert("GCP_INSTANCE_NAME".into(), "cloudrig-box".into());
        ctrl.config
            .insert("GCP_ZONE".into(), "asia-southeast1-a".into());
        ctrl.gcp_disc = Some(GcpDiscovery {
            instances: vec![],
            ..Default::default()
        });
        ctrl.selected_vm_name = Some("deleted-vm".into());

        let target = ctrl.active_vm_target();
        assert!(!target.is_selected);
        assert_eq!(target.name, "cloudrig-box");
        assert_eq!(target.location, "asia-southeast1-a");
    }

    #[test]
    fn active_vm_target_aws_uses_instance_id_flag() {
        let mut ctrl = AppController::new();
        ctrl.provider = Provider::Aws;
        ctrl.config
            .insert("AWS_INSTANCE_NAME".into(), "cloudrig-box".into());
        ctrl.config
            .insert("AWS_REGION".into(), "ap-southeast-1".into());
        ctrl.aws_disc = Some(AwsDiscovery {
            instances: vec![CloudVmInfo {
                name: "cloudrig-aws-2".into(),
                instance_id: "i-0abc123def456".into(),
                status: "STOPPED".into(),
                machine_type: "g5.xlarge".into(),
                ..Default::default()
            }],
            ..Default::default()
        });
        ctrl.selected_vm_name = Some("cloudrig-aws-2".into());

        let target = ctrl.active_vm_target();
        assert!(target.is_selected);
        assert_eq!(target.name, "cloudrig-aws-2");
        assert_eq!(target.location, "ap-southeast-1");
        assert_eq!(target.instance_id, "i-0abc123def456");
        assert!(!ctrl.active_vm_is_running());
        assert!(!ctrl.active_vm_is_missing());

        let mut args = vec!["aws".into(), "destroy".into()];
        ctrl.append_target_flags(&mut args, &target);
        assert_eq!(
            args,
            vec!["aws", "destroy", "--instance-id", "i-0abc123def456"]
        );
    }

    #[test]
    fn provider_generation_rejects_aba_stale_events() {
        let mut ctrl = AppController::new();
        assert_eq!(ctrl.provider, Provider::Gcp);
        let gen0 = ctrl.provider_generation;
        assert!(ctrl.is_current_provider_event(Provider::Gcp, gen0));

        // Switch GCP -> AWS -> GCP (A -> B -> A)
        assert!(ctrl.switch_provider_state(Provider::Aws));
        let gen1 = ctrl.provider_generation;
        assert_ne!(gen1, gen0);
        assert!(ctrl.is_current_provider_event(Provider::Aws, gen1));
        assert!(!ctrl.is_current_provider_event(Provider::Gcp, gen0));

        assert!(ctrl.switch_provider_state(Provider::Gcp));
        let gen2 = ctrl.provider_generation;
        assert_ne!(gen2, gen1);
        assert_ne!(gen2, gen0);

        // Stale GCP event from gen0 must be rejected even though provider is GCP again.
        assert!(!ctrl.is_current_provider_event(Provider::Gcp, gen0));
        assert!(!ctrl.is_current_provider_event(Provider::Aws, gen1));
        assert!(ctrl.is_current_provider_event(Provider::Gcp, gen2));
        assert!(!ctrl.cloud_synced);
    }

    #[test]
    fn parse_log_line_handles_standard_ascii_timestamp() {
        let (has_ts, body) = parse_log_line("[12:34:56] [OK] VM started");
        assert!(has_ts);
        assert_eq!(body, "[OK] VM started");
    }

    #[test]
    fn parse_log_line_handles_utf8_after_timestamp() {
        let (has_ts, body) = parse_log_line("[08:05:09] 🚀 Ready — 连接成功");
        assert!(has_ts);
        assert_eq!(body, "🚀 Ready — 连接成功");
    }

    #[test]
    fn parse_log_line_does_not_panic_when_utf8_crosses_byte_10() {
        // Byte 0='[', 3=':', 6=':', and '🔥' spans bytes 8..12 so byte 10 is mid-codepoint.
        let line = "[00:00:0🔥] multi-byte payload";
        let (has_ts, body) = parse_log_line(line);
        assert!(!has_ts);
        assert_eq!(body, line);

        // Em-dash '—' is 3 bytes (8..11), also crossing byte 10.
        let line2 = "[12:34:5—] another log";
        let (has_ts2, body2) = parse_log_line(line2);
        assert!(!has_ts2);
        assert_eq!(body2, line2);
    }

    #[test]
    fn parse_log_line_handles_plain_and_empty_lines() {
        let (has_ts, body) = parse_log_line("   plain message   ");
        assert!(!has_ts);
        assert_eq!(body, "plain message");

        let (has_ts_empty, body_empty) = parse_log_line("[12:34:56]   ");
        assert!(has_ts_empty);
        assert!(body_empty.is_empty());
    }

    #[test]
    fn estimate_vm_hourly_usd_gcp_spot_and_ondemand() {
        let gcp_disc = GcpDiscovery {
            presets: vec![
                GcpPreset {
                    machine_type: "n1-standard-4".into(),
                    gpu_type: "nvidia-tesla-t4".into(),
                    gpu_spot_usd_per_hour: 0.14,
                    est_spot_usd_per_hour: 0.22,
                    est_ondemand_usd_per_hour: 0.55,
                    ..Default::default()
                },
                GcpPreset {
                    machine_type: "g2-standard-4".into(),
                    gpu_type: "nvidia-l4".into(),
                    built_in_gpu: true,
                    gpu_count: 1.0,
                    gpu_spot_usd_per_hour: 0.25,
                    est_spot_usd_per_hour: 0.35,
                    est_ondemand_usd_per_hour: 0.85,
                    ..Default::default()
                },
            ],
            ..Default::default()
        };

        assert!(
            (estimate_vm_hourly_usd(
                Provider::Gcp,
                Some(&gcp_disc),
                None,
                "n1-standard-4",
                "nvidia-tesla-t4",
                1.0,
                true
            ) - 0.22)
                .abs()
                < 1e-9
        );
        assert!(
            (estimate_vm_hourly_usd(
                Provider::Gcp,
                Some(&gcp_disc),
                None,
                "n1-standard-4",
                "nvidia-tesla-t4",
                1.0,
                false
            ) - 0.55)
                .abs()
                < 1e-9
        );
        // Zero gpu_count (e.g. legacy JSON without gpu_count) falls back to single-GPU rate
        assert!(
            (estimate_vm_hourly_usd(
                Provider::Gcp,
                Some(&gcp_disc),
                None,
                "n1-standard-4",
                "nvidia-tesla-t4",
                0.0,
                true
            ) - 0.22)
                .abs()
                < 1e-9
        );
        // Multi-GPU attachable GCP VM scales GPU portion while keeping CPU+RAM constant:
        // cpu_ram_spot = 0.22 - 0.14 = 0.08; 4 GPUs => 0.08 + 0.14 * 4 = 0.64 spot
        // ondemand => 0.55 * (0.64 / 0.22) = 1.60
        assert!(
            (estimate_vm_hourly_usd(
                Provider::Gcp,
                Some(&gcp_disc),
                None,
                "n1-standard-4",
                "nvidia-tesla-t4",
                4.0,
                true
            ) - 0.64)
                .abs()
                < 1e-9
        );
        assert!(
            (estimate_vm_hourly_usd(
                Provider::Gcp,
                Some(&gcp_disc),
                None,
                "n1-standard-4",
                "nvidia-tesla-t4",
                4.0,
                false
            ) - 1.60)
                .abs()
                < 1e-9
        );
        // Built-in GPU machine (g2-) does not double-scale when gpu_count > 1
        assert!(
            (estimate_vm_hourly_usd(
                Provider::Gcp,
                Some(&gcp_disc),
                None,
                "g2-standard-4",
                "nvidia-l4",
                4.0,
                true
            ) - 0.35)
                .abs()
                < 1e-9
        );
        assert!(
            (estimate_vm_hourly_usd(
                Provider::Gcp,
                Some(&gcp_disc),
                None,
                "g2-standard-4",
                "nvidia-l4",
                4.0,
                false
            ) - 0.85)
                .abs()
                < 1e-9
        );
        // Fallback by machine_type when gpu_type is empty
        assert!(
            (estimate_vm_hourly_usd(
                Provider::Gcp,
                Some(&gcp_disc),
                None,
                "g2-standard-4",
                "",
                1.0,
                true
            ) - 0.35)
                .abs()
                < 1e-9
        );
        // Unknown machine returns 0.0
        assert_eq!(
            estimate_vm_hourly_usd(
                Provider::Gcp,
                Some(&gcp_disc),
                None,
                "unknown",
                "",
                1.0,
                true
            ),
            0.0
        );
    }

    #[test]
    fn estimate_vm_hourly_usd_aws_uses_spot_flag_from_discovery_fixture() {
        let raw = include_str!("../../testdata/fixtures/aws_discovery.json");
        let aws_disc: AwsDiscovery =
            serde_json::from_str(raw).expect("aws_discovery.json should deserialize");

        let spot_vm = &aws_disc.instances[0];
        assert!(spot_vm.spot);
        let spot_rate = estimate_vm_hourly_usd(
            Provider::Aws,
            None,
            Some(&aws_disc),
            &spot_vm.machine_type,
            &spot_vm.gpu_type,
            spot_vm.gpu_count as f64,
            spot_vm.spot,
        );
        assert!((spot_rate - 0.16).abs() < 1e-9);

        let ondemand_vm = &aws_disc.instances[1];
        assert!(!ondemand_vm.spot);
        let ondemand_rate = estimate_vm_hourly_usd(
            Provider::Aws,
            None,
            Some(&aws_disc),
            &ondemand_vm.machine_type,
            &ondemand_vm.gpu_type,
            ondemand_vm.gpu_count as f64,
            ondemand_vm.spot,
        );
        assert_eq!(ondemand_rate, 0.0);

        // Missing discovery returns 0.0
        let manual_disc = AwsDiscovery {
            presets: vec![AwsPreset {
                machine_type: "g5.xlarge".into(),
                est_spot_usd_per_hour: 0.31,
                ..Default::default()
            }],
            ..Default::default()
        };
        assert_eq!(
            estimate_vm_hourly_usd(Provider::Aws, None, None, "g5.xlarge", "", 1.0, true),
            0.0
        );
        assert!(
            (estimate_vm_hourly_usd(
                Provider::Aws,
                None,
                Some(&manual_disc),
                "g5.xlarge",
                "",
                4.0,
                true
            ) - 0.31)
                .abs()
                < 1e-9
        );
    }

    #[test]
    fn session_timer_deduplicates_within_same_second_and_updates_on_next_second() {
        let mut ctrl = AppController::new();
        let t0 = Instant::now();
        ctrl.running_since = Some(t0);
        ctrl.status.exists = true;
        ctrl.status.est_hourly_usd = 1.0;

        let first = ctrl.format_session_timer_text_at(t0, None, false);
        assert_eq!(first.as_deref(), Some("00:00:00 (RM 0.00)"));
        assert_eq!(ctrl.last_rendered_session_sec, Some(0));

        // Repeated ticks within the same second are skipped.
        assert_eq!(
            ctrl.format_session_timer_text_at(t0 + Duration::from_millis(100), None, false),
            None
        );
        assert_eq!(
            ctrl.format_session_timer_text_at(t0 + Duration::from_millis(999), None, false),
            None
        );

        // Next elapsed second triggers exactly one render.
        let second = ctrl.format_session_timer_text_at(t0 + Duration::from_secs(1), None, false);
        assert_eq!(second.as_deref(), Some("00:00:01 (RM 0.00)"));
        assert_eq!(ctrl.last_rendered_session_sec, Some(1));

        // Subsequent tick in second 1 is skipped again.
        assert_eq!(
            ctrl.format_session_timer_text_at(t0 + Duration::from_millis(1500), None, false),
            None
        );
    }

    #[test]
    fn session_timer_deduplicates_with_running_started_unix_and_clears_on_stop() {
        let mut ctrl = AppController::new();
        let t0 = Instant::now();
        let start_unix = 1_700_000_000i64;
        ctrl.running_started_unix = Some(start_unix);
        ctrl.running_since = Some(t0);
        ctrl.currency = Currency::Usd;
        ctrl.status.exists = true;
        ctrl.status.est_hourly_usd = 0.40;

        // 1 hour after start_unix renders restored elapsed time & cost.
        let one_hr = start_unix + 3600;
        assert_eq!(
            ctrl.format_session_timer_text_at(t0, Some(one_hr), false)
                .as_deref(),
            Some("01:00:00 ($0.40)")
        );
        assert_eq!(ctrl.last_rendered_session_sec, Some(3600));

        // Same Unix second is deduplicated even if Instant advances.
        assert_eq!(
            ctrl.format_session_timer_text_at(t0 + Duration::from_millis(400), Some(one_hr), false),
            None
        );

        // Next Unix second triggers one render.
        assert_eq!(
            ctrl.format_session_timer_text_at(t0 + Duration::from_secs(1), Some(one_hr + 1), false)
                .as_deref(),
            Some("01:00:01 ($0.40)")
        );
        assert_eq!(ctrl.last_rendered_session_sec, Some(3601));

        // Stopping clears running_started_unix, running_since, and last_rendered_session_sec.
        ctrl.stop_session_timer();
        assert!(ctrl.running_started_unix.is_none());
        assert!(ctrl.running_since.is_none());
        assert!(ctrl.last_rendered_session_sec.is_none());
        assert_eq!(
            ctrl.format_session_timer_text_at(t0, Some(one_hr + 2), true)
                .as_deref(),
            Some("Idle ($0.00)")
        );
    }

    #[test]
    fn session_timer_force_refresh_repaints_on_currency_and_pricing_changes() {
        let mut ctrl = AppController::new();
        let t0 = Instant::now();
        ctrl.running_since = Some(t0);
        ctrl.currency = Currency::Myr;
        ctrl.status.exists = true;
        ctrl.status.est_hourly_usd = 3.6;

        let t_one_hr = t0 + Duration::from_secs(3600);
        assert_eq!(
            ctrl.format_session_timer_text_at(t_one_hr, None, false)
                .as_deref(),
            Some("01:00:00 (RM 16.02)")
        );

        // Unforced tick in the same second is deduplicated.
        assert_eq!(
            ctrl.format_session_timer_text_at(t_one_hr + Duration::from_millis(200), None, false),
            None
        );

        // Currency toggle forces immediate repaint in the same second.
        ctrl.currency = Currency::Usd;
        assert_eq!(
            ctrl.format_session_timer_text_at(t_one_hr + Duration::from_millis(200), None, true)
                .as_deref(),
            Some("01:00:00 ($3.60)")
        );

        // Pricing update forces immediate repaint in the same second.
        ctrl.status.est_hourly_usd = 7.2;
        assert_eq!(
            ctrl.format_session_timer_text_at(t_one_hr + Duration::from_millis(400), None, true)
                .as_deref(),
            Some("01:00:00 ($7.20)")
        );
    }

    #[test]
    fn session_timer_clears_state_when_stopped() {
        let mut ctrl = AppController::new();
        let t0 = Instant::now();
        ctrl.running_since = Some(t0);
        assert!(ctrl
            .format_session_timer_text_at(t0 + Duration::from_secs(5), None, false)
            .is_some());
        assert_eq!(ctrl.last_rendered_session_sec, Some(5));

        ctrl.stop_session_timer();
        assert!(ctrl.running_since.is_none());
        assert!(ctrl.running_started_unix.is_none());
        assert!(ctrl.last_rendered_session_sec.is_none());
        assert_eq!(
            ctrl.format_session_timer_text_at(t0 + Duration::from_secs(5), None, true)
                .as_deref(),
            Some("Idle (RM 0.00)")
        );
    }

    #[test]
    fn session_timer_transitions_to_10m_and_2m_warnings_and_clears_on_stop_or_zero_cap() {
        run_on_ui_thread(|| {
            let (ui, mut ctrl) = setup_ui_and_controller();
            ctrl.cloud_synced = true;
            ctrl.cloud_syncing = false;
            ctrl.currency = Currency::Usd;
            ctrl.status.exists = true;
            ctrl.status.est_hourly_usd = 1.0;
            ctrl.config
                .insert("GAME_MAX_SESSION_HOURS".into(), "2".into());

            let t0 = Instant::now();
            let start_unix = 1_700_000_000i64;
            ctrl.running_started_unix = Some(start_unix);
            ctrl.running_since = Some(t0);

            // 15 minutes remaining (1h45m elapsed): normal elapsed display, no warning.
            let at_15m_left = start_unix + 2 * 3600 - 15 * 60;
            ctrl.sync_session_timer_at(&ui, t0, Some(at_15m_left), true);
            let state = ui.global::<AppState>();
            assert_eq!(state.get_vm_session_timer().as_str(), "01:45:00 ($1.75)");
            assert_eq!(state.get_vm_session_timer_subtext().as_str(), "");
            assert_eq!(state.get_session_warning_level(), 0);
            assert_eq!(state.get_session_warning_text().as_str(), "");
            assert!(!state.get_toast_visible());

            // 10 minutes remaining: amber warning (level 1), countdown text, banner, and one-shot toast.
            let at_10m_left = start_unix + 2 * 3600 - 10 * 60;
            ctrl.sync_session_timer_at(&ui, t0, Some(at_10m_left), false);
            assert_eq!(state.get_vm_session_timer().as_str(), "10:00 left ($1.83)");
            assert_eq!(
                state.get_vm_session_timer_subtext().as_str(),
                "Elapsed 01:50:00"
            );
            assert_eq!(state.get_session_warning_level(), 1);
            assert!(state.get_session_warning_text().contains("10:00"));
            assert!(!state.get_session_warning_dismissed());
            assert!(state.get_toast_visible());
            assert!(state.get_toast_text().contains("<= 10 min"));

            // Dismissing the banner and clearing toast stays dismissed within level 1.
            ctrl.dismiss_session_warning(&ui);
            state.set_toast_visible(false);
            ctrl.sync_session_timer_at(&ui, t0, Some(at_10m_left + 1), false);
            assert!(state.get_session_warning_dismissed());
            assert!(!state.get_toast_visible());

            // 2 minutes remaining: red warning (level 2), re-opens banner, fires one-shot 2m toast.
            let at_2m_left = start_unix + 2 * 3600 - 2 * 60;
            ctrl.sync_session_timer_at(&ui, t0, Some(at_2m_left), false);
            assert_eq!(state.get_vm_session_timer().as_str(), "02:00 left ($1.97)");
            assert_eq!(state.get_session_warning_level(), 2);
            assert!(state.get_session_warning_text().contains("02:00"));
            assert!(!state.get_session_warning_dismissed());
            assert!(state.get_toast_visible());
            assert!(state.get_toast_text().contains("<= 2 min"));

            // Setting GAME_MAX_SESSION_HOURS=0 suppresses countdown warnings and restores elapsed time.
            ctrl.config
                .insert("GAME_MAX_SESSION_HOURS".into(), "0".into());
            ctrl.sync_session_timer_at(&ui, t0, Some(at_2m_left), true);
            assert_eq!(state.get_vm_session_timer().as_str(), "01:58:00 ($1.97)");
            assert_eq!(state.get_vm_session_timer_subtext().as_str(), "");
            assert_eq!(state.get_session_warning_level(), 0);
            assert_eq!(state.get_session_warning_text().as_str(), "");

            // Re-enable cap and verify stopping the VM clears warning state.
            ctrl.config
                .insert("GAME_MAX_SESSION_HOURS".into(), "2".into());
            ctrl.sync_session_timer_at(&ui, t0, Some(at_2m_left), true);
            assert_eq!(state.get_session_warning_level(), 2);

            ctrl.stop_session_timer();
            ctrl.sync_session_timer_at(&ui, t0, Some(at_2m_left + 1), true);
            assert_eq!(state.get_vm_session_timer().as_str(), "Idle ($0.00)");
            assert_eq!(state.get_vm_session_timer_subtext().as_str(), "");
            assert_eq!(state.get_session_warning_level(), 0);
            assert_eq!(state.get_session_warning_text().as_str(), "");
            assert!(!state.get_session_warning_dismissed());
        });
    }

    #[test]
    fn coalescing_queue_coalesces_bursts_and_rearms_after_drain() {
        let queue = CoalescingEventQueue::new();
        let mut wakeups = 0usize;
        for i in 0..50usize {
            if queue.push(i) {
                wakeups += 1;
            }
        }
        assert_eq!(wakeups, 1, "burst of 50 events should schedule 1 wakeup");

        let mut drained = Vec::new();
        queue.drain(|ev| drained.push(ev));
        assert_eq!(drained, (0..50).collect::<Vec<_>>());

        // Pushing after drain must re-arm the wakeup flag.
        assert!(queue.push(99));
        let mut drained2 = Vec::new();
        queue.drain(|ev| drained2.push(ev));
        assert_eq!(drained2, vec![99]);
    }

    #[test]
    fn coalescing_relay_drains_concurrent_bursts_without_lost_events_or_wakeups() {
        let (tx, rx) = mpsc::channel::<usize>();
        let queue = Arc::new(CoalescingEventQueue::new());
        let (wake_tx, wake_rx) = mpsc::channel::<()>();
        let wakeup_count = Arc::new(AtomicUsize::new(0));

        let relay_handle = {
            let wake_count = Arc::clone(&wakeup_count);
            spawn_event_relay(rx, Arc::clone(&queue), move || {
                wake_count.fetch_add(1, Ordering::Relaxed);
                wake_tx.send(()).is_ok()
            })
        };

        let threads = 4usize;
        let per_thread = 500usize;
        let total = threads * per_thread;

        let mut producers = Vec::new();
        for t in 0..threads {
            let tx_clone = tx.clone();
            producers.push(thread::spawn(move || {
                for i in 0..per_thread {
                    tx_clone.send(t * per_thread + i).unwrap();
                }
            }));
        }
        drop(tx);

        // Simulate the UI thread waking only when signalled by the relay.
        let mut received = Vec::with_capacity(total);
        while received.len() < total {
            wake_rx
                .recv_timeout(Duration::from_secs(5))
                .expect("timed out waiting for UI wakeup — possible lost wakeup");
            queue.drain(|ev| received.push(ev));
        }

        for p in producers {
            p.join().unwrap();
        }
        // Relay thread must exit cleanly once all senders are dropped.
        relay_handle.join().unwrap();

        received.sort_unstable();
        assert_eq!(received.len(), total);
        assert_eq!(received, (0..total).collect::<Vec<_>>());
        assert!(
            wakeup_count.load(Ordering::Relaxed) <= total,
            "wakeups should never exceed event count"
        );
    }

    #[test]
    fn measure_idle_and_running_wakeup_rates() {
        // Idle state: no active timers, relay blocked on rx.recv() -> 0 wakeups/sec.
        let (_tx, rx) = mpsc::channel::<usize>();
        let queue = Arc::new(CoalescingEventQueue::new());
        let idle_wakeups = Arc::new(AtomicUsize::new(0));
        let idle_wakeups_ref = Arc::clone(&idle_wakeups);
        let relay = spawn_event_relay(rx, Arc::clone(&queue), move || {
            idle_wakeups_ref.fetch_add(1, Ordering::Relaxed);
            true
        });
        thread::sleep(Duration::from_millis(250));
        assert_eq!(
            idle_wakeups.load(Ordering::Relaxed),
            0,
            "idle UI should receive 0 wakeups/sec (down from 10/sec with 100ms polling)"
        );
        drop(_tx);
        relay.join().unwrap();

        // Running state: 100ms ticks (10 Hz) vs 1 Hz second-guarded renders over 3 simulated seconds.
        let mut ctrl = AppController::new();
        let t0 = Instant::now();
        ctrl.running_since = Some(t0);
        ctrl.status.exists = true;
        ctrl.status.est_hourly_usd = 0.5;
        let mut renders_at_10hz_calls = 0usize;
        for step in 0..30u64 {
            if ctrl
                .format_session_timer_text_at(t0 + Duration::from_millis(step * 100), None, false)
                .is_some()
            {
                renders_at_10hz_calls += 1;
            }
        }
        assert_eq!(
            renders_at_10hz_calls, 3,
            "3 seconds should render at most 3 times (1/sec), not 30 times (10/sec)"
        );
    }

    #[test]
    fn config_loaded_preserves_dirty_sections_and_refreshes_clean_sections() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            let state = ui.global::<AppState>();

            // Pre-populate dirty GCP and Streaming edits
            ctrl.config.insert("GCP_DISK_GB".into(), "120".into());
            ctrl.config.insert("GCP_GPU_COUNT".into(), "2".into());
            ctrl.selected_gpu_count = 2.0;
            ctrl.config.insert("GAME_RES".into(), "2560x1440".into());
            state.set_gcp_disk_gb("120".into());
            state.set_game_res("2560x1440".into());
            state.set_gcp_dirty(true);
            state.set_streaming_dirty(true);

            // Clean sections
            state.set_aws_dirty(false);
            state.set_safety_dirty(false);
            state.set_aws_disk_gb("80".into());
            state.set_game_idle_min("15".into());

            // Simulate background ConfigLoaded with different values everywhere
            let mut incoming = BTreeMap::new();
            incoming.insert("GCP_DISK_GB".into(), "60".into());
            incoming.insert("GCP_GPU_COUNT".into(), "1".into());
            incoming.insert("GAME_RES".into(), "1280x720".into());
            incoming.insert("AWS_DISK_GB".into(), "200".into());
            incoming.insert("GAME_IDLE_MIN".into(), "30".into());

            let (tx, rx) = mpsc::channel();
            ctrl.rx = Some(rx);
            tx.send(BackendEvent::ConfigLoaded(incoming)).unwrap();
            ctrl.poll_events(&ui);

            // Dirty sections preserved in both UI and self.config
            assert_eq!(state.get_gcp_disk_gb().as_str(), "120");
            assert_eq!(
                ctrl.config.get("GCP_DISK_GB").map(String::as_str),
                Some("120")
            );
            assert_eq!(
                ctrl.config.get("GCP_GPU_COUNT").map(String::as_str),
                Some("2")
            );
            assert!(AppController::gpu_count_eq(ctrl.selected_gpu_count, 2.0));
            assert_eq!(state.get_game_res().as_str(), "2560x1440");
            assert_eq!(
                ctrl.config.get("GAME_RES").map(String::as_str),
                Some("2560x1440")
            );

            // Clean sections refreshed
            assert_eq!(state.get_aws_disk_gb().as_str(), "200");
            assert_eq!(
                ctrl.config.get("AWS_DISK_GB").map(String::as_str),
                Some("200")
            );
            assert_eq!(state.get_game_idle_min().as_str(), "30");
            assert_eq!(
                ctrl.config.get("GAME_IDLE_MIN").map(String::as_str),
                Some("30")
            );

            // Notice logged in UI logs
            assert!(
                ctrl.logs.iter_texts().any(|l| {
                    l.contains("Preserved unsaved edits")
                        && l.contains("GCP")
                        && l.contains("Streaming")
                }),
                "expected dirty-section preservation notice in logs: {:?}",
                ctrl.logs.iter_texts().collect::<Vec<_>>()
            );
        });
    }

    #[test]
    fn aws_discovery_and_gpu_count_selection_do_not_mutate_gcp_gpu_count() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();

            ctrl.selected_gpu_count = 2.0;
            ctrl.config.insert("GCP_GPU_COUNT".into(), "2".into());

            // Switch to AWS and receive AWS discovery with 1-GPU and 4-GPU presets
            ctrl.provider = Provider::Aws;
            let disc = AwsDiscovery {
                presets: vec![
                    AwsPreset {
                        machine_type: "g5.xlarge".into(),
                        gpu_label: "NVIDIA A10G".into(),
                        gpu_count: 1,
                        est_spot_usd_per_hour: 0.4,
                        est_ondemand_usd_per_hour: 1.0,
                        live_price: true,
                    },
                    AwsPreset {
                        machine_type: "g5.12xlarge".into(),
                        gpu_label: "NVIDIA A10G".into(),
                        gpu_count: 4,
                        est_spot_usd_per_hour: 1.6,
                        est_ondemand_usd_per_hour: 4.0,
                        live_price: true,
                    },
                ],
                ..Default::default()
            };

            let (tx, rx) = mpsc::channel();
            ctrl.rx = Some(rx);
            tx.send(BackendEvent::AwsDiscovered {
                generation: ctrl.provider_generation,
                discovery: disc,
            })
            .unwrap();
            ctrl.poll_events(&ui);

            assert!(AppController::gpu_count_eq(ctrl.selected_gpu_count, 2.0));
            assert_eq!(
                ctrl.config.get("GCP_GPU_COUNT").map(String::as_str),
                Some("2")
            );
            assert!(AppController::gpu_count_eq(
                ctrl.aws_selected_gpu_count,
                1.0
            ));

            // Select 4 GPUs on AWS: must only update AWS display state, not GCP_GPU_COUNT
            ctrl.select_gpu_count(&ui, 1);
            assert!(AppController::gpu_count_eq(
                ctrl.aws_selected_gpu_count,
                4.0
            ));
            assert!(AppController::gpu_count_eq(ctrl.selected_gpu_count, 2.0));
            assert_eq!(
                ctrl.config.get("GCP_GPU_COUNT").map(String::as_str),
                Some("2")
            );
            assert_eq!(
                ctrl.saving_config_count, 0,
                "AWS GPU count filter should not invoke save_entries"
            );

            // Saving all settings while on AWS must not overwrite GCP_GPU_COUNT with AWS count
            ctrl.save_all_settings_with_refresh(&ui, false);
            assert_eq!(
                ctrl.config.get("GCP_GPU_COUNT").map(String::as_str),
                Some("2")
            );
        });
    }

    #[test]
    fn provider_saves_include_disk_keys() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            let state = ui.global::<AppState>();
            let (tx, rx) = mpsc::channel();
            ctrl.rx = Some(rx);

            state.set_gcp_disk_gb("90".into());
            state.set_gcp_games_disk_gb("250".into());
            state.set_gcp_disk_type_index(1); // pd-ssd
            ctrl.save_all_settings_with_refresh(&ui, false);
            assert_ne!(
                ctrl.config.get("GCP_DISK_GB").map(String::as_str),
                Some("90"),
                "self.config must not mutate before SettingsSaved ok=true"
            );
            tx.send(BackendEvent::SettingsSaved {
                section: "all".into(),
                ok: true,
                message: "All settings saved to .env".into(),
                detail: "Saved".into(),
                refresh_cloud: false,
            })
            .unwrap();
            ctrl.poll_events(&ui);
            assert_eq!(
                ctrl.config.get("GCP_DISK_GB").map(String::as_str),
                Some("90")
            );
            assert_eq!(
                ctrl.config.get("GCP_GAMES_DISK_GB").map(String::as_str),
                Some("250")
            );
            assert_eq!(
                ctrl.config.get("GCP_DISK_TYPE").map(String::as_str),
                Some("pd-ssd")
            );

            state.set_aws_disk_gb("150".into());
            state.set_aws_disk_type_index(2); // io2
            ctrl.save_all_settings_with_refresh(&ui, false);
            assert_ne!(
                ctrl.config.get("AWS_DISK_GB").map(String::as_str),
                Some("150"),
                "self.config must not mutate before SettingsSaved ok=true"
            );
            tx.send(BackendEvent::SettingsSaved {
                section: "all".into(),
                ok: true,
                message: "All settings saved to .env".into(),
                detail: "Saved".into(),
                refresh_cloud: false,
            })
            .unwrap();
            ctrl.poll_events(&ui);
            assert_eq!(
                ctrl.config.get("AWS_DISK_GB").map(String::as_str),
                Some("150")
            );
            assert_eq!(
                ctrl.config.get("AWS_DISK_TYPE").map(String::as_str),
                Some("io2")
            );
        });
    }

    #[test]
    fn start_action_queues_save_then_launches_and_prevents_double_execution() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            let state = ui.global::<AppState>();

            state.set_gcp_disk_gb("120".into());
            state.set_gcp_dirty(true);

            // Detach backend channel before triggering so we drive SettingsSaved deterministically
            let (tx, rx) = mpsc::channel();
            ctrl.start_action(&ui, vec!["gcp".into(), "create".into()], "Create Box");
            ctrl.rx = Some(rx);

            assert_eq!(ctrl.saving_config_count, 1);
            assert!(ctrl.effective_busy());
            assert!(state.get_busy());
            assert!(state.get_saving_config());
            assert_eq!(
                ctrl.pending_action,
                Some(PendingAction {
                    args: vec!["gcp".into(), "create".into()],
                    label: "Create Box".into(),
                })
            );
            assert_ne!(
                ctrl.config.get("GCP_DISK_GB").map(String::as_str),
                Some("120"),
                "self.config must not mutate before SettingsSaved ok=true"
            );

            // Second action while busy/pending must be rejected
            ctrl.start_action(&ui, vec!["gcp".into(), "stop".into()], "Stop Box");
            assert_eq!(
                ctrl.pending_action.as_ref().map(|p| p.label.as_str()),
                Some("Create Box")
            );

            // Deliver SettingsSaved ok=true -> commits config, clears dirty flags, and starts queued Create Box
            tx.send(BackendEvent::SettingsSaved {
                section: "all".into(),
                ok: true,
                message: "All settings saved to .env".into(),
                detail: "Saved".into(),
                refresh_cloud: false,
            })
            .unwrap();
            ctrl.poll_events(&ui);

            assert_eq!(
                ctrl.config.get("GCP_DISK_GB").map(String::as_str),
                Some("120")
            );
            assert!(ctrl.pending_action.is_none());
            assert!(!state.get_gcp_dirty());
            assert!(ctrl.action_in_flight);
            assert!(state.get_busy());
            assert_eq!(state.get_banner_text().as_str(), "Running Create Box...");
        });
    }

    #[test]
    fn start_action_rejects_launch_while_settings_save_in_flight() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            ctrl.begin_save_settings();
            ctrl.sync_busy_state(&ui);

            ctrl.start_action(&ui, vec!["gcp".into(), "start".into()], "Start Box");
            assert!(
                !ctrl.action_in_flight,
                "start_action must not launch while a save is in flight"
            );
            assert!(ctrl.pending_action.is_none());
        });
    }

    #[test]
    fn start_action_aborts_pending_action_when_save_fails() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            let state = ui.global::<AppState>();

            state.set_windows_dirty(true);
            let (tx, rx) = mpsc::channel();
            ctrl.start_action(&ui, vec!["gcp".into(), "open".into()], "Start & Play");
            ctrl.rx = Some(rx);

            assert!(ctrl.pending_action.is_some());

            tx.send(BackendEvent::SettingsSaved {
                section: "all".into(),
                ok: false,
                message: "permission denied".into(),
                detail: "write failed".into(),
                refresh_cloud: false,
            })
            .unwrap();
            ctrl.poll_events(&ui);

            assert!(ctrl.pending_action.is_none());
            assert!(!ctrl.action_in_flight);
            assert_eq!(ctrl.saving_config_count, 0);
            assert!(!state.get_busy());
            assert!(!state.get_banner_ok());
            assert!(state
                .get_banner_text()
                .as_str()
                .contains("Aborted Start & Play"));
            assert!(state.get_toast_visible());
            assert!(!state.get_toast_ok());
            assert!(
                state.get_windows_dirty(),
                "dirty flag remains true after failed save"
            );
        });
    }

    #[test]
    fn backend_checked_contract_mismatch_sets_backend_ok_false_and_shows_banner() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            let state = ui.global::<AppState>();
            ctrl.backend_ok = true;
            state.set_backend_ok(true);
            ctrl.cloud_syncing = true;
            state.set_cloud_syncing(true);

            let mismatch = "Incompatible cloudrig CLI binary (/usr/local/bin/cloudrig): events_version=99 does not match GUI expected events_version=7. Rebuild or reinstall matching CLI and GUI binaries.";
            ctrl.handle_backend_event(
                &ui,
                BackendEvent::BackendChecked {
                    available: false,
                    bin_path: "/usr/local/bin/cloudrig".into(),
                    source: crate::state::BackendSource::PathLookup,
                    extract_error: None,
                    error: Some(mismatch.into()),
                },
            );

            assert!(!ctrl.backend_ok);
            assert!(!state.get_backend_ok());
            assert!(!ctrl.cloud_syncing);
            assert!(!state.get_cloud_syncing());
            assert!(!state.get_banner_ok());
            assert!(
                state
                    .get_banner_text()
                    .as_str()
                    .contains("events_version=99"),
                "banner should show explicit mismatch error, got: {}",
                state.get_banner_text()
            );
        });
    }

    #[test]
    fn streaming_presets_stage_dirty_without_quick_save_and_save_together() {
        run_on_slint_thread(|ui| {
            let mut initial = new_test_controller();
            initial
                .config
                .insert("TAILSCALE_AUTH_KEY".into(), "tskey-auth-old".into());
            initial.config.insert("GAME_RES".into(), "1920x1080".into());
            initial.config.insert("GAME_FPS".into(), "60".into());
            initial
                .config
                .insert("GAME_BITRATE_KBPS".into(), "20000".into());
            initial.push_config_to_ui(&ui);

            let ctrl_rc = Rc::new(RefCell::new(initial));
            AppController::bind_callbacks(&ui, &ctrl_rc);
            let state = ui.global::<AppState>();
            let logic = ui.global::<AppLogic>();

            // Edit Tailscale Auth Key, then select Resolution, FPS, and Bitrate presets
            state.set_tailscale_auth_key("tskey-auth-new".into());
            state.set_streaming_dirty(true);

            logic.invoke_select_game_res(3); // 2560x1440
            logic.invoke_select_game_fps(4); // 120
            logic.invoke_select_game_bitrate(4); // 30000

            assert!(state.get_streaming_dirty());
            assert!(state.get_has_unsaved_changes());
            assert_eq!(ctrl_rc.borrow().saving_config_count, 0);
            assert!(!state.get_saving_config());
            assert_eq!(state.get_game_res().as_str(), "2560x1440");
            assert_eq!(state.get_game_fps().as_str(), "120");
            assert_eq!(state.get_game_bitrate_kbps().as_str(), "30000");
            assert_eq!(state.get_game_bitrate_mbps_label().as_str(), "30.0 Mbps");
            assert!(state
                .get_spec_stream_text()
                .as_str()
                .contains("2560x1440 @ 120 FPS · 30.0 Mbps"));
            // Persisted self.config must remain unchanged until explicit save
            assert_eq!(
                ctrl_rc.borrow().config.get("GAME_RES").map(String::as_str),
                Some("1920x1080")
            );
            assert_eq!(
                ctrl_rc.borrow().config.get("GAME_FPS").map(String::as_str),
                Some("60")
            );
            assert_eq!(
                ctrl_rc
                    .borrow()
                    .config
                    .get("GAME_BITRATE_KBPS")
                    .map(String::as_str),
                Some("20000")
            );

            // Discard restores all staged controls atomically from self.config
            logic.invoke_discard_unsaved_changes();
            assert!(!state.get_streaming_dirty());
            assert_eq!(state.get_tailscale_auth_key().as_str(), "tskey-auth-old");
            assert_eq!(state.get_game_res().as_str(), "1920x1080");
            assert_eq!(state.get_game_fps().as_str(), "60");
            assert_eq!(state.get_game_bitrate_kbps().as_str(), "20000");

            // Re-stage both Tailscale Auth Key and Resolution preset, then Save Changes
            state.set_tailscale_auth_key("tskey-auth-new".into());
            state.set_streaming_dirty(true);
            logic.invoke_select_game_res(3); // 2560x1440
            assert!(state.get_streaming_dirty());

            let (tx, rx) = mpsc::channel();
            logic.invoke_save_all_settings();
            {
                let mut c = ctrl_rc.borrow_mut();
                c.rx = Some(rx);
                assert_eq!(c.saving_config_count, 1);
                assert_eq!(
                    c.config.get("TAILSCALE_AUTH_KEY").map(String::as_str),
                    Some("tskey-auth-old")
                );
            }

            tx.send(BackendEvent::SettingsSaved {
                section: "all".into(),
                ok: true,
                message: "All settings saved to .env".into(),
                detail: "Saved".into(),
                refresh_cloud: false,
            })
            .unwrap();
            ctrl_rc.borrow_mut().poll_events(&ui);
            assert_eq!(
                ctrl_rc
                    .borrow()
                    .config
                    .get("TAILSCALE_AUTH_KEY")
                    .map(String::as_str),
                Some("tskey-auth-new")
            );
            assert_eq!(
                ctrl_rc.borrow().config.get("GAME_RES").map(String::as_str),
                Some("2560x1440")
            );
            assert!(!state.get_streaming_dirty());
            assert!(!state.get_has_unsaved_changes());
            assert_eq!(
                state.get_saved_tailscale_auth_key().as_str(),
                "tskey-auth-new"
            );
        });
    }

    #[test]
    fn layer1_auto_stop_toggle_stages_safety_dirty_without_quick_save() {
        run_on_slint_thread(|ui| {
            let mut initial = new_test_controller();
            initial
                .config
                .insert("GAME_AUTO_STOP_ON_EXIT".into(), "1".into());
            initial.config.insert("GAME_IDLE_MIN".into(), "15".into());
            initial.push_config_to_ui(&ui);

            let ctrl_rc = Rc::new(RefCell::new(initial));
            AppController::bind_callbacks(&ui, &ctrl_rc);
            let state = ui.global::<AppState>();
            let logic = ui.global::<AppLogic>();

            // Edit Idle Auto-Stop minutes and toggle Layer 1 auto-stop off
            state.set_game_idle_min("25".into());
            state.set_safety_dirty(true);
            logic.invoke_toggle_auto_stop(false);

            assert!(!state.get_auto_stop_on_exit());
            assert!(state.get_safety_dirty());
            assert!(state.get_has_unsaved_changes());
            assert_eq!(ctrl_rc.borrow().saving_config_count, 0);
            assert_eq!(
                ctrl_rc
                    .borrow()
                    .config
                    .get("GAME_AUTO_STOP_ON_EXIT")
                    .map(String::as_str),
                Some("1")
            );

            // Discard restores both fields from self.config
            logic.invoke_discard_unsaved_changes();
            assert!(!state.get_safety_dirty());
            assert!(state.get_auto_stop_on_exit());
            assert_eq!(state.get_game_idle_min().as_str(), "15");

            // Re-edit both and save via Save Safety Settings
            state.set_game_idle_min("30".into());
            logic.invoke_toggle_auto_stop(false);
            assert!(state.get_safety_dirty());

            let (tx, rx) = mpsc::channel();
            logic.invoke_save_safety_settings();
            {
                let mut c = ctrl_rc.borrow_mut();
                c.rx = Some(rx);
                assert_eq!(c.saving_config_count, 1);
                // Deferred commit (#190): self.config stays at baseline until SettingsSaved(ok=true)
                assert_eq!(
                    c.config.get("GAME_IDLE_MIN").map(String::as_str),
                    Some("15")
                );
            }

            tx.send(BackendEvent::SettingsSaved {
                section: "safety".into(),
                ok: true,
                message: "Safety settings saved to .env".into(),
                detail: "Saved".into(),
                refresh_cloud: false,
            })
            .unwrap();
            ctrl_rc.borrow_mut().poll_events(&ui);
            assert!(!state.get_safety_dirty());
            assert!(!state.get_has_unsaved_changes());
        });
    }

    #[test]
    fn failed_safety_validation_clears_pending_nav_and_non_all_save_never_navigates() {
        run_on_slint_thread(|ui| {
            let ctrl_rc = Rc::new(RefCell::new(new_test_controller()));
            AppController::bind_callbacks(&ui, &ctrl_rc);
            let state = ui.global::<AppState>();
            let logic = ui.global::<AppLogic>();

            // Go to SafetyTab (3), enter invalid Idle Auto-Stop, and attempt to switch to Home (0)
            logic.invoke_request_tab_switch(3);
            assert_eq!(state.get_active_tab(), 3);
            state.set_game_idle_min("0".into());
            state.set_safety_dirty(true);
            logic.invoke_validate_safety_fields();
            assert!(state.get_safety_has_errors());

            logic.invoke_request_tab_switch(0);
            assert!(state.get_unsaved_modal_open());
            assert_eq!(ctrl_rc.borrow().pending_nav, Some(PendingNav::Tab(0)));

            // Clicking Save Changes in UnsavedChangesModal fails validation and clears pending_nav
            logic.invoke_unsaved_modal_save();
            assert!(!state.get_unsaved_modal_open());
            assert_eq!(state.get_active_tab(), 3);
            assert!(ctrl_rc.borrow().pending_nav.is_none());
            assert!(!state.get_banner_ok());
            assert!(state
                .get_banner_text()
                .as_str()
                .contains("Fix invalid Safety settings"));

            // Fixing the field and saving later must NOT jump to the abandoned tab
            state.set_game_idle_min("20".into());
            logic.invoke_validate_safety_fields();
            assert!(!state.get_safety_has_errors());

            let (tx, rx) = mpsc::channel();
            logic.invoke_save_all_settings();
            ctrl_rc.borrow_mut().rx = Some(rx);
            tx.send(BackendEvent::SettingsSaved {
                section: "all".into(),
                ok: true,
                message: "All settings saved to .env".into(),
                detail: "Saved".into(),
                refresh_cloud: false,
            })
            .unwrap();
            ctrl_rc.borrow_mut().poll_events(&ui);
            assert_eq!(state.get_active_tab(), 3);

            // Even if pending_nav were set, a non-"all" SettingsSaved event must NOT execute it
            {
                let mut c = ctrl_rc.borrow_mut();
                c.pending_nav = Some(PendingNav::Tab(0));
                c.begin_save_settings();
            }
            let (tx2, rx2) = mpsc::channel();
            ctrl_rc.borrow_mut().rx = Some(rx2);
            tx2.send(BackendEvent::SettingsSaved {
                section: "notifications".into(),
                ok: true,
                message: "Notification timeout saved".into(),
                detail: "UI_TOAST_TIMEOUT_SEC=10".into(),
                refresh_cloud: false,
            })
            .unwrap();
            ctrl_rc.borrow_mut().poll_events(&ui);
            assert_eq!(state.get_active_tab(), 3);
            assert_eq!(ctrl_rc.borrow().pending_nav, Some(PendingNav::Tab(0)));
        });
    }

    #[test]
    fn arm_daily_stop_uses_pending_action_pipeline() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            let state = ui.global::<AppState>();

            // Invalid cron must fail validation without queuing pending_action
            state.set_gcp_daily_stop_cron("bad cron".into());
            ctrl.arm_daily_stop(&ui);
            assert!(ctrl.pending_action.is_none());
            assert!(!state.get_busy());
            assert!(state.get_safety_has_errors());

            // Valid dirty safety settings queue save-then-act via pending_action
            state.set_gcp_daily_stop_cron("30 3 * * *".into());
            state.set_gcp_timezone("Asia/Kuala_Lumpur".into());
            state.set_safety_dirty(true);

            let (tx, rx) = mpsc::channel();
            ctrl.arm_daily_stop(&ui);
            ctrl.rx = Some(rx);

            assert_eq!(ctrl.saving_config_count, 1);
            assert!(ctrl.effective_busy());
            assert!(state.get_saving_config());
            assert!(state.get_busy());
            assert_eq!(
                ctrl.pending_action,
                Some(PendingAction {
                    args: vec![
                        "gcp".into(),
                        "watchdog".into(),
                        "--name".into(),
                        "cloudrig-box".into(),
                    ],
                    label: "Arm GCP Daily Stop (cloudrig-box)".into(),
                })
            );
            assert_ne!(
                ctrl.config.get("GCP_DAILY_STOP_CRON").map(String::as_str),
                Some("30 3 * * *"),
                "self.config must not mutate before SettingsSaved ok=true"
            );

            // SettingsSaved ok=true commits config, clears safety_dirty, and starts Arm GCP Daily Stop
            tx.send(BackendEvent::SettingsSaved {
                section: "all".into(),
                ok: true,
                message: "All settings saved to .env".into(),
                detail: "Saved".into(),
                refresh_cloud: false,
            })
            .unwrap();
            ctrl.poll_events(&ui);

            assert_eq!(
                ctrl.config.get("GCP_DAILY_STOP_CRON").map(String::as_str),
                Some("30 3 * * *")
            );
            assert!(ctrl.pending_action.is_none());
            assert!(!state.get_safety_dirty());
            assert!(ctrl.action_in_flight);
            assert!(state.get_busy());
            assert_eq!(
                state.get_banner_text().as_str(),
                "Running Arm GCP Daily Stop (cloudrig-box)..."
            );
        });
    }

    #[test]
    fn validation_blocks_save_populates_errors_and_clears_on_valid_edit() {
        run_on_slint_thread(|ui| {
            let ctrl_rc = Rc::new(RefCell::new(new_test_controller()));
            AppController::bind_callbacks(&ui, &ctrl_rc);
            let state = ui.global::<AppState>();
            let logic = ui.global::<AppLogic>();

            // Establish a clean baseline across all fields
            state.set_vm_os_mode_index(1); // Windows 11 Pro so win_dd_image_url is active
            state.set_win_dd_image_url("https://example.com/win11.img.gz".into());
            state.set_gcp_disk_gb("100".into());
            state.set_gcp_games_disk_gb("200".into());
            state.set_aws_disk_gb("100".into());
            state.set_aws_games_disk_gb("200".into());
            state.set_own_host("192.168.1.50".into());
            state.set_own_mac("AA:BB:CC:DD:EE:FF".into());
            state.set_tailscale_auth_key("tskey-auth-k123456".into());
            state.set_game_res_index(7); // Custom
            state.set_game_res("1920x1080".into());
            state.set_game_fps_index(6); // Custom
            state.set_game_fps("60".into());
            state.set_game_bitrate_index(9); // Custom
            state.set_game_bitrate_kbps("20000".into());
            state.set_game_idle_min("30".into());
            state.set_game_max_session_hours("4".into());
            state.set_gcp_daily_stop_cron("0 3 * * *".into());
            state.set_gcp_timezone("Asia/Kuala_Lumpur".into());
            logic.invoke_validate_form_fields();
            assert!(
                !state.get_has_form_errors(),
                "clean baseline must have no errors"
            );

            // 1. Machine (GCP): invalid boot disk and games disk block save_all_settings & unsaved modal save
            state.set_gcp_disk_gb("10".into());
            state.set_gcp_games_disk_gb("5".into());
            logic.invoke_validate_form_fields();
            assert!(!state.get_gcp_disk_gb_error().is_empty());
            assert!(!state.get_gcp_games_disk_gb_error().is_empty());
            assert!(state.get_has_form_errors());

            ctrl_rc.borrow_mut().save_all_settings(&ui);
            assert_eq!(ctrl_rc.borrow().saving_config_count, 0);
            logic.invoke_unsaved_modal_save();
            assert_eq!(ctrl_rc.borrow().saving_config_count, 0);

            // Fix GCP disk fields -> errors clear immediately on edit
            state.set_gcp_disk_gb("120".into());
            state.set_gcp_games_disk_gb("0".into());
            logic.invoke_validate_form_fields();
            assert!(state.get_gcp_disk_gb_error().is_empty());
            assert!(state.get_gcp_games_disk_gb_error().is_empty());
            assert!(!state.get_has_form_errors());

            // 2. Machine (Windows): invalid custom image URL blocks save_all_settings
            state.set_win_dd_image_url("ftp://bad-scheme.example/img".into());
            logic.invoke_validate_form_fields();
            assert!(!state.get_win_dd_image_url_error().is_empty());
            assert!(state.get_has_form_errors());
            ctrl_rc.borrow_mut().save_all_settings(&ui);
            assert_eq!(ctrl_rc.borrow().saving_config_count, 0);

            state.set_win_dd_image_url("".into());
            logic.invoke_validate_form_fields();
            assert!(state.get_win_dd_image_url_error().is_empty());
            assert!(!state.get_has_form_errors());

            // 3. Machine (AWS): invalid root/games EBS blocks save_all_settings
            ctrl_rc.borrow_mut().provider = Provider::Aws;
            state.set_aws_disk_gb("99999".into());
            state.set_aws_games_disk_gb("abc".into());
            logic.invoke_validate_form_fields();
            assert!(!state.get_aws_disk_gb_error().is_empty());
            assert!(!state.get_aws_games_disk_gb_error().is_empty());
            assert!(state.get_has_form_errors());
            ctrl_rc.borrow_mut().save_all_settings(&ui);
            assert_eq!(ctrl_rc.borrow().saving_config_count, 0);

            state.set_aws_disk_gb("100".into());
            state.set_aws_games_disk_gb("200".into());
            logic.invoke_validate_form_fields();
            assert!(state.get_aws_disk_gb_error().is_empty());
            assert!(state.get_aws_games_disk_gb_error().is_empty());
            assert!(!state.get_has_form_errors());
            ctrl_rc.borrow_mut().provider = Provider::Gcp;

            // 4. Config (Own PC & Setup Tailscale key): invalid host, MAC, Tailscale key block save
            state.set_own_host("bad host with spaces".into());
            state.set_own_mac("not-a-mac".into());
            state.set_tailscale_auth_key("bad-key-123".into());
            logic.invoke_validate_form_fields();
            assert!(!state.get_own_host_error().is_empty());
            assert!(!state.get_own_mac_error().is_empty());
            assert!(!state.get_tailscale_auth_key_error().is_empty());
            assert!(state.get_has_form_errors());
            ctrl_rc.borrow_mut().save_all_settings(&ui);
            assert_eq!(ctrl_rc.borrow().saving_config_count, 0);

            state.set_own_host("gaming-pc.local".into());
            state.set_own_mac("AA:BB:CC:DD:EE:FF".into());
            state.set_tailscale_auth_key("tskey-auth-valid999".into());
            logic.invoke_validate_form_fields();
            assert!(state.get_own_host_error().is_empty());
            assert!(state.get_own_mac_error().is_empty());
            assert!(state.get_tailscale_auth_key_error().is_empty());
            assert!(!state.get_has_form_errors());

            // 5. Config (Streaming custom fields): invalid res, fps, bitrate block save_all_settings
            state.set_game_res("1920by1080".into());
            state.set_game_fps("5".into());
            state.set_game_bitrate_kbps("100".into());
            logic.invoke_validate_form_fields();
            assert!(!state.get_game_res_error().is_empty());
            assert!(!state.get_game_fps_error().is_empty());
            assert!(!state.get_game_bitrate_kbps_error().is_empty());
            assert!(state.get_has_form_errors());
            ctrl_rc.borrow_mut().save_all_settings(&ui);
            assert_eq!(ctrl_rc.borrow().saving_config_count, 0);

            state.set_game_res("2560x1440".into());
            state.set_game_fps("120".into());
            state.set_game_bitrate_kbps("35000".into());
            logic.invoke_validate_form_fields();
            assert!(state.get_game_res_error().is_empty());
            assert!(state.get_game_fps_error().is_empty());
            assert!(state.get_game_bitrate_kbps_error().is_empty());
            assert!(!state.get_has_form_errors());

            // 6. Safety fields: invalid game_idle_min blocks save_all_settings and sets has_form_errors
            state.set_game_idle_min("-5".into());
            logic.invoke_validate_form_fields();
            assert!(!state.get_safety_idle_error().is_empty());
            assert!(state.get_safety_has_errors());
            assert!(state.get_has_form_errors());
            ctrl_rc.borrow_mut().save_all_settings(&ui);
            assert_eq!(ctrl_rc.borrow().saving_config_count, 0);

            state.set_game_idle_min("30".into());
            logic.invoke_validate_form_fields();
            assert!(state.get_safety_idle_error().is_empty());
            assert!(!state.get_safety_has_errors());
            assert!(!state.get_has_form_errors());
        });
    }

    #[test]
    fn pair_sunshine_validates_four_digit_pin_inline() {
        run_on_slint_thread(|ui| {
            let ctrl_rc = Rc::new(RefCell::new(new_test_controller()));
            AppController::bind_callbacks(&ui, &ctrl_rc);
            let state = ui.global::<AppState>();
            let logic = ui.global::<AppLogic>();

            // Reject non-numeric 4-char PIN "abcd"
            state.set_pair_pin("abcd".into());
            logic.invoke_pair_sunshine("abcd".into());
            assert!(
                !state.get_pair_pin_error().is_empty(),
                "PIN 'abcd' must set inline pair_pin_error"
            );
            assert!(!ctrl_rc.borrow().action_in_flight);

            // Reject too-short numeric PIN "123"
            state.set_pair_pin("123".into());
            logic.invoke_pair_sunshine("123".into());
            assert!(
                !state.get_pair_pin_error().is_empty(),
                "PIN '123' must set inline pair_pin_error"
            );
            assert!(!ctrl_rc.borrow().action_in_flight);

            // Typing a valid 4-digit PIN clears inline error immediately via validate_pair_pin
            state.set_pair_pin("0429".into());
            logic.invoke_validate_pair_pin();
            assert!(
                state.get_pair_pin_error().is_empty(),
                "valid PIN '0429' must clear inline error on edit"
            );

            // Submitting valid PIN "0429" dispatches Pair Moonlight action
            logic.invoke_pair_sunshine("0429".into());
            assert!(state.get_pair_pin_error().is_empty());
            assert!(ctrl_rc.borrow().action_in_flight);
            assert_eq!(
                state.get_banner_text().as_str(),
                "Running Moonlight PIN Pairing (cloudrig-box)..."
            );
        });
    }

    #[test]
    fn confirm_action_modal_gates_all_eight_cloud_actions_and_dispatches_on_confirm() {
        run_on_slint_thread(|ui| {
            let ctrl_rc = Rc::new(RefCell::new(new_test_controller()));
            AppController::bind_callbacks(&ui, &ctrl_rc);
            let state = ui.global::<AppState>();
            let logic = ui.global::<AppLogic>();

            // Populate a clean valid form state and VM identity
            state.set_selected_vm_name("cloudrig-gcp-l4".into());
            state.set_vm_location("asia-southeast1-b".into());
            state.set_gcp_disk_gb("100".into());
            state.set_gcp_games_disk_gb("0".into());
            state.set_game_idle_min("30".into());
            state.set_game_max_session_hours("4".into());
            state.set_gcp_daily_stop_cron("0 3 * * *".into());
            state.set_gcp_timezone("Asia/Kuala_Lumpur".into());
            logic.invoke_validate_form_fields();

            let reset_action = |ctrl_rc: &Rc<RefCell<AppController>>, state: &AppState<'_>| {
                let mut c = ctrl_rc.borrow_mut();
                c.action_in_flight = false;
                c.preflight_in_flight = false;
                c.pending_start_and_play = None;
                c.saving_config_count = 0;
                c.pending_action = None;
                c.pending_confirm_action = None;
                state.set_busy(false);
                state.set_preflight_running(false);
                state.set_saving_config(false);
                state.set_confirm_action_open(false);
            };

            // 1. Start & Play
            logic.invoke_start_and_play();
            assert!(state.get_confirm_action_open());
            assert_eq!(
                state.get_confirm_action_title().as_str(),
                "Confirm Create & Play Cloud VM"
            );
            assert!(!ctrl_rc.borrow().action_in_flight);
            assert!(!ctrl_rc.borrow().preflight_in_flight);
            // Cancel dismisses without dispatching
            logic.invoke_confirm_action_cancel();
            assert!(!state.get_confirm_action_open());
            assert!(!ctrl_rc.borrow().action_in_flight);
            assert!(!ctrl_rc.borrow().preflight_in_flight);
            // Re-open and confirm -> dispatches Start & Play (preflight first)
            logic.invoke_start_and_play();
            assert!(state.get_confirm_action_open());
            logic.invoke_confirm_action_confirm();
            assert!(!state.get_confirm_action_open());
            assert!(ctrl_rc.borrow().preflight_in_flight);
            assert!(ctrl_rc.borrow().pending_start_and_play.is_some());
            assert!(state
                .get_banner_text()
                .as_str()
                .contains("preflight checks"));
            reset_action(&ctrl_rc, &state);

            // 2. Create/Start VM Only
            logic.invoke_create_box();
            assert!(state.get_confirm_action_open());
            assert!(!ctrl_rc.borrow().action_in_flight);
            logic.invoke_confirm_action_confirm();
            assert!(!state.get_confirm_action_open());
            assert!(ctrl_rc.borrow().action_in_flight);
            assert!(state.get_banner_text().as_str().contains("VM"));
            reset_action(&ctrl_rc, &state);

            // 3. Machine Create Cloud VM
            logic.invoke_save_and_create_box();
            assert!(state.get_confirm_action_open());
            assert!(!ctrl_rc.borrow().action_in_flight);
            assert_eq!(ctrl_rc.borrow().saving_config_count, 0);
            logic.invoke_confirm_action_confirm();
            assert!(!state.get_confirm_action_open());
            assert!(ctrl_rc.borrow().action_in_flight || ctrl_rc.borrow().saving_config_count > 0);
            reset_action(&ctrl_rc, &state);

            // 4. Stop VM
            logic.invoke_stop_box();
            assert!(state.get_confirm_action_open());
            assert!(!ctrl_rc.borrow().action_in_flight);
            logic.invoke_confirm_action_confirm();
            assert!(!state.get_confirm_action_open());
            assert!(ctrl_rc.borrow().action_in_flight);
            assert!(state.get_banner_text().as_str().contains("Stop VM"));
            reset_action(&ctrl_rc, &state);

            // 5. Per-VM Stop
            logic.invoke_stop_specific_vm(
                "cloudrig-vm-2".into(),
                "asia-southeast1-b".into(),
                "gcp".into(),
            );
            assert!(state.get_confirm_action_open());
            assert_eq!(
                state.get_confirm_action_target_name().as_str(),
                "cloudrig-vm-2"
            );
            assert!(!ctrl_rc.borrow().action_in_flight);
            logic.invoke_confirm_action_confirm();
            assert!(!state.get_confirm_action_open());
            assert!(ctrl_rc.borrow().action_in_flight);
            assert!(state
                .get_banner_text()
                .as_str()
                .contains("Stop VM cloudrig-vm-2"));
            reset_action(&ctrl_rc, &state);

            // 6. Save Custom Image
            logic.invoke_bake_gcp_image();
            assert!(state.get_confirm_action_open());
            assert!(!ctrl_rc.borrow().action_in_flight);
            logic.invoke_confirm_action_confirm();
            assert!(!state.get_confirm_action_open());
            assert!(ctrl_rc.borrow().action_in_flight);
            assert!(state
                .get_banner_text()
                .as_str()
                .contains("Save Custom GCP Image"));
            reset_action(&ctrl_rc, &state);

            // 7. Delete VM (with resource checkbox)
            logic.invoke_request_destroy_box();
            assert!(state.get_confirm_action_open());
            assert!(state.get_confirm_action_show_checkbox());
            assert!(!state.get_confirm_action_checkbox_checked());
            assert!(!ctrl_rc.borrow().action_in_flight);
            state.set_confirm_action_checkbox_checked(true);
            logic.invoke_confirm_action_confirm();
            assert!(!state.get_confirm_action_open());
            assert!(ctrl_rc.borrow().action_in_flight);
            assert!(state.get_banner_text().as_str().contains("Delete"));
            reset_action(&ctrl_rc, &state);

            // 8. Create Snapshot Now
            logic.invoke_create_gcp_snapshot();
            assert!(state.get_confirm_action_open());
            assert!(!ctrl_rc.borrow().action_in_flight);
            logic.invoke_confirm_action_confirm();
            assert!(!state.get_confirm_action_open());
            assert!(ctrl_rc.borrow().action_in_flight);
            assert!(state
                .get_banner_text()
                .as_str()
                .contains("Create GCP Snapshot"));
            reset_action(&ctrl_rc, &state);
        });
    }

    #[test]
    fn confirm_action_modal_keyboard_focus_trap_and_escape() {
        run_on_slint_thread(|ui| {
            let ctrl_rc = Rc::new(RefCell::new(new_test_controller()));
            AppController::bind_callbacks(&ui, &ctrl_rc);
            let state = ui.global::<AppState>();
            let logic = ui.global::<AppLogic>();
            let window = ui.window();

            // 2-button modal (Start & Play): Escape dismisses without dispatching
            logic.invoke_start_and_play();
            assert!(state.get_confirm_action_open());
            assert!(!state.get_confirm_action_show_checkbox());

            window.dispatch_event(slint::platform::WindowEvent::KeyPressed {
                text: slint::platform::Key::Escape.into(),
            });
            window.dispatch_event(slint::platform::WindowEvent::KeyReleased {
                text: slint::platform::Key::Escape.into(),
            });
            assert!(
                !state.get_confirm_action_open(),
                "Escape must dismiss modal"
            );
            assert!(!ctrl_rc.borrow().action_in_flight);

            // Re-open 2-button modal: Cancel focused -> Tab focuses Confirm -> Space confirms
            logic.invoke_start_and_play();
            assert!(state.get_confirm_action_open());
            // Tab -> Confirm
            window.dispatch_event(slint::platform::WindowEvent::KeyPressed {
                text: slint::platform::Key::Tab.into(),
            });
            window.dispatch_event(slint::platform::WindowEvent::KeyReleased {
                text: slint::platform::Key::Tab.into(),
            });
            // Shift+Tab (Backtab) -> back to Cancel
            window.dispatch_event(slint::platform::WindowEvent::KeyPressed {
                text: slint::platform::Key::Backtab.into(),
            });
            window.dispatch_event(slint::platform::WindowEvent::KeyReleased {
                text: slint::platform::Key::Backtab.into(),
            });
            // Tab -> Confirm again, then Tab wraps back to Cancel, then Tab -> Confirm
            for _ in 0..3 {
                window.dispatch_event(slint::platform::WindowEvent::KeyPressed {
                    text: slint::platform::Key::Tab.into(),
                });
                window.dispatch_event(slint::platform::WindowEvent::KeyReleased {
                    text: slint::platform::Key::Tab.into(),
                });
            }
            // Activate Confirm via Space
            window.dispatch_event(slint::platform::WindowEvent::KeyPressed { text: " ".into() });
            window.dispatch_event(slint::platform::WindowEvent::KeyReleased { text: " ".into() });
            assert!(!state.get_confirm_action_open());
            assert!(
                ctrl_rc.borrow().preflight_in_flight,
                "Tab-wrapped Confirm button must dispatch action on Space"
            );

            // 3-control modal (Delete VM with checkbox): Cancel -> Tab (Confirm) -> Tab (Checkbox) -> Space toggles checkbox
            {
                let mut c = ctrl_rc.borrow_mut();
                c.action_in_flight = false;
                c.preflight_in_flight = false;
                c.pending_start_and_play = None;
            }
            state.set_busy(false);
            state.set_preflight_running(false);
            logic.invoke_request_destroy_box();
            assert!(state.get_confirm_action_open());
            assert!(state.get_confirm_action_show_checkbox());
            assert!(!state.get_confirm_action_checkbox_checked());

            // Backtab from Cancel goes directly to Checkbox
            window.dispatch_event(slint::platform::WindowEvent::KeyPressed {
                text: slint::platform::Key::Backtab.into(),
            });
            window.dispatch_event(slint::platform::WindowEvent::KeyReleased {
                text: slint::platform::Key::Backtab.into(),
            });
            // Escape still closes cleanly without dispatching
            window.dispatch_event(slint::platform::WindowEvent::KeyPressed {
                text: slint::platform::Key::Escape.into(),
            });
            window.dispatch_event(slint::platform::WindowEvent::KeyReleased {
                text: slint::platform::Key::Escape.into(),
            });
            assert!(!state.get_confirm_action_open());
            assert!(!ctrl_rc.borrow().action_in_flight);
        });
    }

    #[test]
    fn secondary_vm_actions_pass_target_flags_and_name_target() {
        run_on_slint_thread(|ui| {
            let ctrl_rc = Rc::new(RefCell::new(new_test_controller()));
            AppController::bind_callbacks(&ui, &ctrl_rc);
            let state = ui.global::<AppState>();
            let logic = ui.global::<AppLogic>();

            {
                let mut c = ctrl_rc.borrow_mut();
                c.provider = Provider::Gcp;
                c.config
                    .insert("GCP_INSTANCE_NAME".into(), "cloudrig-box".into());
                c.config.insert("GCP_ZONE".into(), "us-central1-a".into());
                c.gcp_disc = Some(GcpDiscovery {
                    instances: vec![
                        CloudVmInfo {
                            name: "cloudrig-box".into(),
                            zone: "us-central1-a".into(),
                            status: "TERMINATED".into(),
                            ..Default::default()
                        },
                        CloudVmInfo {
                            name: "cloudrig-l4-asia".into(),
                            zone: "asia-southeast1-b".into(),
                            status: "RUNNING".into(),
                            external_ip: "34.126.10.55".into(),
                            ..Default::default()
                        },
                    ],
                    ..Default::default()
                });
                c.selected_vm_name = Some("cloudrig-l4-asia".into());
            }

            // Pair Moonlight on GCP secondary VM
            state.set_windows_dirty(true);
            logic.invoke_pair_sunshine("1234".into());
            {
                let mut c = ctrl_rc.borrow_mut();
                assert_eq!(
                    c.pending_action,
                    Some(PendingAction {
                        args: vec![
                            "pair".into(),
                            "1234".into(),
                            "--provider".into(),
                            "gcp".into(),
                            "--name".into(),
                            "cloudrig-l4-asia".into(),
                            "--zone".into(),
                            "asia-southeast1-b".into(),
                        ],
                        label: "Moonlight PIN Pairing (cloudrig-l4-asia)".into(),
                    })
                );
                c.pending_action = None;
                c.saving_config_count = 0;
                c.sync_busy_state(&ui);
            }

            // Create GCP Snapshot on secondary VM
            state.set_windows_dirty(true);
            logic.invoke_create_gcp_snapshot();
            assert!(state.get_confirm_action_open());
            logic.invoke_confirm_action_confirm();
            {
                let mut c = ctrl_rc.borrow_mut();
                assert_eq!(
                    c.pending_action,
                    Some(PendingAction {
                        args: vec![
                            "gcp".into(),
                            "snapshot".into(),
                            "create".into(),
                            "--name".into(),
                            "cloudrig-l4-asia".into(),
                            "--zone".into(),
                            "asia-southeast1-b".into(),
                        ],
                        label: "Create GCP Snapshot (cloudrig-l4-asia)".into(),
                    })
                );
                c.pending_action = None;
                c.saving_config_count = 0;
                c.sync_busy_state(&ui);
            }

            // Arm GCP Daily Stop on secondary VM
            state.set_gcp_daily_stop_cron("0 4 * * *".into());
            state.set_gcp_timezone("Asia/Kuala_Lumpur".into());
            state.set_safety_dirty(true);
            logic.invoke_arm_daily_stop();
            {
                let mut c = ctrl_rc.borrow_mut();
                assert_eq!(
                    c.pending_action,
                    Some(PendingAction {
                        args: vec![
                            "gcp".into(),
                            "watchdog".into(),
                            "--name".into(),
                            "cloudrig-l4-asia".into(),
                            "--zone".into(),
                            "asia-southeast1-b".into(),
                        ],
                        label: "Arm GCP Daily Stop (cloudrig-l4-asia)".into(),
                    })
                );
                c.pending_action = None;
                c.saving_config_count = 0;
                c.sync_busy_state(&ui);
            }

            // Switch to AWS secondary VM
            {
                let mut c = ctrl_rc.borrow_mut();
                c.provider = Provider::Aws;
                c.config
                    .insert("AWS_INSTANCE_NAME".into(), "cloudrig-box".into());
                c.config
                    .insert("AWS_REGION".into(), "ap-southeast-1".into());
                c.aws_disc = Some(AwsDiscovery {
                    instances: vec![
                        CloudVmInfo {
                            name: "cloudrig-box".into(),
                            instance_id: "i-default111".into(),
                            status: "STOPPED".into(),
                            ..Default::default()
                        },
                        CloudVmInfo {
                            name: "cloudrig-aws-b".into(),
                            instance_id: "i-secondary222".into(),
                            status: "RUNNING".into(),
                            external_ip: "18.141.5.22".into(),
                            ..Default::default()
                        },
                    ],
                    ..Default::default()
                });
                c.selected_vm_name = Some("cloudrig-aws-b".into());
            }

            // Pair Moonlight on AWS secondary VM
            state.set_windows_dirty(true);
            logic.invoke_pair_sunshine("5678".into());
            {
                let mut c = ctrl_rc.borrow_mut();
                assert_eq!(
                    c.pending_action,
                    Some(PendingAction {
                        args: vec![
                            "pair".into(),
                            "5678".into(),
                            "--provider".into(),
                            "aws".into(),
                            "--instance-id".into(),
                            "i-secondary222".into(),
                        ],
                        label: "Moonlight PIN Pairing (cloudrig-aws-b)".into(),
                    })
                );
                c.pending_action = None;
                c.saving_config_count = 0;
                c.sync_busy_state(&ui);
            }

            // Arm AWS Daily Stop on secondary VM
            state.set_aws_daily_stop_cron("0 4 * * *".into());
            state.set_aws_timezone("Asia/Kuala_Lumpur".into());
            state.set_safety_dirty(true);
            logic.invoke_arm_daily_stop();
            {
                let c = ctrl_rc.borrow();
                assert_eq!(
                    c.pending_action,
                    Some(PendingAction {
                        args: vec![
                            "aws".into(),
                            "watchdog".into(),
                            "--instance-id".into(),
                            "i-secondary222".into(),
                        ],
                        label: "Arm AWS Daily Stop (cloudrig-aws-b)".into(),
                    })
                );
            }
        });
    }

    #[test]
    fn copy_log_line_is_non_blocking_and_emits_single_line_events() {
        run_on_slint_thread(|_ui| {
            let mut ctrl = new_test_controller();
            let (tx, rx) = mpsc::channel();
            ctrl.tx = tx;
            ctrl.rx = None;

            // Empty line is a no-op and emits no event.
            ctrl.copy_log_line("");
            assert!(rx.try_recv().is_err());

            // Rapid repeated calls return immediately on the UI thread and each emits a SingleLine event.
            let start = Instant::now();
            ctrl.copy_log_line("first log entry");
            ctrl.copy_log_line("second log entry");
            let elapsed = start.elapsed();
            assert!(
                elapsed < Duration::from_millis(100),
                "copy_log_line blocked caller for {:?}",
                elapsed
            );

            for _ in 0..2 {
                let ev = rx
                    .recv_timeout(Duration::from_secs(5))
                    .expect("expected ClipboardCopied event from copy_log_line");
                match ev {
                    BackendEvent::ClipboardCopied {
                        kind,
                        line_count,
                        ok,
                        error,
                    } => {
                        assert_eq!(kind, ClipboardCopyKind::SingleLine);
                        assert_eq!(line_count, 1);
                        if ok {
                            assert!(error.is_none());
                        } else {
                            assert!(error.is_some());
                        }
                    }
                    other => panic!("expected ClipboardCopied, got {:?}", other),
                }
            }
        });
    }

    #[test]
    fn selecting_secondary_vm_resets_sunshine_and_drops_stale_status_events() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            let state = ui.global::<AppState>();
            ctrl.provider = Provider::Gcp;
            ctrl.backend_ok = false; // prevent real subprocess spawning
            ctrl.cloud_synced = true;
            ctrl.cloud_syncing = false;
            ctrl.discovery_synced = true;
            ctrl.config
                .insert("GCP_INSTANCE_NAME".into(), "cloudrig-box".into());
            ctrl.config
                .insert("GCP_ZONE".into(), "us-central1-a".into());
            ctrl.gcp_disc = Some(GcpDiscovery {
                instances: vec![
                    CloudVmInfo {
                        name: "cloudrig-box".into(),
                        zone: "us-central1-a".into(),
                        status: "RUNNING".into(),
                        external_ip: "34.1.1.1".into(),
                        ..Default::default()
                    },
                    CloudVmInfo {
                        name: "cloudrig-l4-asia".into(),
                        zone: "asia-southeast1-b".into(),
                        status: "RUNNING".into(),
                        external_ip: "34.126.10.55".into(),
                        ..Default::default()
                    },
                    CloudVmInfo {
                        name: "cloudrig-t4-eu".into(),
                        zone: "europe-west4-a".into(),
                        status: "RUNNING".into(),
                        external_ip: "35.204.22.11".into(),
                        ..Default::default()
                    },
                ],
                ..Default::default()
            });

            let (tx, rx) = mpsc::channel();
            ctrl.rx = Some(rx);
            let prov_gen = ctrl.provider_generation;
            let gen_a = ctrl.target_generation;

            // Default VM status arrives with Sunshine ready + Tailscale IP
            tx.send(BackendEvent::StatusLoaded {
                provider: Provider::Gcp,
                generation: prov_gen,
                target_generation: gen_a,
                status: BoxStatus {
                    exists: true,
                    state: "RUNNING".into(),
                    external_ip: "34.1.1.1".into(),
                    tailscale_ip: "100.64.0.1".into(),
                    sunshine_ready: true,
                    ..Default::default()
                },
            })
            .unwrap();
            ctrl.poll_events(&ui);
            assert!(state.get_sunshine_ready());
            assert_eq!(state.get_vm_tailscale_ip().as_str(), "100.64.0.1");

            // Switch to secondary VM B: sunshine_ready must clear immediately while poll is pending
            ctrl.select_active_vm(&ui, Some("cloudrig-l4-asia".into()));
            let gen_b = ctrl.target_generation;
            assert!(gen_b > gen_a);
            assert!(
                !state.get_sunshine_ready(),
                "sunshine_ready must clear immediately on target change"
            );
            assert_eq!(state.get_active_target_name().as_str(), "cloudrig-l4-asia");

            // Stale StatusLoaded from gen_a must be discarded
            tx.send(BackendEvent::StatusLoaded {
                provider: Provider::Gcp,
                generation: prov_gen,
                target_generation: gen_a,
                status: BoxStatus {
                    exists: true,
                    state: "RUNNING".into(),
                    external_ip: "34.1.1.1".into(),
                    tailscale_ip: "100.64.0.1".into(),
                    sunshine_ready: true,
                    ..Default::default()
                },
            })
            .unwrap();
            ctrl.poll_events(&ui);
            assert!(
                !state.get_sunshine_ready(),
                "stale gen_a StatusLoaded must not update sunshine_ready"
            );

            // Rapidly switch to VM C before VM B response arrives
            ctrl.select_active_vm(&ui, Some("cloudrig-t4-eu".into()));
            let gen_c = ctrl.target_generation;
            assert!(gen_c > gen_b);

            // Out-of-order StatusLoaded from gen_b must be discarded
            tx.send(BackendEvent::StatusLoaded {
                provider: Provider::Gcp,
                generation: prov_gen,
                target_generation: gen_b,
                status: BoxStatus {
                    exists: true,
                    state: "RUNNING".into(),
                    external_ip: "34.126.10.55".into(),
                    sunshine_ready: true,
                    ..Default::default()
                },
            })
            .unwrap();
            ctrl.poll_events(&ui);
            assert!(
                !state.get_sunshine_ready(),
                "out-of-order gen_b StatusLoaded must be dropped"
            );

            // Matching StatusLoaded for gen_c updates sunshine_ready and clears stale Tailscale IP
            tx.send(BackendEvent::StatusLoaded {
                provider: Provider::Gcp,
                generation: prov_gen,
                target_generation: gen_c,
                status: BoxStatus {
                    exists: true,
                    state: "RUNNING".into(),
                    external_ip: "35.204.22.11".into(),
                    tailscale_ip: String::new(),
                    sunshine_ready: true,
                    ..Default::default()
                },
            })
            .unwrap();
            ctrl.poll_events(&ui);
            assert!(state.get_sunshine_ready());
            assert_eq!(state.get_vm_tailscale_ip().as_str(), "");
            assert_eq!(state.get_vm_public_ip().as_str(), "35.204.22.11");
        });
    }

    #[test]
    fn gcp_cloud_auth_supports_json_env_discovery_status_and_gcloud_fallback() {
        let empty = BTreeMap::new();
        assert_eq!(
            resolve_gcp_cloud_auth(&empty, Some("/tmp/adc.json"), true, None, &[], true),
            (false, ""),
            "GCP_PROJECT is required even when credentials exist"
        );

        let mut cfg = BTreeMap::new();
        cfg.insert("GCP_PROJECT".into(), "my-gaming-rig".into());

        // Without any auth signal -> not ready
        assert_eq!(
            resolve_gcp_cloud_auth(&cfg, None, false, None, &[], false),
            (false, "")
        );

        // GOOGLE_APPLICATION_CREDENTIALS fallback
        assert_eq!(
            resolve_gcp_cloud_auth(&cfg, Some("/tmp/adc.json"), false, None, &[], false),
            (true, "Env Credentials")
        );

        // Active VM status fallback
        assert_eq!(
            resolve_gcp_cloud_auth(&cfg, None, true, None, &[], false),
            (true, "gcloud CLI")
        );

        // Clean GCP discovery fallback
        let clean_disc = GcpDiscovery {
            zones: vec!["asia-southeast1-b".into()],
            ..Default::default()
        };
        assert_eq!(
            resolve_gcp_cloud_auth(&cfg, None, false, Some(&clean_disc), &[], false),
            (true, "gcloud CLI")
        );

        // Discovery with auth warning suppresses installed gcloud fallback
        let auth_err_disc = GcpDiscovery {
            warnings: vec!["gcp auth failed: run gcloud auth login".into()],
            ..Default::default()
        };
        assert_eq!(
            resolve_gcp_cloud_auth(&cfg, None, false, Some(&auth_err_disc), &[], true),
            (false, "")
        );

        // Installed gcloud in deps fallback
        let gcloud_installed = vec![DepStatus {
            name: "gcloud".into(),
            installed: true,
            broken: false,
            ..Default::default()
        }];
        assert_eq!(
            resolve_gcp_cloud_auth(&cfg, None, false, None, &gcloud_installed, false),
            (true, "gcloud CLI")
        );

        // Broken gcloud in deps does not fall back to PATH
        let gcloud_broken = vec![DepStatus {
            name: "gcloud".into(),
            installed: true,
            broken: true,
            ..Default::default()
        }];
        assert_eq!(
            resolve_gcp_cloud_auth(&cfg, None, false, None, &gcloud_broken, true),
            (false, "")
        );

        // PATH fallback when deps have not reported gcloud yet
        assert_eq!(
            resolve_gcp_cloud_auth(&cfg, None, false, None, &[], true),
            (true, "gcloud CLI")
        );

        // Explicit GCP_CREDENTIALS_FILE takes priority
        cfg.insert("GCP_CREDENTIALS_FILE".into(), "/tmp/sa.json".into());
        assert_eq!(
            resolve_gcp_cloud_auth(
                &cfg,
                Some("/tmp/adc.json"),
                true,
                Some(&clean_disc),
                &[],
                true
            ),
            (true, "Service Account JSON")
        );
    }

    #[test]
    fn setup_readiness_tracks_missing_tools_tailscale_key_and_full_readiness() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            ctrl.provider = Provider::Gcp;
            ctrl.cloud_synced = true;
            ctrl.cloud_syncing = false;
            ctrl.status_synced = true;
            ctrl.config
                .insert("GCP_PROJECT".into(), "my-gaming-rig".into());
            ctrl.config
                .insert("GCP_CREDENTIALS_FILE".into(), "/tmp/sa.json".into());

            // Step 2 ready, Steps 1 & 3 missing
            ctrl.deps = vec![
                DepStatus {
                    name: "Moonlight".into(),
                    installed: false,
                    broken: false,
                    ..Default::default()
                },
                DepStatus {
                    name: "Tailscale".into(),
                    installed: true,
                    broken: false,
                    ..Default::default()
                },
            ];
            ctrl.sync_deps_model(&ui);
            ctrl.sync_hero_metrics(&ui);

            let state = ui.global::<AppState>();
            assert!(!state.get_deps_all_ready());
            assert!(state.get_cloud_auth_ready());
            assert_eq!(
                state.get_cloud_auth_source().as_str(),
                "Service Account JSON"
            );
            assert!(!state.get_tailscale_key_ready());
            assert!(state.get_setup_incomplete());
            assert_eq!(state.get_setup_remaining_count(), 2);
            let summary = state.get_setup_missing_summary().to_string();
            assert!(summary.contains("local tools"), "summary was: {summary}");
            assert!(
                summary.contains("Tailscale Auth Key"),
                "summary was: {summary}"
            );
            assert!(
                !summary.contains("cloud credentials"),
                "summary was: {summary}"
            );
            // vm-state must remain NOT CREATED (tied to cloud-auth-ready, not setup-incomplete)
            assert_eq!(state.get_vm_state().as_str(), "NOT CREATED");

            // Install Moonlight -> Step 1 ready, only Tailscale Auth Key missing
            ctrl.deps[0].installed = true;
            ctrl.sync_deps_model(&ui);
            assert!(state.get_deps_all_ready());
            assert!(state.get_cloud_auth_ready());
            assert!(!state.get_tailscale_key_ready());
            assert!(state.get_setup_incomplete());
            assert_eq!(state.get_setup_remaining_count(), 1);
            let summary = state.get_setup_missing_summary().to_string();
            assert!(
                summary.contains("Tailscale Auth Key"),
                "summary was: {summary}"
            );
            assert!(!summary.contains("local tools"), "summary was: {summary}");

            // Add Tailscale Auth Key -> all 3 steps ready
            ctrl.config
                .insert("TAILSCALE_AUTH_KEY".into(), "tskey-auth-test123".into());
            ctrl.update_setup_incomplete(&ui);
            assert!(state.get_deps_all_ready());
            assert!(state.get_cloud_auth_ready());
            assert!(state.get_tailscale_key_ready());
            assert!(!state.get_setup_incomplete());
            assert_eq!(state.get_setup_remaining_count(), 0);
            assert_eq!(state.get_setup_missing_summary().as_str(), "");
        });
    }

    #[test]
    fn selecting_secondary_vm_polls_status_with_target_flags() {
        run_on_slint_thread(|ui| {
            let fake = FakeBackend::new();

            let mut ctrl = new_test_controller();
            ctrl.provider = Provider::Gcp;
            ctrl.config
                .insert("GCP_INSTANCE_NAME".into(), "cloudrig-box".into());
            ctrl.config
                .insert("GCP_ZONE".into(), "us-central1-a".into());
            ctrl.gcp_disc = Some(GcpDiscovery {
                instances: vec![
                    CloudVmInfo {
                        name: "cloudrig-box".into(),
                        zone: "us-central1-a".into(),
                        status: "TERMINATED".into(),
                        ..Default::default()
                    },
                    CloudVmInfo {
                        name: "cloudrig-l4-asia".into(),
                        zone: "asia-southeast1-b".into(),
                        status: "RUNNING".into(),
                        external_ip: "34.126.10.55".into(),
                        ..Default::default()
                    },
                ],
                ..Default::default()
            });
            fake.clear_log();

            ctrl.select_active_vm(&ui, Some("cloudrig-l4-asia".into()));

            let cmds = fake.wait_for_invocations(1, Duration::from_secs(10));
            ctrl.poll_events(&ui);

            assert!(
                cmds.iter()
                    .any(|c| c
                        == "gcp status --json --name cloudrig-l4-asia --zone asia-southeast1-b"),
                "expected status poll with secondary VM flags, got: {cmds:?}"
            );
        });
    }

    #[test]
    fn scoped_busy_lanes_isolate_dep_save_sync_and_vm_actions() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            let state = ui.global::<AppState>();

            // Baseline: all scoped lanes are idle
            ctrl.cloud_syncing = false;
            ctrl.sync_busy_state(&ui);
            assert!(!state.get_vm_action_busy());
            assert!(!state.get_cloud_sync_busy());
            assert!(!state.get_saving_config());
            assert!(!state.get_dep_installing());
            assert_eq!(state.get_active_action_kind().as_str(), "");

            // 1. Dependency install sets only dep-installing (not vm-action-busy, cloud-sync-busy, or saving-config)
            ctrl.dep_installing = true;
            ctrl.sync_busy_state(&ui);
            assert!(state.get_dep_installing());
            assert!(!state.get_vm_action_busy());
            assert!(!state.get_cloud_sync_busy());
            assert!(!state.get_saving_config());
            ctrl.dep_installing = false;

            // 2. Config save sets only saving-config
            ctrl.begin_save_settings();
            ctrl.sync_busy_state(&ui);
            assert!(state.get_saving_config());
            assert!(!state.get_vm_action_busy());
            assert!(!state.get_cloud_sync_busy());
            assert!(!state.get_dep_installing());
            ctrl.finish_save_settings();

            // 3. Cloud sync sets only cloud-sync-busy
            ctrl.cloud_syncing = true;
            ctrl.sync_busy_state(&ui);
            assert!(state.get_cloud_sync_busy());
            assert!(!state.get_vm_action_busy());
            assert!(!state.get_saving_config());
            assert!(!state.get_dep_installing());
            ctrl.cloud_syncing = false;

            // 4. VM lifecycle action sets vm-action-busy and matching active-action-kind
            let (_tx, rx) = mpsc::channel();
            ctrl.rx = Some(rx);
            ctrl.start_action(&ui, vec!["gcp".into(), "stop".into()], "Stop VM");
            assert!(state.get_vm_action_busy());
            assert_eq!(state.get_active_action_kind().as_str(), "stop-vm");
            assert!(!state.get_cloud_sync_busy());
            assert!(!state.get_saving_config());
            assert!(!state.get_dep_installing());

            // Snapshot action kind mapping
            ctrl.finish_action();
            ctrl.sync_busy_state(&ui);
            assert!(!state.get_vm_action_busy());
            assert_eq!(state.get_active_action_kind().as_str(), "");
            assert_eq!(
                AppController::action_kind_for_args(&[
                    "gcp".into(),
                    "snapshot".into(),
                    "create".into()
                ]),
                "create-snapshot"
            );
            assert_eq!(
                AppController::action_kind_for_args(&["gcp".into(), "open".into()]),
                "start-play"
            );
            assert_eq!(
                AppController::action_kind_for_args(&["aws".into(), "create".into()]),
                "create-vm"
            );
        });
    }

    #[test]
    fn bootstrap_polling_starts_after_create_box_without_setting_busy() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            let state = ui.global::<AppState>();

            // Create GCP Snapshot must NOT start bootstrap polling.
            let snap_id = ctrl.begin_action();
            ctrl.handle_backend_event(
                &ui,
                BackendEvent::ActionFinished {
                    action_id: snap_id,
                    ok: true,
                    cancelled: false,
                    message: "Create GCP Snapshot completed.".into(),
                    error: None,
                },
            );
            assert!(!ctrl.bootstrap_polling);
            assert!(!state.get_bootstrap_polling());

            // Successful Create Box starts bounded bootstrap polling without setting global busy.
            let create_id = ctrl.begin_action();
            ctrl.handle_backend_event(
                &ui,
                BackendEvent::ActionFinished {
                    action_id: create_id,
                    ok: true,
                    cancelled: false,
                    message: "Create Box completed.".into(),
                    error: None,
                },
            );
            assert!(ctrl.bootstrap_polling);
            assert!(state.get_bootstrap_polling());
            assert!(state.get_checking_bootstrap());
            assert!(!state.get_busy());
            assert!(!state.get_bootstrap_failed());
            assert!(!state.get_bootstrap_ready());
        });
    }

    #[test]
    fn bootstrap_polling_starts_after_start_and_play_readiness_timeout() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            let state = ui.global::<AppState>();

            ctrl.reset_boot_stepper(&ui, true);
            let action_id = ctrl.begin_action();
            ctrl.handle_backend_event(
                &ui,
                BackendEvent::ActionFinished {
                    action_id,
                    ok: false,
                    cancelled: false,
                    message: "Start & Play (cloudrig-box) failed: Timed out after 180s: Tailscale peer \"cloudrig-box\" is not online yet (last completed stage: VM Started).".into(),
                    error: Some(StructuredError {

                        message: String::new(),

                        code: None,

                        category: None,

                        hint: Some("First-boot VM setup takes ~4-6 min.".into()),

                        recovery: None,

                    }),
                },
            );

            assert!(ctrl.bootstrap_polling);
            assert!(state.get_bootstrap_polling());
            assert!(state.get_checking_bootstrap());
            assert!(!state.get_busy());
        });
    }

    #[test]
    fn bootstrap_polling_skips_overlapping_ticks_handles_transient_errors_and_enforces_ceiling() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            let state = ui.global::<AppState>();

            ctrl.start_bootstrap_polling(&ui);
            let started_at = ctrl
                .bootstrap_poll_started_at
                .expect("start_bootstrap_polling should record start time");
            assert!(ctrl.bootstrap_polling);
            assert!(state.get_checking_bootstrap());

            // Overlapping tick while checking-bootstrap is true must be skipped.
            assert!(
                !ctrl.poll_bootstrap_tick(&ui, started_at + BOOTSTRAP_POLL_INTERVAL),
                "tick should be skipped while a bootstrap check is in flight"
            );

            // In-progress BootstrapLoaded clears checking-bootstrap and keeps polling active.
            ctrl.handle_backend_event(
                &ui,
                BackendEvent::BootstrapLoaded(BootstrapStatus {
                    ready: false,
                    failed: false,
                    last_lines: vec!["Installing NVIDIA driver...".into()],
                    ..BootstrapStatus::default()
                }),
            );
            assert!(!state.get_checking_bootstrap());
            assert!(ctrl.bootstrap_polling);
            assert!(state.get_bootstrap_polling());
            assert!(!state.get_bootstrap_failed());
            assert!(!state.get_bootstrap_ready());
            assert!(state.get_banner_ok());

            // Next tick dispatches a fresh bootstrap check.
            assert!(
                ctrl.poll_bootstrap_tick(&ui, started_at + BOOTSTRAP_POLL_INTERVAL * 2),
                "tick should dispatch when no check is in flight"
            );
            assert!(state.get_checking_bootstrap());

            // Transient SSH/serial error during polling must NOT mark Bootstrap Failed or stop polling.
            ctrl.handle_backend_event(
                &ui,
                BackendEvent::BootstrapError("ssh connection refused".into()),
            );
            assert!(!state.get_checking_bootstrap());
            assert!(ctrl.bootstrap_polling);
            assert!(state.get_bootstrap_polling());
            assert!(!state.get_bootstrap_failed());

            // Reaching the 10-minute ceiling stops polling cleanly.
            assert!(
                !ctrl.poll_bootstrap_tick(&ui, started_at + BOOTSTRAP_POLL_MAX_DURATION),
                "tick at 10-minute ceiling should stop polling"
            );
            assert!(!ctrl.bootstrap_polling);
            assert!(!state.get_bootstrap_polling());
        });
    }

    #[test]
    fn bootstrap_loaded_failed_surfaces_error_and_stops_polling() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            let state = ui.global::<AppState>();

            ctrl.start_bootstrap_polling(&ui);
            assert!(ctrl.bootstrap_polling);

            ctrl.handle_backend_event(
                &ui,
                BackendEvent::BootstrapLoaded(BootstrapStatus {
                    ready: false,
                    failed: true,
                    last_lines: vec![
                        "Installing Tailscale...".into(),
                        "ERROR: Tailscale auth key rejected".into(),
                    ],
                    ..BootstrapStatus::default()
                }),
            );
            ctrl.sync_log_models(&ui);

            assert!(!ctrl.bootstrap_polling);
            assert!(!state.get_bootstrap_polling());
            assert!(!state.get_checking_bootstrap());
            assert!(state.get_bootstrap_failed());
            assert!(!state.get_bootstrap_ready());
            assert!(!state.get_banner_ok());
            assert!(state
                .get_banner_text()
                .as_str()
                .contains("VM bootstrap failed"));

            let latest_log = ctrl
                .logs
                .entries
                .back()
                .expect("failure should append an error log entry");
            assert_eq!(latest_log.level.as_str(), "error");
            assert!(latest_log.text.as_str().contains("VM bootstrap failed"));
        });
    }

    #[test]
    fn bootstrap_polling_stops_on_ready_and_vm_stop() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            let state = ui.global::<AppState>();

            // Stops on ready=true.
            ctrl.start_bootstrap_polling(&ui);
            assert!(ctrl.bootstrap_polling);
            ctrl.handle_backend_event(
                &ui,
                BackendEvent::BootstrapLoaded(BootstrapStatus {
                    ready: true,
                    failed: false,
                    last_lines: vec!["__READY__".into()],
                    ..BootstrapStatus::default()
                }),
            );
            assert!(!ctrl.bootstrap_polling);
            assert!(!state.get_bootstrap_polling());
            assert!(state.get_bootstrap_ready());
            assert!(!state.get_bootstrap_failed());
            assert!(state.get_banner_ok());

            // Stops when StatusLoaded reports VM is STOPPED.
            ctrl.start_bootstrap_polling(&ui);
            assert!(ctrl.bootstrap_polling);
            let gen = ctrl.provider_generation;
            ctrl.handle_backend_event(
                &ui,
                BackendEvent::StatusLoaded {
                    provider: Provider::Gcp,
                    generation: gen,
                    target_generation: ctrl.target_generation,
                    status: BoxStatus {
                        exists: true,
                        name: "cloudrig-box".into(),
                        state: "STOPPED".into(),
                        ..BoxStatus::default()
                    },
                },
            );
            assert!(!ctrl.bootstrap_polling);
            assert!(!state.get_bootstrap_polling());

            // Stops when Stop VM action finishes and clears bootstrap_failed.
            ctrl.start_bootstrap_polling(&ui);
            state.set_bootstrap_failed(true);
            let stop_id = ctrl.begin_action();
            ctrl.handle_backend_event(
                &ui,
                BackendEvent::ActionFinished {
                    action_id: stop_id,
                    ok: true,
                    cancelled: false,
                    message: "Stop VM (cloudrig-box) completed.".into(),
                    error: None,
                },
            );
            assert!(!ctrl.bootstrap_polling);
            assert!(!state.get_bootstrap_polling());
            assert!(!state.get_bootstrap_failed());
        });
    }

    #[test]
    fn clipboard_copied_single_line_preserves_copying_logs_and_ui_feedback() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            let (tx, rx) = mpsc::channel();
            ctrl.rx = Some(rx);
            ctrl.copying_logs = true;
            let initial_logs = ctrl.logs.len();

            tx.send(BackendEvent::ClipboardCopied {
                kind: ClipboardCopyKind::SingleLine,
                ok: true,
                line_count: 1,
                error: None,
            })
            .unwrap();
            ctrl.poll_events(&ui);

            let state = ui.global::<AppState>();
            assert!(
                ctrl.copying_logs,
                "single-line copy must not clear copying_logs while full-log copy is active"
            );
            assert!(state.get_banner_ok());
            assert_eq!(
                state.get_banner_text().as_str(),
                "Copied log entry to clipboard."
            );
            assert!(state.get_toast_visible());
            assert!(state.get_toast_ok());
            assert_eq!(
                state.get_toast_text().as_str(),
                "Copied log entry to clipboard."
            );
            assert_eq!(
                ctrl.logs.len(),
                initial_logs,
                "single-line copy must not append to UI logs"
            );

            tx.send(BackendEvent::ClipboardCopied {
                kind: ClipboardCopyKind::SingleLine,
                ok: false,
                line_count: 1,
                error: Some("clip failed".into()),
            })
            .unwrap();
            ctrl.poll_events(&ui);

            assert!(ctrl.copying_logs);
            assert!(!state.get_banner_ok());
            assert_eq!(
                state.get_banner_text().as_str(),
                "Failed to copy log entry: clip failed"
            );
            assert!(state.get_toast_visible());
            assert!(!state.get_toast_ok());
            assert_eq!(
                state.get_toast_text().as_str(),
                "Clipboard copy failed: clip failed"
            );
            assert_eq!(ctrl.logs.len(), initial_logs);

            // Full-log completion clears copying_logs and appends a UI log entry.
            tx.send(BackendEvent::ClipboardCopied {
                kind: ClipboardCopyKind::FullLogs,
                ok: true,
                line_count: 12,
                error: None,
            })
            .unwrap();
            ctrl.poll_events(&ui);

            assert!(!ctrl.copying_logs);
            assert!(state.get_banner_ok());
            assert_eq!(
                state.get_banner_text().as_str(),
                "Copied system & backend logs to clipboard."
            );
            assert_eq!(ctrl.logs.len(), initial_logs + 1);
        });
    }

    #[test]
    fn hoisted_error_hint_banner_renders_on_non_home_tabs() {
        use slint::PhysicalSize;

        run_on_slint_thread(|ui| {
            ui.window().set_size(PhysicalSize::new(1140, 760));
            let mut ctrl = new_test_controller();
            let state = ui.global::<AppState>();

            // Switch to SafetyTab (3) and trigger a QuotaError with an actionable hint
            state.set_active_tab(3);
            state.set_vm_running(true);
            let gen = ctrl.provider_generation;
            ctrl.tx
                .send(BackendEvent::QuotaError {
                    provider: Provider::Gcp,
                    generation: gen,
                    error: "quota exceeded in asia-southeast1".into(),
                })
                .unwrap();
            ctrl.poll_events(&ui);

            assert_eq!(
                state.get_active_tab(),
                3,
                "Quota failure must not force a tab switch to Home"
            );
            assert!(
                !state.get_error_hint().is_empty(),
                "QuotaError should populate AppState.error-hint"
            );

            // Render SafetyTab and MachineTab with the hoisted banner visible and verify non-empty frame
            let snapshot_safety = ui.window().take_snapshot().unwrap();
            assert!(snapshot_safety.width() > 0 && snapshot_safety.height() > 0);

            state.set_active_tab(2);
            let snapshot_machine = ui.window().take_snapshot().unwrap();
            assert!(snapshot_machine.width() > 0 && snapshot_machine.height() > 0);

            // Dismiss clears error-hint without changing active tab
            ctrl.clear_error_hint(&ui);
            assert!(state.get_error_hint().is_empty());
            assert_eq!(state.get_active_tab(), 2);
        });
    }

    #[test]
    fn busy_or_saving_derived_flag_tracks_busy_and_saving_config_independently() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            let state = ui.global::<AppState>();

            ctrl.sync_busy_state(&ui);
            assert!(!state.get_busy());
            assert!(!state.get_saving_config());
            assert!(!state.get_busy_or_saving());

            // Active config save sets saving-config and busy-or-saving while keeping busy false
            ctrl.begin_save_settings();
            ctrl.sync_busy_state(&ui);
            assert!(!state.get_busy());
            assert!(state.get_saving_config());
            assert!(state.get_busy_or_saving());

            // Active action sets busy and busy-or-saving even after save completes
            ctrl.action_in_flight = true;
            ctrl.finish_save_settings();
            ctrl.sync_busy_state(&ui);
            assert!(state.get_busy());
            assert!(!state.get_saving_config());
            assert!(state.get_busy_or_saving());

            // Clearing both resets busy-or-saving
            ctrl.action_in_flight = false;
            ctrl.sync_busy_state(&ui);
            assert!(!state.get_busy());
            assert!(!state.get_saving_config());
            assert!(!state.get_busy_or_saving());
        });
    }

    #[test]
    fn blocked_actions_during_config_save_show_warning_toast_and_banner() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            let state = ui.global::<AppState>();
            state.set_gcp_daily_stop_cron("0 4 * * *".into());
            state.set_gcp_timezone("Asia/Kuala_Lumpur".into());

            // Simulate an in-flight config save
            ctrl.begin_save_settings();
            ctrl.sync_busy_state(&ui);
            assert!(ctrl.effective_busy());
            assert!(state.get_saving_config());
            assert!(state.get_busy_or_saving());

            // 1. start_action must show warning toast & banner
            ctrl.start_action(&ui, vec!["gcp".into(), "stop".into()], "Stop VM");
            assert!(!ctrl.action_in_flight);
            assert!(!state.get_banner_ok());
            assert!(
                state.get_banner_text().as_str().contains("Stop VM"),
                "banner should name blocked action, got: {}",
                state.get_banner_text()
            );
            assert!(state.get_toast_visible());
            assert!(!state.get_toast_ok());
            assert!(state.get_toast_text().as_str().contains("saving"));

            // Reset toast/banner state before checking start_boot_wait_action
            state.set_toast_visible(false);
            state.set_banner_ok(true);
            state.set_banner_text("Ready".into());

            // 2. start_boot_wait_action must show warning toast & banner
            ctrl.start_boot_wait_action(&ui, vec!["gcp".into(), "play".into()], "Start & Play");
            assert!(!ctrl.action_in_flight);
            assert!(!state.get_boot_wait_active());
            assert!(!state.get_banner_ok());
            assert!(state.get_banner_text().as_str().contains("Start & Play"));
            assert!(state.get_toast_visible());
            assert!(!state.get_toast_ok());

            // Reset toast/banner state before checking arm_daily_stop
            state.set_toast_visible(false);
            state.set_banner_ok(true);
            state.set_banner_text("Ready".into());

            // 3. arm_daily_stop must show warning toast & banner
            ctrl.arm_daily_stop(&ui);
            assert!(!ctrl.action_in_flight);
            assert!(!state.get_banner_ok());
            assert!(state
                .get_banner_text()
                .as_str()
                .contains("Arm GCP Daily Stop"));
            assert!(state.get_toast_visible());
            assert!(!state.get_toast_ok());

            // Failed SettingsSaved must decrement saving_config_count and clear busy-or-saving
            let (tx, rx) = mpsc::channel();
            ctrl.rx = Some(rx);
            tx.send(BackendEvent::SettingsSaved {
                section: "all".into(),
                ok: false,
                message: "Failed to save settings".into(),
                detail: "disk full".into(),
                refresh_cloud: false,
            })
            .unwrap();
            ctrl.poll_events(&ui);

            assert_eq!(ctrl.saving_config_count, 0);
            assert!(!ctrl.effective_busy());
            assert!(!state.get_saving_config());
            assert!(!state.get_busy_or_saving());
        });
    }

    #[test]
    fn post_action_refresh_plan_matches_action_kind_matrix() {
        assert_eq!(
            PostActionRefresh::for_action(
                ActiveActionKind::DepInstall,
                true,
                "Installed Moonlight"
            ),
            PostActionRefresh {
                fetch_status: false,
                fetch_discover: false,
                fetch_deps: true,
                fetch_config: false,
            }
        );
        // Failed or cancelled DepInstall still refreshes local deps so partial installs stay accurate.
        assert_eq!(
            PostActionRefresh::for_action(ActiveActionKind::DepInstall, false, "Create cancelled"),
            PostActionRefresh {
                fetch_status: false,
                fetch_discover: false,
                fetch_deps: true,
                fetch_config: false,
            }
        );
        assert_eq!(
            PostActionRefresh::for_action(ActiveActionKind::CloudVmState, true, "Stop VM"),
            PostActionRefresh {
                fetch_status: true,
                fetch_discover: false,
                fetch_deps: false,
                fetch_config: false,
            }
        );
        // CloudVmState never triggers fetch_config even if the message contains "Create".
        assert_eq!(
            PostActionRefresh::for_action(ActiveActionKind::CloudVmState, true, "Create"),
            PostActionRefresh {
                fetch_status: true,
                fetch_discover: false,
                fetch_deps: false,
                fetch_config: false,
            }
        );
        assert_eq!(
            PostActionRefresh::for_action(
                ActiveActionKind::CloudInventory,
                true,
                "Create Cloud VM succeeded"
            ),
            PostActionRefresh {
                fetch_status: true,
                fetch_discover: true,
                fetch_deps: false,
                fetch_config: true,
            }
        );
        assert_eq!(
            PostActionRefresh::for_action(
                ActiveActionKind::CloudInventory,
                true,
                "Launch On-Demand succeeded"
            ),
            PostActionRefresh {
                fetch_status: true,
                fetch_discover: true,
                fetch_deps: false,
                fetch_config: true,
            }
        );
        assert_eq!(
            PostActionRefresh::for_action(
                ActiveActionKind::CloudInventory,
                true,
                "Save Custom GCP Image succeeded"
            ),
            PostActionRefresh {
                fetch_status: true,
                fetch_discover: true,
                fetch_deps: false,
                fetch_config: true,
            }
        );
        assert_eq!(
            PostActionRefresh::for_action(
                ActiveActionKind::CloudInventory,
                false,
                "Create Cloud VM failed"
            ),
            PostActionRefresh {
                fetch_status: true,
                fetch_discover: true,
                fetch_deps: false,
                fetch_config: false,
            }
        );
        assert_eq!(
            PostActionRefresh::for_action(
                ActiveActionKind::CloudInventory,
                true,
                "Delete VM succeeded"
            ),
            PostActionRefresh {
                fetch_status: true,
                fetch_discover: true,
                fetch_deps: false,
                fetch_config: false,
            }
        );
        assert_eq!(
            PostActionRefresh::for_action(ActiveActionKind::LocalStream, true, "Play Own PC"),
            PostActionRefresh {
                fetch_status: false,
                fetch_discover: false,
                fetch_deps: false,
                fetch_config: false,
            }
        );
    }

    #[test]
    fn classify_action_args_maps_subcommands_and_non_active_vm_stops() {
        let mut ctrl = AppController::new();
        ctrl.provider = Provider::Gcp;
        ctrl.config
            .insert("GCP_INSTANCE_NAME".into(), "cloudrig-box".into());
        ctrl.config
            .insert("GCP_ZONE".into(), "asia-southeast1-a".into());

        for args in [
            vec!["gcp".into(), "create".into()],
            vec!["gcp".into(), "create".into(), "--on-demand".into()],
            vec!["gcp".into(), "destroy".into(), "--include-disks".into()],
            vec!["gcp".into(), "image".into(), "create".into()],
            vec!["gcp".into(), "snapshot".into(), "create".into()],
            vec!["aws".into(), "create".into()],
            vec!["aws".into(), "destroy".into()],
        ] {
            assert_eq!(
                ctrl.classify_action_args(&args),
                ActiveActionKind::CloudInventory,
                "expected CloudInventory for {args:?}"
            );
        }

        for args in [
            vec!["gcp".into(), "start".into()],
            vec!["gcp".into(), "stop".into()],
            vec![
                "gcp".into(),
                "stop".into(),
                "--name".into(),
                "cloudrig-box".into(),
            ],
            vec!["gcp".into(), "open".into()],
            vec!["gcp".into(), "watchdog".into()],
            vec!["aws".into(), "start".into()],
            vec!["aws".into(), "stop".into()],
            vec!["aws".into(), "open".into()],
            vec!["aws".into(), "watchdog".into()],
        ] {
            assert_eq!(
                ctrl.classify_action_args(&args),
                ActiveActionKind::CloudVmState,
                "expected CloudVmState for {args:?}"
            );
        }

        // Stopping a non-active GCP VM from multi-VM inventory classifies as CloudInventory.
        assert_eq!(
            ctrl.classify_action_args(&[
                "gcp".into(),
                "stop".into(),
                "--name".into(),
                "cloudrig-other".into(),
                "--zone".into(),
                "asia-southeast1-b".into(),
            ]),
            ActiveActionKind::CloudInventory
        );

        // Stopping a non-active AWS VM from multi-VM inventory classifies as CloudInventory.
        ctrl.provider = Provider::Aws;
        ctrl.aws_disc = Some(AwsDiscovery {
            instances: vec![CloudVmInfo {
                name: "cloudrig-aws-1".into(),
                instance_id: "i-active".into(),
                status: "RUNNING".into(),
                ..Default::default()
            }],
            ..Default::default()
        });
        ctrl.selected_vm_name = Some("cloudrig-aws-1".into());
        assert_eq!(
            ctrl.classify_action_args(&[
                "aws".into(),
                "stop".into(),
                "--instance-id".into(),
                "i-active".into(),
            ]),
            ActiveActionKind::CloudVmState
        );
        assert_eq!(
            ctrl.classify_action_args(&[
                "aws".into(),
                "stop".into(),
                "--instance-id".into(),
                "i-other".into(),
            ]),
            ActiveActionKind::CloudInventory
        );

        for args in [
            vec!["own".into(), "open".into()],
            vec!["pair".into(), "1234".into()],
        ] {
            assert_eq!(
                ctrl.classify_action_args(&args),
                ActiveActionKind::LocalStream,
                "expected LocalStream for {args:?}"
            );
        }
    }

    #[test]
    fn action_finished_scopes_post_action_probes_by_action_kind() {
        run_on_slint_thread(|ui| {
            let fake = FakeBackend::new();

            // 1. DepInstall -> 1 probe: `deps --json` (both ok=true and ok=false/cancelled=true).
            for (ok, cancelled, msg) in [
                (true, false, "Installed Moonlight"),
                (false, true, "Dependency install cancelled"),
            ] {
                let mut ctrl = new_test_controller();
                ctrl.provider = Provider::Gcp;
                let action_id = ctrl.allocate_action_id();
                ctrl.active_action_id = Some(action_id);
                ctrl.active_action_kind = Some(ActiveActionKind::DepInstall);
                ctrl.dep_installing = true;
                fake.clear_log();

                ctrl.tx
                    .send(BackendEvent::ActionFinished {
                        action_id,
                        ok,
                        cancelled,
                        message: msg.into(),
                        error: None,
                    })
                    .unwrap();
                ctrl.poll_events(&ui);

                let _ = fake.wait_for_invocations(1, Duration::from_secs(5));
                std::thread::sleep(Duration::from_millis(150));
                let cmds = fake.invocations();
                ctrl.poll_events(&ui);

                assert!(ctrl.active_action_kind.is_none());
                assert_eq!(
                    cmds,
                    vec!["deps --json".to_string()],
                    "DepInstall (ok={ok}, cancelled={cancelled}) must spawn only deps --json, got: {cmds:?}"
                );
            }

            // Helper to wait for the real ActionFinished emitted by backend::run_action after
            // clearing the initial action invocation from FakeBackend's log.
            let finish_started_action = |ctrl: &mut AppController, ui: &AppWindow| {
                let _ = fake.wait_for_invocations(1, Duration::from_secs(5));
                std::thread::sleep(Duration::from_millis(50));
                fake.clear_log();
                let start = Instant::now();
                while ctrl.action_in_flight && start.elapsed() < Duration::from_secs(5) {
                    ctrl.poll_events(ui);
                    if ctrl.action_in_flight {
                        std::thread::sleep(Duration::from_millis(15));
                    }
                }
                assert!(
                    !ctrl.action_in_flight,
                    "expected ActionFinished to clear action_in_flight"
                );
            };

            // 2. CloudVmState (start/stop/open/watchdog) -> 1 probe: `gcp status --json`.
            {
                fake.clear_log();
                let mut ctrl = new_test_controller();
                ctrl.provider = Provider::Gcp;
                ctrl.start_action(&ui, vec!["gcp".into(), "stop".into()], "Stop VM");
                assert_eq!(
                    ctrl.active_action_kind,
                    Some(ActiveActionKind::CloudVmState)
                );
                finish_started_action(&mut ctrl, &ui);

                let _ = fake.wait_for_invocations(1, Duration::from_secs(5));
                std::thread::sleep(Duration::from_millis(150));
                let cmds = fake.invocations();
                ctrl.poll_events(&ui);

                assert!(ctrl.active_action_kind.is_none());
                assert_eq!(
                    cmds.len(),
                    1,
                    "CloudVmState must spawn only 1 status probe, got: {cmds:?}"
                );
                assert!(
                    cmds[0].starts_with("gcp status --json"),
                    "CloudVmState must spawn only gcp status --json, got: {cmds:?}"
                );
            }

            // 3. CloudInventory (destroy) -> 2 probes: `gcp status --json` and `gcp discover --json`.
            {
                fake.clear_log();
                let mut ctrl = new_test_controller();
                ctrl.provider = Provider::Gcp;
                ctrl.start_action(&ui, vec!["gcp".into(), "destroy".into()], "Delete VM");
                assert_eq!(
                    ctrl.active_action_kind,
                    Some(ActiveActionKind::CloudInventory)
                );
                finish_started_action(&mut ctrl, &ui);

                let _ = fake.wait_for_invocations(2, Duration::from_secs(5));
                std::thread::sleep(Duration::from_millis(150));
                let cmds = fake.invocations();
                ctrl.poll_events(&ui);

                assert!(ctrl.active_action_kind.is_none());
                assert_eq!(
                    cmds.len(),
                    2,
                    "CloudInventory (destroy) must spawn exactly 2 probes (status + discover), got: {cmds:?}"
                );
                assert!(cmds.iter().any(|c| c.starts_with("gcp status --json")));
                assert!(cmds.iter().any(|c| c == "gcp discover --json"));
                assert!(
                    !cmds.iter().any(|c| c.starts_with("deps")),
                    "CloudInventory must not spawn deps --json, got: {cmds:?}"
                );
            }

            // 4. CloudInventory (create) -> status + discover + config (path & list), still no deps probe.
            {
                fake.clear_log();
                let mut ctrl = new_test_controller();
                ctrl.provider = Provider::Gcp;
                ctrl.config_loaded = true;
                ctrl.start_action(&ui, vec!["gcp".into(), "create".into()], "Create Cloud VM");
                assert_eq!(
                    ctrl.active_action_kind,
                    Some(ActiveActionKind::CloudInventory)
                );
                finish_started_action(&mut ctrl, &ui);

                let _ = fake.wait_for_invocations(5, Duration::from_secs(5));
                std::thread::sleep(Duration::from_millis(150));
                let cmds = fake.invocations();
                ctrl.poll_events(&ui);

                assert!(ctrl.active_action_kind.is_none());
                assert_eq!(
                    cmds.len(),
                    5,
                    "CloudInventory (create) must spawn status + discover + config path/list + bootstrap-log, got: {cmds:?}"
                );
                assert!(cmds.iter().any(|c| c.starts_with("gcp status --json")));
                assert!(cmds.iter().any(|c| c == "gcp discover --json"));
                assert!(cmds.iter().any(|c| c == "config path"));
                assert!(cmds
                    .iter()
                    .any(|c| c == "config list --json --reveal-secrets"));
                assert!(!cmds.iter().any(|c| c.starts_with("deps")));
            }

            // 5. LocalStream (own / pair) -> 0 probes.
            for (args, label) in [
                (vec!["own".into(), "open".into()], "Play Own PC"),
                (vec!["pair".into(), "1234".into()], "Moonlight PIN Pairing"),
            ] {
                fake.clear_log();
                let mut ctrl = new_test_controller();
                ctrl.provider = Provider::Gcp;
                ctrl.start_action(&ui, args, label);
                assert_eq!(ctrl.active_action_kind, Some(ActiveActionKind::LocalStream));
                finish_started_action(&mut ctrl, &ui);

                std::thread::sleep(Duration::from_millis(150));
                let cmds = fake.invocations();
                ctrl.poll_events(&ui);

                assert!(ctrl.active_action_kind.is_none());
                assert!(
                    cmds.is_empty(),
                    "LocalStream ({label}) must spawn 0 probes, got: {cmds:?}"
                );
            }

            // 6. cancel_wait clears active_action_kind immediately.
            {
                let mut ctrl = new_test_controller();
                ctrl.provider = Provider::Gcp;
                ctrl.start_boot_wait_action(&ui, vec!["gcp".into(), "open".into()], "Start & Play");
                assert_eq!(
                    ctrl.active_action_kind,
                    Some(ActiveActionKind::CloudVmState)
                );
                ctrl.cancel_wait(&ui);
                assert!(ctrl.active_action_id.is_none());
                assert!(ctrl.active_action_kind.is_none());
            }
        });
    }

    #[test]
    fn setup_readiness_recomputes_on_gcp_discovery_for_gcloud_users() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            ctrl.provider = Provider::Gcp;
            ctrl.cloud_synced = true;
            ctrl.cloud_syncing = false;
            ctrl.status_synced = true;
            ctrl.config
                .insert("GCP_PROJECT".into(), "my-gaming-rig".into());
            ctrl.config
                .insert("TAILSCALE_AUTH_KEY".into(), "tskey-auth-test123".into());
            ctrl.deps = vec![
                DepStatus {
                    name: "Moonlight".into(),
                    installed: true,
                    broken: false,
                    ..Default::default()
                },
                DepStatus {
                    name: "Tailscale".into(),
                    installed: true,
                    broken: false,
                    ..Default::default()
                },
                DepStatus {
                    name: "gcloud".into(),
                    installed: false,
                    broken: false,
                    ..Default::default()
                },
            ];
            ctrl.sync_deps_model(&ui);
            ctrl.sync_hero_metrics(&ui);

            let state = ui.global::<AppState>();
            assert!(!state.get_cloud_auth_ready());
            assert!(state.get_setup_incomplete());
            assert_eq!(state.get_setup_remaining_count(), 1);
            assert_eq!(state.get_vm_state().as_str(), "SETUP NEEDED");

            // Simulate clean GCP discovery arriving for current generation
            let (tx, rx) = mpsc::channel();
            ctrl.rx = Some(rx);
            tx.send(BackendEvent::GcpDiscovered {
                generation: ctrl.provider_generation,
                discovery: GcpDiscovery {
                    zones: vec!["asia-southeast1-b".into()],
                    ..Default::default()
                },
            })
            .unwrap();
            ctrl.poll_events(&ui);

            assert!(state.get_cloud_auth_ready());
            assert_eq!(state.get_cloud_auth_source().as_str(), "gcloud CLI");
            assert!(!state.get_setup_incomplete());
            assert_eq!(state.get_setup_remaining_count(), 0);
            assert_eq!(state.get_vm_state().as_str(), "NOT CREATED");
        });
    }

    #[test]
    fn machine_tab_unsaved_flags_and_pre_sync_placeholders() {
        use slint::PhysicalSize;

        run_on_slint_thread(|ui| {
            ui.window().set_size(PhysicalSize::new(1140, 760));
            let mut ctrl = new_test_controller();
            let state = ui.global::<AppState>();

            // 1. Pre-sync cost estimator shows honest placeholders instead of RM 87.76
            ctrl.cloud_synced = false;
            ctrl.sync_cost_estimator(&ui);
            assert_eq!(state.get_monthly_compute_text().as_str(), "--");
            assert_eq!(
                state.get_monthly_compute_sub().as_str(),
                "Sync cloud to estimate"
            );
            assert_eq!(state.get_monthly_disk_text().as_str(), "--");
            assert_eq!(state.get_monthly_egress_text().as_str(), "--");
            assert_eq!(state.get_monthly_total_text().as_str(), "--");
            assert_eq!(state.get_fx_rate_sub().as_str(), "Sync cloud to estimate");
            assert!(
                !state.get_monthly_total_text().contains("87.76"),
                "Pre-sync total must never show hardcoded RM 87.76"
            );

            // 2. Empty region/zone options on MachineTab before sync
            assert_eq!(state.get_region_options().row_count(), 0);
            assert_eq!(state.get_zone_options().row_count(), 0);

            // 3. MachineTab unsaved edits set dirty flags and has-unsaved-changes
            state.set_active_tab(2);
            state.set_gcp_disk_gb("100".into());
            state.set_gcp_dirty(true);
            assert!(state.get_has_unsaved_changes());

            // Render MachineTab with unsaved badge + sticky ConfigSaveBar
            let snap = ui.window().take_snapshot().unwrap();
            assert!(snap.width() > 0 && snap.height() > 0);

            // 4. Completing cloud sync populates real cost estimates
            ctrl.status_synced = true;
            ctrl.discovery_synced = true;
            ctrl.maybe_finish_cloud_sync(&ui);
            assert!(state.get_cloud_synced());
            assert!(!state.get_cloud_sync_busy());
            assert_ne!(state.get_monthly_total_text().as_str(), "--");
            assert_ne!(state.get_fx_rate_sub().as_str(), "Sync cloud to estimate");
        });
    }

    #[test]
    fn save_all_settings_blocks_invalid_inactive_provider_schedule() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            let state = ui.global::<AppState>();

            // Active provider is GCP with valid GCP schedule, but inactive AWS cron has both dom & dow set.
            ctrl.provider = Provider::Gcp;
            state.set_gcp_daily_stop_cron("0 4 15 * 1".into());
            state.set_gcp_timezone("US/Eastern".into());
            state.set_aws_daily_stop_cron("*/15 2-4 1,15 * 7".into());
            state.set_aws_timezone("Singapore".into());
            state.set_safety_dirty(true);

            ctrl.save_all_settings_with_refresh(&ui, false);

            assert_eq!(
                ctrl.saving_config_count, 0,
                "invalid inactive AWS cron must block save before spawning backend"
            );
            assert!(ctrl.pending_save_entries.is_empty());
            assert!(!state.get_banner_ok());
            assert!(
                state
                    .get_banner_text()
                    .as_str()
                    .contains("AWS_DAILY_STOP_CRON"),
                "banner error should name AWS_DAILY_STOP_CRON, got: {}",
                state.get_banner_text()
            );

            // Fix AWS cron, break AWS timezone.
            state.set_aws_daily_stop_cron("0 4 * * *".into());
            state.set_aws_timezone("Mars/Olympus_Mons".into());
            ctrl.save_all_settings_with_refresh(&ui, false);

            assert_eq!(ctrl.saving_config_count, 0);
            assert!(ctrl.pending_save_entries.is_empty());
            assert!(!state.get_banner_ok());
            assert!(
                state.get_banner_text().as_str().contains("AWS_TIMEZONE"),
                "banner error should name AWS_TIMEZONE, got: {}",
                state.get_banner_text()
            );

            // Active provider is AWS with valid AWS schedule, but inactive GCP timezone is invalid.
            ctrl.provider = Provider::Aws;
            state.set_aws_timezone("Asia/Calcutta".into());
            state.set_gcp_timezone("Local".into());
            ctrl.save_all_settings_with_refresh(&ui, false);

            assert_eq!(ctrl.saving_config_count, 0);
            assert!(ctrl.pending_save_entries.is_empty());
            assert!(!state.get_banner_ok());
            assert!(
                state.get_banner_text().as_str().contains("GCP_TIMEZONE"),
                "banner error should name GCP_TIMEZONE, got: {}",
                state.get_banner_text()
            );
        });
    }

    #[test]
    fn failed_settings_saved_preserves_config_derived_views_and_dirty_flags() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            let state = ui.global::<AppState>();

            // Establish baseline persisted config and derived UI state.
            ctrl.config.insert("GCP_DISK_GB".into(), "60".into());
            ctrl.config.insert("GCP_GAMES_DISK_GB".into(), "100".into());
            ctrl.config
                .insert("GCP_DISK_TYPE".into(), "pd-balanced".into());
            ctrl.config
                .insert("GAME_BITRATE_KBPS".into(), "20000".into());
            ctrl.push_config_to_ui(&ui);
            ctrl.sync_vm_specs(&ui);
            ctrl.sync_cost_estimator(&ui);

            let baseline_config = ctrl.config.clone();
            let baseline_storage = state.get_spec_storage_text().to_string();
            let baseline_stream = state.get_spec_stream_text().to_string();
            let baseline_egress = state.get_egress_tip().to_string();

            // Mutate UI inputs and mark dirty, then attempt Save All Settings.
            state.set_gcp_disk_gb("240".into());
            state.set_gcp_disk_type_index(1); // pd-ssd
            state.set_game_bitrate_kbps("50000".into());
            state.set_gcp_dirty(true);
            state.set_streaming_dirty(true);

            let (tx, rx) = mpsc::channel();
            ctrl.save_all_settings_with_refresh(&ui, false);
            ctrl.rx = Some(rx);

            assert_eq!(ctrl.saving_config_count, 1);
            // Before SettingsSaved arrives, self.config and derived views must be unchanged.
            assert_eq!(ctrl.config, baseline_config);
            assert_eq!(state.get_spec_storage_text().as_str(), baseline_storage);
            assert_eq!(state.get_spec_stream_text().as_str(), baseline_stream);
            assert_eq!(state.get_egress_tip().as_str(), baseline_egress);

            // Simulate backend failure.
            tx.send(BackendEvent::SettingsSaved {
                section: "all".into(),
                ok: false,
                message: "Failed to save All settings: permission denied".into(),
                detail: "write failed".into(),
                refresh_cloud: false,
            })
            .unwrap();
            ctrl.poll_events(&ui);

            assert_eq!(ctrl.saving_config_count, 0);
            assert!(ctrl.pending_save_entries.is_empty());
            assert_eq!(ctrl.config, baseline_config);
            assert_eq!(state.get_spec_storage_text().as_str(), baseline_storage);
            assert_eq!(state.get_spec_stream_text().as_str(), baseline_stream);
            assert_eq!(state.get_egress_tip().as_str(), baseline_egress);
            assert!(
                state.get_gcp_dirty(),
                "gcp_dirty must remain set on failure"
            );
            assert!(
                state.get_streaming_dirty(),
                "streaming_dirty must remain set on failure"
            );
        });
    }

    #[test]
    fn cloud_vm_info_deserializes_gpu_count_and_defaults_to_zero() {
        let with_count: CloudVmInfo = serde_json::from_str(
            r#"{"name":"rig-4x","machine_type":"n1-standard-8","gpu_type":"nvidia-tesla-t4","gpu_count":4,"spot":true}"#,
        )
        .expect("valid CloudVmInfo with gpu_count");
        assert_eq!(with_count.gpu_count, 4);
        assert!(with_count.spot);

        let legacy: CloudVmInfo = serde_json::from_str(
            r#"{"name":"rig-1x","machine_type":"n1-standard-4","gpu_type":"nvidia-tesla-t4"}"#,
        )
        .expect("legacy CloudVmInfo without gpu_count");
        assert_eq!(legacy.gpu_count, 0);
    }

    #[test]
    fn selected_multi_gpu_vm_updates_hero_multi_vm_and_cost_estimator() {
        run_on_ui_thread(|| {
            let (ui, mut ctrl) = setup_ui_and_controller();
            ctrl.provider = Provider::Gcp;
            ctrl.currency = Currency::Usd;
            ctrl.cloud_synced = true;
            ctrl.cloud_syncing = false;
            ctrl.hours_per_week = 10.0;
            ctrl.gcp_disc = Some(GcpDiscovery {
                presets: vec![GcpPreset {
                    machine_type: "n1-standard-8".into(),
                    gpu_type: "nvidia-tesla-t4".into(),
                    gpu_spot_usd_per_hour: 0.14,
                    est_spot_usd_per_hour: 0.22,
                    est_ondemand_usd_per_hour: 0.55,
                    ..Default::default()
                }],
                instances: vec![CloudVmInfo {
                    name: "rig-4x-t4".into(),
                    zone: "us-central1-a".into(),
                    status: "RUNNING".into(),
                    machine_type: "n1-standard-8".into(),
                    gpu_type: "nvidia-tesla-t4".into(),
                    gpu_count: 4,
                    external_ip: "34.10.20.30".into(),
                    spot: true,
                    ..Default::default()
                }],
                ..Default::default()
            });
            ctrl.selected_vm_name = Some("rig-4x-t4".into());

            // 0.08 CPU/RAM + 4 * 0.14 GPU = $0.64/hr Spot
            assert!((ctrl.active_target_hourly_usd() - 0.64).abs() < 1e-9);

            ctrl.sync_hero_metrics(&ui);
            ctrl.sync_multi_vm_and_inventory(&ui);
            ctrl.sync_cost_estimator(&ui);

            let state = ui.global::<AppState>();
            assert_eq!(state.get_vm_spot_rate().as_str(), "$0.640/hr");

            let active_vms = state.get_active_vms();
            assert_eq!(active_vms.row_count(), 1);
            let row = active_vms.row_data(0).expect("row 0");
            assert_eq!(row.hourly_rate.as_str(), "$0.640/hr Spot");

            assert_eq!(state.get_monthly_compute_sub().as_str(), "$0.640/hr Spot");
            let expected_monthly = ctrl.format_money(10.0 * 4.33 * 0.64);
            assert_eq!(state.get_monthly_compute_text().as_str(), expected_monthly);
        });
    }

    #[test]
    fn non_home_error_events_populate_global_recovery_banner_without_switching_tabs() {
        run_on_ui_thread(|| {
            let (ui, mut ctrl) = setup_ui_and_controller();
            let state = ui.global::<AppState>();
            let tx = ctrl.tx.clone();

            // Safety tab (3): QuotaError
            state.set_active_tab(3);
            tx.send(BackendEvent::QuotaError {
                provider: Provider::Gcp,
                generation: ctrl.provider_generation,
                error: "Quota 'PREEMPTIBLE_NVIDIA_T4_GPUS' exceeded".into(),
            })
            .unwrap();
            ctrl.poll_events(&ui);
            assert_eq!(state.get_active_tab(), 3);
            assert!(state.get_error_hint().contains("GPU quota"));
            assert_eq!(
                state.get_error_hint_primary_label().as_str(),
                "Check Quotas"
            );
            assert_eq!(
                state.get_error_hint_primary_action().as_str(),
                "check_quotas"
            );
            assert_eq!(
                state.get_error_hint_secondary_label().as_str(),
                "Open Quota Console"
            );
            assert_eq!(
                state.get_error_hint_secondary_action().as_str(),
                "open_quotas_console"
            );

            // Spending tab (4): AwsSpendError (permission denied)
            state.set_active_tab(4);
            tx.send(BackendEvent::AwsSpendError(
                "AccessDeniedException: ce:GetCostAndUsage not authorized".into(),
            ))
            .unwrap();
            ctrl.poll_events(&ui);
            assert_eq!(state.get_active_tab(), 4);
            assert!(state.get_error_hint().contains("permission"));
            assert_eq!(state.get_error_hint_primary_label().as_str(), "Open Config");
            assert_eq!(
                state.get_error_hint_primary_action().as_str(),
                "open_config_cloud"
            );
            assert_eq!(
                state.get_error_hint_secondary_label().as_str(),
                "Sync Cloud"
            );
            assert_eq!(
                state.get_error_hint_secondary_action().as_str(),
                "sync_cloud"
            );

            // Machine tab (2): StatusError (Tailscale auth key)
            state.set_active_tab(2);
            tx.send(BackendEvent::StatusError {
                provider: Provider::Gcp,
                generation: ctrl.provider_generation,
                target_generation: ctrl.target_generation,
                error: "tailscale auth key expired".into(),
            })
            .unwrap();
            ctrl.poll_events(&ui);
            assert_eq!(state.get_active_tab(), 2);
            assert!(state.get_error_hint().contains("Tailscale Auth Key"));
            assert_eq!(
                state.get_error_hint_primary_label().as_str(),
                "Open Tailscale Keys"
            );
            assert_eq!(
                state.get_error_hint_primary_action().as_str(),
                "open_tailscale_keys"
            );
            assert_eq!(
                state.get_error_hint_secondary_label().as_str(),
                "Open Config"
            );
            assert_eq!(
                state.get_error_hint_secondary_action().as_str(),
                "open_config_cloud"
            );

            // Setup tab (1): GcpDiscoverError (permission 403)
            state.set_active_tab(1);
            tx.send(BackendEvent::GcpDiscoverError {
                generation: ctrl.provider_generation,
                error: "googleapi: Error 403: forbidden".into(),
            })
            .unwrap();
            ctrl.poll_events(&ui);
            assert_eq!(state.get_active_tab(), 1);
            assert_eq!(
                state.get_error_hint_primary_action().as_str(),
                "open_config_cloud"
            );

            // Config tab (5): AwsDiscoverError (quota)
            ctrl.provider = Provider::Aws;
            state.set_active_tab(5);
            tx.send(BackendEvent::AwsDiscoverError {
                generation: ctrl.provider_generation,
                error: "vCPU limit exceeded for G instances".into(),
            })
            .unwrap();
            ctrl.poll_events(&ui);
            assert_eq!(state.get_active_tab(), 5);
            assert_eq!(
                state.get_error_hint_primary_action().as_str(),
                "check_quotas"
            );

            // Dismiss clears all fields and active_error_recovery
            ctrl.clear_error_hint(&ui);
            assert_eq!(state.get_error_hint().as_str(), "");
            assert_eq!(state.get_error_hint_primary_label().as_str(), "");
            assert_eq!(state.get_error_hint_secondary_label().as_str(), "");
            assert_eq!(state.get_error_hint_primary_action().as_str(), "");
            assert_eq!(state.get_error_hint_secondary_action().as_str(), "");
            assert_eq!(ctrl.active_error_recovery, None);
        });
    }

    #[test]
    fn non_stockout_errors_clear_stale_spot_stockout_immediately() {
        run_on_ui_thread(|| {
            let (ui, mut ctrl) = setup_ui_and_controller();
            let state = ui.global::<AppState>();
            let gen = ctrl.provider_generation;

            // 1. Trigger SpotStockout via ActionFinished
            let action_id = ctrl.begin_action();
            ctrl.tx
                .send(BackendEvent::ActionFinished {
                    action_id,
                    ok: false,
                    cancelled: false,
                    message: "Create GCP VM failed".into(),
                    error: Some(StructuredError {
                        message: String::new(),

                        code: None,

                        category: None,

                        hint: Some("Spot capacity exhausted.".into()),

                        recovery: Some(crate::state::ErrorRecovery::SpotStockout {
                            exhausted_zones: vec!["asia-southeast1-a".into()],
                        }),
                    }),
                })
                .unwrap();
            ctrl.poll_events(&ui);

            assert_eq!(state.get_error_hint_kind().as_str(), "stockout");
            assert!(!state.get_error_hint_ondemand_label().is_empty());

            // 2. Trigger QuotaError while on SafetyTab (tab 3) -> must clear stale stockout immediately
            state.set_active_tab(3);
            ctrl.tx
                .send(BackendEvent::QuotaError {
                    provider: Provider::Gcp,
                    generation: gen,
                    error: "quota API unavailable".into(),
                })
                .unwrap();
            ctrl.poll_events(&ui);

            assert_ne!(state.get_error_hint_kind().as_str(), "stockout");
            assert_eq!(state.get_error_hint_kind().as_str(), "generic");
            assert!(state.get_error_hint_ondemand_label().is_empty());
            assert!(!state.get_error_hint().is_empty());
            assert!(!state.get_banner_ok());
            assert_eq!(state.get_banner_level().as_str(), "error");

            // 3. Re-arm stockout and verify StatusError clears it even without a specific hint
            let action_id2 = ctrl.begin_action();
            ctrl.tx
                .send(BackendEvent::ActionFinished {
                    action_id: action_id2,
                    ok: false,
                    cancelled: false,
                    message: "Create GCP VM failed".into(),
                    error: Some(StructuredError {
                        message: String::new(),

                        code: None,

                        category: None,

                        hint: Some("Spot capacity exhausted.".into()),

                        recovery: Some(crate::state::ErrorRecovery::SpotStockout {
                            exhausted_zones: vec![],
                        }),
                    }),
                })
                .unwrap();
            ctrl.poll_events(&ui);
            assert_eq!(state.get_error_hint_kind().as_str(), "stockout");

            ctrl.tx
                .send(BackendEvent::StatusError {
                    provider: Provider::Gcp,
                    generation: gen,
                    target_generation: ctrl.target_generation,
                    error: "transient network reset".into(),
                })
                .unwrap();
            ctrl.poll_events(&ui);
            assert_eq!(state.get_error_hint_kind().as_str(), "none");
            assert!(state.get_error_hint_ondemand_label().is_empty());
        });
    }

    #[test]
    fn bootstrap_latency_and_quota_errors_populate_and_dismiss_global_hint() {
        run_on_slint_thread(|_| {
            let ui = AppWindow::new().expect("AppWindow::new");
            let mut ctrl = AppController::new();
            let (tx, rx) = mpsc::channel();
            ctrl.rx = Some(rx);
            let state = ui.global::<AppState>();

            // 1. BootstrapError with SSH failure populates error-hint and error-hint-code
            tx.send(BackendEvent::BootstrapError(
                crate::state::StructuredError {
                    message: "ssh to gamer@100.64.0.2 failed (VM may still be booting): Connection refused"
                        .to_string(),
                    code: Some("SSH_CONNECT_FAILED".to_string()),
                    category: Some("network".to_string()),
                    hint: Some(
                        "Could not connect to the VM over SSH. Click Check Bootstrap to retry or Stop VM."
                            .to_string(),
                    ),
                    recovery: None,
                },
            ))
            .unwrap();
            ctrl.poll_events(&ui);
            assert_eq!(state.get_error_hint_code().as_str(), "SSH_CONNECT_FAILED");
            assert!(state.get_error_hint().as_str().contains("Check Bootstrap"));
            assert_ne!(state.get_error_hint_kind().as_str(), "stockout");

            // 2. LatencyError falls back to classifier when backend metadata is absent
            ctrl.clear_error_hint(&ui);
            tx.send(BackendEvent::LatencyError(
                crate::state::StructuredError::from_message("latency probe timed out after 15s"),
            ))
            .unwrap();
            ctrl.poll_events(&ui);
            assert_eq!(state.get_error_hint_code().as_str(), "ACTION_TIMEOUT");
            assert!(state
                .get_error_hint()
                .as_str()
                .contains("timed out after 15s"));

            // 3. QuotaError on Safety tab (tab 3) sets GCP_AUTH_EXPIRED and clears on Dismiss
            state.set_active_tab(3);
            let gen = ctrl.provider_generation;
            tx.send(BackendEvent::QuotaError {
                provider: Provider::Gcp,
                generation: gen,
                error: crate::state::StructuredError {
                    message: "gcp auth failed".to_string(),
                    code: Some("GCP_AUTH_EXPIRED".to_string()),
                    category: Some("auth".to_string()),
                    hint: Some(
                        "Your GCP credentials expired or are missing. Set a service account JSON key in Config or run gcloud auth login."
                            .to_string(),
                    ),
                    recovery: None,
                },
            })
            .unwrap();
            ctrl.poll_events(&ui);
            assert_eq!(state.get_active_tab(), 3);
            assert_eq!(state.get_error_hint_code().as_str(), "GCP_AUTH_EXPIRED");
            assert!(state
                .get_error_hint()
                .as_str()
                .contains("gcloud auth login"));

            // Dismiss clears error hint and code
            ctrl.clear_error_hint(&ui);
            assert!(state.get_error_hint().is_empty());
            assert!(state.get_error_hint_code().is_empty());
        });
    }

    #[test]
    fn draft_cost_estimator_updates_when_vm_exists_while_hero_uses_live_rate() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            ctrl.currency = Currency::Usd;
            ctrl.cloud_synced = true;
            ctrl.cloud_syncing = false;
            ctrl.hours_per_week = 10.0;
            ctrl.provider = Provider::Gcp;
            ctrl.status = BoxStatus {
                exists: true,
                name: "cloudrig-box".into(),
                state: "RUNNING".into(),
                machine_type: "n1-standard-4".into(),
                zone: "asia-southeast1-b".into(),
                est_hourly_usd: 0.99,
                ..Default::default()
            };
            ctrl.running_started_unix = Some(1_700_000_000);
            ctrl.gcp_disc = Some(GcpDiscovery {
                presets: vec![GcpPreset {
                    machine_type: "n1-standard-4".into(),
                    gpu_type: "nvidia-tesla-t4".into(),
                    gpu_label: "NVIDIA T4".into(),
                    built_in_gpu: false,
                    gpu_count: 1.0,
                    max_gpu_count: 4,
                    gpu_spot_usd_per_hour: 0.11,
                    est_spot_usd_per_hour: 0.14,
                    est_ondemand_usd_per_hour: 0.55,
                    live_price: true,
                }],
                ..Default::default()
            });
            ctrl.config
                .insert("GCP_MACHINE_TYPE".into(), "n1-standard-4".into());
            ctrl.config
                .insert("GCP_GPU_TYPE".into(), "nvidia-tesla-t4".into());
            ctrl.config.insert("GCP_SPOT".into(), "true".into());
            ctrl.selected_gpu_count = 1.0;

            ctrl.sync_hero_metrics(&ui);
            ctrl.sync_cost_estimator(&ui);

            let state = ui.global::<AppState>();
            // Hero card & session timer reflect live VM rate ($0.990/hr)
            assert_eq!(state.get_vm_spot_rate().as_str(), "$0.990/hr");
            let timer = ctrl
                .format_session_timer_text_at(Instant::now(), Some(1_700_003_600), true)
                .unwrap();
            assert_eq!(timer, "01:00:00 ($0.99)");

            // Draft estimator reflects configured Spot rate ($0.140/hr), not $0.990/hr
            assert_eq!(state.get_monthly_compute_sub().as_str(), "$0.140/hr Spot");
            let spot_compute = state.get_monthly_compute_text().to_string();

            // Switching to On-Demand updates draft estimator immediately while hero stays $0.990/hr
            ctrl.config.insert("GCP_SPOT".into(), "false".into());
            ctrl.sync_hero_metrics(&ui);
            ctrl.sync_cost_estimator(&ui);
            assert_eq!(state.get_vm_spot_rate().as_str(), "$0.990/hr");
            assert_eq!(
                state.get_monthly_compute_sub().as_str(),
                "$0.550/hr On-Demand"
            );
            assert_ne!(state.get_monthly_compute_text().as_str(), spot_compute);

            // Changing GPU count updates draft estimator immediately
            ctrl.config.insert("GCP_SPOT".into(), "true".into());
            ctrl.selected_gpu_count = 2.0;
            ctrl.sync_cost_estimator(&ui);
            assert_eq!(state.get_monthly_compute_sub().as_str(), "$0.250/hr Spot");
        });
    }

    #[test]
    fn open_session_streaming_phase_unlocks_controls_starts_timer_and_guards_window_close() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            ctrl.cloud_synced = true;
            ctrl.cloud_syncing = false;
            let state = ui.global::<AppState>();
            state.set_cloud_synced(true);
            state.set_cloud_syncing(false);
            state.set_auto_stop_on_exit(true);

            // Simulate Start & Play entering Booting phase
            let session_id = ctrl.allocate_action_id();
            ctrl.session_id = Some(session_id);
            ctrl.session_phase = SessionPhase::Booting;
            ctrl.reset_boot_stepper(&ui, true);
            ctrl.sync_session_state(&ui);
            ctrl.sync_busy_state(&ui);

            assert!(state.get_busy(), "busy must be true while booting");
            assert!(state.get_boot_wait_active());
            assert!(!state.get_session_active());
            assert_eq!(state.get_session_phase().as_str(), "booting");

            // Streaming phase arrives from NDJSON stream
            let (tx, rx) = mpsc::channel();
            ctrl.rx = Some(rx);
            tx.send(BackendEvent::SessionPhaseChanged {
                session_id,
                phase: SessionPhase::Streaming,
                target: Some("100.84.12.9".into()),
                text:
                    "Moonlight streaming to 100.84.12.9 — VM will auto-stop when Moonlight closes"
                        .into(),
            })
            .unwrap();
            ctrl.poll_events(&ui);

            assert!(
                !state.get_busy(),
                "busy must clear as soon as Moonlight streaming begins"
            );
            assert!(
                !state.get_boot_wait_active(),
                "boot stepper must close once streaming starts"
            );
            assert!(state.get_session_active());
            assert_eq!(state.get_session_phase().as_str(), "streaming");
            assert_eq!(state.get_session_target().as_str(), "100.84.12.9");
            assert!(
                ctrl.status_in_flight_gen[ctrl.provider.to_index() as usize].is_some(),
                "streaming transition must immediately trigger backend::fetch_status"
            );

            // StatusLoaded updates VM state to RUNNING and starts session timer
            let gen = ctrl.provider_generation;
            tx.send(BackendEvent::StatusLoaded {
                provider: ctrl.provider,
                generation: gen,
                target_generation: ctrl.target_generation,
                status: BoxStatus {
                    exists: true,
                    name: "cloudrig-box".into(),
                    state: "RUNNING".into(),
                    zone: "asia-southeast1-b".into(),
                    machine_type: "g2-standard-4".into(),
                    tailscale_ip: "100.84.12.9".into(),
                    sunshine_ready: true,
                    est_hourly_usd: 0.41,
                    ..Default::default()
                },
            })
            .unwrap();
            ctrl.poll_events(&ui);

            assert_eq!(state.get_vm_state().as_str(), "RUNNING");
            assert!(state.get_vm_running());
            assert!(
                ctrl.running_since.is_some(),
                "session timer anchor must be set on RUNNING status"
            );
            assert!(
                !state.get_vm_session_timer().as_str().starts_with("Idle"),
                "session timer should be active, got: {}",
                state.get_vm_session_timer()
            );

            // Window close during active session must be blocked and open CloseSessionModal
            assert_eq!(
                ctrl.handle_window_close_requested(&ui),
                slint::CloseRequestResponse::KeepWindowShown
            );
            assert!(state.get_close_session_modal_open());

            // Concurrent Pair Moonlight action is allowed while session-active is true
            ctrl.start_action(
                &ui,
                vec!["pair".into(), "4821".into()],
                "Moonlight PIN Pairing",
            );
            assert!(
                ctrl.action_in_flight,
                "concurrent Pair action must launch while session-active is true"
            );
            assert!(
                ctrl.is_session_active(),
                "starting a concurrent action must not disturb the active session"
            );
            let pair_action_id = ctrl.active_action_id.unwrap();
            tx.send(BackendEvent::ActionFinished {
                action_id: pair_action_id,
                ok: true,
                cancelled: false,
                message: "Moonlight PIN Pairing completed.".into(),
                error: None,
            })
            .unwrap();
            ctrl.poll_events(&ui);
            assert!(!ctrl.action_in_flight);
            assert!(ctrl.is_session_active());
            assert!(!state.get_busy());

            // Create/Start VM must be blocked while session-active is true
            ctrl.create_box(&ui);
            assert!(
                !ctrl.action_in_flight,
                "Create/Start VM must be rejected while session is active"
            );

            // Auto-stop phase transition
            tx.send(BackendEvent::SessionPhaseChanged {
                session_id,
                phase: SessionPhase::Stopping,
                target: None,
                text: "Moonlight closed — auto-stopping GCP VM...".into(),
            })
            .unwrap();
            ctrl.poll_events(&ui);
            assert_eq!(state.get_session_phase().as_str(), "stopping");
            assert!(state.get_session_active());

            // SessionFinished clears session-active and allows window close
            tx.send(BackendEvent::SessionFinished {
                session_id,
                ok: true,
                cancelled: false,
                message: "Start & Play (cloudrig-box) session ended.".into(),
                error_hint: None,
                error_recovery: None,
            })
            .unwrap();
            ctrl.poll_events(&ui);

            assert!(!state.get_session_active());
            assert_eq!(state.get_session_phase().as_str(), "");
            assert_eq!(state.get_session_target().as_str(), "");
            assert!(!state.get_close_session_modal_open());
            assert_eq!(
                ctrl.handle_window_close_requested(&ui),
                slint::CloseRequestResponse::HideWindow
            );
        });
    }

    #[test]
    fn safety_budget_validation_rejects_negative_and_malformed_inputs() {
        run_on_slint_thread(|ui| {
            let ctrl = AppController::new();
            let state = ui.global::<AppState>();

            state.set_game_idle_min("15".into());
            state.set_game_max_session_hours("6".into());
            state.set_gcp_daily_stop_cron("0 4 * * *".into());
            state.set_gcp_timezone("Asia/Kuala_Lumpur".into());

            // Negative monthly budget rejected
            state.set_monthly_budget_usd("-5".into());
            state.set_session_budget_usd("3.50".into());
            state.set_budget_alert_pct("80".into());
            assert!(!ctrl.validate_safety_inputs(&ui));
            assert!(!state.get_safety_monthly_budget_error().is_empty());
            assert!(state.get_safety_has_errors());

            // Malformed session budget rejected
            state.set_monthly_budget_usd("25".into());
            state.set_session_budget_usd("abc".into());
            assert!(!ctrl.validate_safety_inputs(&ui));
            assert!(state.get_safety_monthly_budget_error().is_empty());
            assert!(!state.get_safety_session_budget_error().is_empty());

            // Alert pct > 100 rejected
            state.set_session_budget_usd("4.50".into());
            state.set_budget_alert_pct("105".into());
            assert!(!ctrl.validate_safety_inputs(&ui));
            assert!(!state.get_safety_budget_alert_error().is_empty());

            // Valid budget inputs pass
            state.set_budget_alert_pct("85".into());
            assert!(ctrl.validate_safety_inputs(&ui));
            assert!(!state.get_safety_has_errors());
        });
    }

    #[test]
    fn warn_event_surfaces_visible_toast_and_ignores_stale_action_id() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            let (tx, rx) = mpsc::channel();
            ctrl.rx = Some(rx);
            ctrl.action_in_flight = true;
            ctrl.active_action_id = Some(42);

            let state = ui.global::<AppState>();
            state.set_toast_visible(false);

            // Stale action ID must be ignored
            tx.send(BackendEvent::WarnEvent {
                action_id: 99,
                message: "Stale warning".into(),
            })
            .unwrap();
            ctrl.poll_events(&ui);
            assert!(!state.get_toast_visible());

            // Active action ID surfaces visible warning toast and banner
            let warn_msg = "Existing persistent games disk cloudrig-box-games remains in asia-southeast1-c; falling back to asia-southeast1-b creates a new empty games disk there (--allow-new-games-disk).";
            tx.send(BackendEvent::WarnEvent {
                action_id: 42,
                message: warn_msg.into(),
            })
            .unwrap();
            ctrl.poll_events(&ui);

            assert!(state.get_toast_visible());
            assert!(!state.get_toast_ok());
            assert_eq!(state.get_toast_text().as_str(), warn_msg);
            assert!(!state.get_banner_ok());
            assert_eq!(state.get_banner_text().as_str(), warn_msg);

            // Completing the action keeps the persistent warning toast visible
            tx.send(BackendEvent::ActionFinished {
                action_id: 42,
                ok: true,
                cancelled: false,
                message: "Create Box completed.".into(),
                error: None,
            })
            .unwrap();
            ctrl.poll_events(&ui);

            assert!(state.get_toast_visible());
            assert_eq!(state.get_toast_text().as_str(), warn_msg);
        });
    }

    #[test]
    fn poll_events_generation_guarded_error_and_quota_handlers() {
        run_on_ui_thread(|| {
            let (ui, mut ctrl) = setup_ui_and_controller();
            let state = ui.global::<AppState>();

            ctrl.provider = Provider::Gcp;
            ctrl.provider_generation = 5;
            ctrl.status_synced = false;
            ctrl.discovery_synced = false;
            ctrl.status_in_flight_gen[Provider::Gcp.to_index() as usize] =
                Some((5, ctrl.target_generation));
            state.set_checking_quota(true);
            state.set_banner_ok(true);
            state.set_banner_text("Initial".into());

            // Stale generation and wrong-provider events must be ignored
            ctrl.tx
                .send(BackendEvent::StatusError {
                    provider: Provider::Gcp,
                    generation: 4,
                    target_generation: ctrl.target_generation,
                    error: "stale status err".into(),
                })
                .unwrap();
            ctrl.tx
                .send(BackendEvent::StatusError {
                    provider: Provider::Aws,
                    generation: 5,
                    target_generation: ctrl.target_generation,
                    error: "wrong provider status err".into(),
                })
                .unwrap();
            ctrl.tx
                .send(BackendEvent::GcpDiscoverError {
                    generation: 4,
                    error: "stale gcp discover err".into(),
                })
                .unwrap();
            ctrl.tx
                .send(BackendEvent::AwsDiscoverError {
                    generation: 5,
                    error: "wrong provider aws discover err".into(),
                })
                .unwrap();
            ctrl.tx
                .send(BackendEvent::QuotaLoaded {
                    provider: Provider::Gcp,
                    generation: 4,
                    report: QuotaReport {
                        all_ok: true,
                        ..Default::default()
                    },
                })
                .unwrap();
            ctrl.tx
                .send(BackendEvent::QuotaError {
                    provider: Provider::Aws,
                    generation: 5,
                    error: "wrong provider quota err".into(),
                })
                .unwrap();
            ctrl.poll_events(&ui);

            assert!(!ctrl.status_synced);
            assert!(!ctrl.discovery_synced);
            assert!(ctrl.quota_report.is_none());
            assert!(state.get_checking_quota());
            assert!(state.get_banner_ok());
            assert_eq!(state.get_banner_text().as_str(), "Initial");

            // Current-generation StatusError
            ctrl.tx
                .send(BackendEvent::StatusError {
                    provider: Provider::Gcp,
                    generation: 5,
                    target_generation: ctrl.target_generation,
                    error: "timeout reaching API".into(),
                })
                .unwrap();
            ctrl.poll_events(&ui);
            assert!(ctrl.status_synced);
            assert_eq!(
                ctrl.status_in_flight_gen[Provider::Gcp.to_index() as usize],
                None
            );
            assert!(!state.get_banner_ok());
            assert!(state
                .get_banner_text()
                .as_str()
                .contains("GCP status sync failed: timeout reaching API"));

            // Current-generation GcpDiscoverError
            ctrl.tx
                .send(BackendEvent::GcpDiscoverError {
                    generation: 5,
                    error: "permission denied".into(),
                })
                .unwrap();
            ctrl.poll_events(&ui);
            assert!(ctrl.discovery_synced);
            assert!(!state.get_banner_ok());
            assert!(state
                .get_banner_text()
                .as_str()
                .contains("GCP sync failed: permission denied"));

            // Current-generation QuotaLoaded
            ctrl.tx
                .send(BackendEvent::QuotaLoaded {
                    provider: Provider::Gcp,
                    generation: 5,
                    report: QuotaReport {
                        all_ok: true,
                        console_url: "https://console.cloud.google.com/iam-admin/quotas".into(),
                        warnings: vec!["Heads up".into()],
                        quotas: vec![crate::state::QuotaItem {
                            name: "NVIDIA T4 GPUs".into(),
                            scope: "us-central1".into(),
                            unit: "GPUs".into(),
                            limit: 4.0,
                            usage: 1.0,
                            ok: true,
                            note: "Available".into(),
                            ..Default::default()
                        }],
                    },
                })
                .unwrap();
            ctrl.poll_events(&ui);
            assert!(!state.get_checking_quota());
            assert!(state.get_has_quota_report());
            assert!(state.get_quota_all_ok());
            assert_eq!(state.get_quota_rows().row_count(), 1);

            // Current-generation QuotaError
            state.set_checking_quota(true);
            ctrl.tx
                .send(BackendEvent::QuotaError {
                    provider: Provider::Gcp,
                    generation: 5,
                    error: "quota API unavailable".into(),
                })
                .unwrap();
            ctrl.poll_events(&ui);
            assert!(!state.get_checking_quota());
            assert!(!state.get_banner_ok());
            assert!(state
                .get_banner_text()
                .as_str()
                .contains("GCP quota check failed: quota API unavailable"));

            // Switch to AWS and test current-generation AwsDiscoverError
            ctrl.provider = Provider::Aws;
            ctrl.provider_generation = 6;
            ctrl.discovery_synced = false;
            ctrl.tx
                .send(BackendEvent::AwsDiscoverError {
                    generation: 6,
                    error: "expired credentials".into(),
                })
                .unwrap();
            ctrl.poll_events(&ui);
            assert!(ctrl.discovery_synced);
            assert!(!state.get_banner_ok());
            assert!(state
                .get_banner_text()
                .as_str()
                .contains("AWS sync failed: expired credentials"));
        });
    }

    #[test]
    fn poll_events_status_spend_latency_bootstrap_update_and_log_handlers() {
        run_on_ui_thread(|| {
            let (ui, mut ctrl) = setup_ui_and_controller();
            let state = ui.global::<AppState>();

            // 1. ClipboardCopied (ok and error)
            ctrl.copying_logs = true;
            ctrl.tx
                .send(BackendEvent::ClipboardCopied {
                    kind: ClipboardCopyKind::FullLogs,
                    ok: true,
                    line_count: 42,
                    error: None,
                })
                .unwrap();
            ctrl.poll_events(&ui);
            assert!(!ctrl.copying_logs);
            assert!(state.get_banner_ok());
            assert!(state
                .get_banner_text()
                .as_str()
                .contains("Copied system & backend logs"));

            ctrl.copying_logs = true;
            ctrl.tx
                .send(BackendEvent::ClipboardCopied {
                    kind: ClipboardCopyKind::FullLogs,
                    ok: false,
                    line_count: 0,
                    error: Some("clipboard busy".into()),
                })
                .unwrap();
            ctrl.poll_events(&ui);
            assert!(!ctrl.copying_logs);
            assert!(!state.get_banner_ok());
            assert!(state
                .get_banner_text()
                .as_str()
                .contains("Failed to copy logs: clipboard busy"));

            // 2. ConfigPathLoaded
            ctrl.tx
                .send(BackendEvent::ConfigPathLoaded(
                    "/tmp/test-cloudrig.env".into(),
                ))
                .unwrap();
            ctrl.poll_events(&ui);
            assert_eq!(ctrl.env_path, "/tmp/test-cloudrig.env");
            assert_eq!(state.get_env_path().as_str(), "/tmp/test-cloudrig.env");

            // 3. StageEvent (stale ignored, active applied)
            ctrl.active_action_id = Some(10);
            ctrl.boot_wait_active = true;
            ctrl.tx
                .send(BackendEvent::StageEvent {
                    action_id: 9,
                    id: "vm-start".into(),
                    state: "ok".into(),
                    text: "Stale stage".into(),
                })
                .unwrap();
            ctrl.poll_events(&ui);
            assert_ne!(state.get_banner_text().as_str(), "Stale stage");

            ctrl.tx
                .send(BackendEvent::StageEvent {
                    action_id: 10,
                    id: "ip-refresh".into(),
                    state: "ok".into(),
                    text: "IP assigned (203.0.113.7)".into(),
                })
                .unwrap();
            ctrl.poll_events(&ui);
            assert_eq!(
                state.get_banner_text().as_str(),
                "IP assigned (203.0.113.7)"
            );
            assert_eq!(state.get_boot_step_2_state().as_str(), "ok");
            assert_eq!(ctrl.status.external_ip, "203.0.113.7");
            ctrl.active_action_id = None;
            ctrl.boot_wait_active = false;

            // 4. DepsLoaded
            ctrl.tx
                .send(BackendEvent::DepsLoaded(vec![
                    DepStatus {
                        name: "moonlight".into(),
                        installed: true,
                        path: "/usr/bin/moonlight".into(),
                        ..Default::default()
                    },
                    DepStatus {
                        name: "tailscale".into(),
                        installed: false,
                        required_for: "VPN streaming".into(),
                        ..Default::default()
                    },
                ]))
                .unwrap();
            ctrl.poll_events(&ui);
            assert_eq!(ctrl.deps.len(), 2);
            assert_eq!(state.get_dep_rows().row_count(), 2);

            // 5. BootstrapLoaded (not ready with 10 lines -> truncated to 8, then ready)
            state.set_checking_bootstrap(true);
            let lines: Vec<String> = (1..=10).map(|i| format!("line-{i}")).collect();
            ctrl.tx
                .send(BackendEvent::BootstrapLoaded(BootstrapStatus {
                    ready: false,
                    last_lines: lines,
                    ..Default::default()
                }))
                .unwrap();
            ctrl.poll_events(&ui);
            assert!(!state.get_checking_bootstrap());
            assert!(!state.get_bootstrap_ready());
            assert_eq!(state.get_bootstrap_lines().row_count(), 10);
            assert_eq!(
                state.get_bootstrap_lines().row_data(0).unwrap().as_str(),
                "line-1"
            );
            assert_eq!(
                state.get_bootstrap_lines().row_data(9).unwrap().as_str(),
                "line-10"
            );

            ctrl.tx
                .send(BackendEvent::BootstrapLoaded(BootstrapStatus {
                    ready: true,
                    last_lines: vec!["DONE".into()],
                    ..Default::default()
                }))
                .unwrap();
            ctrl.poll_events(&ui);
            assert!(state.get_bootstrap_ready());
            assert!(state.get_banner_ok());
            assert!(state
                .get_banner_text()
                .as_str()
                .contains("VM bootstrap complete"));

            // 6. BootstrapError
            state.set_checking_bootstrap(true);
            ctrl.tx
                .send(BackendEvent::BootstrapError("serial console error".into()))
                .unwrap();
            ctrl.poll_events(&ui);
            assert!(!state.get_checking_bootstrap());
            assert!(!state.get_banner_ok());
            assert!(state
                .get_banner_text()
                .as_str()
                .contains("Bootstrap check failed: serial console error"));

            // 7. AwsSpendLoaded & AwsSpendError
            ctrl.currency = Currency::Usd;
            state.set_checking_spend(true);
            ctrl.tx
                .send(BackendEvent::AwsSpendLoaded(AwsSpendReport {
                    period_start: "2026-12-01".into(),
                    period_end: "2026-12-15".into(),
                    total_usd: 12.34,
                    available: true,
                    note: "Month-to-date".into(),
                    console_url: "https://console.aws.amazon.com/billing".into(),
                    ..Default::default()
                }))
                .unwrap();
            ctrl.poll_events(&ui);
            assert!(!state.get_checking_spend());
            assert!(state.get_has_aws_spend());
            assert!(state.get_aws_spend_available());
            assert_eq!(state.get_aws_spend_total().as_str(), "$12.34");
            assert_eq!(
                state.get_aws_spend_period().as_str(),
                "2026-12-01 -> 2026-12-15"
            );

            state.set_checking_spend(true);
            ctrl.tx
                .send(BackendEvent::AwsSpendError("Cost Explorer disabled".into()))
                .unwrap();
            ctrl.poll_events(&ui);
            assert!(!state.get_checking_spend());
            assert!(!state.get_banner_ok());
            assert!(state
                .get_banner_text()
                .as_str()
                .contains("AWS spend check failed: Cost Explorer disabled"));

            // 8. LatencyLoaded (reachable and all-timed-out) & LatencyError
            ctrl.provider = Provider::Gcp;
            ctrl.testing_latency = true;
            state.set_testing_latency(true);
            ctrl.tx
                .send(BackendEvent::LatencyLoaded(LatencyReport {
                    provider: "gcp".into(),
                    recommended_region: "asia-southeast1".into(),
                    recommended_ms: 18,
                    duration_ms: 420,
                    regions: vec![crate::state::RegionLatency {
                        region: "asia-southeast1".into(),
                        reachable: true,
                        median_ms: 18,
                    }],
                }))
                .unwrap();
            ctrl.poll_events(&ui);
            assert!(!ctrl.testing_latency);
            assert!(!state.get_testing_latency());
            assert!(ctrl.gcp_latency.is_some());
            assert!(state.get_banner_ok());
            assert!(state
                .get_banner_text()
                .as_str()
                .contains("fastest: asia-southeast1 (18 ms)"));

            ctrl.tx
                .send(BackendEvent::LatencyLoaded(LatencyReport {
                    provider: "aws".into(),
                    recommended_region: String::new(),
                    recommended_ms: 0,
                    duration_ms: 1500,
                    regions: vec![crate::state::RegionLatency {
                        region: "ap-southeast-1".into(),
                        reachable: false,
                        ..Default::default()
                    }],
                }))
                .unwrap();
            ctrl.poll_events(&ui);
            assert!(ctrl.aws_latency.is_some());
            assert!(!state.get_banner_ok());
            assert!(state.get_banner_text().as_str().contains("timed out"));

            ctrl.testing_latency = true;
            state.set_testing_latency(true);
            ctrl.tx
                .send(BackendEvent::LatencyError("network offline".into()))
                .unwrap();
            ctrl.poll_events(&ui);
            assert!(!ctrl.testing_latency);
            assert!(!state.get_testing_latency());
            assert!(!state.get_banner_ok());
            assert!(state
                .get_banner_text()
                .as_str()
                .contains("Latency test failed: network offline"));

            // 9. UpdateChecked, UpdateProgress, UpdateApplied (restart_exe: None)
            ctrl.update_check_manual = true;
            ctrl.tx
                .send(BackendEvent::UpdateChecked(UpdateInfo {
                    latest_version: "v9.9.9".into(),
                    update_available: true,
                    capability: UpdateCapability::VerifiedOneClickReady,
                    release_notes: "## Highlights\n- Faster sync".into(),
                    asset_size: 10 * 1024 * 1024,
                    ..Default::default()
                }))
                .unwrap();
            ctrl.poll_events(&ui);
            assert!(state.get_update_available());
            assert_eq!(state.get_latest_version().as_str(), "v9.9.9");
            assert!(state
                .get_update_status_text()
                .as_str()
                .contains("Update available: v9.9.9 (10.0 MB)"));

            ctrl.tx
                .send(BackendEvent::UpdateProgress {
                    percent: 50,
                    downloaded_bytes: 5 * 1024 * 1024,
                    total_bytes: 10 * 1024 * 1024,
                    stage: "Downloading".into(),
                })
                .unwrap();
            ctrl.poll_events(&ui);
            assert_eq!(state.get_update_progress_percent(), 50);
            assert_eq!(
                state.get_update_progress_text().as_str(),
                "Downloading (5.0 / 10.0 MB)"
            );

            ctrl.tx
                .send(BackendEvent::UpdateProgress {
                    percent: 75,
                    downloaded_bytes: 2 * 1024 * 1024,
                    total_bytes: 0,
                    stage: "Streaming".into(),
                })
                .unwrap();
            ctrl.poll_events(&ui);
            assert_eq!(
                state.get_update_progress_text().as_str(),
                "Streaming (2.0 MB)"
            );

            ctrl.tx
                .send(BackendEvent::UpdateProgress {
                    percent: 90,
                    downloaded_bytes: 0,
                    total_bytes: 0,
                    stage: "Verifying signature".into(),
                })
                .unwrap();
            ctrl.poll_events(&ui);
            assert_eq!(
                state.get_update_progress_text().as_str(),
                "Verifying signature"
            );

            ctrl.updating = true;
            state.set_updating(true);
            ctrl.tx
                .send(BackendEvent::UpdateApplied {
                    ok: true,
                    message: "Update staged".into(),
                    error_kind: None,
                    restart_exe: None,
                })
                .unwrap();
            ctrl.poll_events(&ui);
            assert!(!ctrl.updating);
            assert!(!state.get_updating());
            assert_eq!(state.get_update_progress_percent(), 100);
            assert!(state.get_banner_ok());
            assert_eq!(state.get_banner_text().as_str(), "Update staged");

            ctrl.updating = true;
            state.set_updating(true);
            ctrl.tx
                .send(BackendEvent::UpdateApplied {
                    ok: false,
                    message: "Checksum mismatch".into(),
                    error_kind: None,
                    restart_exe: None,
                })
                .unwrap();
            ctrl.poll_events(&ui);
            assert!(!ctrl.updating);
            assert_eq!(state.get_update_progress_percent(), 0);
            assert!(state.get_update_progress_text().is_empty());
            assert!(!state.get_banner_ok());
            assert_eq!(state.get_banner_text().as_str(), "Checksum mismatch");

            // 10. DepInstallProgress
            ctrl.active_action_id = Some(1);
            ctrl.tx
                .send(BackendEvent::DepInstallProgress {
                    action_id: 1,
                    tool_name: "Moonlight".into(),
                    percent: 60,
                    stage: "Installing Moonlight...".into(),
                })
                .unwrap();
            ctrl.poll_events(&ui);
            assert!(ctrl.dep_installing);
            assert!(state.get_busy());
            assert_eq!(state.get_dep_installing_name().as_str(), "Moonlight");
            assert_eq!(state.get_dep_install_percent(), 60);
            assert_eq!(
                state.get_dep_install_text().as_str(),
                "Installing Moonlight..."
            );

            // 11. LogLine
            let before_logs = ctrl.logs.len();
            ctrl.tx
                .send(BackendEvent::LogLine(
                    "[OK] [BACKEND] custom log line".into(),
                ))
                .unwrap();
            ctrl.poll_events(&ui);
            assert_eq!(ctrl.logs.len(), before_logs + 1);
            assert!(ctrl
                .logs
                .entries
                .back()
                .unwrap()
                .text
                .contains("custom log line"));
        });
    }

    #[test]
    fn edit_disk_size_callback_marks_dirty_and_updates_estimate_without_saving() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            ctrl.currency = Currency::Usd;
            ctrl.cloud_synced = true;
            ctrl.provider = Provider::Gcp;
            let ctrl_rc = Rc::new(RefCell::new(ctrl));
            AppController::bind_callbacks(&ui, &ctrl_rc);

            let state = ui.global::<AppState>();
            let logic = ui.global::<AppLogic>();
            state.set_gcp_dirty(false);
            state.set_gcp_disk_type_index(0); // pd-balanced ($0.10/GB)
            state.set_gcp_disk_gb("60".into());
            state.set_gcp_games_disk_gb("100".into());
            ctrl_rc.borrow().sync_vm_specs(&ui);
            ctrl_rc.borrow().sync_cost_estimator(&ui);
            assert_eq!(state.get_monthly_disk_text().as_str(), "$16.00");

            // Edit GCP games disk to 300 GB -> 360 GB * $0.10 = $36.00
            state.set_gcp_games_disk_gb("300".into());
            logic.invoke_edit_disk_size();

            assert!(state.get_gcp_dirty());
            assert_eq!(state.get_monthly_disk_text().as_str(), "$36.00");
            assert!(state.get_monthly_disk_sub().contains("360 GB"));
            assert!(state.get_spec_storage_text().contains("300 GB Games"));

            // Switch to AWS and edit Root EBS to 200 GB + 100 GB games = 300 GB * $0.08 = $24.00
            ctrl_rc.borrow_mut().provider = Provider::Aws;
            state.set_aws_dirty(false);
            state.set_aws_disk_type_index(0); // gp3 ($0.08/GB)
            state.set_aws_disk_gb("200".into());
            state.set_aws_games_disk_gb("100".into());
            logic.invoke_edit_disk_size();

            assert!(state.get_aws_dirty());
            assert_eq!(state.get_monthly_disk_text().as_str(), "$24.00");
            assert!(state.get_monthly_disk_sub().contains("300 GB"));
        });
    }

    #[test]
    fn poll_events_backend_checked_and_action_finished_with_fake_backend() {
        run_on_ui_thread(|| {
            let fake = FakeBackend::new();
            let (ui, mut ctrl) = setup_ui_and_controller();
            let state = ui.global::<AppState>();
            ctrl.provider = Provider::Gcp;
            fake.clear_log();

            // BackendChecked available=false -> no subprocesses spawned
            ctrl.cloud_syncing = true;
            ctrl.tx
                .send(BackendEvent::BackendChecked {
                    available: false,
                    bin_path: String::new(),
                    source: crate::state::BackendSource::PathLookup,
                    extract_error: None,
                    error: None,
                })
                .unwrap();
            ctrl.poll_events(&ui);
            assert!(!ctrl.backend_ok);
            assert!(!state.get_backend_ok());
            assert!(!ctrl.cloud_syncing);
            assert!(!state.get_banner_ok());
            let expected_missing = if cfg!(windows) {
                "Backend binary (cloudrig.exe) not found"
            } else {
                "Backend binary (cloudrig) not found"
            };
            assert!(state.get_banner_text().as_str().contains(expected_missing));
            assert!(fake.invocations().is_empty());

            // BackendChecked available=true -> spawns config list, deps, gcp status, gcp discover
            ctrl.tx
                .send(BackendEvent::BackendChecked {
                    available: true,
                    bin_path: "/fake/cloudrig".into(),
                    source: crate::state::BackendSource::PathLookup,
                    extract_error: None,
                    error: None,
                })
                .unwrap();
            ctrl.poll_events(&ui);
            assert!(ctrl.backend_ok);
            assert!(state.get_backend_ok());
            assert_eq!(ctrl.backend_bin_path, "/fake/cloudrig");
            let boot_cmds = fake.wait_for_invocations(3, Duration::from_secs(10));
            assert!(
                boot_cmds.len() >= 3,
                "expected 3 initial startup commands before ConfigLoaded (config path, config list, deps), got {boot_cmds:?}"
            );
            assert!(boot_cmds.iter().any(|c| c.contains("config path")));
            assert!(boot_cmds.iter().any(|c| c.contains("config list")));
            assert!(boot_cmds.iter().any(|c| c.contains("deps")));
            // Drain any events sent by the fake backend threads
            std::thread::sleep(Duration::from_millis(100));
            ctrl.poll_events(&ui);

            // ActionFinished: stale action_id must be ignored
            fake.clear_log();
            ctrl.action_in_flight = true;
            ctrl.active_action_kind = Some(ActiveActionKind::CloudInventory);
            ctrl.active_action_id = Some(20);
            ctrl.tx
                .send(BackendEvent::ActionFinished {
                    action_id: 19,
                    ok: true,
                    cancelled: false,
                    message: "Stale action".into(),
                    error: None,
                })
                .unwrap();
            ctrl.poll_events(&ui);
            assert!(ctrl.action_in_flight);
            assert_eq!(ctrl.active_action_id, Some(20));

            // ActionFinished: success with "Create" refreshes config + status + discover + deps
            ctrl.boot_wait_active = true;
            ctrl.dep_installing = true;
            ctrl.tx
                .send(BackendEvent::ActionFinished {
                    action_id: 20,
                    ok: true,
                    cancelled: false,
                    message: "Create VM succeeded".into(),
                    error: None,
                })
                .unwrap();
            ctrl.poll_events(&ui);
            assert!(!ctrl.action_in_flight);
            assert!(!ctrl.boot_wait_active);
            assert!(state.get_banner_ok());
            assert_eq!(state.get_banner_text().as_str(), "Create VM succeeded");
            assert!(state.get_error_hint().is_empty());
            assert_ne!(
                state.get_error_hint_primary_action().as_str(),
                "launch_on_demand"
            );
            let ok_cmds = fake.wait_for_invocations(5, Duration::from_secs(10));
            assert!(
                ok_cmds.iter().any(|c| c.contains("config list")),
                "Create action should trigger config refresh, got {ok_cmds:?}"
            );
            std::thread::sleep(Duration::from_millis(100));
            ctrl.poll_events(&ui);

            // ActionFinished: failure with generic error_hint
            fake.clear_log();
            ctrl.action_in_flight = true;
            ctrl.active_action_id = Some(21);
            ctrl.tx
                .send(BackendEvent::ActionFinished {
                    action_id: 21,
                    ok: false,
                    cancelled: false,
                    message: "Start VM failed".into(),
                    error: Some(StructuredError {
                        message: String::new(),

                        code: None,

                        category: None,

                        hint: Some("Check GCP credentials".into()),

                        recovery: None,
                    }),
                })
                .unwrap();
            ctrl.poll_events(&ui);
            assert!(!ctrl.action_in_flight);
            assert!(!state.get_banner_ok());
            assert_eq!(state.get_error_hint().as_str(), "Check GCP credentials");
            assert_ne!(
                state.get_error_hint_primary_action().as_str(),
                "launch_on_demand"
            );
            let _ = fake.wait_for_invocations(3, Duration::from_secs(10));
            std::thread::sleep(Duration::from_millis(100));
            ctrl.poll_events(&ui);

            // ActionFinished: failure with SpotStockout error_recovery
            fake.clear_log();
            ctrl.action_in_flight = true;
            ctrl.active_action_id = Some(22);
            ctrl.tx
                .send(BackendEvent::ActionFinished {
                    action_id: 22,
                    ok: false,
                    cancelled: false,
                    message: "Spot stockout".into(),
                    error: Some(StructuredError {
                        message: String::new(),

                        code: None,

                        category: None,

                        hint: None,

                        recovery: Some(crate::state::ErrorRecovery::SpotStockout {
                            exhausted_zones: vec!["us-central1-a".into(), "us-central1-b".into()],
                        }),
                    }),
                })
                .unwrap();
            ctrl.poll_events(&ui);
            assert!(!ctrl.action_in_flight);
            assert!(!state.get_banner_ok());
            assert_eq!(
                state.get_error_hint_primary_action().as_str(),
                "launch_on_demand"
            );
            assert!(!state.get_error_hint().is_empty());
            assert!(!state.get_error_hint_primary_label().is_empty());
            let _ = fake.wait_for_invocations(3, Duration::from_secs(10));
            std::thread::sleep(Duration::from_millis(100));
            ctrl.poll_events(&ui);

            // ActionFinished: cancelled clears error_hint and marks banner_ok=true
            fake.clear_log();
            ctrl.action_in_flight = true;
            ctrl.active_action_id = Some(23);
            ctrl.tx
                .send(BackendEvent::ActionFinished {
                    action_id: 23,
                    ok: false,
                    cancelled: true,
                    message: "Action cancelled by user".into(),
                    error: Some(StructuredError {
                        message: String::new(),

                        code: None,

                        category: None,

                        hint: Some("ignored on cancel".into()),

                        recovery: None,
                    }),
                })
                .unwrap();
            ctrl.poll_events(&ui);
            assert!(!ctrl.action_in_flight);
            assert!(state.get_banner_ok());
            assert_eq!(state.get_banner_text().as_str(), "Action cancelled by user");
            assert!(state.get_error_hint().is_empty());
            assert_ne!(
                state.get_error_hint_primary_action().as_str(),
                "launch_on_demand"
            );
            let _ = fake.wait_for_invocations(3, Duration::from_secs(10));
            std::thread::sleep(Duration::from_millis(100));
            ctrl.poll_events(&ui);
        });
    }

    #[test]
    fn non_bootstrap_errors_never_use_bootstrap_kind_and_winget_populates_global_banner() {
        run_on_ui_thread(|| {
            let (ui, mut ctrl) = setup_ui_and_controller();
            let state = ui.global::<AppState>();
            state.set_vm_running(true);
            state.set_active_tab(5); // ConfigTab

            // Failed winget install via ActionFinished
            let action_id = ctrl.begin_action();
            ctrl.dep_installing = true;
            ctrl.tx
                .send(BackendEvent::ActionFinished {
                    action_id,
                    ok: false,
                    cancelled: false,
                    message: "winget install for Moonlight failed: exit 1".into(),
                    error: Some(StructuredError {

                        message: String::new(),

                        code: None,

                        category: None,

                        hint: Some(
                        "Try running `winget install -e --id MoonlightGameStreamingProject.Moonlight` in Windows Terminal."
                            .into(),
                    ),

                        recovery: None,

                    }),
                })
                .unwrap();
            ctrl.poll_events(&ui);

            assert_eq!(state.get_error_hint_kind().as_str(), "generic");
            assert!(state.get_error_hint().as_str().contains("winget install"));

            // AwsSpendError while on SpendingTab with vm_running=true
            state.set_active_tab(4);
            ctrl.tx
                .send(BackendEvent::AwsSpendError("Cost Explorer denied".into()))
                .unwrap();
            ctrl.poll_events(&ui);
            assert_ne!(state.get_error_hint_kind().as_str(), "bootstrap");
            assert!(!state.get_error_hint().is_empty());

            // Actual bootstrap failure sets "bootstrap"
            ctrl.tx
                .send(BackendEvent::BootstrapError(
                    "serial console unreachable".into(),
                ))
                .unwrap();
            ctrl.poll_events(&ui);
            assert_eq!(state.get_error_hint_kind().as_str(), "bootstrap");
        });
    }

    #[test]
    fn gcp_discovered_failed_oauth2_sets_error_banner_auth_kind_and_sync_state() {
        run_on_ui_thread(|| {
            let (ui, mut ctrl) = setup_ui_and_controller();
            let state = ui.global::<AppState>();
            let gen = ctrl.provider_generation;
            state.set_active_tab(4); // SpendingTab

            ctrl.tx
                .send(BackendEvent::GcpDiscovered {
                    generation: gen,
                    discovery: GcpDiscovery {
                        sync_status: "failed".into(),
                        fatal_error: "oauth2: token expired".into(),
                        warnings: vec!["oauth2: token expired".into()],
                        ..Default::default()
                    },
                })
                .unwrap();
            ctrl.poll_events(&ui);

            assert_eq!(state.get_cloud_sync_state().as_str(), "error");
            assert!(!state.get_banner_ok());
            assert_eq!(state.get_banner_level().as_str(), "error");
            assert_eq!(state.get_error_hint_kind().as_str(), "auth");
            assert_eq!(state.get_error_hint_severity().as_str(), "error");
            assert!(state
                .get_cloud_sync_error()
                .as_str()
                .contains("authentication failed"));
        });
    }

    #[test]
    fn partial_discovery_preserves_vms_and_disks_with_amber_warning_state() {
        run_on_ui_thread(|| {
            let (ui, mut ctrl) = setup_ui_and_controller();
            let state = ui.global::<AppState>();
            let gen = ctrl.provider_generation;

            ctrl.status_synced = true;
            ctrl.tx
                .send(BackendEvent::GcpDiscovered {
                    generation: gen,
                    discovery: GcpDiscovery {
                        sync_status: "partial".into(),
                        instances: vec![CloudVmInfo {
                            name: "cloudrig-box".into(),
                            zone: "asia-southeast1-a".into(),
                            status: "RUNNING".into(),
                            machine_type: "g2-standard-4".into(),
                            gpu_type: "nvidia-l4".into(),
                            spot: true,
                            ..Default::default()
                        }],
                        disks: vec![crate::state::GcpDiskInfo {
                            name: "cloudrig-games".into(),
                            zone: "asia-southeast1-a".into(),
                            size_gb: "100".into(),
                            r#type: "pd-balanced".into(),
                            status: "READY".into(),
                            in_use: true,
                            attached_to: String::new(),
                        }],
                        warnings: vec!["live pricing: Cloud Billing API 403".into()],
                        ..Default::default()
                    },
                })
                .unwrap();
            ctrl.poll_events(&ui);

            assert_eq!(state.get_cloud_sync_state().as_str(), "partial");
            assert_eq!(state.get_banner_level().as_str(), "warn");
            assert!(!state.get_banner_ok());
            assert_eq!(state.get_error_hint_kind().as_str(), "generic");
            assert_eq!(state.get_error_hint_severity().as_str(), "warn");
            assert!(state
                .get_error_hint()
                .as_str()
                .contains("Cloud Billing API 403"));
            assert_eq!(state.get_active_vms().row_count(), 1);
            assert_eq!(state.get_disk_rows().row_count(), 1);

            // Switch to AWS and verify partial AWS discovery preserves disks and sets warn banner
            assert!(ctrl.switch_provider_state(Provider::Aws));
            let aws_gen = ctrl.provider_generation;
            ctrl.status_synced = true;
            ctrl.tx
                .send(BackendEvent::AwsDiscovered {
                    generation: aws_gen,
                    discovery: AwsDiscovery {
                        sync_status: "partial".into(),
                        disks: vec![crate::state::AwsDiskInfo {
                            name: "vol-123".into(),
                            zone: String::new(),
                            size_gb: "100".into(),
                            r#type: "gp3".into(),
                            status: "in-use".into(),
                            attached_to: String::new(),
                        }],
                        warnings: vec!["instances: AccessDenied".into()],
                        ..Default::default()
                    },
                })
                .unwrap();
            ctrl.poll_events(&ui);

            assert_eq!(state.get_cloud_sync_state().as_str(), "partial");
            assert_eq!(state.get_banner_level().as_str(), "warn");
            assert_eq!(state.get_disk_rows().row_count(), 1);
            assert!(state.get_error_hint().as_str().contains("AccessDenied"));
        });
    }

    #[test]
    fn target_vm_prices_attached_disks_and_falls_back_when_none_attached() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            ctrl.currency = Currency::Usd;
            ctrl.cloud_synced = true;
            ctrl.provider = Provider::Gcp;
            let state = ui.global::<AppState>();
            state.set_gcp_disk_type_index(0); // pd-balanced ($0.10/GB)
            state.set_gcp_disk_gb("60".into());
            state.set_gcp_games_disk_gb("100".into());

            ctrl.gcp_disc = Some(GcpDiscovery {
                instances: vec![
                    CloudVmInfo {
                        name: "vm-attached".into(),
                        zone: "asia-southeast1-b".into(),
                        status: "STOPPED".into(),
                        machine_type: "n1-standard-4".into(),
                        gpu_type: "nvidia-tesla-t4".into(),
                        spot: true,
                        ..Default::default()
                    },
                    CloudVmInfo {
                        name: "vm-no-disks".into(),
                        zone: "asia-southeast1-b".into(),
                        status: "STOPPED".into(),
                        machine_type: "n1-standard-4".into(),
                        gpu_type: "nvidia-tesla-t4".into(),
                        spot: true,
                        ..Default::default()
                    },
                ],
                disks: vec![
                    crate::state::GcpDiskInfo {
                        name: "vm-attached".into(),
                        zone: "asia-southeast1-b".into(),
                        size_gb: "100".into(),
                        r#type: "pd-ssd".into(), // $0.17/GB -> $17.00
                        status: "READY".into(),
                        in_use: true,
                        attached_to: "vm-attached".into(),
                    },
                    crate::state::GcpDiskInfo {
                        name: "vm-attached-games".into(),
                        zone: "asia-southeast1-b".into(),
                        size_gb: "200".into(),
                        r#type: "pd-balanced".into(), // $0.10/GB -> $20.00
                        status: "READY".into(),
                        in_use: true,
                        attached_to: "vm-attached".into(),
                    },
                    crate::state::GcpDiskInfo {
                        name: "orphan-disk".into(),
                        zone: "asia-southeast1-b".into(),
                        size_gb: "500".into(),
                        r#type: "pd-standard".into(),
                        status: "READY".into(),
                        in_use: false,
                        attached_to: "".into(),
                    },
                ],
                ..Default::default()
            });

            // Select vm-attached -> 100*0.17 + 200*0.10 = $37.00 across 300 GB
            ctrl.selected_vm_name = Some("vm-attached".into());
            ctrl.sync_cost_estimator(&ui);
            assert_eq!(state.get_monthly_disk_text().as_str(), "$37.00");
            assert!(state.get_monthly_disk_sub().contains("300 GB"));
            assert!(state.get_monthly_disk_sub().contains("2 attached"));

            // Select vm-no-disks -> falls back to draft 160 GB * $0.10 = $16.00 with clear note
            ctrl.selected_vm_name = Some("vm-no-disks".into());
            ctrl.sync_cost_estimator(&ui);
            assert_eq!(state.get_monthly_disk_text().as_str(), "$16.00");
            assert!(state.get_monthly_disk_sub().contains("draft fallback"));

            // AWS matches attached volumes by instance_id
            ctrl.provider = Provider::Aws;
            ctrl.aws_disc = Some(AwsDiscovery {
                instances: vec![CloudVmInfo {
                    name: "cloudrig-aws".into(),
                    instance_id: "i-0abc123".into(),
                    status: "STOPPED".into(),
                    machine_type: "g4dn.xlarge".into(),
                    spot: true,
                    ..Default::default()
                }],
                disks: vec![crate::state::AwsDiskInfo {
                    name: "vol-001".into(),
                    size_gb: "250".into(),
                    r#type: "gp3".into(), // $0.08/GB -> $20.00
                    status: "in-use".into(),
                    attached_to: "i-0abc123".into(),
                    zone: String::new(),
                }],
                ..Default::default()
            });
            ctrl.selected_vm_name = Some("cloudrig-aws".into());
            ctrl.sync_cost_estimator(&ui);
            assert_eq!(state.get_monthly_disk_text().as_str(), "$20.00");
            assert!(state.get_monthly_disk_sub().contains("250 GB"));
            assert!(state.get_monthly_disk_sub().contains("attached"));
        });
    }

    #[test]
    fn storage_models_render_per_resource_monthly_cost_and_combined_burn() {
        run_on_slint_thread(|ui| {
            let mut ctrl = AppController::new();
            ctrl.cloud_synced = true;
            ctrl.provider = Provider::Gcp;
            ctrl.currency = Currency::Usd;
            ctrl.gcp_disc = Some(GcpDiscovery {
                disks: vec![
                    crate::state::GcpDiskInfo {
                        name: "boot-disk".into(),
                        zone: "asia-southeast1-a".into(),
                        size_gb: "60".into(),
                        r#type: "pd-balanced".into(), // 60 * 0.10 = $6.00/mo
                        status: "READY".into(),
                        in_use: true,
                        attached_to: String::new(),
                    },
                    crate::state::GcpDiskInfo {
                        name: "games-disk".into(),
                        zone: "asia-southeast1-a".into(),
                        size_gb: "100".into(),
                        r#type: "pd-ssd".into(), // 100 * 0.17 = $17.00/mo
                        status: "READY".into(),
                        in_use: false,
                        attached_to: String::new(),
                    },
                ],
                usd_to_myr: 4.45,
                fx_fallback: true,
                ..Default::default()
            });
            ctrl.snapshots = vec![SnapshotInfo {
                name: "games-snap-1".into(),
                status: "READY".into(),
                disk_size_gb: "100".into(),
                storage_mb: 20480, // 20 GB * 0.026 = $0.52/mo
                created_at: "2026-12-10".into(),
                source_disk: String::new(),
            }];

            ctrl.sync_storage_models(&ui);
            ctrl.sync_cost_estimator(&ui);

            let state = ui.global::<AppState>();
            let disks = state.get_disk_rows();
            assert_eq!(disks.row_count(), 2);
            assert!(disks.row_data(0).unwrap().summary.contains("$6.00/mo"));
            assert!(disks.row_data(1).unwrap().summary.contains("$17.00/mo"));

            let snaps = state.get_snapshot_rows();
            assert_eq!(snaps.row_count(), 1);
            let snap_summary = snaps.row_data(0).unwrap().summary.to_string();
            assert!(
                snap_summary.contains("20.0 GB stored"),
                "got: {snap_summary}"
            );
            assert!(snap_summary.contains("$0.52/mo"), "got: {snap_summary}");

            // Combined burn: $6.00 + $17.00 + $0.52 = $23.52/mo
            assert!(
                state
                    .get_storage_burn_total_text()
                    .as_str()
                    .contains("$23.52/mo"),
                "got: {}",
                state.get_storage_burn_total_text()
            );

            // FX fallback indicator visible in USD mode without RM prefix
            assert!(state.get_fx_is_fallback());
            let fx_sub = state.get_fx_rate_sub().to_string();
            assert!(
                fx_sub.to_ascii_lowercase().contains("fallback"),
                "got: {fx_sub}"
            );
            assert!(
                !fx_sub.contains("RM "),
                "unexpected RM in USD mode: {fx_sub}"
            );

            // FX fallback indicator visible in MYR mode
            ctrl.currency = Currency::Myr;
            ctrl.sync_cost_estimator(&ui);
            let fx_sub_myr = state.get_fx_rate_sub().to_string();
            assert!(
                fx_sub_myr.to_ascii_lowercase().contains("fallback"),
                "got: {fx_sub_myr}"
            );
        });
    }

    #[test]
    fn explicit_create_box_and_start_box_dispatch_correct_cli_subcommands() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            ctrl.provider = Provider::Gcp;
            ctrl.status = BoxStatus {
                exists: true,
                name: "cloudrig-box".into(),
                zone: "asia-southeast1-b".into(),
                state: "STOPPED".into(),
                ..Default::default()
            };
            let state = ui.global::<AppState>();

            // With unsaved changes, create_box queues `gcp create` even when status.exists is true
            state.set_gcp_dirty(true);
            ctrl.create_box(&ui);
            assert_eq!(
                ctrl.pending_action,
                Some(PendingAction {
                    args: vec!["gcp".into(), "create".into()],
                    label: "Create Cloud VM".into(),
                })
            );

            // Reset and verify start_box queues `gcp start` with target flags
            ctrl.pending_action = None;
            ctrl.saving_config_count = 0;
            state.set_gcp_dirty(true);
            ctrl.start_box(&ui);
            assert_eq!(
                ctrl.pending_action,
                Some(PendingAction {
                    args: vec![
                        "gcp".into(),
                        "start".into(),
                        "--name".into(),
                        "cloudrig-box".into(),
                        "--zone".into(),
                        "asia-southeast1-b".into(),
                    ],
                    label: "Start VM (cloudrig-box)".into(),
                })
            );
        });
    }

    #[test]
    fn gcp_spend_card_budget_gate_and_session_auto_stop() {
        run_on_slint_thread(|ui| {
            let mut ctrl = AppController::new();
            ctrl.provider = Provider::Gcp;
            ctrl.currency = Currency::Usd;
            ctrl.backend_ok = true;
            ctrl.cloud_synced = true;
            ctrl.cloud_syncing = false;
            ctrl.config.insert("MONTHLY_BUDGET_USD".into(), "20".into());
            ctrl.config
                .insert("SESSION_BUDGET_USD".into(), "1.00".into());
            ctrl.config.insert("BUDGET_ALERT_PCT".into(), "80".into());
            ctrl.gcp_spend = Some(GcpSpendReport {
                period_start: "2026-12-01".into(),
                period_end: "2026-12-15".into(),
                total_usd: 22.50,
                total_myr: 100.13,
                compute_usd: 12.50,
                storage_usd: 10.00,
                monthly_storage_burn_usd: 20.00,
                fx_rate: 4.45,
                fx_fallback: false,
                available: true,
                estimated: true,
                session_count: 3,
                note: "Estimated local ledger".into(),
                console_url: "https://console.cloud.google.com/billing?project=demo".into(),
            });

            ctrl.sync_gcp_spend(&ui);
            ctrl.sync_budget_progress(&ui);

            let state = ui.global::<AppState>();
            assert!(state.get_has_gcp_spend());
            assert_eq!(state.get_gcp_spend_total().as_str(), "$22.50");
            assert!(state.get_gcp_spend_period().contains("Estimated"));
            assert!(state.get_has_monthly_budget());
            assert_eq!(state.get_budget_progress_level().as_str(), "error");

            // Launch blocked by monthly budget gate until confirmed
            ctrl.status = BoxStatus {
                exists: true,
                name: "cloudrig-box".into(),
                state: "TERMINATED".into(),
                est_hourly_usd: 1.0,
                ..Default::default()
            };
            ctrl.request_budget_checked_launch(
                &ui,
                vec!["gcp".into(), "open".into()],
                "Start & Play (cloudrig-box)",
                true,
            );
            assert!(state.get_budget_override_modal_open());
            assert!(!ctrl.action_in_flight);

            // Cancel closes modal without launching
            ctrl.cancel_budget_override(&ui);
            assert!(!state.get_budget_override_modal_open());
            assert!(!ctrl.action_in_flight);

            // Running session reaching SESSION_BUDGET_USD triggers automated VM stop and logs reason
            ctrl.status.state = "RUNNING".into();
            ctrl.enforce_session_budget(&ui, 1.05);
            assert!(ctrl.session_budget_stop_triggered);
            assert!(ctrl.action_in_flight);
            assert!(
                ctrl.logs
                    .iter_texts()
                    .any(|line| line.contains("Session budget cap reached")),
                "expected session budget stop reason in logs"
            );
        });
    }

    #[test]
    fn existing_games_disk_stockout_activates_recovery_banner_with_disk_details() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            let (tx, rx) = mpsc::channel();
            ctrl.rx = Some(rx);
            ctrl.action_in_flight = true;
            ctrl.active_action_id = Some(7);

            let raw_hint = r#"Spot capacity exhausted across asia-southeast1-c for n1-standard-4 + nvidia-tesla-t4 (ZONE_RESOURCE_POOL_EXHAUSTED): fallback to other zones was blocked to protect existing games disk "cloudrig-box-games" in asia-southeast1-c. Recovery options: (1) retry with --on-demand in asia-southeast1-c, (2) migrate via snapshot (see docs/VM_TRANSITIONS_AND_STORAGE.md), or (3) rerun with --allow-new-games-disk to create a new empty games disk in another zone"#;
            tx.send(BackendEvent::ActionFinished {
                action_id: 7,
                ok: false,
                cancelled: false,
                message: format!("Create Box failed: {raw_hint}"),
                error: Some(crate::state::StructuredError {
                    message: raw_hint.into(),
                    code: Some("SPOT_STOCKOUT".into()),
                    category: Some("capacity".into()),
                    hint: Some(raw_hint.into()),
                    recovery: Some(crate::state::ErrorRecovery::SpotStockout {
                        exhausted_zones: vec!["asia-southeast1-c".into()],
                    }),
                }),
            })
            .unwrap();
            ctrl.poll_events(&ui);

            let state = ui.global::<AppState>();
            assert_eq!(
                state.get_error_hint_primary_action().as_str(),
                "launch_on_demand"
            );
            assert_eq!(state.get_error_hint_kind().as_str(), "stockout");
            assert!(state
                .get_error_hint_primary_label()
                .as_str()
                .contains("Launch On-Demand"));
            assert_eq!(
                state.get_error_hint_secondary_action().as_str(),
                "retry_spot_create"
            );
            let hint_text = state.get_error_hint().to_string();
            assert!(hint_text.contains("cloudrig-box-games"));
            assert!(hint_text.contains("asia-southeast1-c"));
            assert!(hint_text.contains("--on-demand"));
        });
    }

    #[test]
    fn retry_backend_recovers_from_startup_failure_and_syncs_cloud() {
        run_on_slint_thread(|_| {
            let ui = AppWindow::new().unwrap();
            let mut ctrl = new_test_controller();
            let (tx, rx) = mpsc::channel();
            ctrl.tx = tx.clone();
            ctrl.rx = Some(rx);

            // Simulate startup backend failure.
            tx.send(BackendEvent::BackendChecked {
                available: false,
                bin_path: "/missing/cloudrig".into(),
                source: crate::state::BackendSource::PathLookup,
                extract_error: None,
                error: None,
            })
            .unwrap();
            ctrl.poll_events(&ui);

            let state = ui.global::<AppState>();
            assert!(!ctrl.backend_ok);
            assert!(!state.get_backend_ok());
            assert!(state.get_backend_check_done());
            assert!(!state.get_checking_backend());
            assert!(!state.get_banner_ok());
            assert!(
                state.get_banner_text().as_str().contains("Retry to repair"),
                "expected actionable retry banner, got: {}",
                state.get_banner_text()
            );

            // Trigger Retry Backend (non-blocking).
            ctrl.retry_backend(&ui);
            assert!(ctrl.checking_backend);
            assert!(state.get_checking_backend());
            assert_eq!(
                state.get_banner_text().as_str(),
                "Retrying CloudRig backend..."
            );

            // Duplicate click while checking is ignored.
            ctrl.retry_backend(&ui);
            assert!(ctrl.checking_backend);

            // Simulate successful re-probe after lock clears.
            let (tx2, rx2) = mpsc::channel();
            ctrl.tx = tx2.clone();
            ctrl.rx = Some(rx2);
            tx2.send(BackendEvent::BackendChecked {
                available: true,
                bin_path: "/repaired/cloudrig".into(),
                source: crate::state::BackendSource::PathLookup,
                extract_error: None,
                error: None,
            })
            .unwrap();
            ctrl.poll_events(&ui);

            assert!(ctrl.backend_ok);
            assert!(!ctrl.checking_backend);
            assert!(state.get_backend_ok());
            assert!(!state.get_checking_backend());
            assert!(state.get_banner_ok());
            assert!(state.get_cloud_syncing());
            assert!(state.get_cloud_sync_busy());
            assert_eq!(
                state.get_banner_text().as_str(),
                "Syncing cloud status & configuration..."
            );
        });
    }

    #[test]
    fn action_finished_and_invoke_error_recovery_dispatch_all_seven_categories() {
        run_on_ui_thread(|| {
            let _fake = FakeBackend::new();
            let (ui, ctrl) = setup_ui_and_controller();
            let ctrl_rc = Rc::new(RefCell::new(ctrl));
            AppController::bind_callbacks(&ui, &ctrl_rc);
            let state = ui.global::<AppState>();
            let logic = ui.global::<AppLogic>();

            // 1. SpotStockout via ActionFinished -> Retry Spot & Launch On-Demand
            {
                let mut c = ctrl_rc.borrow_mut();
                let aid = c.begin_action();
                let tx = c.tx.clone();
                tx.send(BackendEvent::ActionFinished {
                    action_id: aid,
                    ok: false,
                    cancelled: false,
                    message: "Create failed".into(),
                    error: Some(StructuredError {
                        message: String::new(),

                        code: None,

                        category: None,

                        hint: Some("Spot capacity exhausted".into()),

                        recovery: Some(ErrorRecovery::SpotStockout {
                            exhausted_zones: vec!["asia-southeast1-a".into()],
                        }),
                    }),
                })
                .unwrap();
                c.poll_events(&ui);
            }
            assert_eq!(
                state.get_error_hint_primary_action().as_str(),
                "launch_on_demand"
            );
            assert_eq!(
                state.get_error_hint_secondary_action().as_str(),
                "retry_spot_create"
            );
            logic.invoke_invoke_error_recovery("retry_spot_create".into());
            assert!(ctrl_rc.borrow().action_in_flight);
            assert_eq!(
                state.get_banner_text().as_str(),
                "Running Retry Spot Create..."
            );
            ctrl_rc.borrow_mut().finish_action();
            ctrl_rc.borrow().sync_busy_state(&ui);

            logic.invoke_invoke_error_recovery("launch_on_demand".into());
            assert!(ctrl_rc.borrow().action_in_flight);
            assert_eq!(
                state.get_banner_text().as_str(),
                "Running Launch On-Demand..."
            );
            ctrl_rc.borrow_mut().finish_action();
            ctrl_rc.borrow().sync_busy_state(&ui);

            // 2. QuotaExceeded -> Check Quotas switches to Safety tab (3) & sets checking_quota
            state.set_active_tab(0);
            logic.invoke_invoke_error_recovery("check_quotas".into());
            assert_eq!(state.get_active_tab(), 3);
            assert!(state.get_checking_quota());
            // Quota console URL fallback for GCP & AWS
            {
                let mut c = ctrl_rc.borrow_mut();
                c.config.insert("GCP_PROJECT".into(), "demo-proj".into());
                assert_eq!(
                    c.quota_console_url_for_recovery(&ui),
                    "https://console.cloud.google.com/iam-admin/quotas?project=demo-proj"
                );
                c.provider = Provider::Aws;
                assert_eq!(
                    c.quota_console_url_for_recovery(&ui),
                    "https://console.aws.amazon.com/servicequotas/home/services/ec2/quotas"
                );
                c.provider = Provider::Gcp;
            }

            // 3. TailscaleAuthKey & CloudPermissionDenied -> open_config_cloud switches to Config (5) section 0
            state.set_active_tab(2);
            state.set_config_section(1);
            logic.invoke_invoke_error_recovery("open_config_cloud".into());
            assert_eq!(state.get_active_tab(), 5);
            assert_eq!(state.get_config_section(), 0);

            // Unsaved-changes guard is respected when navigating from recovery banner
            state.set_active_tab(2);
            state.set_gcp_dirty(true);
            logic.invoke_invoke_error_recovery("open_config_tools".into());
            assert_eq!(state.get_active_tab(), 2);
            assert!(state.get_unsaved_modal_open());
            state.set_unsaved_modal_open(false);
            state.set_gcp_dirty(false);
            ctrl_rc.borrow_mut().pending_nav = None;

            // 4. MoonlightMissing -> open_config_tools & install_moonlight
            logic.invoke_invoke_error_recovery("open_config_tools".into());
            assert_eq!(state.get_active_tab(), 5);
            assert_eq!(state.get_config_section(), 1);

            logic.invoke_invoke_error_recovery("install_moonlight".into());
            assert!(ctrl_rc.borrow().dep_installing);
            assert_eq!(state.get_dep_installing_name().as_str(), "Moonlight");
            ctrl_rc.borrow_mut().finish_action();
            ctrl_rc.borrow().sync_busy_state(&ui);

            // 5. BootTimeout -> Check Bootstrap & Stop VM
            {
                let mut c = ctrl_rc.borrow_mut();
                let aid = c.begin_action();
                let tx = c.tx.clone();
                tx.send(BackendEvent::ActionFinished {
                    action_id: aid,
                    ok: false,
                    cancelled: false,
                    message: "timed out after 4m0s waiting for Sunshine".into(),
                    error: None,
                })
                .unwrap();
                c.poll_events(&ui);
            }
            assert_eq!(
                state.get_error_hint_primary_action().as_str(),
                "check_bootstrap"
            );
            assert_eq!(state.get_error_hint_secondary_action().as_str(), "stop_box");

            logic.invoke_invoke_error_recovery("check_bootstrap".into());
            assert!(state.get_checking_bootstrap());

            logic.invoke_invoke_error_recovery("stop_box".into());
            assert!(ctrl_rc.borrow().action_in_flight);
            assert!(state.get_banner_text().starts_with("Running Stop VM"));
            ctrl_rc.borrow_mut().finish_action();
            ctrl_rc.borrow().sync_busy_state(&ui);

            // 6. CloudPermissionDenied -> sync_cloud triggers refresh_all
            let logs_before_sync = ctrl_rc.borrow().logs.len();
            logic.invoke_invoke_error_recovery("sync_cloud".into());
            assert!(ctrl_rc.borrow().logs.len() > logs_before_sync);

            // 7. WingetInstallFailed -> Retry Install uses stored metadata; winget_missing uses Get App Installer
            {
                let mut c = ctrl_rc.borrow_mut();
                let aid = c.begin_action();
                let tx = c.tx.clone();
                tx.send(BackendEvent::ActionFinished {
                    action_id: aid,
                    ok: false,
                    cancelled: false,
                    message: "winget install for Tailscale failed".into(),
                    error: Some(StructuredError {
                        message: String::new(),

                        code: Some("WINGET_INSTALL_FAILED".to_string()),

                        category: None,

                        hint: Some("Try running winget install".into()),

                        recovery: Some(ErrorRecovery::WingetInstallFailed {
                            winget_id: "Tailscale.Tailscale".into(),
                            tool_name: "Tailscale".into(),
                            force_reinstall: true,
                            winget_missing: false,
                        }),
                    }),
                })
                .unwrap();
                c.poll_events(&ui);
            }
            assert_eq!(
                state.get_error_hint_primary_label().as_str(),
                "Retry Install"
            );
            assert_eq!(
                state.get_error_hint_primary_action().as_str(),
                "retry_winget_install"
            );
            assert_eq!(
                state.get_error_hint_secondary_label().as_str(),
                "Open Tools"
            );
            assert_eq!(
                state.get_error_hint_secondary_action().as_str(),
                "open_config_tools"
            );

            logic.invoke_invoke_error_recovery("retry_winget_install".into());
            assert!(ctrl_rc.borrow().dep_installing);
            assert_eq!(state.get_dep_installing_name().as_str(), "Tailscale");
            assert!(state
                .get_dep_install_text()
                .contains("Reinstalling Tailscale"));
            ctrl_rc.borrow_mut().finish_action();
            ctrl_rc.borrow().sync_busy_state(&ui);

            // Winget missing variant exposes Get App Installer
            {
                let mut c = ctrl_rc.borrow_mut();
                c.set_error_hint_with_recovery(
                    &ui,
                    Some("Install App Installer".into()),
                    Some(ErrorRecovery::WingetInstallFailed {
                        winget_id: "Tailscale.Tailscale".into(),
                        tool_name: "Tailscale".into(),
                        force_reinstall: false,
                        winget_missing: true,
                    }),
                );
            }
            assert_eq!(
                state.get_error_hint_primary_label().as_str(),
                "Get App Installer"
            );
            assert_eq!(
                state.get_error_hint_primary_action().as_str(),
                "open_app_installer"
            );

            // Dismiss callback clears everything
            logic.invoke_dismiss_error_hint();
            assert_eq!(state.get_error_hint().as_str(), "");
            assert_eq!(state.get_error_hint_primary_label().as_str(), "");
            assert_eq!(state.get_error_hint_secondary_label().as_str(), "");
            assert_eq!(state.get_error_hint_primary_action().as_str(), "");
            assert_eq!(state.get_error_hint_secondary_action().as_str(), "");
            assert_eq!(ctrl_rc.borrow().active_error_recovery, None);
        });
    }

    #[test]
    fn sync_update_ui_maps_capability_and_github_auth_independently() {
        use crate::state::{UpdateCapability, UpdateError, UpdateErrorKind, UpdateInfo};

        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            let state = ui.global::<AppState>();

            // 1. ManualDownloadOnly (missing signing key or sig asset)
            ctrl.update_info = Some(UpdateInfo {
                latest_version: "v0.9.8".into(),
                update_available: true,
                capability: UpdateCapability::ManualDownloadOnly {
                    reason: "This build has no embedded release signing key.".into(),
                },
                release_url: "https://github.com/skyzea1/cloudrig-slint/releases/tag/v0.9.8".into(),
                ..Default::default()
            });
            ctrl.sync_update_ui(&ui);
            assert_eq!(state.get_update_action_mode().as_str(), "manual");
            assert_eq!(
                state.get_update_manual_reason().as_str(),
                "This build has no embedded release signing key."
            );
            assert_eq!(state.get_github_auth_status().as_str(), "connected");
            assert_eq!(state.get_update_status_level().as_str(), "warn");
            assert!(!state.get_update_failed());

            // 2. VerifiedOneClickReady
            ctrl.update_info = Some(UpdateInfo {
                latest_version: "v0.9.8".into(),
                update_available: true,
                capability: UpdateCapability::VerifiedOneClickReady,
                asset_size: 10 * 1024 * 1024,
                ..Default::default()
            });
            ctrl.sync_update_ui(&ui);
            assert_eq!(state.get_update_action_mode().as_str(), "one-click");
            assert_eq!(state.get_update_manual_reason().as_str(), "");
            assert_eq!(state.get_github_auth_status().as_str(), "connected");
            assert_eq!(state.get_update_status_level().as_str(), "ok");

            // 3. RateLimited (unauthenticated HTTP 403) -> amber rate-limited, NOT auth-error
            ctrl.update_info = Some(UpdateInfo {
                error: Some(UpdateError::new(
                    UpdateErrorKind::RateLimited,
                    "Unauthenticated GitHub API rate limit reached.",
                )),
                ..Default::default()
            });
            ctrl.sync_update_ui(&ui);
            assert_eq!(state.get_update_action_mode().as_str(), "none");
            assert_eq!(state.get_github_auth_status().as_str(), "rate-limited");
            assert_eq!(state.get_update_status_level().as_str(), "warn");

            // 4. AuthInvalid -> auth-error
            ctrl.update_info = Some(UpdateInfo {
                error: Some(UpdateError::new(
                    UpdateErrorKind::AuthInvalid,
                    "GitHub token invalid or expired (HTTP 401).",
                )),
                ..Default::default()
            });
            ctrl.sync_update_ui(&ui);
            assert_eq!(state.get_github_auth_status().as_str(), "auth-error");
            assert_eq!(state.get_update_status_level().as_str(), "error");

            // 5. AuthForbidden -> auth-error
            ctrl.update_info = Some(UpdateInfo {
                error: Some(UpdateError::new(
                    UpdateErrorKind::AuthForbidden,
                    "GitHub token lacks permission (HTTP 403).",
                )),
                ..Default::default()
            });
            ctrl.sync_update_ui(&ui);
            assert_eq!(state.get_github_auth_status().as_str(), "auth-error");

            // 6. Network -> offline
            ctrl.update_info = Some(UpdateInfo {
                error: Some(UpdateError::new(
                    UpdateErrorKind::Network,
                    "Could not reach GitHub API.",
                )),
                ..Default::default()
            });
            ctrl.sync_update_ui(&ui);
            assert_eq!(state.get_github_auth_status().as_str(), "offline");

            // 7. Private repo hint -> token-needed
            ctrl.update_info = Some(UpdateInfo {
                private_hint: Some("Private repo — add a GitHub PAT.".into()),
                ..Default::default()
            });
            ctrl.sync_update_ui(&ui);
            assert_eq!(state.get_github_auth_status().as_str(), "token-needed");

            // 8. VerifyFailed -> update error without overwriting github-auth-status to auth-error
            ctrl.update_info = Some(UpdateInfo {
                error: Some(UpdateError::new(
                    UpdateErrorKind::VerifyFailed,
                    "Signature verification failed.",
                )),
                ..Default::default()
            });
            ctrl.sync_update_ui(&ui);
            assert_eq!(state.get_github_auth_status().as_str(), "connected");
            assert_eq!(state.get_update_status_level().as_str(), "error");
        });
    }

    #[test]
    fn update_applied_failure_emits_persistent_toast_and_preserves_github_auth_status() {
        use crate::state::{UpdateCapability, UpdateInfo};

        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            let state = ui.global::<AppState>();
            let (tx, rx) = mpsc::channel();
            ctrl.rx = Some(rx);

            // Seed connected verified 1-click state
            ctrl.update_info = Some(UpdateInfo {
                latest_version: "v0.9.8".into(),
                update_available: true,
                capability: UpdateCapability::VerifiedOneClickReady,
                ..Default::default()
            });
            ctrl.sync_update_ui(&ui);
            assert_eq!(state.get_github_auth_status().as_str(), "connected");
            assert_eq!(state.get_update_action_mode().as_str(), "one-click");

            // Simulate UpdateApplied failure
            let err_msg =
                "Update rejected: release v0.9.8 is missing SHA256SUMS.txt.sig.".to_string();
            tx.send(BackendEvent::UpdateApplied {
                ok: false,
                message: err_msg.clone(),
                error_kind: Some(crate::state::UpdateErrorKind::VerifyFailed),
                restart_exe: None,
            })
            .unwrap();
            ctrl.poll_events(&ui);

            assert!(!state.get_updating());
            assert!(state.get_toast_visible());
            assert!(!state.get_toast_ok());
            assert_eq!(state.get_toast_text().as_str(), err_msg);
            assert_eq!(state.get_update_status_level().as_str(), "error");
            assert_eq!(state.get_update_status_text().as_str(), err_msg);
            assert!(state.get_update_failed());
            assert_eq!(state.get_update_failure_text().as_str(), err_msg);
            assert!(!state.get_banner_ok());
            // GitHub Token pill must remain untouched ("connected", never overwritten to "auth-error")
            assert_eq!(state.get_github_auth_status().as_str(), "connected");

            // Also verify restart_or_rollback failure path via apply_update_failure_ui
            state.set_github_auth_status("rate-limited".into());
            let restart_err = "Failed to restart updated executable (rolled back).";
            ctrl.apply_update_failure_ui(&ui, restart_err);
            assert!(state.get_toast_visible());
            assert!(!state.get_toast_ok());
            assert_eq!(state.get_toast_text().as_str(), restart_err);
            assert_eq!(state.get_update_status_level().as_str(), "error");
            assert_eq!(state.get_update_status_text().as_str(), restart_err);
            assert!(state.get_update_failed());
            assert_eq!(state.get_update_failure_text().as_str(), restart_err);
            assert_eq!(state.get_github_auth_status().as_str(), "rate-limited");
        });
    }

    #[test]
    fn backend_checked_extraction_error_updates_banner_and_startup_log() {
        run_on_ui_thread(|| {
            let ui = AppWindow::new().expect("create AppWindow");
            let mut ctrl = AppController::new();
            let err_detail = "stage=create_dir path=C:\\Users\\test\\AppData\\Local\\CloudRig\\bin error=Access is denied.";

            ctrl.handle_backend_event(
                &ui,
                BackendEvent::BackendChecked {
                    available: false,
                    bin_path: "C:\\Users\\test\\AppData\\Local\\CloudRig\\bin".into(),
                    source: crate::state::BackendSource::Embedded,
                    extract_error: Some(err_detail.into()),
                    error: None,
                },
            );

            assert_eq!(
                ctrl.logs.entries.len(),
                1,
                "startup extraction error should append a log entry"
            );
            assert!(!ctrl.backend_ok);
            let state = ui.global::<AppState>();
            assert!(!state.get_backend_ok());
            assert!(!state.get_banner_ok());
            let banner = state.get_banner_text().to_string();
            assert!(
                banner.contains("stage=create_dir") && banner.contains("Access is denied."),
                "banner should include failing stage and OS error, got: {banner}"
            );
            assert!(
                banner.contains("%LOCALAPPDATA%\\CloudRig\\bin"),
                "banner should mention cache path for exclusions/permissions, got: {banner}"
            );

            let last_log = ctrl
                .logs
                .entries
                .back()
                .expect("expected startup error log entry");
            assert_eq!(last_log.level, "error");
            assert!(
                last_log.text.contains("backend=extract_failed")
                    && last_log.text.contains("source=embedded")
                    && last_log.text.contains("stage=create_dir")
                    && last_log.text.contains("Access is denied."),
                "startup log should include structured extraction error details, got: {}",
                last_log.text
            );
        });
    }

    #[test]
    fn update_setup_incomplete_requires_tailscale_auth_key_for_gcp_and_aws() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            ctrl.deps = vec![
                DepStatus {
                    name: "Moonlight".into(),
                    installed: true,
                    required_for: "all".into(),
                    ..Default::default()
                },
                DepStatus {
                    name: "Tailscale".into(),
                    installed: true,
                    required_for: "all".into(),
                    ..Default::default()
                },
            ];
            let state = ui.global::<AppState>();

            // GCP with credentials but no TAILSCALE_AUTH_KEY -> incomplete
            ctrl.provider = Provider::Gcp;
            ctrl.config.insert("GCP_PROJECT".into(), "demo-proj".into());
            ctrl.config
                .insert("GCP_CREDENTIALS_FILE".into(), "/tmp/sa.json".into());
            ctrl.update_setup_incomplete(&ui);
            assert!(state.get_setup_incomplete());

            // Adding TAILSCALE_AUTH_KEY -> complete
            ctrl.config
                .insert("TAILSCALE_AUTH_KEY".into(), "tskey-auth-123".into());
            ctrl.update_setup_incomplete(&ui);
            assert!(!state.get_setup_incomplete());

            // AWS with credentials (via status.exists) but empty TAILSCALE_AUTH_KEY -> incomplete
            ctrl.provider = Provider::Aws;
            ctrl.status.exists = true;
            ctrl.config
                .insert("TAILSCALE_AUTH_KEY".into(), "   ".into());
            ctrl.update_setup_incomplete(&ui);
            assert!(state.get_setup_incomplete());

            // AWS with credentials + TAILSCALE_AUTH_KEY -> complete
            ctrl.config
                .insert("TAILSCALE_AUTH_KEY".into(), "tskey-auth-456".into());
            ctrl.update_setup_incomplete(&ui);
            assert!(!state.get_setup_incomplete());
        });
    }

    #[test]
    fn credential_test_updates_inline_status_and_message() {
        run_on_ui_thread(|| {
            let (ui, mut ctrl) = setup_ui_and_controller();
            let state = ui.global::<AppState>();

            ctrl.testing_credentials = true;
            state.set_testing_credentials(true);

            ctrl.tx
                .send(BackendEvent::CredentialsTested {
                    provider: Provider::Gcp,
                    ok: true,
                    message: "GCP connection OK (project=demo)".into(),
                })
                .unwrap();
            ctrl.poll_events(&ui);

            assert!(!ctrl.testing_credentials);
            assert!(!state.get_testing_credentials());
            assert_eq!(state.get_cred_test_status().as_str(), "ok");
            assert_eq!(
                state.get_cred_test_message().as_str(),
                "GCP connection OK (project=demo)"
            );

            ctrl.tx
                .send(BackendEvent::CredentialsTested {
                    provider: Provider::Gcp,
                    ok: false,
                    message: "Invalid service account key".into(),
                })
                .unwrap();
            ctrl.poll_events(&ui);

            assert_eq!(state.get_cred_test_status().as_str(), "error");
            assert!(state
                .get_cred_test_message()
                .as_str()
                .contains("Invalid service account key"));
        });
    }

    #[test]
    fn start_and_play_preflight_blocks_on_failure_and_launches_on_pass() {
        run_on_ui_thread(|| {
            let (ui, mut ctrl) = setup_ui_and_controller();
            let state = ui.global::<AppState>();

            // Simulate pending Start & Play waiting on preflight
            ctrl.preflight_in_flight = true;
            state.set_preflight_running(true);
            ctrl.pending_start_and_play = Some((
                vec!["gcp".into(), "open".into()],
                "Start & Play (cloudrig-box)".into(),
            ));

            ctrl.tx
                .send(BackendEvent::PreflightCompleted {
                    provider: Provider::Gcp,
                    result: Ok(crate::state::PreflightReport {
                        provider: "gcp".into(),
                        ok: false,
                        checks: vec![crate::state::PreflightCheck {
                            id: "moonlight".into(),
                            label: "Moonlight Client".into(),
                            ok: false,
                            detail: "Moonlight client not found".into(),
                            hint: "Install Moonlight in Setup tab Step 1.".into(),
                        }],
                    }),
                })
                .unwrap();
            ctrl.poll_events(&ui);

            assert!(!ctrl.preflight_in_flight);
            assert!(!state.get_preflight_running());
            assert!(!ctrl.action_in_flight);
            assert!(!state.get_boot_wait_active());
            assert!(state
                .get_preflight_error()
                .as_str()
                .contains("Moonlight client not found"));

            // Now simulate preflight passing -> starts boot wait action
            ctrl.preflight_in_flight = true;
            state.set_preflight_running(true);
            ctrl.pending_start_and_play = Some((
                vec!["gcp".into(), "open".into()],
                "Start & Play (cloudrig-box)".into(),
            ));

            ctrl.tx
                .send(BackendEvent::PreflightCompleted {
                    provider: Provider::Gcp,
                    result: Ok(crate::state::PreflightReport {
                        provider: "gcp".into(),
                        ok: true,
                        checks: vec![],
                    }),
                })
                .unwrap();
            ctrl.poll_events(&ui);

            assert!(!ctrl.preflight_in_flight);
            assert!(!state.get_preflight_running());
            assert!(state.get_preflight_error().is_empty());
            assert!(ctrl.session_id.is_some());
            assert_eq!(ctrl.session_phase, SessionPhase::Booting);
            assert!(state.get_boot_wait_active());
        });
    }

    #[test]
    fn select_gcp_network_tier_saves_locally_without_cloud_refresh() {
        run_on_slint_thread(|ui| {
            let fake = FakeBackend::new();

            let ctrl = Rc::new(RefCell::new(new_test_controller()));
            ctrl.borrow_mut().provider = Provider::Gcp;
            AppController::bind_callbacks(&ui, &ctrl);
            fake.clear_log();

            ui.global::<AppLogic>().invoke_select_gcp_network_tier(1);

            assert_eq!(ui.global::<AppState>().get_gcp_network_tier_index(), 1);
            assert_eq!(
                ctrl.borrow()
                    .config
                    .get("GCP_NETWORK_TIER")
                    .map(String::as_str),
                Some("PREMIUM")
            );
            assert_eq!(ctrl.borrow().post_save_action, PostSaveAction::None);

            let _ = fake.wait_for_invocations(1, Duration::from_secs(10));
            let start = Instant::now();
            while start.elapsed() < Duration::from_secs(10) {
                ctrl.borrow_mut().poll_events(&ui);
                if ctrl.borrow().saving_config_count == 0 {
                    break;
                }
                std::thread::sleep(Duration::from_millis(15));
            }
            std::thread::sleep(Duration::from_millis(150));
            ctrl.borrow_mut().poll_events(&ui);

            let all_cmds = fake.invocations();
            assert_eq!(
                all_cmds,
                vec!["config set --json --stdin".to_string()],
                "select_gcp_network_tier must run only config set and zero cloud refreshes, got: {all_cmds:?}"
            );
            assert_eq!(
                ui.global::<AppState>().get_last_saved_section().as_str(),
                "machine"
            );
            assert!(
                !ctrl.borrow().config.contains_key("GCP_PROJECT"),
                "select_gcp_network_tier must not touch non-machine keys"
            );
        });
    }

    #[test]
    fn save_machine_settings_writes_local_keys_without_cloud_refresh() {
        run_on_slint_thread(|ui| {
            let fake = FakeBackend::new();

            let ctrl = Rc::new(RefCell::new(new_test_controller()));
            ctrl.borrow_mut().provider = Provider::Gcp;
            AppController::bind_callbacks(&ui, &ctrl);

            let state = ui.global::<AppState>();
            state.set_vm_os_mode_index(1);
            state.set_win_dd_image_url("https://example.com/win.vhd.gz".into());
            state.set_use_spot(false);
            state.set_gcp_disk_gb("90".into());
            state.set_gcp_games_disk_gb("250".into());
            state.set_gcp_disk_type_index(1);
            state.set_gcp_network_tier_index(1);
            state.set_gcp_project("unsaved-project".into());
            state.set_win_password("unsaved-pw".into());
            fake.clear_log();

            ui.global::<AppLogic>().invoke_save_machine_settings();

            assert_eq!(ctrl.borrow().post_save_action, PostSaveAction::None);
            let _ = fake.wait_for_invocations(1, Duration::from_secs(10));
            let start = Instant::now();
            while start.elapsed() < Duration::from_secs(10) {
                ctrl.borrow_mut().poll_events(&ui);
                if ctrl.borrow().saving_config_count == 0 {
                    break;
                }
                std::thread::sleep(Duration::from_millis(15));
            }
            std::thread::sleep(Duration::from_millis(150));
            ctrl.borrow_mut().poll_events(&ui);

            let all_cmds = fake.invocations();
            assert_eq!(
                all_cmds,
                vec!["config set --json --stdin".to_string()],
                "save_machine_settings (GCP) must run only config set and zero cloud refreshes, got: {all_cmds:?}"
            );
            assert_eq!(state.get_last_saved_section().as_str(), "machine");
            {
                let c = ctrl.borrow();
                assert_eq!(
                    c.config.get("VM_OS_MODE").map(String::as_str),
                    Some("windows")
                );
                assert_eq!(
                    c.config.get("WIN_DD_IMAGE_URL").map(String::as_str),
                    Some("https://example.com/win.vhd.gz")
                );
                assert_eq!(c.config.get("GCP_SPOT").map(String::as_str), Some("0"));
                assert_eq!(c.config.get("GCP_DISK_GB").map(String::as_str), Some("90"));
                assert_eq!(
                    c.config.get("GCP_GAMES_DISK_GB").map(String::as_str),
                    Some("250")
                );
                assert_eq!(
                    c.config.get("GCP_DISK_TYPE").map(String::as_str),
                    Some("pd-ssd")
                );
                assert_eq!(
                    c.config.get("GCP_NETWORK_TIER").map(String::as_str),
                    Some("PREMIUM")
                );
                assert!(c.config.contains_key("GCP_GPU_COUNT"));
                assert!(!c.config.contains_key("GCP_PROJECT"));
                assert!(!c.config.contains_key("WIN_PASSWORD"));
                assert!(!c.config.contains_key("AWS_DISK_GB"));
            }

            // Switch to AWS and verify only AWS local machine keys are written without refresh
            ctrl.borrow_mut().provider = Provider::Aws;
            state.set_aws_disk_gb("140".into());
            state.set_aws_games_disk_gb("320".into());
            state.set_aws_disk_type_index(2);
            state.set_aws_instance_name("unsaved-aws-box".into());
            state.set_use_spot(true);
            fake.clear_log();

            ui.global::<AppLogic>().invoke_save_machine_settings();

            let _ = fake.wait_for_invocations(1, Duration::from_secs(10));
            let start = Instant::now();
            while start.elapsed() < Duration::from_secs(10) {
                ctrl.borrow_mut().poll_events(&ui);
                if ctrl.borrow().saving_config_count == 0 {
                    break;
                }
                std::thread::sleep(Duration::from_millis(15));
            }
            std::thread::sleep(Duration::from_millis(150));
            ctrl.borrow_mut().poll_events(&ui);

            let all_aws_cmds = fake.invocations();
            assert_eq!(
                all_aws_cmds,
                vec!["config set --json --stdin".to_string()],
                "save_machine_settings (AWS) must run only config set and zero cloud refreshes, got: {all_aws_cmds:?}"
            );
            let c = ctrl.borrow();
            assert_eq!(c.config.get("AWS_SPOT").map(String::as_str), Some("1"));
            assert_eq!(c.config.get("AWS_DISK_GB").map(String::as_str), Some("140"));
            assert_eq!(
                c.config.get("AWS_GAMES_DISK_GB").map(String::as_str),
                Some("320")
            );
            assert_eq!(
                c.config.get("AWS_DISK_TYPE").map(String::as_str),
                Some("io2")
            );
            assert!(!c.config.contains_key("AWS_INSTANCE_NAME"));
        });
    }

    #[test]
    fn machine_settings_saved_reconciles_dirty_flags_preserving_config_tab_edits() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            ctrl.provider = Provider::Gcp;
            ctrl.push_config_to_ui(&ui);

            let state = ui.global::<AppState>();
            // Edit only machine-local fields -> marks gcp_dirty and windows_dirty
            state.set_gcp_disk_gb("110".into());
            state.set_gcp_dirty(true);
            state.set_win_dd_image_url("https://example.com/win.vhd.gz".into());
            state.set_windows_dirty(true);

            // Detach backend channel so we deliver SettingsSaved deterministically
            let (tx, rx) = mpsc::channel();
            ctrl.save_machine_settings(&ui);
            ctrl.rx = Some(rx);

            tx.send(BackendEvent::SettingsSaved {
                section: "machine".into(),
                ok: true,
                message: "Machine settings saved to .env".into(),
                detail: "Saved".into(),
                refresh_cloud: false,
            })
            .unwrap();
            ctrl.poll_events(&ui);

            assert!(
                !state.get_gcp_dirty(),
                "gcp_dirty should clear when only machine GCP fields changed"
            );
            assert!(
                !state.get_windows_dirty(),
                "windows_dirty should clear when only WIN_DD_IMAGE_URL changed"
            );

            // Now add unsaved ConfigTab edits alongside machine edits
            state.set_gcp_project("unsaved-project".into());
            state.set_gcp_disk_gb("120".into());
            state.set_gcp_dirty(true);
            state.set_win_password("unsaved-password".into());
            state.set_windows_dirty(true);

            let (tx2, rx2) = mpsc::channel();
            ctrl.save_machine_settings(&ui);
            ctrl.rx = Some(rx2);

            tx2.send(BackendEvent::SettingsSaved {
                section: "machine".into(),
                ok: true,
                message: "Machine settings saved to .env".into(),
                detail: "Saved".into(),
                refresh_cloud: false,
            })
            .unwrap();
            ctrl.poll_events(&ui);

            assert!(
                state.get_gcp_dirty(),
                "gcp_dirty must stay true when ConfigTab GCP_PROJECT edit is unsaved"
            );
            assert!(
                state.get_windows_dirty(),
                "windows_dirty must stay true when ConfigTab WIN_PASSWORD edit is unsaved"
            );

            // Single-key machine save (e.g. network tier) must not clear gcp_dirty if gcp_disk_gb is still unsaved
            state.set_gcp_project("".into());
            state.set_gcp_disk_gb("150".into());
            state.set_gcp_dirty(true);

            let (tx3, rx3) = mpsc::channel();
            ctrl.rx = Some(rx3);
            ctrl.saving_config_count = 1;
            tx3.send(BackendEvent::SettingsSaved {
                section: "machine".into(),
                ok: true,
                message: "GCP Network Tier saved to .env".into(),
                detail: "Saved".into(),
                refresh_cloud: false,
            })
            .unwrap();
            ctrl.poll_events(&ui);

            assert!(
                state.get_gcp_dirty(),
                "gcp_dirty must stay true when gcp_disk_gb still differs from saved config"
            );

            // AWS machine save clears aws_dirty when only AWS disk fields changed, preserves when AWS_INSTANCE_NAME differs
            ctrl.provider = Provider::Aws;
            state.set_aws_disk_gb("160".into());
            state.set_aws_games_disk_gb("220".into());
            state.set_aws_dirty(true);

            let (tx4, rx4) = mpsc::channel();
            ctrl.save_machine_settings(&ui);
            ctrl.rx = Some(rx4);

            tx4.send(BackendEvent::SettingsSaved {
                section: "machine".into(),
                ok: true,
                message: "Machine settings saved to .env".into(),
                detail: "Saved".into(),
                refresh_cloud: false,
            })
            .unwrap();
            ctrl.poll_events(&ui);

            assert!(
                !state.get_aws_dirty(),
                "aws_dirty should clear when only AWS machine disk fields changed"
            );

            state.set_aws_instance_name("unsaved-aws-instance".into());
            state.set_aws_dirty(true);
            let (tx5, rx5) = mpsc::channel();
            ctrl.save_machine_settings(&ui);
            ctrl.rx = Some(rx5);

            tx5.send(BackendEvent::SettingsSaved {
                section: "machine".into(),
                ok: true,
                message: "Machine settings saved to .env".into(),
                detail: "Saved".into(),
                refresh_cloud: false,
            })
            .unwrap();
            ctrl.poll_events(&ui);

            assert!(
                state.get_aws_dirty(),
                "aws_dirty must stay true when ConfigTab AWS_INSTANCE_NAME edit is unsaved"
            );
        });
    }

    #[test]
    fn bootstrap_loaded_failed_sets_error_banner_toast_and_warn_log() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            let state = ui.global::<AppState>();
            let (tx, rx) = mpsc::channel();
            ctrl.rx = Some(rx);

            let raw = include_str!("../../testdata/fixtures/bootstrap_status_failed.json");
            let bs: BootstrapStatus =
                serde_json::from_str(raw).expect("bootstrap_status_failed.json should deserialize");

            state.set_checking_bootstrap(true);
            state.set_bootstrap_ready(true);
            tx.send(BackendEvent::BootstrapLoaded(bs)).unwrap();
            ctrl.poll_events(&ui);

            assert!(!state.get_checking_bootstrap());
            assert!(!state.get_bootstrap_ready());
            assert!(!state.get_banner_ok());
            assert!(
                state.get_banner_text().as_str().contains("failed"),
                "expected failure banner, got: {}",
                state.get_banner_text()
            );
            assert!(
                state
                    .get_banner_text()
                    .as_str()
                    .contains("2 recent console line(s)"),
                "expected line count in banner, got: {}",
                state.get_banner_text()
            );
            assert!(state.get_toast_visible());
            assert!(!state.get_toast_ok());
            assert!(
                state.get_toast_text().as_str().contains("failed"),
                "expected failure toast, got: {}",
                state.get_toast_text()
            );
            assert!(
                ctrl.logs.entries.iter().any(|entry| {
                    (entry.level.as_str() == "error" || entry.level.as_str() == "warn")
                        && (entry.text.as_str().contains("[ERROR] [UI]")
                            || entry.text.as_str().contains("[WARN] [UI]"))
                        && entry.text.as_str().contains("failed")
                }),
                "expected [WARN] [UI] log entry"
            );

            // Even if ready and failed are both true, failed must win.
            tx.send(BackendEvent::BootstrapLoaded(BootstrapStatus {
                ready: true,
                failed: true,
                last_lines: vec!["boom".into()],
                ..Default::default()
            }))
            .unwrap();
            ctrl.poll_events(&ui);
            assert!(!state.get_bootstrap_ready());
            assert!(!state.get_banner_ok());

            // Non-failed ready bootstrap sets bootstrap_ready=true and banner_ok=true.
            tx.send(BackendEvent::BootstrapLoaded(BootstrapStatus {
                ready: true,
                failed: false,
                last_lines: vec!["[cloudrig] Bootstrap complete".into()],
                ..Default::default()
            }))
            .unwrap();
            ctrl.poll_events(&ui);
            assert!(state.get_bootstrap_ready());
            assert!(state.get_banner_ok());
        });
    }

    #[test]
    fn map_quota_row_preserves_gcp_scope_and_falls_back_to_aws_code() {
        let gcp_raw = include_str!("../../testdata/fixtures/gcp_quota_report.json");
        let gcp_rep: QuotaReport =
            serde_json::from_str(gcp_raw).expect("gcp_quota_report.json should deserialize");
        let gcp_rows: Vec<QuotaRow> = gcp_rep.quotas.iter().map(map_quota_row).collect();
        assert_eq!(gcp_rows.len(), 2);
        assert_eq!(gcp_rows[0].label.as_str(), "GPUS_ALL_REGIONS");
        assert_eq!(gcp_rows[0].scope.as_str(), "global");
        assert_eq!(gcp_rows[1].label.as_str(), "PREEMPTIBLE_NVIDIA_T4_GPUS");
        assert_eq!(gcp_rows[1].scope.as_str(), "asia-southeast1");

        let aws_raw = include_str!("../../testdata/fixtures/aws_quota_report.json");
        let aws_rep: QuotaReport =
            serde_json::from_str(aws_raw).expect("aws_quota_report.json should deserialize");
        let aws_rows: Vec<QuotaRow> = aws_rep.quotas.iter().map(map_quota_row).collect();
        assert_eq!(aws_rows.len(), 2);
        assert_eq!(
            aws_rows[0].label.as_str(),
            "All G and VT Spot Instance Requests"
        );
        assert_eq!(aws_rows[0].scope.as_str(), "L-3819A6DF");
        assert_eq!(aws_rows[0].limit_text.as_str(), "4 vCPU");
        assert!(aws_rows[0].ok);
        assert_eq!(
            aws_rows[1].label.as_str(),
            "Running On-Demand G and VT instances"
        );
        assert_eq!(aws_rows[1].scope.as_str(), "L-DB2E81BA");
        assert_eq!(aws_rows[1].limit_text.as_str(), "0 vCPU");
        assert!(!aws_rows[1].ok);
    }

    #[test]
    fn build_active_vm_rows_maps_gcp_and_aws_providers() {
        let mut ctrl = new_test_controller();
        ctrl.provider = Provider::Gcp;
        ctrl.selected_vm_name = Some("rig-2".into());
        let gcp_vms = vec![
            CloudVmInfo {
                name: "rig-1".into(),
                zone: "asia-southeast1-a".into(),
                status: "running".into(),
                machine_type: "n1-standard-4".into(),
                gpu_type: "nvidia-tesla-t4".into(),
                external_ip: "34.1.2.3".into(),
                spot: true,
                ..Default::default()
            },
            CloudVmInfo {
                name: "rig-2".into(),
                zone: "asia-southeast1-b".into(),
                status: "TERMINATED".into(),
                machine_type: "g2-standard-4".into(),
                spot: false,
                ..Default::default()
            },
        ];
        let (running, sel_idx, opts, rows) = ctrl.build_active_vm_rows(&gcp_vms, "n1-standard-4");
        assert_eq!((running, sel_idx), (1, 2));
        assert_eq!(opts.len(), 3);
        assert_eq!(opts[0].as_str(), "Configured VM (n1-standard-4)");
        assert_eq!(opts[1].as_str(), "rig-1 (n1-standard-4 · RUNNING)");
        assert_eq!(rows[0].location.as_str(), "asia-southeast1-a");
        assert_eq!(rows[0].instance_id.as_str(), "");
        assert_eq!(
            rows[0].machine_type.as_str(),
            "n1-standard-4 · nvidia-tesla-t4"
        );
        assert!(
            rows[0].running && !rows[0].selected && rows[0].hourly_rate.as_str().ends_with(" Spot")
        );
        assert_eq!(rows[1].machine_type.as_str(), "g2-standard-4");
        assert!(
            !rows[1].running
                && rows[1].selected
                && rows[1].hourly_rate.as_str().ends_with(" On-Demand")
        );

        ctrl.provider = Provider::Aws;
        ctrl.selected_vm_name = Some("aws-rig".into());
        ctrl.config.insert("AWS_REGION".into(), "us-west-2".into());
        let aws_vms = vec![CloudVmInfo {
            name: "aws-rig".into(),
            instance_id: "i-0abc123".into(),
            status: "running".into(),
            machine_type: "g4dn.xlarge".into(),
            gpu_type: "ignored-on-aws".into(),
            external_ip: "54.1.2.3".into(),
            spot: true,
            ..Default::default()
        }];
        let (running, sel_idx, opts, rows) = ctrl.build_active_vm_rows(&aws_vms, "g4dn.xlarge");
        assert_eq!((running, sel_idx), (1, 1));
        assert_eq!(opts[1].as_str(), "aws-rig (g4dn.xlarge · RUNNING)");
        assert_eq!(rows[0].location.as_str(), "us-west-2");
        assert_eq!(rows[0].instance_id.as_str(), "i-0abc123");
        assert_eq!(rows[0].machine_type.as_str(), "g4dn.xlarge");
        assert!(rows[0].running && rows[0].selected);

        ctrl.config.remove("AWS_REGION");
        let (_, _, _, fallback_rows) = ctrl.build_active_vm_rows(&aws_vms, "g4dn.xlarge");
        assert_eq!(fallback_rows[0].location.as_str(), "ap-southeast-1");
    }

    #[test]
    fn backend_checked_defers_probes_and_config_loaded_restores_aws_provider() {
        run_on_slint_thread(|ui| {
            let mut ctrl = AppController::new();
            let state = ui.global::<AppState>();

            let (tx, rx) = mpsc::channel();
            ctrl.rx = Some(rx);
            tx.send(BackendEvent::BackendChecked {
                available: true,
                bin_path: "/tmp/cloudrig".into(),
                source: crate::state::BackendSource::PathLookup,
                extract_error: None,
                error: None,
            })
            .unwrap();
            ctrl.poll_events(&ui);

            // BackendChecked must NOT fire GCP status or discovery probes before ConfigLoaded
            assert!(ctrl.backend_ok);
            assert!(!ctrl.config_loaded);
            assert_eq!(ctrl.status_in_flight_gen, [None, None]);
            assert_eq!(ctrl.provider_generation, 1);

            // First ConfigLoaded with CLOUD_PROVIDER=aws restores AWS mode and clears setup_incomplete
            ctrl.deps = vec![
                DepStatus {
                    name: "Moonlight".into(),
                    installed: true,
                    required_for: "all".into(),
                    ..Default::default()
                },
                DepStatus {
                    name: "Tailscale".into(),
                    installed: true,
                    required_for: "all".into(),
                    ..Default::default()
                },
            ];
            let mut incoming = BTreeMap::new();
            incoming.insert("CLOUD_PROVIDER".into(), "AWS".into());
            incoming.insert("AWS_ACCESS_KEY_ID".into(), "AKIA_TEST_KEY".into());
            incoming.insert("AWS_SECRET_ACCESS_KEY".into(), "secret_test_key".into());
            incoming.insert("TAILSCALE_AUTH_KEY".into(), "tskey-auth-test".into());
            tx.send(BackendEvent::ConfigLoaded(incoming)).unwrap();
            ctrl.poll_events(&ui);

            assert!(ctrl.config_loaded);
            assert_eq!(ctrl.provider, Provider::Aws);
            assert_eq!(state.get_provider_index(), Provider::Aws.to_index());
            assert_eq!(state.get_provider_short().as_str(), "AWS");
            assert!(!state.get_setup_incomplete());
            // GCP probe slot remains untouched; AWS status probe was fired once
            assert_eq!(ctrl.status_in_flight_gen[0], None);
            assert_eq!(
                ctrl.status_in_flight_gen[1],
                Some((ctrl.provider_generation, ctrl.target_generation))
            );
        });
    }

    #[test]
    fn select_provider_persists_cloud_provider_and_refreshes_after_save() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            let state = ui.global::<AppState>();

            let (tx, rx) = mpsc::channel();
            ctrl.rx = Some(rx);

            ctrl.select_provider(&ui, Provider::Aws);

            assert_eq!(ctrl.provider, Provider::Aws);
            assert_eq!(
                ctrl.config.get("CLOUD_PROVIDER").map(String::as_str),
                Some("aws")
            );
            assert_eq!(state.get_provider_index(), Provider::Aws.to_index());
            assert_eq!(state.get_provider_short().as_str(), "AWS");
            // save_entries was invoked and direct refresh_all was deferred until SettingsSaved
            assert_eq!(ctrl.saving_config_count, 1);
            assert_eq!(ctrl.status_in_flight_gen[1], None);

            // Mark an unrelated section dirty before SettingsSaved completes
            state.set_streaming_dirty(true);

            tx.send(BackendEvent::SettingsSaved {
                section: "provider".into(),
                ok: true,
                message: "Cloud Provider saved to .env".into(),
                detail: "Saved 1 key(s) [CLOUD_PROVIDER=aws]".into(),
                refresh_cloud: true,
            })
            .unwrap();
            ctrl.poll_events(&ui);

            assert_eq!(ctrl.saving_config_count, 0);
            assert!(state.get_streaming_dirty());
            assert_eq!(
                ctrl.status_in_flight_gen[1],
                Some((ctrl.provider_generation, ctrl.target_generation))
            );
        });
    }

    #[test]
    fn merge_config_respecting_dirty_preserves_aws_games_disk_gb_when_aws_dirty() {
        let mut current = BTreeMap::new();
        current.insert("AWS_GAMES_DISK_GB".into(), "250".into());
        current.insert("AWS_DISK_GB".into(), "120".into());
        current.insert("GCP_DISK_GB".into(), "60".into());

        let mut incoming = BTreeMap::new();
        incoming.insert("AWS_GAMES_DISK_GB".into(), "100".into());
        incoming.insert("AWS_DISK_GB".into(), "80".into());
        incoming.insert("GCP_DISK_GB".into(), "90".into());

        let dirty = DirtySections {
            aws: true,
            ..Default::default()
        };
        AppController::merge_config_respecting_dirty(&mut current, incoming, dirty);

        assert_eq!(
            current.get("AWS_GAMES_DISK_GB").map(String::as_str),
            Some("250")
        );
        assert_eq!(current.get("AWS_DISK_GB").map(String::as_str), Some("120"));
        assert_eq!(current.get("GCP_DISK_GB").map(String::as_str), Some("90"));
    }

    #[test]
    fn sunshine_credentials_hydrate_and_respect_streaming_dirty() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            ctrl.config
                .insert("SUNSHINE_USER".into(), "custom-user".into());
            ctrl.config
                .insert("SUNSHINE_PASS".into(), "GenSunPass#2026!".into());
            ctrl.config
                .insert("WIN_PASSWORD".into(), "GenWinPass#2026!".into());

            ctrl.push_config_to_ui(&ui);
            let state = ui.global::<AppState>();
            assert_eq!(state.get_sunshine_user().as_str(), "custom-user");
            assert_eq!(state.get_sunshine_pass().as_str(), "GenSunPass#2026!");
            assert_eq!(state.get_win_password().as_str(), "GenWinPass#2026!");

            // Dirty streaming section must not be clobbered on background refresh
            state.set_sunshine_user("edited-user".into());
            state.set_sunshine_pass("EditedPass!99".into());
            state.set_streaming_dirty(true);
            ctrl.push_config_to_ui(&ui);
            assert_eq!(state.get_sunshine_user().as_str(), "edited-user");
            assert_eq!(state.get_sunshine_pass().as_str(), "EditedPass!99");

            let serialized = settings::serialize_streaming_settings(
                &AppController::streaming_settings_from_state(&state),
            );
            assert!(serialized.contains(&("SUNSHINE_USER".into(), "edited-user".into())));
            assert!(serialized.contains(&("SUNSHINE_PASS".into(), "EditedPass!99".into())));
        });
    }

    #[test]
    fn remote_access_guards_block_public_ips_and_linux_rdp_without_leaking_secrets() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            let state = ui.global::<AppState>();

            // Linux mode blocks RDP
            state.set_vm_os_mode_index(0);
            state.set_vm_tailscale_ip("100.64.0.10".into());
            ctrl.open_vm_rdp(&ui);
            assert!(!state.get_banner_ok());
            assert!(state
                .get_banner_text()
                .as_str()
                .contains("only available for Windows"));

            // Public IP only blocks Sunshine Web UI with an actionable message
            state.set_vm_os_mode_index(1);
            state.set_vm_tailscale_ip(SharedString::default());
            state.set_vm_public_ip("34.126.1.5".into());
            ctrl.open_sunshine_ui(&ui);
            assert!(!state.get_banner_ok());
            assert!(state.get_banner_text().as_str().contains("Tailscale"));

            // Password copy never leaks the secret in banner, toast, or UI logs
            let secret = "UltraSecretPass#998877";
            state.set_sunshine_pass(secret.into());
            ctrl.copy_sunshine_password(&ui);
            assert!(!state.get_banner_text().as_str().contains(secret));
            assert!(!state.get_toast_text().as_str().contains(secret));
            for entry in &ctrl.logs.entries {
                assert!(
                    !entry.text.contains(secret),
                    "log leaked secret: {}",
                    entry.text
                );
            }
        });
    }

    #[test]
    fn own_pc_status_updates_online_offline_and_waking_pills() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            let state = ui.global::<AppState>();
            state.set_own_host("192.168.1.50".into());
            state.set_own_mac("AA:BB:CC:DD:EE:FF".into());
            ctrl.config.insert("OWN_HOST".into(), "192.168.1.50".into());

            let (tx, rx) = mpsc::channel();
            ctrl.rx = Some(rx);

            // OwnStatusLoaded ONLINE
            tx.send(BackendEvent::OwnStatusLoaded(OwnStatus {
                host: "192.168.1.50".into(),
                resolved_ip: "192.168.1.50".into(),
                via: "direct".into(),
                transport: "LAN".into(),
                reachable: true,
                sunshine_ready: true,
                status: "ONLINE".into(),
                mac: "AA:BB:CC:DD:EE:FF".into(),
                mac_configured: true,
            }))
            .unwrap();
            ctrl.poll_events(&ui);

            assert_eq!(state.get_own_status().as_str(), "ONLINE");
            assert_eq!(state.get_own_resolved_ip().as_str(), "192.168.1.50");
            assert_eq!(state.get_own_transport().as_str(), "LAN");
            assert!(state.get_own_reachable());

            // OwnStatusLoaded OFFLINE
            tx.send(BackendEvent::OwnStatusLoaded(OwnStatus {
                host: "192.168.1.50".into(),
                resolved_ip: "192.168.1.50".into(),
                via: "direct".into(),
                transport: "LAN".into(),
                reachable: false,
                sunshine_ready: false,
                status: "OFFLINE".into(),
                mac: "AA:BB:CC:DD:EE:FF".into(),
                mac_configured: true,
            }))
            .unwrap();
            ctrl.poll_events(&ui);

            assert_eq!(state.get_own_status().as_str(), "OFFLINE");
            assert!(!state.get_own_reachable());

            // StageEvent own-wol transitions to WAKING, then own-sunshine-probe ok transitions to ONLINE
            let action_id = ctrl.begin_action();
            tx.send(BackendEvent::StageEvent {
                action_id,
                id: "own-wol".into(),
                state: "running".into(),
                text: "Sending Wake-on-LAN magic packet...".into(),
            })
            .unwrap();
            ctrl.poll_events(&ui);
            assert_eq!(state.get_own_status().as_str(), "WAKING");

            tx.send(BackendEvent::StageEvent {
                action_id,
                id: "own-sunshine-probe".into(),
                state: "ok".into(),
                text: "Sunshine is online on 192.168.1.50:47989 (LAN)".into(),
            })
            .unwrap();
            ctrl.poll_events(&ui);
            assert_eq!(state.get_own_status().as_str(), "ONLINE");
            assert!(state.get_own_reachable());
        });
    }

    #[test]
    fn own_pc_mac_validation_blocks_invalid_save_and_allows_valid() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            let state = ui.global::<AppState>();

            state.set_own_host("192.168.1.50".into());
            state.set_own_mac("not-a-valid-mac".into());
            ctrl.save_all_settings_with_refresh(&ui, false);

            assert_eq!(ctrl.saving_config_count, 0);
            assert!(
                state
                    .get_own_mac_error()
                    .as_str()
                    .contains("AA:BB:CC:DD:EE:FF"),
                "expected actionable MAC format error, got {:?}",
                state.get_own_mac_error()
            );
            assert!(!state.get_banner_ok());

            // Valid MAC clears error and starts save
            state.set_own_mac("AA:BB:CC:DD:EE:FF".into());
            ctrl.save_all_settings_with_refresh(&ui, false);
            assert_eq!(state.get_own_mac_error().as_str(), "");
            assert_eq!(ctrl.saving_config_count, 1);
        });
    }

    #[test]
    fn pair_own_pc_validates_four_digit_pin_and_starts_action() {
        run_on_slint_thread(|ui| {
            let ctrl_rc = Rc::new(RefCell::new(new_test_controller()));
            AppController::bind_callbacks(&ui, &ctrl_rc);
            let state = ui.global::<AppState>();
            let logic = ui.global::<AppLogic>();

            state.set_own_host("192.168.1.50".into());

            // Non-4-digit PIN is rejected without starting backend action
            logic.invoke_pair_own_pc("12ab".into());
            assert!(!ctrl_rc.borrow().action_in_flight);
            assert!(!state.get_banner_ok());

            // Valid 4-digit PIN starts `own pair <pin>` action
            logic.invoke_pair_own_pc("4321".into());
            assert!(ctrl_rc.borrow().action_in_flight);
            assert_eq!(state.get_banner_text().as_str(), "Running Pair Own PC...");
        });
    }

    #[test]
    fn deps_error_exits_loading_state_and_recheck_recovers() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            let (tx, rx) = mpsc::channel();
            ctrl.rx = Some(rx);
            let state = ui.global::<AppState>();

            assert!(state.get_deps_loading());
            tx.send(BackendEvent::DepsError(
                "cloudrig deps exited with status 1".into(),
            ))
            .unwrap();
            ctrl.poll_events(&ui);

            assert!(!state.get_deps_loading());
            assert_eq!(
                state.get_deps_error().as_str(),
                "cloudrig deps exited with status 1"
            );
            assert_eq!(state.get_deps_status_text().as_str(), "Check Failed");

            tx.send(BackendEvent::DepsLoaded(vec![])).unwrap();
            ctrl.poll_events(&ui);
            assert!(!state.get_deps_loading());
            assert!(state.get_deps_error().is_empty());
        });
    }

    #[test]
    fn gcp_credentials_json_validator_checks_required_fields() {
        assert!(validation::validate_gcp_credentials_json("not json").is_err());
        assert!(
            validation::validate_gcp_credentials_json(r#"{"type":"authorized_user"}"#).is_err()
        );
        assert!(validation::validate_gcp_credentials_json(
            r#"{"type":"service_account","project_id":"p"}"#
        )
        .is_err());
        let ok = validation::validate_gcp_credentials_json(
            r#"{"type":"service_account","project_id":"demo-proj","client_email":"sa@demo.iam.gserviceaccount.com","private_key":"-----BEGIN PRIVATE KEY-----
X
-----END PRIVATE KEY-----"}"#,
        )
        .expect("valid service account JSON");
        assert_eq!(ok.project_id, "demo-proj");
    }

    #[test]
    fn valid_pair_pin_requires_four_ascii_digits() {
        assert!(is_valid_pair_pin("0000"));
        assert!(is_valid_pair_pin("1234"));
        assert!(is_valid_pair_pin(" 9876 "));

        assert!(!is_valid_pair_pin(""));
        assert!(!is_valid_pair_pin("123"));
        assert!(!is_valid_pair_pin("12345"));
        assert!(!is_valid_pair_pin("abcd"));
        assert!(!is_valid_pair_pin("12a4"));
        assert!(!is_valid_pair_pin("12 4"));
        // 4 UTF-8 bytes, non-ASCII characters
        assert!(!is_valid_pair_pin("éé"));
        assert!(!is_valid_pair_pin("１2"));
    }

    #[test]
    fn validate_disk_resize_input_blocks_shrink_and_invalid_values() {
        assert!(validate_disk_resize_input("", 100).is_err());
        assert!(validate_disk_resize_input("abc", 100).is_err());
        assert!(validate_disk_resize_input("0", 100).is_err());
        assert!(validate_disk_resize_input("-50", 100).is_err());
        assert!(validate_disk_resize_input("100", 100).is_err());
        assert!(validate_disk_resize_input("99", 100).is_err());
        assert_eq!(validate_disk_resize_input("101", 100), Ok(101));
        assert_eq!(validate_disk_resize_input(" 250 ", 100), Ok(250));
    }

    #[test]
    fn gcp_snapshot_create_targets_selected_non_default_vm() {
        run_on_slint_thread(|ui| {
            let mut ctrl = AppController::new();
            ctrl.provider = Provider::Gcp;
            ctrl.config
                .insert("GCP_INSTANCE_NAME".into(), "default-vm".into());
            ctrl.config
                .insert("GCP_ZONE".into(), "us-central1-a".into());
            ctrl.gcp_disc = Some(GcpDiscovery {
                instances: vec![
                    CloudVmInfo {
                        name: "default-vm".into(),
                        zone: "us-central1-a".into(),
                        status: "TERMINATED".into(),
                        machine_type: "g2-standard-4".into(),
                        ..Default::default()
                    },
                    CloudVmInfo {
                        name: "games-rig-2".into(),
                        zone: "asia-southeast1-b".into(),
                        status: "RUNNING".into(),
                        machine_type: "g2-standard-8".into(),
                        ..Default::default()
                    },
                ],
                ..Default::default()
            });
            ctrl.selected_vm_name = Some("games-rig-2".into());

            let args = ctrl.build_gcp_snapshot_create_args(None, None);
            assert_eq!(
                args,
                vec![
                    "gcp",
                    "snapshot",
                    "create",
                    "--name",
                    "games-rig-2",
                    "--zone",
                    "asia-southeast1-b",
                ]
            );

            // Explicit disk row snapshot passes --disk and --zone
            let (disk_args, label) =
                ctrl.build_snapshot_disk_args("games-rig-2-games", "asia-southeast1-b");
            assert_eq!(label, "Create GCP Disk Snapshot");
            assert_eq!(
                disk_args,
                vec![
                    "gcp",
                    "snapshot",
                    "create",
                    "--disk",
                    "games-rig-2-games",
                    "--zone",
                    "asia-southeast1-b",
                ]
            );

            // Switching to AWS builds aws snapshot create <vol-id>
            ctrl.provider = Provider::Aws;
            let (aws_args, aws_label) =
                ctrl.build_snapshot_disk_args("vol-0123456789abcdef0", "ap-southeast-1a");
            assert_eq!(aws_label, "Create AWS EBS Snapshot");
            assert_eq!(
                aws_args,
                vec!["aws", "snapshot", "create", "vol-0123456789abcdef0"]
            );

            // Keep ui referenced so closure signature stays consistent
            let _ = ui.global::<AppState>().get_provider_index();
        });
    }

    #[test]
    fn sync_storage_and_inventory_models_mark_deletable_resources_safely() {
        run_on_slint_thread(|ui| {
            let mut ctrl = AppController::new();
            ctrl.provider = Provider::Gcp;
            ctrl.gcp_disc = Some(GcpDiscovery {
                disks: vec![
                    crate::state::GcpDiskInfo {
                        name: "rig-boot".into(),
                        zone: "asia-southeast1-b".into(),
                        size_gb: "60".into(),
                        r#type: "pd-balanced".into(),
                        status: "READY".into(),
                        in_use: true,
                        attached_to: String::new(),
                    },
                    crate::state::GcpDiskInfo {
                        name: "old-games".into(),
                        zone: "asia-southeast1-b".into(),
                        size_gb: "200".into(),
                        r#type: "pd-ssd".into(),
                        status: "READY".into(),
                        in_use: false,
                        attached_to: String::new(),
                    },
                ],
                snapshots: vec![SnapshotInfo {
                    name: "old-games-20260601".into(),
                    status: "READY".into(),
                    disk_size_gb: "200".into(),
                    storage_mb: 2048,
                    created_at: "2026-06-01T00:00:00Z".into(),
                    source_disk: "old-games".into(),
                }],
                firewalls: vec![crate::state::FirewallInfo {
                    name: "cloudrig-fw".into(),
                    network: "default".into(),
                    ports: "47989".into(),
                }],
                ..Default::default()
            });
            ctrl.sync_multi_vm_and_inventory(&ui);
            ctrl.sync_storage_models(&ui);

            let state = ui.global::<AppState>();
            let disks = state.get_disk_rows();
            assert_eq!(disks.row_count(), 2);
            let d0 = disks.row_data(0).unwrap();
            assert_eq!(d0.name.as_str(), "rig-boot");
            assert!(d0.in_use);
            assert!(!d0.can_delete);
            let d1 = disks.row_data(1).unwrap();
            assert_eq!(d1.name.as_str(), "old-games");
            assert_eq!(d1.size_gb, 200);
            assert!(!d1.in_use);
            assert!(d1.can_delete);

            let snaps = state.get_snapshot_rows();
            assert_eq!(snaps.row_count(), 1);
            let s0 = snaps.row_data(0).unwrap();
            assert_eq!(s0.name.as_str(), "old-games-20260601");
            assert_eq!(s0.disk_size_gb, 200);
            assert_eq!(s0.storage_size_text.as_str(), "2.0 GB");

            let inv = state.get_resource_inventory();
            assert_eq!(inv.row_count(), 4);
            assert!(!inv.row_data(0).unwrap().can_delete); // attached Disk
            assert!(inv.row_data(1).unwrap().can_delete); // unattached Disk
            assert!(inv.row_data(2).unwrap().can_delete); // Snapshot
            assert!(!inv.row_data(3).unwrap().can_delete); // Firewall

            // AWS provider: in-use EBS protected, available EBS + Snapshot deletable
            ctrl.provider = Provider::Aws;
            ctrl.config
                .insert("AWS_REGION".into(), "ap-southeast-1".into());
            ctrl.aws_disc = Some(AwsDiscovery {
                disks: vec![
                    crate::state::AwsDiskInfo {
                        name: "vol-01111111111111111".into(),
                        zone: "ap-southeast-1a".into(),
                        size_gb: "100".into(),
                        r#type: "gp3".into(),
                        status: "in-use".into(),
                        attached_to: String::new(),
                    },
                    crate::state::AwsDiskInfo {
                        name: "vol-02222222222222222".into(),
                        zone: "ap-southeast-1b".into(),
                        size_gb: "150".into(),
                        r#type: "gp3".into(),
                        status: "available".into(),
                        attached_to: String::new(),
                    },
                ],
                snapshots: vec![SnapshotInfo {
                    name: "snap-0123456789abcdef0".into(),
                    status: "completed".into(),
                    disk_size_gb: "150".into(),
                    created_at: "2026-06-02T00:00:00Z".into(),
                    source_disk: "vol-02222222222222222".into(),
                    ..Default::default()
                }],
                ..Default::default()
            });
            ctrl.sync_multi_vm_and_inventory(&ui);
            ctrl.sync_storage_models(&ui);

            let aws_disks = state.get_disk_rows();
            assert_eq!(aws_disks.row_count(), 2);
            assert!(aws_disks.row_data(0).unwrap().in_use);
            assert!(!aws_disks.row_data(0).unwrap().can_delete);
            assert!(!aws_disks.row_data(1).unwrap().in_use);
            assert!(aws_disks.row_data(1).unwrap().can_delete);

            let aws_snaps = state.get_snapshot_rows();
            assert_eq!(aws_snaps.row_count(), 1);
            assert_eq!(
                aws_snaps.row_data(0).unwrap().name.as_str(),
                "snap-0123456789abcdef0"
            );

            let aws_inv = state.get_resource_inventory();
            assert_eq!(aws_inv.row_count(), 3);
            assert!(!aws_inv.row_data(0).unwrap().can_delete); // in-use EBS
            assert!(aws_inv.row_data(1).unwrap().can_delete); // available EBS
            assert!(aws_inv.row_data(2).unwrap().can_delete); // AWS Snapshot
        });
    }

    #[test]
    fn confirm_storage_modal_blocks_shrink_before_invoking_backend() {
        run_on_slint_thread(|ui| {
            let mut ctrl = AppController::new();
            ctrl.backend_ok = true;
            let state = ui.global::<AppState>();
            state.set_storage_modal_open(true);
            state.set_storage_modal_mode("resize".into());
            state.set_storage_modal_name("cloudrig-box-games".into());
            state.set_storage_modal_location("asia-southeast1-b".into());
            state.set_storage_modal_current_size_gb(100);
            state.set_storage_modal_new_size_gb("80".into());

            ctrl.confirm_storage_modal(&ui);

            assert!(
                state.get_storage_modal_open(),
                "Modal must stay open when resize shrink validation fails"
            );
            assert!(
                !state.get_storage_modal_error().is_empty(),
                "Shrink attempt must display inline validation error"
            );
            assert!(
                !ctrl.action_in_flight,
                "Backend action must not start when resize validation fails"
            );
        });
    }

    #[test]
    fn save_safety_settings_syncs_watchdog_limits_for_existing_vm_and_handles_failure() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            let state = ui.global::<AppState>();

            // Case 1: No VM exists yet -> marks pending-start without queuing sync
            ctrl.cloud_synced = true;
            ctrl.status.state = "NOT_FOUND".into();
            state.set_game_idle_min("10".into());
            state.set_game_max_session_hours("4".into());
            state.set_gcp_daily_stop_cron("0 4 * * *".into());
            state.set_gcp_timezone("Asia/Kuala_Lumpur".into());

            ctrl.save_safety_settings(&ui);
            assert_eq!(ctrl.post_save_action, PostSaveAction::None);
            assert_eq!(state.get_watchdog_sync_state().as_str(), "pending-start");
            assert!(!state.get_watchdog_syncing());

            // Drain saving_config_count
            let (tx, rx) = mpsc::channel();
            ctrl.rx = Some(rx);
            tx.send(BackendEvent::SettingsSaved {
                section: "safety".into(),
                ok: true,
                message: "Safety settings saved to .env".into(),
                detail: "Saved".into(),
                refresh_cloud: false,
            })
            .unwrap();
            ctrl.poll_events(&ui);

            // Case 2: Running VM exists -> queues SyncWatchdogLimits and shows syncing
            ctrl.status.exists = true;
            ctrl.status.name = "cloudrig-gpu-01".into();
            ctrl.status.zone = "asia-southeast1-b".into();
            ctrl.status.state = "RUNNING".into();
            ctrl.save_safety_settings(&ui);
            assert_eq!(ctrl.post_save_action, PostSaveAction::SyncWatchdogLimits);
            assert_eq!(state.get_watchdog_sync_state().as_str(), "syncing");
            assert!(state.get_watchdog_syncing());

            // Simulate WatchdogLimitsSynced failure
            tx.send(BackendEvent::WatchdogLimitsSynced {
                provider: Provider::Gcp,
                generation: ctrl.provider_generation,
                ok: false,
                vm_name: "cloudrig-gpu-01".into(),
                vm_running: true,
                message: "permission denied".into(),
            })
            .unwrap();
            ctrl.poll_events(&ui);
            assert_eq!(state.get_watchdog_sync_state().as_str(), "failed");
            assert!(!state.get_watchdog_syncing());
            assert!(state
                .get_watchdog_sync_message()
                .as_str()
                .contains("permission denied"));

            // Simulate WatchdogLimitsSynced success for running VM
            tx.send(BackendEvent::WatchdogLimitsSynced {
                provider: Provider::Gcp,
                generation: ctrl.provider_generation,
                ok: true,
                vm_name: "cloudrig-gpu-01".into(),
                vm_running: true,
                message: "Synced".into(),
            })
            .unwrap();
            ctrl.poll_events(&ui);
            assert_eq!(state.get_watchdog_sync_state().as_str(), "synced");
            assert!(!state.get_watchdog_syncing());
            assert!(state
                .get_watchdog_sync_message()
                .as_str()
                .contains("cloudrig-gpu-01"));

            // Stale provider generation event must be ignored
            tx.send(BackendEvent::WatchdogLimitsSynced {
                provider: Provider::Gcp,
                generation: ctrl.provider_generation.wrapping_add(1),
                ok: false,
                vm_name: "cloudrig-gpu-01".into(),
                vm_running: true,
                message: "stale error".into(),
            })
            .unwrap();
            ctrl.poll_events(&ui);
            assert_eq!(state.get_watchdog_sync_state().as_str(), "synced");
        });
    }

    #[test]
    fn pairing_status_and_recovery_banner_lifecycle() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            let (tx, rx) = mpsc::channel();
            ctrl.rx = Some(rx);
            let state = ui.global::<AppState>();

            // Unpaired status updates pill to "unpaired"
            tx.send(BackendEvent::PairingStatusLoaded {
                generation: ctrl.provider_generation,
                status: crate::state::PairingStatus {
                    host: "100.64.0.10".into(),
                    status: "unpaired".into(),
                    paired: false,
                    client_count: 0,
                    error: String::new(),
                },
            })
            .unwrap();
            ctrl.poll_events(&ui);
            assert_eq!(state.get_pairing_status().as_str(), "unpaired");
            assert_eq!(state.get_pairing_client_count(), 0);

            // Simulate active Start & Play action emitting pairing-required stage event
            let action_id = ctrl.begin_action();
            ctrl.boot_wait_active = true;
            tx.send(BackendEvent::StageEvent {
                action_id,
                id: "pairing-required".into(),
                state: "warn".into(),
                text: "Moonlight pairing required for GCP VM (100.64.0.10) — VM left running."
                    .into(),
            })
            .unwrap();
            tx.send(BackendEvent::ActionFinished {
                action_id,
                ok: true,
                cancelled: false,
                message: "Start & Play completed.".into(),
                error: None,
            })
            .unwrap();
            ctrl.poll_events(&ui);

            assert!(state
                .get_pairing_recovery_text()
                .as_str()
                .contains("Moonlight pairing required"));
            assert!(state.get_toast_visible());
            assert!(!state.get_toast_ok());

            // Paired status clears recovery banner and updates pill to "paired"
            tx.send(BackendEvent::PairingStatusLoaded {
                generation: ctrl.provider_generation,
                status: crate::state::PairingStatus {
                    host: "100.64.0.10".into(),
                    status: "paired".into(),
                    paired: true,
                    client_count: 1,
                    error: String::new(),
                },
            })
            .unwrap();
            ctrl.poll_events(&ui);

            assert_eq!(state.get_pairing_status().as_str(), "paired");
            assert_eq!(state.get_pairing_client_count(), 1);
            assert!(state.get_pairing_recovery_text().is_empty());
        });
    }

    #[test]
    fn text_copied_event_shows_confirmation_toast() {
        run_on_slint_thread(|ui| {
            let mut ctrl = new_test_controller();
            let (tx, rx) = mpsc::channel();
            ctrl.rx = Some(rx);
            let state = ui.global::<AppState>();

            tx.send(BackendEvent::TextCopied {
                label: "Tailscale IP (100.64.0.10)".into(),
                ok: true,
                error: None,
            })
            .unwrap();
            ctrl.poll_events(&ui);

            assert!(state.get_toast_visible());
            assert!(state.get_toast_ok());
            assert!(state
                .get_toast_text()
                .as_str()
                .contains("Tailscale IP (100.64.0.10)"));
        });
    }

    #[test]
    fn bootstrap_loaded_populates_stages_and_sets_banner_error_on_failure() {
        run_on_slint_thread(|ui| {
            use crate::state::BootstrapStage;
            use slint::Model;

            let mut ctrl = new_test_controller();
            let state = ui.global::<AppState>();
            let (tx, rx) = mpsc::channel();
            ctrl.rx = Some(rx);

            let failed_bs = BootstrapStatus {
                ready: false,
                failed: true,
                overall_state: "failed".into(),
                source: "GCP Serial".into(),
                failed_stage: "Stage 6 of 8 failed: Sunshine Streaming Server".into(),
                failure_reason: "Download failed for sunshine (HTTP 503). Ready marker was skipped.".into(),
                recovery_hint: "Check network connectivity or click Check Bootstrap to retry after VM recovery.".into(),
                stages: vec![
                    BootstrapStage { id: "tailscale".into(), name: "Tailscale VPN".into(), index: 1, total: 8, state: "ok".into(), message: "Connected".into() },
                    BootstrapStage { id: "desktop-audio".into(), name: "Desktop & Audio Packages".into(), index: 2, total: 8, state: "ok".into(), message: "Installed".into() },
                    BootstrapStage { id: "gamer-user".into(), name: "Gamer User & Permissions".into(), index: 3, total: 8, state: "ok".into(), message: "Configured".into() },
                    BootstrapStage { id: "games-disk".into(), name: "Persistent Games Disk".into(), index: 4, total: 8, state: "ok".into(), message: "Mounted".into() },
                    BootstrapStage { id: "nvidia-display".into(), name: "NVIDIA Driver & Virtual Display".into(), index: 5, total: 8, state: "ok".into(), message: "Ready".into() },
                    BootstrapStage { id: "sunshine".into(), name: "Sunshine Streaming Server".into(), index: 6, total: 8, state: "failed".into(), message: "HTTP 503".into() },
                    BootstrapStage { id: "steam".into(), name: "Steam Client".into(), index: 7, total: 8, state: "skipped".into(), message: String::new() },
                    BootstrapStage { id: "watchdog".into(), name: "Idle & Session Watchdog".into(), index: 8, total: 8, state: "skipped".into(), message: String::new() },
                ],
                last_lines: (1..=14).map(|i| format!("console line {i}")).collect(),
            };

            tx.send(BackendEvent::BootstrapLoaded(failed_bs)).unwrap();
            ctrl.poll_events(&ui);

            assert!(!state.get_checking_bootstrap());
            assert!(!state.get_bootstrap_ready());
            assert!(state.get_bootstrap_failed());
            assert_eq!(state.get_bootstrap_overall_state().as_str(), "failed");
            assert_eq!(state.get_bootstrap_source().as_str(), "GCP Serial");
            assert_eq!(
                state.get_bootstrap_failed_stage().as_str(),
                "Stage 6 of 8 failed: Sunshine Streaming Server"
            );
            assert!(state
                .get_bootstrap_failure_reason()
                .as_str()
                .contains("HTTP 503"));
            assert!(!state.get_bootstrap_recovery_hint().is_empty());
            assert!(
                !state.get_banner_ok(),
                "banner_ok must be false on bootstrap failure"
            );
            assert_eq!(state.get_bootstrap_stages().row_count(), 8);
            assert_eq!(state.get_bootstrap_stages_left().row_count(), 4);
            assert_eq!(state.get_bootstrap_stages_right().row_count(), 4);
            assert_eq!(state.get_bootstrap_lines().row_count(), 14);

            // Degraded ready state keeps ready=true, failed=false, banner_ok=true
            let degraded_bs = BootstrapStatus {
                ready: true,
                failed: false,
                overall_state: "degraded".into(),
                source: "SSH".into(),
                stages: vec![BootstrapStage {
                    id: "steam".into(),
                    name: "Steam Client".into(),
                    index: 7,
                    total: 8,
                    state: "warn".into(),
                    message: "optional".into(),
                }],
                last_lines: vec!["[cloudrig] Bootstrap complete".into()],
                ..Default::default()
            };
            tx.send(BackendEvent::BootstrapLoaded(degraded_bs)).unwrap();
            ctrl.poll_events(&ui);

            assert!(state.get_bootstrap_ready());
            assert!(!state.get_bootstrap_failed());
            assert_eq!(state.get_bootstrap_overall_state().as_str(), "degraded");
            assert!(state.get_banner_ok());
            assert_eq!(state.get_bootstrap_stages().row_count(), 1);
        });
    }

    fn send_key(window: &slint::Window, text: impl Into<slint::SharedString>) {
        let text = text.into();
        window.dispatch_event(slint::platform::WindowEvent::KeyPressed { text: text.clone() });
        window.dispatch_event(slint::platform::WindowEvent::KeyReleased { text });
        slint::platform::update_timers_and_animations();
    }

    fn flush_window_layout(window: &slint::Window, size: slint::LogicalSize) {
        window.dispatch_event(slint::platform::WindowEvent::Resized { size });
        slint::platform::update_timers_and_animations();
        let _ = window.take_snapshot();
        slint::platform::update_timers_and_animations();
    }

    fn make_log_rows(count: usize) -> ModelRc<LogRow> {
        let rows: Vec<LogRow> = (0..count)
            .map(|idx| LogRow {
                text: format!(
                    "[12:00:{:02}] Log entry #{idx} — system status ok",
                    idx % 60
                )
                .into(),
                level: if idx % 5 == 0 {
                    "error".into()
                } else if idx % 3 == 0 {
                    "warn".into()
                } else {
                    "ok".into()
                },
            })
            .collect();
        ModelRc::from(Rc::new(VecModel::from(rows)))
    }

    #[test]
    fn logs_tab_keyboard_scroll_overflowing_list_and_tab_passthrough() {
        run_on_slint_thread(|ui| {
            let win = ui.window();
            let size = slint::LogicalSize::new(1140.0, 620.0);
            win.set_size(size);
            ui.show().expect("show headless AppWindow");

            let state = ui.global::<AppState>();
            state.set_active_tab(6);
            state.set_all_logs(make_log_rows(60));
            state.set_log_total_count(60);
            state.set_log_shown_count(60);

            // Force initial layout pass so ListView calculates visible-height and content-height.
            flush_window_layout(win, size);

            let visible_h = ui.get_logs_visible_height();
            let viewport_h = ui.get_logs_viewport_height();
            assert!(
                visible_h > 0.0,
                "expected positive visible height, got {visible_h}"
            );
            assert!(
                viewport_h > visible_h,
                "expected overflowing viewport ({viewport_h}) > visible height ({visible_h})"
            );
            let min_y = (visible_h - viewport_h).min(0.0);

            // Tab into logs-focus
            let mut focused = false;
            for _ in 0..40 {
                send_key(win, slint::platform::Key::Tab);
                if ui.get_logs_list_has_focus() {
                    focused = true;
                    break;
                }
            }
            assert!(focused, "Tab should focus logs-focus when logs exist");
            assert_eq!(ui.get_logs_viewport_y(), 0.0);

            // DownArrow moves viewport-y by -24px
            send_key(win, slint::platform::Key::DownArrow);
            assert!(
                (ui.get_logs_viewport_y() - (-24.0_f32).max(min_y)).abs() < 0.5,
                "DownArrow should scroll down by 24px, got {}",
                ui.get_logs_viewport_y()
            );

            // UpArrow moves viewport-y back to 0px and clamps at 0px
            send_key(win, slint::platform::Key::UpArrow);
            assert!(
                ui.get_logs_viewport_y().abs() < 0.5,
                "UpArrow should scroll back to 0px, got {}",
                ui.get_logs_viewport_y()
            );
            send_key(win, slint::platform::Key::UpArrow);
            assert_eq!(
                ui.get_logs_viewport_y(),
                0.0,
                "UpArrow at top must clamp to 0px"
            );

            // PageDown moves by max(visible_height - 24px, 24px).
            // Note: Slint's virtualized ListView adjusts content-y by the height delta when
            // non-uniform first/last rows (padding-top 10px vs 3px) scroll out of view.
            let current_visible_h = ui.get_logs_visible_height();
            let current_viewport_h = ui.get_logs_viewport_height();
            let current_min_y = (current_visible_h - current_viewport_h).min(0.0);
            let current_page_step = (current_visible_h - 24.0).max(24.0);
            send_key(win, slint::platform::Key::PageDown);
            let expected_page_down = (-current_page_step).max(current_min_y);
            assert!(
                (ui.get_logs_viewport_y() - expected_page_down).abs() <= 16.0,
                "PageDown should scroll by ~{current_page_step}px to ~{expected_page_down}, got {}",
                ui.get_logs_viewport_y()
            );

            // PageUp scrolls back toward 0px (allowing row-0 re-entry height delta) and
            // a subsequent PageUp clamps strictly at 0px.
            send_key(win, slint::platform::Key::PageUp);
            assert!(
                ui.get_logs_viewport_y().abs() <= 16.0,
                "PageUp should return near 0px, got {}",
                ui.get_logs_viewport_y()
            );
            send_key(win, slint::platform::Key::PageUp);
            assert_eq!(
                ui.get_logs_viewport_y(),
                0.0,
                "PageUp at top must clamp to 0px"
            );

            // End jumps to min_y and DownArrow at bottom stays clamped
            send_key(win, slint::platform::Key::End);
            let end_min_y = (ui.get_logs_visible_height() - ui.get_logs_viewport_height()).min(0.0);
            assert!(
                (ui.get_logs_viewport_y() - end_min_y).abs() <= 16.0,
                "End should jump to min_y ({end_min_y}), got {}",
                ui.get_logs_viewport_y()
            );
            send_key(win, slint::platform::Key::DownArrow);
            let bottom_min_y =
                (ui.get_logs_visible_height() - ui.get_logs_viewport_height()).min(0.0);
            assert!(
                (ui.get_logs_viewport_y() - bottom_min_y).abs() <= 16.0,
                "DownArrow at bottom must clamp to min_y ({bottom_min_y}), got {}",
                ui.get_logs_viewport_y()
            );

            // Home jumps back to 0px
            send_key(win, slint::platform::Key::Home);
            assert_eq!(
                ui.get_logs_viewport_y(),
                0.0,
                "Home should jump back to 0px"
            );

            // Tab must NOT be consumed by logs-focus
            send_key(win, slint::platform::Key::Tab);
            assert!(
                !ui.get_logs_list_has_focus(),
                "Tab must not be consumed by logs-focus"
            );
        });
    }

    #[test]
    fn logs_tab_keyboard_scroll_short_empty_and_shrunk_models() {
        run_on_slint_thread(|ui| {
            let win = ui.window();
            let size = slint::LogicalSize::new(1140.0, 720.0);
            win.set_size(size);
            ui.show().expect("show headless AppWindow");

            let state = ui.global::<AppState>();
            state.set_active_tab(6);

            // 1. Empty model: logs-focus is disabled and never receives Tab focus
            state.set_all_logs(make_log_rows(0));
            state.set_log_total_count(0);
            state.set_log_shown_count(0);
            flush_window_layout(win, size);

            for _ in 0..40 {
                send_key(win, slint::platform::Key::Tab);
                assert!(
                    !ui.get_logs_list_has_focus(),
                    "Empty log list must not add a focusable tab stop"
                );
            }
            assert_eq!(ui.get_logs_viewport_y(), 0.0);

            // 2. Short model (fits within visible height): scroll keys keep viewport-y at 0px
            state.set_all_logs(make_log_rows(2));
            state.set_log_total_count(2);
            state.set_log_shown_count(2);
            flush_window_layout(win, size);

            assert!(
                ui.get_logs_viewport_height() <= ui.get_logs_visible_height(),
                "2 log rows should fit without overflowing (viewport_h={}, visible_h={})",
                ui.get_logs_viewport_height(),
                ui.get_logs_visible_height()
            );

            let mut focused = false;
            for _ in 0..40 {
                send_key(win, slint::platform::Key::Tab);
                if ui.get_logs_list_has_focus() {
                    focused = true;
                    break;
                }
            }
            assert!(focused, "Short non-empty log list should be focusable");

            for key in [
                slint::platform::Key::DownArrow,
                slint::platform::Key::PageDown,
                slint::platform::Key::End,
                slint::platform::Key::UpArrow,
                slint::platform::Key::PageUp,
                slint::platform::Key::Home,
            ] {
                send_key(win, key);
                assert_eq!(
                    ui.get_logs_viewport_y(),
                    0.0,
                    "Short list must keep viewport-y clamped to 0px"
                );
            }

            // 3. Overflowing model scrolled to End, then shrunk to 2 rows: next keypress clamps to 0px
            state.set_all_logs(make_log_rows(60));
            state.set_log_total_count(60);
            state.set_log_shown_count(60);
            flush_window_layout(win, size);

            send_key(win, slint::platform::Key::End);
            assert!(
                ui.get_logs_viewport_y() < 0.0,
                "Overflowing list should scroll below 0px on End"
            );

            state.set_all_logs(make_log_rows(2));
            state.set_log_total_count(2);
            state.set_log_shown_count(2);
            flush_window_layout(win, size);

            send_key(win, slint::platform::Key::DownArrow);
            assert_eq!(
                ui.get_logs_viewport_y(),
                0.0,
                "Shrinking model while scrolled must clamp viewport-y back to 0px"
            );
        });
    }
}
