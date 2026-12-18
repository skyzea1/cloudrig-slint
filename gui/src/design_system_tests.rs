use std::fs;
use std::path::{Path, PathBuf};

const LAYOUT_PROPERTIES: &[&str] = &[
    "padding",
    "padding-left",
    "padding-right",
    "padding-top",
    "padding-bottom",
    "spacing",
    "row-padding",
    "row-spacing",
    "border-radius",
];

fn collect_slint_files(dir: &Path, out: &mut Vec<PathBuf>) {
    let entries = fs::read_dir(dir)
        .unwrap_or_else(|err| panic!("failed to read directory {}: {err}", dir.display()));
    for entry in entries {
        let entry = entry.unwrap_or_else(|err| panic!("failed to read dir entry: {err}"));
        let path = entry.path();
        if path.is_dir() {
            collect_slint_files(&path, out);
        } else if path.extension().and_then(|e| e.to_str()) == Some("slint") {
            out.push(path);
        }
    }
}

fn strip_line_comment(line: &str) -> &str {
    let bytes = line.as_bytes();
    let mut in_string = false;
    let mut escaped = false;
    let mut i = 0;
    while i < bytes.len() {
        let b = bytes[i];
        if in_string {
            if escaped {
                escaped = false;
            } else if b == b'\\' {
                escaped = true;
            } else if b == b'"' {
                in_string = false;
            }
        } else if b == b'"' {
            in_string = true;
        } else if b == b'/' && i + 1 < bytes.len() && bytes[i + 1] == b'/' {
            return &line[..i];
        }
        i += 1;
    }
    line
}

fn strip_string_literals(code: &str) -> String {
    let mut out = String::with_capacity(code.len());
    let mut in_string = false;
    let mut escaped = false;
    for ch in code.chars() {
        if in_string {
            if escaped {
                escaped = false;
            } else if ch == '\\' {
                escaped = true;
            } else if ch == '"' {
                in_string = false;
                out.push('"');
            }
        } else if ch == '"' {
            in_string = true;
            out.push('"');
        } else {
            out.push(ch);
        }
    }
    out
}

fn contains_raw_hex_color(code_without_strings: &str) -> bool {
    let bytes = code_without_strings.as_bytes();
    let mut i = 0;
    while i < bytes.len() {
        if bytes[i] == b'#' {
            let start = i + 1;
            let mut end = start;
            while end < bytes.len() && bytes[end].is_ascii_hexdigit() {
                end += 1;
            }
            let len = end - start;
            let trailing_ok =
                end == bytes.len() || !(bytes[end].is_ascii_alphanumeric() || bytes[end] == b'_');
            if matches!(len, 3 | 4 | 6 | 8) && trailing_ok {
                return true;
            }
            i = end;
        } else {
            i += 1;
        }
    }
    false
}

fn contains_raw_font_family(code: &str) -> bool {
    if let Some(idx) = code.find("font-family:") {
        let rhs = &code[idx + "font-family:".len()..];
        let rhs = rhs.split(';').next().unwrap_or(rhs);
        return rhs.contains('"');
    }
    false
}

fn has_nonzero_px_literal(expr: &str) -> bool {
    let bytes = expr.as_bytes();
    let mut i = 0;
    while i < bytes.len() {
        if bytes[i].is_ascii_digit() {
            let prev_ok = i == 0
                || !(bytes[i - 1].is_ascii_alphanumeric()
                    || bytes[i - 1] == b'_'
                    || bytes[i - 1] == b'-');
            let start = i;
            let mut has_dot = false;
            while i < bytes.len() && (bytes[i].is_ascii_digit() || (!has_dot && bytes[i] == b'.')) {
                if bytes[i] == b'.' {
                    has_dot = true;
                }
                i += 1;
            }
            if prev_ok && i + 2 <= bytes.len() && &bytes[i..i + 2] == b"px" {
                let after_ok = i + 2 == bytes.len()
                    || !(bytes[i + 2].is_ascii_alphanumeric()
                        || bytes[i + 2] == b'_'
                        || bytes[i + 2] == b'-');
                if after_ok {
                    let num_str = &expr[start..i];
                    if let Ok(val) = num_str.parse::<f64>() {
                        if val > 0.0 {
                            return true;
                        }
                    }
                }
            }
        } else {
            i += 1;
        }
    }
    false
}

