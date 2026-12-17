//! Local primary monitor detection and launch-target formatting for ConfigTab.

const MIN_RES_WIDTH: u32 = 640;
const MAX_RES_WIDTH: u32 = 7680;
const MIN_RES_HEIGHT: u32 = 480;
const MAX_RES_HEIGHT: u32 = 4320;
const MIN_GAME_FPS: u32 = 24;
const MAX_GAME_FPS: u32 = 240;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct DisplayMode {
    pub width: u32,
    pub height: u32,
    pub refresh_hz: u32,
}

pub fn is_valid_resolution(width: u32, height: u32) -> bool {
    (MIN_RES_WIDTH..=MAX_RES_WIDTH).contains(&width)
        && (MIN_RES_HEIGHT..=MAX_RES_HEIGHT).contains(&height)
}

pub fn parse_resolution(raw: &str) -> Option<(u32, u32)> {
    let trimmed = raw.trim();
    let lower = trimmed.to_ascii_lowercase();
    let (w_str, h_str) = lower.split_once('x')?;
    if w_str.starts_with('0') || h_str.starts_with('0') {
        return None;
    }
    if !w_str.bytes().all(|b| b.is_ascii_digit()) || !h_str.bytes().all(|b| b.is_ascii_digit()) {
        return None;
    }
    let w: u32 = w_str.parse().ok()?;
    let h: u32 = h_str.parse().ok()?;
    if is_valid_resolution(w, h) {
        Some((w, h))
    } else {
        None
    }
}

pub fn sanitize_fps(raw: &str) -> Option<u32> {
    let trimmed = raw.trim();
    if trimmed.is_empty()
        || trimmed.starts_with('0')
        || !trimmed.bytes().all(|b| b.is_ascii_digit())
    {
        return None;
    }
    let fps: u32 = trimmed.parse().ok()?;
    if (MIN_GAME_FPS..=MAX_GAME_FPS).contains(&fps) {
        Some(fps)
    } else {
        None
    }
}

pub fn format_local_monitor(detected: Option<DisplayMode>) -> String {
    match detected {
        Some(mode) if (MIN_GAME_FPS..=MAX_GAME_FPS).contains(&mode.refresh_hz) => {
            format!("{}x{} @ {} Hz", mode.width, mode.height, mode.refresh_hz)
        }
        Some(mode) => format!("{}x{} @ unknown Hz", mode.width, mode.height),
        None => "Not detected (fallback 1920x1080 @ 60 Hz)".to_string(),
    }
}

pub fn format_launch_target(
    game_res: &str,
    game_fps: &str,
    detected: Option<DisplayMode>,
) -> String {
    let auto_res = game_res.trim().eq_ignore_ascii_case("auto");
    let auto_fps = game_fps.trim().eq_ignore_ascii_case("auto");

    let res_text = if auto_res {
        detected
            .filter(|m| is_valid_resolution(m.width, m.height))
            .map(|m| format!("{}x{}", m.width, m.height))
            .unwrap_or_else(|| "1920x1080".to_string())
    } else {
        parse_resolution(game_res)
            .map(|(w, h)| format!("{w}x{h}"))
            .unwrap_or_else(|| "1920x1080".to_string())
    };

    let fps_val = if auto_fps {
        detected
            .map(|m| m.refresh_hz)
            .filter(|&hz| (MIN_GAME_FPS..=MAX_GAME_FPS).contains(&hz))
            .unwrap_or(60)
    } else {
        sanitize_fps(game_fps).unwrap_or(60)
    };

    format!("{res_text} @ {fps_val} FPS")
}

#[cfg_attr(windows, allow(dead_code))]
pub fn parse_xrandr_output(out: &str) -> Option<DisplayMode> {
    let mut primary_mode: Option<DisplayMode> = None;
    let mut fallback_mode: Option<DisplayMode> = None;
    let mut in_connected = false;
    let mut is_primary_output = false;

    for raw_line in out.lines() {
        if raw_line.is_empty() {
            continue;
        }
        let first = raw_line.as_bytes()[0];
        if first != b' ' && first != b'\t' {
            let mut fields = raw_line.split_whitespace();
            let _name = fields.next();
            let state = fields.next();
            let third = fields.next();
            if state == Some("connected") {
                in_connected = true;
                is_primary_output = third == Some("primary");
            } else {
                in_connected = false;
                is_primary_output = false;
            }
            continue;
        }
        if !in_connected {
            continue;
        }
        let mut fields = raw_line.split_whitespace();
        let Some(res_tok) = fields.next() else {
            continue;
        };
        let Some((width, height)) = parse_resolution(res_tok) else {
            continue;
        };
        for tok in fields {
            if !tok.contains('*') {
                continue;
            }
            let cleaned = tok.trim_end_matches(['*', '+']);
            let Ok(hz_float) = cleaned.parse::<f64>() else {
                continue;
            };
            let hz_round = hz_float.round();
            let refresh_hz = if hz_round >= MIN_GAME_FPS as f64 && hz_round <= MAX_GAME_FPS as f64 {
                hz_round as u32
            } else {
                0
            };
            let mode = DisplayMode {
                width,
                height,
                refresh_hz,
            };
            if is_primary_output && primary_mode.is_none() {
                primary_mode = Some(mode);
            } else if fallback_mode.is_none() {
                fallback_mode = Some(mode);
            }
            break;
        }
    }

    primary_mode.or(fallback_mode)
}

