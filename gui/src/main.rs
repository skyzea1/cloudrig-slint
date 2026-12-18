#![cfg_attr(not(debug_assertions), windows_subsystem = "windows")]

mod backend;
#[cfg(test)]
mod contract_tests;
mod controller;
mod display;
mod redact;
mod regions;
mod settings;
mod state;
mod sysbin;
mod updater;
mod validation;

slint::include_modules!();

pub const APP_VERSION: &str = match option_env!("CLOUDRIG_VERSION") {
    Some(v) => v,
    None => concat!("v", env!("CARGO_PKG_VERSION")),
};

use slint::ComponentHandle;

fn main() -> Result<(), slint::PlatformError> {
    let _app_mutex = updater::acquire_app_mutex();
    updater::cleanup_old_binary();
    updater::sync_uninstall_registry_version_for_current_exe(APP_VERSION);

    let ui = AppWindow::new()?;
    const ICON_RGBA_64: &[u8] = include_bytes!(concat!(env!("OUT_DIR"), "/cloudrig_icon_64.rgba"));
    let icon_buf =
        slint::SharedPixelBuffer::<slint::Rgba8Pixel>::clone_from_slice(ICON_RGBA_64, 64, 64);
    ui.set_window_icon(slint::Image::from_rgba8(icon_buf));
    let controller = controller::AppController::init_and_bind(&ui);
    {
        let ui_weak = ui.as_weak();
        let ctrl_rc = std::rc::Rc::clone(&controller);
        ui.window().on_close_requested(move || {
            if let Some(ui) = ui_weak.upgrade() {
                ctrl_rc.borrow_mut().handle_window_close_requested(&ui)
            } else {
                slint::CloseRequestResponse::HideWindow
            }
        });
    }

    ui.run()
}

#[cfg(test)]
mod design_system_tests;

#[cfg(test)]
mod a11y_tests {
    use super::*;
    use slint::platform::{Key, WindowEvent};
    use std::cell::{Cell, RefCell};
    use std::rc::Rc;

    pub(super) fn send_key(window: &slint::Window, text: impl Into<slint::SharedString>) {
        let text = text.into();
        window.dispatch_event(WindowEvent::KeyPressed { text: text.clone() });
        window.dispatch_event(WindowEvent::KeyReleased { text });
    }

