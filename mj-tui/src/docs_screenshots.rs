//! Deterministic documentation captures rendered by the real terminal UI.
//!
//! The test is ignored because it writes committed documentation assets. Run
//! it explicitly whenever the terminal surface changes. Clear `NO_COLOR` so
//! Settings describes the same theme as the captured terminal palette:
//!
//!     NO_COLOR= cargo test -p brokk-mj-tui generate_documentation_screenshots -- --ignored --nocapture

use std::collections::BTreeMap;
use std::fmt::Write as _;
use std::fs;
use std::path::{Path, PathBuf};
use std::time::{SystemTime, UNIX_EPOCH};

use ratatui::Terminal;
use ratatui::backend::TestBackend;
use ratatui::buffer::Buffer;
use ratatui::style::{Color, Modifier};

use mj_chat::chat::{ActiveChat, ChatState, Notices, SessionHeaderIdentity};
use mj_core::config::{HarnessKind, HarnessProfile, ProjectBundle, ProjectRepository};
use mj_core::state::{
    MaterializedExecutionState, MaterializedSession, STATE_VERSION, SessionState, State,
    TranscriptBody,
};

use mj_client::quota::{ProfileQuota, QuotaWindow};
use mj_core::targets::{DeploymentCapacityKind, DeploymentCapacityTarget, DeploymentCapacityUsage};

use crate::combined::render_combined_for_test;
use crate::test_support::{
    agent_message, buffer_lines, chord, config, materialized_session_for, open_new_session_wizard,
    open_palette, running_session, transcript_item,
};
use crate::{DashboardState, Focus, PaneSize, SupportPane};

const COLUMNS: u16 = 140;
const ROWS: u16 = 42;
const CELL_WIDTH: u16 = 9;
const CELL_HEIGHT: u16 = 18;
const PADDING: u16 = 14;
const TERMINAL_BACKGROUND: &str = "#0f1214";
const CONVERSATION_ID: &str = "terminal-polish";
const CONVERSATION_TITLE: &str = "Polish the terminal workspace";

#[tokio::test]
#[ignore = "writes the committed documentation screenshots"]
async fn generate_documentation_screenshots() {
    let output = documentation_screenshot_directory();
    fs::create_dir_all(&output).expect("create documentation screenshot directory");

    let mut dashboard = documentation_dashboard();
    capture(
        &output.join("dashboard.svg"),
        "Mjolnir terminal workspace",
        "The Mjolnir terminal workspace with session navigation, a conversation containing user, agent, and tool messages, an unsent prompt, target capacity, quota, and contextual keyboard controls.",
        &mut dashboard,
    );

    let mut wizard = documentation_dashboard();
    open_new_session_wizard(&mut wizard);
    capture(
        &output.join("new-session.svg"),
        "Mjolnir new-session wizard",
        "The Mjolnir new-session wizard over the terminal workspace, at the profile-selection step.",
        &mut wizard,
    );

    let mut palette = documentation_dashboard();
    open_palette(&mut palette);
    capture(
        &output.join("command-palette.svg"),
        "Mjolnir command palette",
        "The Mjolnir command palette over the terminal workspace, with session, pane, and global commands grouped together.",
        &mut palette,
    );

    let mut setup = documentation_dashboard();
    chord(&mut setup, crate::CommandId::OpenConfig);
    capture(
        &output.join("setup.svg"),
        "Mjolnir Settings",
        "The compact Settings modal with Interface, Notifications, Advanced, Agent Profiles, Projects, Machines, Runtimes, Code Review, and Web Access settings.",
        &mut setup,
    );

    println!("wrote documentation screenshots to {}", output.display());
}

fn documentation_screenshot_directory() -> PathBuf {
    Path::new(env!("CARGO_MANIFEST_DIR"))
        .parent()
        .expect("mj-tui belongs to the workspace")
        .join("docs/src/assets/screenshots")
}

