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
mod tests {
    use super::*;
    use slint::platform::software_renderer::{MinimalSoftwareWindow, RepaintBufferType};
    use slint::platform::{Key, PointerEventButton, WindowEvent};
    use slint::{LogicalPosition, PhysicalSize, SharedString};
    use std::cell::{Cell, RefCell};
    use std::rc::Rc;

    struct TestPlatform {
        window: Rc<MinimalSoftwareWindow>,
    }

    impl slint::platform::Platform for TestPlatform {
        fn create_window_adapter(
            &self,
        ) -> Result<Rc<dyn slint::platform::WindowAdapter>, slint::PlatformError> {
            Ok(self.window.clone())
        }
    }

    fn init_test_platform() -> Rc<MinimalSoftwareWindow> {
        thread_local! {
            static WINDOW: RefCell<Option<Rc<MinimalSoftwareWindow>>> = const { RefCell::new(None) };
        }
        WINDOW.with(|cell| {
            if let Some(w) = cell.borrow().as_ref() {
                return w.clone();
            }
            let window = MinimalSoftwareWindow::new(RepaintBufferType::NewBuffer);
            window.set_size(PhysicalSize::new(1140, 760));
            slint::platform::set_platform(Box::new(TestPlatform {
                window: window.clone(),
            }))
            .expect("failed to set test platform");
            *cell.borrow_mut() = Some(window.clone());
            window
        })
    }

    fn pump(window: &Rc<MinimalSoftwareWindow>) {
        slint::platform::update_timers_and_animations();
        let mut buf = vec![slint::platform::software_renderer::Rgb565Pixel(0); 1140 * 760];
        window.draw_if_needed(|renderer| {
            renderer.render(&mut buf, 1140);
        });
        slint::platform::update_timers_and_animations();
    }

    fn maybe_capture_ppm(window: &Rc<MinimalSoftwareWindow>, path: &str) {
        if std::env::var_os("CAPTURE_SCREENSHOTS").is_none() {
            return;
        }
        window.request_redraw();
        let mut buf = vec![slint::Rgb8Pixel::new(0, 0, 0); 1140 * 760];
        window.draw_if_needed(|renderer| {
            renderer.render(&mut buf, 1140);
        });
        let mut out = Vec::with_capacity(32 + buf.len() * 3);
        out.extend_from_slice(b"P6\n1140 760\n255\n");
        for px in buf {
            out.push(px.r);
            out.push(px.g);
            out.push(px.b);
        }
        let _ = std::fs::write(path, out);
    }

    fn send_key(window: &Rc<MinimalSoftwareWindow>, key: impl Into<SharedString>) {
        let text = key.into();
        window.dispatch_event(WindowEvent::KeyPressed { text: text.clone() });
        window.dispatch_event(WindowEvent::KeyReleased { text });
        pump(window);
    }

    fn send_shift_tab(window: &Rc<MinimalSoftwareWindow>) {
        let shift: SharedString = Key::Shift.into();
        let tab: SharedString = Key::Tab.into();
        window.dispatch_event(WindowEvent::KeyPressed {
            text: shift.clone(),
        });
        window.dispatch_event(WindowEvent::KeyPressed { text: tab.clone() });
        window.dispatch_event(WindowEvent::KeyReleased { text: tab });
        window.dispatch_event(WindowEvent::KeyReleased { text: shift });
        pump(window);
    }

    fn setup_ui() -> (Rc<MinimalSoftwareWindow>, AppWindow) {
        let window = init_test_platform();
        let ui = AppWindow::new().expect("failed to create AppWindow");
        let state = ui.global::<AppState>();
        state.set_active_tab(0);
        state.set_busy(false);
        state.set_backend_ok(true);
        state.set_vm_missing(false);
        state.set_confirm_destroy_open(false);
        state.set_destroy_include_resources(false);
        pump(&window);
        (window, ui)
    }