    #[test]
    fn keyboard_navigation_and_activation_across_custom_controls() {
        controller::run_on_slint_thread(|ui| {
            let win = ui.window();
            win.set_size(slint::LogicalSize::new(1140.0, 760.0));

            let state = ui.global::<AppState>();
            let logic = ui.global::<AppLogic>();

            let selected_provider = Rc::new(Cell::new(-1));
            let selected_text_scale = Rc::new(Cell::new(1.0_f32));
            let selected_currency = Rc::new(Cell::new(-1));
            let sync_count = Rc::new(Cell::new(0));
            let toast_dismissed = Rc::new(Cell::new(false));
            let destroyed_with_resources = Rc::new(RefCell::new(None::<bool>));

            {
                let ui_weak = ui.as_weak();
                logic.on_request_tab_switch(move |idx| {
                    if let Some(w) = ui_weak.upgrade() {
                        w.global::<AppState>().set_active_tab(idx);
                    }
                });
            }
            {
                let selected_provider = selected_provider.clone();
                let ui_weak = ui.as_weak();
                logic.on_select_provider(move |idx| {
                    selected_provider.set(idx);
                    if let Some(w) = ui_weak.upgrade() {
                        w.global::<AppState>().set_provider_index(idx);
                    }
                });
            }
            {
                let selected_text_scale = selected_text_scale.clone();
                let ui_weak = ui.as_weak();
                logic.on_set_text_scale(move |scale| {
                    selected_text_scale.set(scale);
                    if let Some(w) = ui_weak.upgrade() {
                        let st = w.global::<AppState>();
                        st.set_text_scale(scale);
                        st.set_text_scale_index(settings::text_scale_index_from_scale(scale));
                    }
                });
            }
            {
                let selected_currency = selected_currency.clone();
                let ui_weak = ui.as_weak();
                logic.on_select_currency(move |idx| {
                    selected_currency.set(idx);
                    if let Some(w) = ui_weak.upgrade() {
                        w.global::<AppState>().set_currency_index(idx);
                    }
                });
            }
            {
                let sync_count = sync_count.clone();
                logic.on_sync_cloud(move || {
                    sync_count.set(sync_count.get() + 1);
                });
            }
            {
                let toast_dismissed = toast_dismissed.clone();
                let ui_weak = ui.as_weak();
                logic.on_dismiss_toast(move || {
                    toast_dismissed.set(true);
                    if let Some(w) = ui_weak.upgrade() {
                        w.global::<AppState>().set_toast_visible(false);
                    }
                });
            }
            {
                let destroyed_with_resources = destroyed_with_resources.clone();
                let ui_weak = ui.as_weak();
                logic.on_confirm_action_confirm(move || {
                    if let Some(w) = ui_weak.upgrade() {
                        let s = w.global::<AppState>();
                        let include_res = s.get_confirm_action_checkbox_checked();
                        s.set_confirm_action_open(false);
                        s.set_confirm_action_checkbox_checked(false);
                        *destroyed_with_resources.borrow_mut() = Some(include_res);
                    }
                });
            }
            {
                let ui_weak = ui.as_weak();
                logic.on_confirm_action_cancel(move || {
                    if let Some(w) = ui_weak.upgrade() {
                        let s = w.global::<AppState>();
                        s.set_confirm_action_open(false);
                        s.set_confirm_action_checkbox_checked(false);
                    }
                });
            }

            // 1. Sidebar NavItem traversal across the 7-tab layout:
            //    0=Home, 1=Setup, 2=Machine, 3=Safety, 4=Spending, 5=Config, 6=Logs
            assert_eq!(state.get_active_tab(), 0);
            send_key(win, Key::Tab); // Focus NavItem: Home (0)
            send_key(win, Key::Tab); // Focus NavItem: Setup (1)
            send_key(win, Key::Tab); // Focus NavItem: Machine (2)
            send_key(win, Key::Return);
            assert_eq!(
                state.get_active_tab(),
                2,
                "Return on Machine NavItem should switch to tab 2"
            );

            send_key(win, Key::Tab); // Focus NavItem: Safety (3)
            send_key(win, Key::Space);
            assert_eq!(
                state.get_active_tab(),
                3,
                "Space on Safety NavItem should switch to tab 3"
            );

            send_key(win, Key::Tab); // Spending (4)
            send_key(win, Key::Tab); // Config (5)
            send_key(win, Key::Tab); // Logs (6)
            send_key(win, Key::Return);
            assert_eq!(
                state.get_active_tab(),
                6,
                "Return on Logs NavItem should switch to tab 6"
            );

            send_key(win, Key::Backtab); // Shift+Tab back to Config (5)
            send_key(win, Key::Space);
            assert_eq!(
                state.get_active_tab(),
                5,
                "Shift+Tab + Space should switch back to Config tab 5"
            );

            // Advance back to Logs (6), then into top bar SegmentedOption controls
            send_key(win, Key::Tab); // Logs (6)
            send_key(win, Key::Tab); // SegmentedOption: GCP Spot GPU
            send_key(win, Key::Tab); // SegmentedOption: AWS Spot GPU
            send_key(win, Key::Space);
            assert_eq!(
                selected_provider.get(),
                1,
                "Space on AWS Spot GPU should invoke select-provider(1)"
            );

            send_key(win, Key::Tab); // ActionButton: Text Scale (Aa 100%)
            send_key(win, Key::Return);
            assert!(
                (selected_text_scale.get() - 1.25).abs() < 0.01,
                "Return on top-bar text-scale selector should invoke set-text-scale(1.25)"
            );

            send_key(win, Key::Tab); // SegmentedOption: RM
            send_key(win, Key::Tab); // SegmentedOption: USD
            send_key(win, Key::Return);
            assert_eq!(
                selected_currency.get(),
                1,
                "Return on USD should invoke select-currency(1)"
            );

            // 2. Disabled ActionButton must be excluded from keyboard focus & activation
            state.set_backend_ok(false); // Disables "Sync Cloud" ActionButton
            send_key(win, Key::Tab); // Should skip disabled Sync Cloud button
            send_key(win, Key::Return);
            send_key(win, Key::Space);
            assert_eq!(
                sync_count.get(),
                0,
                "Disabled Sync Cloud ActionButton must not activate via keyboard"
            );

            // Re-enable Sync Cloud; Backtab from the first ConfigTab control lands directly on Sync Cloud
            state.set_backend_ok(true);
            state.set_busy(false);
            send_key(win, Key::Backtab);
            send_key(win, Key::Return);
            assert_eq!(
                sync_count.get(),
                1,
                "Enabled Sync Cloud ActionButton should activate on Return"
            );

            // 3. Toast dismiss ActionButton keyboard reachability & activation
            state.set_toast_text("Settings saved".into());
            state.set_toast_ok(true);
            state.set_toast_visible(true);
            state.set_active_tab(0);
            let mut found_toast = false;
            for _ in 0..80 {
                send_key(win, Key::Backtab);
                if state.get_toast_visible() {
                    send_key(win, Key::Return);
                    if toast_dismissed.get() {
                        found_toast = true;
                        break;
                    }
                }
            }
            assert!(
                found_toast,
                "Toast dismiss ActionButton should be reachable and activatable via keyboard"
            );

            // 4. Confirm Action Modal (Delete Cloud VM with checkbox) FocusScope:
            //    initial focus on Cancel, Escape dismissal, Tab/Backtab trap, and Space activation.
            state.set_confirm_action_title("Confirm Delete Cloud VM".into());
            state.set_confirm_action_confirm_label("Yes, Delete VM".into());
            state.set_confirm_action_variant("danger".into());
            state.set_confirm_action_show_checkbox(true);
            state.set_confirm_action_checkbox_label("Include disks and related resources".into());
            state.set_confirm_action_open(true);
            send_key(win, Key::Return);
            assert!(
                !state.get_confirm_action_open() && destroyed_with_resources.borrow().is_none(),
                "Initial focus on Cancel should close modal via Return without destroying VM"
            );

            // Reopen modal and dismiss via Escape
            state.set_confirm_action_open(true);
            send_key(win, Key::Escape);
            assert!(
                !state.get_confirm_action_open() && destroyed_with_resources.borrow().is_none(),
                "Escape should dismiss Confirm Action modal without destroying VM"
            );

            // Reopen modal and verify Tab/Backtab focus trap wraps across Cancel -> Yes, Delete VM -> CheckBox -> Cancel
            state.set_confirm_action_open(true);
            send_key(win, Key::Tab); // Cancel -> Yes, Delete VM
            send_key(win, Key::Tab); // Yes, Delete VM -> CheckBox
            send_key(win, Key::Tab); // CheckBox -> Cancel (wrapped inside modal)
            send_key(win, Key::Backtab); // Cancel -> CheckBox
            send_key(win, Key::Backtab); // CheckBox -> Yes, Delete VM
            send_key(win, Key::Space);
            assert_eq!(
                *destroyed_with_resources.borrow(),
                Some(false),
                "Danger ActionButton in confirm modal should activate via Space after Tab/Backtab trap traversal"
            );
            assert!(
                !state.get_confirm_action_open(),
                "Confirming action should close modal"
            );

            // 5. Storage Confirmation & Resize modal FocusScope:
            //    initial focus on Cancel for delete, Escape dismissal without backend call,
            //    and Tab/Backtab focus trap to confirm button.
            let storage_confirmed = Rc::new(Cell::new(0usize));
            let storage_confirmed_cb = Rc::clone(&storage_confirmed);
            let win_weak_cancel = ui.as_weak();
            logic.on_cancel_storage_modal(move || {
                if let Some(w) = win_weak_cancel.upgrade() {
                    let s = w.global::<AppState>();
                    s.set_storage_modal_open(false);
                    s.set_storage_modal_error(slint::SharedString::default());
                }
            });
            let win_weak_confirm = ui.as_weak();
            logic.on_confirm_storage_modal(move || {
                storage_confirmed_cb.set(storage_confirmed_cb.get() + 1);
                if let Some(w) = win_weak_confirm.upgrade() {
                    w.global::<AppState>().set_storage_modal_open(false);
                }
            });

            state.set_storage_modal_mode("delete-disk".into());
            state.set_storage_modal_name("old-games".into());
            state.set_storage_modal_open(true);
            send_key(win, Key::Escape);
            assert!(
                !state.get_storage_modal_open() && storage_confirmed.get() == 0,
                "Escape should close storage delete modal without invoking backend"
            );

            state.set_storage_modal_open(true);
            send_key(win, Key::Tab); // Cancel -> Yes, Delete Permanently
            send_key(win, Key::Tab); // Yes, Delete Permanently -> Cancel (trapped)
            send_key(win, Key::Backtab); // Cancel -> Yes, Delete Permanently
            send_key(win, Key::Space);
            assert_eq!(
                storage_confirmed.get(),
                1,
                "Storage delete confirm button should activate via Space after focus trap traversal"
            );
            assert!(
                !state.get_storage_modal_open(),
                "Confirming storage delete should close modal"
            );

            // 6. Active Session Close Guard modal FocusScope:
            //    initial focus on Keep CloudRig Open, Escape dismissal, and Tab -> Close Anyway.
            let kept_open_count = Rc::new(Cell::new(0));
            let force_closed = Rc::new(Cell::new(false));
            {
                let kept_open_count = kept_open_count.clone();
                let ui_weak = ui.as_weak();
                logic.on_cancel_close_with_session(move || {
                    kept_open_count.set(kept_open_count.get() + 1);
                    if let Some(w) = ui_weak.upgrade() {
                        w.global::<AppState>().set_close_session_modal_open(false);
                    }
                });
            }
            {
                let force_closed = force_closed.clone();
                let ui_weak = ui.as_weak();
                logic.on_confirm_close_with_session(move || {
                    force_closed.set(true);
                    if let Some(w) = ui_weak.upgrade() {
                        w.global::<AppState>().set_close_session_modal_open(false);
                    }
                });
            }

            state.set_close_session_modal_open(true);
            send_key(win, Key::Escape);
            assert!(
                !state.get_close_session_modal_open()
                    && kept_open_count.get() == 1
                    && !force_closed.get(),
                "Escape should keep CloudRig open and dismiss CloseSessionModal"
            );

            state.set_close_session_modal_open(true);
            send_key(win, Key::Tab); // Keep CloudRig Open -> Close Anyway
            send_key(win, Key::Return);
            assert!(
                !state.get_close_session_modal_open() && force_closed.get(),
                "Tab + Return should activate Close Anyway in CloseSessionModal"
            );
        });
    }