fn documentation_dashboard() -> DashboardState {
    let mut config = config();
    config.bundles = BTreeMap::from([(
        "mjolnir".into(),
        ProjectBundle {
            primary_repo: "mjolnir".into(),
            repositories: vec![ProjectRepository {
                id: "mjolnir".into(),
                github: Some("BrokkAi/mjolnir".into()),
                local: None,
                destination: PathBuf::from("mjolnir"),
                git_ref: None,
                mbx_namespace: None,
            }],
        },
    )]);
    config.profiles.insert(
        "kimi-1".into(),
        HarnessProfile {
            ..mj_core::config::HarnessProfile::new(
                HarnessKind::Kimi,
                PathBuf::from("/profiles/kimi"),
            )
        },
    );

    let now = chrono::Utc::now().to_rfc3339();
    let mut sessions = mj_core::snapshot_map::SnapshotMap::new();
    for (index, (id, title, profile, harness, target)) in [
        (
            CONVERSATION_ID,
            CONVERSATION_TITLE,
            "codex-1",
            HarnessKind::Codex,
            "podman",
        ),
        (
            "recovery-audit",
            "Audit checkpoint recovery",
            "claude-1",
            HarnessKind::Claude,
            "podman",
        ),
        (
            "target-guides",
            "Expand the target guides",
            "kimi-1",
            HarnessKind::Kimi,
            "podman",
        ),
    ]
    .into_iter()
    .enumerate()
    {
        let mut session = running_session();
        session.id = id.into();
        session.title = title.into();
        session.acp_session_title = None;
        session.session_title_override = Some(title.into());
        session.harness_kind = harness;
        session.last_profile = profile.into();
        session.bundle_id = "mjolnir".into();
        session.target_template_id = target.into();
        session.native_session_id = Some(format!("native-{index}"));
        session.created_at.clone_from(&now);
        session.updated_at.clone_from(&now);
        session.workspace_id = if index == 2 {
            "maintenance".into()
        } else {
            "default".into()
        };
        session.state = if index == 2 {
            SessionState::Stopped
        } else {
            SessionState::Running
        };
        sessions.insert(session.id.clone(), session);
    }

    let refreshed = now_epoch_seconds();
    let quotas = BTreeMap::from([
        (
            "claude-1".into(),
            profile_quota("claude-1", HarnessKind::Claude, 73, 84, refreshed),
        ),
        (
            "codex-1".into(),
            profile_quota("codex-1", HarnessKind::Codex, 61, 92, refreshed),
        ),
        (
            "codex-2".into(),
            profile_quota("codex-2", HarnessKind::Codex, 38, 77, refreshed),
        ),
        (
            "kimi-1".into(),
            ProfileQuota {
                account_identity_hash: None,

                paid_credits: None,
                monthly_price_usd: None,
                banked_resets: None,
                profile_id: "kimi-1".into(),
                harness: HarnessKind::Kimi,
                windows: Vec::new(),
                extra: Some("API".into()),
                error: None,
                refreshed_at_epoch_seconds: refreshed,
                rate_limited_until_epoch_seconds: None,
                next_check_at_epoch_seconds: None,
            },
        ),
    ]);
    let mut dashboard = DashboardState::new(
        config,
        State {
            close_kinds: Default::default(),
            last_oracle_choices: Default::default(),
            operator_presence: Default::default(),
            last_subagent_policies: Default::default(),
            subagents: Default::default(),
            environment_owners: Default::default(),
            version: STATE_VERSION,
            sessions,
            mount_history: Default::default(),
            container_sizes: Default::default(),
        },
        quotas,
    );
    dashboard.set_workspace_name("Mjolnir".into());
    dashboard.set_workspace_names(BTreeMap::from([
        ("default".into(), "Mjolnir".into()),
        ("maintenance".into(), "Maintenance".into()),
    ]));
    dashboard.select_active_session(CONVERSATION_ID);
    dashboard.set_current_session(Some(CONVERSATION_ID));
    dashboard.set_pane_size(SupportPane::Sessions, PaneSize::Standard);
    dashboard.focus = Focus::Prompt;

    dashboard.apply_materialized_session(&documentation_conversation());
    apply_documentation_transcript(
        &mut dashboard,
        "recovery-audit",
        vec![agent_message(
            1,
            "Checkpoint verification and fresh-target resume paths are covered.",
        )],
        true,
        refreshed,
    );
    apply_documentation_transcript(
        &mut dashboard,
        "target-guides",
        vec![agent_message(
            1,
            "Podman, Docker, SSH, Apple container, and EC2 guides are linked.",
        )],
        false,
        refreshed,
    );

    dashboard.set_deployment_capacity_targets(vec![DeploymentCapacityTarget {
        stable_identity: None,
        id: "local".into(),
        host: "local".into(),
        target_ids: vec!["podman".into()],
        kind: DeploymentCapacityKind::Host,
        local: true,
        probes: Vec::new(),
        local_storage_paths: Vec::new(),
        storage_warning: None,
        probe_error: None,
    }]);
    dashboard.apply_deployment_capacity(
        "local",
        Ok(Some(DeploymentCapacityUsage {
            ec2_instance_type: None,
            physical_memory: None,
            memory_pool: false,
            cpu_percent: Some(27),
            memory_used_bytes: 19 * 1024 * 1024 * 1024,
            memory_total_bytes: 64 * 1024 * 1024 * 1024,
            logical_cores: 16,
            disk_total_bytes: Some(1_000 * 1024 * 1024 * 1024),
            storage: Vec::new(),
        })),
        refreshed,
    );
    dashboard
}

