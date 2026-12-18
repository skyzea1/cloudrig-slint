use std::collections::BTreeMap;
use std::fmt;
use std::fs;
use std::path::{Path, PathBuf};

const THEME_REL_PATH: &str = "gui/ui/theme.slint";
const BASELINE_REL_PATH: &str = "tests/ui_guardrails_baseline.txt";

#[derive(Debug, Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Hash)]
enum Rule {
    HardcodedHexColor,
    GradientOrShadow,
    LetterSpacing,
    EmojiOrUnicodeIcon,
    NestedCard,
    HardcodedPxLiteral,
}

impl Rule {
    fn as_str(self) -> &'static str {
        match self {
            Rule::HardcodedHexColor => "hardcoded_hex_color",
            Rule::GradientOrShadow => "gradient_or_shadow",
            Rule::LetterSpacing => "letter_spacing",
            Rule::EmojiOrUnicodeIcon => "emoji_or_unicode_icon",
            Rule::NestedCard => "nested_card",
            Rule::HardcodedPxLiteral => "hardcoded_px_literal",
        }
    }

    fn from_str(s: &str) -> Option<Self> {
        match s {
            "hardcoded_hex_color" => Some(Rule::HardcodedHexColor),
            "gradient_or_shadow" => Some(Rule::GradientOrShadow),
            "letter_spacing" => Some(Rule::LetterSpacing),
            "emoji_or_unicode_icon" => Some(Rule::EmojiOrUnicodeIcon),
            "nested_card" => Some(Rule::NestedCard),
            "hardcoded_px_literal" => Some(Rule::HardcodedPxLiteral),
            _ => None,
        }
    }
}

impl fmt::Display for Rule {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(self.as_str())
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
struct Violation {
    file: String,
    line: usize,
    rule: Rule,
    detail: String,
}

impl fmt::Display for Violation {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(
            f,
            "{}:{}: [{}] {}",
            self.file, self.line, self.rule, self.detail
        )
    }
}

#[derive(Debug, Clone, PartialEq, Eq)]
enum TokenKind {
    Ident(String),
    HexColor(String),
    PxLiteral(String),
    StringPart(String),
    LBrace,
    RBrace,
    LParen,
    RParen,
    Colon,
    Semicolon,
    Other(char),
}

#[derive(Debug, Clone)]
struct Token {
    kind: TokenKind,
    line: usize,
}

fn is_ident_start(ch: char) -> bool {
    ch.is_ascii_alphabetic() || ch == '_' || ch == '@'
}

fn is_ident_continue(ch: char) -> bool {
    ch.is_ascii_alphanumeric() || ch == '_' || ch == '-'
}

fn is_allowed_typographic_punct(ch: char) -> bool {
    matches!(
        ch,
        '\u{2014}' // em dash —
        | '\u{2013}' // en dash –
        | '\u{00B7}' // middle dot ·
        | '\u{2026}' // horizontal ellipsis …
        | '\u{2018}' // left single quote ‘
        | '\u{2019}' // right single quote ’
        | '\u{201C}' // left double quote “
        | '\u{201D}' // right double quote ”
        | '\u{00D7}' // multiplication sign ×
    )
}

fn is_checked_px_property(name: &str) -> bool {
    matches!(
        name,
        "padding"
            | "padding-left"
            | "padding-right"
            | "padding-top"
            | "padding-bottom"
            | "spacing"
            | "border-radius"
            | "font-size"
    )
}

fn is_zero_px(lit: &str) -> bool {
    lit.strip_suffix("px")
        .and_then(|num| num.parse::<f64>().ok())
        .is_some_and(|v| v == 0.0)
}

struct Lexer<'a> {
    chars: Vec<char>,
    pos: usize,
    line: usize,
    _src: &'a str,
}

impl<'a> Lexer<'a> {
    fn new(src: &'a str) -> Self {
        Self {
            chars: src.chars().collect(),
            pos: 0,
            line: 1,
            _src: src,
        }
    }