    #[test]
    fn escape_dismisses_toast_without_moving_focus_and_respects_modal_precedence() {
        controller::run_on_slint_thread(|ui| {
            let win = ui.window();
            win.set_size(slint::LogicalSize::new(1140.0, 760.0));

            let state = ui.global::<AppState>();
            let logic = ui.global::<AppLogic>();

            let sync_count = Rc::new(Cell::new(0));
            let toast_dismissed = Rc::new(Cell::new(false));
            let unsaved_cancelled = Rc::new(Cell::new(false));
            let switched_tab = Rc::new(Cell::new(-1));

            {
                let sync_count = sync_count.clone();
                logic.on_sync_cloud(move || {
                    sync_count.set(sync_count.get() + 1);
                });
            }
            {
                let toast_dismissed = toast_dismissed.clone();
                let ui_weak = ui.as_weak();
                logic.on_dismiss_toast(move || {
                    toast_dismissed.set(true);
                    if let Some(w) = ui_weak.upgrade() {
                        w.global::<AppState>().set_toast_visible(false);
                    }
                });
            }
            {
                let unsaved_cancelled = unsaved_cancelled.clone();
                let ui_weak = ui.as_weak();
                logic.on_unsaved_modal_cancel(move || {
                    unsaved_cancelled.set(true);
                    if let Some(w) = ui_weak.upgrade() {
                        w.global::<AppState>().set_unsaved_modal_open(false);
                    }
                });
            }
            {
                let switched_tab = switched_tab.clone();
                let ui_weak = ui.as_weak();
                logic.on_request_tab_switch(move |idx| {
                    switched_tab.set(idx);
                    if let Some(w) = ui_weak.upgrade() {
                        w.global::<AppState>().set_active_tab(idx);
                    }
                });
            }

            state.set_backend_ok(true);
            state.set_busy(false);
            state.set_active_tab(6);

            // 1. Focus Sync Cloud button via Tab:
            //    7 sidebar NavItems + 2 provider SegmentedOptions + 1 text-scale button + 2 currency SegmentedOptions + Sync Cloud = 13 Tabs
            for _ in 0..13 {
                send_key(win, Key::Tab);
            }
            send_key(win, Key::Return);
            assert_eq!(
                sync_count.get(),
                1,
                "Sync Cloud button should be focused before showing toast"
            );

            // Show an error toast and press Escape: toast must dismiss while Sync Cloud keeps focus
            state.set_toast_text("Quota exceeded in asia-southeast1-a".into());
            state.set_toast_ok(false);
            state.set_toast_visible(true);
            toast_dismissed.set(false);

            send_key(win, Key::Escape);
            assert!(
                toast_dismissed.get() && !state.get_toast_visible(),
                "Escape should dismiss an active toast"
            );

            // Immediately press Return without Tab/Backtab to confirm focus stayed on Sync Cloud
            send_key(win, Key::Return);
            assert_eq!(
                sync_count.get(),
                2,
                "Dismissing toast via Escape must preserve focus on the active control"
            );

            // 2. Confirm Destroy modal precedence: Escape closes modal first without dismissing background toast
            state.set_toast_text("Background error toast".into());
            state.set_toast_ok(false);
            state.set_toast_visible(true);
            toast_dismissed.set(false);
            state.set_confirm_action_open(true);

            send_key(win, Key::Escape);
            assert!(
                !state.get_confirm_action_open(),
                "First Escape should close confirm-destroy-scope modal"
            );
            assert!(
                state.get_toast_visible() && !toast_dismissed.get(),
                "Escape closing confirm-destroy-scope must not dismiss a visible background toast"
            );

            // Second Escape (now with modal closed and focus on nav-home) dismisses the toast
            send_key(win, Key::Escape);
            assert!(
                toast_dismissed.get() && !state.get_toast_visible(),
                "Second Escape after closing confirm-destroy-scope should dismiss the background toast"
            );

            // 3. UnsavedChangesModal precedence: Escape cancels modal first without dismissing background toast
            state.set_active_tab(5);
            state.set_toast_text("Config validation failed".into());
            state.set_toast_ok(false);
            state.set_toast_visible(true);
            toast_dismissed.set(false);
            unsaved_cancelled.set(false);
            state.set_unsaved_modal_open(true);

            send_key(win, Key::Escape);
            assert!(
                unsaved_cancelled.get() && !state.get_unsaved_modal_open(),
                "First Escape should cancel UnsavedChangesModal"
            );
            assert!(
                state.get_toast_visible() && !toast_dismissed.get(),
                "Escape closing UnsavedChangesModal must not dismiss a visible background toast"
            );

            // Second Escape (now with modal closed and focus on active nav-config) dismisses the toast
            send_key(win, Key::Escape);
            assert!(
                toast_dismissed.get() && !state.get_toast_visible(),
                "Second Escape after closing UnsavedChangesModal should dismiss the background toast"
            );

            // 4. Focus restoration when dismissing toast while dismiss-btn itself holds focus
            //    After step 3, focus is on nav-config (index 5). Backtab 5 times reaches nav-home (0),
            //    and 1 more Backtab wraps to dismiss-btn (last focusable control in AppWindow).
            state.set_active_tab(6);
            state.set_toast_text("Dismiss from focused button".into());
            state.set_toast_ok(false);
            state.set_toast_visible(true);
            toast_dismissed.set(false);
            switched_tab.set(-1);

            for _ in 0..6 {
                send_key(win, Key::Backtab);
            }
            send_key(win, Key::Return);
            assert!(
                toast_dismissed.get() && !state.get_toast_visible(),
                "Toast dismiss-btn should be reachable via Backtab and activatable via Return"
            );

            // After dismissal from dismiss-btn, focus should be restored to active sidebar NavItem (Logs = 6)
            switched_tab.set(-1);
            send_key(win, Key::Return);
            assert_eq!(
                switched_tab.get(),
                6,
                "Dismissing toast from focused dismiss-btn via Return should restore focus to active sidebar NavItem"
            );

            // 5. Focus restoration when pressing Escape while dismiss-btn holds focus
            //    Focus is currently on nav-logs (index 6). 6 Backtabs reach nav-home (0), 1 more wraps to dismiss-btn.
            state.set_toast_text("Dismiss from focused button via Escape".into());
            state.set_toast_ok(false);
            state.set_toast_visible(true);
            toast_dismissed.set(false);

            for _ in 0..7 {
                send_key(win, Key::Backtab);
            }
            send_key(win, Key::Escape);
            assert!(
                toast_dismissed.get() && !state.get_toast_visible(),
                "Pressing Escape while dismiss-btn is focused should dismiss the toast"
            );

            switched_tab.set(-1);
            send_key(win, Key::Return);
            assert_eq!(
                switched_tab.get(),
                6,
                "Dismissing toast from focused dismiss-btn via Escape should restore focus to active sidebar NavItem"
            );
        });
    }