fn documentation_conversation() -> MaterializedSession {
    let mut conversation = materialized_session_for(
        CONVERSATION_ID,
        vec![
            transcript_item(
                1,
                TranscriptBody::User {
                    content: vec![serde_json::json!({
                        "type": "text",
                        "text": "Refresh the terminal styling while keeping the current panels."
                    })],
                },
            ),
            agent_message(
                2,
                "I'll give the navigation, conversation, and prompt a consistent visual treatment.",
            ),
            transcript_item(
                3,
                TranscriptBody::Tool {
                    call: (serde_json::json!({
                        "toolCallId": "inspect-terminal",
                        "title": "Inspect terminal layout and shared styles",
                        "kind": "read",
                        "status": "completed",
                        "content": []
                    }))
                    .into(),
                    terminal_outputs: Vec::new(),
                    terminal_refs: Vec::new(),
                    presentation: None,
                },
            ),
            agent_message(
                4,
                "**The workspace is now easier to scan.**\n\n\
                 - Quiet graphite panels with mint focus accents\n\
                 - Clear author labels and readable conversation spacing\n\
                 - Compact session details and a distinct prompt\n\n\
                 The shared styles live in `mj-chat/src/theme.rs`; session behavior is unchanged.",
            ),
        ],
    );
    conversation.execution = MaterializedExecutionState::Idle;
    conversation.last_activity_at_ms =
        Some(i64::try_from(now_epoch_seconds()).unwrap() * 1_000 - 3_000);
    conversation
}

fn apply_documentation_transcript(
    dashboard: &mut DashboardState,
    session_id: &str,
    transcript: Vec<std::sync::Arc<mj_core::state::TranscriptItem>>,
    running: bool,
    now_epoch_seconds: u64,
) {
    let now_ms = i64::try_from(now_epoch_seconds).unwrap_or(i64::MAX / 1_000) * 1_000;
    let mut materialized = materialized_session_for(session_id, transcript);
    materialized.execution = if running {
        MaterializedExecutionState::Running {
            started_at_ms: now_ms - 74_000,
        }
    } else {
        MaterializedExecutionState::Idle
    };
    materialized.last_activity_at_ms = Some(now_ms - 3_000);
    dashboard.apply_materialized_session(&materialized);
}

fn profile_quota(
    profile_id: &str,
    harness: HarnessKind,
    weekly_remaining: u8,
    five_hour_remaining: u8,
    refreshed: u64,
) -> ProfileQuota {
    ProfileQuota {
        account_identity_hash: None,

        paid_credits: None,
        monthly_price_usd: None,
        banked_resets: None,
        profile_id: profile_id.into(),
        harness,
        windows: vec![
            QuotaWindow {
                label: "Weekly".into(),
                remaining_percent: Some(weekly_remaining),
                duration_seconds: None,
                model_scope: None,
                used: None,
                limit: None,
                resets: Some("4d".into()),
                resets_at_epoch_seconds: None,
            },
            QuotaWindow {
                label: "5h".into(),
                remaining_percent: Some(five_hour_remaining),
                duration_seconds: None,
                model_scope: None,
                used: None,
                limit: None,
                resets: Some("2h 14m".into()),
                resets_at_epoch_seconds: None,
            },
        ],
        extra: None,
        error: None,
        refreshed_at_epoch_seconds: refreshed,
        rate_limited_until_epoch_seconds: None,
        next_check_at_epoch_seconds: None,
    }
}