    #[test]
    fn modal_focus_trap_keyboard_navigation_and_restoration() {
        let (window, ui) = setup_ui();
        let state = ui.global::<AppState>();
        let logic = ui.global::<AppLogic>();

        let confirmed_calls: Rc<RefCell<Vec<bool>>> = Rc::new(RefCell::new(Vec::new()));
        let sync_calls = Rc::new(Cell::new(0usize));

        {
            let calls = Rc::clone(&confirmed_calls);
            let weak = ui.as_weak();
            logic.on_confirm_destroy_box(move |include_resources| {
                calls.borrow_mut().push(include_resources);
                if let Some(ui) = weak.upgrade() {
                    ui.global::<AppState>().set_vm_missing(true);
                }
            });
        }
        {
            let calls = Rc::clone(&sync_calls);
            logic.on_sync_cloud(move || {
                calls.set(calls.get() + 1);
            });
        }

        // 1. Open modal -> initial focus must land on Cancel (safe button)
        state.set_confirm_destroy_open(true);
        pump(&window);
        assert!(state.get_confirm_destroy_open());
        maybe_capture_ppm(&window, "/tmp/modal-focus-cancel.ppm");

        // Pressing Space on Cancel dismisses modal without confirming and restores focus to Delete VM
        send_key(&window, Key::Space);
        assert!(!state.get_confirm_destroy_open());
        assert!(confirmed_calls.borrow().is_empty());
        maybe_capture_ppm(&window, "/tmp/home-focus-delete-vm.ppm");

        // 2. Focus was restored to Delete VM ActionButton -> pressing Return re-opens modal!
        send_key(&window, Key::Return);
        assert!(
            state.get_confirm_destroy_open(),
            "Return on restored Delete VM button should re-open modal"
        );

        // 3. Tab cycles strictly inside modal: Cancel -> Confirm -> CheckBox -> Cancel
        // Currently on Cancel; Tab -> Confirm; Tab -> CheckBox
        send_key(&window, Key::Tab);
        maybe_capture_ppm(&window, "/tmp/modal-focus-confirm.ppm");
        send_key(&window, Key::Tab);
        // Space on CheckBox toggles destroy-include-resources
        send_key(&window, Key::Space);
        assert!(
            state.get_destroy_include_resources(),
            "Space on CheckBox should toggle destroy-include-resources"
        );

        // 4. Backdrop click outside modal card keeps focus inside modal
        let backdrop_pos = LogicalPosition::new(20.0, 20.0);
        window.dispatch_event(WindowEvent::PointerPressed {
            position: backdrop_pos,
            button: PointerEventButton::Left,
        });
        window.dispatch_event(WindowEvent::PointerReleased {
            position: backdrop_pos,
            button: PointerEventButton::Left,
        });
        pump(&window);
        assert!(
            state.get_confirm_destroy_open(),
            "Clicking backdrop must not close modal"
        );

        // 5. Escape resets destroy-include-resources, closes modal, and restores focus to Delete VM
        send_key(&window, Key::Escape);
        assert!(!state.get_confirm_destroy_open());
        assert!(!state.get_destroy_include_resources());

        // Re-open via Space on restored Delete VM button
        send_key(&window, Key::Space);
        assert!(
            state.get_confirm_destroy_open(),
            "Space on restored Delete VM button should re-open modal"
        );

        // 6. Backtab and Shift+Tab cycle backwards: Cancel -> CheckBox -> Confirm -> Cancel
        send_key(&window, Key::Backtab);
        // Now on CheckBox -> toggle with Space
        send_key(&window, Key::Space);
        assert!(state.get_destroy_include_resources());

        // Shift+Tab from CheckBox -> Confirm
        send_shift_tab(&window);
        // Return on Confirm invokes confirm-destroy-box(true), closes modal, resets checkbox,
        // and because callback sets vm_missing=true (disabling Delete VM), restores focus to Refresh!
        send_key(&window, Key::Return);
        assert!(!state.get_confirm_destroy_open());
        assert!(!state.get_destroy_include_resources());
        assert_eq!(*confirmed_calls.borrow(), vec![true]);

        // 7. Focus fell back to Refresh button -> Return triggers sync_cloud
        send_key(&window, Key::Return);
        assert_eq!(
            sync_calls.get(),
            1,
            "Focus should fall back to Refresh button when Delete VM is disabled"
        );

        // 8. When busy=true disables both Delete VM and Refresh, fallback focuses HomeTab container
        state.set_vm_missing(false);
        state.set_busy(false);
        pump(&window);
        state.set_confirm_destroy_open(true);
        pump(&window);
        state.set_busy(true);
        pump(&window);
        send_key(&window, Key::Escape);
        assert!(!state.get_confirm_destroy_open());
        // Pressing Return on home-focus-fallback must neither reopen modal nor trigger sync_cloud
        send_key(&window, Key::Return);
        assert!(!state.get_confirm_destroy_open());
        assert_eq!(sync_calls.get(), 1);
    }
}