    #[test]
    fn text_scale_doubles_theme_typography_tokens_at_200_percent() {
        controller::run_on_slint_thread(|ui| {
            let state = ui.global::<AppState>();
            let theme = ui.global::<Theme>();

            // Default 1.0 scale
            state.set_text_scale(1.0);
            assert!((theme.get_font_xs() - 11.0).abs() < 0.01);
            assert!((theme.get_font_sm() - 12.0).abs() < 0.01);
            assert!((theme.get_font_body() - 14.0).abs() < 0.01);
            assert!((theme.get_font_subhead() - 15.0).abs() < 0.01);
            assert!((theme.get_font_title() - 18.0).abs() < 0.01);
            assert!((theme.get_font_kpi() - 16.0).abs() < 0.01);

            // 200% scale (2.0) doubles all six Theme typography tokens
            state.set_text_scale(2.0);
            assert!((theme.get_font_xs() - 22.0).abs() < 0.01);
            assert!((theme.get_font_sm() - 24.0).abs() < 0.01);
            assert!((theme.get_font_body() - 28.0).abs() < 0.01);
            assert!((theme.get_font_subhead() - 30.0).abs() < 0.01);
            assert!((theme.get_font_title() - 36.0).abs() < 0.01);
            assert!((theme.get_font_kpi() - 32.0).abs() < 0.01);

            // Clamping prevents out-of-range values from breaking typography
            state.set_text_scale(0.25);
            assert!((theme.get_font_body() - 14.0).abs() < 0.01);
            state.set_text_scale(4.0);
            assert!((theme.get_font_body() - 28.0).abs() < 0.01);
        });
    }

