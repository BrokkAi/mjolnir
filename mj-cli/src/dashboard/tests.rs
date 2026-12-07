#[test]
fn detaching_hidden_chat_preserves_unread_background_events() {
    assert_eq!(super::detach_read_frontier(false, 20, 12), 12);
    assert_eq!(super::detach_read_frontier(true, 20, 12), 20);
    assert_eq!(super::detach_read_frontier(true, 10, 12), 12);
}

use super::*;
use mj_chat::chat::{ActiveChat, Notices, SessionHeaderIdentity};
use mj_core::state::State;
use mj_core::storage::RetiredDetachedDraft;
use mj_tui::render_combined;
use ratatui::Terminal;
use ratatui::backend::TestBackend;
use ratatui::layout::Position;

#[test]
fn background_records_preserve_read_positions_without_resurrecting_sessions() {
    let mut old = mj_core::snapshot_map::SnapshotMap::from([(
        "session-1".to_owned(),
        live_session("session-1", "2026-09-19T00:00:00Z"),
    )]);
    let id = old.keys().next().unwrap().clone();
    old.get_mut(&id).unwrap().viewed_through_event_ordinal = 8;
    let mut incoming = old.clone();
    incoming.get_mut(&id).unwrap().viewed_through_event_ordinal = 2;
    read_receipts::preserve_read_positions(&mut incoming, &old);
    assert_eq!(incoming[&id].viewed_through_event_ordinal, 8);
    incoming.get_mut(&id).unwrap().viewed_through_event_ordinal = 10;
    read_receipts::preserve_read_positions(&mut incoming, &old);
    assert_eq!(incoming[&id].viewed_through_event_ordinal, 10);
    incoming.remove(&id);
    read_receipts::preserve_read_positions(&mut incoming, &old);
    assert!(!incoming.contains_key(&id));
}
use ratatui::style::Modifier;

fn mouse(kind: MouseEventKind, column: u16, row: u16) -> Event {
    Event::Mouse(MouseEvent {
        kind,
        column,
        row,
        modifiers: KeyModifiers::NONE,
    })
}

fn open_test_chat(session_id: &str) -> ActiveChat {
    open_test_chat_with_notices(session_id, Notices::default())
}

/// The same chat, but with a notice handle the caller keeps, so a test can
/// read what the conversation reported.
fn open_test_chat_with_notices(session_id: &str, notices: Notices) -> ActiveChat {
    let fixture = mj_client::session::replacement_session_test_fixture(session_id, 1);
    ActiveChat::open(
        fixture.stopped,
        "bundle-1",
        None,
        fixture.control,
        SessionHeaderIdentity::default(),
        String::new(),
        notices,
    )
}

/// A dashboard with profiles and a target, so the adaptive layout draws
/// its three panes with text in them.
pub(super) fn populated_dashboard() -> DashboardState {
    populated_dashboard_with(|_| {})
}

/// [`populated_dashboard`] with its two sessions adjusted before the
/// dashboard first sees them.
fn populated_dashboard_with(adjust: impl FnOnce(&mut State)) -> DashboardState {
    let mut config = Config::default();
    for (id, kind) in [
        ("claude-1", mj_core::config::HarnessKind::Claude),
        ("codex-1", mj_core::config::HarnessKind::Codex),
    ] {
        config.profiles.insert(
            id.into(),
            mj_core::config::HarnessProfile {
                enabled: true,
                context_window_bytes: None,
                models: Default::default(),
                legacy_subagents: Default::default(),
                guardian_review_model: None,
                legacy_muse_auto_review: None,
                load_balancing_may_consume_credits: false,
                claude_permission_mode: None,
                mjolnir_guardian: true,
                aws: None,
                codex_profile: None,
                environment: Default::default(),
                ..mj_core::config::HarnessProfile::new(
                    kind,
                    std::path::PathBuf::from("/profiles").join(id),
                )
            },
        );
    }
    config.targets.insert(
        "podman".into(),
        mj_core::config::TargetTemplate::LocalPodman {
            container: mj_core::config::ContainerTemplate {
                gpus: None,
                shm_size: None,
                memory_hard_limit: None,
                build_cache: None,
                image: "ubuntu:24.04".into(),
                pull_policy: Default::default(),
                platform: None,
                cpus: None,
                memory: None,
                environment: Default::default(),
                workspace_storage: Default::default(),
            },
        },
    );
    config.bundles.insert(
        "hel".into(),
        mj_core::config::ProjectBundle {
            primary_repo: "project".into(),
            repositories: vec![mj_core::config::ProjectRepository {
                id: "project".into(),
                github: Some("owner/project".into()),
                local: None,
                destination: "project".into(),
                git_ref: None,
                mbx_namespace: None,
            }],
        },
    );
    let mut state = State::default();
    for (id, title) in [("session-1", "First"), ("session-2", "Second")] {
        state.sessions.insert(
            id.into(),
            mj_core::state::SessionRecord {
                published_mirror_at_ms: None,
                lifecycle_generation_pinned: false,
                oracle_choice: None,
                oracle: true,
                notifications_ignored: false,
                project: None,
                target_runtime: None,
                machine_id: None,
                launch_base: None,
                launch_branch: None,
                checkout: None,
                publication: None,
                build_cache: None,
                container_workspace: None,
                subagents: None,
                create_managed_worktree: None,
                workspace_id: mj_core::workspace::DEFAULT_WORKSPACE_ID.to_owned(),
                archived: false,
                id: id.into(),
                title: title.into(),
                harness_kind: mj_core::config::HarnessKind::Codex,
                last_profile: "codex-1".into(),
                staged_aws_profile: None,
                bundle_id: "hel".into(),
                project_directory: None,
                managed_worktree: None,
                review: None,
                no_project_memory: false,
                no_github_events: false,
                no_github_credentials: false,
                target_template_id: "podman".into(),
                resource_allocation: None,
                additional_mounts: Vec::new(),
                state: mj_core::state::SessionState::Running,
                target: None,
                native_session_id: None,
                acp_session_title: None,
                session_title_override: None,
                created_at: "2026-08-14T00:00:00Z".into(),
                updated_at: "2026-08-14T00:00:00Z".into(),
                viewed_through_event_ordinal: 0,
                draft_input: String::new(),
                last_error: None,
                dismissed_failure: None,
                failure_generation: 0,
                last_checkpoint_error: None,
                checkpoint: None,
            },
        );
    }
    adjust(&mut state);
    DashboardState::new(config, state, std::collections::BTreeMap::new())
}

fn escape() -> Event {
    Event::Key(crossterm::event::KeyEvent::new(
        KeyCode::Esc,
        KeyModifiers::NONE,
    ))
}

fn plain_key(code: crossterm::event::KeyCode) -> crossterm::event::KeyEvent {
    crossterm::event::KeyEvent::new(code, crossterm::event::KeyModifiers::NONE)
}

fn prefix_key() -> crossterm::event::KeyEvent {
    crossterm::event::KeyEvent::new(
        crossterm::event::KeyCode::Char('b'),
        crossterm::event::KeyModifiers::CONTROL,
    )
}

fn route(dashboard: &mut DashboardState, keys: &[crossterm::event::KeyEvent]) -> KeyRoute {
    let mut route = KeyRoute::Forward;
    for key in keys {
        route = match dashboard.route_bound_key(key) {
            KeyRoute::Command { id, .. } if !dashboard.command_allowed_now(id) => {
                KeyRoute::Consumed
            }
            decided => decided,
        };
    }
    route
}

#[test]
fn escape_cancels_opening_without_stealing_modal_or_quit_keys() {
    assert!(opening_cancel_event(&escape(), true, false, false));
    assert!(!opening_cancel_event(&escape(), true, true, false));
    assert!(!opening_cancel_event(&escape(), false, false, false));
    // Hard-won: 4c23909e0: attaching a conversation stole Esc from the focused inline form.
    assert!(!opening_cancel_event(
        &Event::Key(plain_key(KeyCode::Esc)),
        true,
        false,
        true
    ));
    let quit = Event::Key(plain_key(KeyCode::Char('q')));
    assert!(!opening_cancel_event(&quit, true, false, false));
    let mut dashboard = populated_dashboard();
    assert_eq!(
        route(
            &mut dashboard,
            &[prefix_key(), plain_key(KeyCode::Char('q'))]
        ),
        KeyRoute::Command {
            id: CommandId::QuitDetach,
            index: None
        }
    );
}