fn find_hardcoded_layout_px_property(code_without_strings: &str) -> Option<&'static str> {
    for segment in code_without_strings.split(';') {
        let Some(colon_idx) = segment.find(':') else {
            continue;
        };
        let lhs = segment[..colon_idx].trim();
        let rhs = segment[colon_idx + 1..].trim();
        // Extract the trailing identifier on the LHS (handles e.g. `in property <length> row-padding`)
        let prop_name = lhs
            .rsplit(|c: char| !(c.is_ascii_alphanumeric() || c == '-'))
            .next()
            .unwrap_or("");
        if let Some(&matched) = LAYOUT_PROPERTIES.iter().find(|&&p| p == prop_name) {
            if has_nonzero_px_literal(rhs) {
                return Some(matched);
            }
        }
    }
    None
}

fn contains_component_instantiation(code: &str, component_name: &str) -> bool {
    let trimmed = code.trim();
    if trimmed.starts_with("import ") || trimmed.contains(&format!("component {component_name}")) {
        return false;
    }
    let bytes = code.as_bytes();
    let needle = component_name.as_bytes();
    let mut search_from = 0;
    while let Some(rel) = code[search_from..].find(component_name) {
        let idx = search_from + rel;
        let before_ok = idx == 0
            || !(bytes[idx - 1].is_ascii_alphanumeric()
                || bytes[idx - 1] == b'_'
                || bytes[idx - 1] == b'-');
        let after_idx = idx + needle.len();
        if before_ok && after_idx < bytes.len() {
            let rest = code[after_idx..].trim_start();
            if rest.starts_with('{') {
                return true;
            }
        }
        search_from = after_idx;
    }
    false
}

fn check_non_theme_slint(path_label: &str, content: &str) -> Vec<String> {
    let mut violations = Vec::new();
    let mut brace_depth: usize = 0;
    let mut segmented_bar_depths: Vec<usize> = Vec::new();

    for (idx, raw_line) in content.lines().enumerate() {
        let line_no = idx + 1;
        let code = strip_line_comment(raw_line);
        let code_no_strings = strip_string_literals(code);

        if contains_raw_hex_color(&code_no_strings) {
            violations.push(format!(
                "{path_label}:{line_no}: raw hex color literal outside theme.slint: {}",
                raw_line.trim()
            ));
        }

        if contains_raw_font_family(code) {
            violations.push(format!(
                "{path_label}:{line_no}: raw font-family string literal outside theme.slint: {}",
                raw_line.trim()
            ));
        }

        if let Some(prop) = find_hardcoded_layout_px_property(&code_no_strings) {
            violations.push(format!(
                "{path_label}:{line_no}: hardcoded pixel literal on `{prop}` (use Theme.space-* or Theme.radius-*): {}",
                raw_line.trim()
            ));
        }

        let opens_segmented_bar =
            contains_component_instantiation(&code_no_strings, "SegmentedBar");
        let opens_segmented_option =
            contains_component_instantiation(&code_no_strings, "SegmentedOption");

        if opens_segmented_option && segmented_bar_depths.is_empty() {
            violations.push(format!(
                "{path_label}:{line_no}: `SegmentedOption` must be nested inside `SegmentedBar`: {}",
                raw_line.trim()
            ));
        }

        let mut pushed_bar = false;
        for ch in code_no_strings.chars() {
            match ch {
                '{' => {
                    brace_depth += 1;
                    if opens_segmented_bar && !pushed_bar {
                        segmented_bar_depths.push(brace_depth);
                        pushed_bar = true;
                    }
                }
                '}' => {
                    brace_depth = brace_depth.saturating_sub(1);
                    while segmented_bar_depths
                        .last()
                        .is_some_and(|&bar_depth| brace_depth < bar_depth)
                    {
                        segmented_bar_depths.pop();
                    }
                }
                _ => {}
            }
        }
    }

    violations
}