    #[test]
    fn narrow_viewport_collapses_sidebar_and_renders_all_tabs_at_200_percent_scale() {
        use slint::{ModelRc, VecModel};

        controller::run_on_slint_thread(|ui| {
            let win = ui.window();
            let state = ui.global::<AppState>();

            // Populate realistic long strings across operational fields to exercise word-wrap
            state.set_banner_ok(false);
            state.set_banner_text(
                "Quota exceeded for GPUS_ALL_REGIONS in asia-southeast1-a: request increase in Google Cloud Console before launching."
                    .into(),
            );
            state.set_env_path("/very/long/workspace/path/to/cloudrig/configuration/.env".into());
            state.set_active_target_name("cloudrig-high-performance-gaming-box-01".into());
            state.set_active_target_location("asia-southeast1-a".into());
            state.set_active_target_source("Selected".into());
            state.set_active_vm_count(2);
            state.set_cloud_auth_ready(false);
            state.set_log_error_count(3);

            state.set_has_quota_report(true);
            state.set_quota_rows(ModelRc::new(VecModel::from(vec![QuotaRow {
                label: "NVIDIA L4 GPUs (PREEMPTIBLE_NVIDIA_L4_GPUS)".into(),
                scope: "asia-southeast1".into(),
                limit_text: "0".into(),
                usage_text: "0 / 1 required".into(),
                ok: false,
                note: "Spot GPU quota is 0 in this region; request a quota increase to at least 1."
                    .into(),
            }])));

            state.set_gpu_presets(ModelRc::new(VecModel::from(vec![GpuPresetRow {
                machine_type: "g2-standard-8".into(),
                gpu_type: "nvidia-l4".into(),
                gpu_label: "1x NVIDIA L4 (24 GB VRAM) · 8 vCPU · 32 GB RAM".into(),
                spot_price: "RM 1.12/hr".into(),
                ondemand_price: "RM 3.85/hr".into(),
                source_label: "Live".into(),
                live_price: true,
                selected: true,
            }])));

            state.set_all_logs(ModelRc::new(VecModel::from(vec![
                LogRow {
                    text: "[2026-12-15 13:45:00] Backend CLI returned quota failure for PREEMPTIBLE_NVIDIA_L4_GPUS in asia-southeast1-a".into(),
                    level: "error".into(),
                },
                LogRow {
                    text: "[2026-12-15 13:45:01] Retrying discovery sync with updated credentials".into(),
                    level: "info".into(),
                },
            ])));
            state.set_log_total_count(2);
            state.set_log_shown_count(2);

            // Wide viewport (>= 840px): sidebar is inline, compact-layout is false
            win.set_size(slint::LogicalSize::new(1140.0, 760.0));
            assert!(!ui.get_compact_layout());

            // Narrow viewport (480x420) at 200% text scale: sidebar collapses automatically
            state.set_text_scale(2.0);
            win.set_size(slint::LogicalSize::new(480.0, 420.0));
            assert!(ui.get_compact_layout());

            // Opening and closing the collapsible sidebar drawer via state & Escape
            state.set_sidebar_drawer_open(true);
            assert!(state.get_sidebar_drawer_open());
            send_key(win, Key::Escape);
            assert!(
                !state.get_sidebar_drawer_open(),
                "Escape should close the collapsible sidebar drawer"
            );

            // Re-open drawer, then widen above 840px: drawer must auto-close
            state.set_sidebar_drawer_open(true);
            win.set_size(slint::LogicalSize::new(920.0, 620.0));
            let _ = win
                .take_snapshot()
                .expect("wide viewport snapshot should flush changed callbacks");
            assert!(!ui.get_compact_layout());
            assert!(
                !state.get_sidebar_drawer_open(),
                "Widening above 840px should automatically close the sidebar drawer"
            );

            // Render all 7 tabs at 480x620 and 200% text scale (including LogsTab flexible viewport)
            win.set_size(slint::LogicalSize::new(480.0, 620.0));
            for tab in 0..=6 {
                state.set_active_tab(tab);
                let snapshot = win
                    .take_snapshot()
                    .expect("headless snapshot should succeed");
                assert_eq!(snapshot.width(), 480);
                assert_eq!(snapshot.height(), 620);
            }

            // Verify bounded responsive overlays at 480x420 and 200% text scale
            win.set_size(slint::LogicalSize::new(480.0, 420.0));
            state.set_toast_text(
                "Long notification message verifying bounded responsive toast width at 480px"
                    .into(),
            );
            state.set_toast_visible(true);
            state.set_confirm_action_open(true);
            let overlay_snap = win
                .take_snapshot()
                .expect("overlay snapshot at 480x420 should succeed");
            assert_eq!(overlay_snap.width(), 480);
            assert_eq!(overlay_snap.height(), 420);
        });
    }
}