#[tokio::test]
async fn delayed_attachment_cannot_land_after_a_to_b_to_a_or_layout_restore() {
    let mut dashboard = populated_dashboard();
    dashboard.select_active_session("session-1");
    let pane = dashboard.focused_pane();
    let assignment = dashboard.pane_assignment(pane).unwrap();
    let mut attachment = attachment::SessionAttachment::default();
    attachment.bind(pane, assignment);
    let (finish, wait) = tokio::sync::oneshot::channel();
    let (report, received) = tokio::sync::oneshot::channel();
    attachment.spawn(
        "session-1",
        Duration::from_secs(5),
        async move { wait.await.map_err(|error| error.to_string()) },
        move |generation, result| {
            report.send((generation, result)).unwrap();
        },
    );
    // No supervisor pass occurs between these input events and the reply.
    dashboard.select_active_session("session-2");
    dashboard.select_active_session("session-1");
    finish.send(()).unwrap();
    let (generation, result) = received.await.unwrap();
    assert!(result.is_ok());
    // Hard-won: a882023b6: reconciliation rebound an old task to a new A-to-B-to-A assignment.
    attachment.observe_pane(&dashboard, pane, "session-1");
    assert!(!attachment.accepts_pane_result(generation, assignment, &dashboard, pane, "session-1"));
    assert!(!attachment.accepts_surface_result(generation, &dashboard, "session-1"));
    assert_eq!(dashboard.selected_session_id(), Some("session-1"));

    // A new attempt for the current assignment can complete, even if another
    // pane became active while it was loading.
    let current = dashboard.pane_assignment(pane).unwrap();
    attachment.bind(pane, current);
    let (report, received) = tokio::sync::oneshot::channel();
    attachment.spawn(
        "session-1",
        Duration::from_secs(5),
        async { Ok(()) },
        move |generation, _| {
            report.send(generation).unwrap();
        },
    );
    let generation = received.await.unwrap();
    let other = dashboard
        .split_focused_pane(ratatui::layout::Direction::Horizontal, Some("session-2"))
        .unwrap();
    assert!(attachment.accepts_pane_result(generation, current, &dashboard, pane, "session-1"));
    assert!(attachment.accepts_surface_result(generation, &dashboard, "session-1"));
    assert_eq!(dashboard.selected_session_id(), Some("session-2"));
    assert_eq!(dashboard.focused_pane(), other);

    let saved = dashboard.export_conversation_layout();
    dashboard.set_active_workspace(Some("another-workspace".into()));
    dashboard.set_active_workspace(Some("default".into()));
    assert_eq!(dashboard.export_conversation_layout(), saved);
    assert!(!attachment.accepts_pane_result(generation, current, &dashboard, pane, "session-1"));
    let restored = dashboard.pane_assignment(pane).unwrap();
    dashboard.close_pane(pane);
    assert!(!attachment.accepts_pane_result(generation, restored, &dashboard, pane, "session-1"));
    // Hard-won: 9739e9996: a queued result joined a restored pane that had never bound an interest.
    dashboard.set_pane_session(other, Some("session-1"));
    assert!(!attachment.accepts_surface_result(generation, &dashboard, "session-1"));
    attachment.observe_pane(&dashboard, other, "session-1");
    assert!(!attachment.accepts_surface_result(generation, &dashboard, "session-1"));
    // Hard-won: e1b4abc81: departed session records accumulated; retiring them must not revive queued old results.
    let mut attachments = BTreeMap::from([("session-1".into(), attachment)]);
    dashboard.set_pane_session(other, Some("session-2"));
    attachment::retire_unused_attachments(&dashboard, &mut attachments);
    assert!(attachments.is_empty());
    dashboard.set_pane_session(other, Some("session-1"));
    let fresh = attachments.entry("session-1".into()).or_default();
    fresh.observe_pane(&dashboard, other, "session-1");
    let (report, received) = tokio::sync::oneshot::channel();
    fresh.spawn(
        "session-1",
        Duration::from_secs(5),
        async { Ok(()) },
        move |generation, _| {
            report.send(generation).unwrap();
        },
    );
    let new_generation = received.await.unwrap();
    assert!(fresh.accepts_surface_result(new_generation, &dashboard, "session-1"));
    assert!(!fresh.accepts_surface_result(generation, &dashboard, "session-1"));
}

// Hard-won: a882023b6: Esc on a pane cancelled the notification's shared attachment and left its form loading forever.
#[tokio::test]
async fn cancelling_a_pane_attachment_preserves_the_notification_lease() {
    use mj_client::runtime_feed::{CardForm, NotificationCard};
    let mut dashboard = populated_dashboard();
    dashboard.select_active_session("session-1");
    let pane = dashboard.focused_pane();
    let assignment = dashboard.pane_assignment(pane).unwrap();
    let card = NotificationCard {
        since_ms: 1,
        badge: mj_core::attention::NotificationKind::NeedsInput,
        entries: Vec::new(),
        dismissal: None,
        holder: None,
        form: Some(CardForm {
            source: mj_client::runtime_feed::CardFormSource::Elicitation,
            raised_at_ms: 1,
            request_id: "form".into(),
            message: "Answer".into(),
        }),
    };
    dashboard.set_notification_cards(Some([("session-1".into(), card)].into_iter().collect()));
    assert_eq!(
        dashboard.notification_form_session().as_deref(),
        Some("session-1")
    );
    let mut attachment = attachment::SessionAttachment::default();
    attachment.bind(pane, assignment);
    attachment.bind_notification(true);
    let (finish, wait) = tokio::sync::oneshot::channel();
    let (report, received) = tokio::sync::oneshot::channel();
    attachment.spawn(
        "session-1",
        Duration::from_secs(5),
        async move { wait.await.map_err(|error| error.to_string()) },
        move |generation, result| {
            report.send((generation, result)).unwrap();
        },
    );
    attachment.release_pane(&dashboard, pane, "session-1");
    assert!(attachment.pending());
    assert!(!attachment.pane_pending(pane));
    // Refreshes retain the cancellation, and never create a competing attach.
    attachment.bind(pane, assignment);
    attachment.bind_notification(true);
    assert!(!attachment.select("session-1"));
    assert!(!attachment.pane_pending(pane));
    finish.send(()).unwrap();
    let (generation, result) = received.await.unwrap();
    assert!(result.is_ok());
    assert!(attachment.accepts_surface_result(generation, &dashboard, "session-1"));
    assert!(!attachment.accepts_pane_result(generation, assignment, &dashboard, pane, "session-1"));
    attachment.finish();
    // Hard-won: b817d9202: a notification completion made the cancelled conversation visible again.
    let mut chats = BTreeMap::from([("session-1".into(), open_test_chat("session-1"))]);
    let mut terminal = Terminal::new(TestBackend::new(140, 40)).unwrap();
    let allowed = attachment.pane_can_show(&dashboard, pane);
    assert!(!allowed);
    terminal
        .draw(|frame| {
            let drawn = mj_tui::render_combined_with_chat_access(
                frame,
                &mut dashboard,
                &mut chats,
                &BTreeMap::new(),
                false,
                &|_, _| allowed,
            );
            assert!(drawn.is_empty());
        })
        .unwrap();
    // The notification still owns this chat after its pane closes. Retirement
    // consults this same owner instead of removing the session unconditionally.
    attachment.request_pane(pane, assignment);
    dashboard
        .split_focused_pane(ratatui::layout::Direction::Horizontal, Some("session-2"))
        .unwrap();
    dashboard.close_pane(pane);
    let attachments = BTreeMap::from([("session-1".into(), attachment)]);
    assert!(
        attachment::wanted_chat_sessions(&dashboard, &attachments, &chats).contains("session-1")
    );
    let mut attachment = attachments.into_values().next().unwrap();
    // Restore the original assignment to continue the cancellation transitions.
    dashboard.set_pane_session(dashboard.focused_pane(), Some("session-1"));
    let pane = dashboard.focused_pane();
    let assignment = dashboard.pane_assignment(pane).unwrap();
    attachment.bind(pane, assignment);
    attachment.select("session-1");
    // Without the notification, Esc really cancels. A later notification
    // request or explicit pane retry can still start its own accepted work.
    dashboard.set_notification_cards(Some(Default::default()));
    attachment.bind_notification(false);
    attachment.release_pane(&dashboard, pane, "session-1");
    assert!(!attachment.pending());
    assert!(!attachment.select("session-1"));
    // Hard-won: 4c23909e0: discarding the last notification completion rearmed a cancelled pane.
    attachment.defer();
    attachment.observe_pane(&dashboard, pane, "session-1");
    assert!(!attachment.select_for_pane(pane, "session-1"));
    attachment.bind_notification(true);
    assert!(attachment.select("session-1"));
    attachment.bind_notification(false);
    attachment.release_pane(&dashboard, pane, "session-1");
    attachment.request_pane(pane, assignment);
    assert!(attachment.select("session-1"));
}

#[tokio::test]
async fn selecting_a_loading_session_never_renders_the_previous_chat() {
    let mut dashboard = populated_dashboard();
    dashboard.select_active_session("session-1");
    let mut chats = BTreeMap::from([("session-1".to_owned(), open_test_chat("session-1"))]);
    dashboard.select_active_session("session-2");
    let pane = dashboard.focused_pane();
    dashboard.set_opening_session(Some("session-2"));
    let mut terminal = Terminal::new(TestBackend::new(140, 40)).unwrap();
    let mut drawn = Vec::new();
    terminal
        .draw(|frame| {
            drawn = render_combined(
                frame,
                &mut dashboard,
                &mut chats,
                &BTreeMap::from([(pane, "session-2".to_owned())]),
                false,
            );
        })
        .unwrap();
    assert!(!drawn.iter().any(|id| id == "session-1"));
    assert_eq!(dashboard.selected_session_id(), Some("session-2"));
    assert_eq!(dashboard.current_session_id(), Some("session-2"));
}

#[test]
fn switching_sessions_preserves_drafts_through_the_rendered_attach_composer() {
    let mut dashboard = populated_dashboard();
    let mut cache = ComposerDraftCache::default();
    cache.capture("session-1", "first unsent prompt".into(), "");
    cache.capture("session-2", "second unsent prompt".into(), "");
    let first = live_session("session-1", "2026-09-19T00:00:00Z");
    let second = live_session("session-2", "2026-09-19T00:00:00Z");
    let mut terminal = Terminal::new(TestBackend::new(140, 40)).unwrap();

    for (session, expected) in [
        (&first, "first unsent prompt"),
        (&second, "second unsent prompt"),
        (&first, "first unsent prompt!"),
    ] {
        assert_eq!(
            drafts::prepare_attach_draft(&mut cache, &mut dashboard, session),
            expected
        );
        dashboard.select_active_session(&session.id);
        dashboard.set_current_session(Some(&session.id));
        dashboard.set_opening_session(Some(&session.id));
        dashboard.focus_prompt();
        let pane = dashboard.focused_pane();
        terminal
            .draw(|frame| {
                render_combined(
                    frame,
                    &mut dashboard,
                    &mut BTreeMap::new(),
                    &BTreeMap::from([(pane, session.id.clone())]),
                    false,
                );
            })
            .unwrap();
        let screen = terminal
            .backend()
            .buffer()
            .content
            .iter()
            .map(|cell| cell.symbol())
            .collect::<String>();
        assert!(
            screen.contains(expected),
            "the pending composer must show the saved draft"
        );
        dashboard.handle_key(plain_key(KeyCode::Char('!')));
    }
    assert_eq!(
        dashboard.take_standby_prompt_draft("session-1").as_deref(),
        Some("first unsent prompt!!")
    );
    assert_eq!(
        dashboard.take_standby_prompt_draft("session-2").as_deref(),
        Some("second unsent prompt!")
    );
}

