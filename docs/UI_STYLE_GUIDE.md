# CloudRig Slint UI Style Guide

This guide defines the canonical design tokens, shared UI primitives, progressive disclosure defaults, and anti-slop guardrails for the native Windows Slint interface under `gui/ui/`.

All `.slint` changes are automatically checked by `gui/tests/ui_guardrails.rs` via `lefthook` (`slint-ui-guardrails`) and GitHub Actions (`cargo test --locked`).

---

## 1. Design Principles & Anti-Slop Rules

CloudRig is a utility-first desktop control panel for launching, monitoring, and stopping cloud GPU gaming VMs. Keep every screen calm, scannable, and predictable:

1. **Single source of truth for styling:** Define all colors, spacing, corner radii, and font sizes in `gui/ui/theme.slint` (`Theme`). Never introduce hardcoded hex color literals or raw `px` literals for `padding*`, `spacing`, `border-radius`, or `font-size` in tabs or components.
2. **Flat, single-level `Card` hierarchy:** Never nest a `Card` inside another `Card`. Group related fields inside a `Card` using `Divider`, `DataTable`, `MetricTile`, or a recessed `Theme.bg-input` `Rectangle` strip.
3. **Clear typography without eyebrow clutter:** Use `SectionHeading` (`level: 1`, `2`, or `3`) and muted subtitles instead of all-caps `letter-spacing` eyebrow labels.
4. **No emoji or Unicode icon chrome in `text:` strings:** Do not put emojis (e.g., `🚀`, `✅`, `⚠️`) or non-ASCII symbol prefixes (e.g., `●`, `✓`, `✕`, `↻`, `○`, `→`, `←`) inside `text:` strings. Communicate state with `Theme` semantic colors, `StatusPill`, and direct wording. Standard typographic punctuation (`—`, `–`, `·`, `…`, `×`) is permitted in prose.
5. **Restrained `StatusPill` usage:** Keep at most one primary status pill per card header (or clearly separated state slot). Do not stack redundant `StatusPill` clusters that repeat information already shown in the banner or KPI strip.
6. **Crisp surfaces without visual gimmicks:** Avoid `linear-gradient`, `radial-gradient`, and `drop-shadow-*` declarations. Elevation is conveyed through `Theme` surface contrast (`bg-canvas` → `bg-card` → `bg-input`) and `1px` `Theme.border-subtle` borders. Floating overlays (such as `AccessibleToast`) are the only approved exception for subtle drop shadows.

---

## 2. Canonical `Theme` Tokens (`gui/ui/theme.slint`)

Import `{ Theme } from "theme.slint";` (or `"../theme.slint"` from `gui/ui/tabs/`) and use these tokens exclusively:

### Surface & Border Palette

| Token | Value | Intended Use |
| :--- | :--- | :--- |
| `Theme.bg-canvas` | `#0B1120` | Main window viewport background |
| `Theme.bg-sidebar` | `#0F172A` | Left navigation rail and top action bar |
| `Theme.bg-card` | `#141E33` | Primary `Card` and status strip surface |
| `Theme.bg-card-alt` | `#18243D` | Secondary button fill and alternating elevated surface |
| `Theme.bg-input` | `#0D1526` | Recessed strips, `DataTable`, `MetricTile`, and segmented containers |
| `Theme.bg-hover` | `#1E2D4A` | Interactive hover background for buttons, nav items, and segmented options |
| `Theme.border-subtle` | `#5B7096` | Default `1px` structural borders and `Divider` lines |
| `Theme.border-strong` | `#6B82AC` | Interactive control borders (`ActionButton` secondary variant) |

### Semantic Accents & Typography Colors

| Token | Value | Intended Use |
| :--- | :--- | :--- |
| `Theme.accent-sky` / `Theme.accent-sky-soft` | `#38BDF8` / `#112A45` | Primary action, active selection, syncing/working state |
| `Theme.accent-green` / `Theme.accent-green-soft` | `#22C55E` / `#102B20` | Online/ready state, success confirmation, `success` CTA |
| `Theme.accent-amber` / `Theme.accent-amber-soft` | `#F59E0B` / `#2E2311` | Warnings, unsaved changes, setup-incomplete callouts |
| `Theme.accent-red` / `Theme.accent-red-soft` | `#F87171` / `#34151A` | Destructive actions, errors, stop/delete confirmations |
| `Theme.danger-hover-bg` | `#451A21` | Hover background for `danger` `ActionButton` |
| `Theme.text-primary` | `#F8FAFC` | Headings, primary values, default control labels |
| `Theme.text-secondary` | `#CBD5E1` | Body copy, form field labels, secondary descriptions |
| `Theme.text-muted` | `#94A3B8` | Hints, subtitles, empty/idle values, inactive nav labels |
| `Theme.text-on-accent` | `#09101D` | High-contrast label text on solid `primary` / `success` buttons |
| `Theme.focus-ring` / `Theme.focus-ring-inner` | `#F8FAFC` / `#0B1120` | Dual-ring keyboard focus indicator (`FocusRing`) |

### Spacing, Radius & Typography Scales

| Category | Tokens | Values |
| :--- | :--- | :--- |
| **Spacing** (4px grid) | `space-xs`, `space-sm`, `space-md`, `space-lg`, `space-xl` | `4px`, `8px`, `12px`, `16px`, `20px` |
| **Radius** | `radius-sm`, `radius-md`, `radius-lg`, `radius-pill` | `6px`, `10px`, `14px`, `999px` |
| **Typography** | `font-xs`, `font-sm`, `font-body`, `font-subhead`, `font-title`, `font-kpi` | `11px`, `12.5px`, `13.5px`, `15px`, `18px`, `16.5px` |

---

## 3. Shared Primitives (`gui/ui/components.slint`)