#[cfg(test)]
mod layout_tests {
    use super::*;
    use slint::platform::{Key, WindowEvent};
    use std::fs;
    use std::path::{Path, PathBuf};

    fn collect_slint_files(dir: &Path, out: &mut Vec<PathBuf>) {
        let mut entries: Vec<_> = fs::read_dir(dir)
            .expect("ui directory should be readable")
            .map(|e| e.expect("dir entry").path())
            .collect();
        entries.sort();
        for path in entries {
            if path.is_dir() {
                collect_slint_files(&path, out);
            } else if path.extension().and_then(|s| s.to_str()) == Some("slint") {
                out.push(path);
            }
        }
    }

    fn parse_px_property(line: &str, prop: &str) -> Option<f32> {
        let trimmed = line.trim();
        let needle = format!("{prop}:");
        let idx = trimmed.find(&needle)?;
        // Ensure property name isn't a suffix of another property like `min-height:`
        if idx > 0 {
            let prev = trimmed.as_bytes()[idx - 1];
            if prev.is_ascii_alphanumeric() || prev == b'-' || prev == b'_' {
                return None;
            }
        }
        let rest = trimmed[idx + needle.len()..].trim();
        let px_idx = rest.find("px")?;
        let num_str = rest[..px_idx].trim();
        num_str.parse::<f32>().ok()
    }

    #[test]
    fn no_fixed_control_heights_or_hardcoded_y_offsets_in_slint_ui() {
        let ui_dir = Path::new(env!("CARGO_MANIFEST_DIR")).join("ui");
        let mut files = Vec::new();
        collect_slint_files(&ui_dir, &mut files);
        assert!(!files.is_empty(), "expected .slint files under gui/ui/");

        let mut violations = Vec::new();
        for file in files {
            let rel = file
                .strip_prefix(&ui_dir)
                .unwrap_or(&file)
                .to_string_lossy()
                .replace('\\', "/");
            let content = fs::read_to_string(&file).expect("read .slint file");
            let lines: Vec<&str> = content.lines().collect();

            for (i, line) in lines.iter().enumerate() {
                if let Some(h) = parse_px_property(line, "height") {
                    if h >= 20.0 {
                        let context_start = i.saturating_sub(4);
                        let context = lines[context_start..=i].join("\n");
                        let is_allowed_icon = (rel == "app.slint"
                            && context.contains("assets/logo.svg"))
                            || (rel == "components.slint" && context.contains("width: 3px;"))
                            || (rel == "components.slint"
                                && context.contains("width: 20px;")
                                && context.contains("show-alert-icon"))
                            || (rel == "tabs/home_tab.slint"
                                && (context.contains("width: 20px;")
                                    || context.contains("width: 22px;"))
                                && lines
                                    .get(i + 1)
                                    .is_some_and(|next| next.contains("border-radius:")));
                        if !is_allowed_icon {
                            violations.push(format!(
                                "{}:{}: fixed height {}px on non-icon control ({})",
                                rel,
                                i + 1,
                                h,
                                line.trim()
                            ));
                        }
                    }
                }

                if let Some(y) = parse_px_property(line, "y") {
                    if y > 2.0 {
                        violations.push(format!(
                            "{}:{}: hardcoded y offset {}px ({})",
                            rel,
                            i + 1,
                            y,
                            line.trim()
                        ));
                    }
                }
            }
        }

        assert!(
            violations.is_empty(),
            "Found fixed height or hardcoded y-offset violations:\n{}",
            violations.join("\n")
        );
    }

    fn extract_block(src: &str, start_idx: usize) -> &str {
        let open = src[start_idx..]
            .find('{')
            .map(|o| start_idx + o)
            .expect("expected '{'");
        let mut depth = 0usize;
        let mut in_string = false;
        let mut escaped = false;
        for (offset, ch) in src[open..].char_indices() {
            if in_string {
                if escaped {
                    escaped = false;
                } else if ch == '\\' {
                    escaped = true;
                } else if ch == '"' {
                    in_string = false;
                }
                continue;
            }
            match ch {
                '"' => in_string = true,
                '{' => depth += 1,
                '}' => {
                    depth -= 1;
                    if depth == 0 {
                        return &src[open + 1..open + offset];
                    }
                }
                _ => {}
            }
        }
        panic!("unbalanced braces in Slint block");
    }

    fn extract_direct_child_blocks(block: &str) -> Vec<&str> {
        let mut children = Vec::new();
        let mut depth = 0usize;
        let mut child_start = None;
        let mut in_string = false;
        let mut escaped = false;
        for (idx, ch) in block.char_indices() {
            if in_string {
                if escaped {
                    escaped = false;
                } else if ch == '\\' {
                    escaped = true;
                } else if ch == '"' {
                    in_string = false;
                }
                continue;
            }
            match ch {
                '"' => in_string = true,
                '{' => {
                    if depth == 0 {
                        child_start = Some(idx + 1);
                    }
                    depth += 1;
                }
                '}' => {
                    depth -= 1;
                    if depth == 0 {
                        if let Some(start) = child_start.take() {
                            children.push(&block[start..idx]);
                        }
                    }
                }
                _ => {}
            }
        }
        children
    }

