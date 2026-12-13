#![cfg_attr(not(debug_assertions), windows_subsystem = "windows")]

mod backend;
mod controller;
mod regions;
mod state;
mod updater;

slint::include_modules!();

pub const APP_VERSION: &str = match option_env!("CLOUDRIG_VERSION") {
    Some(v) => v,
    None => concat!("v", env!("CARGO_PKG_VERSION")),
};

use slint::{ComponentHandle, Timer, TimerMode};
use std::rc::Rc;
use std::time::Duration;

fn main() -> Result<(), slint::PlatformError> {
    updater::cleanup_old_binary();

    let ui = AppWindow::new()?;
    const ICON_RGBA_64: &[u8] = include_bytes!(concat!(env!("OUT_DIR"), "/cloudrig_icon_64.rgba"));
    let icon_buf = slint::SharedPixelBuffer::<slint::Rgba8Pixel>::clone_from_slice(
        ICON_RGBA_64,
        64,
        64,
    );
    ui.set_window_icon(slint::Image::from_rgba8(icon_buf));
    let controller = controller::AppController::init_and_bind(&ui);

    // Poll backend channel and update live 1s session timer on the UI thread
    let poll_timer = Timer::default();
    let ui_weak = ui.as_weak();
    let ctrl_ref = Rc::clone(&controller);
    poll_timer.start(
        TimerMode::Repeated,
        Duration::from_millis(100),
        move || {
            if let Some(window) = ui_weak.upgrade() {
                ctrl_ref.borrow_mut().poll_events(&window);
            }
        },
    );

    ui.run()
}

#[cfg(test)]
mod a11y_tests {
    use super::*;
    use slint::platform::{
        software_renderer::{MinimalSoftwareWindow, RepaintBufferType},
        Key, Platform, WindowAdapter, WindowEvent,
    };
    use std::cell::{Cell, RefCell};
    use std::rc::Rc;

    struct TestPlatform {
        window: Rc<MinimalSoftwareWindow>,
    }

    impl Platform for TestPlatform {
        fn create_window_adapter(
            &self,
        ) -> Result<Rc<dyn WindowAdapter>, slint::PlatformError> {
            Ok(self.window.clone())
        }
    }

    fn send_key(window: &MinimalSoftwareWindow, text: impl Into<slint::SharedString>) {
        let text = text.into();
        window.dispatch_event(WindowEvent::KeyPressed { text: text.clone() });
        window.dispatch_event(WindowEvent::KeyReleased { text });
    }

    fn maybe_save_ppm(window: &MinimalSoftwareWindow, name: &str) {
        if std::env::var("CAPTURE_A11Y_SCREENSHOTS").is_err() {
            return;
        }
        let width: usize = 1140;
        let height: usize = 760;
        let mut buffer = vec![slint::Rgb8Pixel::default(); width * height];
        window.draw_if_needed(|renderer| {
            renderer.render(&mut buffer, width);
        });
        let mut ppm = format!("P6\n{} {}\n255\n", width, height).into_bytes();
        ppm.reserve(width * height * 3);
        for px in &buffer {
            ppm.push(px.r);
            ppm.push(px.g);
            ppm.push(px.b);
        }
        let path = format!("/tmp/{name}.ppm");
        std::fs::write(&path, ppm).expect("failed to write screenshot PPM");
    }