Always compose tabs from the shared primitives in `gui/ui/components.slint` instead of re-implementing ad-hoc `Rectangle` buttons, inputs, or tables. These primitives already wire up keyboard focus (`FocusRing`), accessibility roles/labels, and consistent spacing.

| Primitive | Purpose | Key Notes |
| :--- | :--- | :--- |
| `Card` | Top-level grouped section container | Uses `Theme.bg-card`, `Theme.radius-lg`, `Theme.space-lg` padding. **Never nest `Card` inside `Card`.** |
| `SectionHeading` | Accessible heading (`level: 1\|2\|3`) | Replaces decorative eyebrow text; maps to `Theme.font-title` or `Theme.font-subhead`. |
| `Divider` | `1px` horizontal separator | Separates logical subsections inside a single `Card`. |
| `ActionButton` | Accessible keyboard-focusable button | Variants: `"primary"`, `"success"`, `"danger"`, `"secondary"`, `"ghost"`. Supports `compact: true`. |
| `SegmentedOption` | Mutual-exclusion mode/tab toggle | Use inside a recessed `Theme.bg-input` container for view switches (e.g., `Step-by-Step` / `Show All`). |
| `NavItem` | Sidebar navigation tab with active bar | Used exclusively in `gui/ui/app.slint` sidebar. |
| `StatusPill` | Compact semantic state badge | Limit to one primary status pill per header slot; avoid pill clusters. |
| `MetricTile` | Compact KPI readout (`label`, `value`, `subtext`) | Use in 3–4 column horizontal KPI strips inside a `Card`. |
| `CalloutBanner` | Inline warning/error/action banner | Supports optional primary, secondary, and ghost dismiss actions. |
| `DataTable` / `DataTableRow` | Accessible striped list/table container | Provides `list` / `list-item` accessibility semantics and selection styling. |
| `LabeledLineEdit` | Accessible text input with label + hint | Supports inline or `stacked: true` layout and required indicators. |
| `LabeledComboBox` | Accessible dropdown with label + hint | Supports `label-trailing` metadata and inline/stacked layouts. |
| `LabeledSlider` | Accessible range slider with label + hint | Use for numeric tuning controls (e.g., weekly hours estimator). |
| `ProgressBar` | Accessible `0–100%` progress track | Used for dependency installs and app updates. |
| `AccessibleToast` | Floating bottom-right feedback overlay | Hover/focus pauses auto-dismiss; uses live-region announcements. |

### Documented Primitive Exceptions

- **`0px` zero resets:** Explicit `0px` values (e.g., `padding-left: 0px;`, `spacing: 0px;`) are permitted everywhere since `Theme` does not define a zero token.
- **Floating overlay shadow (`AccessibleToast`):** Subtle `drop-shadow-*` elevation is permitted only on top-level floating overlays, not on cards, buttons, or inline strips.
- **Pre-cleanup baseline:** Existing style literals in `gui/ui/components.slint`, `gui/ui/app.slint`, and tabs are tracked in `gui/tests/ui_guardrails_baseline.txt` and must be migrated to `Theme.*` tokens incrementally rather than expanded.

---

## 4. Progressive Disclosure Defaults for Dense Tabs

CloudRig targets a minimum viewport of `920×620` (`preferred: 1140×760`). Keep every tab scannable at `920px` width without overwhelming first-time users:

- **Default to focused workflows over walls of controls:**
  - **`MachineTab` (`gui/ui/tabs/machine_tab.slint`):** Defaults to **Step-by-Step** (`machine-show-all: false`) with a 4-stage stepper (`1. OS & Storage`, `2. Provisioning`, `3. Region & GPU`, `4. Review`) and an always-visible live monthly estimate strip. Power users can opt into **Show All** via the header `SegmentedOption` toggle.
  - **`ConfigTab` (`gui/ui/tabs/config_tab.slint`):** Splits settings into two segmented sub-sections (`Cloud & Streaming` vs `Tools & Updates`), filters provider cards to the active cloud (`GCP` or `AWS`), and surfaces a sticky `ConfigSaveBar` only when `AppState.has-unsaved-changes` is true.
  - **`HomeTab` (`gui/ui/tabs/home_tab.slint`):** Keeps primary VM launch/stop actions and a 4-column KPI strip above the fold; conditionally reveals the 4-step boot readiness stepper only while `AppState.boot-wait-active` is true, and reveals contextual `CalloutBanner` alerts only when setup is incomplete or an error occurs.
  - **`SetupTab` / `SafetyTab` / `SpendingTab`:** Organize content into at most 3–4 flat top-level `Card`s per tab, using `Divider` and `DataTable` inside cards instead of nested cards.
  - **`LogsTab` (`gui/ui/tabs/logs_tab.slint`):** Bypasses the outer `ScrollView` so it owns a single full-height scrollable log viewport with filter pills at the top.

---

## 5. Automated Enforcement & Ratchet Baseline

Run the Slint UI guardrail suite locally from the repository root:

```sh
cargo test --manifest-path gui/Cargo.toml --test ui_guardrails
```

- **Pre-commit (`lefthook.yml`):** `slint-ui-guardrails` runs automatically whenever any file under `gui/ui/*.slint` or `gui/ui/**/*.slint` is staged.
- **CI (`.github/workflows/windows-build.yml`):** The `verify` job executes `cargo test --locked` in `gui/`, running `tests/ui_guardrails.rs` on every pull request.
- **Ratchet baseline (`gui/tests/ui_guardrails_baseline.txt`):** Tracks pre-existing violations per `(file, rule)`. Any new violation or increase in count fails the test immediately with `file:line` diagnostics. When you clean up existing violations, lower or remove the corresponding line in `gui/tests/ui_guardrails_baseline.txt` in the same PR.
