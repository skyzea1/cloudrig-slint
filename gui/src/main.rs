#![cfg_attr(not(debug_assertions), windows_subsystem = "windows")]

mod backend;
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
mod a11y_tests {
    use super::*;
    use slint::platform::{Key, WindowEvent};
    use std::cell::{Cell, RefCell};
    use std::rc::Rc;

    fn send_key(window: &slint::Window, text: impl Into<slint::SharedString>) {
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
                logic.on_confirm_destroy_box(move |include_res| {
                    *destroyed_with_resources.borrow_mut() = Some(include_res);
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

            // 4. Confirm Delete Cloud VM modal FocusScope:
            //    initial focus on Cancel, Escape dismissal, Tab/Backtab trap, and Space activation.
            state.set_confirm_destroy_open(true);
            send_key(win, Key::Return);
            assert!(
                !state.get_confirm_destroy_open() && destroyed_with_resources.borrow().is_none(),
                "Initial focus on Cancel should close modal via Return without destroying VM"
            );

            // Reopen modal and dismiss via Escape
            state.set_confirm_destroy_open(true);
            send_key(win, Key::Escape);
            assert!(
                !state.get_confirm_destroy_open() && destroyed_with_resources.borrow().is_none(),
                "Escape should dismiss Confirm Delete Cloud VM modal without destroying VM"
            );

            // Reopen modal and verify Tab/Backtab focus trap wraps across Cancel -> Yes, Delete VM -> CheckBox -> Cancel
            state.set_confirm_destroy_open(true);
            send_key(win, Key::Tab); // Cancel -> Yes, Delete VM
            send_key(win, Key::Tab); // Yes, Delete VM -> CheckBox
            send_key(win, Key::Tab); // CheckBox -> Cancel (wrapped inside modal)
            send_key(win, Key::Backtab); // Cancel -> CheckBox
            send_key(win, Key::Backtab); // CheckBox -> Yes, Delete VM
            send_key(win, Key::Space);
            assert_eq!(
                *destroyed_with_resources.borrow(),
                Some(false),
                "Danger ActionButton in destroy modal should activate via Space after Tab/Backtab trap traversal"
            );
            assert!(
                !state.get_confirm_destroy_open(),
                "Confirming destroy should close modal"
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
    fn semantic_wrappers_tab_headers_and_data_tables_smoke_and_keyboard() {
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
            state.set_deps_all_ready(true);
            state.set_cloud_auth_ready(false);
            state.set_tailscale_key_ready(false);
            assert!(state.get_setup_incomplete());
            assert_eq!(state.get_setup_remaining_count(), 2);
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
