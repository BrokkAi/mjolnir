//! Terminal appearance settings.

use anyhow::Result;

use super::is_false;
use serde::{Deserialize, Serialize};

#[derive(Debug, Clone, Copy, Default, Deserialize, Serialize, PartialEq, Eq)]
#[serde(rename_all = "kebab-case")]
pub enum SpinnerStyle {
    /// A bright dot glides across a faint row (typing-indicator feel).
    Pulse,
    /// An undulating braille ribbon rolls across the strip.
    Wave,
    /// Vertical bars bounce like an audio equalizer.
    Bars,
    /// The whole row breathes brightness in unison (calmest).
    Shimmer,
    /// A lit sphere rotates in place, carrying its dark side into view.
    Globe,
    /// A lit head sweeps to one wall and back, trailing a fading tail.
    #[default]
    Scan,
}

impl SpinnerStyle {
    pub const ALL: [Self; 6] = [
        Self::Pulse,
        Self::Wave,
        Self::Bars,
        Self::Shimmer,
        Self::Globe,
        Self::Scan,
    ];

    pub fn as_str(self) -> &'static str {
        match self {
            Self::Pulse => "pulse",
            Self::Wave => "wave",
            Self::Bars => "bars",
            Self::Shimmer => "shimmer",
            Self::Globe => "globe",
            Self::Scan => "scan",
        }
    }

    pub fn is_default(&self) -> bool {
        *self == Self::default()
    }

    /// Next animation in the command palette's stable cycle.
    pub fn next(self) -> Self {
        let index = Self::ALL
            .iter()
            .position(|style| *style == self)
            .unwrap_or(0);
        Self::ALL[(index + 1) % Self::ALL.len()]
    }
}

impl std::fmt::Display for SpinnerStyle {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str(self.as_str())
    }
}

impl std::str::FromStr for SpinnerStyle {
    type Err = String;

    fn from_str(value: &str) -> Result<Self, Self::Err> {
        match value {
            "pulse" => Ok(Self::Pulse),
            "wave" => Ok(Self::Wave),
            "bars" => Ok(Self::Bars),
            "shimmer" => Ok(Self::Shimmer),
            "globe" => Ok(Self::Globe),
            "scan" => Ok(Self::Scan),
            _ => Err(format!(
                "unknown spinner {value:?}; expected one of: {}",
                Self::ALL
                    .iter()
                    .map(|style| style.as_str())
                    .collect::<Vec<_>>()
                    .join(", ")
            )),
        }
    }
}

/// Color palette for the terminal dashboard and conversation.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "kebab-case")]
pub enum UiTheme {
    #[default]
    Midnight,
    Light,
    #[serde(rename = "darcula", alias = "dracula")]
    Darcula,
    HighContrast,
    /// Black on white, for readers who need more contrast than Light gives.
    HighContrastLight,
    /// Status in blue, yellow, and orange on Midnight's surfaces, chosen to
    /// stay apart for red-green and blue-yellow color blindness.
    ColorblindDark,
    /// As [`Self::ColorblindDark`], on Light's surfaces.
    ColorblindLight,
    /// Catppuccin's dark Mocha flavor, painting its own base color.
    CatppuccinMocha,
    /// Catppuccin's light Latte flavor, painting its own base color.
    CatppuccinLatte,
    /// Windows Terminal's default scheme.
    Campbell,
    /// Windows Terminal's One Half Dark scheme.
    OneHalfDark,
    /// Windows Terminal's One Half Light scheme.
    OneHalfLight,
    /// Solarized's dark scheme, as Windows Terminal ships it.
    SolarizedDark,
    /// Solarized's light scheme, as Windows Terminal ships it.
    SolarizedLight,
    /// The terminal's own background, foreground, and 16 ANSI colors, picked
    /// for a dark scheme. Selection and focus use reverse video.
    TerminalDark,
    /// As [`Self::TerminalDark`], with ANSI colors picked for a light scheme.
    TerminalLight,
    /// No colors at all: the terminal's own foreground and background, with
    /// bold and reverse video carrying focus and selection. Chosen
    /// automatically when the `NO_COLOR` environment variable is set.
    Mono,
}