    fn extract_col_sizing(child_block: &str) -> String {
        // Inspect only top-level properties of the direct child (ignore nested blocks)
        let mut depth = 0usize;
        let mut top_level = String::new();
        for ch in child_block.chars() {
            match ch {
                '{' => depth += 1,
                '}' => depth = depth.saturating_sub(1),
                _ if depth == 0 => top_level.push(ch),
                _ => {}
            }
        }
        for stmt in top_level.split(';') {
            let s = stmt.trim();
            if let Some(rest) = s.strip_prefix("width:") {
                return format!("width:{}", rest.trim());
            }
            if let Some(rest) = s.strip_prefix("horizontal-stretch:") {
                return format!("stretch:{}", rest.trim());
            }
        }
        "auto".to_string()
    }

    #[test]
    fn data_table_header_and_row_column_widths_match() {
        let tabs_dir = Path::new(env!("CARGO_MANIFEST_DIR")).join("ui/tabs");
        let mut files = Vec::new();
        collect_slint_files(&tabs_dir, &mut files);

        let mut checked_tables = 0usize;
        for file in files {
            let content = fs::read_to_string(&file).expect("read tab .slint");
            let mut search_from = 0usize;
            while let Some(pos) = content[search_from..].find("DataTable {") {
                let table_start = search_from + pos;
                let table_body = extract_block(&content, table_start);

                let header_pos = table_body
                    .find("HorizontalLayout {")
                    .expect("DataTable should have a header HorizontalLayout");
                let header_body = extract_block(table_body, header_pos);
                let header_cols: Vec<String> = extract_direct_child_blocks(header_body)
                    .into_iter()
                    .map(extract_col_sizing)
                    .collect();

                let row_pos = table_body
                    .find("DataTableRow {")
                    .expect("DataTable should have a DataTableRow");
                let row_body = extract_block(table_body, row_pos);
                let desktop_row_body =
                    if let Some(rel_pos) = row_body.find("if !root.compact : HorizontalLayout {") {
                        extract_block(row_body, rel_pos)
                    } else {
                        row_body
                    };
                let row_cols: Vec<String> = extract_direct_child_blocks(desktop_row_body)
                    .into_iter()
                    .map(extract_col_sizing)
                    .collect();

                assert_eq!(
                    header_cols,
                    row_cols,
                    "DataTable column sizing mismatch in {}",
                    file.display()
                );
                checked_tables += 1;
                search_from = table_start + "DataTable {".len();
            }
        }

        assert!(
            checked_tables >= 3,
            "expected at least 3 DataTables (machine, safety, config), checked {checked_tables}"
        );
    }

    #[test]
    fn responsive_layouts_and_wrapping_controls_configured() {
        let ui_dir = Path::new(env!("CARGO_MANIFEST_DIR")).join("ui");
        let app = fs::read_to_string(ui_dir.join("app.slint")).expect("read app.slint");
        let components =
            fs::read_to_string(ui_dir.join("components.slint")).expect("read components.slint");
        let spending = fs::read_to_string(ui_dir.join("tabs/spending_tab.slint"))
            .expect("read spending_tab.slint");
        let home =
            fs::read_to_string(ui_dir.join("tabs/home_tab.slint")).expect("read home_tab.slint");
        let machine = fs::read_to_string(ui_dir.join("tabs/machine_tab.slint"))
            .expect("read machine_tab.slint");
        let safety = fs::read_to_string(ui_dir.join("tabs/safety_tab.slint"))
            .expect("read safety_tab.slint");

        // #235 ConfirmActionModal replaces the legacy destroy modal; keep #232's narrow-safe width.
        assert!(components.contains("min(560px, root.width - 48px)"));
        assert!(components.contains("option-checkbox := CheckBox"));
        // #236 responsive shell collapses below 840px; tabs reflow via `root.compact`.
        assert!(app.contains("out property <bool> compact-layout: root.width < 840px;"));
        assert!(!app.contains("y: 15px;"));

        assert!(!spending.contains("input-width: 280px;"));
        assert!(spending.contains("root.compact"));
        assert!(home.contains("root.compact") || home.contains("compact"));
        assert!(machine.contains("root.compact"));
        assert!(safety.contains("text: q.note;"));
        assert!(safety.contains("wrap: word-wrap;"));
    }

    #[test]
    fn destroy_modal_checkbox_and_tabs_work_at_920x620() {
        controller::run_on_slint_thread(|ui| {
            let win = ui.window();
            win.set_size(slint::LogicalSize::new(920.0, 620.0));

            let state = ui.global::<AppState>();

            // Exercise every tab at 920x620 (2x2 KPI reflow) and 1140x760 (4-column KPI strip)
            for tab in 0..=6 {
                state.set_active_tab(tab);
            }
            win.set_size(slint::LogicalSize::new(1140.0, 760.0));
            for tab in 0..=6 {
                state.set_active_tab(tab);
            }
            win.set_size(slint::LogicalSize::new(920.0, 620.0));

            // Verify destroy modal focus trap & Space toggle on confirm-destroy-checkbox in both GCP and AWS modes
            for provider_idx in [0, 1] {
                state.set_provider_index(provider_idx);
                state.set_confirm_action_title("Confirm Delete Cloud VM".into());
                state.set_confirm_action_variant("danger".into());
                state.set_confirm_action_show_checkbox(true);
                state.set_confirm_action_checkbox_label(
                    "Include disks and related resources".into(),
                );
                state.set_confirm_action_checkbox_checked(false);
                state.set_confirm_action_open(true);

                // Cancel -> Yes, Delete VM -> confirm-destroy-checkbox
                for key in [Key::Tab, Key::Tab, Key::Space] {
                    let text: slint::SharedString = key.into();
                    win.dispatch_event(WindowEvent::KeyPressed { text: text.clone() });
                    win.dispatch_event(WindowEvent::KeyReleased { text });
                }
                assert!(
                    state.get_confirm_action_checkbox_checked(),
                    "Space on focused confirm-destroy-checkbox should toggle destroy_include_resources for provider {provider_idx}"
                );

                // Escape closes modal and resets checkbox
                let esc: slint::SharedString = Key::Escape.into();
                win.dispatch_event(WindowEvent::KeyPressed { text: esc.clone() });
                win.dispatch_event(WindowEvent::KeyReleased { text: esc });
                assert!(!state.get_confirm_action_open());
                assert!(!state.get_confirm_action_checkbox_checked());
            }
        });
    }