fn check_theme_slint(content: &str) -> Vec<String> {
    let mut violations = Vec::new();
    for (idx, raw_line) in content.lines().enumerate() {
        let line_no = idx + 1;
        let code = strip_line_comment(raw_line).trim();
        if code.contains("property <length> font-") {
            if let Some(colon_idx) = code.find(':') {
                let rhs = code[colon_idx + 1..].trim().trim_end_matches(';').trim();
                let base_rhs = rhs.trim_end_matches("* root.clamped-text-scale").trim();
                let is_integer_px = base_rhs.strip_suffix("px").is_some_and(|digits| {
                    !digits.is_empty() && digits.bytes().all(|b| b.is_ascii_digit())
                });
                if !is_integer_px {
                    violations.push(format!(
                        "theme.slint:{line_no}: font-size token must use an integer pixel value, found `{rhs}`"
                    ));
                }
            }
        }
    }
    violations
}

#[test]
fn slint_design_system_compliance() {
    let manifest_dir = Path::new(env!("CARGO_MANIFEST_DIR"));
    let ui_dir = manifest_dir.join("ui");
    let mut files = Vec::new();
    collect_slint_files(&ui_dir, &mut files);
    files.sort();

    assert!(
        files.len() >= 10,
        "expected at least 10 .slint files under {}, found {}",
        ui_dir.display(),
        files.len()
    );

    let mut violations = Vec::new();
    let mut checked_theme = false;

    for path in files {
        let content = fs::read_to_string(&path)
            .unwrap_or_else(|err| panic!("failed to read {}: {err}", path.display()));
        let rel = path
            .strip_prefix(manifest_dir)
            .unwrap_or(&path)
            .display()
            .to_string();

        if path.file_name().and_then(|n| n.to_str()) == Some("theme.slint") {
            checked_theme = true;
            violations.extend(check_theme_slint(&content));
        } else {
            violations.extend(check_non_theme_slint(&rel, &content));
        }
    }

    assert!(checked_theme, "gui/ui/theme.slint was not found");
    assert!(
        violations.is_empty(),
        "Design-system compliance violations detected:\n{}",
        violations.join("\n")
    );
}

#[test]
fn design_system_linter_catches_violations() {
    let bad_hex = check_non_theme_slint("test.slint", "background: #000000aa;");
    assert_eq!(bad_hex.len(), 1);

    let bad_font = check_non_theme_slint("test.slint", "font-family: \"Consolas\";");
    assert_eq!(bad_font.len(), 1);

    let bad_layout = check_non_theme_slint(
        "test.slint",
        "padding: 10px;\nspacing: 6px;\nborder-radius: 4px;\nrow-padding: 8px;\n",
    );
    assert_eq!(bad_layout.len(), 4);

    let allowed_layout = check_non_theme_slint(
        "test.slint",
        "letter-spacing: 0.6px;\nspacing: root.stacked ? Theme.space-xs : 0px;\nborder-radius: max(0px, root.radius - root.border-width);\n// padding: 10px; #FF0000\n",
    );
    assert!(
        allowed_layout.is_empty(),
        "unexpected violations: {allowed_layout:?}"
    );

    let bad_segmented = check_non_theme_slint(
        "test.slint",
        "Rectangle {\n    SegmentedOption { text: \"A\"; }\n}\n",
    );
    assert_eq!(bad_segmented.len(), 1);

    let good_segmented = check_non_theme_slint(
        "test.slint",
        "SegmentedBar {\n    SegmentedOption { text: \"A\"; }\n}\n",
    );
    assert!(
        good_segmented.is_empty(),
        "unexpected violations: {good_segmented:?}"
    );

    let bad_theme = check_theme_slint("out property <length> font-sm: 12.5px;\n");
    assert_eq!(bad_theme.len(), 1);

    let good_theme = check_theme_slint("out property <length> font-sm: 12px;\n");
    assert!(good_theme.is_empty());
}