    fn peek(&self) -> Option<char> {
        self.chars.get(self.pos).copied()
    }

    fn peek_next(&self) -> Option<char> {
        self.chars.get(self.pos + 1).copied()
    }

    fn bump(&mut self) -> Option<char> {
        let ch = self.chars.get(self.pos).copied()?;
        self.pos += 1;
        if ch == '\n' {
            self.line += 1;
        }
        Some(ch)
    }

    fn tokenize(&mut self) -> Vec<Token> {
        let mut tokens = Vec::new();
        self.lex_until(false, &mut tokens);
        tokens
    }

    fn lex_until(&mut self, stop_at_rbrace: bool, tokens: &mut Vec<Token>) {
        let mut nested_braces = 0usize;

        while let Some(ch) = self.peek() {
            // Skip whitespace
            if ch.is_whitespace() {
                self.bump();
                continue;
            }

            // Line comment: // ...
            if ch == '/' && self.peek_next() == Some('/') {
                self.bump();
                self.bump();
                while let Some(c) = self.bump() {
                    if c == '\n' {
                        break;
                    }
                }
                continue;
            }

            // Block comment: /* ... */
            if ch == '/' && self.peek_next() == Some('*') {
                self.bump();
                self.bump();
                while let Some(c) = self.bump() {
                    if c == '*' && self.peek() == Some('/') {
                        self.bump();
                        break;
                    }
                }
                continue;
            }

            // String literal (with Slint `\{ ... }` interpolation support)
            if ch == '"' {
                self.lex_string(tokens);
                continue;
            }

            let tok_line = self.line;

            // Hex color literal: #RGB, #RGBA, #RRGGBB, #RRGGBBAA
            if ch == '#' {
                let start = self.pos;
                self.bump();
                let mut hex = String::from("#");
                while let Some(c) = self.peek() {
                    if c.is_ascii_hexdigit() {
                        hex.push(c);
                        self.bump();
                    } else {
                        break;
                    }
                }
                let hex_len = hex.len() - 1;
                let followed_by_ident = self.peek().is_some_and(is_ident_continue);
                if matches!(hex_len, 3 | 4 | 6 | 8) && !followed_by_ident {
                    tokens.push(Token {
                        kind: TokenKind::HexColor(hex),
                        line: tok_line,
                    });
                } else {
                    self.pos = start + 1;
                    tokens.push(Token {
                        kind: TokenKind::Other('#'),
                        line: tok_line,
                    });
                }
                continue;
            }

            // Numeric pixel literal: <digits>(.<digits>)?px
            if ch.is_ascii_digit() {
                let mut num = String::new();
                while let Some(c) = self.peek() {
                    if c.is_ascii_digit() {
                        num.push(c);
                        self.bump();
                    } else {
                        break;
                    }
                }
                if self.peek() == Some('.') && self.peek_next().is_some_and(|c| c.is_ascii_digit())
                {
                    num.push('.');
                    self.bump();
                    while let Some(c) = self.peek() {
                        if c.is_ascii_digit() {
                            num.push(c);
                            self.bump();
                        } else {
                            break;
                        }
                    }
                }
                if self.peek() == Some('p') && self.peek_next() == Some('x') {
                    let after_px = self.chars.get(self.pos + 2).copied();
                    if !after_px.is_some_and(is_ident_continue) {
                        self.bump();
                        self.bump();
                        num.push_str("px");
                        tokens.push(Token {
                            kind: TokenKind::PxLiteral(num),
                            line: tok_line,
                        });
                        continue;
                    }
                }
                tokens.push(Token {
                    kind: TokenKind::Other('0'),
                    line: tok_line,
                });
                continue;
            }

            // Identifier (including `@linear-gradient`, `drop-shadow-blur`, `padding-left`, etc.)
            if is_ident_start(ch) {
                let mut ident = String::new();
                ident.push(ch);
                self.bump();
                while let Some(c) = self.peek() {
                    if is_ident_continue(c) {
                        ident.push(c);
                        self.bump();
                    } else {
                        break;
                    }
                }
                tokens.push(Token {
                    kind: TokenKind::Ident(ident),
                    line: tok_line,
                });
                continue;
            }

            // Punctuation
            self.bump();
            match ch {
                '{' => {
                    if stop_at_rbrace {
                        nested_braces += 1;
                    } else {
                        tokens.push(Token {
                            kind: TokenKind::LBrace,
                            line: tok_line,
                        });
                    }
                }
                '}' => {
                    if stop_at_rbrace {
                        if nested_braces == 0 {
                            return;
                        }
                        nested_braces -= 1;
                    } else {
                        tokens.push(Token {
                            kind: TokenKind::RBrace,
                            line: tok_line,
                        });
                    }
                }
                '(' => tokens.push(Token {
                    kind: TokenKind::LParen,
                    line: tok_line,
                }),
                ')' => tokens.push(Token {
                    kind: TokenKind::RParen,
                    line: tok_line,
                }),
                ':' => tokens.push(Token {
                    kind: TokenKind::Colon,
                    line: tok_line,
                }),
                ';' => tokens.push(Token {
                    kind: TokenKind::Semicolon,
                    line: tok_line,
                }),
                other => tokens.push(Token {
                    kind: TokenKind::Other(other),
                    line: tok_line,
                }),
            }
        }
    }