    #[test]
    fn semantic_wrappers_tab_headers_and_data_tables_smoke_and_keyboard() {
        use crate::a11y_tests::send_key;
        use std::cell::{Cell, RefCell};
        use std::rc::Rc;
        controller::run_on_slint_thread(|ui| {
            let win = ui.window();
            win.set_size(slint::LogicalSize::new(1160.0, 760.0));

            let state = ui.global::<AppState>();
            let logic = ui.global::<AppLogic>();

            let config_section_selected = Rc::new(Cell::new(-1));
            let log_filter_selected = Rc::new(Cell::new(-1));
            let active_vm_selected = Rc::new(RefCell::new(String::new()));

            {
                let config_section_selected = config_section_selected.clone();
                let ui_weak = ui.as_weak();
                logic.on_request_config_section(move |idx| {
                    config_section_selected.set(idx);
                    if let Some(w) = ui_weak.upgrade() {
                        w.global::<AppState>().set_config_section(idx);
                    }
                });
            }
            {
                let log_filter_selected = log_filter_selected.clone();
                let ui_weak = ui.as_weak();
                logic.on_select_log_filter(move |idx| {
                    log_filter_selected.set(idx);
                    if let Some(w) = ui_weak.upgrade() {
                        w.global::<AppState>().set_log_filter_index(idx);
                    }
                });
            }
            {
                let active_vm_selected = active_vm_selected.clone();
                logic.on_select_active_vm(move |name| {
                    *active_vm_selected.borrow_mut() = name.to_string();
                });
            }

            // Exercise NavItem accessible-badge states across Home, Setup, Config, and Logs
            state.set_active_vm_count(2);
            state.set_cloud_auth_ready(false);
            state.set_gcp_dirty(true);
            assert!(state.get_has_unsaved_changes());
            state.set_log_error_count(1);
            state.set_cloud_synced(true);
            state.set_cloud_syncing(false);

            // Populate SpendingTab Active VMs DataTable
            let vms = slint::ModelRc::new(slint::VecModel::from(vec![
                ActiveVmRow {
                    name: "rig-l4-spot-01".into(),
                    location: "asia-southeast1-b".into(),
                    instance_id: "1001".into(),
                    machine_type: "g2-standard-4".into(),
                    status: "RUNNING".into(),
                    running: true,
                    ip: "100.64.0.10".into(),
                    hourly_rate: "RM 1.15/hr".into(),
                    selected: true,
                },
                ActiveVmRow {
                    name: "rig-l4-spot-02".into(),
                    location: "asia-southeast1-c".into(),
                    instance_id: "1002".into(),
                    machine_type: "g2-standard-4".into(),
                    status: "TERMINATED".into(),
                    running: false,
                    ip: "".into(),
                    hourly_rate: "RM 0.00/hr".into(),
                    selected: false,
                },
            ]));
            state.set_active_vms(vms);

            // Populate SafetyTab Cloud Resource Inventory DataTable
            let resources = slint::ModelRc::new(slint::VecModel::from(vec![
                ResourceRow {
                    kind: "Disk".into(),
                    name: "rig-l4-spot-01".into(),
                    location: "asia-southeast1-b".into(),
                    detail: "200 GB pd-balanced · asia-southeast1-b".into(),
                    status: "READY".into(),
                    warn: false,
                    can_delete: false,
                },
                ResourceRow {
                    kind: "Snapshot".into(),
                    name: "rig-backup-01".into(),
                    location: "asia-southeast1".into(),
                    detail: "120 GB · asia-southeast1".into(),
                    status: "BILLING".into(),
                    warn: true,
                    can_delete: true,
                },
            ]));
            state.set_resource_inventory(resources);

            // Traverse all 7 tabs to ensure level-2 headers, SegmentedGroups, and DataTables mount cleanly
            for tab in 0..=6 {
                state.set_active_tab(tab);
                if tab == 2 {
                    state.set_machine_show_all(false);
                    for step in 0..=3 {
                        state.set_machine_wizard_step(step);
                    }
                    state.set_machine_show_all(true);
                }
            }

            // Switch to ConfigTab (5) and verify keyboard activation inside its SegmentedGroup
            state.set_active_tab(5);
            state.set_config_section(0);
            state.set_backend_ok(true);
            state.set_busy(false);
            let mut switched_config_section = false;
            for _ in 0..30 {
                send_key(win, Key::Tab);
                send_key(win, Key::Return);
                if config_section_selected.get() == 1 {
                    switched_config_section = true;
                    break;
                }
            }
            assert!(
                switched_config_section,
                "Tools & Updates SegmentedOption inside ConfigTab SegmentedGroup should activate via keyboard"
            );

            // Switch to LogsTab (6) and verify error pluralization state
            state.set_active_tab(6);
            state.set_log_error_count(3);
            let mut selected_filter = false;
            for _ in 0..30 {
                send_key(win, Key::Tab);
                send_key(win, Key::Space);
                if log_filter_selected.get() > 0 {
                    selected_filter = true;
                    break;
                }
            }
            assert!(
                selected_filter,
                "Filter SegmentedOption inside LogsTab SegmentedGroup should activate via keyboard"
            );
        });
    }
}