impl UiTheme {
    pub const ALL: [Self; 17] = [
        Self::Midnight,
        Self::Light,
        Self::Darcula,
        Self::HighContrast,
        Self::HighContrastLight,
        Self::ColorblindDark,
        Self::ColorblindLight,
        Self::CatppuccinMocha,
        Self::CatppuccinLatte,
        Self::Campbell,
        Self::OneHalfDark,
        Self::OneHalfLight,
        Self::SolarizedDark,
        Self::SolarizedLight,
        Self::TerminalDark,
        Self::TerminalLight,
        Self::Mono,
    ];

    pub fn label(self) -> &'static str {
        match self {
            Self::Midnight => "Midnight",
            Self::Light => "Light",
            Self::Darcula => "Darcula",
            Self::HighContrast => "High Contrast",
            Self::HighContrastLight => "High Contrast Light",
            Self::ColorblindDark => "Colorblind Dark",
            Self::ColorblindLight => "Colorblind Light",
            Self::CatppuccinMocha => "Catppuccin Mocha",
            Self::CatppuccinLatte => "Catppuccin Latte",
            Self::Campbell => "Campbell",
            Self::OneHalfDark => "One Half Dark",
            Self::OneHalfLight => "One Half Light",
            Self::SolarizedDark => "Solarized Dark",
            Self::SolarizedLight => "Solarized Light",
            Self::TerminalDark => "Terminal Dark",
            Self::TerminalLight => "Terminal Light",
            Self::Mono => "Monochrome",
        }
    }
}

/// The `theme` setting: a palette, or Auto, which picks Midnight or Light
/// from the background the terminal reports. Only
/// `mj_chat::theme::effective_theme` turns a choice into a palette, so a
/// render scope never holds Auto.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ThemeChoice {
    Auto,
    Fixed(UiTheme),
}

impl ThemeChoice {
    /// Auto first, then every palette in [`UiTheme::ALL`] order.
    pub fn all() -> impl Iterator<Item = Self> {
        std::iter::once(Self::Auto).chain(UiTheme::ALL.map(Self::Fixed))
    }

    pub fn label(self) -> &'static str {
        match self {
            Self::Auto => "Auto",
            Self::Fixed(theme) => theme.label(),
        }
    }

    pub(super) fn is_default(&self) -> bool {
        *self == Self::default()
    }
}

impl Default for ThemeChoice {
    fn default() -> Self {
        Self::Fixed(UiTheme::default())
    }
}

impl From<UiTheme> for ThemeChoice {
    fn from(theme: UiTheme) -> Self {
        Self::Fixed(theme)
    }
}

/// Written as `auto` or the palette's own name, so every file written before
/// Auto existed, aliases included, reads unchanged.
impl Serialize for ThemeChoice {
    fn serialize<S: serde::Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        match self {
            Self::Auto => serializer.serialize_str("auto"),
            Self::Fixed(theme) => theme.serialize(serializer),
        }
    }
}

impl<'de> Deserialize<'de> for ThemeChoice {
    fn deserialize<D: serde::Deserializer<'de>>(deserializer: D) -> Result<Self, D::Error> {
        use serde::de::{Error, IntoDeserializer};

        let name = String::deserialize(deserializer)?;
        if name == "auto" {
            return Ok(Self::Auto);
        }
        UiTheme::deserialize(name.as_str().into_deserializer())
            .map(Self::Fixed)
            .map_err(|error: serde::de::value::Error| {
                D::Error::custom(format!("{error}, or `auto`"))
            })
    }
}

#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum SessionsSide {
    #[default]
    Left,
    Right,
}