#[cfg(windows)]
pub fn detect_primary_display() -> Option<DisplayMode> {
    const ENUM_CURRENT_SETTINGS: u32 = u32::MAX;

    #[repr(C)]
    struct DevModeW {
        dm_device_name: [u16; 32],
        dm_spec_version: u16,
        dm_driver_version: u16,
        dm_size: u16,
        dm_driver_extra: u16,
        dm_fields: u32,
        dm_position_x: i32,
        dm_position_y: i32,
        dm_display_orient: u32,
        dm_display_fixed_out: u32,
        dm_color: i16,
        dm_duplex: i16,
        dm_y_resolution: i16,
        dm_tt_option: i16,
        dm_collate: i16,
        dm_form_name: [u16; 32],
        dm_log_pixels: u16,
        dm_bits_per_pel: u32,
        dm_pels_width: u32,
        dm_pels_height: u32,
        dm_display_flags: u32,
        dm_display_frequency: u32,
        dm_icm_method: u32,
        dm_icm_intent: u32,
        dm_media_type: u32,
        dm_dither_type: u32,
        dm_reserved1: u32,
        dm_reserved2: u32,
        dm_panning_width: u32,
        dm_panning_height: u32,
    }

    #[link(name = "user32")]
    extern "system" {
        fn EnumDisplaySettingsW(
            device_name: *const u16,
            mode_num: u32,
            dev_mode: *mut DevModeW,
        ) -> i32;
    }

    let mut dm: DevModeW = unsafe { std::mem::zeroed() };
    dm.dm_size = std::mem::size_of::<DevModeW>() as u16;
    let ok = unsafe { EnumDisplaySettingsW(std::ptr::null(), ENUM_CURRENT_SETTINGS, &mut dm) };
    if ok == 0 {
        return None;
    }
    if !is_valid_resolution(dm.dm_pels_width, dm.dm_pels_height) {
        return None;
    }
    let refresh_hz = if (MIN_GAME_FPS..=MAX_GAME_FPS).contains(&dm.dm_display_frequency) {
        dm.dm_display_frequency
    } else {
        0
    };
    Some(DisplayMode {
        width: dm.dm_pels_width,
        height: dm.dm_pels_height,
        refresh_hz,
    })
}

#[cfg(not(windows))]
pub fn detect_primary_display() -> Option<DisplayMode> {
    let output = std::process::Command::new("xrandr")
        .arg("--current")
        .output()
        .ok()?;
    if !output.status.success() {
        return None;
    }
    let stdout = String::from_utf8_lossy(&output.stdout);
    parse_xrandr_output(&stdout)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_xrandr_primary_and_fallback_modes() {
        let sample = "\
Screen 0: minimum 320 x 200, current 3024 x 1964, maximum 16384 x 16384
HDMI-1 connected 1920x1080+0+0
   1920x1080     60.00*+
eDP-1 connected primary 3024x1964+0+0
   3024x1964    120.00*+  60.00
";
        assert_eq!(
            parse_xrandr_output(sample),
            Some(DisplayMode {
                width: 3024,
                height: 1964,
                refresh_hz: 120,
            })
        );
    }

    #[test]
    fn formats_local_monitor_and_decoupled_launch_target() {
        let laptop = Some(DisplayMode {
            width: 3024,
            height: 1964,
            refresh_hz: 120,
        });
        assert_eq!(format_local_monitor(laptop), "3024x1964 @ 120 Hz");
        assert_eq!(
            format_launch_target("auto", "60", laptop),
            "3024x1964 @ 60 FPS"
        );
        assert_eq!(
            format_launch_target("auto", "auto", laptop),
            "3024x1964 @ 120 FPS"
        );
        assert_eq!(
            format_launch_target("2560x1440", "auto", laptop),
            "2560x1440 @ 120 FPS"
        );
        assert_eq!(
            format_launch_target("1920x1080", "90", laptop),
            "1920x1080 @ 90 FPS"
        );
        assert_eq!(
            format_local_monitor(None),
            "Not detected (fallback 1920x1080 @ 60 Hz)"
        );
        assert_eq!(
            format_launch_target("auto", "auto", None),
            "1920x1080 @ 60 FPS"
        );
    }
}