fn now_epoch_seconds() -> u64 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap_or_default()
        .as_secs()
}

fn capture(path: &Path, title: &str, description: &str, dashboard: &mut DashboardState) {
    // The real combined renderer needs an attached chat as well as session-list
    // state. This in-memory backend cannot contact a daemon or live session.
    let fixture = mj_client::session::replacement_session_test_fixture(CONVERSATION_ID, 4);
    let mut chat = ActiveChat::open(
        fixture.stopped,
        "mjolnir",
        None,
        fixture.control,
        SessionHeaderIdentity::default(),
        String::new(),
        Notices::default(),
    );
    *chat = ChatState::from_materialized(&documentation_conversation(), &[], &[]);
    chat.set_header_summary("podman", "codex-1", CONVERSATION_TITLE);
    chat.set_harness_kind(HarnessKind::Codex);
    chat.set_draft("Check the narrow-terminal layout and the light theme next.".into());
    let mut chats = BTreeMap::from([(CONVERSATION_ID.to_owned(), chat)]);
    let mut terminal = Terminal::new(TestBackend::new(COLUMNS, ROWS)).expect("test terminal");
    terminal
        .draw(|frame| {
            render_combined_for_test(frame, dashboard, &mut chats, &BTreeMap::new(), false);
        })
        .expect("render documentation frame");
    if dashboard.mode == crate::Mode::Dashboard {
        let visible = buffer_lines(terminal.backend().buffer()).join("\n");
        for content in [
            "Refresh the terminal styling",
            "The workspace is now easier to scan.",
            "Check the narrow-terminal layout",
        ] {
            assert!(
                visible.contains(content),
                "capture must display {content}:\n{visible}"
            );
        }
    }
    let svg = buffer_svg(terminal.backend().buffer(), title, description);
    fs::write(path, svg).unwrap_or_else(|error| panic!("write {}: {error}", path.display()));
}

pub(crate) fn buffer_svg(buffer: &Buffer, title: &str, description: &str) -> String {
    let width = buffer.area.width * CELL_WIDTH + PADDING * 2;
    let height = buffer.area.height * CELL_HEIGHT + PADDING * 2;
    let mut svg = String::new();
    writeln!(
        svg,
        r#"<svg xmlns="http://www.w3.org/2000/svg" width="{width}" height="{height}" viewBox="0 0 {width} {height}" role="img" aria-labelledby="title description">"#
    )
    .unwrap();
    writeln!(svg, "  <title id=\"title\">{}</title>", xml_escape(title)).unwrap();
    writeln!(
        svg,
        "  <desc id=\"description\">{}</desc>",
        xml_escape(description)
    )
    .unwrap();
    writeln!(
        svg,
        "  <rect width=\"100%\" height=\"100%\" rx=\"8\" fill=\"{TERMINAL_BACKGROUND}\"/>"
    )
    .unwrap();
    writeln!(
        svg,
        "  <g font-family=\"Source Code Pro, JetBrains Mono, Menlo, Consolas, monospace\" font-size=\"15\" font-variant-ligatures=\"none\">"
    )
    .unwrap();

    for y in buffer.area.y..buffer.area.bottom() {
        let background_at = |x| {
            let cell = &buffer[(x, y)];
            if cell.modifier.contains(Modifier::REVERSED) {
                cell.fg
            } else {
                cell.bg
            }
        };
        let mut start = buffer.area.x;
        while start < buffer.area.right() {
            let background = background_at(start);
            let mut end = start + 1;
            while end < buffer.area.right() && background_at(end) == background {
                end += 1;
            }
            if background != Color::Reset {
                writeln!(svg,
                    "    <rect x=\"{}\" y=\"{}\" width=\"{}\" height=\"{CELL_HEIGHT}\" fill=\"{}\"/>",
                    PADDING + (start - buffer.area.x) * CELL_WIDTH,
                    PADDING + (y - buffer.area.y) * CELL_HEIGHT,
                    (end - start) * CELL_WIDTH,
                    color_hex(background, TERMINAL_BACKGROUND),
                ).unwrap();
            }
            start = end;
        }
        for x in buffer.area.x..buffer.area.right() {
            let cell = &buffer[(x, y)];
            let reversed = cell.modifier.contains(Modifier::REVERSED);
            let foreground = if reversed { cell.bg } else { cell.fg };
            let draw_x = PADDING + (x - buffer.area.x) * CELL_WIDTH;
            let draw_y = PADDING + (y - buffer.area.y) * CELL_HEIGHT;

            let symbol = cell.symbol();
            if symbol.trim().is_empty() {
                continue;
            }
            let mut attributes = String::new();
            if cell.modifier.contains(Modifier::BOLD) {
                attributes.push_str(" font-weight=\"700\"");
            }
            if cell.modifier.contains(Modifier::DIM) {
                attributes.push_str(" opacity=\"0.62\"");
            }
            if cell.modifier.contains(Modifier::ITALIC) {
                attributes.push_str(" font-style=\"italic\"");
            }
            if cell.modifier.contains(Modifier::UNDERLINED) {
                attributes.push_str(" text-decoration=\"underline\"");
            }
            writeln!(
                svg,
                "    <text x=\"{draw_x}\" y=\"{}\" fill=\"{}\"{attributes}>{}</text>",
                draw_y + 14,
                color_hex(foreground, "#efede8"),
                xml_escape(symbol)
            )
            .unwrap();
        }
    }
    svg.push_str("  </g>\n</svg>\n");
    svg
}