#[test]
fn clearing_a_draft_during_attach_does_not_restore_the_old_cached_text() {
    let mut dashboard = populated_dashboard();
    let mut cache = ComposerDraftCache::default();
    let mut session = live_session("session-1", "2026-09-19T00:00:00Z");
    session.draft_input = "legacy draft".into();
    drafts::prepare_attach_draft(&mut cache, &mut dashboard, &session);
    dashboard.select_active_session(&session.id);
    dashboard.set_current_session(Some(&session.id));
    dashboard.set_opening_session(Some(&session.id));
    dashboard.focus_prompt();
    dashboard.handle_key(crossterm::event::KeyEvent::new(
        KeyCode::Char('a'),
        KeyModifiers::CONTROL,
    ));
    dashboard.handle_key(crossterm::event::KeyEvent::new(
        KeyCode::Char('k'),
        KeyModifiers::CONTROL,
    ));
    assert_eq!(
        drafts::prepare_attach_draft(&mut cache, &mut dashboard, &session),
        ""
    );
    assert_eq!(cache.open(&session.id, "stale daemon draft").text, "");
}

#[tokio::test]
async fn standby_paste_and_clear_supersede_warm_text_while_a_save_is_pending() {
    let mut dashboard = populated_dashboard();
    let mut cache = ComposerDraftCache::default();
    let session = live_session("session-1", "2026-09-19T00:00:00Z");
    let mut warm = open_test_chat("session-1");
    warm.set_draft("older warm text".into());
    let chats = BTreeMap::from([("session-1".into(), warm)]);
    cache.capture("session-1", "standby".into(), "");
    let (first, _) = cache.start("session-1", false).unwrap();
    drafts::prepare_attach_draft(&mut cache, &mut dashboard, &session);
    dashboard.select_active_session(&session.id);
    dashboard.set_current_session(Some(&session.id));
    dashboard.set_opening_session(Some(&session.id));
    dashboard.focus_prompt();
    // Paste results arrive through event dispatch rather than a key edit.
    dashboard.handle_event_result(Event::Paste(" pasted after capture".into()));
    drafts::capture_editor_draft(&mut cache, &dashboard, &chats, &session.id, "");
    assert!(
        cache
            .get(&session.id)
            .unwrap()
            .text
            .contains("pasted after capture")
    );
    assert!(cache.start(&session.id, false).is_none());
    dashboard.handle_key(crossterm::event::KeyEvent::new(
        KeyCode::Char('a'),
        KeyModifiers::CONTROL,
    ));
    dashboard.handle_key(crossterm::event::KeyEvent::new(
        KeyCode::Char('k'),
        KeyModifiers::CONTROL,
    ));
    drafts::capture_editor_draft(&mut cache, &dashboard, &chats, &session.id, "");
    cache.complete(&session.id, first, true);
    let (cleared, draft) = cache.start(&session.id, false).unwrap();
    assert!(draft.text.is_empty(), "empty standby must beat warm text");
    cache.complete(&session.id, cleared, true);
    // Navigation/re-attach and final flush without edits issue no request.
    drafts::prepare_attach_draft(&mut cache, &mut dashboard, &session);
    drafts::capture_editor_draft(&mut cache, &dashboard, &chats, &session.id, "");
    assert!(cache.start(&session.id, true).is_none());
}

// Hard-won: #1486: lifecycle disposal left standby text for autosave to revive.
#[tokio::test]
async fn discarded_parked_composer_cannot_be_captured_or_saved_again() {
    let mut dashboard = populated_dashboard();
    let mut cache = ComposerDraftCache::default();
    let mut warm = open_test_chat("session-1");
    warm.set_draft("parked unsent prompt".into());
    let composer = warm.take_live_composer().unwrap();
    dashboard.adopt_standby_composer("session-1", composer);
    let mut chats = BTreeMap::from([("session-1".into(), warm)]);
    drafts::capture_editor_draft(&mut cache, &dashboard, &chats, "session-1", "");
    let (pending, _) = cache.start("session-1", false).unwrap();
    cache.capture("session-1", "newer abandoned prompt".into(), "");

    // Both stopped-child and workspace-removal owners use this disposal path.
    discard_session_composer(&mut dashboard, &mut chats, &mut cache, "session-1");
    assert!(
        !dashboard
            .standby_session_ids()
            .iter()
            .any(|id| id == "session-1")
    );
    assert!(!chats.contains_key("session-1"));
    // Even a capture already holding the ID cannot resurrect the removed editor.
    drafts::capture_editor_draft(&mut cache, &dashboard, &chats, "session-1", "stale seed");
    assert!(cache.get("session-1").unwrap().text.is_empty());
    cache.complete("session-1", pending, false);
    assert!(!cache.is_saving());
    assert!(cache.start("session-1", false).is_none());
    assert!(
        cache.start("session-1", true).is_none(),
        "no request can reach an unknown/deleted session"
    );
}

/// The transcript on screen must belong to the row the selection is on.
/// An attach for another session hides the chat that is still loaded; a
/// reattach of the same one does not, because there is nothing to correct.
// Hard-won: 684cdfdd7c: A different-session attach previously left the old transcript and composer visible under the new row; the attach-visibility guard now hides that stale chat.
#[test]
fn only_an_attach_for_another_session_hides_the_warm_chat() {
    assert!(chat_is_visible(None, "session-a"));
    assert!(chat_is_visible(Some("session-a"), "session-a"));
    assert!(!chat_is_visible(Some("session-b"), "session-a"));
}

/// One conversation in the focused pane, with its row selected: what the
/// renderer needs before it draws a conversation at all.
fn focused_chats(dashboard: &mut DashboardState, chat: ActiveChat) -> BTreeMap<String, ActiveChat> {
    let session_id = chat.session_id().to_owned();
    dashboard.set_current_session(Some(&session_id));
    dashboard.select_active_session(&session_id);
    BTreeMap::from([(session_id, chat)])
}

/// Draws the combined surface exactly as the loop does, so the highlight
/// and the extraction see the frame it just produced. No conversation is
/// attached, which stands for a workspace whose sessions are all stopped.
fn draw_with_selection(
    terminal: &mut Terminal<TestBackend>,
    dashboard: &mut DashboardState,
    selection: &mut SelectionState,
) -> Option<String> {
    let mut text = None;
    terminal
        .draw(|frame| {
            mj_tui::render_combined_with_theme(
                frame,
                dashboard,
                &mut BTreeMap::new(),
                &BTreeMap::new(),
                false,
                mj_core::config::UiTheme::Midnight,
            );
            text = draw_selection(frame, selection, dashboard.frame_surfaces());
        })
        .expect("draw the combined surface");
    text
}

fn reversed_cells(terminal: &Terminal<TestBackend>) -> Vec<(u16, u16)> {
    let buffer = terminal.backend().buffer();
    (buffer.area.y..buffer.area.bottom())
        .flat_map(|y| (buffer.area.x..buffer.area.right()).map(move |x| (x, y)))
        .filter(|&(x, y)| {
            buffer
                .cell(Position::new(x, y))
                .expect("cell")
                .modifier
                .contains(Modifier::REVERSED)
        })
        .collect()
}

#[tokio::test]
async fn a_remote_stop_marks_the_open_chat_retiring_before_its_feed_closes() {
    let mut stopped = open_test_chat("session-open");
    mark_active_chat_retiring_for_remote_lifecycle(
        Some(&mut stopped),
        "session-open",
        SessionOperationKind::Suspending,
    );
    assert!(stopped.session_retiring());

    let mut launched = open_test_chat("session-open");
    mark_active_chat_retiring_for_remote_lifecycle(
        Some(&mut launched),
        "session-open",
        SessionOperationKind::Launching,
    );
    assert!(!launched.session_retiring());
}