    fn lex_string(&mut self, tokens: &mut Vec<Token>) {
        // Consume opening quote
        self.bump();
        let mut segment = String::new();
        let mut seg_line = self.line;

        while let Some(ch) = self.bump() {
            match ch {
                '"' => {
                    if !segment.is_empty() {
                        tokens.push(Token {
                            kind: TokenKind::StringPart(segment),
                            line: seg_line,
                        });
                    }
                    return;
                }
                '\\' => {
                    if let Some(escaped) = self.bump() {
                        if escaped == '{' {
                            if !segment.is_empty() {
                                tokens.push(Token {
                                    kind: TokenKind::StringPart(std::mem::take(&mut segment)),
                                    line: seg_line,
                                });
                            }
                            // Lex interpolated expression until matching `}`
                            self.lex_until(true, tokens);
                            seg_line = self.line;
                        } else {
                            segment.push('\\');
                            segment.push(escaped);
                        }
                    }
                }
                '\n' => {
                    if !segment.is_empty() {
                        tokens.push(Token {
                            kind: TokenKind::StringPart(std::mem::take(&mut segment)),
                            line: seg_line,
                        });
                    }
                    seg_line = self.line;
                }
                other => {
                    if segment.is_empty() {
                        seg_line = self.line;
                    }
                    segment.push(other);
                }
            }
        }

        if !segment.is_empty() {
            tokens.push(Token {
                kind: TokenKind::StringPart(segment),
                line: seg_line,
            });
        }
    }
}