// Captures reproduce the terminal's rendered colors exactly, including the
// standard indexed color cube; this encoder does not choose live UI colors.
#[allow(clippy::disallowed_methods)]
fn color_hex(color: Color, fallback: &str) -> String {
    match color {
        Color::Rgb(red, green, blue) => return format!("#{red:02x}{green:02x}{blue:02x}"),
        Color::Indexed(index) => {
            return match index {
                0..=15 => color_hex(
                    [
                        Color::Black,
                        Color::Red,
                        Color::Green,
                        Color::Yellow,
                        Color::Blue,
                        Color::Magenta,
                        Color::Cyan,
                        Color::Gray,
                        Color::DarkGray,
                        Color::LightRed,
                        Color::LightGreen,
                        Color::LightYellow,
                        Color::LightBlue,
                        Color::LightMagenta,
                        Color::LightCyan,
                        Color::White,
                    ][usize::from(index)],
                    fallback,
                ),
                16..=231 => {
                    let cube = index - 16;
                    let level = |value: u8| if value == 0 { 0 } else { 55 + value * 40 };
                    color_hex(
                        Color::Rgb(level(cube / 36), level((cube / 6) % 6), level(cube % 6)),
                        fallback,
                    )
                }
                _ => {
                    let gray = 8 + (index - 232) * 10;
                    color_hex(Color::Rgb(gray, gray, gray), fallback)
                }
            };
        }
        Color::Reset => fallback,
        Color::Black => "#09070e",
        Color::Red => "#ff6b6b",
        Color::Green => "#64d98b",
        Color::Yellow => "#f2c94c",
        Color::Blue => "#69a7ff",
        Color::Magenta => "#c792ff",
        Color::Cyan => "#70d7e8",
        Color::Gray => "#b8adc9",
        Color::DarkGray => "#71677f",
        Color::LightRed => "#ff9292",
        Color::LightGreen => "#8ee8aa",
        Color::LightYellow => "#ffe184",
        Color::LightBlue => "#9bc4ff",
        Color::LightMagenta => "#d9b5ff",
        Color::LightCyan => "#a5ecf5",
        Color::White => "#f4f0fa",
    }
    .to_owned()
}

fn xml_escape(value: &str) -> String {
    value
        .replace('&', "&amp;")
        .replace('<', "&lt;")
        .replace('>', "&gt;")
        .replace('"', "&quot;")
        .replace('\'', "&apos;")
}