/// A drag inside a pane belongs to that pane: the range stops at its last
/// row even though the pointer left it, and the copied text is the pane's
/// own rows without borders or anything drawn around it.
#[test]
fn dragging_inside_a_pane_copies_only_that_panes_rows() {
    let mut dashboard = populated_dashboard();
    let mut terminal = Terminal::new(TestBackend::new(120, 30)).expect("terminal");
    let mut selection = SelectionState::new();
    // Hard-won: quota review: the Profiles rows raced background provider
    // discovery, so the copied rows sometimes read "CODEX (RESOLVING)".
    // Each draw polls discovery; redraw until the Codex profile is placed.
    let deadline = std::time::Instant::now() + std::time::Duration::from_secs(30);
    loop {
        draw_with_selection(&mut terminal, &mut dashboard, &mut selection);
        let screen = format!("{:?}", terminal.backend().buffer());
        if !screen.contains("RESOLVING") {
            break;
        }
        assert!(
            std::time::Instant::now() < deadline,
            "quota provider discovery did not finish"
        );
        std::thread::sleep(std::time::Duration::from_millis(10));
    }
    let quotas = *dashboard
        .frame_surfaces()
        .surface(SurfaceId::DashboardPane(2))
        .expect("quotas pane registered");

    let press = (quotas.rect.x, quotas.rect.y + 1);
    // Drag out past the pane's bottom-right corner, into the footer.
    let release = (quotas.rect.right() + 10, quotas.rect.bottom() + 5);
    assert_eq!(
        route_selection_event(
            &mut selection,
            dashboard.frame_surfaces(),
            mouse(MouseEventKind::Down(MouseButton::Left), press.0, press.1),
        ),
        SelectionRouting::Consumed
    );
    assert_eq!(
        route_selection_event(
            &mut selection,
            dashboard.frame_surfaces(),
            mouse(
                MouseEventKind::Drag(MouseButton::Left),
                release.0,
                release.1
            ),
        ),
        SelectionRouting::Consumed
    );
    assert_eq!(
        route_selection_event(
            &mut selection,
            dashboard.frame_surfaces(),
            mouse(MouseEventKind::Up(MouseButton::Left), release.0, release.1),
        ),
        SelectionRouting::Copy {
            surface: SurfaceId::DashboardPane(2),
            range: SelectionRange {
                start: mj_chat::selection::ContentPos::new(1, 0),
                end: mj_chat::selection::ContentPos::new(
                    usize::from(quotas.rect.height - 1),
                    quotas.rect.width - 1,
                ),
            },
        }
    );

    let text = draw_with_selection(&mut terminal, &mut dashboard, &mut selection)
        .expect("the selection covers text");
    assert_eq!(
        text.lines().collect::<Vec<_>>(),
        vec![" + refreshing…", "OPENAI", " + refreshing…",]
    );
    // Exactly the two selected pane rows are reversed, border columns and
    // the pane above included.
    let expected = (quotas.rect.y + 1..quotas.rect.bottom())
        .flat_map(|y| (quotas.rect.x..quotas.rect.right()).map(move |x| (x, y)))
        .collect::<Vec<_>>();
    assert_eq!(reversed_cells(&terminal), expected);
}

/// A failed session has no chat, so nothing else registers its pane: the
/// error a bug report needs must still copy without the box around it,
/// whether the target failed or a close failed after it.
// Hard-won: #1247: a failed session's error could not be selected.
#[test]
fn dragging_over_a_failed_session_copies_its_error() {
    const ERROR: &str = "worker socket /run/hel/abc: no such file";
    for (state, error_line) in [
        (mj_core::state::SessionState::Error, ERROR.to_owned()),
        (
            mj_core::state::SessionState::Closing,
            format!("Operation failed: {ERROR}"),
        ),
    ] {
        let mut dashboard = populated_dashboard_with(|sessions| {
            let session = sessions.sessions.get_mut("session-1").expect("session-1");
            session.state = state;
            session.last_error = Some(ERROR.into());
        });
        dashboard.set_session_verdicts(
            [(
                "session-1".into(),
                mj_client::runtime_feed::SessionVerdict {
                    live_dashboard: state.is_active(),
                    transition_failure: state.transition_kind(),
                    needs_person: true,
                    ..Default::default()
                },
            )]
            .into_iter()
            .collect(),
        );
        dashboard.select_active_session("session-1");
        let mut terminal = Terminal::new(TestBackend::new(120, 30)).expect("terminal");
        let mut selection = SelectionState::new();
        draw_with_selection(&mut terminal, &mut dashboard, &mut selection);
        let failure = *dashboard
            .frame_surfaces()
            .surface(SurfaceId::FailurePane(dashboard.focused_pane().raw()))
            .unwrap_or_else(|| panic!("{state:?}: {:#?}", terminal.backend().buffer()));

        // Drag out past the bottom-right corner, over the borders around it.
        let press = (failure.rect.x, failure.rect.y);
        let release = (failure.rect.right() + 10, failure.rect.bottom() + 5);
        for event in [
            mouse(MouseEventKind::Down(MouseButton::Left), press.0, press.1),
            mouse(
                MouseEventKind::Drag(MouseButton::Left),
                release.0,
                release.1,
            ),
        ] {
            assert_eq!(
                route_selection_event(&mut selection, dashboard.frame_surfaces(), event),
                SelectionRouting::Consumed
            );
        }
        assert!(matches!(
            route_selection_event(
                &mut selection,
                dashboard.frame_surfaces(),
                mouse(MouseEventKind::Up(MouseButton::Left), release.0, release.1),
            ),
            SelectionRouting::Copy { surface, .. } if surface == failure.id
        ));

        let text = draw_with_selection(&mut terminal, &mut dashboard, &mut selection)
            .expect("the selection covers the error");
        assert!(
            text.lines().any(|line| line == error_line),
            "{state:?}: {text:?}"
        );
        assert!(!text.contains(['│', '╭', '╰', '─']), "{state:?}: {text:?}");
    }
}

#[tokio::test]
async fn prompt_press_focuses_before_release_and_preserves_drag_selection() {
    let mut dashboard = populated_dashboard();
    dashboard.focus_sessions();
    let fixture = mj_client::session::replacement_session_test_fixture("session-1", 1);
    let notices = Notices::default();
    let chat = ActiveChat::open(
        fixture.stopped,
        "bundle-1",
        None,
        fixture.control,
        SessionHeaderIdentity::default(),
        "select this prompt text".into(),
        notices.clone(),
    );
    notices.clear();
    let mut chats = focused_chats(&mut dashboard, chat);
    let mut terminal = Terminal::new(TestBackend::new(120, 40)).expect("terminal");
    terminal
        .draw(|frame| {
            render_combined(frame, &mut dashboard, &mut chats, &BTreeMap::new(), false);
        })
        .unwrap();
    let prompt = dashboard
        .frame_surfaces()
        .surface(SurfaceId::PromptInput)
        .unwrap()
        .rect;
    let mut selection = SelectionState::new();
    assert_eq!(
        route_prompt_selection(
            &mut selection,
            &mut dashboard,
            mouse(MouseEventKind::Down(MouseButton::Left), prompt.x, prompt.y)
        ),
        SelectionRouting::Consumed,
    );
    assert!(
        dashboard.prompt_has_focus(),
        "focus must change before mouse-up"
    );
    assert!(
        selection.range().is_none(),
        "the press remains a click candidate"
    );
    assert_eq!(
        route_prompt_selection(
            &mut selection,
            &mut dashboard,
            mouse(
                MouseEventKind::Drag(MouseButton::Left),
                prompt.x + 5,
                prompt.y
            )
        ),
        SelectionRouting::Consumed,
    );
    assert!(selection.range().is_some());
    assert!(matches!(
        route_prompt_selection(
            &mut selection,
            &mut dashboard,
            mouse(
                MouseEventKind::Up(MouseButton::Left),
                prompt.x + 5,
                prompt.y
            )
        ),
        SelectionRouting::Copy {
            surface: SurfaceId::PromptInput,
            ..
        }
    ));
}

/// Launch finding R5-6: the dictation chord's reason went to the
/// conversation's own status line, one line cut at the pane's edge, and never
/// reached Recent messages. It now goes to the shared notices, like the other
/// chords that cannot run.
// Hard-won: 3d0f6d2648: Launch finding R5-6 found the dictation failure clipped in chat status and absent from Recent messages; this checks the shared notice path.
#[tokio::test]
async fn the_dictation_chord_reports_why_it_cannot_run_in_the_shared_notices() {
    let mut dashboard = populated_dashboard();
    let notices = Notices::default();
    dashboard.share_notices(notices.clone());
    let mut chat = open_test_chat_with_notices("dictation-unavailable", notices.clone());

    super::actions::apply_chat_toggle(
        &mut dashboard,
        Some(&mut chat),
        super::actions::ChatToggle::Dictation,
    );

    let notice = dashboard.notice().expect("the chord explains itself");
    assert!(notice.starts_with("Dictation is unavailable"), "{notice}");
    assert!(
        notices.history().iter().any(|record| record.text == notice),
        "the reason is kept for Recent messages"
    );
    assert!(
        !chat
            .notice()
            .is_some_and(|own| own.starts_with("Dictation")),
        "not in the conversation's own line"
    );
}

/// Launch finding R5-7: during a session's first turn the Sessions row showed
/// the harness's title while the conversation header still said "project via
/// fake", until the turn ended. The terminal used to title the record from
/// its own copy of the worker poll, so the daemon's later record was
/// identical and refreshed nothing. Now only the daemon titles the record:
/// the poll leaves the name alone, and the daemon's record carries the new
/// title to the row and the header together.
// Hard-won: f2c36f6900: Harness title updates changed the session row but left the open conversation stale until the turn ended; the test checks the title reaches the header immediately.
// Hard-won: e3e9d9fc21: the terminal titled sessions from its own copy of worker polls, so its names could disagree with the web viewer's.
#[tokio::test]
async fn a_title_from_the_harness_reaches_the_conversation_header_with_the_row() {
    let session_id = "title-lag";
    let mut record = live_session(session_id, "2026-09-24T22:30:00Z");
    record.title = "project via fake".into();
    let mut controller = mj_controller::controller::Controller {
        config: Config::default(),
        state: State {
            sessions: [(session_id.to_owned(), record.clone())]
                .into_iter()
                .collect(),
            ..State::default()
        },
    };
    let mut dashboard = populated_dashboard();
    dashboard.set_state(controller.state.clone());
    let fixture = mj_client::session::replacement_session_test_fixture(session_id, 1);
    let chat = ActiveChat::open(
        fixture.stopped,
        "bundle-1",
        Some(mj_chat::chat::ChatSessionContext {
            config: controller.config.clone(),
            session: record.clone(),
        }),
        fixture.control,
        SessionHeaderIdentity {
            title: record.listed_title().to_owned(),
            ..SessionHeaderIdentity::default()
        },
        String::new(),
        Notices::default(),
    );
    let mut chats = BTreeMap::from([(session_id.to_owned(), chat)]);
    assert_eq!(chats[session_id].header_title(), "project via fake");

    let mut materialized = mj_core::state::MaterializedSession::empty(session_id);
    materialized.session_title = Some("r5 suspend probe".into());
    let update = crate::pollers::WorkerPollUpdate::from_view(
        session_id.to_owned(),
        mj_controller::session_manager::ManagedSessionView {
            attention: Default::default(),
            snapshot: Some(mj_core::state::ManagedSessionSnapshot {
                window: mj_core::state::ProjectionWindow::of(&materialized),
                materialized,
                operational: mj_core::relay::RelaySnapshot::new(session_id.to_owned())
                    .operational_state()
                    .into(),
                latest_credential_sync_signal: None,
                worker_build: None,
                subagent_requests: Default::default(),
                subagent_completions: Default::default(),
                subagent_peer_accepted_requests: Default::default(),
                subagent_queue_error: None,
            }),
            connected: true,
            connection_generation: 1,
            error: None,
        },
    );

    let projection = crate::pollers::apply_worker_poll_update(&mut dashboard, update);

    assert!(projection.is_some());
    assert_eq!(
        controller.state.sessions[session_id].listed_title(),
        "project via fake",
        "the poll does not name the session"
    );

    // The daemon's record arrives as `apply_runtime_records` installs it.
    let mut titled = record;
    titled.acp_session_title = Some("r5 suspend probe".into());
    let mut sessions = controller.state.sessions.clone();
    sessions.insert(session_id.to_owned(), titled);
    assert_ne!(sessions, controller.state.sessions, "the record changed");
    controller.state.sessions = sessions;
    dashboard.set_state(controller.state.clone());
    crate::dashboard::drains::refresh_open_chats(
        &mut chats,
        &controller,
        &dashboard,
        &Default::default(),
    );

    assert_eq!(
        dashboard.session_record(session_id).unwrap().listed_title(),
        "r5 suspend probe",
        "the Sessions row's title"
    );
    assert_eq!(chats[session_id].header_title(), "r5 suspend probe");
}

