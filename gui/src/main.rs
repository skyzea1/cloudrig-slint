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