fn scan_slint_source(rel_path: &str, src: &str) -> Vec<Violation> {
    let is_theme = rel_path == THEME_REL_PATH;
    let tokens = Lexer::new(src).tokenize();
    let mut violations = Vec::new();

    // Track brace depth for nested Card detection
    let mut brace_depth = 0usize;
    let mut card_stack: Vec<(usize, usize)> = Vec::new();

    let mut i = 0usize;
    while i < tokens.len() {
        let tok = &tokens[i];
        match &tok.kind {
            TokenKind::HexColor(hex) if !is_theme => {
                violations.push(Violation {
                    file: rel_path.to_string(),
                    line: tok.line,
                    rule: Rule::HardcodedHexColor,
                    detail: format!(
                        "hardcoded hex color `{hex}` outside {THEME_REL_PATH}; use a `Theme.*` token"
                    ),
                });
            }
            TokenKind::Ident(ident) => {
                // 1. Gradients & drop shadows
                if ident == "linear-gradient"
                    || ident == "@linear-gradient"
                    || ident == "radial-gradient"
                    || ident == "@radial-gradient"
                    || ident.starts_with("drop-shadow-")
                {
                    violations.push(Violation {
                        file: rel_path.to_string(),
                        line: tok.line,
                        rule: Rule::GradientOrShadow,
                        detail: format!(
                            "disallowed `{ident}` declaration outside approved overlay rules"
                        ),
                    });
                }

                // 2. Decorative `letter-spacing` eyebrow labels
                if ident == "letter-spacing"
                    && matches!(tokens.get(i + 1).map(|t| &t.kind), Some(TokenKind::Colon))
                {
                    violations.push(Violation {
                        file: rel_path.to_string(),
                        line: tok.line,
                        rule: Rule::LetterSpacing,
                        detail: "decorative `letter-spacing` eyebrow label; use `SectionHeading` instead".to_string(),
                    });
                }

                // 3. Emoji or non-ASCII icon chrome inside `text:` strings
                if ident == "text"
                    && matches!(tokens.get(i + 1).map(|t| &t.kind), Some(TokenKind::Colon))
                {
                    scan_text_property_expr(rel_path, &tokens, i + 2, &mut violations);
                }

                // 4. Hardcoded pixel literals on padding*, spacing, border-radius, font-size
                if !is_theme
                    && is_checked_px_property(ident)
                    && matches!(tokens.get(i + 1).map(|t| &t.kind), Some(TokenKind::Colon))
                {
                    scan_px_property_expr(rel_path, ident, &tokens, i + 2, &mut violations);
                }

                // 5. Nested `Card { ... }` blocks via brace-depth tracking
                if ident == "Card"
                    && matches!(tokens.get(i + 1).map(|t| &t.kind), Some(TokenKind::LBrace))
                {
                    let is_definition = i > 0
                        && matches!(&tokens[i - 1].kind, TokenKind::Ident(prev) if prev == "component");
                    if !is_definition {
                        if let Some(&(outer_line, _)) = card_stack.last() {
                            violations.push(Violation {
                                file: rel_path.to_string(),
                                line: tok.line,
                                rule: Rule::NestedCard,
                                detail: format!(
                                    "nested `Card` inside outer `Card` opened at line {outer_line}"
                                ),
                            });
                        }
                        // Consume the opening `{` right here so brace_depth stays aligned
                        brace_depth += 1;
                        card_stack.push((tok.line, brace_depth));
                        i += 2;
                        continue;
                    }
                }
            }
            TokenKind::LBrace => {
                brace_depth += 1;
            }
            TokenKind::RBrace => {
                if card_stack.last().is_some_and(|&(_, d)| d == brace_depth) {
                    card_stack.pop();
                }
                brace_depth = brace_depth.saturating_sub(1);
            }
            _ => {}
        }
        i += 1;
    }

    violations
}

fn scan_text_property_expr(
    rel_path: &str,
    tokens: &[Token],
    start_idx: usize,
    violations: &mut Vec<Violation>,
) {
    let mut brace_depth = 0usize;
    let mut paren_depth = 0usize;
    let mut flagged_lines = Vec::new();

    let mut idx = start_idx;
    while idx < tokens.len() {
        let tok = &tokens[idx];
        match &tok.kind {
            TokenKind::LBrace => brace_depth += 1,
            TokenKind::RBrace => {
                if brace_depth == 0 {
                    break;
                }
                brace_depth -= 1;
            }
            TokenKind::LParen => paren_depth += 1,
            TokenKind::RParen => paren_depth = paren_depth.saturating_sub(1),
            TokenKind::Semicolon if brace_depth == 0 && paren_depth == 0 => break,
            TokenKind::StringPart(part) => {
                let offending: Vec<char> = part
                    .chars()
                    .filter(|&c| !c.is_ascii() && !is_allowed_typographic_punct(c))
                    .collect();
                if !offending.is_empty() && !flagged_lines.contains(&tok.line) {
                    flagged_lines.push(tok.line);
                    let preview: String = offending.into_iter().take(4).collect();
                    violations.push(Violation {
                        file: rel_path.to_string(),
                        line: tok.line,
                        rule: Rule::EmojiOrUnicodeIcon,
                        detail: format!(
                            "emoji or non-ASCII icon chrome `{preview}` inside `text:` string"
                        ),
                    });
                }
            }
            _ => {}
        }
        idx += 1;
    }
}