// Hard-won: #1444: the terminal overwrote the daemon's missing-target notice while duplicating its persistence write.
#[test]
fn missing_target_poll_preserves_the_daemon_notice() {
    let mut dashboard = populated_dashboard();
    dashboard.set_notice("The daemon found the target missing.");
    let update = crate::pollers::WorkerPollUpdate::from_view(
        "missing-target".into(),
        mj_controller::session_manager::ManagedSessionView {
            attention: Default::default(),
            snapshot: None,
            connected: false,
            connection_generation: 0,
            error: Some(mj_controller::session_manager::ViewError::TargetMissing(
                "working directory is missing".into(),
            )),
        },
    );
    assert!(crate::pollers::apply_worker_poll_update(&mut dashboard, update).is_none());
    assert_eq!(
        dashboard.notice().as_deref(),
        Some("The daemon found the target missing.")
    );
}

fn live_session(id: &str, created_at: &str) -> mj_core::state::SessionRecord {
    mj_core::state::SessionRecord {
        published_mirror_at_ms: None,
        lifecycle_generation_pinned: false,
        oracle_choice: None,
        oracle: true,
        notifications_ignored: false,
        project: None,
        target_runtime: None,
        machine_id: None,
        launch_base: None,
        launch_branch: None,
        checkout: None,
        publication: None,
        build_cache: None,
        container_workspace: None,
        subagents: None,
        create_managed_worktree: None,
        workspace_id: mj_core::workspace::DEFAULT_WORKSPACE_ID.to_owned(),
        archived: false,
        id: id.into(),
        title: id.into(),
        harness_kind: mj_core::config::HarnessKind::Codex,
        last_profile: "codex-1".into(),
        staged_aws_profile: None,
        bundle_id: "hel".into(),
        project_directory: None,
        managed_worktree: None,
        review: None,
        no_project_memory: false,
        no_github_events: false,
        no_github_credentials: false,
        target_template_id: "podman".into(),
        resource_allocation: None,
        additional_mounts: Vec::new(),
        state: mj_core::state::SessionState::Running,
        target: None,
        native_session_id: None,
        acp_session_title: None,
        session_title_override: None,
        created_at: created_at.into(),
        updated_at: created_at.into(),
        viewed_through_event_ordinal: 0,
        draft_input: String::new(),
        last_error: None,
        dismissed_failure: None,
        failure_generation: 0,
        last_checkpoint_error: None,
        checkpoint: None,
    }
}

#[test]
fn startup_never_picks_a_session_whose_target_failed() {
    let mut failed = live_session("failed", "2026-08-03T00:00:00Z");
    failed.state = mj_core::state::SessionState::Error;
    let healthy = live_session("healthy", "2026-08-01T00:00:00Z");
    let activity = |id: &str| match id {
        "failed" => Some(300),
        "healthy" => Some(100),
        _ => None,
    };
    // The failed session is newer and busier, and still not the pick.
    assert_eq!(
        startup_session_choice(
            Some(mj_core::workspace::DEFAULT_WORKSPACE_ID),
            [&failed, &healthy],
            activity
        ),
        Some("healthy".into())
    );
    assert_eq!(
        startup_session_choice(
            Some(mj_core::workspace::DEFAULT_WORKSPACE_ID),
            [&failed],
            activity
        ),
        None
    );
}

#[test]
fn startup_activity_in_another_workspace_cannot_replace_the_opened_workspace() {
    let local = live_session("local", "2026-08-01T00:00:00Z");
    let mut foreign = live_session("foreign", "2026-08-03T00:00:00Z");
    foreign.workspace_id = "another-workspace".into();
    let mut state = mj_core::state::State::default();
    state.sessions.insert(local.id.clone(), local.clone());
    state.sessions.insert(foreign.id.clone(), foreign);
    let mut dashboard = DashboardState::new(Default::default(), state, Default::default());
    dashboard.set_active_workspace(Some(local.workspace_id.clone()));
    assert_eq!(
        startup_session_choice(
            dashboard.active_workspace_id(),
            dashboard.startup_sessions(),
            |id| { Some(if id == "foreign" { 10_000 } else { 1 }) }
        ),
        Some(local.id)
    );
}

/// With no activity recorded — nothing stored yet, or every read failed —
/// every session ranks equal on the first key, so the newest one wins.
#[test]
fn startup_falls_back_to_the_newest_creation_then_the_larger_id() {
    let sessions = [
        live_session("session-a", "2026-08-01T00:00:00Z"),
        live_session("session-b", "2026-08-03T00:00:00Z"),
        live_session("session-c", "2026-08-02T00:00:00Z"),
    ];
    assert_eq!(
        startup_session_choice(
            Some(mj_core::workspace::DEFAULT_WORKSPACE_ID),
            sessions.iter(),
            |_| None
        ),
        Some("session-b".into())
    );

    // A tie on creation time too still resolves the same way on every
    // run, rather than following the iteration order.
    let tied = [
        live_session("session-a", "2026-08-01T00:00:00Z"),
        live_session("session-z", "2026-08-01T00:00:00Z"),
    ];
    assert_eq!(
        startup_session_choice(
            Some(mj_core::workspace::DEFAULT_WORKSPACE_ID),
            tied.iter(),
            |_| None
        ),
        Some("session-z".into())
    );
    assert_eq!(
        startup_session_choice(
            Some(mj_core::workspace::DEFAULT_WORKSPACE_ID),
            tied.iter().rev(),
            |_| None
        ),
        Some("session-z".into())
    );
}

/// The pick waits for the summaries it compares, but not for ever, and it
/// only ever fires once.
#[test]
fn the_startup_pick_waits_for_its_summaries_then_gives_up() {
    let start = std::time::Instant::now();
    let mut startup =
        StartupSession::begin(["session-a".to_owned(), "session-b".to_owned()], start);

    assert!(!startup.ready(start), "both summaries are still pending");
    startup.summary_arrived("session-a");
    assert!(!startup.ready(start), "one summary is still pending");
    startup.summary_arrived("session-b");
    assert!(startup.ready(start));
    assert!(!startup.ready(start), "the choice is made only once");

    // A summary that never comes back stops holding the surface up.
    let mut stalled = StartupSession::begin(["session-a".to_owned()], start);
    assert!(!stalled.ready(start));
    assert!(stalled.ready(start + STARTUP_SESSION_WAIT));
}

/// Automatic attachments wait for startup to restore the saved arrangement
/// or choose a fresh conversation. User input cancels that choice and lets
/// attachment reconciliation follow the user's assignments immediately.
#[test]
fn the_pick_holds_the_automatic_follow_back_until_it_has_run() {
    let start = std::time::Instant::now();
    let mut startup = StartupSession::begin(["session-a".to_owned()], start);

    assert!(startup.pick_pending());
    startup.summary_arrived("session-a");
    assert!(startup.pick_pending(), "the pick has still to run");
    assert!(startup.ready(start));
    assert!(!startup.pick_pending(), "the pick has run");

    // A user who acts first takes the choice, and the follow resumes at once.
    let mut acted = StartupSession::begin(["session-a".to_owned()], start);
    acted.cancel();
    assert!(!acted.pick_pending());

    // An empty workspace has nothing to wait for.
    assert!(!StartupSession::begin(std::iter::empty(), start).pick_pending());
}

/// The user acting is the strongest signal there is about which
/// conversation they want, so it takes the choice away.
#[test]
fn a_user_who_acts_first_keeps_the_choice() {
    let start = std::time::Instant::now();
    let mut startup = StartupSession::begin(["session-a".to_owned()], start);

    startup.cancel();
    startup.summary_arrived("session-a");
    assert!(!startup.ready(start));
    assert!(!startup.ready(start + STARTUP_SESSION_WAIT * 10));
}