impl SessionsSide {
    pub(super) fn is_default(&self) -> bool {
        *self == Self::default()
    }
}

/// Settings that are useful while diagnosing or tuning the client surface.
///
/// The section is optional on disk so configurations written before it was
/// introduced retain their existing representation and behavior.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct AdvancedConfig {
    #[serde(skip_serializing_if = "is_false")]
    pub detailed_activity_clocks: bool,
    #[serde(skip_serializing_if = "SessionOrder::is_default")]
    pub session_order: SessionOrder,
    /// Which glyphs the dashboard draws with. `None` decides from the
    /// terminal: ASCII on the Linux console or a locale without UTF-8,
    /// Unicode otherwise.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub symbols: Option<SymbolSet>,
    #[serde(skip_serializing_if = "ToolOutput::is_default")]
    pub tool_output: ToolOutput,
    /// How many output rows an inline tool call shows, the omission marker
    /// included. Zero shows none.
    #[serde(skip_serializing_if = "is_default_tool_output_lines")]
    pub tool_output_lines: usize,
    /// Enter AFK after this many minutes without operator input. Zero
    /// disables automatic AFK.
    #[serde(skip_serializing_if = "is_zero")]
    pub auto_afk_minutes: u32,
    /// Which build of Mjolnir this computer should run. `None` keeps the
    /// installed one. The startup update check is the only reader: it
    /// installs the other build of the newest release when this differs from
    /// the running build.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub implementation: Option<Implementation>,
}

impl Default for AdvancedConfig {
    fn default() -> Self {
        Self {
            detailed_activity_clocks: false,
            session_order: SessionOrder::default(),
            symbols: None,
            tool_output: ToolOutput::default(),
            tool_output_lines: DEFAULT_TOOL_OUTPUT_LINES,
            auto_afk_minutes: 0,
            implementation: None,
        }
    }
}

/// The two builds of Mjolnir. Both read the same configuration and store
/// and speak the same protocols, so either can take over from the other.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum Implementation {
    Rust,
    Go,
}

impl Implementation {
    /// The build this program is. Everything that says which build is
    /// running reads it: `mj --version`, the build a daemon publishes, the
    /// dashboard's stamp, the web viewer and the update check. The Go
    /// build's counterpart is `core.RunningImplementation`.
    pub const RUNNING: Self = Self::Rust;

    pub fn label(self) -> &'static str {
        match self {
            Self::Rust => "Rust",
            Self::Go => "Go",
        }
    }

    /// The lowercase name: the configuration value, and what `mj --version`
    /// and a daemon's published build carry.
    pub const fn id(self) -> &'static str {
        match self {
            Self::Rust => "rust",
            Self::Go => "go",
        }
    }

    /// The build `id` names, if it names one.
    pub fn from_id(id: &str) -> Option<Self> {
        [Self::Rust, Self::Go]
            .into_iter()
            .find(|build| build.id() == id)
    }

    /// The release version with the running build, as `mj --version` and
    /// the web viewer show it: `3.1.0 (rust)`.
    pub fn running_version() -> &'static str {
        static TEXT: std::sync::OnceLock<String> = std::sync::OnceLock::new();
        TEXT.get_or_init(|| format!("{} ({})", env!("CARGO_PKG_VERSION"), Self::RUNNING.id()))
    }

    /// Whether releases publish this build for a platform, named as Rust's
    /// `std::env::consts::OS` and `ARCH` name it. The Go build is published
    /// for Linux on x86_64 and arm64 only; the Rust build everywhere.
    pub fn published_for(self, os: &str, arch: &str) -> bool {
        match self {
            Self::Rust => true,
            Self::Go => os == "linux" && matches!(arch, "x86_64" | "aarch64"),
        }
    }

    /// Whether this computer can run either build: only then is there a
    /// choice of build for Settings to offer.
    pub fn choice_available_here() -> bool {
        [Self::Rust, Self::Go]
            .into_iter()
            .all(|build| build.published_for(std::env::consts::OS, std::env::consts::ARCH))
    }

    /// The build the configuration at `path` asks for, read on its own so a
    /// mistake elsewhere in the file cannot stop the startup update check.
    /// A missing file asks for nothing.
    pub fn load_preference(path: &std::path::Path) -> anyhow::Result<Option<Self>> {
        use anyhow::Context;
        #[derive(Default, Deserialize)]
        #[serde(default)]
        struct Preference {
            advanced: Advanced,
        }
        #[derive(Default, Deserialize)]
        #[serde(default)]
        struct Advanced {
            implementation: Option<Implementation>,
        }
        let contents = match std::fs::read_to_string(path) {
            Ok(contents) => contents,
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => return Ok(None),
            Err(error) => {
                return Err(error).with_context(|| format!("read {}", path.display()));
            }
        };
        let preference: Preference = toml::from_str(&contents)
            .with_context(|| format!("read advanced.implementation from {}", path.display()))?;
        Ok(preference.advanced.implementation)
    }
}