fn scan_px_property_expr(
    rel_path: &str,
    prop_name: &str,
    tokens: &[Token],
    start_idx: usize,
    violations: &mut Vec<Violation>,
) {
    let mut brace_depth = 0usize;
    let mut paren_depth = 0usize;

    let mut idx = start_idx;
    while idx < tokens.len() {
        let tok = &tokens[idx];
        match &tok.kind {
            TokenKind::LBrace => brace_depth += 1,
            TokenKind::RBrace => {
                if brace_depth == 0 {
                    break;
                }
                brace_depth -= 1;
            }
            TokenKind::LParen => paren_depth += 1,
            TokenKind::RParen => paren_depth = paren_depth.saturating_sub(1),
            TokenKind::Semicolon if brace_depth == 0 && paren_depth == 0 => break,
            TokenKind::PxLiteral(lit) if !is_zero_px(lit) => {
                violations.push(Violation {
                    file: rel_path.to_string(),
                    line: tok.line,
                    rule: Rule::HardcodedPxLiteral,
                    detail: format!(
                        "hardcoded pixel literal `{lit}` in `{prop_name}:` outside {THEME_REL_PATH}; use a `Theme.*` token"
                    ),
                });
            }
            _ => {}
        }
        idx += 1;
    }
}

fn collect_slint_files(dir: &Path, out: &mut Vec<PathBuf>) {
    let mut entries: Vec<PathBuf> = fs::read_dir(dir)
        .unwrap_or_else(|e| panic!("failed to read directory {}: {e}", dir.display()))
        .map(|entry| {
            entry
                .unwrap_or_else(|e| panic!("failed to read entry in {}: {e}", dir.display()))
                .path()
        })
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

fn to_repo_rel_path(gui_dir: &Path, abs_path: &Path) -> String {
    let rel_from_gui = abs_path.strip_prefix(gui_dir).unwrap_or_else(|e| {
        panic!(
            "failed to compute relative path for {} under {}: {e}",
            abs_path.display(),
            gui_dir.display()
        )
    });
    let normalized = rel_from_gui
        .components()
        .map(|c| c.as_os_str().to_string_lossy().into_owned())
        .collect::<Vec<_>>()
        .join("/");
    format!("gui/{normalized}")
}

fn parse_baseline(content: &str) -> BTreeMap<(String, Rule), usize> {
    let mut map = BTreeMap::new();
    for (idx, raw_line) in content.lines().enumerate() {
        let line = raw_line.trim();
        if line.is_empty() || line.starts_with('#') {
            continue;
        }
        let parts: Vec<&str> = line.split('|').collect();
        assert!(
            parts.len() == 3,
            "invalid baseline syntax at line {}: `{raw_line}` (expected `path|rule|count`)",
            idx + 1
        );
        let path = parts[0].trim().to_string();
        let rule = Rule::from_str(parts[1].trim()).unwrap_or_else(|| {
            panic!(
                "unknown rule `{}` in baseline at line {}",
                parts[1].trim(),
                idx + 1
            )
        });
        let count: usize = parts[2].trim().parse().unwrap_or_else(|e| {
            panic!(
                "invalid count `{}` in baseline at line {}: {e}",
                parts[2].trim(),
                idx + 1
            )
        });
        let prev = map.insert((path.clone(), rule), count);
        assert!(
            prev.is_none(),
            "duplicate baseline entry for `{}|{}` at line {}",
            path,
            rule,
            idx + 1
        );
    }
    map
}

fn evaluate_against_baseline(
    violations: &[Violation],
    baseline: &BTreeMap<(String, Rule), usize>,
) -> Result<(), String> {
    let mut grouped: BTreeMap<(String, Rule), Vec<&Violation>> = BTreeMap::new();
    for v in violations {
        grouped.entry((v.file.clone(), v.rule)).or_default().push(v);
    }

    let mut regressions = Vec::new();
    for ((file, rule), list) in &grouped {
        let budget = baseline.get(&(file.clone(), *rule)).copied().unwrap_or(0);
        if list.len() > budget {
            let mut block = format!(
                "REGRESSION: {file} [{rule}] has {} violation(s), exceeding baseline budget of {budget}:\n",
                list.len()
            );
            for v in list {
                block.push_str(&format!("  {v}\n"));
            }
            regressions.push(block);
        }
    }

    if regressions.is_empty() {
        Ok(())
    } else {
        Err(format!(
            "Slint UI guardrail check failed:\n\n{}\nFix the violations above (see docs/UI_STYLE_GUIDE.md). Do not increase gui/tests/ui_guardrails_baseline.txt.",
            regressions.join("\n")
        ))
    }
}

#[test]
fn slint_ui_guardrails_enforce_baseline_ratchet() {
    let gui_dir = Path::new(env!("CARGO_MANIFEST_DIR"));
    let ui_dir = gui_dir.join("ui");
    let baseline_path = gui_dir.join(BASELINE_REL_PATH);

    let mut slint_files = Vec::new();
    collect_slint_files(&ui_dir, &mut slint_files);
    assert!(
        !slint_files.is_empty(),
        "expected at least one .slint file under {}",
        ui_dir.display()
    );

    let mut all_violations = Vec::new();
    for path in &slint_files {
        let rel_path = to_repo_rel_path(gui_dir, path);
        let src = fs::read_to_string(path)
            .unwrap_or_else(|e| panic!("failed to read {}: {e}", path.display()));
        all_violations.extend(scan_slint_source(&rel_path, &src));
    }

    let baseline_src = fs::read_to_string(&baseline_path).unwrap_or_else(|e| {
        panic!(
            "failed to read baseline file {}: {e}",
            baseline_path.display()
        )
    });
    let baseline = parse_baseline(&baseline_src);

    if let Err(report) = evaluate_against_baseline(&all_violations, &baseline) {
        panic!("{report}");
    }
}

#[test]
fn fixture_detects_hardcoded_hex_color_with_file_and_line() {
    let src = r#"
export component Sample inherits Rectangle {
    background: Theme.bg-card;
    border-color: #FFDAD6;
}
"#;
    let violations = scan_slint_source("gui/ui/tabs/sample_tab.slint", src);
    assert_eq!(violations.len(), 1);
    assert_eq!(violations[0].rule, Rule::HardcodedHexColor);
    assert_eq!(
        violations[0].to_string().split(": [").next(),
        Some("gui/ui/tabs/sample_tab.slint:4")
    );

    // Theme file itself is exempt from hardcoded hex color checks
    let theme_violations = scan_slint_source(THEME_REL_PATH, src);
    assert!(theme_violations.is_empty());
}

#[test]
fn fixture_detects_gradients_and_drop_shadows() {
    let src = r#"
export component FancyCard inherits Rectangle {
    background: @linear-gradient(90deg, #000000 0%, #ffffff 100%);
    drop-shadow-blur: 12px;
}
"#;
    let violations = scan_slint_source("gui/ui/tabs/fancy_tab.slint", src);
    let grad_shadow: Vec<&Violation> = violations
        .iter()
        .filter(|v| v.rule == Rule::GradientOrShadow)
        .collect();
    assert_eq!(grad_shadow.len(), 2);
    assert_eq!(grad_shadow[0].line, 3);
    assert_eq!(grad_shadow[1].line, 4);
}

#[test]
fn fixture_detects_letter_spacing_eyebrow() {
    let src = r#"
export component Eyebrow inherits Text {
    text: "ACTIVE CLOUD";
    letter-spacing: 0.6px;
}
"#;
    let violations = scan_slint_source("gui/ui/tabs/eyebrow_tab.slint", src);
    assert_eq!(violations.len(), 1);
    assert_eq!(violations[0].rule, Rule::LetterSpacing);
    assert_eq!(violations[0].line, 4);
}

#[test]
fn fixture_detects_emoji_and_unicode_icons_in_multiline_text() {
    let src = r#"
export component StatusView inherits VerticalLayout {
    Text {
        text: "Step 1 — Normal punctuation · 60–90% savings";
    }
    Text {
        text: "🚀 Launching rig";
    }
    Text {
        text: cond
            ? "● BOOTING · \{elapsed}"
            : "✓ Ready";
    }
}
"#;
    let violations = scan_slint_source("gui/ui/tabs/status_tab.slint", src);
    assert_eq!(violations.len(), 3);
    assert!(violations
        .iter()
        .all(|v| v.rule == Rule::EmojiOrUnicodeIcon));
    assert_eq!(violations[0].line, 7);
    assert_eq!(violations[1].line, 11);
    assert_eq!(violations[2].line, 12);
}

#[test]
fn fixture_detects_nested_card_across_multiline_blocks() {
    let src = r#"
export component Card inherits Rectangle {
    @children
}

export component DemoTab inherits VerticalLayout {
    Card {
        VerticalLayout {
            if show-inner : Card {
                Text { text: "Nested"; }
            }
        }
    }
    Card {
        Text { text: "Sibling card is fine"; }
    }
}
"#;
    let violations = scan_slint_source("gui/ui/tabs/demo_tab.slint", src);
    assert_eq!(violations.len(), 1);
    assert_eq!(violations[0].rule, Rule::NestedCard);
    assert_eq!(violations[0].line, 9);
    assert!(violations[0].detail.contains("line 7"));
}

#[test]
fn fixture_detects_hardcoded_px_literals_and_allows_tokens_and_zero() {
    let src = r#"
export component SpacingDemo inherits Rectangle {
    border-radius: Theme.radius-md;
    VerticalLayout {
        padding-left: 0px;
        padding: 12px;
        spacing: 8px;
        Text {
            font-size: 14px;
            text: "Hello";
        }
    }
}
"#;
    let violations = scan_slint_source("gui/ui/tabs/spacing_tab.slint", src);
    assert_eq!(violations.len(), 3);
    assert!(violations
        .iter()
        .all(|v| v.rule == Rule::HardcodedPxLiteral));
    assert_eq!(violations[0].line, 6);
    assert_eq!(violations[1].line, 7);
    assert_eq!(violations[2].line, 9);
}

#[test]
fn fixture_ratchet_fails_when_violation_exceeds_baseline() {
    let baseline = parse_baseline("gui/ui/tabs/demo.slint|hardcoded_hex_color|1\n");
    let violations = vec![
        Violation {
            file: "gui/ui/tabs/demo.slint".to_string(),
            line: 10,
            rule: Rule::HardcodedHexColor,
            detail: "hex 1".to_string(),
        },
        Violation {
            file: "gui/ui/tabs/demo.slint".to_string(),
            line: 20,
            rule: Rule::HardcodedHexColor,
            detail: "hex 2".to_string(),
        },
    ];
    let err = evaluate_against_baseline(&violations, &baseline)
        .expect_err("expected ratchet regression failure");
    assert!(err.contains("gui/ui/tabs/demo.slint:10"));
    assert!(err.contains("gui/ui/tabs/demo.slint:20"));
    assert!(err.contains("exceeding baseline budget of 1"));
}