#[test]
fn materialized_projections_are_single_flight_and_coalesce_to_the_latest_snapshot() {
    let mut in_flight = BTreeSet::new();
    let mut pending = BTreeMap::new();
    let mut first = MaterializedSession::empty("session-1");
    first.applied_event_ordinal = 1;
    let mut superseded = MaterializedSession::empty("session-1");
    superseded.applied_event_ordinal = 2;
    let mut latest = MaterializedSession::empty("session-1");
    latest.applied_event_ordinal = 3;
    let mut stale = MaterializedSession::empty("session-1");
    stale.applied_event_ordinal = 2;

    assert!(
        enqueue_materialized_projection(&mut in_flight, &mut pending, first.into(), 0).is_some()
    );
    assert!(
        enqueue_materialized_projection(&mut in_flight, &mut pending, superseded.into(), 1)
            .is_none()
    );
    assert!(
        enqueue_materialized_projection(&mut in_flight, &mut pending, latest.into(), 2).is_none()
    );
    assert!(
        enqueue_materialized_projection(&mut in_flight, &mut pending, stale.into(), 1).is_none()
    );

    let (queued, receipt) = pending.remove("session-1").unwrap();
    assert_eq!(queued.materialized.applied_event_ordinal, 3);
    assert_eq!(receipt, 2);
    assert_eq!(in_flight, BTreeSet::from(["session-1".to_owned()]));
}

// Hard-won: b54b2449a8: Jev detected prose questions but the terminal discarded its assessment.
#[tokio::test]
async fn a_prose_question_survives_worker_polling_and_background_projection() {
    use mj_core::activity::verdict::CompletionEvidence;
    use mj_core::assessment::{Action, Status, TurnAssessment};
    use mj_core::state::{
        MaterializedTurnOutcome, TranscriptBody, TranscriptItem, TurnOutcomeKind,
    };

    let mut materialized = MaterializedSession::empty("session-1");
    materialized.applied_event_ordinal = 4;
    materialized.last_turn_outcome = Some(MaterializedTurnOutcome {
        work_facts: None,
        answered_through: None,
        command_id: "prompt-1".into(),
        accepted_ordinal: Some(1),
        turn_start_position: Some(2),
        completed_ordinal: 3,
        completed_at_ms: 1000,
        outcome: TurnOutcomeKind::Completed {
            stop_reason: "EndTurn".into(),
        },
        diagnostic: None,
        usage: None,
    });
    materialized.transcript.push(Arc::new(TranscriptItem {
        stable_id: "reply-1".into(), position: 2, latest_content_event_ordinal: Some(2),
        created_at_ms: 1000, last_changed_at_ms: 1000,
        body: TranscriptBody::Agent {
            chunks: vec![serde_json::json!({"content": {"type": "text", "text": "Waiting on you to choose the deployment target."}})],
            streaming: false,
        },
    }));
    let mut assessment = TurnAssessment::pending(
        "prompt-1".into(),
        3,
        1000,
        CompletionEvidence {
            stop_reason: "EndTurn".into(),
            diagnostic: None,
        },
    );
    assessment.status = Status::Assessed;
    assessment.action = Some(Action::AwaitInput);

    let mut dashboard = populated_dashboard();
    let mut relay = mj_core::relay::RelaySnapshot::new("session-1".into());
    relay.assessment = Some(std::sync::Arc::new(assessment.clone()));
    let snapshot = mj_core::state::ManagedSessionSnapshot {
        window: mj_core::state::ProjectionWindow::of(&materialized),
        materialized: materialized.clone(),
        operational: relay.operational_state().into(),
        latest_credential_sync_signal: None,
        worker_build: None,
        subagent_requests: Default::default(),
        subagent_completions: Default::default(),
        subagent_peer_accepted_requests: Default::default(),
        subagent_queue_error: None,
    };
    let projection = crate::pollers::apply_worker_poll_update(
        &mut dashboard,
        crate::pollers::WorkerPollUpdate::from_view(
            "session-1".into(),
            mj_controller::session_manager::ManagedSessionView {
                attention: Default::default(),
                snapshot: Some(snapshot),
                connected: true,
                connection_generation: 1,
                error: None,
            },
        ),
    )
    .expect("worker projection");
    // Completion reaches the UI before Jev's answer. The later publication
    // can queue behind that first projection without losing its assessment.
    let mut before_assessment = materialized.clone();
    before_assessment.applied_event_ordinal = 3;
    dashboard.apply_materialized_session(&before_assessment);
    assert_ne!(
        dashboard.attention_level("session-1"),
        mj_tui::AttentionLevel::Waiting
    );
    let mut in_flight = BTreeSet::new();
    let mut pending = BTreeMap::new();
    assert!(
        enqueue_materialized_projection(&mut in_flight, &mut pending, before_assessment.into(), 0,)
            .is_some()
    );
    assert!(enqueue_materialized_projection(&mut in_flight, &mut pending, projection, 0).is_none());
    let (projection, _) = pending.remove("session-1").unwrap();
    let (updates, mut received) = tokio::sync::mpsc::unbounded_channel();
    spawn_materialized_session_projection(
        projection,
        0,
        Default::default(),
        updates,
        Arc::new(tokio::sync::Semaphore::new(1)),
    );
    let update = tokio::time::timeout(Duration::from_secs(10), received.recv())
        .await
        .unwrap()
        .unwrap();
    let DashboardIoUpdate::MaterializedSessionProjection { result, .. } = update else {
        panic!("expected a background projection");
    };
    let prepared = result.unwrap();
    assert!(dashboard.apply_prepared_materialized_session(*prepared));
    dashboard.set_session_attention_for(
        "session-1",
        mj_core::attention::SessionAttention::NeedsInput,
    );
    assert_eq!(
        dashboard.attention_level("session-1"),
        mj_tui::AttentionLevel::Waiting
    );
    let mut terminal = Terminal::new(TestBackend::new(140, 25)).unwrap();
    terminal
        .draw(|frame| {
            render_combined(
                frame,
                &mut dashboard,
                &mut BTreeMap::new(),
                &BTreeMap::new(),
                false,
            );
        })
        .unwrap();
    assert!(
        terminal
            .backend()
            .buffer()
            .content
            .iter()
            .any(|cell| cell.symbol() == "?"),
        "the rendered dashboard must show the question marker"
    );

    // A verdict for a different completion or one already superseded cannot
    // revive a question, even if its old action was AwaitInput.
    for status in [Status::Consumed, Status::Superseded] {
        dashboard
            .set_session_attention_for("session-1", mj_core::attention::SessionAttention::Idle);
        let mut stale = assessment.clone();
        stale.status = status;
        let prepared = PreparedMaterializedSessionDetail::from_assessed_materialized(
            materialized.clone(),
            Some(&stale),
            0,
            Default::default(),
        );
        dashboard.apply_prepared_materialized_session(prepared);
        assert_ne!(
            dashboard.attention_level("session-1"),
            mj_tui::AttentionLevel::Waiting
        );
    }
    for (id, ordinal) in [("another-turn", 3), ("prompt-1", 2)] {
        let mut stale = assessment.clone();
        stale.turn_id = id.into();
        stale.completed_ordinal = ordinal;
        let prepared = PreparedMaterializedSessionDetail::from_assessed_materialized(
            materialized.clone(),
            Some(&stale),
            0,
            Default::default(),
        );
        dashboard.apply_prepared_materialized_session(prepared);
        assert_ne!(
            dashboard.attention_level("session-1"),
            mj_tui::AttentionLevel::Waiting
        );
    }
    // Sending a response clears the question before the next turn starts.
    materialized.applied_event_ordinal = 5;
    materialized.transcript.push(Arc::new(TranscriptItem {
        stable_id: "answer".into(),
        position: 5,
        latest_content_event_ordinal: None,
        created_at_ms: 2000,
        last_changed_at_ms: 2000,
        body: TranscriptBody::User {
            content: vec![serde_json::json!({"type": "text", "text": "Use staging."})],
        },
    }));
    let prepared = PreparedMaterializedSessionDetail::from_assessed_materialized(
        materialized.clone(),
        Some(&assessment),
        0,
        Default::default(),
    );
    dashboard.apply_prepared_materialized_session(prepared);
    assert_ne!(
        dashboard.attention_level("session-1"),
        mj_tui::AttentionLevel::Waiting
    );
    // An older projection arriving afterwards cannot restore the indicator.
    materialized.applied_event_ordinal = 4;
    materialized.transcript.pop();
    let delayed = PreparedMaterializedSessionDetail::from_assessed_materialized(
        materialized,
        Some(&assessment),
        0,
        Default::default(),
    );
    assert!(!dashboard.apply_prepared_materialized_session(delayed));
    assert_ne!(
        dashboard.attention_level("session-1"),
        mj_tui::AttentionLevel::Waiting
    );
}

#[test]
fn critical_operations_hold_shutdown_until_their_guards_drop() {
    let (tracker, changed) = CriticalOperationTracker::new();
    let first = tracker.begin("saving draft for 01234567");
    let second = tracker.begin("stopping session 89abcdef");

    assert_eq!(tracker.blockers().len(), 2);
    assert_eq!(
        shutdown_wait_notice(&tracker.blockers()).as_deref(),
        Some("Waiting for 2 operations to complete before exiting")
    );
    assert!(changed.has_changed().unwrap());

    drop(first);
    assert_eq!(
        shutdown_wait_notice(&tracker.blockers()).as_deref(),
        Some("Waiting for stopping session 89abcdef to complete before exiting")
    );
    drop(second);
    assert_eq!(shutdown_wait_notice(&tracker.blockers()), None);
}