    #[test]
    fn keyboard_navigation_and_activation_across_custom_controls() {
        let window = MinimalSoftwareWindow::new(RepaintBufferType::NewBuffer);
        window.set_size(slint::PhysicalSize::new(1140, 760));
        let _ = slint::platform::set_platform(Box::new(TestPlatform {
            window: window.clone(),
        }));

        let ui = AppWindow::new().expect("AppWindow should initialize");
        let state = ui.global::<AppState>();
        let logic = ui.global::<AppLogic>();

        let selected_provider = Rc::new(Cell::new(-1));
        let selected_currency = Rc::new(Cell::new(-1));
        let sync_count = Rc::new(Cell::new(0));
        let toast_dismissed = Rc::new(Cell::new(false));
        let destroyed_with_resources = Rc::new(RefCell::new(None::<bool>));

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

        // Initial render so layout and focus chain are materialized
        window.draw_if_needed(|renderer| {
            let mut buf = vec![slint::Rgb8Pixel::default(); 1140 * 760];
            renderer.render(&mut buf, 1140);
        });

        // 1. Sidebar NavItem traversal with Tab, Shift+Tab, Return, and Space
        assert_eq!(state.get_active_tab(), 0);
        send_key(&window, Key::Tab); // Focus NavItem: Home (0)
        send_key(&window, Key::Tab); // Focus NavItem: Machine (1)
        maybe_save_ppm(&window, "a11y_focus_nav_item");
        send_key(&window, Key::Return);
        assert_eq!(state.get_active_tab(), 1, "Return on Machine NavItem should switch to tab 1");

        send_key(&window, Key::Tab); // Focus NavItem: Safety (2)
        send_key(&window, Key::Space);
        assert_eq!(state.get_active_tab(), 2, "Space on Safety NavItem should switch to tab 2");

        send_key(&window, Key::Tab); // Spending (3)
        send_key(&window, Key::Tab); // Config (4)
        send_key(&window, Key::Tab); // Logs (5)
        send_key(&window, Key::Return);
        assert_eq!(state.get_active_tab(), 5, "Return on Logs NavItem should switch to tab 5");

        send_key(&window, Key::Backtab); // Shift+Tab back to Config (4)
        send_key(&window, Key::Space);
        assert_eq!(state.get_active_tab(), 4, "Shift+Tab + Space should switch back to Config tab 4");

        // Advance back to Logs (5), then into top bar SegmentedOption controls
        send_key(&window, Key::Tab); // Logs (5)
        send_key(&window, Key::Tab); // SegmentedOption: GCP Spot GPU
        send_key(&window, Key::Tab); // SegmentedOption: AWS Spot GPU
        maybe_save_ppm(&window, "a11y_focus_segmented_option");
        send_key(&window, Key::Space);
        assert_eq!(selected_provider.get(), 1, "Space on AWS Spot GPU should invoke select-provider(1)");

        send_key(&window, Key::Tab); // SegmentedOption: RM
        send_key(&window, Key::Tab); // SegmentedOption: USD
        send_key(&window, Key::Return);
        assert_eq!(selected_currency.get(), 1, "Return on USD should invoke select-currency(1)");

        // 2. Disabled ActionButton must be excluded from keyboard focus & activation
        state.set_backend_ok(false); // Disables "Sync Cloud" ActionButton
        send_key(&window, Key::Tab); // Should skip disabled Sync Cloud button
        send_key(&window, Key::Return);
        send_key(&window, Key::Space);
        assert_eq!(sync_count.get(), 0, "Disabled Sync Cloud ActionButton must not activate via keyboard");

        // Re-enable Sync Cloud; Backtab from the first ConfigTab control lands directly on Sync Cloud
        state.set_backend_ok(true);
        state.set_busy(false);
        send_key(&window, Key::Backtab);
        maybe_save_ppm(&window, "a11y_focus_action_button_primary");
        send_key(&window, Key::Return);
        assert_eq!(sync_count.get(), 1, "Enabled Sync Cloud ActionButton should activate on Return");

        // 3. Toast dismiss icon-only ActionButton ("×" with accessible-name "Dismiss notification")
        state.set_toast_text("Settings saved".into());
        state.set_toast_ok(true);
        state.set_toast_visible(true);
        // Switch to Home tab so focus chain is compact and predictable
        state.set_active_tab(0);
        window.draw_if_needed(|renderer| {
            let mut buf = vec![slint::Rgb8Pixel::default(); 1140 * 760];
            renderer.render(&mut buf, 1140);
        });
        // Tab until the toast dismiss button is activated (bounded loop)
        for _ in 0..80 {
            send_key(&window, Key::Tab);
            if !toast_dismissed.get() {
                // Check if pressing Space dismisses the toast once focused on it
                // We only want to press Space when we're near the toast; instead test directly:
                // Since toast is at the end of AppWindow, Backtab from NavItem 0 wraps straight to it!
                break;
            }
        }
        // Reset focus cleanly: open a fresh traversal via Backtab from start or search
        // Tab through until Backtab lands on toast dismiss button:
        let mut found_toast = false;
        for _ in 0..80 {
            send_key(&window, Key::Backtab);
            if state.get_toast_visible() {
                maybe_save_ppm(&window, "a11y_focus_toast_dismiss");
                send_key(&window, Key::Return);
                if toast_dismissed.get() {
                    found_toast = true;
                    break;
                }
            }
        }
        assert!(found_toast, "Toast dismiss ActionButton should be reachable and activatable via keyboard");

        // 4. Destroy VM modal keyboard workflow (Cancel and Yes, Delete VM)
        // After the toast was dismissed, no element is focused; opening the modal places
        // "Cancel" and "Yes, Delete VM" at the end of the focus chain.
        state.set_confirm_destroy_open(true);
        window.draw_if_needed(|renderer| {
            let mut buf = vec![slint::Rgb8Pixel::default(); 1140 * 760];
            renderer.render(&mut buf, 1140);
        });
        send_key(&window, Key::Backtab); // Focus "Yes, Delete VM" (danger ActionButton)
        maybe_save_ppm(&window, "a11y_focus_modal_danger");
        send_key(&window, Key::Backtab); // Focus "Cancel" (secondary ActionButton)
        send_key(&window, Key::Return);
        assert!(
            !state.get_confirm_destroy_open() && destroyed_with_resources.borrow().is_none(),
            "Cancel ActionButton in destroy modal should close modal via Return without destroying VM"
        );

        // Reopen modal and activate "Yes, Delete VM" with Space
        state.set_confirm_destroy_open(true);
        window.draw_if_needed(|renderer| {
            let mut buf = vec![slint::Rgb8Pixel::default(); 1140 * 760];
            renderer.render(&mut buf, 1140);
        });
        send_key(&window, Key::Backtab); // Focus "Yes, Delete VM"
        send_key(&window, Key::Space);
        assert_eq!(
            *destroyed_with_resources.borrow(),
            Some(false),
            "Danger ActionButton in destroy modal should activate via Space"
        );
        assert!(
            !state.get_confirm_destroy_open(),
            "Confirming destroy should close modal"
        );
    }
}