pub const DEFAULT_TOOL_OUTPUT_LINES: usize = 5;

fn is_default_tool_output_lines(lines: &usize) -> bool {
    *lines == DEFAULT_TOOL_OUTPUT_LINES
}

fn is_zero(value: &u32) -> bool {
    *value == 0
}

/// How the conversation draws tool calls.
///
/// `Grouped` folds a run of finished calls into one row of short names and
/// keeps only the newest thought of the run. `Inline` gives every call its
/// own row with its full command and a few lines of its output, and keeps
/// every thought, the way Codex draws a turn.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum ToolOutput {
    #[default]
    Grouped,
    Inline,
}

impl ToolOutput {
    pub(super) fn is_default(&self) -> bool {
        *self == Self::default()
    }
}

/// The character set the dashboard draws status symbols, borders, and
/// separators with.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum SymbolSet {
    Unicode,
    Ascii,
}

/// How the dashboard tells the person about a session they are not looking
/// at: one that asked a question, failed, or finished with an unread answer.
///
/// `Terminal` rings the terminal bell and works over SSH and inside a
/// multiplexer, which is why it is the default. `System` also posts a desktop
/// notification through `osascript` on macOS, `notify-send` on Linux, or a
/// PowerShell toast on Windows.
/// `Off` reports nothing. Independently of the mode, `title` keeps the
/// terminal window title showing how many sessions are waiting.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(default)]
pub struct NotifyConfig {
    pub mode: NotifyMode,
    /// Whether a notification also rings the terminal bell. Off leaves the
    /// system notification alone as the only signal.
    pub bell: bool,
    /// How long a session must stay in need of a person before it is
    /// reported, so a question the agent answers itself does not ring.
    pub delay_seconds: u64,
    /// Whether the terminal title shows the waiting and unread counts.
    pub title: bool,
}

impl Default for NotifyConfig {
    fn default() -> Self {
        Self {
            mode: NotifyMode::Terminal,
            bell: true,
            delay_seconds: 2,
            title: true,
        }
    }
}

impl NotifyConfig {
    pub(super) fn is_default(&self) -> bool {
        self == &Self::default()
    }
}

#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum NotifyMode {
    Off,
    #[default]
    Terminal,
    System,
}

/// How the Sessions pane orders its rows.
///
/// `Project` groups sessions under a heading per project, in creation order,
/// which keeps related work together. `Priority` drops the headings and lists
/// the sessions that need a person first: waiting for input, then failed,
/// then unread, then working, then idle, newest activity first within a level.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum SessionOrder {
    #[default]
    Project,
    Priority,
}

impl SessionOrder {
    pub(super) fn is_default(&self) -> bool {
        *self == Self::default()
    }
}

impl AdvancedConfig {
    pub(super) fn is_default(&self) -> bool {
        self == &Self::default()
    }
}