/// Every warm conversation is pumped on every loop iteration, not only the
/// one the focused pane shows. Each of these chats starts on a stopped
/// session handle and only reaches its replacement actor while it is being
/// pumped, so acquiring both replacement actors proves both were driven.
#[tokio::test]
async fn every_warm_chat_is_pumped_not_only_the_focused_one() {
    let mut fixtures = Vec::new();
    let mut notices = Vec::new();
    let mut chats = BTreeMap::new();
    for session_id in ["session-1", "session-2"] {
        let fixture = mj_client::session::replacement_session_test_fixture(session_id, 1);
        let chat_notices = Notices::default();
        chats.insert(
            session_id.to_owned(),
            ActiveChat::open(
                fixture.stopped.clone(),
                "bundle-1",
                None,
                fixture.control.clone(),
                SessionHeaderIdentity::default(),
                String::new(),
                chat_notices.clone(),
            ),
        );
        notices.push(chat_notices);
        fixtures.push(fixture);
    }

    tokio::time::timeout(Duration::from_secs(5), async {
        while !chats
            .values()
            .all(|chat| chat.session_feed_open() && chat.notice().is_none())
        {
            super::pump_chats(&mut chats).await;
        }
    })
    .await
    .expect("both warm conversations reconnected while being pumped");

    assert!(
        chats
            .values()
            .all(mj_chat::chat::ActiveChat::session_feed_open)
    );
    assert!(notices.iter().all(|notices| notices.current().is_none()));
}

/// Launch findings B-2 and D-1: the pane chrome ("Browse | Conversation")
/// was drawn over the start of the conversation's own title, so the title
/// row read `Conversation e` for Idle. The title must start after the
/// chrome, so the target and the state word stay whole.
// Hard-won: bf7797a1ca: Launch findings B-2/D-1 recorded pane chrome overwriting the conversation title; the render assertion checks the target, profile, and title stay visible.
#[tokio::test]
async fn the_pane_chrome_does_not_cover_the_conversation_title() {
    let mut dashboard = populated_dashboard();
    let fixture = mj_client::session::replacement_session_test_fixture("session-1", 1);
    let chat = ActiveChat::open(
        fixture.stopped,
        "bundle-1",
        None,
        fixture.control,
        SessionHeaderIdentity {
            target: "podman-target".into(),
            profile: "fake".into(),
            title: "S4".into(),
            ..SessionHeaderIdentity::default()
        },
        String::new(),
        Notices::default(),
    );
    let mut chats = focused_chats(&mut dashboard, chat);
    let mut terminal = Terminal::new(TestBackend::new(140, 40)).expect("terminal");
    terminal
        .draw(|frame| {
            render_combined(frame, &mut dashboard, &mut chats, &BTreeMap::new(), false);
        })
        .unwrap();
    let buffer = terminal.backend().buffer();
    let rows = (0..buffer.area.height)
        .map(|y| {
            (0..buffer.area.width)
                .map(|x| buffer[(x, y)].symbol())
                .collect::<String>()
        })
        .collect::<Vec<_>>();
    let title = rows
        .iter()
        .find(|row| row.contains("| Conversation"))
        .unwrap_or_else(|| panic!("no pane title row:\n{}", rows.join("\n")));
    assert!(title.contains("| Conversation  podman-target  "), "{title}");
    assert!(title.contains("  fake  S4"), "{title}");
}

/// Launch finding D-11: in a narrow pane the title row read
/// `Browse |t ◇r`: the chrome label was cut without an ellipsis, a letter of
/// the conversation title showed between the label and the pin chip, and
/// another leaked through the chip's unpainted third cell. At every width
/// the row must show whole words or an ellipsis, never stray letters.
// Hard-won: 1881eaf49c: Launch finding D-11 found title letters leaking past truncated chrome and pin chips; the width sweep rejects stray letters across 40–140 columns.
#[tokio::test]
async fn a_narrow_pane_title_ends_in_an_ellipsis_not_stray_letters() {
    for width in (40..=140).step_by(3) {
        let mut dashboard = populated_dashboard();
        let fixture = mj_client::session::replacement_session_test_fixture("session-1", 1);
        let chat = ActiveChat::open(
            fixture.stopped,
            "bundle-1",
            None,
            fixture.control,
            SessionHeaderIdentity {
                target: "podman-target".into(),
                profile: "fake".into(),
                title: "S4".into(),
                ..SessionHeaderIdentity::default()
            },
            String::new(),
            Notices::default(),
        );
        let mut chats = focused_chats(&mut dashboard, chat);
        let mut terminal = Terminal::new(TestBackend::new(width, 30)).expect("terminal");
        terminal
            .draw(|frame| {
                render_combined(frame, &mut dashboard, &mut chats, &BTreeMap::new(), false);
            })
            .unwrap();
        let buffer = terminal.backend().buffer();
        let Some(row) = (0..buffer.area.height)
            .map(|y| {
                (0..buffer.area.width)
                    .map(|x| buffer[(x, y)].symbol().to_owned())
                    .collect::<Vec<_>>()
            })
            .find(|cells| cells.concat().contains(" Browse "))
        else {
            continue;
        };
        let text = row.concat();
        for pair in row.windows(2) {
            let (left, right) = (pair[0].as_str(), pair[1].as_str());
            let letter = right.chars().next().is_some_and(char::is_alphanumeric) || right == "…";
            assert!(
                !(["|", "◇", "◆", "⋯", "×"].contains(&left) && letter),
                "width {width}: {text}"
            );
        }
    }
}

// Hard-won: f17e582733: A reconnect could leave the unavailable notice in place; the test checks the notice is replaced when the daemon returns.
#[test]
fn a_quick_reconnect_replaces_the_daemon_unavailable_notice() {
    let mut dashboard =
        DashboardState::new(Default::default(), State::default(), Default::default());
    dashboard.set_failure_notice(DAEMON_UNAVAILABLE_NOTICE);
    show_daemon_reattached(&mut dashboard);
    assert_eq!(
        dashboard.notice().as_deref(),
        Some(DAEMON_RUNNING_AGAIN_NOTICE)
    );

    dashboard.set_failure_notice("Could not save the layout.");
    dashboard.set_failure_notice(DAEMON_UNAVAILABLE_NOTICE);
    show_daemon_reattached(&mut dashboard);
    assert_eq!(
        dashboard.notice().as_deref(),
        Some(DAEMON_RUNNING_AGAIN_NOTICE)
    );

    // Another fresh failure is not the reconnect's to clear.
    dashboard.set_failure_notice("Could not save the layout.");
    show_daemon_reattached(&mut dashboard);
    assert_eq!(
        dashboard.notice().as_deref(),
        Some("Could not save the layout.")
    );
}

// Hard-won: ad49507a60: A reconnect previously replaced only the unavailable notice, leaving the stopped-daemon error; the test checks that error is cleared.
#[test]
fn a_reconnect_replaces_the_daemon_not_running_error_notice() {
    // A failed request against a stopped daemon reports the client's own
    // "not running" error as a failure notice. Nothing but the reconnect
    // clears it while the dashboard idles, so the reconnect must.
    let mut dashboard =
        DashboardState::new(Default::default(), State::default(), Default::default());
    let stopped = mj_client::daemon::DaemonNotRunning {
        metadata_path: "daemon.json".into(),
    }
    .to_string();
    dashboard.set_failure_notice(stopped);
    show_daemon_reattached(&mut dashboard);
    assert_eq!(
        dashboard.notice().as_deref(),
        Some(DAEMON_RUNNING_AGAIN_NOTICE)
    );
}

// Hard-won: ad49507a60: A missed Missing-to-Attached event left a daemon failure until keypress; an attached keep-alive now clears it on a tick.
#[test]
fn an_attached_keep_alive_clears_a_daemon_failure_without_a_transition() {
    // The keep-alive recovered without the dashboard handling the
    // Missing-to-Attached change (or the failure landed after it). The
    // connection state alone must still take the failure down, and arm the
    // reconnect notice's expiry.
    use crate::daemon::DaemonPresence;
    let mut dashboard =
        DashboardState::new(Default::default(), State::default(), Default::default());
    let now = std::time::Instant::now();
    let mut since = None;

    dashboard.set_failure_notice(DAEMON_UNAVAILABLE_NOTICE);
    let missing = DaemonPresence::Missing("gone".into());
    assert!(!reconcile_daemon_failure(
        &mut dashboard,
        &missing,
        &mut since,
        now
    ));
    assert_eq!(
        dashboard.notice().as_deref(),
        Some(DAEMON_UNAVAILABLE_NOTICE)
    );

    assert!(reconcile_daemon_failure(
        &mut dashboard,
        &DaemonPresence::Attached,
        &mut since,
        now
    ));
    assert_eq!(
        dashboard.notice().as_deref(),
        Some(DAEMON_RUNNING_AGAIN_NOTICE)
    );
    assert_eq!(since, Some(now));

    // An unrelated failure is not the connection state's to clear.
    dashboard.set_failure_notice("Could not save the layout.");
    let mut since = None;
    assert!(!reconcile_daemon_failure(
        &mut dashboard,
        &DaemonPresence::Attached,
        &mut since,
        now
    ));
    assert_eq!(
        dashboard.notice().as_deref(),
        Some("Could not save the layout.")
    );
}

// Hard-won: 98c04fa29d: The reconnect notice had remained for over 16 minutes on an idle dashboard; the clock tick now expires it and preserves replacement notices.
#[test]
fn the_daemon_running_again_notice_expires_by_itself() {
    let notices = mj_chat::chat::Notices::default();
    notices.set(DAEMON_RUNNING_AGAIN_NOTICE);
    let shown_at = std::time::Instant::now();
    let mut since = Some(shown_at);

    // Still readable: it stays.
    assert!(!expire_daemon_running_again(
        &notices,
        &mut since,
        shown_at + DAEMON_RUNNING_AGAIN_DISPLAY / 2
    ));
    assert_eq!(
        notices.current().as_deref(),
        Some(DAEMON_RUNNING_AGAIN_NOTICE)
    );

    // Past its display time with no key press: the bar clears.
    assert!(expire_daemon_running_again(
        &notices,
        &mut since,
        shown_at + DAEMON_RUNNING_AGAIN_DISPLAY
    ));
    assert_eq!(notices.current(), None);
    assert_eq!(since, None);

    // A different notice that has replaced it is not this expiry's to clear.
    notices.set(DAEMON_RUNNING_AGAIN_NOTICE);
    let mut since = Some(shown_at);
    notices.set("Could not save the layout.");
    assert!(!expire_daemon_running_again(
        &notices,
        &mut since,
        shown_at + DAEMON_RUNNING_AGAIN_DISPLAY * 2
    ));
    assert_eq!(
        notices.current().as_deref(),
        Some("Could not save the layout.")
    );
}

#[tokio::test]
async fn shutdown_persistence_bounds_a_silent_acknowledgement() {
    let deadline = tokio::time::Instant::now() + Duration::from_millis(20);
    let (saved, silent) = tokio::join!(
        finish_shutdown_save("layout", deadline, async { Ok(()) }),
        finish_shutdown_save("last workspace", deadline, std::future::pending()),
    );
    saved.unwrap();
    let message = silent.unwrap_err().to_string();
    assert!(message.contains("last workspace"));
    assert!(message.contains("may still complete"));
}

#[tokio::test]
async fn delayed_lifecycle_completion_cannot_retire_replacement_chat_or_attach() {
    let mut chats = BTreeMap::from([("session".into(), open_test_chat("session"))]);
    let mut attachments = BTreeMap::new();
    let captured = attachment::ChatRetirement::capture("session", &chats, &attachments);
    assert!(captured.is_current(&chats, &attachments));
    chats.insert("session".into(), open_test_chat("session"));
    assert!(!captured.is_current(&chats, &attachments));

    let captured = attachment::ChatRetirement::capture("session", &chats, &attachments);
    let attachment = attachments.entry("session".to_owned()).or_default();
    attachment.spawn(
        "session",
        Duration::from_secs(30),
        std::future::pending::<Result<(), String>>(),
        |_, _| {},
    );
    assert!(!captured.is_current(&chats, &attachments));
    captured.retire_attachments(&mut attachments);
    // Retiring an old operation leaves the new attachment selected and alive.
    assert!(!attachments.get_mut("session").unwrap().select("session"));
}

#[tokio::test]
async fn workspace_draft_recovery_updates_warm_standby_and_cached_composers_after_dismissal() {
    let mut dashboard = populated_dashboard();
    let DashboardAction::LoadWorkspaceManagement { generation } =
        dashboard.begin_workspace_manager()
    else {
        panic!("expected workspace manager load");
    };
    assert!(dashboard.workspace_management_is_current(generation));
    dashboard.cancel_modal();
    assert!(!dashboard.workspace_management_is_current(generation));
    let mut chats = BTreeMap::from([
        ("warm".into(), open_test_chat("warm")),
        ("standby".into(), open_test_chat("standby")),
    ]);
    chats
        .get_mut("standby")
        .unwrap()
        .set_draft("stale warm copy".into());
    dashboard.set_standby_move_origin("standby", None);
    let mut cache = ComposerDraftCache::default();
    cache.capture("cached", String::new(), "stale legacy seed");

    for id in ["warm", "standby", "cached"] {
        assert!(
            drafts::local_composer_draft(&cache, &dashboard, &chats, id, "stale legacy seed",)
                .is_empty()
        );
        let recovered = format!("recovered for {id}");
        drafts::install_workspace_draft(
            &mut cache,
            &mut dashboard,
            &mut chats,
            id,
            "stale legacy seed",
            &recovered,
        )
        .unwrap();
        assert_eq!(cache.start(id, true).unwrap().1.text, recovered);
        if let Some(chat) = chats.get(id) {
            assert_eq!(chat.draft(), recovered);
        }
        if let Some(standby) = dashboard.standby_prompt_draft(id) {
            assert_eq!(standby, recovered);
        }
    }
}

#[tokio::test]
async fn workspace_draft_recovery_merges_typing_that_arrived_in_flight() {
    let mut dashboard = populated_dashboard();
    let mut chats = BTreeMap::from([("session".into(), open_test_chat("session"))]);
    let mut cache = ComposerDraftCache::default();
    let inherited = "old inherited text";
    dashboard.set_standby_move_origin("session", None);
    assert!(
        drafts::local_composer_draft(&cache, &dashboard, &chats, "session", inherited).is_empty()
    );

    dashboard.seed_standby_prompt("session", "typed during recovery".into());
    let recovered = mj_chat::chat::PromptPayload::text("recovered prompt").encode_draft();
    drafts::install_workspace_draft(
        &mut cache,
        &mut dashboard,
        &mut chats,
        "session",
        inherited,
        &recovered,
    )
    .unwrap();
    let expected = "typed during recovery\n\nrecovered prompt";
    // This is the authoritative nonempty value the action checks before
    // dispatching another recovery request.
    assert_eq!(
        drafts::local_composer_draft(&cache, &dashboard, &chats, "session", inherited),
        expected,
    );
    assert_eq!(chats["session"].draft(), expected);
    assert_eq!(cache.start("session", true).unwrap().1.text, expected);
}

#[test]
fn workspace_draft_recovery_refreshes_only_after_save_acknowledgement() {
    let mut dashboard = populated_dashboard();
    let DashboardAction::LoadWorkspaceManagement { generation } =
        dashboard.begin_workspace_manager()
    else {
        panic!("expected workspace manager load");
    };
    let mut cache = ComposerDraftCache::default();
    cache.capture("session", "recovered".into(), "");
    let source = RetiredDetachedDraft {
        draft_id: "source".into(),
        revision: Some(2),
    };
    let revision = cache.retire_draft("session", source.clone());
    let recovery = || drafts::PendingDraftRecovery {
        generation,
        revision,
        name: "Example".into(),
    };
    let (saving, draft) = cache.start("session", false).unwrap();
    assert_eq!(saving, revision);
    assert_eq!(
        draft.retired_drafts.as_slice(),
        std::slice::from_ref(&source)
    );
    assert_eq!(dashboard.notice(), None);

    cache.complete("session", revision, false);
    assert_eq!(recovery().finish(&mut dashboard, Err("disk full")), None);
    let (retry, draft) = cache.start("session", true).unwrap();
    assert_eq!(retry, revision);
    assert_eq!(draft.retired_drafts, [source]);
    cache.complete("session", revision, true);
    assert_eq!(recovery().finish(&mut dashboard, Ok(())), Some(generation));

    dashboard.cancel_modal();
    assert_eq!(recovery().finish(&mut dashboard, Ok(())), None);
    assert_eq!(
        dashboard.notice().as_deref(),
        Some("Recovered draft into Example.")
    );
    assert_eq!(recovery().finish(&mut dashboard, Err("disk full")), None);
    assert_eq!(
        dashboard.notice().as_deref(),
        Some("Could not save recovered draft for Example: disk full")
    );
}

#[tokio::test]
async fn workspace_draft_recovery_rejects_unmergeable_input_before_staging_retirement() {
    let mut dashboard = populated_dashboard();
    let mut chats = BTreeMap::new();
    let mut cache = ComposerDraftCache::default();
    dashboard.seed_standby_prompt("session", "typing during recovery".into());
    let source = "mjolnir-chat-draft-v1:malformed";
    assert!(
        drafts::install_workspace_draft(
            &mut cache,
            &mut dashboard,
            &mut chats,
            "session",
            "",
            source
        )
        .is_err()
    );
    assert_eq!(
        dashboard.standby_prompt_draft("session").as_deref(),
        Some("typing during recovery")
    );
    assert!(cache.start("session", true).is_none());
}

/// The daemon's remembered provider Oracle choice must reach the new-session
/// draft from the startup snapshot and from every later runtime update.
#[test]
fn remembered_oracle_choice_reaches_the_new_session_draft_from_startup_and_updates() {
    // The wizard draft reads exactly this accessor's data (`State::last_oracle_choices`).
    let key = mj_core::config::QuotaProvider::OpenAI
        .launch_preference_key()
        .unwrap();
    let draft_oracle = |state: &State| {
        state
            .remembered_oracle_choice_for("codex-2", Some(&key))
            .unwrap_or(true)
    };
    let mut daemon_state = State::default();
    daemon_state.last_oracle_choices.insert(key.clone(), false);
    // The feed's wire shape keeps one key per preference.
    let wire = serde_json::to_value(mj_client::runtime_feed::RuntimeMetadata {
        launch_preferences: daemon_state.launch_preferences(),
        ..Default::default()
    })
    .unwrap();
    assert_eq!(wire["last_oracle_choices"][key.as_str()], false);
    assert!(wire["last_subagent_policies"].is_object());
    let metadata: mj_client::runtime_feed::RuntimeMetadata = serde_json::from_value(wire).unwrap();

    let loaded = LoadedDashboard::from_daemon(
        "workspace",
        "client",
        Vec::new(),
        mj_client::daemon::DashboardStartup {
            runtime: mj_client::runtime_feed::RuntimeBootstrap {
                cursor: mj_client::runtime_feed::RuntimeCursor {
                    alert_sequence: 0,
                    incarnation: "test".into(),
                    sequence: 0,
                    subagent_parents: Default::default(),
                },
                projection: mj_client::runtime_feed::RuntimeProjection {
                    metadata,
                    ..Default::default()
                },
            },
            metadata: Default::default(),
            pane_sizes: Default::default(),
            conversation_layouts: Default::default(),
            queued_prompts: Default::default(),
        },
    );
    let mut state = loaded.controller.state.clone();
    assert!(!draft_oracle(&state), "startup keeps the saved choice");

    // An update that changes only another preference leaves the choice alone.
    let mut update = daemon_state.launch_preferences();
    update
        .last_subagent_policies
        .insert(key.clone(), mj_core::subagent::SubagentPolicy::None);
    assert!(state.apply_launch_preferences(update.clone()));
    assert!(!draft_oracle(&state));
    assert!(!state.apply_launch_preferences(update.clone()), "unchanged");

    // A later choice replaces it.
    update.last_oracle_choices.clear();
    assert!(state.apply_launch_preferences(update));
    assert!(draft_oracle(&state));
}
