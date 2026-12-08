use std::cell::RefCell;
use std::collections::BTreeMap;
use std::path::PathBuf;

use crossterm::event::{KeyCode, KeyModifiers};
use ratatui::Terminal;
use ratatui::backend::TestBackend;

use mj_core::config::{HarnessKind, HarnessProfile, SshConnection, TargetTemplate};
use mj_core::path_completion::{CompletionHost, CompletionKind, PathCompletion};
use mj_core::project_picker::{
    ProjectDiscovery, ProjectDiscoveryRequest, ProjectEntry, ProjectEntryKind,
};
use mj_core::state::{HostContainerSize, SessionResourceAllocation, State};

use mj_core::targets::{AdditionalMount, MountAccess};

use mj_client::quota::{ProfileQuota, QuotaWindow};

use super::*;
use crate::test_support::*;

use crate::render::render;
use crate::{DashboardAction, DashboardState, Mode, nth_key};

#[derive(Default)]
struct GoldenCapture {
    label: Option<String>,
    last_action: Option<String>,
    output: String,
}

thread_local! {
    static GOLDEN_CAPTURE: RefCell<GoldenCapture> = RefCell::default();
}

fn capture_scenario(label: &str, run: impl FnOnce()) {
    GOLDEN_CAPTURE.with(|capture| {
        let mut capture = capture.borrow_mut();
        capture.label = Some(label.to_owned());
        capture.last_action = None;
    });
    run();
    GOLDEN_CAPTURE.with(|capture| capture.borrow_mut().label = None);
}

fn capture_action(action: &DashboardAction) {
    GOLDEN_CAPTURE.with(|capture| {
        let mut capture = capture.borrow_mut();
        if capture.label.is_none() {
            return;
        }
        let action = format!("{action:?}");
        if capture.last_action.as_deref() == Some(&action) {
            return;
        }
        capture.output.push_str(&format!("action: {action}\n"));
        capture.last_action = Some(action);
    });
}

fn capture_detail(label: &str, value: &str) {
    GOLDEN_CAPTURE.with(|capture| {
        let mut capture = capture.borrow_mut();
        if capture.label.is_some() {
            capture.output.push_str(&format!("{label}: {value}\n"));
        }
    });
}

fn capture_render(width: u16, height: u16, lines: &[String]) {
    GOLDEN_CAPTURE.with(|capture| {
        let mut capture = capture.borrow_mut();
        if let Some(label) = capture.label.clone() {
            capture.output.push_str(&format!(
                "=== {label} ({width}x{height}) ===\n{}\n",
                lines.join("\n")
            ));
        }
    });
}

fn set_local_container_capacity(
    dashboard: &mut DashboardState,
    total: HostContainerSize,
    committed: HostContainerSize,
    remaining: HostContainerSize,
    complete: bool,
) {
    set_container_capacity_for_targets(
        dashboard,
        vec!["podman".into()],
        total,
        committed,
        remaining,
        complete,
    );
}

fn set_container_capacity_for_targets(
    dashboard: &mut DashboardState,
    target_ids: Vec<String>,
    total: HostContainerSize,
    committed: HostContainerSize,
    remaining: HostContainerSize,
    complete: bool,
) {
    let reserved = mj_core::state::reserved_container_capacity(total);
    dashboard.set_container_capacities(BTreeMap::from([(
        "local".into(),
        mj_client::runtime_feed::RuntimeContainerCapacity {
            target_ids,
            capacity: mj_core::state::HostContainerCapacity {
                total,
                reserved,
                committed,
                remaining,
                complete,
            },
        },
    )]));
}

fn captured_drawn(dashboard: &mut DashboardState, width: u16, height: u16) -> Vec<String> {
    let lines = crate::test_support::drawn(dashboard, width, height);
    capture_render(width, height, &lines);
    lines
}

fn take_golden_output() -> String {
    GOLDEN_CAPTURE.with(|capture| std::mem::take(&mut capture.borrow_mut().output))
}

// Hard-won: 93d7fde8: New review could not finish because only disabled Create started preflight
#[test]
fn isolated_creation_review_checks_prerequisites_before_enabling_create() {
    let mut dashboard = DashboardState::new(config(), State::default(), BTreeMap::new());
    ready_open_new_wizard(&mut dashboard);
    ready_key(&mut dashboard, key(KeyCode::Enter));
    ready_key(&mut dashboard, key(KeyCode::Enter));
    ready_key(&mut dashboard, key(KeyCode::Enter));
    assert!(matches!(
        dashboard.take_prerequisite_check(),
        Some(DashboardAction::PreflightCreateSession { .. })
    ));

    // Draw between inputs as the terminal does: Enter on a Create button that
    // was drawn disabled must not act until a frame shows it enabled.
    let mut terminal = Terminal::new(TestBackend::new(120, 30)).expect("terminal");
    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .expect("draw checking review");
    assert!(
        buffer_lines(terminal.backend().buffer())
            .join("\n")
            .contains("Checking prerequisites…")
    );
    assert_eq!(
        ready_key(&mut dashboard, key(KeyCode::Enter)),
        DashboardAction::None
    );

    let generation = dashboard.session_preflight_generation();
    dashboard.begin_remote_session_preflight(generation);
    dashboard.apply_remote_session_preflight(
        generation,
        Ok(vec![RemoteRepositoryPreview {
            repository_id: "hel".into(),
            fetch_url: "https://github.com/example/hel.git".into(),
            default_branch: "main".into(),
            push_urls: vec!["https://github.com/example/hel.git".into()],
        }]),
    );
    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .expect("draw ready review");
    let action = ready_key(&mut dashboard, key(KeyCode::Enter));
    assert!(matches!(action, DashboardAction::CreateSession { .. }));
    assert!(matches!(dashboard.mode, Mode::Dashboard));
}

#[test]
fn pending_creation_preflight_keeps_back_and_cancel_live_and_ignores_late_results() {
    for control in [WizardControl::Back, WizardControl::Cancel] {
        let mut dashboard = DashboardState::new(config(), State::default(), BTreeMap::new());
        ready_open_new_wizard(&mut dashboard);
        for _ in 0..3 {
            ready_key(&mut dashboard, key(KeyCode::Enter));
        }
        assert!(matches!(
            dashboard.take_prerequisite_check(),
            Some(DashboardAction::PreflightCreateSession { .. })
        ));
        let generation = dashboard.session_preflight_generation();
        dashboard.begin_remote_session_preflight(generation);
        let Mode::New(wizard) = &mut dashboard.mode else {
            panic!("new wizard")
        };
        wizard.form.get_mut().focus(control);
        ready_key(&mut dashboard, key(KeyCode::Enter));
        dashboard.apply_remote_session_preflight(generation, Err("late failure".into()));
        match control {
            WizardControl::Back => {
                let Mode::New(wizard) = &dashboard.mode else {
                    panic!("new wizard")
                };
                assert_eq!(wizard.step, WizardStep::Bundle);
                assert!(!wizard.remote_preflight_in_flight);
                assert!(wizard.remote_preflight_error.is_none());
            }
            WizardControl::Cancel => assert!(matches!(dashboard.mode, Mode::Dashboard)),
            _ => unreachable!(),
        }
    }
}

#[test]
fn isolated_creation_runs_one_check_at_a_time_and_retries_after_failure() {
    let mut dashboard = DashboardState::new(config(), State::default(), BTreeMap::new());
    ready_open_new_wizard(&mut dashboard);
    ready_key(&mut dashboard, key(KeyCode::Enter));
    ready_key(&mut dashboard, key(KeyCode::Enter));
    ready_key(&mut dashboard, key(KeyCode::Enter));
    let original_check = dashboard
        .take_prerequisite_check()
        .expect("opening the review starts its prerequisite check");
    assert!(matches!(
        original_check,
        DashboardAction::PreflightCreateSession { .. }
    ));
    assert_eq!(
        dashboard.take_prerequisite_check(),
        None,
        "a running check must not start a second resolver worker"
    );
    assert_eq!(
        ready_key(&mut dashboard, key(KeyCode::Enter)),
        DashboardAction::None
    );

    let generation = dashboard.session_preflight_generation();
    dashboard.apply_remote_session_preflight(generation, Err("remote unavailable".into()));
    assert_eq!(
        dashboard.take_prerequisite_check(),
        None,
        "a failed check waits for Retry"
    );
    let mut terminal = Terminal::new(TestBackend::new(120, 30)).expect("terminal");
    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .expect("draw retry review");
    assert!(
        buffer_lines(terminal.backend().buffer())
            .join("\n")
            .contains("Retry")
    );
    assert_eq!(
        ready_key(&mut dashboard, key(KeyCode::Enter)),
        DashboardAction::None
    );
    assert_eq!(
        dashboard.take_prerequisite_check(),
        Some(original_check),
        "Retry starts the same check again"
    );
}

#[test]
fn switching_workspaces_preserves_remote_preflight_in_its_original_workspace() {
    let workspace_a = mj_core::workspace::DEFAULT_WORKSPACE_ID.to_owned();
    let workspace_b = "workspace-b".to_owned();
    let mut dashboard = DashboardState::new(config(), State::default(), BTreeMap::new());

    ready_open_new_wizard(&mut dashboard);
    ready_key(&mut dashboard, key(KeyCode::Enter));
    ready_key(&mut dashboard, key(KeyCode::Enter));
    ready_key(&mut dashboard, key(KeyCode::Enter));
    let Some(DashboardAction::PreflightCreateSession { launch: launch_a }) =
        dashboard.take_prerequisite_check()
    else {
        panic!("network creation should start a remote preflight");
    };
    assert!(matches!(
        launch_a.as_ref(),
        DashboardAction::CreateSession { workspace_id, .. }
            if workspace_id == &workspace_a
    ));

    let generation_a = dashboard.session_preflight_generation();
    dashboard.begin_remote_session_preflight(generation_a);
    dashboard.set_active_workspace(Some(workspace_b.clone()));
    assert!(
        dashboard.modal_open(),
        "switching tabs preserves the wizard"
    );
    assert_eq!(generation_a, dashboard.session_preflight_generation());

    dashboard.apply_remote_session_preflight(
        generation_a,
        Ok(vec![RemoteRepositoryPreview {
            repository_id: "hel".into(),
            fetch_url: "https://github.com/example/hel.git".into(),
            default_branch: "main".into(),
            push_urls: vec!["https://github.com/example/hel.git".into()],
        }]),
    );
    let completed = ready_key(&mut dashboard, key(KeyCode::Enter));
    assert!(matches!(
        completed,
        DashboardAction::CreateSession { workspace_id, .. } if workspace_id == workspace_a
    ));
    assert_eq!(dashboard.active_workspace_id(), Some(workspace_b.as_str()));

    ready_open_new_wizard(&mut dashboard);
    ready_key(&mut dashboard, key(KeyCode::Enter));
    ready_key(&mut dashboard, key(KeyCode::Enter));
    ready_key(&mut dashboard, key(KeyCode::Enter));
    let Some(DashboardAction::PreflightCreateSession { launch: launch_b }) =
        dashboard.take_prerequisite_check()
    else {
        panic!("workspace B should start its own remote preflight");
    };
    assert!(matches!(
        launch_b.as_ref(),
        DashboardAction::CreateSession { workspace_id, .. }
            if workspace_id == &workspace_b
    ));
}

fn dashboard_at_project_picker() -> DashboardState {
    let mut configuration = config();
    configuration.bundles.clear();
    let mut dashboard = DashboardState::new(configuration, State::default(), BTreeMap::new());
    ready_open_new_wizard(&mut dashboard);
    ready_key(&mut dashboard, key(KeyCode::Enter));
    ready_key(&mut dashboard, key(KeyCode::Enter));
    assert_eq!(project_wizard(&dashboard).step, WizardStep::NewBundle);
    dashboard
}

fn project_wizard(dashboard: &DashboardState) -> &NewWizard {
    let Mode::New(wizard) = &dashboard.mode else {
        panic!("expected the new-session wizard");
    };
    wizard
}

fn focus_project_control(dashboard: &mut DashboardState, control: WizardControl) {
    let Mode::New(wizard) = &mut dashboard.mode else {
        panic!("expected the new-session wizard");
    };
    wizard.form.get_mut().focus(control);
}

fn activate_project_control(
    dashboard: &mut DashboardState,
    control: WizardControl,
) -> DashboardAction {
    focus_project_control(dashboard, control);
    ready_key(dashboard, key(KeyCode::Enter))
}

fn type_source(dashboard: &mut DashboardState, source: &str) {
    for character in source.chars() {
        ready_key(dashboard, key(KeyCode::Char(character)));
    }
}

fn take_project_request(dashboard: &mut DashboardState) -> (String, ProjectDiscoveryRequest) {
    let Some(DashboardAction::DiscoverProjects { context, request }) =
        dashboard.take_project_discovery()
    else {
        panic!("expected a pending project discovery request");
    };
    assert_eq!(dashboard.take_project_discovery(), None);
    capture_detail("project request", &format!("{request:?}"));
    (context, request)
}

fn discovered_repository(source: &str) -> ProjectEntry {
    ProjectEntry {
        name: source.rsplit('/').next().unwrap().into(),
        source: source.into(),
        description: source.into(),
        kind: ProjectEntryKind::Repository,
    }
}

fn discovered_projects(entries: Vec<ProjectEntry>) -> ProjectDiscovery {
    ProjectDiscovery {
        entries,
        directory: None,
        parent: None,
        truncated: false,
    }
}

fn draw_project_picker(
    dashboard: &mut DashboardState,
    terminal: &mut Terminal<TestBackend>,
) -> Vec<String> {
    dashboard.reset_component_geometry();
    terminal.draw(|frame| render(frame, dashboard)).unwrap();
    let lines = buffer_lines(terminal.backend().buffer());
    let area = terminal.backend().buffer().area;
    capture_render(area.width, area.height, &lines);
    lines
}

fn click_project_text(
    dashboard: &mut DashboardState,
    terminal: &mut Terminal<TestBackend>,
    label: &str,
) -> DashboardAction {
    use crossterm::event::{MouseButton, MouseEvent, MouseEventKind};

    let lines = draw_project_picker(dashboard, terminal);
    let (row, column) = lines
        .iter()
        .enumerate()
        .find_map(|(row, line)| {
            line.find(label)
                .map(|column| (row as u16, line[..column].chars().count() as u16))
        })
        .unwrap_or_else(|| panic!("missing clickable {label:?}:\n{}", lines.join("\n")));
    let mut action = DashboardAction::None;
    for kind in [
        MouseEventKind::Down(MouseButton::Left),
        MouseEventKind::Up(MouseButton::Left),
    ] {
        let next = dashboard.handle_mouse(MouseEvent {
            kind,
            column,
            row,
            modifiers: KeyModifiers::NONE,
        });
        capture_action(&next);
        if next != DashboardAction::None {
            assert_eq!(action, DashboardAction::None, "one click submits only once");
            action = next;
        }
        draw_project_picker(dashboard, terminal);
    }
    action
}

fn project_picker_skips_empty_saved_projects_and_offers_github_from_recent() {
    let mut dashboard = dashboard_at_project_picker();
    let wizard = project_wizard(&dashboard);
    assert_eq!(wizard.project_picker.tab, ProjectTab::Recent);
    assert_eq!(
        wizard.form.borrow().focused(),
        Some(WizardControl::ProjectGithub)
    );
    assert!(!wizard.project_picker.multiple);
    let discovery = dashboard.take_project_discovery();
    if let Some(action) = discovery.as_ref() {
        capture_action(action);
    }
    assert_eq!(discovery, Some(DashboardAction::LoadMountHistory));
    let mut terminal = Terminal::new(TestBackend::new(80, 24)).unwrap();
    let text = draw_project_picker(&mut dashboard, &mut terminal).join("\n");
    assert!(text.contains("Choose a project"), "{text}");
    assert!(text.contains("No recent projects yet"), "{text}");
    assert!(!text.contains("No bundles yet"), "{text}");
    assert!(!text.contains("Add repository"), "{text}");
    assert_eq!(
        ready_key(&mut dashboard, key(KeyCode::Enter)),
        DashboardAction::None
    );
    assert_eq!(
        take_project_request(&mut dashboard).1,
        ProjectDiscoveryRequest::Github {
            query: String::new()
        }
    );
    assert_eq!(
        activate_project_control(&mut dashboard, WizardControl::Back),
        DashboardAction::None
    );
    assert_eq!(project_wizard(&dashboard).step, WizardStep::Target);
}

/// A saved-projects fixture: `hel` from the shared config, plus a second
/// project with two repositories, one of them a path too long for a row.
fn two_project_config() -> mj_core::config::Config {
    let mut configuration = config();
    let long_path =
        "/tmp/claude-1000/-home-jonathan-Projects-hel/b295cc91-b89b-4bf0-9d1a-0123456789ab/bifrost";
    configuration.bundles.insert(
        "bifrost2".into(),
        mj_core::config::ProjectBundle {
            primary_repo: "bifrost-dev".into(),
            repositories: vec![
                mj_core::config::ProjectRepository {
                    id: "bifrost-dev".into(),
                    github: Some("BrokkAi/bifrost-dev".into()),
                    local: None,
                    destination: PathBuf::from("bifrost-dev"),
                    git_ref: None,
                    mbx_namespace: None,
                },
                mj_core::config::ProjectRepository {
                    id: "bifrost".into(),
                    github: None,
                    local: Some(PathBuf::from(long_path)),
                    destination: PathBuf::from("bifrost"),
                    git_ref: None,
                    mbx_namespace: None,
                },
            ],
        },
    );
    configuration
}

fn dashboard_at_saved_projects(state: State) -> DashboardState {
    let mut dashboard = DashboardState::new(two_project_config(), state, BTreeMap::new());
    ready_open_new_wizard(&mut dashboard);
    ready_key(&mut dashboard, key(KeyCode::Enter));
    ready_key(&mut dashboard, key(KeyCode::Enter));
    assert_eq!(project_wizard(&dashboard).step, WizardStep::Bundle);
    dashboard
}

fn select_saved_project(dashboard: &mut DashboardState, bundle_id: &str) {
    let index = bundle_ids_by_recent_creation(&dashboard.config, &dashboard.launch_recency)
        .iter()
        .position(|id| *id == bundle_id)
        .unwrap();
    let Mode::New(wizard) = &mut dashboard.mode else {
        panic!("expected the new-session wizard");
    };
    wizard.bundle = index;
    wizard.form.get_mut().focus(WizardControl::BundleList);
}

/// A configured project whose local directory is gone stays listed, marked
/// unavailable with the reason. Finding T-6.
// Hard-won: d07fc1f0: missing saved project directories appeared usable and leaked raw git errors
#[test]
fn a_saved_project_with_a_missing_directory_is_marked_unavailable() {
    let missing = PathBuf::from("/definitely/not/here/missingpath");
    let mut configuration = config();
    configuration.bundles.insert(
        "missingpath".into(),
        mj_core::config::ProjectBundle {
            primary_repo: "missingpath".into(),
            repositories: vec![mj_core::config::ProjectRepository {
                id: "missingpath".into(),
                github: None,
                local: Some(missing.clone()),
                destination: PathBuf::from("missingpath"),
                git_ref: None,
                mbx_namespace: None,
            }],
        },
    );
    let mut dashboard = DashboardState::new(configuration, State::default(), BTreeMap::new());
    // The dashboard loop asks for checks after every event; collect them
    // while moving to the project step.
    let mut checks = Vec::new();
    let mut collect = |dashboard: &mut DashboardState| {
        while let Some(action) = dashboard.take_prerequisite_check() {
            checks.push(action);
        }
    };
    open_new_session_wizard(&mut dashboard);
    collect(&mut dashboard);
    for _ in 0..2 {
        dashboard.handle_key(key(KeyCode::Enter));
        collect(&mut dashboard);
    }
    assert_eq!(project_wizard(&dashboard).step, WizardStep::Bundle);
    assert_eq!(
        checks,
        vec![DashboardAction::CheckProjectDirectories {
            paths: vec![missing.clone()]
        }],
        "the directory is checked once, off the draw loop"
    );
    let mut terminal = Terminal::new(TestBackend::new(120, 30)).unwrap();
    let before = draw_project_picker(&mut dashboard, &mut terminal).join("\n");
    assert!(before.contains("missingpath"), "{before}");
    assert!(!before.contains("unavailable"), "{before}");

    // The answer marks the row.
    dashboard.apply_project_directory_check(missing, Some(false));
    select_saved_project(&mut dashboard, "missingpath");
    let lines = draw_project_picker(&mut dashboard, &mut terminal);
    let text = lines.join("\n");
    assert!(
        lines
            .iter()
            .any(|line| line.contains("missingpath") && line.contains("(unavailable")),
        "{text}"
    );
    // Read the dialog column: surrounding pane borders can sit between
    // wrapped words in the full dashboard capture.
    let joined = lines
        .iter()
        .filter_map(|line| line.split('│').nth(2))
        .collect::<Vec<_>>()
        .join(" ")
        .split_whitespace()
        .collect::<Vec<_>>()
        .join(" ");
    assert!(
        joined.contains("Unavailable: the directory") && joined.contains("does not exist."),
        "{text}"
    );

    // An unavailable local path does not disable removing the saved project.
    assert_eq!(
        click_project_text(&mut dashboard, &mut terminal, "Remove"),
        DashboardAction::RemoveBundle {
            bundle_id: "missingpath".into()
        }
    );
    dashboard.fail_bundle_removal("simulated persistence error");
    let failure = draw_project_picker(&mut dashboard, &mut terminal).join("\n");
    assert!(
        failure.contains("Could not remove project: simulated persistence error"),
        "the async failure must be shown inside the picker:\n{failure}"
    );

    assert_eq!(
        click_project_text(&mut dashboard, &mut terminal, "Remove"),
        DashboardAction::RemoveBundle {
            bundle_id: "missingpath".into()
        }
    );
    let retry = draw_project_picker(&mut dashboard, &mut terminal).join("\n");
    assert!(retry.contains("Removing project…"), "{retry}");
    assert!(!retry.contains("simulated persistence error"), "{retry}");

    let mut removed = dashboard.config.clone();
    removed.bundles.remove("missingpath");
    dashboard.apply_removed_bundle(removed, "missingpath");
    let success = draw_project_picker(&mut dashboard, &mut terminal).join("\n");
    assert!(!success.contains("missingpath ·"), "{success}");
    assert!(
        !success.contains("/definitely/not/here/missingpath"),
        "{success}"
    );
    assert!(
        !success.contains("simulated persistence error"),
        "{success}"
    );
}

// Hard-won: 848b4781f: unavailable-project removal refusal appeared only in the dashboard notice behind the modal.
#[test]
fn refusal_to_remove_unavailable_project_is_visible_inside_picker() {
    let missing = PathBuf::from("/definitely/not/here/missingpath");
    let mut configuration = two_project_config();
    configuration.bundles.insert(
        "missingpath".into(),
        mj_core::config::ProjectBundle {
            primary_repo: "missingpath".into(),
            repositories: vec![mj_core::config::ProjectRepository {
                id: "missingpath".into(),
                github: None,
                local: Some(missing.clone()),
                destination: PathBuf::from("missingpath"),
                git_ref: None,
                mbx_namespace: None,
            }],
        },
    );
    let mut session = stopped_session();
    session.bundle_id = "missingpath".into();
    let mut state = State::default();
    state
        .environment_owners
        .insert(session.id.clone(), session.id.clone());
    state.sessions.insert(session.id.clone(), session);
    let mut dashboard = DashboardState::new(configuration, state, BTreeMap::new());
    dashboard.quota_providers.settle();
    ready_open_new_wizard(&mut dashboard);
    ready_key(&mut dashboard, key(KeyCode::Enter));
    ready_key(&mut dashboard, key(KeyCode::Enter));
    dashboard.apply_project_directory_check(missing, Some(false));
    select_saved_project(&mut dashboard, "missingpath");

    let mut terminal = Terminal::new(TestBackend::new(120, 16)).unwrap();
    assert_eq!(
        click_project_text(&mut dashboard, &mut terminal, "Remove"),
        DashboardAction::None
    );
    let text = draw_project_picker(&mut dashboard, &mut terminal).join("\n");
    assert!(
        text.contains("is used by a session"),
        "the modal must show the refusal at short height:\n{text}"
    );
    assert!(text.contains("(unavailable)"), "{text}");

    focus_project_control(&mut dashboard, WizardControl::BundleList);
    assert_eq!(
        ready_key(&mut dashboard, key(KeyCode::Down)),
        DashboardAction::None
    );
    assert_ne!(
        nth_bundle_key(
            &dashboard.config,
            &dashboard.launch_recency,
            project_wizard(&dashboard).bundle
        ),
        "missingpath"
    );
    let changed_selection = draw_project_picker(&mut dashboard, &mut terminal).join("\n");
    assert!(
        !changed_selection.contains("is used by a session"),
        "{changed_selection}"
    );
}

fn saved_projects_show_every_source_of_the_selection_and_stack_add_and_remove() {
    let mut dashboard = dashboard_at_saved_projects(State::default());
    select_saved_project(&mut dashboard, "bifrost2");
    let mut terminal = Terminal::new(TestBackend::new(120, 30)).unwrap();
    let lines = draw_project_picker(&mut dashboard, &mut terminal);
    let text = lines.join("\n");
    assert!(text.contains("choose a project"), "{text}");
    // Rows name the first source and count the rest.
    assert!(
        lines
            .iter()
            .any(|line| line.contains("bifrost2") && line.contains("BrokkAi/bifrost-dev  +1 more")),
        "{text}"
    );
    // The details under the list spell out every source of the selection,
    // wrapped rather than cut, and name the primary repository.
    assert!(text.contains("bifrost2 · 2 repositories"), "{text}");
    assert!(text.contains("BrokkAi/bifrost-dev  (primary)"), "{text}");
    let joined = lines
        .iter()
        .map(|line| line.trim_matches(|c: char| c == '│' || c.is_whitespace()))
        .collect::<String>();
    assert!(joined.contains("0123456789ab/bifrost"), "{text}");
    // Add and Remove stack at the upper right, apart from the navigation row.
    let row_of = |label: &str| {
        lines
            .iter()
            .position(|line| line.contains(label))
            .unwrap_or_else(|| panic!("missing {label:?}:\n{text}"))
    };
    let (add, remove, cancel) = (row_of("Add…"), row_of("Remove"), row_of("Cancel"));
    assert_eq!(remove, add + 1, "{text}");
    assert!(add < row_of("bifrost2 ·") && cancel > remove, "{text}");
    assert!(!lines[cancel].contains("Add"), "{text}");
    assert_eq!(
        click_project_text(&mut dashboard, &mut terminal, "Add…"),
        DashboardAction::None
    );
    assert_eq!(project_wizard(&dashboard).step, WizardStep::NewBundle);
    activate_project_control(&mut dashboard, WizardControl::Back);
    assert_eq!(project_wizard(&dashboard).step, WizardStep::Bundle);
    draw_project_picker(&mut dashboard, &mut terminal);
}

#[test]
fn removing_a_saved_project_refuses_one_a_session_uses_and_keeps_a_valid_selection() {
    let mut state = State::default();
    let session = stopped_session();
    state
        .environment_owners
        .insert(session.id.clone(), session.id.clone());
    state.sessions.insert(session.id.clone(), session);
    let mut dashboard = dashboard_at_saved_projects(state);

    // A suspended session still resumes from `hel`, so Delete explains why
    // it stays instead of removing it.
    select_saved_project(&mut dashboard, "hel");
    assert_eq!(
        ready_key(&mut dashboard, key(KeyCode::Delete)),
        DashboardAction::None
    );
    let notice = dashboard.notice().unwrap();
    assert!(notice.contains("\"hel\" is used by a session"), "{notice}");
    assert!(notice.contains("ACP pretty name"), "{notice}");
    assert!(!project_wizard(&dashboard).bundle_removal_in_flight);

    select_saved_project(&mut dashboard, "bifrost2");
    assert_eq!(
        activate_project_control(&mut dashboard, WizardControl::RemoveBundle),
        DashboardAction::RemoveBundle {
            bundle_id: "bifrost2".into()
        }
    );
    assert!(project_wizard(&dashboard).bundle_removal_in_flight);
    // The list is frozen until the config write is confirmed.
    for code in [KeyCode::Delete, KeyCode::Enter, KeyCode::Up] {
        assert_eq!(ready_key(&mut dashboard, key(code)), DashboardAction::None);
    }

    let mut removed = dashboard.config.clone();
    removed.bundles.remove("bifrost2");
    dashboard.apply_removed_bundle(removed, "bifrost2");
    let wizard = project_wizard(&dashboard);
    assert!(!wizard.bundle_removal_in_flight);
    assert_eq!(wizard.step, WizardStep::Bundle);
    assert_eq!(
        nth_bundle_key(&dashboard.config, &dashboard.launch_recency, wizard.bundle),
        "hel"
    );
    assert_eq!(
        dashboard.notice().as_deref(),
        Some("Removed project bifrost2.")
    );
}

fn project_picker_url_enter_creates_one_repository_and_advances_to_review() {
    let mut dashboard = dashboard_at_project_picker();
    activate_project_control(&mut dashboard, WizardControl::ProjectUrl);
    type_source(&mut dashboard, "owner/only");
    assert_eq!(
        ready_key(&mut dashboard, key(KeyCode::Enter)),
        DashboardAction::CreateBundle {
            sources: vec!["owner/only".into()]
        }
    );
    assert!(project_wizard(&dashboard).bundle_creation_in_flight);
    for code in [KeyCode::Enter, KeyCode::Esc, KeyCode::Backspace] {
        assert_eq!(ready_key(&mut dashboard, key(code)), DashboardAction::None);
    }
    assert_eq!(project_wizard(&dashboard).new_bundle_source, "owner/only");
    let created = config();
    let id = created.bundles.keys().next().unwrap().clone();
    dashboard.apply_created_bundle(created, &id);
    captured_drawn(&mut dashboard, 100, 30);
    let wizard = project_wizard(&dashboard);
    assert_eq!(wizard.step, WizardStep::Review);
    assert!(!wizard.bundle_creation_in_flight);
    assert_eq!(
        nth_bundle_key(&dashboard.config, &dashboard.launch_recency, wizard.bundle),
        id
    );
}

#[test]
fn project_picker_creation_failure_preserves_source_for_retry() {
    let mut dashboard = dashboard_at_project_picker();
    activate_project_control(&mut dashboard, WizardControl::ProjectUrl);
    type_source(&mut dashboard, "owner/only");
    let expected = DashboardAction::CreateBundle {
        sources: vec!["owner/only".into()],
    };
    assert_eq!(ready_key(&mut dashboard, key(KeyCode::Enter)), expected);
    dashboard.fail_bundle_creation("repository not found");
    let wizard = project_wizard(&dashboard);
    assert_eq!(wizard.step, WizardStep::NewBundle);
    assert_eq!(wizard.project_picker.tab, ProjectTab::Url);
    assert!(!wizard.bundle_creation_in_flight);
    assert_eq!(wizard.new_bundle_source, "owner/only");
    assert!(dashboard.notice().unwrap().contains("repository not found"));
    assert_eq!(ready_key(&mut dashboard, key(KeyCode::Enter)), expected);
}

#[test]
fn project_picker_creation_retry_resubmits_selected_repository_without_rediscovery() {
    let mut dashboard = dashboard_at_project_picker();
    activate_project_control(&mut dashboard, WizardControl::ProjectGithub);
    let (context, _) = take_project_request(&mut dashboard);
    dashboard.apply_project_discovery(
        &context,
        Ok(discovered_projects(vec![discovered_repository(
            "owner/app",
        )])),
    );
    let expected = DashboardAction::CreateBundle {
        sources: vec!["owner/app".into()],
    };
    assert_eq!(
        activate_project_control(&mut dashboard, WizardControl::ProjectResults),
        expected
    );
    dashboard.fail_bundle_creation("Could not save the selected project");
    let wizard = project_wizard(&dashboard);
    assert!(wizard.project_picker.error.is_none());
    assert!(!wizard.bundle_creation_in_flight);
    let mut terminal = Terminal::new(TestBackend::new(80, 24)).unwrap();
    let text = draw_project_picker(&mut dashboard, &mut terminal).join("\n");
    assert!(
        text.contains("Could not save the selected project"),
        "{text}"
    );
    assert_eq!(
        click_project_text(&mut dashboard, &mut terminal, "Retry"),
        expected
    );
    assert!(project_wizard(&dashboard).bundle_creation_in_flight);
    assert_eq!(dashboard.take_project_discovery(), None);
}

#[test]
fn project_picker_turning_multiple_off_keeps_chosen_member_and_rejects_pending_results() {
    let mut dashboard = dashboard_at_project_picker();
    activate_project_control(&mut dashboard, WizardControl::ProjectUrl);
    focus_project_control(&mut dashboard, WizardControl::ProjectMultiple);
    ready_key(&mut dashboard, key(KeyCode::Char(' ')));
    focus_project_control(&mut dashboard, WizardControl::NewBundleSource);
    for source in ["owner/keep", "owner/other"] {
        type_source(&mut dashboard, source);
        ready_key(&mut dashboard, key(KeyCode::Enter));
    }
    focus_project_control(&mut dashboard, WizardControl::NewBundleRepositories);
    ready_key(&mut dashboard, key(KeyCode::Up));
    activate_project_control(&mut dashboard, WizardControl::ProjectGithub);
    let (context, _) = take_project_request(&mut dashboard);
    focus_project_control(&mut dashboard, WizardControl::ProjectMultiple);
    ready_key(&mut dashboard, key(KeyCode::Char(' ')));
    let wizard = project_wizard(&dashboard);
    assert!(!wizard.project_picker.multiple);
    assert_eq!(wizard.project_picker.tab, ProjectTab::Url);
    assert_eq!(wizard.new_bundle_source, "owner/keep");
    assert!(wizard.new_bundle_repositories.is_empty());
    dashboard.apply_project_discovery(&context, Err("obsolete GitHub failure".into()));
    assert!(project_wizard(&dashboard).project_picker.error.is_none());
    assert_eq!(
        ready_key(&mut dashboard, key(KeyCode::Enter)),
        DashboardAction::CreateBundle {
            sources: vec!["owner/keep".into()],
        }
    );
}

fn project_picker_multiple_sources_wait_for_submit_and_remove_selected() {
    let mut dashboard = dashboard_at_project_picker();
    activate_project_control(&mut dashboard, WizardControl::ProjectUrl);
    focus_project_control(&mut dashboard, WizardControl::ProjectMultiple);
    ready_key(&mut dashboard, key(KeyCode::Char(' ')));
    assert!(project_wizard(&dashboard).project_picker.multiple);
    focus_project_control(&mut dashboard, WizardControl::NewBundleSource);
    for source in ["owner/main", "owner/remove", "owner/shared"] {
        type_source(&mut dashboard, source);
        assert_eq!(
            ready_key(&mut dashboard, key(KeyCode::Enter)),
            DashboardAction::None
        );
    }
    assert_eq!(
        project_wizard(&dashboard).new_bundle_repositories,
        ["owner/main", "owner/remove", "owner/shared"]
    );
    captured_drawn(&mut dashboard, 100, 30);
    assert!(project_wizard(&dashboard).new_bundle_source.is_empty());
    focus_project_control(&mut dashboard, WizardControl::NewBundleRepositories);
    ready_key(&mut dashboard, key(KeyCode::Up));
    ready_key(&mut dashboard, key(KeyCode::Delete));
    assert_eq!(
        project_wizard(&dashboard).new_bundle_repositories,
        ["owner/main", "owner/shared"]
    );
    captured_drawn(&mut dashboard, 100, 30);
    assert_eq!(
        activate_project_control(&mut dashboard, WizardControl::Next),
        DashboardAction::CreateBundle {
            sources: vec!["owner/main".into(), "owner/shared".into()]
        }
    );
    assert_eq!(
        ready_key(&mut dashboard, key(KeyCode::Enter)),
        DashboardAction::None
    );
    capture_detail("selection", "keyboard-selected owner/app is submitted");
}

#[test]
fn project_picker_recent_deduplicates_launch_directory_and_uses_only_local_history() {
    let mut configuration = config();
    configuration.bundles.clear();
    let mut state = State::default();
    state.remember_project_directory("local", std::path::Path::new("/work/older"));
    state.remember_project_directory("local", std::path::Path::new("/work/current"));
    state.remember_project_directory("builder", std::path::Path::new("/remote/other"));
    let mut dashboard = DashboardState::new(configuration, state, BTreeMap::new());
    dashboard.set_launch_project_directory(Some(PathBuf::from("/work/current")));
    ready_open_new_wizard(&mut dashboard);
    ready_key(&mut dashboard, key(KeyCode::Enter));
    ready_key(&mut dashboard, key(KeyCode::Enter));
    let wizard = project_wizard(&dashboard);
    assert_eq!(
        wizard
            .project_picker
            .entries
            .iter()
            .map(|entry| entry.source.as_str())
            .collect::<Vec<_>>(),
        ["/work/current", "/work/older"]
    );
    assert_eq!(
        wizard.form.borrow().focused(),
        Some(WizardControl::ProjectResults)
    );
    let mut terminal = Terminal::new(TestBackend::new(80, 24)).unwrap();
    let text = draw_project_picker(&mut dashboard, &mut terminal).join("\n");
    assert!(text.contains("Current project"), "{text}");
    assert!(text.contains("/work/older"), "{text}");
    assert!(!text.contains("/remote/other"), "{text}");
    ready_key(&mut dashboard, key(KeyCode::Down));
    assert_eq!(
        ready_key(&mut dashboard, key(KeyCode::Enter)),
        DashboardAction::CreateBundle {
            sources: vec!["/work/older".into()]
        }
    );
}

fn project_picker_github_search_chooses_the_keyboard_selected_result() {
    let mut dashboard = dashboard_at_project_picker();
    activate_project_control(&mut dashboard, WizardControl::ProjectGithub);
    let (initial, request) = take_project_request(&mut dashboard);
    assert_eq!(
        request,
        ProjectDiscoveryRequest::Github {
            query: String::new()
        }
    );
    type_source(&mut dashboard, "owner/app");
    ready_key(&mut dashboard, key(KeyCode::Enter));
    let (search, request) = take_project_request(&mut dashboard);
    assert_eq!(
        request,
        ProjectDiscoveryRequest::Github {
            query: "owner/app".into()
        }
    );
    dashboard.apply_project_discovery(
        &initial,
        Ok(discovered_projects(vec![discovered_repository(
            "owner/stale",
        )])),
    );
    assert!(project_wizard(&dashboard).project_picker.entries.is_empty());
    assert!(project_wizard(&dashboard).project_picker.loading);
    dashboard.apply_project_discovery(
        &search,
        Ok(discovered_projects(vec![
            discovered_repository("owner/apple"),
            discovered_repository("owner/app"),
        ])),
    );
    let mut terminal = Terminal::new(TestBackend::new(80, 24)).unwrap();
    let text = draw_project_picker(&mut dashboard, &mut terminal).join("\n");
    assert!(text.contains("owner/apple"), "{text}");
    assert!(text.contains("owner/app"), "{text}");
    assert!(!text.contains("owner/stale"), "{text}");
    focus_project_control(&mut dashboard, WizardControl::ProjectResults);
    ready_key(&mut dashboard, key(KeyCode::Down));
    assert_eq!(
        ready_key(&mut dashboard, key(KeyCode::Enter)),
        DashboardAction::CreateBundle {
            sources: vec!["owner/app".into()]
        }
    );
}

// Hard-won: 42149aaf0: Next could submit stale GitHub search results.
#[test]
fn project_picker_github_next_searches_changed_query_before_selection() {
    let mut dashboard = dashboard_at_project_picker();
    activate_project_control(&mut dashboard, WizardControl::ProjectGithub);
    let (initial, _) = take_project_request(&mut dashboard);
    dashboard.apply_project_discovery(
        &initial,
        Ok(discovered_projects(vec![discovered_repository("www-site")])),
    );

    type_source(&mut dashboard, "BrokkAi/attest");
    assert!(project_wizard(&dashboard).project_picker.entries.is_empty());
    dashboard.apply_project_discovery(
        &initial,
        Ok(discovered_projects(vec![discovered_repository("www-site")])),
    );
    assert!(project_wizard(&dashboard).project_picker.entries.is_empty());
    let mut terminal = Terminal::new(TestBackend::new(100, 30)).unwrap();
    assert_eq!(
        click_project_text(&mut dashboard, &mut terminal, "Use project"),
        DashboardAction::None
    );
    let (fresh, request) = take_project_request(&mut dashboard);
    assert_eq!(
        request,
        ProjectDiscoveryRequest::Github {
            query: "BrokkAi/attest".into()
        }
    );
    dashboard.apply_project_discovery(
        &fresh,
        Ok(discovered_projects(vec![discovered_repository(
            "BrokkAi/attest",
        )])),
    );
    assert!(!project_wizard(&dashboard).bundle_creation_in_flight);
    captured_drawn(&mut dashboard, 100, 30);
    assert_eq!(
        activate_project_control(&mut dashboard, WizardControl::Next),
        DashboardAction::CreateBundle {
            sources: vec!["BrokkAi/attest".into()]
        }
    );
}

#[test]
fn project_picker_github_result_does_not_overwrite_query_or_steal_edit_focus() {
    let mut dashboard = dashboard_at_project_picker();
    activate_project_control(&mut dashboard, WizardControl::ProjectGithub);
    let (context, _) = take_project_request(&mut dashboard);
    type_source(&mut dashboard, "still typing");
    dashboard.apply_project_discovery(
        &context,
        Ok(discovered_projects(vec![discovered_repository(
            "owner/app",
        )])),
    );
    let wizard = project_wizard(&dashboard);
    assert_eq!(wizard.project_picker.query, "still typing");
    assert_eq!(
        wizard.form.borrow().focused(),
        Some(WizardControl::ProjectQuery)
    );
    type_source(&mut dashboard, " now");
    assert_eq!(
        project_wizard(&dashboard).project_picker.query,
        "still typing now"
    );
}

fn project_picker_multiple_discovery_selection_toggles_members_and_can_change_primary() {
    let mut dashboard = dashboard_at_project_picker();
    focus_project_control(&mut dashboard, WizardControl::ProjectMultiple);
    ready_key(&mut dashboard, key(KeyCode::Char(' ')));
    activate_project_control(&mut dashboard, WizardControl::ProjectGithub);
    let (context, _) = take_project_request(&mut dashboard);
    dashboard.apply_project_discovery(
        &context,
        Ok(discovered_projects(vec![
            discovered_repository("owner/app"),
            discovered_repository("owner/shared"),
        ])),
    );
    assert_eq!(
        activate_project_control(&mut dashboard, WizardControl::ProjectResults),
        DashboardAction::None
    );
    ready_key(&mut dashboard, key(KeyCode::Down));
    assert_eq!(
        ready_key(&mut dashboard, key(KeyCode::Enter)),
        DashboardAction::None
    );
    assert_eq!(
        project_wizard(&dashboard).new_bundle_repositories,
        ["owner/app", "owner/shared"]
    );
    // Choosing an already-selected result removes it, without launching.
    assert_eq!(
        ready_key(&mut dashboard, key(KeyCode::Enter)),
        DashboardAction::None
    );
    assert_eq!(
        project_wizard(&dashboard).new_bundle_repositories,
        ["owner/app"]
    );
    captured_drawn(&mut dashboard, 100, 30);
    ready_key(&mut dashboard, key(KeyCode::Enter));
    activate_project_control(&mut dashboard, WizardControl::ProjectMakePrimary);
    captured_drawn(&mut dashboard, 100, 30);
    assert_eq!(
        activate_project_control(&mut dashboard, WizardControl::Next),
        DashboardAction::CreateBundle {
            sources: vec!["owner/shared".into(), "owner/app".into()]
        }
    );
}

#[test]
fn project_picker_rejects_late_success_and_failure_after_switching_tabs() {
    let mut dashboard = dashboard_at_project_picker();
    activate_project_control(&mut dashboard, WizardControl::ProjectGithub);
    let (github, _) = take_project_request(&mut dashboard);
    activate_project_control(&mut dashboard, WizardControl::ProjectGithub);
    let (folders, _) = take_project_request(&mut dashboard);
    dashboard.apply_project_discovery(
        &github,
        Ok(discovered_projects(vec![discovered_repository(
            "owner/stale",
        )])),
    );
    dashboard.apply_project_discovery(&github, Err("old GitHub error".into()));
    let picker = &project_wizard(&dashboard).project_picker;
    assert_eq!(picker.tab, ProjectTab::Github);
    assert!(picker.loading);
    assert!(picker.entries.is_empty());
    assert!(picker.error.is_none());
    activate_project_control(&mut dashboard, WizardControl::ProjectUrl);
    type_source(&mut dashboard, "owner/draft");
    dashboard.apply_project_discovery(
        &folders,
        Ok(discovered_projects(vec![discovered_repository(
            "/stale/repo",
        )])),
    );
    let wizard = project_wizard(&dashboard);
    assert_eq!(wizard.project_picker.tab, ProjectTab::Url);
    assert!(wizard.project_picker.entries.is_empty());
    assert_eq!(wizard.new_bundle_source, "owner/draft");
    assert_eq!(
        wizard.form.borrow().focused(),
        Some(WizardControl::NewBundleSource)
    );
}

#[test]
fn project_picker_reopened_wizard_rejects_previous_discovery_context() {
    let mut dashboard = dashboard_at_project_picker();
    activate_project_control(&mut dashboard, WizardControl::ProjectGithub);
    let (old_context, _) = take_project_request(&mut dashboard);
    activate_project_control(&mut dashboard, WizardControl::Cancel);
    assert!(!matches!(dashboard.mode, Mode::New(_)));
    ready_open_new_wizard(&mut dashboard);
    ready_key(&mut dashboard, key(KeyCode::Enter));
    ready_key(&mut dashboard, key(KeyCode::Enter));
    activate_project_control(&mut dashboard, WizardControl::ProjectGithub);
    let (context, _) = take_project_request(&mut dashboard);
    assert_ne!(context, old_context);
    dashboard.apply_project_discovery(
        &old_context,
        Ok(discovered_projects(vec![discovered_repository(
            "owner/stale",
        )])),
    );
    dashboard.apply_project_discovery(&old_context, Err("stale failure".into()));
    assert!(project_wizard(&dashboard).project_picker.loading);
    assert!(project_wizard(&dashboard).project_picker.entries.is_empty());
    assert!(project_wizard(&dashboard).project_picker.error.is_none());
    dashboard.apply_project_discovery(
        &context,
        Ok(discovered_projects(vec![discovered_repository(
            "owner/current",
        )])),
    );
    assert_eq!(
        project_wizard(&dashboard).project_picker.entries[0].source,
        "owner/current"
    );
}

#[test]
fn project_picker_retry_preserves_query_and_multiple_repository_selection() {
    let mut dashboard = dashboard_at_project_picker();
    activate_project_control(&mut dashboard, WizardControl::ProjectUrl);
    focus_project_control(&mut dashboard, WizardControl::ProjectMultiple);
    ready_key(&mut dashboard, key(KeyCode::Char(' ')));
    focus_project_control(&mut dashboard, WizardControl::NewBundleSource);
    type_source(&mut dashboard, "owner/main");
    ready_key(&mut dashboard, key(KeyCode::Enter));
    activate_project_control(&mut dashboard, WizardControl::ProjectGithub);
    take_project_request(&mut dashboard);
    type_source(&mut dashboard, "owner/shared");
    ready_key(&mut dashboard, key(KeyCode::Enter));
    let (failed, request) = take_project_request(&mut dashboard);
    dashboard.apply_project_discovery(&failed, Err("GitHub unavailable.".into()));
    let mut terminal = Terminal::new(TestBackend::new(80, 24)).unwrap();
    let text = draw_project_picker(&mut dashboard, &mut terminal).join("\n");
    assert!(text.contains("GitHub unavailable"), "{text}");
    assert!(text.contains("owner/main"), "{text}");
    assert_eq!(
        click_project_text(&mut dashboard, &mut terminal, "Retry"),
        DashboardAction::None
    );
    let (retry, retried_request) = take_project_request(&mut dashboard);
    assert_eq!(retried_request, request);
    assert_ne!(retry, failed);
    assert_eq!(
        project_wizard(&dashboard).project_picker.query,
        "owner/shared"
    );
    assert_eq!(
        project_wizard(&dashboard).new_bundle_repositories,
        ["owner/main"]
    );
    dashboard.apply_project_discovery(
        &retry,
        Ok(discovered_projects(vec![discovered_repository(
            "owner/shared",
        )])),
    );
    assert_eq!(
        activate_project_control(&mut dashboard, WizardControl::ProjectResults),
        DashboardAction::None
    );
    assert_eq!(
        project_wizard(&dashboard).new_bundle_repositories,
        ["owner/main", "owner/shared"]
    );
    assert_eq!(
        activate_project_control(&mut dashboard, WizardControl::Next),
        DashboardAction::CreateBundle {
            sources: vec!["owner/main".into(), "owner/shared".into()]
        }
    );
}

fn project_picker_mouse_tabs_and_single_repository_choice_work_on_small_terminals() {
    for (width, height) in [(80, 24), (60, 20)] {
        let mut dashboard = dashboard_at_project_picker();
        let mut terminal = Terminal::new(TestBackend::new(width, height)).unwrap();
        assert_eq!(
            click_project_text(&mut dashboard, &mut terminal, "GitHub"),
            DashboardAction::None
        );
        let (context, _) = take_project_request(&mut dashboard);
        dashboard.apply_project_discovery(
            &context,
            Ok(discovered_projects(vec![discovered_repository(
                "owner/visible",
            )])),
        );
        let lines = draw_project_picker(&mut dashboard, &mut terminal);
        let text = lines.join("\n");
        for label in [
            "Choose a project",
            "URL or Path",
            "Search",
            "owner/visible",
            "Use project",
        ] {
            assert!(
                text.contains(label),
                "missing {label:?} at {width}x{height}:\n{text}"
            );
        }
        assert!(!text.contains("Add repository"), "{text}");
        assert_eq!(
            click_project_text(&mut dashboard, &mut terminal, "owner/visible"),
            DashboardAction::None
        );
        assert_eq!(
            project_wizard(&dashboard).form.borrow().focused(),
            Some(WizardControl::ProjectResults)
        );
        assert_eq!(
            ready_key(&mut dashboard, key(KeyCode::Enter)),
            DashboardAction::CreateBundle {
                sources: vec!["owner/visible".into()]
            }
        );
    }
}

fn project_picker_url_or_path_submits_a_local_repository_path() {
    let mut dashboard = dashboard_at_project_picker();
    activate_project_control(&mut dashboard, WizardControl::ProjectUrl);
    type_source(&mut dashboard, "/work/visible");
    assert_eq!(
        ready_key(&mut dashboard, key(KeyCode::Enter)),
        DashboardAction::CreateBundle {
            sources: vec!["/work/visible".into()],
        }
    );
}

fn project_picker_results_remain_visible_with_multiple_selected_repositories() {
    for (width, height) in [(80, 24), (60, 20)] {
        let mut dashboard = dashboard_at_project_picker();
        focus_project_control(&mut dashboard, WizardControl::ProjectMultiple);
        ready_key(&mut dashboard, key(KeyCode::Char(' ')));
        activate_project_control(&mut dashboard, WizardControl::ProjectGithub);
        let (context, _) = take_project_request(&mut dashboard);
        dashboard.apply_project_discovery(
            &context,
            Ok(discovered_projects(vec![
                discovered_repository("owner/app"),
                discovered_repository("owner/shared"),
                discovered_repository("owner/docs"),
                discovered_repository("owner/next"),
            ])),
        );
        focus_project_control(&mut dashboard, WizardControl::ProjectResults);
        for _ in 0..3 {
            ready_key(&mut dashboard, key(KeyCode::Enter));
            ready_key(&mut dashboard, key(KeyCode::Down));
        }
        let mut terminal = Terminal::new(TestBackend::new(width, height)).unwrap();
        let text = draw_project_picker(&mut dashboard, &mut terminal).join("\n");
        assert!(
            text.contains("owner/next"),
            "selected search result disappears at {width}x{height}:\n{text}"
        );
        assert!(text.contains("Use 3 repositories"), "{text}");
        assert_eq!(
            ready_key(&mut dashboard, key(KeyCode::Enter)),
            DashboardAction::None
        );
        assert_eq!(
            activate_project_control(&mut dashboard, WizardControl::Next),
            DashboardAction::CreateBundle {
                sources: vec![
                    "owner/app".into(),
                    "owner/shared".into(),
                    "owner/docs".into(),
                    "owner/next".into()
                ],
            }
        );
    }
}

fn project_picker_mouse_multiple_toggle_and_url_add_keep_input_above_actions() {
    for (width, height) in [(80, 24), (60, 20)] {
        let mut dashboard = dashboard_at_project_picker();
        let mut terminal = Terminal::new(TestBackend::new(width, height)).unwrap();
        click_project_text(&mut dashboard, &mut terminal, "URL or Path");
        click_project_text(
            &mut dashboard,
            &mut terminal,
            "Use several repositories together",
        );
        assert!(project_wizard(&dashboard).project_picker.multiple);
        focus_project_control(&mut dashboard, WizardControl::NewBundleSource);
        type_source(&mut dashboard, "owner/visible");
        let lines = draw_project_picker(&mut dashboard, &mut terminal);
        let text = lines.join("\n");
        let source_row = lines
            .iter()
            .position(|line| line.contains("owner/visible"))
            .unwrap_or_else(|| {
                panic!(
                    "source missing at {width}x{height}:\n{text}\n{:?}",
                    project_wizard(&dashboard).new_bundle_source
                )
            });
        let action_row = lines
            .iter()
            .position(|line| line.contains("Add repository"))
            .unwrap();
        assert!(source_row < action_row, "{width}x{height}:\n{text}");
        assert_eq!(
            click_project_text(&mut dashboard, &mut terminal, "Add repository"),
            DashboardAction::None
        );
        assert_eq!(
            project_wizard(&dashboard).new_bundle_repositories,
            ["owner/visible"]
        );
        assert!(project_wizard(&dashboard).new_bundle_source.is_empty());
        // The spaced form can exceed a short terminal. Tab must reveal the
        // repository actions rather than leave their controls off screen.
        for _ in 0..20 {
            if project_wizard(&dashboard).form.borrow().focused()
                == Some(WizardControl::NewBundleRemove)
            {
                break;
            }
            ready_key(&mut dashboard, key(KeyCode::Tab));
            draw_project_picker(&mut dashboard, &mut terminal);
        }
        assert_eq!(
            project_wizard(&dashboard).form.borrow().focused(),
            Some(WizardControl::NewBundleRemove)
        );
        let text = draw_project_picker(&mut dashboard, &mut terminal).join("\n");
        assert!(text.contains("Main  owner/visible"), "{text}");
        assert!(text.contains("Remove"), "{text}");
        assert_dialog_spacing(
            &buffer_lines(terminal.backend().buffer()),
            "Choose a project",
            "Use 1 repository",
        );
    }
}

#[test]
fn bare_ssh_new_session_selects_target_then_raw_project_without_attachments() {
    let mut config = config();
    config.targets = BTreeMap::from([(
        "machine".into(),
        TargetTemplate::SshBare {
            ssh: SshConnection {
                host: "builder.example.com".into(),
                user: None,
                identity_file: None,
                extra_args: Vec::new(),
                os: Default::default(),
            },
            permissions: mj_core::config::PermissionMode::Guardian,
            workspace_prefix: ".local/share/hel/workspaces".into(),
        },
    )]);
    let mut state = State::default();
    state.remember_project_directory("builder.example.com", std::path::Path::new("/srv/recent"));
    state.remember_project_directory("builder.example.com", std::path::Path::new("/srv/older"));
    let mut dashboard = DashboardState::new(config, state, BTreeMap::new());

    ready_open_new_wizard(&mut dashboard);
    ready_key(&mut dashboard, key(KeyCode::Enter));
    ready_key(&mut dashboard, key(KeyCode::Enter));
    let Mode::New(wizard) = &dashboard.mode else {
        panic!("expected new-session wizard")
    };
    assert_eq!(wizard.project_directory, "/srv/older");
    ready_key(&mut dashboard, key(KeyCode::Down));
    let Mode::New(wizard) = &dashboard.mode else {
        panic!("expected new-session wizard")
    };
    assert_eq!(wizard.project_directory, "/srv/recent");
    while let Mode::New(wizard) = &dashboard.mode
        && !wizard.project_directory.is_empty()
    {
        ready_key(&mut dashboard, key(KeyCode::Backspace));
    }
    for character in "/srv/project".chars() {
        ready_key(&mut dashboard, key(KeyCode::Char(character)));
    }
    assert_eq!(
        ready_key(&mut dashboard, key(KeyCode::Enter)),
        DashboardAction::ValidateProjectDirectory {
            target_template_id: "machine".into(),
            directory: "/srv/project".into(),
        }
    );
    dashboard.apply_project_directory_validation(
        "/srv/project",
        Err("remote project directory /srv/project does not exist or is not a directory".into()),
    );

    let mut terminal = Terminal::new(TestBackend::new(100, 28)).unwrap();
    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .unwrap();
    let rendered = terminal
        .backend()
        .buffer()
        .content()
        .iter()
        .map(|cell| cell.symbol())
        .collect::<String>();
    assert!(rendered.contains("Error: remote project directory /srv/project does not exist"));

    ready_key(
        &mut dashboard,
        KeyEvent::new(KeyCode::Char('u'), KeyModifiers::CONTROL),
    );
    dashboard.handle_paste("/srv/repaired");
    let Mode::New(wizard) = &dashboard.mode else {
        panic!("invalid project validation should keep the wizard open");
    };
    assert_eq!(wizard.project_directory, "/srv/repaired");
    assert_eq!(wizard.project_directory_error, None);
    assert_eq!(
        ready_key(&mut dashboard, key(KeyCode::Enter)),
        DashboardAction::ValidateProjectDirectory {
            target_template_id: "machine".into(),
            directory: "/srv/repaired".into(),
        }
    );

    dashboard.apply_resolved_project_directory(
        &dashboard.path_input_context(),
        "/srv/repaired",
        Ok((
            PathBuf::from("/srv/repaired"),
            mj_core::state::ManagedWorktreeOptions {
                available: true,
                default_create: true,
            },
            false,
        )),
    );

    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .unwrap();
    let rendered = terminal
        .backend()
        .buffer()
        .content()
        .iter()
        .map(|cell| cell.symbol())
        .collect::<String>();
    assert!(rendered.contains("Project directory: /srv/repaired"));
    assert!(!rendered.contains("Attached directories"));

    assert_eq!(
        ready_key(&mut dashboard, key(KeyCode::Enter)),
        DashboardAction::CreateSession {
            oracle: None,
            oracle_choice: None,
            remember_container_size: false,
            subagents: None,
            review: None,
            create_managed_worktree: Some(true),
            workspace_id: mj_core::workspace::DEFAULT_WORKSPACE_ID.into(),
            profile_id: "claude-1".into(),
            provider: None,
            bundle_id: raw_project_context_id("/srv/repaired"),
            project_directory: Some("/srv/repaired".into()),
            target_template_id: "machine".into(),
            additional_mounts: Vec::new(),
            resource_allocation: None,
            carried: Default::default(),
        }
    );
}

/// The profile step reads as a table: the profile, harness, and quota
/// columns start at the same cell on the heading and on every row.
/// A profile whose installation is gone is not offered: the profile step
/// lists only what is there and names the missing one under the table, with
/// why and what to do.
fn a_missing_profile_is_left_out_of_the_profile_step_and_named() {
    let mut config = config();
    config.profiles.insert(
        "kimi-1".into(),
        HarnessProfile {
            ..mj_core::config::HarnessProfile::new(
                HarnessKind::Kimi,
                PathBuf::from("/profiles/kimi"),
            )
        },
    );
    let mut dashboard = DashboardState::new(config, State::default(), BTreeMap::new());
    ready_open_new_wizard(&mut dashboard);
    crate::test_support::answer_availability(&mut dashboard, |dashboard| {
        let mut answer = crate::test_support::availability_answer(dashboard, &[], &[]);
        *answer.profiles.get_mut("kimi-1").unwrap() = mj_client::availability::AvailabilityVerdict::Missing { reason:
            "Kimi Code is not installed here: /profiles/kimi does not exist and `kimi` is not \
             on PATH. Install Kimi Code, or turn the profile off in Settings › Profiles."
                .into(),
        };
        answer
    });
    let text = captured_drawn(&mut dashboard, 120, 30).join("\n");
    assert!(text.contains("claude-1"), "{text}");
    assert!(
        text.contains("kimi-1: Kimi Code is not installed here"),
        "{text}"
    );
    assert!(
        dashboard.offered_profiles().all(|(id, _)| id != "kimi-1"),
        "a missing profile is not offered"
    );
}

fn new_session_profile_step_aligns_its_columns() {
    let mut config = config();
    config.profiles.insert(
        "kimi-1".into(),
        HarnessProfile {
            ..mj_core::config::HarnessProfile::new(
                HarnessKind::Kimi,
                PathBuf::from("/profiles/kimi"),
            )
        },
    );
    let mut dashboard = DashboardState::new(config, State::default(), BTreeMap::new());
    dashboard.quota_providers.settle();
    ready_open_new_wizard(&mut dashboard);
    // The fixture selects claude-1 explicitly; expand
    // MOONSHOT too so both providers' rows are visible for column alignment.
    ready_key(&mut dashboard, key(KeyCode::Down));
    ready_key(&mut dashboard, key(KeyCode::Down));
    ready_key(&mut dashboard, key(KeyCode::Right));
    let mut terminal = Terminal::new(TestBackend::new(120, 30)).unwrap();
    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .unwrap();
    let lines = buffer_lines(terminal.backend().buffer());
    capture_render(120, 30, &lines);
    let row = |needle: &str| {
        lines
            .iter()
            .find(|line| line.contains(needle))
            .unwrap_or_else(|| panic!("missing row {needle:?} in {lines:?}"))
    };

    let headings = row("PROVIDER");
    let anthropic = row("▾ ANTHROPIC");
    let moonshot = row("▾ MOONSHOT");
    let claude = lines
        .iter()
        .find(|line| line.contains("claude-1") && !line.contains("ANTHROPIC"))
        .unwrap_or_else(|| panic!("missing expanded claude-1 row in {lines:?}"));
    let kimi = lines
        .iter()
        .find(|line| line.contains("kimi-1") && !line.contains("MOONSHOT"))
        .unwrap_or_else(|| panic!("missing expanded kimi-1 row in {lines:?}"));
    assert!(!headings.contains("HARNESS"), "{headings:?}");
    let provider_column = cell_column(headings, "PROVIDER");
    let profile_column = cell_column(headings, "PROFILE");
    assert_eq!(cell_column(anthropic, "▾ ANTHROPIC"), provider_column);
    assert_eq!(cell_column(moonshot, "▾ MOONSHOT"), provider_column);
    assert_eq!(cell_column(anthropic, "claude-1"), profile_column);
    assert_eq!(cell_column(moonshot, "kimi-1"), profile_column);
    for (line, profile) in [(claude, "claude-1"), (kimi, "kimi-1")] {
        assert_eq!(cell_column(line, profile), profile_column);
        assert_eq!(
            cell_column(line, "refreshing"),
            cell_column(headings, "WEEKLY")
        );
    }
}

// Hard-won: #1681: provider groups read delegation preferences before resolving their profile.
#[test]
fn new_session_profile_step_groups_by_provider_with_predicted_profiles() {
    let mut config = config();
    config
        .subagents
        .primary
        .push(mj_core::config::SubagentChoice {
            model: "claude-sonnet".into(),
            effort: None,
        });
    config.profiles.insert(
        "kimi-1".into(),
        HarnessProfile::new(HarnessKind::Kimi, PathBuf::from("/profiles/kimi")),
    );
    let claude_key = config.profiles["claude-1"].capabilities_key("claude-1");
    config.subagents.straightforward = config.subagents.primary.clone();
    let remembered = mj_core::subagent::SubagentPolicy::Mjolnir {
        orchestrators: true,
        straightforward: None,
        subtle: None,
    };
    let mut state = State::default();
    let openai = mj_core::config::QuotaProvider::OpenAI
        .launch_preference_key()
        .unwrap();
    state.last_oracle_choices.insert(openai.clone(), false);
    state
        .last_subagent_policies
        .insert(openai, remembered.clone());
    state
        .last_subagent_policies
        .insert("claude-1".into(), mj_core::subagent::SubagentPolicy::None);
    state
        .last_subagent_policies
        .insert(String::new(), mj_core::subagent::SubagentPolicy::None);
    config.subagents.oracle = config.subagents.primary.clone();
    let mut dashboard = DashboardState::new(config, state, BTreeMap::new());
    dashboard.set_profile_capabilities(
        mj_core::profile_capabilities::ProfileCapabilitiesSnapshot {
            profiles: BTreeMap::from([(
                claude_key,
                mj_core::profile_capabilities::ProfileCapabilities {
                    choices: mj_core::profile_capabilities::CapabilityState::Ready(
                        mj_core::worker_launch::ProfileConfig {
                            model: Some("claude-sonnet".into()),
                            models: vec![mj_core::acp::SessionConfigChoice {
                                value: "claude-sonnet".into(),
                                name: "Claude Sonnet".into(),
                                description: None,
                            }],
                            efforts: Vec::new(),
                            observed_at: 0,
                        },
                    ),
                    efforts: BTreeMap::new(),
                },
            )]),
        },
    );
    dashboard.quota_providers.settle();
    ready_open_new_wizard(&mut dashboard);
    assert!(matches!(
        dashboard.create_session_action_without_closing(new_wizard(&dashboard)),
        DashboardAction::CreateSession { profile_id, subagents: None, oracle: None, .. }
            if profile_id.is_empty()
    ));

    let mut terminal = Terminal::new(TestBackend::new(120, 30)).unwrap();
    let draw_lines = |dashboard: &mut DashboardState, terminal: &mut Terminal<TestBackend>| {
        terminal.draw(|frame| render(frame, dashboard)).unwrap();
        buffer_lines(terminal.backend().buffer())
    };

    // Auto sits directly in the list without blank bracketing, showing the
    // predicted profile in the 2nd column; providers start collapsed with
    // their predicted profiles in the 2nd column in Profiles-pane order.
    let lines = draw_lines(&mut dashboard, &mut terminal);
    let heading_idx = lines
        .iter()
        .position(|line| line.contains("PROVIDER") && line.contains("PROFILE"))
        .expect("profile heading row");
    assert!(!lines[heading_idx].contains("HARNESS"));
    assert!(lines[heading_idx + 1].contains("Auto"));
    assert!(lines[heading_idx + 1].contains("claude-1"));
    assert!(lines[heading_idx + 2].contains("▸ ANTHROPIC"));
    assert!(lines[heading_idx + 2].contains("claude-1"));
    assert!(lines[heading_idx + 3].contains("▸ OPENAI"));
    assert!(lines[heading_idx + 3].contains("codex-1"));
    assert!(lines[heading_idx + 4].contains("▸ MOONSHOT"));
    assert!(lines[heading_idx + 4].contains("kimi-1"));
    let has_expanded_claude = |lines: &[String]| {
        lines.iter().any(|line| {
            line.contains("claude-1") && !line.contains("Auto") && !line.contains("ANTHROPIC")
        })
    };
    let has_expanded_codex = |lines: &[String]| {
        lines
            .iter()
            .any(|line| line.contains("codex-1") && !line.contains("OPENAI"))
    };
    assert!(!has_expanded_claude(&lines));
    assert!(!has_expanded_codex(&lines));

    // Down moves onto ANTHROPIC: Next is enabled because a provider is
    // selectable to load-balance across its profiles; Space and Right/Left
    // toggle expansion without advancing.
    ready_key(&mut dashboard, key(KeyCode::Down));
    assert!(new_wizard(&dashboard).profile_advance_enabled(&dashboard));
    assert_eq!(
        new_wizard(&dashboard).selected_provider(&dashboard),
        Some(mj_core::config::QuotaProvider::Anthropic)
    );
    assert_eq!(
        new_wizard(&dashboard).selected_profile_label(&dashboard),
        "Auto (Anthropic)"
    );
    ready_key(&mut dashboard, key(KeyCode::Char(' ')));
    assert_eq!(new_wizard(&dashboard).step, WizardStep::Profile);
    let expanded = draw_lines(&mut dashboard, &mut terminal);
    assert!(expanded.iter().any(|line| line.contains("▾ ANTHROPIC")));
    assert!(has_expanded_claude(&expanded));

    // Space collapses ANTHROPIC; Right expands it and a second Right enters its
    // first profile; Left collapses back to the provider row.
    ready_key(&mut dashboard, key(KeyCode::Char(' ')));
    assert!(!has_expanded_claude(&draw_lines(
        &mut dashboard,
        &mut terminal
    )));
    ready_key(&mut dashboard, key(KeyCode::Right));
    assert!(has_expanded_claude(&draw_lines(
        &mut dashboard,
        &mut terminal
    )));
    ready_key(&mut dashboard, key(KeyCode::Right));
    assert!(new_wizard(&dashboard).profile_advance_enabled(&dashboard));
    assert_eq!(new_wizard(&dashboard).selected_provider(&dashboard), None);
    assert_eq!(
        new_wizard(&dashboard).profile,
        ProfileChoice::Profile("claude-1".into())
    );
    ready_key(&mut dashboard, key(KeyCode::Left));
    assert_eq!(
        new_wizard(&dashboard).selected_provider(&dashboard),
        Some(mj_core::config::QuotaProvider::Anthropic)
    );
    assert!(!has_expanded_claude(&draw_lines(
        &mut dashboard,
        &mut terminal
    )));

    // Clicking the arrow on a collapsed provider expands it; clicking the
    // provider name selects it without collapsing, and Enter asks the daemon
    // to resolve it before the next page loads the chosen profile's settings.
    click_project_text(&mut dashboard, &mut terminal, "▸ OPENAI");
    assert!(has_expanded_codex(&draw_lines(
        &mut dashboard,
        &mut terminal
    )));
    click_project_text(&mut dashboard, &mut terminal, "OPENAI");
    assert!(has_expanded_codex(&draw_lines(
        &mut dashboard,
        &mut terminal
    )));
    assert_eq!(
        new_wizard(&dashboard).selected_provider(&dashboard),
        Some(mj_core::config::QuotaProvider::OpenAI)
    );
    let DashboardAction::SelectProviderProfile {
        request,
        generation,
    } = ready_key(&mut dashboard, key(KeyCode::Enter))
    else {
        panic!("provider selection must resolve before advancing")
    };
    assert_eq!(request.provider, mj_core::config::QuotaProvider::OpenAI);
    assert_eq!(new_wizard(&dashboard).step, WizardStep::Profile);
    assert!(!new_wizard(&dashboard).profile_advance_enabled(&dashboard));
    dashboard.apply_provider_profile_selection(generation, Ok("codex-1".into()));
    assert_eq!(new_wizard(&dashboard).step, WizardStep::Target);
    assert_eq!(new_wizard(&dashboard).selected_provider(&dashboard), None);
    assert_eq!(new_wizard(&dashboard).subagents.selected(), remembered);
    // Refreshing the profile list must not substitute an earlier profile at
    // the old index after the daemon resolved the launch identity.
    let mut refreshed = (*dashboard.config).clone();
    refreshed.profiles.insert(
        "codex-0".into(),
        HarnessProfile::new(HarnessKind::Codex, PathBuf::from("/profiles/codex-0")),
    );
    dashboard.set_config(refreshed);
    dashboard.take_subagent_discovery();
    assert_eq!(new_wizard(&dashboard).subagents.selected(), remembered);
    assert!(!new_wizard(&dashboard).subagents.oracle);
    let action = dashboard.create_session_action_without_closing(new_wizard(&dashboard));
    assert!(matches!(
        action,
        DashboardAction::CreateSession {
            ref profile_id,
            provider: Some(mj_core::config::QuotaProvider::OpenAI),
            subagents: None,
            oracle: None,
            ..
        } if profile_id == "codex-1"
    ));
}

/// Opens the wizard, has the daemon "resolve" `provider` to `profile_id`, and
/// leaves the draft on the target page with that provider's pick.
fn resolve_provider_to_target_page(
    dashboard: &mut DashboardState,
    provider: mj_core::config::QuotaProvider,
    profile_id: &str,
) {
    ready_open_new_wizard(dashboard);
    let Mode::New(mut wizard) = std::mem::replace(&mut dashboard.mode, Mode::Dashboard) else {
        panic!("new");
    };
    wizard.step = WizardStep::Profile;
    wizard.focused_provider = Some(provider);
    wizard.profile_selection_request = None;
    let DashboardAction::SelectProviderProfile { generation, .. } =
        dashboard.advance_new_wizard(wizard)
    else {
        panic!("select");
    };
    dashboard.apply_provider_profile_selection(generation, Ok(profile_id.into()));
    assert_eq!(new_wizard(dashboard).step, WizardStep::Target);
}

/// Asks the daemon to check the target page's profile and target.
fn request_target_page_check(dashboard: &mut DashboardState) -> (u64, String) {
    let Mode::New(wizard) = std::mem::replace(&mut dashboard.mode, Mode::Dashboard) else {
        panic!("new");
    };
    let DashboardAction::SelectProviderProfile {
        request,
        generation,
    } = dashboard.advance_new_wizard(wizard)
    else {
        panic!("target check");
    };
    (generation, request.target_template_id.unwrap())
}

#[test]
fn a_config_reload_keeps_the_resolved_profile_highlighted_when_profiles_are_inserted_before_it() {
    use mj_core::config::QuotaProvider;
    let mut dashboard = dashboard_with_session(stopped_session());
    resolve_provider_to_target_page(&mut dashboard, QuotaProvider::Anthropic, "claude-1");
    let mut reloaded = (*dashboard.config).clone();
    for id in ["aaa-claude", "aab-claude"] {
        reloaded.profiles.insert(
            id.into(),
            HarnessProfile::new(HarnessKind::Claude, PathBuf::from("/profiles").join(id)),
        );
    }
    dashboard.set_config(reloaded);
    assert_eq!(new_wizard(&dashboard).step, WizardStep::Target);
    press_back(&mut dashboard);
    assert_eq!(new_wizard(&dashboard).step, WizardStep::Profile);
    let Mode::New(wizard) = &mut dashboard.mode else {
        panic!("new");
    };
    wizard.expanded_providers.insert(QuotaProvider::Anthropic);
    let wizard = new_wizard(&dashboard);
    let items =
        new_wizard_profile_items(&dashboard, &wizard.effective_expanded_providers(&dashboard));
    let Some(ProfilePickerItem::Profile { id }) =
        items.get(WizardDraft::profile_list_selected(wizard, &dashboard))
    else {
        panic!("a profile row is highlighted");
    };
    assert_eq!(id, "claude-1");
}

#[test]
fn a_provider_reply_asked_before_a_config_reload_never_advances_the_page() {
    use mj_core::config::QuotaProvider;
    // The reload removes the chosen target: the stale reply is dropped, the
    // question is not asked again for a target nobody chose, and the draft
    // stays on the target page showing the target that replaced it.
    let mut dashboard = DashboardState::new(
        standard_local_targets_config(),
        State::default(),
        BTreeMap::new(),
    );
    ready_open_new_wizard(&mut dashboard);
    answer_target_checks(&mut dashboard, &[]);
    resolve_provider_to_target_page(&mut dashboard, QuotaProvider::Anthropic, "claude-1");
    let chosen = new_wizard(&dashboard).target.clone();
    let (stale, asked_target) = request_target_page_check(&mut dashboard);
    assert_eq!(asked_target, chosen);
    let mut reloaded = (*dashboard.config).clone();
    reloaded.targets.remove(&chosen);
    dashboard.set_config(reloaded);
    assert_ne!(new_wizard(&dashboard).target, chosen);
    assert_eq!(new_wizard(&dashboard).step, WizardStep::Target);
    assert_eq!(
        dashboard.apply_provider_profile_selection(stale, Ok("claude-1".into())),
        DashboardAction::None
    );
    assert_eq!(new_wizard(&dashboard).step, WizardStep::Target);
    assert_eq!(dashboard.take_prerequisite_check(), None);
    assert_eq!(new_wizard(&dashboard).profile_selection_request, None);

    // An unrelated reload leaves the question as it was: the old reply is
    // dropped and the same question is asked under the new generation.
    let (stale, target) = request_target_page_check(&mut dashboard);
    let mut reloaded = (*dashboard.config).clone();
    reloaded.profiles.insert(
        "aaa-claude".into(),
        HarnessProfile::new(HarnessKind::Claude, PathBuf::from("/profiles/aaa-claude")),
    );
    dashboard.set_config(reloaded);
    assert_eq!(
        dashboard.apply_provider_profile_selection(stale, Ok("claude-1".into())),
        DashboardAction::None
    );
    assert_eq!(new_wizard(&dashboard).step, WizardStep::Target);
    let Some(DashboardAction::SelectProviderProfile {
        request,
        generation,
    }) = dashboard.take_prerequisite_check()
    else {
        panic!("the unchanged question is asked again");
    };
    assert_ne!(generation, stale);
    assert_eq!(request.target_template_id.as_deref(), Some(target.as_str()));
    assert_eq!(request.profile_id.as_deref(), Some("claude-1"));
    // The fresh reply is the one that counts (the target's sizing keeps the
    // page open here, but the request is consumed).
    dashboard.apply_provider_profile_selection(generation, Ok("claude-1".into()));
    assert_eq!(new_wizard(&dashboard).profile_selection_request, None);
    assert!(
        !dashboard
            .notice()
            .is_some_and(|notice| notice.contains("Could not select")),
        "{:?}",
        dashboard.notice()
    );
}

#[test]
fn a_target_removed_while_the_review_is_skipped_returns_the_draft_to_its_step_or_closes_it() {
    let launching = |config: mj_core::config::Config| {
        let mut dashboard = DashboardState::new(config, State::default(), BTreeMap::new());
        ready_open_new_wizard(&mut dashboard);
        answer_target_checks(&mut dashboard, &[]);
        let Mode::New(wizard) = &mut dashboard.mode else {
            panic!("new");
        };
        // The review was skipped: creation is submitted by closing the
        // wizard, so a draft in `Launching` has not been accepted yet.
        wizard.step = WizardStep::Launching;
        wizard.remote_preflight_in_flight = true;
        dashboard.invalidate_session_preflight();
        dashboard
    };

    // One target of several goes: the draft returns to the target page
    // showing the replacement, and the check that described the old target
    // is cancelled.
    let mut dashboard = launching(standard_local_targets_config());
    let chosen = new_wizard(&dashboard).target.clone();
    let generation = dashboard.session_preflight_generation();
    let mut reloaded = (*dashboard.config).clone();
    reloaded.targets.remove(&chosen);
    dashboard.set_config(reloaded);
    let wizard = new_wizard(&dashboard);
    assert_eq!(wizard.step, WizardStep::Target);
    assert_ne!(wizard.target, chosen);
    assert!(!wizard.remote_preflight_in_flight);
    assert_ne!(dashboard.session_preflight_generation(), generation);
    assert!(
        dashboard
            .notice()
            .is_some_and(|notice| notice.contains(&format!("{chosen} is no longer available"))),
        "{:?}",
        dashboard.notice()
    );
    dashboard.take_prerequisite_check();
    drawn(&mut dashboard, 140, 40);

    // The last target goes: the wizard closes with the reason.
    let mut dashboard = launching(standard_local_targets_config());
    let mut reloaded = (*dashboard.config).clone();
    reloaded.targets.clear();
    dashboard.set_config(reloaded);
    assert!(matches!(dashboard.mode, Mode::Dashboard));
    assert!(dashboard.notice().is_some());
    dashboard.take_prerequisite_check();
    drawn(&mut dashboard, 140, 40);
}

#[test]
fn a_draft_whose_target_vanished_without_a_reconcile_never_panics_in_launching() {
    // Nothing reconciled this draft, as when a submitted launch outlives its
    // configuration: the screens that read the target must tolerate its
    // absence.
    let mut dashboard = DashboardState::new(
        standard_local_targets_config(),
        State::default(),
        BTreeMap::new(),
    );
    ready_open_new_wizard(&mut dashboard);
    answer_target_checks(&mut dashboard, &[]);
    let Mode::New(wizard) = &mut dashboard.mode else {
        panic!("new");
    };
    wizard.target = "removed".into();
    for step in [
        WizardStep::Launching,
        WizardStep::Review,
        WizardStep::ProjectDirectory,
    ] {
        let Mode::New(wizard) = &mut dashboard.mode else {
            panic!("new");
        };
        wizard.step = step;
        drawn(&mut dashboard, 140, 40);
        dashboard.take_prerequisite_check();
        let wizard = new_wizard(&dashboard);
        dashboard.create_session_action_without_closing(wizard);
    }
}

#[test]
fn a_reply_settles_its_request_even_when_the_provider_group_has_gone() {
    use mj_core::config::QuotaProvider;
    let mut dashboard = dashboard_with_session(stopped_session());
    ready_open_new_wizard(&mut dashboard);
    let Mode::New(mut wizard) = std::mem::replace(&mut dashboard.mode, Mode::Dashboard) else {
        panic!("new");
    };
    wizard.step = WizardStep::Profile;
    wizard.focused_provider = Some(QuotaProvider::Anthropic);
    wizard.profile_selection_request = None;
    let DashboardAction::SelectProviderProfile { generation, .. } =
        dashboard.advance_new_wizard(wizard)
    else {
        panic!("select");
    };
    // Discovery removes the focused group while the daemon is still working.
    let Mode::New(wizard) = &mut dashboard.mode else {
        panic!("new");
    };
    wizard.focused_provider = None;
    assert!(!new_wizard(&dashboard).profile_advance_enabled(&dashboard));
    assert_eq!(
        dashboard.apply_provider_profile_selection(generation, Ok("claude-1".into())),
        DashboardAction::None
    );
    let wizard = new_wizard(&dashboard);
    assert_eq!(wizard.step, WizardStep::Profile);
    assert_eq!(wizard.profile_selection_request, None);
    assert!(wizard.profile_advance_enabled(&dashboard));
}

#[test]
fn a_profile_that_changes_provider_between_pages_is_rechecked_against_current_membership() {
    use mj_core::config::QuotaProvider;
    let mut dashboard = dashboard_with_session(stopped_session());
    resolve_provider_to_target_page(&mut dashboard, QuotaProvider::Anthropic, "claude-1");
    let (stale, _) = request_target_page_check(&mut dashboard);
    let mut reloaded = (*dashboard.config).clone();
    reloaded.profiles.get_mut("claude-1").unwrap().kind = HarnessKind::Codex;
    dashboard.set_config(reloaded);
    let wizard = new_wizard(&dashboard);
    assert_eq!(wizard.step, WizardStep::Profile);
    assert_eq!(wizard.resolved_profile, None);
    assert_eq!(
        dashboard.apply_provider_profile_selection(stale, Ok("claude-1".into())),
        DashboardAction::None
    );
    assert_eq!(new_wizard(&dashboard).step, WizardStep::Profile);
    assert_eq!(dashboard.take_prerequisite_check(), None);
    assert!(
        dashboard
            .notice()
            .is_some_and(|notice| notice.contains("claude-1")),
        "{:?}",
        dashboard.notice()
    );
}

#[test]
fn new_session_profile_step_ignores_replaced_provider_requests_and_retries_failures() {
    use mj_core::config::QuotaProvider;
    use mj_core::subagent::SubagentPolicy;

    let mut dashboard = dashboard_with_session(stopped_session());
    dashboard
        .state
        .last_subagent_policies
        .insert("claude-1".into(), SubagentPolicy::None);
    ready_open_new_wizard(&mut dashboard);
    let request = |dashboard: &mut DashboardState, provider| {
        let Mode::New(mut wizard) = std::mem::replace(&mut dashboard.mode, Mode::Dashboard) else {
            panic!("new");
        };
        wizard.step = WizardStep::Profile;
        wizard.focused_provider = Some(provider);
        wizard.profile_selection_request = None;
        let DashboardAction::SelectProviderProfile { generation, .. } =
            dashboard.advance_new_wizard(wizard)
        else {
            panic!("select");
        };
        generation
    };
    let old = request(&mut dashboard, QuotaProvider::OpenAI);
    let current = request(&mut dashboard, QuotaProvider::Anthropic);
    dashboard.apply_provider_profile_selection(old, Ok("codex-1".into()));
    assert_eq!(
        new_wizard(&dashboard)
            .profile_selection_request
            .as_ref()
            .map(|selection| selection.generation),
        Some(current)
    );
    dashboard.apply_provider_profile_selection(current, Err("quota unavailable".into()));
    assert_eq!(new_wizard(&dashboard).step, WizardStep::Profile);
    assert!(new_wizard(&dashboard).profile_advance_enabled(&dashboard));
    assert!(dashboard.notice().unwrap().contains("quota unavailable"));

    let current = request(&mut dashboard, QuotaProvider::Anthropic);
    dashboard.apply_provider_profile_selection(current, Ok("claude-1".into()));
    assert_eq!(new_wizard(&dashboard).step, WizardStep::Target);
    assert_eq!(
        new_wizard(&dashboard).subagents.selected(),
        SubagentPolicy::None
    );
    // Target selection is another daemon decision. A replacement profile's
    // saved policy must reach the review before Create can use it.
    dashboard
        .state
        .last_subagent_policies
        .insert("codex-1".into(), SubagentPolicy::Native);
    let Mode::New(wizard) = std::mem::replace(&mut dashboard.mode, Mode::Dashboard) else {
        panic!("new");
    };
    let DashboardAction::SelectProviderProfile {
        request: check,
        generation,
    } = dashboard.advance_new_wizard(wizard)
    else {
        panic!("target check");
    };
    assert_eq!(check.profile_id.as_deref(), Some("claude-1"));
    assert!(check.target_template_id.is_some());
    let Mode::New(wizard) = &mut dashboard.mode else {
        panic!("new");
    };
    wizard.set_step(WizardStep::Profile);
    dashboard.apply_provider_profile_selection(generation, Ok("codex-1".into()));
    assert_eq!(new_wizard(&dashboard).step, WizardStep::Profile);
    let Mode::New(mut wizard) = std::mem::replace(&mut dashboard.mode, Mode::Dashboard) else {
        panic!("new");
    };
    wizard.set_step(WizardStep::Target);
    let DashboardAction::SelectProviderProfile { generation, .. } =
        dashboard.advance_new_wizard(wizard)
    else {
        panic!("target check");
    };
    dashboard.apply_provider_profile_selection(generation, Ok("codex-1".into()));
    assert_eq!(
        new_wizard(&dashboard).subagents.selected(),
        SubagentPolicy::Native
    );
    assert_ne!(new_wizard(&dashboard).step, WizardStep::Target);

    let cancelled = request(&mut dashboard, QuotaProvider::OpenAI);
    dashboard.cancel_modal();
    ready_open_new_wizard(&mut dashboard);
    dashboard.apply_provider_profile_selection(cancelled, Ok("codex-1".into()));
    assert_eq!(new_wizard(&dashboard).step, WizardStep::Profile);
    assert_eq!(new_wizard(&dashboard).profile_selection_request, None);

    let old = request(&mut dashboard, QuotaProvider::OpenAI);
    let first = dashboard.new_wizard_choice_at(0).unwrap();
    let Mode::New(wizard) = &mut dashboard.mode else {
        panic!("new");
    };
    wizard.set_profile_choice(first);
    dashboard.apply_provider_profile_selection(old, Ok("codex-1".into()));
    assert_eq!(new_wizard(&dashboard).step, WizardStep::Profile);
}

#[test]
fn new_session_profile_step_reconciles_when_provider_discovery_completes() {
    let mut dashboard = dashboard_with_session(running_session());
    ready_open_new_wizard(&mut dashboard);
    // Simulate having opened while Codex provider discovery was still resolving:
    // only the temporary "(resolving)" group is in expanded_providers, while
    // discovery has now settled to OpenAI.
    let resolving = mj_core::config::QuotaProvider::Other("Codex (resolving)".into());
    if let Mode::New(wizard) = &mut dashboard.mode {
        wizard.expanded_providers.clear();
        wizard.expanded_providers.insert(resolving.clone());
        wizard.focused_provider = None;
    }
    let mut terminal = Terminal::new(TestBackend::new(120, 30)).unwrap();
    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .unwrap();
    let rendered = buffer_lines(terminal.backend().buffer()).join("\n");
    assert!(rendered.contains("▾ OPENAI"), "{rendered}");
    assert!(rendered.contains("codex-1"), "{rendered}");
    assert!(new_wizard(&dashboard).profile_advance_enabled(&dashboard));

    // An expanded resolving group also stays open when a different provider's
    // profile is selected; discovery must reconcile every expanded group.
    let original_profile = new_wizard(&dashboard).profile.clone();
    if let Mode::New(wizard) = &mut dashboard.mode {
        wizard.set_profile_choice(ProfileChoice::Profile("claude-1".into()));
    }
    let rendered = drawn(&mut dashboard, 120, 30).join("\n");
    assert!(rendered.contains("▾ OPENAI"), "{rendered}");
    if let Mode::New(wizard) = &mut dashboard.mode {
        wizard.set_profile_choice(original_profile);
    }

    // A stale focused "(resolving)" header clears back to the selected profile
    // instead of leaving Next disabled or swallowing Enter.
    if let Mode::New(wizard) = &mut dashboard.mode {
        wizard.focused_provider = Some(resolving);
        wizard.expanded_providers.clear();
    }
    let rendered = drawn(&mut dashboard, 120, 30).join("\n");
    assert!(rendered.contains("▸ OPENAI"), "{rendered}");
    assert!(
        new_wizard(&dashboard)
            .effective_expanded_providers(&dashboard)
            .is_empty()
    );
    assert_eq!(
        new_wizard(&dashboard)
            .selected_profile_id(&dashboard)
            .as_deref(),
        Some("codex-1")
    );
    assert!(new_wizard(&dashboard).profile_advance_enabled(&dashboard));
    ready_key(&mut dashboard, key(KeyCode::Enter));
    assert_eq!(new_wizard(&dashboard).step, WizardStep::Target);
}

/// The profile step reports quota as two percentages remaining, one per
/// window, in their own columns and with no reset countdown.
fn new_session_profile_step_shows_weekly_and_five_hour_percentages() {
    let mut dashboard = dashboard_with_session(running_session());
    dashboard.quotas = BTreeMap::from([(
        "claude-1".to_string(),
        ProfileQuota {
            account_identity_hash: None,

            paid_credits: None,
            monthly_price_usd: None,
            banked_resets: None,
            profile_id: "claude-1".into(),
            harness: HarnessKind::Claude,
            windows: vec![
                QuotaWindow {
                    label: "Week".into(),
                    remaining_percent: Some(63),
                    duration_seconds: None,
                    model_scope: None,
                    used: None,
                    limit: None,
                    resets: Some("09:00 Aug 20".into()),
                    resets_at_epoch_seconds: Some(604_800),
                },
                QuotaWindow {
                    label: "5H".into(),
                    remaining_percent: Some(40),
                    duration_seconds: None,
                    model_scope: None,
                    used: None,
                    limit: None,
                    resets: Some("14:00 Aug 13".into()),
                    resets_at_epoch_seconds: Some(14_400),
                },
            ],
            extra: None,
            error: None,
            refreshed_at_epoch_seconds: 0,
            rate_limited_until_epoch_seconds: None,
            next_check_at_epoch_seconds: None,
        },
    )]);
    dashboard.begin_new();
    // running_session() opens on the collapsed OPENAI header; move up to ANTHROPIC and
    // expand it so claude-1's quota columns are shown.
    ready_key(&mut dashboard, key(KeyCode::Up));
    ready_key(&mut dashboard, key(KeyCode::Right));
    let lines = captured_drawn(&mut dashboard, 120, 30);

    let heading_index = lines
        .iter()
        .position(|line| line.contains("PROFILE"))
        .unwrap_or_else(|| panic!("missing profile heading in {lines:?}"));
    let headings = &lines[heading_index];
    assert!(lines[heading_index + 1].contains("▾ ANTHROPIC"));
    let claude = &lines[heading_index + 2];
    assert!(claude.contains("claude-1"), "{claude:?}");

    assert_eq!(
        cell_column(claude, "63%"),
        cell_column(headings, "WEEKLY"),
        "{claude:?}"
    );
    assert_eq!(
        cell_column(claude, "40%"),
        cell_column(headings, "5H"),
        "{claude:?}"
    );
    assert!(!claude.contains("09:00 Aug 20"), "{claude:?}");
    assert!(!claude.contains("resets"), "{claude:?}");
}

#[test]
fn raw_localhost_uses_local_project_history() {
    let mut config = config();
    config.profiles = BTreeMap::from([(
        "kimi".into(),
        HarnessProfile {
            ..mj_core::config::HarnessProfile::new(
                HarnessKind::Kimi,
                PathBuf::from("/profiles/kimi"),
            )
        },
    )]);
    config.targets = BTreeMap::from([("localhost".into(), TargetTemplate::LocalBare)]);
    let mut state = State::default();
    state.remember_project_directory("local", std::path::Path::new("/home/me/project"));
    let mut dashboard = DashboardState::new(config, state, BTreeMap::new());

    ready_open_new_wizard(&mut dashboard);
    let mut terminal = Terminal::new(TestBackend::new(140, 28)).unwrap();
    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .unwrap();
    // Both single-choice selectors were skipped when the wizard opened.
    let Mode::New(wizard) = &dashboard.mode else {
        panic!("expected local project directory step")
    };
    assert_eq!(wizard.project_directory, "/home/me/project");
    assert_eq!(
        ready_key(&mut dashboard, key(KeyCode::Enter)),
        DashboardAction::ValidateProjectDirectory {
            target_template_id: "localhost".into(),
            directory: "/home/me/project".into(),
        }
    );
    dashboard.apply_resolved_project_directory(
        &dashboard.path_input_context(),
        "/home/me/project",
        Ok((
            PathBuf::from("/home/me/project"),
            mj_core::state::ManagedWorktreeOptions {
                available: true,
                default_create: true,
            },
            false,
        )),
    );
    assert_eq!(
        dashboard.take_prerequisite_check().unwrap(),
        DashboardAction::CreateSession {
            oracle: None,
            oracle_choice: None,
            remember_container_size: false,
            subagents: None,
            review: None,
            create_managed_worktree: Some(true),
            workspace_id: mj_core::workspace::DEFAULT_WORKSPACE_ID.into(),
            profile_id: "kimi".into(),
            provider: None,
            bundle_id: raw_project_context_id("/home/me/project"),
            project_directory: Some("/home/me/project".into()),
            target_template_id: "localhost".into(),
            additional_mounts: Vec::new(),
            resource_allocation: None,
            carried: Default::default(),
        }
    );
}

/// Walk the new-session wizard as far as an open mount editor with the
/// source already typed and the destination filled in.
fn dashboard_at_mount_editor(source: &str) -> DashboardState {
    let mut dashboard = DashboardState::new(config(), State::default(), BTreeMap::new());
    dashboard.quota_providers.settle();
    ready_open_new_wizard(&mut dashboard);
    // Move to the collapsed OPENAI provider, expand it, select codex-1, and advance.
    ready_key(&mut dashboard, key(KeyCode::Down));
    ready_key(&mut dashboard, key(KeyCode::Right));
    ready_key(&mut dashboard, key(KeyCode::Down));
    ready_key(&mut dashboard, key(KeyCode::Enter));
    ready_key(&mut dashboard, key(KeyCode::Enter));
    ready_key(&mut dashboard, key(KeyCode::Enter));
    ready_key(&mut dashboard, key(KeyCode::BackTab));
    ready_key(&mut dashboard, key(KeyCode::Enter));
    for character in source.chars() {
        ready_key(&mut dashboard, key(KeyCode::Char(character)));
    }
    // Enter on the source fills the default destination and moves on.
    ready_key(&mut dashboard, key(KeyCode::Enter));
    dashboard
}

fn new_wizard_focus(dashboard: &DashboardState) -> Option<WizardControl> {
    let Mode::New(wizard) = &dashboard.mode else {
        panic!("expected new wizard")
    };
    wizard.form.borrow().focused()
}

fn wizard_mounts(dashboard: &DashboardState) -> &MountWizard {
    let Mode::New(wizard) = &dashboard.mode else {
        panic!("expected the new-session wizard");
    };
    &wizard.mounts
}

/// Open the focused access combobox, move down `steps` choices, and accept.
fn choose_mount_access(dashboard: &mut DashboardState, steps: usize) {
    ready_key(dashboard, key(KeyCode::Enter));
    assert!(
        wizard_mounts(dashboard)
            .access_combo
            .is_open(WizardControl::MountAccess)
    );
    for _ in 0..steps {
        ready_key(dashboard, key(KeyCode::Down));
    }
    ready_key(dashboard, key(KeyCode::Enter));
    assert!(wizard_mounts(dashboard).access_combo.open_id().is_none());
}

#[test]
fn a_source_that_cannot_hold_the_overlay_skips_copy_on_write() {
    let mut dashboard = dashboard_at_mount_editor("/nfs/share");

    // Choose copy-on-write before the host reports the filesystem.
    ready_key(&mut dashboard, key(KeyCode::Tab));
    choose_mount_access(&mut dashboard, 1);
    assert_eq!(wizard_mounts(&dashboard).access, MountAccess::Cow);
    for _ in 0..3 {
        ready_key(&mut dashboard, key(KeyCode::Tab));
    }
    ready_key(&mut dashboard, key(KeyCode::Enter));
    dashboard
        .apply_mount_source_validation("/nfs/share", Ok(Some("nfs (network filesystem)".into())));
    assert_eq!(
        wizard_mounts(&dashboard).mounts,
        vec![AdditionalMount {
            source: "/nfs/share".into(),
            destination: "/mnt/share".into(),
            access: MountAccess::Ro,
        }]
    );

    // Reopen the entry: read-only and read-write remain, copy-on-write does not.
    ready_key(&mut dashboard, key(KeyCode::Enter));
    assert_eq!(wizard_mounts(&dashboard).access, MountAccess::Ro);
    assert_eq!(
        wizard_mounts(&dashboard).overlay_unavailable(),
        Some("nfs (network filesystem)")
    );
    ready_key(&mut dashboard, key(KeyCode::Enter));
    ready_key(&mut dashboard, key(KeyCode::Tab));
    assert_eq!(
        new_wizard_focus(&dashboard),
        Some(WizardControl::MountAccess)
    );
    assert_eq!(
        wizard_mounts(&dashboard).access_choices(),
        vec![MountAccess::Ro, MountAccess::Rw]
    );
    choose_mount_access(&mut dashboard, 1);
    assert_eq!(wizard_mounts(&dashboard).access, MountAccess::Rw);

    // The open list offers only the two usable modes.
    ready_key(&mut dashboard, key(KeyCode::Enter));
    let mut terminal = Terminal::new(TestBackend::new(120, 30)).expect("terminal");
    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .expect("draw the mount editor");
    let rendered = terminal
        .backend()
        .buffer()
        .content()
        .iter()
        .map(|cell| cell.symbol())
        .collect::<String>();
    assert!(rendered.contains("rw · writes reach the host directory"));
    assert!(rendered.contains("ro · read-only"));
    assert!(rendered.contains("nfs (network filesystem)"));
    assert!(!rendered.contains("cow ·"));

    // Escape closes only the list; the changed mode is an unsaved edit, so
    // leaving the editor then asks before discarding it.
    ready_key(&mut dashboard, key(KeyCode::Esc));
    assert!(wizard_mounts(&dashboard).access_combo.open_id().is_none());
    assert!(matches!(&dashboard.mode, Mode::New(wizard) if wizard.step == WizardStep::Mounts));
    ready_key(&mut dashboard, key(KeyCode::Esc));
    assert!(dashboard.dialog_confirmation_open());
}

// Hard-won: 6c5ea1b36: default destinations were joined with `\` on Windows (`/mnt\cache`).
#[test]
fn recent_mount_entry_uses_add_validation_and_returns_to_review() {
    let mut dashboard = dashboard_at_mount_editor("");
    let mut terminal = Terminal::new(TestBackend::new(120, 30)).expect("terminal");
    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .expect("render empty history");
    assert!(
        !buffer_lines(terminal.backend().buffer())
            .join("\n")
            .contains("Recent on this host:")
    );
    let Mode::New(wizard) = &mut dashboard.mode else {
        panic!("new wizard")
    };
    wizard.mounts.history = vec!["/opt/cache".into()];
    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .expect("render");
    let Mode::New(wizard) = &mut dashboard.mode else {
        panic!("new wizard")
    };
    wizard.form.get_mut().focus(WizardControl::MountHistory);
    assert!(matches!(
        ready_key(&mut dashboard, key(KeyCode::Enter)),
        DashboardAction::ValidateMountSource { .. }
    ));
    assert_eq!(wizard_mounts(&dashboard).source, "/opt/cache");
    assert_eq!(wizard_mounts(&dashboard).destination, "/mnt/cache");
    dashboard.apply_mount_source_validation("/opt/cache", Ok(None));
    assert!(matches!(&dashboard.mode, Mode::New(wizard) if wizard.step == WizardStep::Review));
}

#[test]
fn recent_mount_list_filters_attached_sources_and_scrolls() {
    let mut mounts = MountWizard::new(
        (0..8)
            .map(|n| PathBuf::from(format!("/opt/recent-{n}")))
            .collect(),
    );
    mounts.mounts.push(AdditionalMount {
        source: "/opt/recent-0".into(),
        destination: "/mnt/recent-0".into(),
        access: MountAccess::Ro,
    });
    assert_eq!(mounts.available_history().len(), 7);
    assert_eq!(
        mounts.available_history()[0],
        &PathBuf::from("/opt/recent-1")
    );
    mounts.editing_mount = Some(0);
    assert_eq!(mounts.available_history().len(), 8);

    let mut dashboard = dashboard_at_mount_editor("");
    let Mode::New(wizard) = &mut dashboard.mode else {
        panic!("new wizard")
    };
    wizard.mounts.history = mounts.history;
    let mut terminal = Terminal::new(TestBackend::new(120, 30)).expect("terminal");
    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .expect("render");
    let Mode::New(wizard) = &mut dashboard.mode else {
        panic!("new wizard")
    };
    wizard.form.get_mut().focus(WizardControl::MountHistory);
    for _ in 0..7 {
        ready_key(&mut dashboard, key(KeyCode::Down));
    }
    assert_eq!(wizard_mounts(&dashboard).history_selection, 7);
    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .expect("render scrolled");
    let lines = buffer_lines(terminal.backend().buffer());
    capture_render(120, 30, &lines);
    let rendered = lines.join("\n");
    assert!(rendered.contains("/opt/recent-7"));
    let mut small = Terminal::new(TestBackend::new(60, 22)).expect("small terminal");
    small
        .draw(|frame| render(frame, &mut dashboard))
        .expect("render small dialog");
    let small_render = buffer_lines(small.backend().buffer()).join("\n");
    assert!(small_render.contains("/opt/recent-7"), "{small_render}");
}

#[test]
fn recent_mount_single_click_selects_and_double_click_validates() {
    let mut dashboard = dashboard_at_mount_editor("");
    let Mode::New(wizard) = &mut dashboard.mode else {
        panic!("new wizard")
    };
    wizard.mounts.history = vec!["/opt/cache".into()];
    let mut terminal = Terminal::new(TestBackend::new(120, 30)).expect("terminal");
    assert_eq!(
        click_project_text(&mut dashboard, &mut terminal, "/opt/cache"),
        DashboardAction::None
    );
    assert!(wizard_mounts(&dashboard).source.is_empty());
    assert!(matches!(
        click_project_text(&mut dashboard, &mut terminal, "/opt/cache"),
        DashboardAction::ValidateMountSource { .. }
    ));
}

#[test]
fn recent_mount_entry_works_in_move_wizard() {
    let mut dashboard = dashboard_with_session(stopped_session());
    dashboard.begin_resume_for("session-1");
    let Mode::Resume(wizard) = &mut dashboard.mode else {
        panic!("resume wizard")
    };
    wizard.step = WizardStep::Mounts;
    wizard.mounts.history = vec!["/opt/cache".into()];
    let mut terminal = Terminal::new(TestBackend::new(120, 30)).expect("terminal");
    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .expect("render");
    let Mode::Resume(wizard) = &mut dashboard.mode else {
        panic!("resume wizard")
    };
    wizard.form.get_mut().focus(WizardControl::MountHistory);
    assert!(matches!(
        ready_key(&mut dashboard, key(KeyCode::Enter)),
        DashboardAction::ValidateMountSource { .. }
    ));
    dashboard.apply_mount_source_validation("/opt/cache", Ok(None));
    assert!(matches!(&dashboard.mode, Mode::Resume(wizard) if wizard.step == WizardStep::Review));
}

#[test]
fn failed_submit_preflight_reopens_the_invalid_mount() {
    let mut dashboard = dashboard_at_mount_editor("/opt/cache");
    ready_key(&mut dashboard, key(KeyCode::Enter));
    dashboard.apply_mount_source_validation("/opt/cache", Ok(None));
    assert!(matches!(
        dashboard.take_prerequisite_check(),
        Some(DashboardAction::ValidateSessionMounts { .. })
    ));

    dashboard.apply_session_mount_preflight_failure(
        "/opt/cache",
        "source path /opt/cache does not exist or is not a directory".into(),
    );

    let Mode::New(wizard) = &dashboard.mode else {
        panic!("preflight failure should keep the new-session dialog open");
    };
    assert_eq!(wizard.step, WizardStep::Mounts);
    assert_eq!(wizard.mounts.source, "/opt/cache");
    assert_eq!(
        wizard.mounts.error.as_deref(),
        Some("source path /opt/cache does not exist or is not a directory")
    );

    // The failed check is over, so correcting the directory starts a new one
    // instead of leaving the review waiting.
    dashboard.apply_mount_source_validation("/opt/cache", Ok(None));
    assert!(matches!(
        dashboard.take_prerequisite_check(),
        Some(DashboardAction::ValidateSessionMounts { .. })
    ));
}

fn directory_completion_lists_every_candidate_and_selects_with_keys() {
    let mut dashboard = DashboardState::new(config(), State::default(), BTreeMap::new());
    ready_open_new_wizard(&mut dashboard);
    ready_key(&mut dashboard, key(KeyCode::Enter));
    ready_key(&mut dashboard, key(KeyCode::Enter));
    ready_key(&mut dashboard, key(KeyCode::Enter));
    ready_key(&mut dashboard, key(KeyCode::BackTab));
    ready_key(&mut dashboard, key(KeyCode::Enter));
    for character in "/opt/".chars() {
        ready_key(&mut dashboard, key(KeyCode::Char(character)));
    }
    let candidates = (0..12)
        .map(|index| format!("/opt/directory-{index}/"))
        .collect::<Vec<_>>();
    dashboard.apply_path_completions(
        &dashboard.path_input_context(),
        "/opt/",
        PathCompletion {
            candidates: candidates.clone(),
            insert: None,
            truncated: false,
        },
    );

    let Mode::New(wizard) = &dashboard.mode else {
        panic!("expected directory editor");
    };
    // The popup scrolls, so every candidate the host sent is kept.
    assert_eq!(wizard.mounts.source.completions().len(), candidates.len());
    let rendered = captured_drawn(&mut dashboard, 100, 30).join("\n");
    assert!(rendered.contains(" matches "), "{rendered}");
    assert!(rendered.contains("/opt/directory-0/"), "{rendered}");

    ready_key(&mut dashboard, key(KeyCode::Down));
    ready_key(&mut dashboard, key(KeyCode::Enter));
    let Mode::New(wizard) = &dashboard.mode else {
        panic!("expected directory editor");
    };
    assert_eq!(wizard.mounts.source, "/opt/directory-1/");
    assert!(!wizard.mounts.source.is_completing());

    let rendered = captured_drawn(&mut dashboard, 100, 30).join("\n");
    assert!(rendered.contains("Add directory"));
    assert!(rendered.contains("Cancel"));
}

#[test]
fn resume_keeps_the_workspace_where_its_dialog_was_opened() {
    let workspace_a = mj_core::workspace::DEFAULT_WORKSPACE_ID.to_owned();
    let workspace_b = "workspace-b".to_owned();
    let mut dashboard = dashboard_with_session(stopped_session());
    open_resume_wizard(&mut dashboard);
    dashboard.set_active_workspace(Some(workspace_b));

    ready_key(&mut dashboard, key(KeyCode::Enter));
    ready_key(&mut dashboard, key(KeyCode::Enter));
    let DashboardAction::PreflightResumeRepositories { launch } =
        ready_key(&mut dashboard, key(KeyCode::Enter))
    else {
        panic!("resume should retain its captured workspace");
    };
    assert!(matches!(
        launch.as_ref(),
        DashboardAction::ResumeSession { workspace_id, .. }
            if workspace_id == &workspace_a
    ));
}

#[test]
fn resume_refuses_a_target_the_session_cannot_use_and_says_why() {
    let mut dashboard = dashboard_with_session(stopped_session());
    dashboard
        .config
        .targets
        .insert("bare".into(), TargetTemplate::LocalBare);

    open_resume_wizard(&mut dashboard);
    ready_key(&mut dashboard, key(KeyCode::Enter));
    ready_key(&mut dashboard, key(KeyCode::Up));
    assert_eq!(
        nth_key(&dashboard.config.targets, resume_wizard(&dashboard).target),
        "bare"
    );

    assert_eq!(
        ready_key(&mut dashboard, key(KeyCode::Enter)),
        DashboardAction::None
    );

    assert_eq!(resume_wizard(&dashboard).step, WizardStep::Target);
    let notice = dashboard.notices.current().unwrap_or_default();
    assert!(notice.contains("came from GitHub"), "{notice}");
}

fn resume_wizard(dashboard: &DashboardState) -> &ResumeWizard {
    let Mode::Resume(wizard) = &dashboard.mode else {
        panic!("expected resume wizard");
    };
    wizard
}

fn open_move_review(dashboard: &mut DashboardState) -> u64 {
    dashboard.focus_sessions();
    assert_eq!(dashboard.begin_move(), DashboardAction::None);
    assert_eq!(
        ready_key(dashboard, key(KeyCode::Enter)),
        DashboardAction::None,
        "profile selection advances to the move target"
    );
    let DashboardAction::MoveSession {
        preparation_request_id: Some(request_id),
        ..
    } = ready_key(dashboard, key(KeyCode::Enter))
    else {
        panic!("entering move review should request preparation");
    };
    assert!(resume_wizard(dashboard).preparing);
    assert_eq!(resume_wizard(dashboard).step, WizardStep::Review);
    request_id
}

fn move_preparation() -> mj_core::state::MovePreparation {
    mj_core::state::MovePreparation {
        container_upgrade: None,
        destination_checks: Default::default(),
        route_preview: None,
        suspend_preflight: None,
        skip_keep_sizes: Vec::new(),
        in_place: false,
        stops_subagents: true,
        source_unavailable: false,
        source_recovery: None,
        conversion: None,
        selection: mj_core::state::MoveSelection {
            oracle: None,
            oracle_choice: None,
            subagents: None,
            consent: Default::default(),
            skip_keep_paths: Vec::new(),
            session_id: "session-1".into(),
            profile_id: Some("codex-1".into()),
            target_template_id: Some("podman".into()),
            additional_mounts: Some(Vec::new()),
            resource_allocation: None,
            clear_resource_allocation: false,
        },
        sized_by_destination_default: false,
        source_profile_id: "codex-1".into(),
        source_target_template_id: "podman".into(),
        cross_harness: false,
        active: true,
        queued_commands: Vec::new(),
        locked_queue: None,
        fingerprint: "fingerprint".into(),
        operation_id: "move-1".into(),
    }
}

fn raw_conversion_preview() -> mj_core::state::RawConversionPreview {
    mj_core::state::RawConversionPreview {
        checkout: PathBuf::from("/work/repo"),
        destination: PathBuf::from("/workspace/repo"),
        branch: Some("mj/session-1".into()),
        fetch_url: "https://github.com/example/repo.git".into(),
        push_urls: vec!["https://github.com/example/repo.git".into()],
        default_branch: "main".into(),
        unpushed_commits: 2,
        staged_files: 1,
        unstaged_files: 1,
        untracked_files: 3,
        untracked_bytes: 2_621_440,
        host_checkout_retained: true,
        capture_description: None,
    }
}

/// A Move stops the parent's sub-agents as a suspend does. The review counts
/// only the ones still at their task; idle ones have handed back and are not
/// mentioned. An in-place Move that keeps its children says nothing.
// Hard-won: 63ed79ef: Move review counted idle children as needing suspension
#[test]
fn move_review_counts_only_working_subagents() {
    let review_with = |working: bool, stops_subagents: bool| {
        let (mut dashboard, _) = dashboard_with_one_subagent();
        if working {
            crate::test_support::set_working(&mut dashboard, "child-session");
        }
        let request_id = open_move_review(&mut dashboard);
        let mut preparation = move_preparation();
        preparation.in_place = !stops_subagents;
        preparation.stops_subagents = stops_subagents;
        assert!(dashboard.apply_move_preparation(request_id, preparation));
        let mut terminal = Terminal::new(TestBackend::new(200, 44)).expect("terminal");
        terminal
            .draw(|frame| render(frame, &mut dashboard))
            .expect("draw move review");
        let rendered = buffer_lines(terminal.backend().buffer()).join(" ");
        rendered.split_whitespace().collect::<Vec<_>>().join(" ")
    };
    let idle = review_with(false, true);
    assert!(!idle.contains("will be stopped"), "{idle}");
    let working = review_with(true, true);
    assert!(
        working.contains(
            "1 working sub-agent will be stopped; the session is told which when it resumes."
        ),
        "{working}"
    );
    let kept = review_with(true, false);
    assert!(!kept.contains("will be stopped"), "{kept}");
    assert!(
        kept.contains("Only the harness and profile are replaced"),
        "{kept}"
    );
}

/// The resume preflight answers "this moves your checkout" before anything is
/// stopped. Nothing may launch until the person says yes, and cancelling has
/// to leave the wizard exactly where it was.
#[test]
fn a_raw_conversion_resume_launches_only_after_it_is_confirmed() {
    let mut dashboard = dashboard_with_session(stopped_session());
    open_resume_wizard(&mut dashboard);
    let before = dashboard.mode.clone();
    let launch = DashboardAction::ResumeSession {
        workspace_id: mj_core::workspace::DEFAULT_WORKSPACE_ID.to_owned(),
        session_id: "session-1".into(),
        profile_id: "codex-1".into(),
        target_template_id: "podman".into(),
        additional_mounts: Vec::new(),
        resource_allocation: None,
        discard_queue: false,
    };
    let receipt = mj_core::state::ResumeRepositorySourceReceipt {
        session_id: "session-1".into(),
        bundle_id: "hel".into(),
        checkpoint_sha256: "a".repeat(64),
        repositories: Vec::new(),
    };

    dashboard.show_raw_conversion_confirmation(
        launch.clone(),
        receipt.clone(),
        raw_conversion_preview(),
    );
    let mut terminal = Terminal::new(TestBackend::new(200, 44)).expect("terminal");
    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .expect("draw conversion confirmation");
    let rendered = buffer_lines(terminal.backend().buffer()).join(" ");
    let rendered = rendered.split_whitespace().collect::<Vec<_>>().join(" ");
    assert!(
        rendered.contains("2 commits not on https://github.com/example/repo.git travel"),
        "{rendered}"
    );

    // Cancel is focused first and returns to the wizard without launching.
    assert_eq!(
        ready_key(&mut dashboard, key(KeyCode::Enter)),
        DashboardAction::None
    );
    assert_eq!(dashboard.mode, before);

    dashboard.show_raw_conversion_confirmation(
        launch.clone(),
        receipt.clone(),
        raw_conversion_preview(),
    );
    assert_eq!(
        ready_key(&mut dashboard, key(KeyCode::Tab)),
        DashboardAction::None
    );
    let confirmed = ready_key(&mut dashboard, key(KeyCode::Enter));
    assert_eq!(
        confirmed,
        DashboardAction::ConfirmRawConversion {
            launch: Box::new(launch),
            receipt: Box::new(receipt),
        }
    );
}

// Hard-won: 16e952f7: same-harness resumes incorrectly displayed a Lossy warning
#[test]
fn resume_profile_step_marks_cross_harness_profiles_as_lossy() {
    let mut dashboard = dashboard_with_session(stopped_session());
    open_resume_wizard(&mut dashboard);
    let backend = TestBackend::new(120, 24);
    let mut terminal = Terminal::new(backend).expect("terminal");
    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .expect("draw dashboard");
    let rendered = terminal
        .backend()
        .buffer()
        .content()
        .iter()
        .map(|cell| cell.symbol())
        .collect::<String>();

    assert!(rendered.contains("(lossy: text-only transcript)"));
    assert!(rendered.contains("Resume · 1/3"));
    // I1-6: the session's own profile is selected, and a same-harness resume
    // continues the native conversation, so it carries no loss warning.
    assert!(rendered.contains("Same agent: the conversation continues natively."));
    assert!(!rendered.contains("Lossy: text only"));

    let Mode::Resume(wizard) = &dashboard.mode else {
        panic!("resume wizard is open");
    };
    let initial = wizard.profile;
    let session_harness = dashboard.state.sessions[&wizard.session_id].harness_kind;
    let lossy = dashboard
        .resume_wizard_profiles(wizard)
        .iter()
        .position(|(_, harness)| *harness != session_harness)
        .expect("the fixture offers a cross-harness profile");
    let Mode::Resume(wizard) = &mut dashboard.mode else {
        unreachable!()
    };
    wizard.profile = lossy;
    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .expect("draw cross-harness selection");
    let rendered = terminal
        .backend()
        .buffer()
        .content()
        .iter()
        .map(|cell| cell.symbol())
        .collect::<String>();
    assert!(rendered.contains("Lossy: text only; tool calls + reasoning dropped."));
    let Mode::Resume(wizard) = &mut dashboard.mode else {
        unreachable!()
    };
    wizard.profile = initial;

    ready_key(&mut dashboard, key(KeyCode::Enter));
    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .expect("draw resume target step");
    let rendered = terminal
        .backend()
        .buffer()
        .content()
        .iter()
        .map(|cell| cell.symbol())
        .collect::<String>();
    assert!(rendered.contains("Resume · 2/3"));

    ready_key(&mut dashboard, key(KeyCode::Enter));
    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .expect("draw resume resource step");
    let rendered = terminal
        .backend()
        .buffer()
        .content()
        .iter()
        .map(|cell| cell.symbol())
        .collect::<String>();
    assert!(rendered.contains("Resume · 3/3"));
}

/// Opens the restore wizard for `wiki_id`, walks it to the review, and
/// presses its Restore button.
fn press_archive_restore(dashboard: &mut DashboardState, wiki_id: &str) -> DashboardAction {
    assert_eq!(
        dashboard.begin_archive_restore(wiki_id.into(), "Pomegranate work".into(), None, None),
        DashboardAction::None
    );
    ready_key(dashboard, key(KeyCode::Enter));
    ready_key(dashboard, key(KeyCode::Enter));
    let Mode::Resume(wizard) = &dashboard.mode else {
        panic!("expected the restore wizard, got {:?}", dashboard.mode);
    };
    assert_eq!(wizard.step, WizardStep::Review);
    ready_key(dashboard, key(KeyCode::Enter))
}

fn restores(action: &DashboardAction, expected: &str) -> bool {
    matches!(action, DashboardAction::RestoreArchivedSession { wiki_id, .. } if wiki_id == expected)
}

/// Restore on a restore's review closes the wizard, as a live resume does
/// once its launch starts. The restore used to leave the review open, and a
/// second press restored the archive a second time.
// Hard-won: 9332aae3: successful restore left its review open and allowed a second restore
#[test]
fn restoring_an_archive_closes_the_wizard_when_restore_is_pressed() {
    let mut dashboard = dashboard_with_session(stopped_session());
    let action = press_archive_restore(&mut dashboard, "wiki-1");
    assert!(restores(&action, "wiki-1"), "{action:?}");
    assert!(
        matches!(dashboard.mode, Mode::Dashboard),
        "{:?}",
        dashboard.mode
    );

    let second = ready_key(&mut dashboard, key(KeyCode::Enter));
    assert!(
        !matches!(second, DashboardAction::RestoreArchivedSession { .. }),
        "{second:?}"
    );
}

/// Until a restore reports back, its archive cannot be restored again.
/// Opening it is refused with a notice; other archives are not held up.
// Hard-won: 9332aae3: an archive could be restored again while its first restore was pending
#[test]
fn an_archive_cannot_be_restored_again_until_its_restore_reports_back() {
    let mut dashboard = dashboard_with_session(stopped_session());
    let first = press_archive_restore(&mut dashboard, "wiki-1");
    assert!(restores(&first, "wiki-1"), "{first:?}");

    assert_eq!(
        dashboard.begin_archive_restore("wiki-1".into(), "Pomegranate work".into(), None, None),
        DashboardAction::None
    );
    assert!(
        matches!(dashboard.mode, Mode::Dashboard),
        "{:?}",
        dashboard.mode
    );
    assert_eq!(
        dashboard.notice().as_deref(),
        Some("Restore already started.")
    );

    let other = press_archive_restore(&mut dashboard, "wiki-2");
    assert!(restores(&other, "wiki-2"), "{other:?}");

    // The dashboard loop ends the restore when the daemon registers the
    // new session. After that the archive can be restored again.
    dashboard.finish_archive_restore(&first);
    let again = press_archive_restore(&mut dashboard, "wiki-1");
    assert!(restores(&again, "wiki-1"), "{again:?}");
}

/// The review refuses Restore for an archive whose restore has already
/// started, whatever started it, and keeps the draft on screen.
// Hard-won: 9332aae3: pressing Restore during an in-flight restore was accepted
#[test]
fn pressing_restore_after_the_restore_started_returns_no_action() {
    let mut dashboard = dashboard_with_session(stopped_session());
    dashboard.begin_archive_restore("wiki-1".into(), "Pomegranate work".into(), None, None);
    ready_key(&mut dashboard, key(KeyCode::Enter));
    ready_key(&mut dashboard, key(KeyCode::Enter));
    assert!(dashboard.claim_archive_restore("wiki-1"));

    assert_eq!(
        ready_key(&mut dashboard, key(KeyCode::Enter)),
        DashboardAction::None
    );
    assert!(
        matches!(&dashboard.mode, Mode::Resume(wizard) if wizard.step == WizardStep::Review),
        "{:?}",
        dashboard.mode
    );
    assert_eq!(
        dashboard.notice().as_deref(),
        Some("Restore already started.")
    );
}

/// A failed restore shows the launch-failure dialog over the dashboard, not
/// over a restore review that could be pressed again. Its Retry sends the
/// same restore once, and that retry holds the archive until it reports back.
// Hard-won: 9332aae3: restore failures were silent and could not be retried
#[test]
fn a_failed_restore_reports_the_failure_and_retries_it_once() {
    let mut dashboard = dashboard_with_session(stopped_session());
    let restore = press_archive_restore(&mut dashboard, "wiki-1");
    assert!(restores(&restore, "wiki-1"), "{restore:?}");

    // What the dashboard loop does with the restore's failure report.
    dashboard.finish_archive_restore(&restore);
    dashboard.show_launch_failure("wiki restore failed", Some(restore.clone()));
    let mut terminal = Terminal::new(TestBackend::new(90, 25)).expect("terminal");
    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .expect("draw launch failure");
    let text = buffer_lines(terminal.backend().buffer()).join("\n");
    assert!(text.contains("Launch failed"), "{text}");
    assert!(text.contains("wiki restore failed"), "{text}");

    dashboard.handle_key(key(KeyCode::Right));
    assert_eq!(dashboard.handle_key(key(KeyCode::Enter)), restore);
    assert!(
        matches!(dashboard.mode, Mode::Dashboard),
        "{:?}",
        dashboard.mode
    );
    assert_eq!(
        dashboard.begin_archive_restore("wiki-1".into(), "Pomegranate work".into(), None, None),
        DashboardAction::None
    );
    assert!(
        matches!(dashboard.mode, Mode::Dashboard),
        "{:?}",
        dashboard.mode
    );

    dashboard.finish_archive_restore(&restore);
    let again = press_archive_restore(&mut dashboard, "wiki-1");
    assert!(restores(&again, "wiki-1"), "{again:?}");
}

fn cache_mount() -> AdditionalMount {
    AdditionalMount {
        source: "/opt/cache".into(),
        destination: "/mnt/cache".into(),
        access: MountAccess::Cow,
    }
}

/// Walks the resume wizard for the stopped session to its review and presses
/// Resume.
fn press_resume(dashboard: &mut DashboardState) -> DashboardAction {
    open_resume_wizard(dashboard);
    ready_key(dashboard, key(KeyCode::Enter));
    ready_key(dashboard, key(KeyCode::Enter));
    assert_eq!(resume_wizard(dashboard).step, WizardStep::Review);
    ready_key(dashboard, key(KeyCode::Enter))
}

/// The resume launch inside the check that Resume sends.
fn resume_launch(check: &DashboardAction) -> DashboardAction {
    match check {
        DashboardAction::ValidateSessionMounts { launch, .. } => resume_launch(launch),
        DashboardAction::PreflightResumeRepositories { launch } => {
            assert!(
                matches!(launch.as_ref(), DashboardAction::ResumeSession { .. }),
                "{launch:?}"
            );
            launch.as_ref().clone()
        }
        other => panic!("expected the resume check, got {other:?}"),
    }
}

fn resume_receipt() -> mj_core::state::ResumeRepositorySourceReceipt {
    mj_core::state::ResumeRepositorySourceReceipt {
        session_id: "session-1".into(),
        bundle_id: "hel".into(),
        checkpoint_sha256: "a".repeat(64),
        repositories: Vec::new(),
    }
}

/// What the dashboard loop does with a result of the resume check
/// (`SessionMountValidation` and `ResumeRepositoryPreflight` in
/// mj-cli/src/dashboard/io.rs): it applies the result while the generation
/// the check was sent under is current, and drops it otherwise. Answers
/// whether the result was applied.
fn deliver_resume_check_result(
    dashboard: &mut DashboardState,
    generation: u64,
    apply: impl FnOnce(&mut DashboardState),
) -> bool {
    if generation != dashboard.session_preflight_generation() {
        return false;
    }
    apply(dashboard);
    true
}

/// Resume on the review stays open while the check runs. A second press
/// used to send a second check beside the first, with or without attached
/// directories to check first.
// Hard-won: 50b85cae: Resume could send duplicate checks
#[test]
fn pressing_resume_twice_sends_one_check() {
    for mounts in [Vec::new(), vec![cache_mount()]] {
        let with_mounts = !mounts.is_empty();
        let mut session = stopped_session();
        session.additional_mounts = mounts;
        let mut dashboard = dashboard_with_session(session);

        let first = press_resume(&mut dashboard);
        if with_mounts {
            assert!(
                matches!(first, DashboardAction::ValidateSessionMounts { .. }),
                "{first:?}"
            );
        } else {
            assert!(
                matches!(first, DashboardAction::PreflightResumeRepositories { .. }),
                "{first:?}"
            );
        }

        assert_eq!(
            ready_key(&mut dashboard, key(KeyCode::Enter)),
            DashboardAction::None,
            "with mounts: {with_mounts}"
        );
        assert_eq!(
            dashboard.notice().as_deref(),
            Some("Resume already started.")
        );
        assert_eq!(resume_wizard(&dashboard).step, WizardStep::Review);
    }
}

/// Once the check has reported back, another result sent under the same
/// generation is dropped. A late Ready used to close whatever the first
/// result had opened and start the launch anyway.
// Hard-won: 50b85cae: late Ready could close the wrong Resume dialog and launch it
#[test]
fn a_late_second_ready_is_dropped() {
    #[derive(Debug, Clone, Copy)]
    enum First {
        Ready,
        RawConversion,
        MovedOrigin,
        AttachmentFailure,
    }
    for first in [
        First::Ready,
        First::RawConversion,
        First::MovedOrigin,
        First::AttachmentFailure,
    ] {
        let mut session = stopped_session();
        if matches!(first, First::AttachmentFailure) {
            session.additional_mounts = vec![cache_mount()];
        }
        let mut dashboard = dashboard_with_session(session);
        let launch = resume_launch(&press_resume(&mut dashboard));
        // The dashboard loop sends the check under the generation current
        // when it receives the action.
        let generation = dashboard.session_preflight_generation();

        let applied =
            deliver_resume_check_result(&mut dashboard, generation, |dashboard| match first {
                First::Ready => dashboard.finish_resume_repository_preflight(),
                First::RawConversion => dashboard.show_raw_conversion_confirmation(
                    launch.clone(),
                    resume_receipt(),
                    raw_conversion_preview(),
                ),
                First::MovedOrigin => dashboard.show_repository_origin_dialog(
                    "session-1".into(),
                    "hel".into(),
                    "b".repeat(40),
                    "https://github.com/example/old.git".into(),
                    "https://github.com/example/new.git".into(),
                    launch.clone(),
                ),
                First::AttachmentFailure => dashboard.apply_session_mount_preflight_failure(
                    "/opt/cache",
                    "source path /opt/cache does not exist or is not a directory".into(),
                ),
            });
        assert!(applied, "{first:?}");
        let after_first = dashboard.mode.clone();

        let late = deliver_resume_check_result(&mut dashboard, generation, |dashboard| {
            dashboard.finish_resume_repository_preflight()
        });
        assert!(!late, "{first:?}: the late Ready was applied");
        assert_eq!(dashboard.mode, after_first, "{first:?}");
    }
}

/// A second raw-conversion result for the same check is dropped instead of
/// opening a second confirmation over the first. Cancel on the one
/// confirmation returns to the wizard, where Resume starts a new check.
// Hard-won: 50b85cae: late raw conversion could stack another confirmation
#[test]
fn a_late_second_raw_conversion_result_does_not_stack_a_dialog() {
    let mut dashboard = dashboard_with_session(stopped_session());
    let launch = resume_launch(&press_resume(&mut dashboard));
    let generation = dashboard.session_preflight_generation();
    let show = |dashboard: &mut DashboardState| {
        dashboard.show_raw_conversion_confirmation(
            launch.clone(),
            resume_receipt(),
            raw_conversion_preview(),
        )
    };

    assert!(deliver_resume_check_result(
        &mut dashboard,
        generation,
        show
    ));
    assert!(!deliver_resume_check_result(
        &mut dashboard,
        generation,
        show
    ));
    let Mode::Confirm(dialog) = &dashboard.mode else {
        panic!(
            "expected the conversion confirmation, got {:?}",
            dashboard.mode
        );
    };
    let crate::dialogs::Confirmation::ConvertRawCheckout { previous, .. } = &dialog.confirmation
    else {
        panic!("expected the conversion confirmation, got {dialog:?}");
    };
    assert!(
        matches!(previous.as_ref(), Mode::Resume(_)),
        "the confirmation sits over another dialog: {previous:?}"
    );

    // Cancel is focused first.
    assert_eq!(
        ready_key(&mut dashboard, key(KeyCode::Enter)),
        DashboardAction::None
    );
    assert_eq!(resume_wizard(&dashboard).step, WizardStep::Review);
    let again = ready_key(&mut dashboard, key(KeyCode::Enter));
    assert!(
        matches!(again, DashboardAction::PreflightResumeRepositories { .. }),
        "{again:?}"
    );
}

/// A failed check ends the hold, so Resume on the same review sends a new
/// check. Closing the wizard ends it too: its check's result is dropped and
/// a reopened wizard's Resume is not refused.
#[test]
fn resume_starts_a_new_check_once_the_first_fails_or_the_wizard_closes() {
    let mut dashboard = dashboard_with_session(stopped_session());
    press_resume(&mut dashboard);
    let generation = dashboard.session_preflight_generation();
    // What the dashboard loop does when the repository check fails.
    assert!(deliver_resume_check_result(
        &mut dashboard,
        generation,
        |dashboard| {
            dashboard.set_notice("Could not check checkpoint repositories: offline");
            dashboard.end_resume_preflight();
        }
    ));
    assert_eq!(resume_wizard(&dashboard).step, WizardStep::Review);
    let retry = ready_key(&mut dashboard, key(KeyCode::Enter));
    assert!(
        matches!(retry, DashboardAction::PreflightResumeRepositories { .. }),
        "{retry:?}"
    );

    let generation = dashboard.session_preflight_generation();
    ready_key(&mut dashboard, key(KeyCode::Esc));
    assert!(
        matches!(dashboard.mode, Mode::Dashboard),
        "{:?}",
        dashboard.mode
    );
    assert!(!deliver_resume_check_result(
        &mut dashboard,
        generation,
        |dashboard| dashboard.finish_resume_repository_preflight()
    ));
    let reopened = press_resume(&mut dashboard);
    assert!(
        matches!(
            reopened,
            DashboardAction::PreflightResumeRepositories { .. }
        ),
        "{reopened:?}"
    );
}

fn resume_profile_step_aligns_its_columns() {
    let mut dashboard = dashboard_with_session(stopped_session());
    dashboard.config.profiles.insert(
        "kimi-1".into(),
        HarnessProfile {
            ..mj_core::config::HarnessProfile::new(
                HarnessKind::Kimi,
                PathBuf::from("/profiles/kimi"),
            )
        },
    );
    open_resume_wizard(&mut dashboard);
    let mut terminal = Terminal::new(TestBackend::new(120, 24)).expect("terminal");
    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .expect("draw resume profile step");
    let lines = buffer_lines(terminal.backend().buffer());
    capture_render(120, 24, &lines);
    let row = |needle: &str| {
        lines
            .iter()
            .find(|line| line.contains(needle))
            .unwrap_or_else(|| panic!("missing row {needle:?} in {lines:?}"))
    };

    // The session runs Codex, so the Claude and Kimi rows carry the note that
    // says the cross-harness resume drops everything but text.
    let headings = row("PROFILE");
    let (profile_column, harness_column, weekly_column) = (
        cell_column(headings, "PROFILE"),
        cell_column(headings, "HARNESS"),
        cell_column(headings, "WEEKLY"),
    );
    let mut note_column = None;
    for (id, harness, lossy) in [
        ("claude-1", "Claude Code", true),
        ("codex-1", "Codex", false),
        ("kimi-1", "Kimi Code", true),
    ] {
        let line = row(id);
        assert_eq!(cell_column(line, id), profile_column, "{id}: {line}");
        assert_eq!(cell_column(line, harness), harness_column, "{id}: {line}");
        assert_eq!(
            cell_column(line, "refreshing"),
            weekly_column,
            "{id}: {line}"
        );
        if lossy {
            let column = cell_column(line, "(lossy: text-only transcript)");
            assert!(column > weekly_column, "{id}: {line}");
            assert_eq!(column, *note_column.get_or_insert(column), "{id}: {line}");
        } else {
            assert!(!line.contains("(lossy"), "{id}: {line}");
        }
    }
}

#[test]
fn taking_move_preparation_closes_only_a_valid_confirmation_handoff() {
    let mut dashboard = dashboard_with_session(running_session());
    let request_id = open_move_review(&mut dashboard);

    // A submission that arrives before preparation is ready must leave the
    // wizard open so the user can wait or reprepare the move.
    assert_eq!(
        ready_key(&mut dashboard, key(KeyCode::Enter)),
        DashboardAction::None
    );
    assert!(dashboard.take_move_preparation("session-1").is_none());
    assert!(matches!(dashboard.mode, Mode::Resume(_)));

    let preparation = move_preparation();
    let inherited_size = mj_core::state::SessionResourceAllocation::Container {
        cpus: 4,
        memory_bytes: 8 << 30,
    };
    let Mode::Resume(wizard) = &mut dashboard.mode else {
        panic!("Move wizard missing")
    };
    wizard.resource_allocation = Some(inherited_size.clone());
    assert!(preparation.selection.resource_allocation.is_none());
    assert!(dashboard.apply_move_preparation(request_id, preparation.clone()));
    let Mode::Resume(wizard) = &dashboard.mode else {
        panic!("Move wizard missing")
    };
    assert_eq!(wizard.resource_allocation, Some(inherited_size));

    // A stale action for another session must not consume the confirmation.
    assert!(dashboard.take_move_preparation("other-session").is_none());
    let Mode::Resume(wizard) = &dashboard.mode else {
        panic!("invalid session handoff must keep the move wizard open");
    };
    assert_eq!(wizard.preparation.as_ref(), Some(&preparation));

    // Once ready, one click emits execution directly. The controller then
    // takes the retained preparation as the lifecycle handoff.
    assert!(matches!(
        ready_key(&mut dashboard, key(KeyCode::Enter)),
        DashboardAction::MoveSession {
            preparation_request_id: None,
            ..
        }
    ));
    assert_eq!(
        dashboard.take_move_preparation("session-1"),
        Some(preparation.clone())
    );
    assert!(matches!(dashboard.mode, Mode::Dashboard));

    // State/lifecycle replies arriving after handoff must not resurrect the
    // confirmation modal or reapply the consumed preparation.
    dashboard.set_state(dashboard.state.clone());
    assert!(!dashboard.apply_move_preparation(request_id, preparation));
    assert!(matches!(dashboard.mode, Mode::Dashboard));
}

#[test]
fn failed_move_preparation_stays_visible_and_retry_requests_preparation() {
    let mut dashboard = dashboard_with_session(running_session());
    let request_id = open_move_review(&mut dashboard);
    assert!(dashboard.set_move_preparation_failed(
        "session-1",
        request_id,
        "destination is unavailable".into(),
    ));

    let Mode::Resume(wizard) = &dashboard.mode else {
        panic!("preparation failure should keep the review open");
    };
    assert!(!wizard.preparing);
    assert!(wizard.preparation.is_none());
    assert_eq!(
        wizard.preparation_error.as_ref(),
        Some(&PreparationIssue::Failed(
            "destination is unavailable".into()
        ))
    );

    let mut terminal = Terminal::new(TestBackend::new(120, 28)).expect("terminal");
    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .expect("draw failed move review");
    let lines = buffer_lines(terminal.backend().buffer());
    let rendered = lines.join("\n");
    assert!(rendered.contains("Move preparation failed: destination is unavailable"));
    assert!(rendered.contains("Retry"));

    let retry_id = match ready_key(&mut dashboard, key(KeyCode::Enter)) {
        DashboardAction::MoveSession {
            preparation_request_id: Some(request_id),
            ..
        } => request_id,
        action => panic!("retry should request preparation, got {action:?}"),
    };
    assert_ne!(retry_id, request_id);
    assert!(resume_wizard(&dashboard).preparing);
    assert!(resume_wizard(&dashboard).preparation_error.is_none());

    let preparation = move_preparation();
    assert!(!dashboard.apply_move_preparation(request_id, preparation.clone()));
    assert!(dashboard.apply_move_preparation(retry_id, preparation));
}

// Hard-won: #1372: a feed update could leave Move prepared for a discarded account.
#[test]
fn move_reprepares_after_feed_disables_selected_profile() {
    for already_prepared in [false, true] {
        let mut dashboard = dashboard_with_session(running_session());
        let request_id = open_move_review(&mut dashboard);
        let stale = move_preparation();
        let selected = resume_wizard(&dashboard).destination_profile(&dashboard);
        assert_eq!(
            stale.selection.profile_id.as_deref(),
            Some(selected.as_str())
        );
        if already_prepared {
            assert!(dashboard.apply_move_preparation(request_id, stale.clone()));
        }

        let mut config = (*dashboard.config).clone();
        config.profiles.get_mut(&selected).unwrap().enabled = false;
        dashboard.set_runtime_config(config, Default::default());
        assert_eq!(resume_wizard(&dashboard).step, WizardStep::Profile);
        let replacement = resume_wizard(&dashboard).destination_profile(&dashboard);
        assert_ne!(replacement, selected);

        assert_eq!(
            ready_key(&mut dashboard, key(KeyCode::Enter)),
            DashboardAction::None
        );
        let DashboardAction::MoveSession {
            profile_id,
            preparation_request_id: Some(new_request_id),
            ..
        } = ready_key(&mut dashboard, key(KeyCode::Enter))
        else {
            panic!("the replacement destination must start a new preparation");
        };
        assert_eq!(profile_id, replacement);
        assert_ne!(new_request_id, request_id);
        assert!(!dashboard.apply_move_preparation(request_id, stale));
    }
}

#[test]
fn stale_move_preparation_is_ignored_after_cancel_and_reopen() {
    let mut dashboard = dashboard_with_session(running_session());
    let old_request_id = open_move_review(&mut dashboard);
    let preparation = move_preparation();

    ready_key(&mut dashboard, key(KeyCode::Esc));
    assert!(matches!(dashboard.mode, Mode::Dashboard));
    assert!(!dashboard.apply_move_preparation(old_request_id, preparation.clone()));
    assert!(!dashboard.set_move_preparation_failed(
        "session-1",
        old_request_id,
        "late failure".into(),
    ));

    let new_request_id = open_move_review(&mut dashboard);
    assert_ne!(new_request_id, old_request_id);
    assert!(!dashboard.apply_move_preparation(old_request_id, preparation));
    assert!(resume_wizard(&dashboard).preparing);
}

#[test]
fn stale_move_preparation_is_ignored_after_back_and_reentering_review() {
    let mut dashboard = dashboard_with_session(running_session());
    let old_request_id = open_move_review(&mut dashboard);
    let preparation = move_preparation();

    // Submit is disabled while loading; Tab reaches Back from the form's
    // fallback focus, past the delegation choice a Codex destination offers.
    // Returning to the target picker invalidates the request.
    for _ in 0..8 {
        if resume_wizard(&dashboard).form.borrow().focused() == Some(WizardControl::Back) {
            break;
        }
        ready_key(&mut dashboard, key(KeyCode::Tab));
    }
    assert_eq!(
        resume_wizard(&dashboard).form.borrow().focused(),
        Some(WizardControl::Back)
    );
    assert_eq!(
        ready_key(&mut dashboard, key(KeyCode::Enter)),
        DashboardAction::None
    );
    assert_eq!(resume_wizard(&dashboard).step, WizardStep::Target);
    assert!(!dashboard.apply_move_preparation(old_request_id, preparation));

    let new_request_id = match ready_key(&mut dashboard, key(KeyCode::Enter)) {
        DashboardAction::MoveSession {
            preparation_request_id: Some(request_id),
            ..
        } => request_id,
        action => panic!("reentering review should request preparation: {action:?}"),
    };
    assert_ne!(new_request_id, old_request_id);
    assert!(resume_wizard(&dashboard).preparing);
}

#[test]
fn queue_choice_keeps_a_ready_move_confirmation_when_only_prepared_queue_exists() {
    let mut dashboard = dashboard_with_session(running_session());
    let request_id = open_move_review(&mut dashboard);
    let mut preparation = move_preparation();
    preparation.queued_commands = vec![mj_core::state::MaterializedQueuedPrompt {
        accepted_ordinal: None,
        command_id: "queued-1".into(),
        kind: mj_core::state::QueuedCommandKind::Prompt,
        content: Vec::new(),
        queued_at_ms: 1,
    }];
    assert!(dashboard.apply_move_preparation(request_id, preparation.clone()));

    // There is no queue in session_details; the prepared queue still owns the
    // review checkbox and changing its disposition must preserve readiness.
    assert_eq!(
        ready_key(&mut dashboard, key(KeyCode::Char('q'))),
        DashboardAction::None
    );
    assert!(!resume_wizard(&dashboard).discard_queue);
    assert_eq!(
        resume_wizard(&dashboard).preparation.as_ref(),
        Some(&preparation)
    );

    assert!(matches!(
        ready_key(&mut dashboard, key(KeyCode::Enter)),
        DashboardAction::MoveSession {
            preparation_request_id: None,
            queue: Some(mj_core::state::ResumeQueueDisposition::Start),
            ..
        }
    ));
}

#[test]
fn removing_a_move_attachment_invalidates_and_reprepares_the_review() {
    let mut session = running_session();
    session.additional_mounts = vec![AdditionalMount {
        source: "/opt/cache".into(),
        destination: "/mnt/cache".into(),
        access: MountAccess::Cow,
    }];
    let mut dashboard = dashboard_with_session(session);
    let old_request_id = open_move_review(&mut dashboard);
    assert!(dashboard.apply_move_preparation(old_request_id, move_preparation()));

    // Submit wraps to the attachment list; removing the selected directory
    // changes the move selection and immediately starts a fresh preparation.
    ready_key(&mut dashboard, key(KeyCode::Tab));
    ready_key(&mut dashboard, key(KeyCode::Tab));
    let new_request_id = match ready_key(&mut dashboard, key(KeyCode::Delete)) {
        DashboardAction::MoveSession {
            preparation_request_id: Some(request_id),
            ..
        } => request_id,
        action => panic!("removing an attachment should reprepare: {action:?}"),
    };
    assert_ne!(new_request_id, old_request_id);
    let wizard = resume_wizard(&dashboard);
    assert!(wizard.mounts.mounts.is_empty());
    assert!(wizard.preparation.is_none());
    assert!(wizard.preparing);
}

#[test]
fn new_session_defaults_to_the_latest_size_on_its_host_and_clamps_to_capacity() {
    let gib = 1024 * 1024 * 1024;
    let mut state = State::default();
    state.container_sizes.insert(
        "local".into(),
        HostContainerSize {
            cpus: 24,
            memory_bytes: 36 * gib,
        },
    );
    let mut dashboard = DashboardState::new(config(), state, BTreeMap::new());
    dashboard.set_deployment_capacity_targets(vec![mj_core::targets::DeploymentCapacityTarget {
        stable_identity: None,
        id: "local".into(),
        host: "local".into(),
        target_ids: vec!["podman".into()],
        kind: mj_core::targets::DeploymentCapacityKind::Host,
        local: true,
        probes: Vec::new(),
        local_storage_paths: Vec::new(),
        storage_warning: None,
        probe_error: None,
    }]);
    dashboard.apply_deployment_capacity(
        "local",
        Ok(Some(mj_core::targets::DeploymentCapacityUsage {
            ec2_instance_type: None,
            physical_memory: None,
            memory_pool: false,
            cpu_percent: None,
            memory_used_bytes: 0,
            memory_total_bytes: 48 * gib,
            logical_cores: 12,
            disk_total_bytes: None,
            storage: Vec::new(),
        })),
        0,
    );
    set_local_container_capacity(
        &mut dashboard,
        HostContainerSize {
            cpus: 12,
            memory_bytes: 48 * gib,
        },
        HostContainerSize {
            cpus: 0,
            memory_bytes: 0,
        },
        HostContainerSize {
            cpus: 12,
            memory_bytes: 48 * gib * 4 / 5,
        },
        true,
    );

    ready_open_new_wizard(&mut dashboard);
    ready_key(&mut dashboard, key(KeyCode::Enter));
    let Mode::New(wizard) = &dashboard.mode else {
        panic!("expected new wizard on target step");
    };
    assert_eq!(
        wizard.resource_allocation,
        Some(SessionResourceAllocation::Container {
            cpus: 12,
            memory_bytes: 36 * gib,
        })
    );
}

fn wizard_with_capacity(template: TargetTemplate, remaining: HostContainerSize) -> DashboardState {
    let mut config = config();
    config.targets.insert("podman".into(), template);
    let mut dashboard = DashboardState::new(config, State::default(), BTreeMap::new());
    set_container_capacity_for_targets(
        &mut dashboard,
        vec!["podman".into()],
        HostContainerSize {
            cpus: 12,
            memory_bytes: 64 << 30,
        },
        HostContainerSize {
            cpus: 10,
            memory_bytes: 20 << 30,
        },
        remaining,
        true,
    );
    ready_open_new_wizard(&mut dashboard);
    ready_key(&mut dashboard, key(KeyCode::Enter));
    dashboard
}

#[test]
fn non_apple_container_overcommit_warns_and_can_submit() {
    let mut dashboard = wizard_with_capacity(
        config().targets["podman"].clone(),
        HostContainerSize {
            cpus: 2,
            memory_bytes: 2 << 30,
        },
    );
    let wizard = new_wizard(&dashboard);
    assert!(wizard.resource_allocation.is_some());
    assert!(wizard.sizing_error.is_none());
    assert!(target_advance_enabled(&dashboard, wizard));
    let screen = captured_drawn(&mut dashboard, 120, 30).join("\n");
    assert!(
        screen.contains("Asks for more RAM than the") && screen.contains("it will still start."),
        "{screen}"
    );
    assert!(!screen.contains("more CPUs"), "{screen}");
    ready_key(&mut dashboard, key(KeyCode::Enter));
    assert_ne!(new_wizard(&dashboard).step, WizardStep::Target);
}

#[test]
fn apple_container_cpu_overcommit_does_not_warn_and_can_submit() {
    let mut dashboard = wizard_with_capacity(
        TargetTemplate::AppleContainer {
            container: config().targets["podman"].container().unwrap().clone(),
        },
        HostContainerSize {
            cpus: 2,
            memory_bytes: 48 << 30,
        },
    );
    let wizard = new_wizard(&dashboard);
    assert!(wizard.resource_allocation.is_some());
    assert!(wizard.sizing_error.is_none());
    assert!(target_advance_enabled(&dashboard, wizard));
    let screen = captured_drawn(&mut dashboard, 120, 30).join("\n");
    assert!(!screen.contains("more CPUs"), "{screen}");
    assert!(!screen.contains("more RAM than"), "{screen}");
    ready_key(&mut dashboard, key(KeyCode::Enter));
    assert_ne!(new_wizard(&dashboard).step, WizardStep::Target);
}

#[test]
fn hard_ram_overcommit_blocks_submission_with_the_targets_reason() {
    let container = config().targets["podman"].container().unwrap().clone();
    let apple = TargetTemplate::AppleContainer {
        container: container.clone(),
    };
    let docker = TargetTemplate::LocalDocker {
        container: mj_core::config::ContainerTemplate {
            memory_hard_limit: Some(true),
            ..container
        },
    };
    for (target, reason) in [
        (
            apple,
            "Apple containers do not give freed memory back to macOS",
        ),
        (docker, "this target is configured to enforce RAM limits"),
    ] {
        let dashboard = wizard_with_capacity(
            target,
            HostContainerSize {
                cpus: 12,
                memory_bytes: 4 << 30,
            },
        );
        let wizard = new_wizard(&dashboard);
        assert!(wizard.resource_allocation.is_none());
        let message = wizard.sizing_error.as_deref().unwrap();
        assert!(message.contains(reason), "{message}");
        assert!(!target_advance_enabled(&dashboard, wizard));
    }
}

#[test]
fn new_container_size_checkbox_is_explicit_and_reaches_the_create_action() {
    let mut dashboard = DashboardState::new(config(), State::default(), BTreeMap::new());
    dashboard.set_deployment_capacity_targets(vec![test_capacity_target()]);
    dashboard.apply_deployment_capacity(
        "local",
        Ok(Some(mj_core::targets::DeploymentCapacityUsage {
            ec2_instance_type: None,
            physical_memory: None,
            memory_pool: false,
            cpu_percent: None,
            memory_used_bytes: 0,
            memory_total_bytes: 64 << 30,
            logical_cores: 24,
            disk_total_bytes: None,
            storage: Vec::new(),
        })),
        0,
    );
    set_local_container_capacity(
        &mut dashboard,
        HostContainerSize {
            cpus: 24,
            memory_bytes: 64 << 30,
        },
        HostContainerSize {
            cpus: 0,
            memory_bytes: 0,
        },
        HostContainerSize {
            cpus: 24,
            memory_bytes: (64 << 30) * 4 / 5,
        },
        true,
    );
    ready_open_new_wizard(&mut dashboard);
    ready_key(&mut dashboard, key(KeyCode::Enter));
    assert_eq!(
        new_wizard(&dashboard).resource_allocation,
        Some(SessionResourceAllocation::Container {
            cpus: 4,
            memory_bytes: 8 << 30,
        })
    );
    assert!(!new_wizard(&dashboard).remember_container_size);
    let screen = captured_drawn(&mut dashboard, 100, 30).join("\n");
    assert!(screen.contains("Save as default sizing"), "{screen}");
    assert!(screen.contains("RAM left"), "{screen}");

    ready_key(&mut dashboard, key(KeyCode::Tab));
    ready_key(&mut dashboard, key(KeyCode::Tab));
    ready_key(&mut dashboard, key(KeyCode::Tab));
    assert_eq!(
        new_wizard(&dashboard).form.borrow().focused(),
        Some(WizardControl::RememberContainerSize)
    );
    ready_key(&mut dashboard, key(KeyCode::Char(' ')));
    assert!(new_wizard(&dashboard).remember_container_size);

    let action = dashboard.create_session_action_without_closing(new_wizard(&dashboard));
    assert!(matches!(
        action,
        DashboardAction::CreateSession {
            remember_container_size: true,
            ..
        }
    ));
}

#[test]
fn unknown_live_container_capacity_warns_instead_of_blocking_non_apple_targets() {
    let mut session = running_session();
    session.target = Some(Box::new(mj_core::state::TargetLocator::LocalPodman {
        container_id: "unknown-size".into(),
        workspace_storage: Default::default(),
        borrowed_from: None,
    }));
    session.resource_allocation = None;
    let mut state = State::default();
    state.sessions.insert(session.id.clone(), session);
    let mut dashboard = DashboardState::new(config(), state, BTreeMap::new());
    dashboard.set_deployment_capacity_targets(vec![test_capacity_target()]);
    dashboard.apply_deployment_capacity(
        "local",
        Ok(Some(mj_core::targets::DeploymentCapacityUsage {
            ec2_instance_type: None,
            physical_memory: None,
            memory_pool: false,
            cpu_percent: None,
            memory_used_bytes: 0,
            memory_total_bytes: 64 << 30,
            logical_cores: 24,
            disk_total_bytes: None,
            storage: Vec::new(),
        })),
        0,
    );
    set_local_container_capacity(
        &mut dashboard,
        HostContainerSize {
            cpus: 24,
            memory_bytes: 64 << 30,
        },
        HostContainerSize {
            cpus: 24,
            memory_bytes: (64 << 30) * 4 / 5,
        },
        HostContainerSize {
            cpus: 0,
            memory_bytes: 0,
        },
        false,
    );

    ready_open_new_wizard(&mut dashboard);
    ready_key(&mut dashboard, key(KeyCode::Enter));

    let wizard = new_wizard(&dashboard);
    assert!(wizard.resource_allocation.is_some());
    assert!(wizard.sizing_error.is_none());
    assert!(target_advance_enabled(&dashboard, wizard));
    let screen = captured_drawn(&mut dashboard, 100, 30).join("\n");
    assert!(screen.contains("RAM left unavailable"), "{screen}");
    assert!(!screen.contains("RAM left: 0"), "{screen}");
    assert!(!screen.contains("will still start"), "{screen}");
}

// Hard-won: d27eb9f56: the TUI ignored daemon reservations while sizing a new session.
#[test]
fn terminal_headroom_comes_from_the_daemons_reservation_adjusted_capacity() {
    let mut dashboard = DashboardState::new(config(), State::default(), BTreeMap::new());
    dashboard.set_deployment_capacity_targets(vec![test_capacity_target()]);
    dashboard.apply_deployment_capacity(
        "local",
        Ok(Some(mj_core::targets::DeploymentCapacityUsage {
            ec2_instance_type: None,
            physical_memory: None,
            memory_pool: false,
            cpu_percent: Some(20),
            memory_used_bytes: 16 << 30,
            memory_total_bytes: 64 << 30,
            logical_cores: 10,
            disk_total_bytes: None,
            storage: Vec::new(),
        })),
        0,
    );
    set_local_container_capacity(
        &mut dashboard,
        HostContainerSize {
            cpus: 10,
            memory_bytes: 64 << 30,
        },
        HostContainerSize {
            cpus: 8,
            memory_bytes: 16 << 30,
        },
        HostContainerSize {
            cpus: 2,
            memory_bytes: (64 << 30) * 4 / 5 - (16 << 30),
        },
        true,
    );

    let capacity = dashboard.host_container_capacity("podman").unwrap();
    assert_eq!(capacity.remaining.cpus, 2);
    ready_open_new_wizard(&mut dashboard);
    ready_key(&mut dashboard, key(KeyCode::Enter));
    let screen = captured_drawn(&mut dashboard, 100, 30).join("\n");
    assert!(screen.contains("2 CPUs"), "{screen}");
}

#[test]
fn resume_keeps_the_sessions_size_instead_of_the_hosts_latest_size() {
    let gib = 1024 * 1024 * 1024;
    let mut session = stopped_session();
    session.resource_allocation = Some(SessionResourceAllocation::Container {
        cpus: 4,
        memory_bytes: 16 * gib,
    });
    let mut state = State::default();
    state.sessions.insert(session.id.clone(), session);
    state.container_sizes.insert(
        "local".into(),
        HostContainerSize {
            cpus: 12,
            memory_bytes: 48 * gib,
        },
    );
    let mut dashboard = DashboardState::new(config(), state, BTreeMap::new());

    crate::test_support::publish_fixture_verdicts(&mut dashboard);
    dashboard.begin_resume_for("session-1");
    ready_key(&mut dashboard, key(KeyCode::Enter));
    let Mode::Resume(wizard) = &dashboard.mode else {
        panic!("expected resume wizard on target step");
    };
    assert_eq!(
        wizard.resource_allocation,
        Some(SessionResourceAllocation::Container {
            cpus: 4,
            memory_bytes: 16 * gib,
        })
    );
}

#[test]
fn resume_keeps_a_legacy_allocation_below_the_new_session_minimum() {
    let mut session = stopped_session();
    session.resource_allocation = Some(SessionResourceAllocation::Container {
        cpus: 1,
        memory_bytes: 2 << 30,
    });
    let mut state = State::default();
    state.sessions.insert(session.id.clone(), session);
    let mut dashboard = DashboardState::new(config(), state, BTreeMap::new());

    crate::test_support::publish_fixture_verdicts(&mut dashboard);
    dashboard.begin_resume_for("session-1");
    ready_key(&mut dashboard, key(KeyCode::Enter));

    let Mode::Resume(wizard) = &dashboard.mode else {
        panic!("expected resume wizard on target step");
    };
    assert_eq!(
        wizard.resource_allocation,
        Some(SessionResourceAllocation::Container {
            cpus: 1,
            memory_bytes: 2 << 30,
        })
    );
    assert_eq!(wizard.sizing_error, None);
}

#[test]
fn cancelling_a_wizard_invalidates_checks_before_reopening_the_same_form() {
    let mut dashboard = DashboardState::new(config(), State::default(), BTreeMap::new());
    ready_open_new_wizard(&mut dashboard);
    let pending = dashboard.session_preflight_generation();
    ready_key(&mut dashboard, key(KeyCode::Esc));
    ready_open_new_wizard(&mut dashboard);
    assert!(matches!(dashboard.mode, Mode::New(_)));
    assert_ne!(pending, dashboard.session_preflight_generation());
}

#[test]
fn home_mount_apply_uses_resolved_source_and_ignores_changed_destination() {
    let mut dashboard = dashboard_at_mount_editor("~/cache");
    assert!(validate_mount_entry(wizard_mounts(&dashboard)).is_none());
    let context = dashboard.path_input_context();
    let Mode::New(wizard) = &mut dashboard.mode else {
        panic!("new wizard");
    };
    wizard.mounts.destination.set_value("/mnt/newer");
    dashboard.apply_resolved_mount_source(&context, "~/cache", Ok(("/remote/cache".into(), None)));
    assert!(wizard_mounts(&dashboard).mounts.is_empty());
    let context = dashboard.path_input_context();
    dashboard.apply_resolved_mount_source(&context, "~/cache", Ok(("/remote/cache".into(), None)));
    assert_eq!(
        wizard_mounts(&dashboard).mounts[0].source,
        PathBuf::from("/remote/cache")
    );
    assert_eq!(
        wizard_mounts(&dashboard).mounts[0].destination,
        PathBuf::from("/mnt/newer")
    );
}

#[test]
fn revisiting_or_reselecting_a_target_preserves_edited_resources() {
    let mut dashboard = dashboard_with_session(running_session());
    dashboard.begin_new();
    ready_key(&mut dashboard, key(KeyCode::Enter));
    ready_key(&mut dashboard, key(KeyCode::Tab));
    replace_resource_text(&mut dashboard, "4");
    ready_key(&mut dashboard, key(KeyCode::BackTab));
    let Mode::New(wizard) = &dashboard.mode else {
        panic!("new wizard")
    };
    let edited = wizard.resource_allocation.clone();
    ready_key(&mut dashboard, key(KeyCode::Home));
    let Mode::New(wizard) = &mut dashboard.mode else {
        panic!("new wizard")
    };
    assert_eq!(wizard.resource_allocation, edited);
    wizard.form.get_mut().focus(WizardControl::Back);
    ready_key(&mut dashboard, key(KeyCode::Enter));
    ready_key(&mut dashboard, key(KeyCode::Enter));
    let Mode::New(wizard) = &dashboard.mode else {
        panic!("new wizard")
    };
    assert_eq!(wizard.step, WizardStep::Target);
    assert_eq!(wizard.resource_allocation, edited);
}

#[test]
fn raw_review_waits_for_worktree_inspection_and_preserves_explicit_selection() {
    let mut configuration = config();
    configuration.targets.clear();
    configuration
        .targets
        .insert("local".into(), TargetTemplate::LocalBare);
    let mut dashboard = DashboardState::new(configuration, State::default(), BTreeMap::new());
    dashboard.begin_new();
    let Mode::New(wizard) = &mut dashboard.mode else {
        panic!("new wizard")
    };
    wizard.step = WizardStep::Review;
    wizard.project_directory = "/work/main".into();
    assert!(matches!(
        dashboard.take_prerequisite_check(),
        Some(DashboardAction::ValidateProjectDirectory { .. })
    ));
    let context = dashboard.path_input_context();
    dashboard.apply_resolved_project_directory(
        &context,
        "/work/main",
        Ok((
            PathBuf::from("/work/main"),
            mj_core::state::ManagedWorktreeOptions {
                available: true,
                default_create: true,
            },
            false,
        )),
    );
    let Mode::New(wizard) = &mut dashboard.mode else {
        panic!("new wizard")
    };
    assert!(wizard.create_managed_worktree);
    wizard
        .form
        .get_mut()
        .focus(WizardControl::CreateManagedWorktree);
    ready_key(&mut dashboard, key(KeyCode::Char(' ')));
    let Mode::New(wizard) = &dashboard.mode else {
        panic!("new wizard")
    };
    assert!(!wizard.create_managed_worktree);
    // Revalidating an unchanged directory keeps the explicit override.
    dashboard.apply_resolved_project_directory(
        &context,
        "/work/main",
        Ok((
            PathBuf::from("/work/main"),
            mj_core::state::ManagedWorktreeOptions {
                available: true,
                default_create: true,
            },
            false,
        )),
    );
    let Mode::New(wizard) = &mut dashboard.mode else {
        panic!("new wizard")
    };
    assert!(!wizard.create_managed_worktree);
    wizard.form.get_mut().focus(WizardControl::Submit);
    assert!(
        matches!(ready_key(&mut dashboard, key(KeyCode::Enter)), DashboardAction::CreateSession {
        create_managed_worktree: Some(false), project_directory: Some(directory), ..
    } if directory == std::path::Path::new("/work/main"))
    );
}

#[test]
fn worktree_inspection_ignores_old_directories_and_allows_linked_checkout_opt_in() {
    let mut configuration = config();
    configuration.targets.clear();
    configuration
        .targets
        .insert("local".into(), TargetTemplate::LocalBare);
    let mut dashboard = DashboardState::new(configuration, State::default(), BTreeMap::new());
    dashboard.begin_new();
    let Mode::New(wizard) = &mut dashboard.mode else {
        panic!("new wizard")
    };
    wizard.step = WizardStep::Review;
    wizard.project_directory = "/work/main".into();
    let old_context = dashboard.path_input_context();
    let Mode::New(wizard) = &mut dashboard.mode else {
        panic!("new wizard")
    };
    wizard.project_directory = "/work/linked".into();
    dashboard.apply_resolved_project_directory(
        &old_context,
        "/work/main",
        Ok((
            PathBuf::from("/work/main"),
            mj_core::state::ManagedWorktreeOptions {
                available: true,
                default_create: true,
            },
            false,
        )),
    );
    let Mode::New(wizard) = &dashboard.mode else {
        panic!("new wizard")
    };
    assert!(wizard.worktree_options.is_none());
    dashboard.apply_resolved_project_directory(
        &dashboard.path_input_context(),
        "/work/linked",
        Ok((
            PathBuf::from("/work/linked"),
            mj_core::state::ManagedWorktreeOptions {
                available: true,
                default_create: false,
            },
            false,
        )),
    );
    let Mode::New(wizard) = &mut dashboard.mode else {
        panic!("new wizard")
    };
    assert!(!wizard.create_managed_worktree);
    wizard
        .form
        .get_mut()
        .focus(WizardControl::CreateManagedWorktree);
    ready_key(&mut dashboard, key(KeyCode::Char(' ')));
    let Mode::New(wizard) = &mut dashboard.mode else {
        panic!("new wizard")
    };
    wizard.form.get_mut().focus(WizardControl::Submit);
    assert!(matches!(
        ready_key(&mut dashboard, key(KeyCode::Enter)),
        DashboardAction::CreateSession {
            create_managed_worktree: Some(true),
            ..
        }
    ));
}

/// Opens the full new-session wizard through its live binding, for wizard
/// tests concerned with other behavior. No availability answer is needed:
/// until one arrives, everything configured is offered.
fn ready_open_new_wizard(dashboard: &mut DashboardState) -> DashboardAction {
    let action = open_new_session_wizard(dashboard);
    // These scenarios exercise a concrete profile's later steps. Select it
    // explicitly now that opening the picker leaves provider groups collapsed.
    if matches!(&dashboard.mode, Mode::New(wizard) if wizard.step == WizardStep::Profile) {
        ready_key(dashboard, key(KeyCode::Right));
        if new_wizard(dashboard).focused_provider.is_some() {
            ready_key(dashboard, key(KeyCode::Right));
        }
    }
    action
}

fn ready_key(dashboard: &mut DashboardState, event: crossterm::event::KeyEvent) -> DashboardAction {
    let action = dashboard.handle_key(event);
    capture_action(&action);
    action
}

/// An answer that a runtime is gone removes it from the open picker, and an
/// answer that it is back returns it, with no transient checking UI.
#[test]
fn availability_answers_change_the_open_picker_only_when_they_differ() {
    let mut config = standard_local_targets_config();
    config.default_targets.clear();
    let mut dashboard = DashboardState::new(config, State::default(), BTreeMap::new());
    assert_eq!(
        dashboard.take_availability_check(),
        Some(DashboardAction::CheckAvailability)
    );
    open_new_session_wizard(&mut dashboard);
    assert_eq!(
        dashboard.take_availability_check(),
        Some(DashboardAction::CheckAvailability)
    );
    dashboard.handle_key(key(KeyCode::Enter));
    let before = crate::test_support::drawn(&mut dashboard, 160, 40).join("\n");
    assert!(before.contains("docker"), "{before}");
    assert!(!before.contains("checking"), "{before}");

    crate::test_support::answer_availability(&mut dashboard, |dashboard| {
        crate::test_support::availability_answer(dashboard, &["docker"], &[])
    });
    let gone = crate::test_support::drawn(&mut dashboard, 160, 40).join("\n");
    assert!(
        gone.contains("docker: docker is not installed here."),
        "a configured runtime that is gone is named: {gone}"
    );
    assert!(!gone.contains("unavailable"), "{gone}");

    crate::test_support::answer_availability(&mut dashboard, |dashboard| {
        crate::test_support::availability_answer(dashboard, &[], &[])
    });
    let back = crate::test_support::drawn(&mut dashboard, 160, 40).join("\n");
    assert!(!back.contains("not installed"), "{back}");
    assert!(dashboard.target_offered("docker"));
}

// Hard-won: #1370: an availability answer left a stale profile index, closed a mid-launch wizard, and raced first-run setup.
#[test]
fn availability_answers_update_a_wizard_and_spare_a_launch() {
    let mut dashboard = DashboardState::new(config(), State::default(), BTreeMap::new());
    dashboard.hold_availability_check();
    assert_eq!(
        dashboard.take_availability_check(),
        None,
        "nothing is checked while first-run setup decides"
    );
    dashboard.release_availability_check();
    assert_eq!(
        dashboard.take_availability_check(),
        Some(DashboardAction::CheckAvailability),
        "the startup check starts once setup is done"
    );
    open_new_session_wizard(&mut dashboard);
    let last = dashboard.offered_profiles().count() - 1;
    let chosen = dashboard.nth_offered_profile(last).unwrap();
    match &mut dashboard.mode {
        Mode::New(wizard) => wizard.profile = ProfileChoice::Profile(chosen.clone()),
        _ => panic!("expected the new-session wizard"),
    }
    let first = dashboard.nth_offered_profile(0).unwrap();
    crate::test_support::answer_availability(&mut dashboard, |dashboard| {
        let mut answer = crate::test_support::availability_answer(dashboard, &[], &[]);
        answer.profiles.insert(
            first,
            mj_client::availability::AvailabilityVerdict::Missing {
                reason: "gone".into(),
            },
        );
        answer
    });
    let wizard = new_wizard(&dashboard);
    assert_eq!(
        wizard.profile,
        ProfileChoice::Profile(chosen.clone()),
        "the wizard keeps its choice"
    );
    crate::test_support::drawn(&mut dashboard, 140, 40);

    match &mut dashboard.mode {
        Mode::New(wizard) => wizard.step = WizardStep::Launching,
        _ => panic!("expected the new-session wizard"),
    }
    crate::test_support::answer_availability(&mut dashboard, |dashboard| {
        let mut answer = crate::test_support::availability_answer(dashboard, &[], &[]);
        for verdict in answer.profiles.values_mut() {
            *verdict = mj_client::availability::AvailabilityVerdict::Missing {
                reason: "gone".into(),
            };
        }
        answer
    });
    assert_eq!(
        new_wizard(&dashboard).step,
        WizardStep::Launching,
        "a submitted launch is left to its own preflight"
    );
    crate::test_support::drawn(&mut dashboard, 140, 40);
}

/// A runtime the wizard already chose that turns out to be gone sends the
/// wizard back to the target step with the reason, rather than launching on
/// it or silently swapping in another.
#[test]
fn a_chosen_runtime_that_disappears_returns_the_wizard_to_its_step() {
    let mut config = standard_local_targets_config();
    config.default_targets.clear();
    let mut dashboard = DashboardState::new(config, State::default(), BTreeMap::new());

    open_new_session_wizard(&mut dashboard);
    match &mut dashboard.mode {
        Mode::New(wizard) => {
            wizard.target = "docker".into();
            wizard.step = WizardStep::Bundle;
        }
        _ => panic!("expected the new-session wizard"),
    }
    crate::test_support::answer_availability(&mut dashboard, |dashboard| {
        crate::test_support::availability_answer(dashboard, &["docker"], &[])
    });
    let wizard = new_wizard(&dashboard);
    assert_eq!(wizard.step, WizardStep::Target);
    assert_ne!(wizard.target, "docker");
    assert!(
        dashboard
            .notice()
            .is_some_and(|notice| notice.contains("docker is no longer available")),
        "{:?}",
        dashboard.notice()
    );
}

/// The fixture's targets plus the other standard local ones that
/// `Config::with_local_targets` supplies on Linux: `localhost`, `podman` and
/// `docker`.
fn standard_local_targets_config() -> mj_core::config::Config {
    let mut config = config();
    let TargetTemplate::LocalPodman { container } = config.targets["podman"].clone() else {
        panic!("the fixture's podman target is a Podman container");
    };
    config
        .targets
        .insert("localhost".into(), TargetTemplate::LocalBare);
    config
        .targets
        .insert("docker".into(), TargetTemplate::LocalDocker { container });
    // As `Config::with_local_targets` supplies them, not as the user wrote.
    config.default_targets = ["localhost", "podman", "docker"].map(str::to_owned).into();
    config
}

/// A bare SSH target, which has no size to set.
fn bare_ssh_target() -> TargetTemplate {
    TargetTemplate::SshBare {
        ssh: SshConnection {
            host: "builder.example.com".into(),
            user: None,
            identity_file: None,
            extra_args: Vec::new(),
            os: Default::default(),
        },
        permissions: mj_core::config::PermissionMode::Guardian,
        workspace_prefix: ".local/share/hel/workspaces".into(),
    }
}

/// Answers the availability check a wizard asks for when it opens: the
/// engines of the targets in `uninstalled` were never installed here, and
/// everything else is there.
fn answer_target_checks(dashboard: &mut DashboardState, uninstalled: &[&str]) {
    crate::test_support::answer_availability(dashboard, |dashboard| {
        crate::test_support::availability_answer(dashboard, uninstalled, &[])
    });
}

/// Activates the open wizard's Back button from the keyboard: Tab from
/// Cancel, which comes just before it, then Enter.
fn press_back(dashboard: &mut DashboardState) -> DashboardAction {
    match &mut dashboard.mode {
        Mode::New(wizard) => wizard.form.get_mut().focus(WizardControl::Cancel),
        Mode::Resume(wizard) => wizard.form.get_mut().focus(WizardControl::Cancel),
        _ => panic!("expected a wizard"),
    }
    dashboard.handle_key(key(KeyCode::Tab));
    let focused = match &dashboard.mode {
        Mode::New(wizard) => wizard.form.borrow().focused(),
        Mode::Resume(wizard) => wizard.form.borrow().focused(),
        _ => None,
    };
    assert_eq!(focused, Some(WizardControl::Back));
    dashboard.handle_key(key(KeyCode::Enter))
}

fn new_wizard(dashboard: &DashboardState) -> &NewWizard {
    let Mode::New(wizard) = &dashboard.mode else {
        panic!("expected the new-session wizard");
    };
    wizard
}

fn new_session_prefers_interactive_choices_over_newer_unattended_sessions() {
    let mut config = config();
    config
        .targets
        .insert("docker".into(), config.targets["podman"].clone());
    config
        .bundles
        .insert("interactive-project".into(), config.bundles["hel"].clone());
    let latest = stopped_session();
    let state = State {
        sessions: [(latest.id.clone(), latest)].into_iter().collect(),
        ..State::default()
    };
    let mut dashboard = DashboardState::new(config, state, BTreeMap::new());
    dashboard.set_recent_launch(Some(mj_core::go::RecentLaunch {
        profile_id: "claude-1".into(),
        target_id: "docker".into(),
        bundle_id: "interactive-project".into(),
        project_directory: None,
    }));
    // Project ordering still follows session history, independently of selection.
    assert_eq!(
        bundle_ids_by_recent_creation(&dashboard.config, &dashboard.launch_recency)[0],
        "hel"
    );
    open_new_session_wizard(&mut dashboard);
    let wizard = new_wizard(&dashboard);
    assert_eq!(wizard.profile, ProfileChoice::Profile("claude-1".into()));
    assert_eq!(wizard.target, "docker");
    assert_eq!(
        nth_bundle_key(&dashboard.config, &dashboard.launch_recency, wizard.bundle),
        "interactive-project"
    );
    captured_drawn(&mut dashboard, 140, 40);
    dashboard.handle_key(key(KeyCode::Enter));
    captured_drawn(&mut dashboard, 140, 40);
}

/// A machine no runtime runs on has no row, so the target step is kept to
/// name it and say why, even when one target is all it offers.
fn a_machine_without_a_runtime_keeps_the_target_step_and_says_why() {
    let mut config = standard_local_targets_config();
    let nas = mj_core::config::Machine::Ssh {
        ssh: SshConnection {
            host: "nas.example.test".into(),
            user: Some("dev".into()),
            identity_file: None,
            extra_args: vec![],
            os: Default::default(),
        },
        workspace_prefix: mj_core::config::DEFAULT_WORKSPACE_PREFIX.into(),
        build_cache: None,
    };
    config
        .machines
        .insert(mj_core::config::MachineId::new("nas").unwrap(), nas);
    let mut dashboard = DashboardState::new(config, State::default(), BTreeMap::new());
    open_new_session_wizard(&mut dashboard);
    crate::test_support::answer_availability(&mut dashboard, |dashboard| {
        crate::test_support::availability_answer(dashboard, &["podman", "docker"], &["nas"])
    });
    dashboard.handle_key(key(KeyCode::Enter));
    let wizard = new_wizard(&dashboard);
    assert_eq!(wizard.step, WizardStep::Target);
    assert!(!wizard.target_step_skipped);
    let target = captured_drawn(&mut dashboard, 140, 40).join("\n");
    assert!(
        target.contains("nas did not answer.") && !target.contains("Check that"),
        "{target}"
    );
}

// Hard-won: 2c467ecc9: shortened picker reasons dropped the recovery steps from blocking notices
#[test]
fn unreachable_only_target_blocking_notice_keeps_remediation() {
    let mut config = config();
    config.targets.clear();
    config.targets.insert("machine".into(), bare_ssh_target());
    config.default_targets = ["machine".to_owned()].into();
    config.machines.insert(
        mj_core::config::MachineId::new("machine").unwrap(),
        bare_ssh_machine(),
    );
    let mut dashboard = DashboardState::new(config, State::default(), BTreeMap::new());
    open_new_session_wizard(&mut dashboard);
    crate::test_support::answer_availability(&mut dashboard, |dashboard| {
        crate::test_support::availability_answer(dashboard, &[], &["machine"])
    });
    dashboard.begin_new_wizard();
    let notice = dashboard.notices.current().unwrap_or_default();
    assert!(notice.contains("Check that machine is up."), "{notice}");
}

/// On a host without Podman or Docker, localhost is the only target the
/// target step offers, so the wizard chooses it and goes from the profile
/// step to the project step. The titles count three steps, Back skips the
/// hidden step, and the review names the target.
fn new_session_skips_the_target_step_when_only_one_target_is_offered() {
    // The last session ran on podman, so the draft starts there.
    let session = stopped_session();
    let state = State {
        sessions: [(session.id.clone(), session)].into_iter().collect(),
        ..State::default()
    };
    let mut dashboard =
        DashboardState::new(standard_local_targets_config(), state, BTreeMap::new());
    open_new_session_wizard(&mut dashboard);
    assert_eq!(new_wizard(&dashboard).target, "podman");
    answer_target_checks(&mut dashboard, &["podman", "docker"]);
    let profile = captured_drawn(&mut dashboard, 140, 40).join("\n");
    assert!(profile.contains("New session · 1/3 profile"), "{profile}");

    dashboard.handle_key(key(KeyCode::Enter));
    let wizard = new_wizard(&dashboard);
    assert_eq!(wizard.step, WizardStep::ProjectDirectory);
    assert!(wizard.target_step_skipped);
    assert_eq!(wizard.target, "localhost");
    let project = captured_drawn(&mut dashboard, 140, 40).join("\n");
    assert!(
        project.contains("New session · 2/3 local project"),
        "{project}"
    );

    press_back(&mut dashboard);
    assert_eq!(new_wizard(&dashboard).step, WizardStep::Profile);

    dashboard.handle_key(key(KeyCode::Enter));
    assert_eq!(new_wizard(&dashboard).step, WizardStep::ProjectDirectory);
    dashboard.handle_paste("/work/project");
    let action = dashboard.handle_key(key(KeyCode::Enter));
    capture_action(&action);
    assert_eq!(
        action,
        DashboardAction::ValidateProjectDirectory {
            target_template_id: "localhost".into(),
            directory: "/work/project".into(),
        }
    );
    // A folder without Git commits while review is on: the review page says
    // the session will be created with review off.
    dashboard.apply_resolved_project_directory(
        &dashboard.path_input_context(),
        "/work/project",
        Ok((
            PathBuf::from("/work/project"),
            mj_core::state::ManagedWorktreeOptions::default(),
            true,
        )),
    );
    assert_eq!(new_wizard(&dashboard).step, WizardStep::Review);
    let review = captured_drawn(&mut dashboard, 140, 40).join("\n");
    assert!(review.contains("New session · 3/3 review"), "{review}");
    assert!(review.contains("Target: localhost"), "{review}");

    press_back(&mut dashboard);
    assert_eq!(new_wizard(&dashboard).step, WizardStep::ProjectDirectory);
    press_back(&mut dashboard);
    assert_eq!(new_wizard(&dashboard).step, WizardStep::Profile);
}

/// A second target the step could offer keeps the step: one that is there,
/// and one no availability answer has reached yet.
fn new_session_shows_the_target_step_when_a_second_target_may_be_chosen() {
    for podman_ready in [true, false] {
        let mut dashboard = DashboardState::new(
            standard_local_targets_config(),
            State::default(),
            BTreeMap::new(),
        );
        open_new_session_wizard(&mut dashboard);
        // A check that has not answered leaves every target offered.
        if podman_ready {
            answer_target_checks(&mut dashboard, &["docker"]);
        }
        let profile = captured_drawn(&mut dashboard, 140, 40).join("\n");
        assert!(profile.contains("New session · 1/4 profile"), "{profile}");

        dashboard.handle_key(key(KeyCode::Enter));
        let wizard = new_wizard(&dashboard);
        assert_eq!(
            wizard.step,
            WizardStep::Target,
            "podman ready: {podman_ready}"
        );
        assert!(!wizard.target_step_skipped);
        let target = captured_drawn(&mut dashboard, 140, 40).join("\n");
        assert!(target.contains("New session · 2/4 target"), "{target}");
    }
}

/// A container target is sized on the target step, so even as the only
/// target its step is shown.
fn a_lone_container_target_keeps_its_step_for_sizing() {
    let mut dashboard = DashboardState::new(config(), State::default(), BTreeMap::new());
    open_new_session_wizard(&mut dashboard);
    answer_target_checks(&mut dashboard, &[]);

    dashboard.handle_key(key(KeyCode::Enter));

    assert_eq!(new_wizard(&dashboard).step, WizardStep::Target);
    let target = captured_drawn(&mut dashboard, 140, 40).join("\n");
    assert!(target.contains("New session · 2/4 target"), "{target}");
}

/// A stopped session that opens a directory on an SSH host, with that host's
/// bare target added to the standard local ones.
fn dashboard_with_raw_ssh_session(state: SessionState) -> DashboardState {
    let mut session = stopped_session();
    session.state = state;
    session.target_template_id = "machine".into();
    session.project_directory = Some("/srv/project".into());
    let mut dashboard = dashboard_with_session(session);
    *dashboard.config = standard_local_targets_config();
    dashboard
        .config
        .targets
        .insert("machine".into(), bare_ssh_target());
    dashboard
}

/// A legacy raw session with a recovery copy lets the daemon decide whether
/// the original host is gone before offering a workspace restore.
fn resume_raw_legacy_offers_daemon_decision() {
    let mut dashboard = dashboard_with_raw_ssh_session(SessionState::Stopped);
    let action = dashboard.begin_resume_for("session-1");
    capture_action(&action);
    assert_eq!(action, DashboardAction::None);
    answer_target_checks(&mut dashboard, &[]);
    let profile = captured_drawn(&mut dashboard, 140, 40).join("\n");
    assert!(profile.contains("Resume · 1/3 profile"), "{profile}");

    dashboard.handle_key(key(KeyCode::Enter));
    let wizard = resume_wizard(&dashboard);
    assert_eq!(wizard.step, WizardStep::Target);
    assert!(!wizard.target_step_skipped);
    let target = captured_drawn(&mut dashboard, 140, 40).join("\n");
    assert!(target.contains("Resume · 2/3 new target"), "{target}");
}

/// A checkout on this machine can resume in place or move into a container,
/// so a ready podman is a second choice and the step is shown.
fn resume_shows_the_target_step_when_two_targets_suit_the_session() {
    let mut session = stopped_session();
    session.target_template_id = "localhost".into();
    session.project_directory = Some("/work/project".into());
    let mut dashboard = dashboard_with_session(session);
    *dashboard.config = standard_local_targets_config();
    let action = dashboard.begin_resume_for("session-1");
    capture_action(&action);
    assert_eq!(action, DashboardAction::None);
    answer_target_checks(&mut dashboard, &["docker"]);
    let profile = captured_drawn(&mut dashboard, 140, 40).join("\n");
    assert!(profile.contains("Resume · 1/3 profile"), "{profile}");

    dashboard.handle_key(key(KeyCode::Enter));

    let wizard = resume_wizard(&dashboard);
    assert_eq!(wizard.step, WizardStep::Target);
    assert!(!wizard.target_step_skipped);
    let target = captured_drawn(&mut dashboard, 140, 40).join("\n");
    assert!(target.contains("Resume · 2/3 new target"), "{target}");
}

/// Move uses the resume wizard's rule: a live session on an SSH host can only
/// move to a bare target there, so the step is skipped and the move is
/// prepared for that target at once.
fn move_skips_the_target_step_when_only_one_target_suits_the_session() {
    let mut dashboard = dashboard_with_raw_ssh_session(SessionState::Running);
    dashboard.focus_sessions();
    let action = dashboard.begin_move();
    capture_action(&action);
    assert_eq!(action, DashboardAction::None);
    answer_target_checks(&mut dashboard, &[]);
    let profile = captured_drawn(&mut dashboard, 140, 40).join("\n");
    assert!(profile.contains("Move · 1/2 profile"), "{profile}");

    let preparation = dashboard.handle_key(key(KeyCode::Enter));
    capture_action(&preparation);
    assert!(
        matches!(
            &preparation,
            DashboardAction::MoveSession {
                target_template_id,
                preparation_request_id: Some(_),
                ..
            } if target_template_id == "machine"
        ),
        "{preparation:?}"
    );
    let wizard = resume_wizard(&dashboard);
    assert_eq!(wizard.step, WizardStep::Review);
    assert!(wizard.target_step_skipped);
    let review = captured_drawn(&mut dashboard, 140, 40).join("\n");
    assert!(review.contains("Move · 2/2 confirm"), "{review}");
    assert!(review.contains("Target: machine"), "{review}");

    press_back(&mut dashboard);
    let wizard = resume_wizard(&dashboard);
    assert_eq!(wizard.step, WizardStep::Profile);
    assert!(
        !wizard.preparing,
        "leaving the review drops its preparation"
    );
}

/// A live checkout on this machine can also move into a ready podman, so the
/// Move wizard shows its target step.
fn move_shows_the_target_step_when_two_targets_suit_the_session() {
    let mut session = running_session();
    session.target_template_id = "localhost".into();
    session.project_directory = Some("/work/project".into());
    let mut dashboard = dashboard_with_session(session);
    *dashboard.config = standard_local_targets_config();
    dashboard.focus_sessions();
    let action = dashboard.begin_move();
    capture_action(&action);
    assert_eq!(action, DashboardAction::None);
    answer_target_checks(&mut dashboard, &["docker"]);
    let profile = captured_drawn(&mut dashboard, 140, 40).join("\n");
    assert!(profile.contains("Move · 1/3 profile"), "{profile}");

    assert_eq!(
        dashboard.handle_key(key(KeyCode::Enter)),
        DashboardAction::None
    );

    let wizard = resume_wizard(&dashboard);
    assert_eq!(wizard.step, WizardStep::Target);
    assert!(!wizard.target_step_skipped);
    let target = captured_drawn(&mut dashboard, 140, 40).join("\n");
    assert!(target.contains("Move · 2/3 new target"), "{target}");
}

/// Answers the availability check the way the dashboard loop does on a host
/// with no Docker: `docker` was never installed, `machine` did not answer,
/// and everything else is there.
fn answer_checks_without_docker(dashboard: &mut DashboardState) {
    crate::test_support::answer_availability(dashboard, |dashboard| {
        crate::test_support::availability_answer(dashboard, &["docker"], &["machine"])
    });
}

/// The machine `bare_ssh_target` runs on.
fn bare_ssh_machine() -> mj_core::config::Machine {
    let TargetTemplate::SshBare {
        ssh,
        workspace_prefix,
        ..
    } = bare_ssh_target()
    else {
        unreachable!("a bare SSH target");
    };
    mj_core::config::Machine::Ssh {
        ssh,
        workspace_prefix,
        build_cache: None,
    }
}

/// The user's rule: the pickers list only what is there. A standard runtime
/// whose engine was never installed is left out without a word; a runtime
/// whose host did not answer is left out and named under the list with the
/// reason. The step shows the same rows for New, Resume and Move.
// Hard-won: 2c467ecc9: an SSH auth or host-key failure was muted as "did not answer" in the target picker
#[test]
fn target_steps_list_only_what_is_there_and_name_an_unresponsive_host() {
    for flow in ["New session", "Resume", "Move"] {
        let mut session = if flow == "Move" {
            running_session()
        } else {
            stopped_session()
        };
        session.target_template_id = "localhost".into();
        session.project_directory = Some("/work/project".into());
        let mut dashboard = dashboard_with_session(session);
        *dashboard.config = standard_local_targets_config();
        dashboard
            .config
            .targets
            .insert("machine".into(), bare_ssh_target());
        dashboard.config.machines.insert(
            mj_core::config::MachineId::new("machine").unwrap(),
            bare_ssh_machine(),
        );
        // A second runtime on the same machine shares its one line.
        let TargetTemplate::SshBare { ssh, .. } = bare_ssh_target() else {
            unreachable!("a bare SSH target");
        };
        let container = dashboard.config.targets["podman"]
            .container()
            .unwrap()
            .clone();
        dashboard.config.targets.insert(
            "machine-podman".into(),
            TargetTemplate::SshPodman { ssh, container },
        );
        match flow {
            "New session" => {
                open_new_session_wizard(&mut dashboard);
            }
            "Resume" => {
                assert_eq!(
                    dashboard.begin_resume_for("session-1"),
                    DashboardAction::None
                );
            }
            _ => {
                dashboard.focus_sessions();
                assert_eq!(dashboard.begin_move(), DashboardAction::None);
            }
        }
        answer_checks_without_docker(&mut dashboard);
        dashboard.handle_key(key(KeyCode::Enter));
        let text = captured_drawn(&mut dashboard, 160, 40).join("\n");
        assert!(text.contains("target"), "{flow}: {text}");
        assert!(text.contains("podman"), "{flow}: {text}");
        assert!(
            text.contains("machine did not answer; not listing machine, machine-podman.")
                && !text.contains("unavailable")
                && !text.contains("Connection timed out")
                && !text.contains("Check that"),
            "{flow}: an unresponsive host is named, not listed: {text}"
        );
        assert_eq!(
            text.matches("machine did not answer").count(),
            1,
            "{flow}: the machine is named once: {text}"
        );
        assert!(
            !text.contains("docker"),
            "{flow}: a missing runtime is not listed: {text}"
        );
        assert!(
            !text.contains("Docker is not installed"),
            "{flow}: nor is its reason: {text}"
        );

        dashboard.want_availability_check();
        crate::test_support::answer_availability(&mut dashboard, |dashboard| {
            let mut answer = crate::test_support::availability_answer(dashboard, &["docker"], &[]);
            crate::test_support::publish_unreachable_machine(
                dashboard,
                &mut answer,
                "machine",
                "Permission denied (publickey).",
                "Install your public key with `ssh-copy-id dev@machine`.",
                false,
            );
            answer
        });
        let lines = dashboard.missing_target_lines();
        assert_eq!(lines.len(), 1, "{flow}: {lines:?}");
        assert!(!lines[0].routine, "{flow}: {lines:?}");
        assert!(
            lines[0]
                .text
                .contains("SSH to machine failed; not listing machine, machine-podman.")
        );
        assert!(lines[0].full.contains("Permission denied"));
        assert!(
            !dashboard
                .target_missing_line("machine")
                .unwrap()
                .contains("did not answer")
        );
        let text = captured_drawn(&mut dashboard, 160, 40).join("\n");
        assert!(text.contains("podman"), "{flow}: {text}");
        assert!(text.contains("Permission denied"), "{flow}: {text}");
        assert!(text.contains("ssh-copy-id dev@machine"), "{flow}: {text}");
        assert!(!text.contains("did not answer"), "{flow}: {text}");
    }
}

/// Moving the selection lands on the next listed target, not the next config
/// entry, because the hidden target shifts the rows.
fn selecting_a_row_skips_the_hidden_target() {
    let mut dashboard = DashboardState::new(
        standard_local_targets_config(),
        State::default(),
        BTreeMap::new(),
    );
    open_new_session_wizard(&mut dashboard);
    answer_checks_without_docker(&mut dashboard);
    dashboard.handle_key(key(KeyCode::Enter));
    // Config order is docker, localhost, podman; the rows are the last two.
    let Mode::New(wizard) = &mut dashboard.mode else {
        panic!("expected the new-session wizard");
    };
    wizard.target = "localhost".into();
    captured_drawn(&mut dashboard, 160, 40);
    dashboard.handle_key(key(KeyCode::Down));
    assert_eq!(new_wizard(&dashboard).target, "podman");
    capture_detail(
        "selection",
        "podman (the next visible row; docker is hidden)",
    );
    captured_drawn(&mut dashboard, 160, 40);
}

fn ctrl_space() -> KeyEvent {
    KeyEvent::new(KeyCode::Char(' '), KeyModifiers::CONTROL)
}

/// A bare SSH target owns the project directory, so its completions come from
/// the target's own machine rather than the controller.
#[test]
fn project_directory_completes_on_the_target_host() {
    let mut config = config();
    config.targets = BTreeMap::from([(
        "remote".into(),
        TargetTemplate::SshBare {
            ssh: SshConnection {
                host: "example.test".into(),
                user: None,
                identity_file: None,
                extra_args: vec![],
                os: Default::default(),
            },
            permissions: mj_core::config::PermissionMode::Guardian,
            workspace_prefix: PathBuf::from("workspaces"),
        },
    )]);
    let mut dashboard = DashboardState::new(config, State::default(), BTreeMap::new());
    ready_open_new_wizard(&mut dashboard);
    ready_key(&mut dashboard, key(KeyCode::Enter));
    ready_key(&mut dashboard, key(KeyCode::Enter));
    assert!(matches!(
        &dashboard.mode,
        Mode::New(wizard) if wizard.step == WizardStep::ProjectDirectory
    ));
    for character in "/srv/p".chars() {
        ready_key(&mut dashboard, key(KeyCode::Char(character)));
    }

    assert_eq!(
        ready_key(&mut dashboard, ctrl_space()),
        DashboardAction::CompletePath {
            host: CompletionHost::Target("remote".into()),
            kind: CompletionKind::Directories,
            prefix: "/srv/p".into(),
        }
    );
    dashboard.apply_path_completions(
        &dashboard.path_input_context(),
        "/srv/p",
        PathCompletion {
            candidates: vec!["/srv/project/".into(), "/srv/proxy/".into()],
            insert: Some("/srv/pro".into()),
            truncated: false,
        },
    );
    let Mode::New(wizard) = &dashboard.mode else {
        panic!("expected the project directory step");
    };
    assert_eq!(wizard.project_directory, "/srv/pro");
    assert!(wizard.project_directory.is_completing());

    ready_key(&mut dashboard, key(KeyCode::Down));
    ready_key(&mut dashboard, key(KeyCode::Enter));
    let Mode::New(wizard) = &dashboard.mode else {
        panic!("expected the project directory step");
    };
    assert_eq!(wizard.project_directory, "/srv/proxy/");
}

/// A reply that arrives after another keystroke belongs to text the field no
/// longer holds, so it is dropped without touching what was typed.
#[test]
fn stale_completion_reply_is_dropped() {
    let mut dashboard = dashboard_at_mount_editor("/opt");
    let Mode::New(wizard) = &mut dashboard.mode else {
        panic!("expected directory editor");
    };
    wizard.form.get_mut().focus(WizardControl::MountSource);
    assert!(matches!(
        ready_key(&mut dashboard, ctrl_space()),
        DashboardAction::CompletePath { .. }
    ));
    let context = dashboard.path_input_context();
    ready_key(&mut dashboard, key(KeyCode::Char('e')));

    dashboard.apply_path_completions(
        &context,
        "/opt",
        PathCompletion {
            candidates: vec!["/opt/one/".into(), "/opt/two/".into()],
            insert: Some("/opt/".into()),
            truncated: false,
        },
    );
    let Mode::New(wizard) = &dashboard.mode else {
        panic!("expected directory editor");
    };
    assert_eq!(wizard.mounts.source, "/opte");
    assert!(!wizard.mounts.source.is_completing());
}

/// A dashboard on the local project step of the New wizard, with `history`
/// already remembered for this host.
fn dashboard_at_local_project_step(history: &[&str]) -> DashboardState {
    let mut config = config();
    config.targets = BTreeMap::from([("localhost".into(), TargetTemplate::LocalBare)]);
    let mut state = State::default();
    for directory in history {
        state.remember_project_directory("local", std::path::Path::new(directory));
    }
    let mut dashboard = DashboardState::new(config, state, BTreeMap::new());
    ready_open_new_wizard(&mut dashboard);
    // localhost is the only target, so its step is passed.
    ready_key(&mut dashboard, key(KeyCode::Enter));
    assert!(
        matches!(&dashboard.mode, Mode::New(wizard) if wizard.step == WizardStep::ProjectDirectory),
        "expected the local project step"
    );
    dashboard
}

/// The row of `lines` holding `label`, panicking with the screen when it is
/// nowhere on it.
fn row_of(lines: &[String], label: &str) -> usize {
    lines
        .iter()
        .position(|line| line.contains(label))
        .unwrap_or_else(|| panic!("missing {label:?}: {lines:#?}"))
}

/// `cd ~/demo && mj`: the local project step starts with the repository `mj`
/// was started in, ahead of any remembered directory (J-10).
// Hard-won: a16ff9c6: the prefilled repository path was hidden, so Enter launched there without notice
#[test]
fn the_local_project_starts_as_the_repository_mj_was_started_in() {
    let mut config = config();
    config.targets = BTreeMap::from([("localhost".into(), TargetTemplate::LocalBare)]);
    let mut state = State::default();
    state.remember_project_directory("local", std::path::Path::new("/work/remembered"));
    let mut dashboard = DashboardState::new(config, state, BTreeMap::new());
    dashboard.set_launch_project_directory(Some("/home/me/demo".into()));
    ready_open_new_wizard(&mut dashboard);
    // localhost is the only target, so its step is passed.
    ready_key(&mut dashboard, key(KeyCode::Enter));
    let Mode::New(wizard) = &dashboard.mode else {
        panic!("expected the local project step")
    };
    assert_eq!(wizard.step, WizardStep::ProjectDirectory);
    assert_eq!(wizard.project_directory, "/home/me/demo");
    // Launch finding R1-1: the step says where the path came from, so a
    // plain Enter is a visible choice of that repository.
    let draw = |dashboard: &mut DashboardState| {
        let mut terminal = Terminal::new(TestBackend::new(140, 36)).unwrap();
        terminal.draw(|frame| render(frame, dashboard)).unwrap();
        buffer_lines(terminal.backend().buffer()).join("\n")
    };
    let step = draw(&mut dashboard);
    assert!(
        step.contains("Filled in with the repository mj was started in"),
        "{step}"
    );
    ready_key(&mut dashboard, key(KeyCode::Enter));
    dashboard.apply_project_directory_validation("/home/me/demo", Ok(()));
    assert!(matches!(&dashboard.mode, Mode::New(wizard) if wizard.step == WizardStep::Review));
    let review = draw(&mut dashboard);
    assert!(
        review.contains("/home/me/demo  (the repository mj was started in)"),
        "{review}"
    );
}

/// The step pre-fills a remembered directory, so it has to draw it with the
/// caret at its end. A value the field holds but does not show takes every
/// character typed after it and turns the path into two paths.
#[test]
fn a_remembered_project_directory_is_drawn_with_the_caret_at_its_end() {
    let mut dashboard = dashboard_at_local_project_step(&["/work/remembered"]);

    let Mode::New(wizard) = &dashboard.mode else {
        panic!("expected the local project step")
    };
    assert_eq!(wizard.project_directory, "/work/remembered");
    assert_eq!(
        wizard.project_directory.cursor(),
        "/work/remembered".len(),
        "typing must continue at the end of what is drawn"
    );

    let lines = captured_drawn(&mut dashboard, 140, 40);
    let field = row_of(&lines, "New session · 2/3 local project") + 4;
    assert!(
        lines[field].contains("/work/remembered"),
        "the field draws its value: {:?}",
        lines[field]
    );
}

/// Everything the step composes has to be on the screen. The remembered
/// directories and the key hints are the last rows it writes, so a dialog that
/// is not sized for its own field and buttons loses exactly those.
// Hard-won: ee7ee201: project details, recents, or errors were hidden under wizard controls
#[test]
fn the_project_step_draws_its_recent_list_and_error_above_the_buttons() {
    let mut dashboard = dashboard_at_local_project_step(&["/work/newer", "/work/older"]);
    for character in "/work/newer".chars() {
        ready_key(&mut dashboard, key(KeyCode::Char(character)));
    }
    ready_key(&mut dashboard, key(KeyCode::Enter));
    let Mode::New(wizard) = &dashboard.mode else {
        panic!("expected the local project step")
    };
    let typed = wizard.project_directory.to_string();
    dashboard.apply_project_directory_validation(
        &typed,
        Err("project directory does not exist or is not a directory".into()),
    );

    let lines = captured_drawn(&mut dashboard, 140, 40);
    assert_dialog_spacing(&lines, "New session", "Cancel");
    let buttons = row_of(&lines, "Cancel");
    for label in [
        "Error: project directory does not exist",
        "Recent on this host",
        "/work/older",
    ] {
        assert!(
            row_of(&lines, label) < buttons,
            "{label:?} is drawn above the button row: {lines:#?}"
        );
    }
}

fn clicking_a_recent_project_fills_the_field_and_enter_validates_it() {
    use crossterm::event::{MouseButton, MouseEvent, MouseEventKind};

    let mut dashboard = dashboard_at_local_project_step(&["/work/older", "/work/newer"]);
    if let Mode::New(wizard) = &mut dashboard.mode {
        wizard.project_directory_error = Some("previous path was invalid".into());
    }
    let lines = captured_drawn(&mut dashboard, 140, 40);
    let row = row_of(&lines, "/work/older");
    let column = lines[row].find("/work/older").unwrap();
    let column = lines[row][..column].chars().count() as u16;
    for kind in [
        MouseEventKind::Down(MouseButton::Left),
        MouseEventKind::Up(MouseButton::Left),
    ] {
        assert_eq!(
            dashboard.handle_mouse(MouseEvent {
                kind,
                column,
                row: row as u16,
                modifiers: KeyModifiers::NONE,
            }),
            DashboardAction::None
        );
        captured_drawn(&mut dashboard, 140, 40);
    }
    let Mode::New(wizard) = &dashboard.mode else {
        panic!("clicking a recent directory stays on the project step")
    };
    assert_eq!(wizard.project_directory, "/work/older");
    assert_eq!(wizard.project_directory.cursor(), "/work/older".len());
    assert_eq!(wizard.project_history_index, 1);
    assert!(wizard.project_directory_error.is_none());
    assert_eq!(
        wizard.form.borrow().focused(),
        Some(WizardControl::ProjectDirectory)
    );
    assert!(matches!(
        ready_key(&mut dashboard, key(KeyCode::Enter)),
        DashboardAction::ValidateProjectDirectory { .. }
    ));
}

/// The completion popup belongs to the dialog that owns the field: it may cover
/// the rows under the field, but the button row and the dialog's frame stay
/// readable, and no candidate is drawn on the dashboard behind the modal.
// Hard-won: 792e7ede: completion suggestions covered Cancel, Back, and Next
#[test]
fn the_completion_popup_keeps_off_the_project_steps_button_row() {
    let mut dashboard = dashboard_at_local_project_step(&[]);
    for character in "/srv/pro".chars() {
        ready_key(&mut dashboard, key(KeyCode::Char(character)));
    }
    assert_eq!(
        ready_key(&mut dashboard, ctrl_space()),
        DashboardAction::CompletePath {
            host: CompletionHost::Target("localhost".into()),
            kind: CompletionKind::Directories,
            prefix: "/srv/pro".into(),
        }
    );
    dashboard.apply_path_completions(
        &dashboard.path_input_context(),
        "/srv/pro",
        PathCompletion {
            candidates: vec!["/srv/profile/".into(), "/srv/project/".into()],
            insert: None,
            truncated: false,
        },
    );

    let lines = captured_drawn(&mut dashboard, 140, 40);
    let field = row_of(&lines, "New session · 2/3 local project") + 4;
    let buttons = row_of(&lines, "Cancel");
    assert!(
        lines[field].contains("/srv/pro"),
        "the popup leaves the field readable: {:?}",
        lines[field]
    );
    for candidate in ["/srv/profile/", "/srv/project/"] {
        let row = row_of(&lines, candidate);
        assert!(
            row > field && row < buttons,
            "{candidate} is drawn between the field and the buttons: {lines:#?}"
        );
        assert_eq!(
            lines.iter().filter(|line| line.contains(candidate)).count(),
            1,
            "{candidate} is drawn once: {lines:#?}"
        );
    }
    assert!(
        lines[buttons].contains("Back") && lines[buttons].contains("Next"),
        "the button row is whole: {:?}",
        lines[buttons]
    );
    let title = &lines[row_of(&lines, "New session · 2/3 local project")];
    let modal_left = title.chars().position(|c| c == '╭').unwrap();
    let modal_width = title
        .chars()
        .skip(modal_left + 1)
        .position(|c| c == '╮')
        .unwrap();
    assert!(
        !lines[buttons]
            .chars()
            .skip(modal_left + 1)
            .take(modal_width)
            .any(|c| c == '\u{2500}'),
        "no popup border is drawn through the buttons: {:?}",
        lines[buttons]
    );
}

/// The review's Compute row states the allocation itself; the " · " that
/// joins it to a target name in the target list does not belong there.
/// Launch campaign finding C-7.
// Hard-won: b87a404a: review rendered an empty compute value with a stray separator
#[test]
fn the_review_compute_row_does_not_start_with_a_separator() {
    let mut configuration = config();
    configuration.targets.clear();
    configuration
        .targets
        .insert("local".into(), TargetTemplate::LocalBare);
    let mut dashboard = DashboardState::new(configuration, State::default(), BTreeMap::new());
    dashboard.begin_new();
    let Mode::New(wizard) = &mut dashboard.mode else {
        panic!("new wizard")
    };
    wizard.step = WizardStep::Review;
    wizard.project_directory = "/work/main".into();
    let _ = dashboard.take_prerequisite_check();
    let context = dashboard.path_input_context();
    dashboard.apply_resolved_project_directory(
        &context,
        "/work/main",
        Ok((
            PathBuf::from("/work/main"),
            mj_core::state::ManagedWorktreeOptions {
                available: false,
                default_create: false,
            },
            false,
        )),
    );

    let lines = captured_drawn(&mut dashboard, 120, 40);
    let compute = &lines[row_of(&lines, "Compute:")];
    assert!(
        compute.contains("Compute: fixed/default resources"),
        "{compute:?}"
    );

    let Mode::New(wizard) = &mut dashboard.mode else {
        panic!("new wizard")
    };
    wizard.resource_allocation = Some(SessionResourceAllocation::Container {
        cpus: 2,
        memory_bytes: 4 * 1024 * 1024 * 1024,
    });
    let lines = captured_drawn(&mut dashboard, 120, 40);
    let compute = &lines[row_of(&lines, "Compute:")];
    assert!(compute.contains("Compute: 2 CPU / "), "{compute:?}");
}

/// Another surface or this run's own sessions can remember a project directory
/// after the dashboard loaded its state. Opening the New wizard asks for the
/// stored history again, and the project step offers what comes back.
/// Launch campaign finding C-1.
// Hard-won: 5a8c036f: a project created in one run was missing from the next picker until restart
#[test]
fn opening_the_new_wizard_refreshes_recent_projects() {
    let mut config = config();
    config.targets = BTreeMap::from([("localhost".into(), TargetTemplate::LocalBare)]);
    let mut dashboard = DashboardState::new(config, State::default(), BTreeMap::new());
    ready_open_new_wizard(&mut dashboard);
    assert_eq!(
        dashboard.take_mount_history_refresh(),
        Some(DashboardAction::LoadMountHistory)
    );
    assert_eq!(
        dashboard.take_mount_history_refresh(),
        None,
        "one open asks once"
    );
    let mut stored = State::default();
    stored.remember_project_directory("local", std::path::Path::new("/work/used-this-run"));
    dashboard.apply_mount_history(stored.mount_history);

    // localhost is the only target, so its step is passed.
    ready_key(&mut dashboard, key(KeyCode::Enter));
    let Mode::New(wizard) = &dashboard.mode else {
        panic!("expected the New wizard")
    };
    assert_eq!(wizard.step, WizardStep::ProjectDirectory);
    assert_eq!(
        wizard.project_history,
        vec![PathBuf::from("/work/used-this-run")]
    );
}

#[test]
fn recent_projects_update_an_open_picker_and_failed_discovery_has_an_explicit_retry() {
    let mut dashboard = DashboardState::new(config(), State::default(), BTreeMap::new());
    ready_open_new_wizard(&mut dashboard);
    let Mode::New(mut wizard) = std::mem::replace(&mut dashboard.mode, Mode::Dashboard) else {
        panic!("new wizard");
    };
    wizard.open_projects(&dashboard);
    dashboard.mode = Mode::New(wizard);
    assert_eq!(
        dashboard.take_project_discovery(),
        Some(DashboardAction::LoadMountHistory)
    );
    let mut history = State::default();
    history.remember_project_directory("local", std::path::Path::new("/work/discovered"));
    dashboard.apply_mount_history(history.mount_history);
    dashboard.apply_project_catalog_status(
        mj_core::project_catalog::ProjectCatalogStatus::Failed {
            errors: vec![
                format!("missing native project: {}", "stale checkout; ".repeat(100)),
                "fatal: not a git repository".into(),
            ],
        },
    );
    let Mode::New(wizard) = &dashboard.mode else {
        panic!("new wizard")
    };
    assert!(
        wizard
            .project_picker
            .entries
            .iter()
            .any(|entry| entry.source == "/work/discovered")
    );
    assert_eq!(
        wizard.project_picker.error.as_deref(),
        Some("Project discovery reported 2 errors. See daemon logs for details.")
    );
    let mut terminal = Terminal::new(TestBackend::new(120, 32)).unwrap();
    terminal
        .draw(|frame| render(frame, &mut dashboard))
        .unwrap();
    let rendered = buffer_lines(terminal.backend().buffer()).join("\n");
    assert!(
        rendered.contains("Project discovery reported 2 errors."),
        "{rendered}"
    );
    assert!(!rendered.contains("stale checkout"), "{rendered}");
    assert!(!rendered.contains("fatal:"), "{rendered}");
    activate_project_control(&mut dashboard, WizardControl::ProjectRetry);
    assert_eq!(
        dashboard.take_project_discovery(),
        Some(DashboardAction::RefreshProjects { retry: true })
    );
    assert_eq!(dashboard.take_project_discovery(), None);
}

/// Tab moves keyboard focus onto the recent directories, so each one has to
/// look different while it holds focus, including the one that is already the
/// selected directory. Launch campaign finding C-2.
// Hard-won: 8e3e20d4: focused and unfocused recent rows rendered identically
#[test]
fn a_focused_recent_project_is_drawn_differently_from_its_unfocused_self() {
    fn style_of(dashboard: &mut DashboardState, label: &str) -> ratatui::style::Style {
        let mut terminal = Terminal::new(TestBackend::new(140, 40)).expect("terminal");
        terminal
            .draw(|frame| render(frame, dashboard))
            .expect("draw");
        let buffer = terminal.backend().buffer().clone();
        let (column, row) = point(&buffer_lines(&buffer), label);
        buffer[(column, row)].style()
    }
    let labels = ["/work/newer", "/work/older"];
    let mut dashboard = dashboard_at_local_project_step(&labels);
    let unfocused = labels.map(|label| style_of(&mut dashboard, label));

    let mut checked = 0;
    for _ in 0..6 {
        ready_key(&mut dashboard, key(KeyCode::Tab));
        let Mode::New(wizard) = &dashboard.mode else {
            panic!("expected the local project step")
        };
        let Some(WizardControl::RecentProject(index)) = wizard.form.borrow().focused() else {
            continue;
        };
        let label = wizard.project_history[index].display().to_string();
        let position = labels.iter().position(|known| *known == label).unwrap();
        assert_ne!(
            style_of(&mut dashboard, &label),
            unfocused[position],
            "{label} looks the same with and without focus"
        );
        checked += 1;
    }
    assert!(checked >= 2, "Tab reaches both recent directories");
}

/// #1175: the target step is a table like the profile step, and the resize
/// keys are offered only for a target that is sized.
fn target_step_draws_a_table_and_offers_resize_keys_only_for_sized_targets() {
    let mut configuration = config();
    configuration
        .targets
        .insert("bare".into(), TargetTemplate::LocalBare);
    let (bare, podman) = ("bare", "podman");
    let mut dashboard = DashboardState::new(configuration, State::default(), BTreeMap::new());
    dashboard.begin_new();
    let draw = |dashboard: &mut DashboardState, target: &str| {
        let Mode::New(wizard) = &mut dashboard.mode else {
            panic!("new session wizard")
        };
        wizard.step = WizardStep::Target;
        wizard.target = target.to_owned();
        let mut terminal = Terminal::new(TestBackend::new(140, 32)).unwrap();
        terminal.draw(|frame| render(frame, dashboard)).unwrap();
        let lines = buffer_lines(terminal.backend().buffer());
        capture_render(140, 32, &lines);
        lines.join("\n")
    };

    let raw = draw(&mut dashboard, bare);
    assert!(raw.contains("TARGET") && raw.contains("STATUS"), "{raw}");
    assert!(!raw.contains("+ double"), "{raw}");
    assert!(!raw.contains("fixed/default resources"), "{raw}");

    let sized = draw(&mut dashboard, podman);
    assert!(!sized.contains("+ double"), "{sized}");
    assert!(
        sized.contains("CPU") && sized.contains("MEM (GiB)"),
        "{sized}"
    );
}

fn replace_resource_text(dashboard: &mut DashboardState, text: &str) {
    ready_key(dashboard, key(KeyCode::End));
    ready_key(
        dashboard,
        crossterm::event::KeyEvent::new(KeyCode::Char('u'), KeyModifiers::CONTROL),
    );
    for character in text.chars() {
        ready_key(dashboard, key(KeyCode::Char(character)));
    }
}

fn container_fields_are_underlined_before_focus_and_clickable_on_small_terminals() {
    use crossterm::event::{MouseButton, MouseEventKind};
    for (width, height) in [(140, 40), (80, 24), (60, 20)] {
        let mut dashboard = DashboardState::new(config(), State::default(), BTreeMap::new());
        ready_open_new_wizard(&mut dashboard);
        ready_key(&mut dashboard, key(KeyCode::Enter));
        let mut terminal = Terminal::new(TestBackend::new(width, height)).unwrap();
        terminal
            .draw(|frame| render(frame, &mut dashboard))
            .unwrap();
        let buffer = terminal.backend().buffer();
        let lines = buffer_lines(buffer);
        capture_render(width, height, &lines);
        capture_detail(
            "cell style",
            "CPU and MEM (GiB) inputs are underlined before focus",
        );
        let y = row_of(&lines, "MEM (GiB)") as u16 + 1;
        let (cpu_x, _) = point(&lines, "CPU");
        let (memory_x, _) = point(&lines, "MEM (GiB)");
        for (x, expected) in [
            (cpu_x, WizardControl::ResourceCpu),
            (memory_x, WizardControl::ResourceMemory),
        ] {
            assert!(
                buffer[(x, y)].modifier.contains(Modifier::UNDERLINED),
                "{width}x{height}: {lines:#?}"
            );
            dashboard.handle_mouse(mouse_at(MouseEventKind::Down(MouseButton::Left), (x, y)));
            dashboard.handle_mouse(mouse_at(MouseEventKind::Up(MouseButton::Left), (x, y)));
            assert_eq!(
                new_wizard(&dashboard).form.borrow().focused(),
                Some(expected)
            );
            assert_eq!(new_wizard(&dashboard).step, WizardStep::Target);
        }
        replace_resource_text(&mut dashboard, "12.5");
        captured_drawn(&mut dashboard, width, height);
        assert_eq!(
            new_wizard(&dashboard).resource_allocation,
            Some(SessionResourceAllocation::Container {
                cpus: 4,
                memory_bytes: (12 << 30) + (1 << 29)
            })
        );
        assert_dialog_spacing(&lines, "target", "Next");
    }
}

#[test]
fn container_memory_errors_keep_the_draft_and_refuse_submission_above_host_limits() {
    let mut dashboard = DashboardState::new(config(), State::default(), BTreeMap::new());
    dashboard.set_deployment_capacity_targets(vec![test_capacity_target()]);
    dashboard.apply_deployment_capacity(
        "local",
        Ok(Some(mj_core::targets::DeploymentCapacityUsage {
            ec2_instance_type: None,
            physical_memory: None,
            memory_pool: false,
            cpu_percent: None,
            memory_used_bytes: 0,
            memory_total_bytes: 16 << 30,
            logical_cores: 8,
            disk_total_bytes: None,
            storage: Vec::new(),
        })),
        0,
    );
    set_local_container_capacity(
        &mut dashboard,
        HostContainerSize {
            cpus: 8,
            memory_bytes: 16 << 30,
        },
        HostContainerSize {
            cpus: 0,
            memory_bytes: 0,
        },
        HostContainerSize {
            cpus: 8,
            memory_bytes: (16 << 30) * 3 / 5,
        },
        true,
    );
    ready_open_new_wizard(&mut dashboard);
    ready_key(&mut dashboard, key(KeyCode::Enter));
    ready_key(&mut dashboard, key(KeyCode::Tab));
    replace_resource_text(&mut dashboard, "9");
    assert_eq!(new_wizard(&dashboard).resource_editor.cpu.value(), "9");
    assert!(
        new_wizard(&dashboard)
            .sizing_error
            .as_ref()
            .unwrap()
            .contains("CPU exceeds")
    );
    replace_resource_text(&mut dashboard, "4");
    ready_key(&mut dashboard, key(KeyCode::Tab));
    for text in ["", "0", "NaN", "-1", "3", "20", "18446744073709551615"] {
        replace_resource_text(&mut dashboard, text);
        assert_eq!(new_wizard(&dashboard).resource_editor.memory.value(), text);
        assert!(new_wizard(&dashboard).resource_allocation.is_none());
        ready_key(&mut dashboard, key(KeyCode::Enter));
        assert_eq!(new_wizard(&dashboard).step, WizardStep::Target);
    }
    replace_resource_text(&mut dashboard, "8.5");
    assert_eq!(
        new_wizard(&dashboard).resource_allocation,
        Some(SessionResourceAllocation::Container {
            cpus: 4,
            memory_bytes: (8 << 30) + (1 << 29),
        })
    );
}

#[test]
fn invalid_resource_text_survives_back_to_profile_and_reentering_target() {
    let mut dashboard = DashboardState::new(config(), State::default(), BTreeMap::new());
    ready_open_new_wizard(&mut dashboard);
    ready_key(&mut dashboard, key(KeyCode::Enter));
    ready_key(&mut dashboard, key(KeyCode::Tab));
    replace_resource_text(&mut dashboard, "invalid");
    let Mode::New(wizard) = &mut dashboard.mode else {
        panic!("new session wizard");
    };
    wizard.form.get_mut().focus(WizardControl::Back);
    assert_eq!(
        new_wizard(&dashboard).form.borrow().focused(),
        Some(WizardControl::Back)
    );
    ready_key(&mut dashboard, key(KeyCode::Enter));
    ready_key(&mut dashboard, key(KeyCode::Enter));
    assert_eq!(new_wizard(&dashboard).step, WizardStep::Target);
    assert_eq!(
        new_wizard(&dashboard).resource_editor.cpu.value(),
        "invalid"
    );
    assert!(new_wizard(&dashboard).resource_allocation.is_none());
}

#[test]
fn late_host_limits_preserve_typed_values_and_block_an_oversized_draft() {
    let mut dashboard = DashboardState::new(config(), State::default(), BTreeMap::new());
    ready_open_new_wizard(&mut dashboard);
    ready_key(&mut dashboard, key(KeyCode::Enter));
    ready_key(&mut dashboard, key(KeyCode::Tab));
    replace_resource_text(&mut dashboard, "6");
    ready_key(&mut dashboard, key(KeyCode::Enter));
    ready_key(&mut dashboard, key(KeyCode::Enter));
    assert_eq!(new_wizard(&dashboard).step, WizardStep::Review);
    let _ = dashboard.take_prerequisite_check();
    dashboard.set_deployment_capacity_targets(vec![test_capacity_target()]);
    let sample = |cpus| {
        Ok(Some(mj_core::targets::DeploymentCapacityUsage {
            ec2_instance_type: None,
            physical_memory: None,
            memory_pool: false,
            cpu_percent: None,
            memory_used_bytes: 0,
            memory_total_bytes: 64 << 30,
            logical_cores: cpus,
            disk_total_bytes: None,
            storage: Vec::new(),
        }))
    };
    dashboard.apply_deployment_capacity("local", sample(4), 0);
    set_local_container_capacity(
        &mut dashboard,
        HostContainerSize {
            cpus: 4,
            memory_bytes: 64 << 30,
        },
        HostContainerSize {
            cpus: 0,
            memory_bytes: 0,
        },
        HostContainerSize {
            cpus: 4,
            memory_bytes: (64 << 30) * 4 / 5,
        },
        true,
    );
    let wizard = new_wizard(&dashboard);
    assert_eq!(wizard.step, WizardStep::Target);
    assert_eq!(wizard.resource_editor.cpu.value(), "6");
    assert!(wizard.resource_allocation.is_none());
    assert!(
        wizard
            .sizing_error
            .as_ref()
            .unwrap()
            .contains("CPU exceeds")
    );
    assert!(!wizard.remote_preflight_in_flight);
    ready_key(&mut dashboard, key(KeyCode::Enter));
    assert_eq!(new_wizard(&dashboard).step, WizardStep::Target);
    dashboard.apply_deployment_capacity("local", sample(8), 1);
    set_local_container_capacity(
        &mut dashboard,
        HostContainerSize {
            cpus: 8,
            memory_bytes: 64 << 30,
        },
        HostContainerSize {
            cpus: 0,
            memory_bytes: 0,
        },
        HostContainerSize {
            cpus: 8,
            memory_bytes: (64 << 30) * 4 / 5,
        },
        true,
    );
    assert_eq!(new_wizard(&dashboard).resource_editor.cpu.value(), "6");
    assert_eq!(
        new_wizard(&dashboard).resource_allocation,
        Some(SessionResourceAllocation::Container {
            cpus: 6,
            memory_bytes: 8 << 30,
        })
    );
}

fn single_raw_config() -> Config {
    let mut configuration = config();
    configuration.profiles.retain(|id, _| id == "claude-1");
    configuration.targets.clear();
    configuration
        .targets
        .insert("local".into(), TargetTemplate::LocalBare);
    configuration
}

fn single_profile_and_raw_target_create_from_project_without_confirm() {
    let mut dashboard = DashboardState::new(single_raw_config(), State::default(), BTreeMap::new());
    dashboard.begin_new();
    assert_eq!(new_wizard(&dashboard).step, WizardStep::ProjectDirectory);
    let screen = captured_drawn(&mut dashboard, 100, 30).join("\n");
    assert!(screen.contains("1/1"), "{screen}");
    assert!(screen.contains("Create"), "{screen}");
    assert!(!screen.contains("Back"), "{screen}");
    if let Mode::New(wizard) = &mut dashboard.mode {
        wizard.project_directory = "/work/project".into();
    }
    assert!(matches!(
        ready_key(&mut dashboard, key(KeyCode::Enter)),
        DashboardAction::ValidateProjectDirectory { .. }
    ));
    dashboard.apply_resolved_project_directory(
        &dashboard.path_input_context(),
        "/work/project",
        Ok((
            PathBuf::from("/work/project"),
            mj_core::state::ManagedWorktreeOptions {
                available: true,
                default_create: true,
            },
            false,
        )),
    );
    assert_eq!(new_wizard(&dashboard).step, WizardStep::Launching);
    assert!(
        !captured_drawn(&mut dashboard, 100, 30)
            .join("\n")
            .contains("Confirm")
    );
    let action = dashboard.take_prerequisite_check();
    capture_detail("action", "CreateSession with managed worktree enabled");
    assert!(matches!(
        action,
        Some(DashboardAction::CreateSession {
            create_managed_worktree: Some(true),
            ..
        })
    ));
    assert!(matches!(dashboard.mode, Mode::Dashboard));
    assert!(dashboard.take_prerequisite_check().is_none());
}

fn single_profile_keeps_container_sizing_and_confirm() {
    let mut configuration = config();
    configuration.profiles.retain(|id, _| id == "claude-1");
    let mut dashboard = DashboardState::new(configuration, State::default(), BTreeMap::new());
    ready_open_new_wizard(&mut dashboard);
    assert_eq!(new_wizard(&dashboard).step, WizardStep::Target);
    let screen = captured_drawn(&mut dashboard, 120, 30).join("\n");
    assert!(screen.contains("1/3"), "{screen}");
    assert!(!screen.contains("Back"), "{screen}");
    ready_key(&mut dashboard, key(KeyCode::Enter));
    assert_eq!(new_wizard(&dashboard).step, WizardStep::Bundle);
    captured_drawn(&mut dashboard, 120, 30);
    ready_key(&mut dashboard, key(KeyCode::Enter));
    assert_eq!(new_wizard(&dashboard).step, WizardStep::Review);
    captured_drawn(&mut dashboard, 120, 30);
}

fn single_profile_raw_resume_starts_checks_without_confirm() {
    let mut dashboard = dashboard_with_session(stopped_session());
    *dashboard.config = single_raw_config();
    let session = dashboard.state.sessions.get_mut("session-1").unwrap();
    session.project_directory = Some("/work/project".into());
    session.target_template_id = "local".into();

    let action = dashboard.begin_resume_for("session-1");
    capture_detail("action", "PreflightResumeRepositories");
    assert!(
        matches!(action, DashboardAction::PreflightResumeRepositories { .. }),
        "{action:?}"
    );
    assert_eq!(resume_wizard(&dashboard).step, WizardStep::Launching);
    assert!(dashboard.resume_preflight_in_flight());
    assert!(dashboard.take_prerequisite_check().is_none());
    assert!(
        !captured_drawn(&mut dashboard, 100, 30)
            .join("\n")
            .contains("Confirm")
    );
}

#[test]
fn raw_move_keeps_review_and_session_policy_when_both_destination_pickers_are_skipped() {
    use mj_core::subagent::SubagentPolicy;
    // An untouched Move retains the stored policy for every destination,
    // including one whose harness normalizes Native to another choice.
    for (destination, stored) in [HarnessKind::Claude, HarnessKind::Dsh]
        .into_iter()
        .flat_map(|destination| {
            [
                SubagentPolicy::Native,
                SubagentPolicy::Mjolnir {
                    orchestrators: false,
                    straightforward: None,
                    subtle: None,
                },
                SubagentPolicy::Mjolnir {
                    orchestrators: false,
                    straightforward: Some(Box::new(mj_core::config::SubagentChoice {
                        model: "gpt-6-luna".into(),
                        effort: Some("max".into()),
                    })),
                    subtle: None,
                },
            ]
            .map(|stored| (destination, stored))
        })
    {
        let mut dashboard = dashboard_with_session(running_session());
        *dashboard.config = single_raw_config();
        dashboard.config.profiles.get_mut("claude-1").unwrap().kind = destination;
        let session = dashboard.state.sessions.get_mut("session-1").unwrap();
        session.project_directory = Some("/work/project".into());
        session.target_template_id = "local".into();
        session.subagents = Some(stored.clone());

        let DashboardAction::MoveSession {
            preparation_request_id: Some(request),
            subagents: None,
            ..
        } = dashboard.begin_move()
        else {
            panic!("prepare retains session policy");
        };
        assert_eq!(resume_wizard(&dashboard).step, WizardStep::Review);
        assert_eq!(resume_wizard(&dashboard).subagents.policy, stored);
        dashboard.take_subagent_discovery();
        assert_eq!(
            resume_wizard(&dashboard).subagents.selected(),
            stored.as_choice_for(destination)
        );
        let mut preparation = move_preparation();
        preparation.active = false;
        preparation.selection.profile_id = Some("claude-1".into());
        preparation.selection.target_template_id = Some("local".into());
        assert!(dashboard.apply_move_preparation(request, preparation));
        assert!(!matches!(
            dashboard.take_prerequisite_check(),
            Some(DashboardAction::MoveSession {
                preparation_request_id: None,
                ..
            })
        ));
        captured_drawn(&mut dashboard, 100, 30);
        assert!(matches!(
            ready_key(&mut dashboard, key(KeyCode::Enter)),
            DashboardAction::MoveSession {
                preparation_request_id: None,
                subagents: None,
                ..
            }
        ));
        assert!(!matches!(
            dashboard.take_prerequisite_check(),
            Some(DashboardAction::MoveSession {
                preparation_request_id: None,
                ..
            })
        ));
    }
}

#[test]
fn raw_resume_fast_path_failure_waits_for_explicit_retry() {
    let mut session = stopped_session();
    session.project_directory = Some("/work/project".into());
    session.target_template_id = "local".into();
    let mut dashboard = dashboard_with_session(session);
    *dashboard.config = single_raw_config();
    assert!(matches!(
        dashboard.begin_resume_for("session-1"),
        DashboardAction::PreflightResumeRepositories { .. }
    ));
    let first_generation = dashboard.session_preflight_generation();
    captured_drawn(&mut dashboard, 100, 30);
    dashboard.fail_resume_preflight("network unavailable".into());
    let screen = captured_drawn(&mut dashboard, 100, 30).join("\n");
    assert!(screen.contains("network unavailable"), "{screen}");
    assert!(screen.contains("Retry"), "{screen}");
    assert!(!screen.contains("confirm"), "{screen}");
    assert!(dashboard.take_prerequisite_check().is_none());
    assert!(matches!(
        ready_key(&mut dashboard, key(KeyCode::Enter)),
        DashboardAction::PreflightResumeRepositories { .. }
    ));
    assert_ne!(dashboard.session_preflight_generation(), first_generation);
    assert!(dashboard.resume_preflight_in_flight());
    assert!(resume_wizard(&dashboard).preflight_error.is_none());
}

#[test]
fn move_combobox_mouse_selection_preserves_record_until_explicit_commit_and_reprepares() {
    use crossterm::event::{MouseButton, MouseEventKind};
    use mj_core::subagent::SubagentPolicy;
    for (width, height) in [(120, 40), (80, 32), (60, 24)] {
        let mut session = running_session();
        session.project_directory = Some("/work/project".into());
        session.target_template_id = "local".into();
        session.subagents = Some(SubagentPolicy::Mjolnir {
            orchestrators: false,
            straightforward: None,
            subtle: None,
        });
        let mut dashboard = dashboard_with_session(session);
        *dashboard.config = single_raw_config();
        let DashboardAction::MoveSession {
            preparation_request_id: Some(request),
            subagents: None,
            ..
        } = dashboard.begin_move()
        else {
            panic!("prepare");
        };
        let mut preparation = move_preparation();
        preparation.selection.profile_id = Some("claude-1".into());
        preparation.selection.target_template_id = Some("local".into());
        dashboard.apply_move_preparation(request, preparation);
        let Mode::Resume(wizard) = &mut dashboard.mode else {
            panic!("move");
        };
        wizard.form.get_mut().focus(WizardControl::Subagents);
        let lines = captured_drawn(&mut dashboard, width, height);
        let (label_x, y) = point(&lines, "Sub-agents");
        for kind in [
            MouseEventKind::Down(MouseButton::Left),
            MouseEventKind::Up(MouseButton::Left),
        ] {
            dashboard.handle_mouse(mouse_at(kind, (label_x + 12, y)));
            captured_drawn(&mut dashboard, width, height);
        }
        assert!(
            resume_wizard(&dashboard)
                .subagents
                .combo
                .is_open(WizardControl::Subagents),
            "{width}: {lines:#?}"
        );
        dashboard.handle_key(key(KeyCode::Up));
        captured_drawn(&mut dashboard, width, height);
        dashboard.handle_key(key(KeyCode::Esc));
        assert_eq!(
            resume_wizard(&dashboard).subagents.policy,
            SubagentPolicy::Mjolnir {
                orchestrators: false,
                straightforward: None,
                subtle: None
            }
        );
        assert!(
            resume_wizard(&dashboard).preparation.is_some(),
            "dismissing preview keeps preparation"
        );
        let lines = captured_drawn(&mut dashboard, width, height);
        let (label_x, y) = point(&lines, "Sub-agents");
        for kind in [
            MouseEventKind::Down(MouseButton::Left),
            MouseEventKind::Up(MouseButton::Left),
        ] {
            dashboard.handle_mouse(mouse_at(kind, (label_x + 12, y)));
            captured_drawn(&mut dashboard, width, height);
        }
        let lines = captured_drawn(&mut dashboard, width, height);
        let (x, y) = point(&lines, "Native");
        for kind in [
            MouseEventKind::Down(MouseButton::Left),
            MouseEventKind::Up(MouseButton::Left),
        ] {
            dashboard.handle_mouse(mouse_at(kind, (x + 1, y)));
            captured_drawn(&mut dashboard, width, height);
        }
        assert_eq!(
            resume_wizard(&dashboard).subagents.policy,
            SubagentPolicy::Native
        );
        assert!(resume_wizard(&dashboard).preparation.is_none());
        assert_eq!(
            dashboard.state.sessions["session-1"].subagents,
            Some(SubagentPolicy::Mjolnir {
                orchestrators: false,
                straightforward: None,
                subtle: None
            }),
            "draft does not change recorded policy"
        );
        let Some(DashboardAction::MoveSession {
            subagents: Some(SubagentPolicy::Native),
            preparation_request_id: Some(request),
            ..
        }) = dashboard.take_prerequisite_check()
        else {
            panic!("the committed Native choice must reach preparation");
        };
        // Hard-won: 5390a50d: the displayed Native choice was sealed as an omitted override.
        let mut wrong = move_preparation();
        wrong.selection.profile_id = Some("claude-1".into());
        wrong.selection.target_template_id = Some("local".into());
        assert!(dashboard.apply_move_preparation(request, wrong.clone()));
        if let Mode::Resume(wizard) = &mut dashboard.mode {
            wizard.form.get_mut().focus(WizardControl::Submit);
        }
        let DashboardAction::MoveSession {
            subagents: Some(SubagentPolicy::Native),
            preparation_request_id: Some(retry),
            ..
        } = ready_key(&mut dashboard, key(KeyCode::Enter))
        else {
            panic!("a preparation that lost Native must be prepared again");
        };
        wrong.selection.subagents = Some(SubagentPolicy::Native);
        assert!(dashboard.apply_move_preparation(retry, wrong));
        if let Mode::Resume(wizard) = &mut dashboard.mode {
            wizard.form.get_mut().focus(WizardControl::Submit);
        }
        assert!(matches!(
            ready_key(&mut dashboard, key(KeyCode::Enter)),
            DashboardAction::MoveSession {
                subagents: Some(SubagentPolicy::Native),
                preparation_request_id: None,
                ..
            }
        ));
    }
}

#[test]
fn golden_project_picker() {
    for (label, run) in [
        (
            "recent_mount_list_filters_attached_sources_and_scrolls",
            recent_mount_list_filters_attached_sources_and_scrolls as fn(),
        ),
        (
            "project_picker_skips_empty_saved_projects_and_offers_github_from_recent",
            project_picker_skips_empty_saved_projects_and_offers_github_from_recent as fn(),
        ),
        (
            "saved_projects_show_every_source_of_the_selection_and_stack_add_and_remove",
            saved_projects_show_every_source_of_the_selection_and_stack_add_and_remove,
        ),
        (
            "project_picker_url_enter_creates_one_repository_and_advances_to_review",
            project_picker_url_enter_creates_one_repository_and_advances_to_review,
        ),
        (
            "project_picker_multiple_sources_wait_for_submit_and_remove_selected",
            project_picker_multiple_sources_wait_for_submit_and_remove_selected,
        ),
        (
            "project_picker_github_search_chooses_the_keyboard_selected_result",
            project_picker_github_search_chooses_the_keyboard_selected_result,
        ),
        (
            "project_picker_multiple_discovery_selection_toggles_members_and_can_change_primary",
            project_picker_multiple_discovery_selection_toggles_members_and_can_change_primary,
        ),
        (
            "project_picker_mouse_tabs_and_single_repository_choice_work_on_small_terminals",
            project_picker_mouse_tabs_and_single_repository_choice_work_on_small_terminals,
        ),
        (
            "project_picker_url_or_path_submits_a_local_repository_path",
            project_picker_url_or_path_submits_a_local_repository_path,
        ),
        (
            "project_picker_results_remain_visible_with_multiple_selected_repositories",
            project_picker_results_remain_visible_with_multiple_selected_repositories,
        ),
        (
            "project_picker_mouse_multiple_toggle_and_url_add_keep_input_above_actions",
            project_picker_mouse_multiple_toggle_and_url_add_keep_input_above_actions,
        ),
        (
            "directory_completion_lists_every_candidate_and_selects_with_keys",
            directory_completion_lists_every_candidate_and_selects_with_keys,
        ),
        (
            "clicking_a_recent_project_fills_the_field_and_enter_validates_it",
            clicking_a_recent_project_fills_the_field_and_enter_validates_it,
        ),
    ] {
        capture_scenario(label, run);
    }
    mj_core::golden::assert_golden(
        env!("CARGO_MANIFEST_DIR"),
        "project-picker",
        &take_golden_output(),
    );
}

#[test]
fn golden_profile_picker_table() {
    for (label, run) in [
        (
            "new_session_remembers_provider_expansion",
            new_session_remembers_provider_expansion as fn(),
        ),
        (
            "new_session_profile_step_aligns_its_columns",
            new_session_profile_step_aligns_its_columns as fn(),
        ),
        (
            "new_session_profile_step_shows_weekly_and_five_hour_percentages",
            new_session_profile_step_shows_weekly_and_five_hour_percentages,
        ),
        (
            "resume_profile_step_aligns_its_columns",
            resume_profile_step_aligns_its_columns,
        ),
        (
            "a_missing_profile_is_left_out_of_the_profile_step_and_named",
            a_missing_profile_is_left_out_of_the_profile_step_and_named,
        ),
    ] {
        capture_scenario(label, run);
    }
    mj_core::golden::assert_golden(
        env!("CARGO_MANIFEST_DIR"),
        "profile-picker-table",
        &take_golden_output(),
    );
}

fn new_session_remembers_provider_expansion() {
    let mut dashboard = dashboard_with_session(running_session());
    open_new_session_wizard(&mut dashboard);
    assert!(new_wizard(&dashboard).expanded_providers.is_empty());
    assert_eq!(
        new_wizard(&dashboard)
            .selected_profile_id(&dashboard)
            .as_deref(),
        Some("codex-1")
    );
    captured_drawn(&mut dashboard, 120, 30);
    // Expand a different provider from the recent launch's OPENAI selection.
    ready_key(&mut dashboard, key(KeyCode::Up));
    ready_key(&mut dashboard, key(KeyCode::Right));
    let expanded = new_wizard(&dashboard).expanded_providers.clone();
    assert!(!expanded.is_empty());
    // Move onto a concrete profile, then reopen: its provider stays expanded.
    ready_key(&mut dashboard, key(KeyCode::Right));
    ready_key(&mut dashboard, key(KeyCode::Esc));
    open_new_session_wizard(&mut dashboard);
    assert_eq!(new_wizard(&dashboard).expanded_providers, expanded);
    captured_drawn(&mut dashboard, 120, 30);
    ready_key(&mut dashboard, key(KeyCode::Up));
    ready_key(&mut dashboard, key(KeyCode::Left));
    ready_key(&mut dashboard, key(KeyCode::Esc));
    open_new_session_wizard(&mut dashboard);
    assert!(new_wizard(&dashboard).expanded_providers.is_empty());
    assert!(
        new_wizard(&dashboard)
            .effective_expanded_providers(&dashboard)
            .is_empty()
    );
    captured_drawn(&mut dashboard, 120, 30);
}

fn new_session_wizard_keeps_its_frame_across_steps() {
    for (width, height) in [(140, 40), (60, 22)] {
        let mut dashboard = dashboard_with_session(stopped_session());
        dashboard.begin_new_wizard();
        let mut frame_bounds = None;
        for step in [
            WizardStep::Profile,
            WizardStep::Target,
            WizardStep::Bundle,
            WizardStep::NewBundle,
            WizardStep::ProjectDirectory,
            WizardStep::Review,
            WizardStep::Mounts,
            WizardStep::Launching,
        ] {
            let Mode::New(wizard) = &mut dashboard.mode else {
                unreachable!()
            };
            wizard.step = step;
            *wizard.form.borrow_mut() = Dialog::new();
            // Hard-won: ee7ee2012: wizard steps moved and resized the frame around their content.
            let lines = captured_drawn(&mut dashboard, width, height);
            let title = match step {
                WizardStep::NewBundle => "Choose a project",
                WizardStep::Mounts => "Add attached directory",
                WizardStep::Launching => "Creating session",
                _ => "New session",
            };
            let top = row_of(&lines, title);
            let left = lines[top].chars().position(|c| c == '╭').unwrap();
            let right = lines[top]
                .chars()
                .collect::<Vec<_>>()
                .iter()
                .rposition(|&c| c == '╮')
                .unwrap();
            let bottom = (top + 1..lines.len())
                .find(|&y| lines[y].chars().nth(left) == Some('╰'))
                .unwrap();
            let bounds = (left, top, right - left + 1, bottom - top + 1);
            assert_eq!(*frame_bounds.get_or_insert(bounds), bounds, "{step:?}");
            assert!(bounds.2 <= 84 && bounds.3 <= 24);
        }
    }
}

fn new_review_allows_mjolnir_guardian_on_raw_hosts() {
    let build = |with_podman: bool| {
        let mut configuration = config();
        configuration.profiles = BTreeMap::from([(
            "kimi-1".into(),
            HarnessProfile::new(HarnessKind::Kimi, PathBuf::from("/profiles/kimi")),
        )]);
        let podman = config().targets["podman"].clone();
        configuration.targets = BTreeMap::from([("localhost".into(), TargetTemplate::LocalBare)]);
        if with_podman {
            configuration.targets.insert("podman".into(), podman);
        }
        let mut dashboard = DashboardState::new(configuration, State::default(), BTreeMap::new());
        dashboard.begin_new();
        let Mode::New(wizard) = &mut dashboard.mode else {
            panic!("new session wizard")
        };
        wizard.project_directory.set_value("/home/me/project");
        wizard.target = "localhost".into();
        wizard.profile_step_skipped = false;
        wizard.target_step_skipped = false;
        wizard.step = WizardStep::Review;
        dashboard
    };
    let draw = |dashboard: &mut DashboardState| {
        let mut terminal = Terminal::new(TestBackend::new(140, 32)).unwrap();
        terminal.draw(|frame| render(frame, dashboard)).unwrap();
        let lines = buffer_lines(terminal.backend().buffer());
        capture_render(140, 32, &lines);
        lines.join("\n")
    };

    for with_podman in [false, true] {
        let mut dashboard = build(with_podman);
        let screen = draw(&mut dashboard);
        assert!(screen.contains("kimi-1"), "{screen}");
        assert!(!screen.contains("sandbox"), "{screen}");
        assert!(!screen.contains("runs directly on the host"), "{screen}");
    }
}

fn resume_review_allows_mjolnir_guardian_on_raw_hosts() {
    let mut session = stopped_session();
    session.target_template_id = "localhost".into();
    session.project_directory = Some("/work/project".into());
    session.harness_kind = HarnessKind::Kimi;
    session.last_profile = "kimi-1".into();
    let mut dashboard = dashboard_with_session(session);
    *dashboard.config = standard_local_targets_config();
    dashboard.config.profiles = BTreeMap::from([(
        "kimi-1".into(),
        HarnessProfile::new(HarnessKind::Kimi, PathBuf::from("/profiles/kimi")),
    )]);
    let action = dashboard.begin_resume_for("session-1");
    capture_action(&action);
    answer_target_checks(&mut dashboard, &[]);
    let localhost = dashboard
        .config
        .targets
        .keys()
        .position(|id| id == "localhost")
        .unwrap();
    {
        let Mode::Resume(wizard) = &mut dashboard.mode else {
            panic!("resume wizard")
        };
        wizard.target = localhost;
        wizard.profile_step_skipped = false;
        wizard.target_step_skipped = false;
        wizard.step = WizardStep::Review;
    }
    let review = captured_drawn(&mut dashboard, 140, 40).join("\n");
    assert!(review.contains("kimi-1"), "{review}");
    assert!(!review.contains("sandbox"), "{review}");
}

fn move_recovery_review_shows_checkpoint_time() {
    let mut dashboard = dashboard_with_session(running_session());
    let request_id = open_move_review(&mut dashboard);
    let mut preparation = move_preparation();
    preparation.source_recovery = Some(mj_core::state::MoveRecoveryNotice {
        created_at: "2026-12-04T12:00:00Z".into(),
        live_checkpoint: true,
    });
    assert!(dashboard.apply_move_preparation(request_id, preparation));
    let lines = captured_drawn(&mut dashboard, 140, 40).join("\n");
    assert!(lines.contains("2026-12-04T12:00:00Z"), "{lines}");
}

#[test]
fn golden_wizard_target_step() {
    for (label, run) in [
        (
            "move_recovery_review_shows_checkpoint_time",
            move_recovery_review_shows_checkpoint_time as fn(),
        ),
        (
            "new_review_allows_mjolnir_guardian_on_raw_hosts",
            new_review_allows_mjolnir_guardian_on_raw_hosts as fn(),
        ),
        (
            "resume_review_allows_mjolnir_guardian_on_raw_hosts",
            resume_review_allows_mjolnir_guardian_on_raw_hosts,
        ),
        (
            "new_session_wizard_keeps_its_frame_across_steps",
            new_session_wizard_keeps_its_frame_across_steps as fn(),
        ),
        (
            "new_session_prefers_interactive_choices_over_newer_unattended_sessions",
            new_session_prefers_interactive_choices_over_newer_unattended_sessions,
        ),
        (
            "new_session_skips_the_target_step_when_only_one_target_is_offered",
            new_session_skips_the_target_step_when_only_one_target_is_offered,
        ),
        (
            "a_machine_without_a_runtime_keeps_the_target_step_and_says_why",
            a_machine_without_a_runtime_keeps_the_target_step_and_says_why,
        ),
        (
            "new_session_shows_the_target_step_when_a_second_target_may_be_chosen",
            new_session_shows_the_target_step_when_a_second_target_may_be_chosen,
        ),
        (
            "a_lone_container_target_keeps_its_step_for_sizing",
            a_lone_container_target_keeps_its_step_for_sizing,
        ),
        (
            "resume_raw_legacy_offers_daemon_decision",
            resume_raw_legacy_offers_daemon_decision,
        ),
        (
            "resume_shows_the_target_step_when_two_targets_suit_the_session",
            resume_shows_the_target_step_when_two_targets_suit_the_session,
        ),
        (
            "move_skips_the_target_step_when_only_one_target_suits_the_session",
            move_skips_the_target_step_when_only_one_target_suits_the_session,
        ),
        (
            "move_shows_the_target_step_when_two_targets_suit_the_session",
            move_shows_the_target_step_when_two_targets_suit_the_session,
        ),
        (
            "selecting_a_row_skips_the_hidden_target",
            selecting_a_row_skips_the_hidden_target,
        ),
        (
            "target_step_draws_a_table_and_offers_resize_keys_only_for_sized_targets",
            target_step_draws_a_table_and_offers_resize_keys_only_for_sized_targets,
        ),
        (
            "container_fields_are_underlined_before_focus_and_clickable_on_small_terminals",
            container_fields_are_underlined_before_focus_and_clickable_on_small_terminals,
        ),
    ] {
        capture_scenario(label, run);
    }
    mj_core::golden::assert_golden(
        env!("CARGO_MANIFEST_DIR"),
        "wizard-target-step",
        &take_golden_output(),
    );
}

#[test]
fn golden_single_choice_fast_paths() {
    for (label, run) in [
        (
            "single_profile_and_raw_target_create_from_project_without_confirm",
            single_profile_and_raw_target_create_from_project_without_confirm as fn(),
        ),
        (
            "single_profile_keeps_container_sizing_and_confirm",
            single_profile_keeps_container_sizing_and_confirm,
        ),
        (
            "single_profile_raw_resume_starts_checks_without_confirm",
            single_profile_raw_resume_starts_checks_without_confirm,
        ),
    ] {
        capture_scenario(label, run);
    }
    mj_core::golden::assert_golden(
        env!("CARGO_MANIFEST_DIR"),
        "single-choice-fast-paths",
        &take_golden_output(),
    );
}

#[test]
fn oracle_choice_stays_available_when_delegation_is_none() {
    let mut config = config();
    config.subagents.oracle = vec![mj_core::config::SubagentChoice {
        model: "advisor".into(),
        effort: None,
    }];
    let mut draft = subagents::SubagentDraft::new(mj_core::subagent::SubagentPolicy::None);
    let profile = config.profiles.keys().next().unwrap().clone();
    draft.update_choices(&profile, &config);
    assert!(draft.oracle_available());
    assert_eq!(
        draft.apply(&Interaction::ComboBoxCommit(WizardControl::Oracle, 1)),
        Some(true)
    );
    assert!(!draft.oracle);
    assert_eq!(draft.policy, mj_core::subagent::SubagentPolicy::None);
    let override_choice = config.subagents.oracle.pop();
    let mut override_draft = subagents::SubagentDraft::new(mj_core::subagent::SubagentPolicy::None)
        .with_oracle(true, override_choice);
    override_draft.update_choices(&profile, &config);
    assert!(override_draft.oracle_available());
    config.subagents.oracle = override_draft.oracle_choice.clone().into_iter().collect();
    let mut state = State::default();
    state.last_oracle_choices.insert(profile, false);
    let mut dashboard = DashboardState::new(config, state, BTreeMap::new());
    dashboard.begin_new_wizard();
    let Mode::New(wizard) = &dashboard.mode else {
        panic!("new wizard");
    };
    assert!(!wizard.subagents.oracle);
}

#[test]
fn golden_create_delegation_availability_and_submission() {
    use mj_core::config::SubagentChoice;
    use mj_core::subagent::SubagentPolicy;
    let mut output = String::new();
    for configured in [false, true] {
        let mut dashboard = dashboard_with_session(stopped_session());
        if configured {
            let choice = SubagentChoice {
                model: "model".into(),
                effort: None,
            };
            dashboard.config.subagents.primary = vec![choice.clone()];
            dashboard.config.subagents.straightforward = vec![choice.clone()];
            dashboard.config.subagents.subtle = vec![choice];
            dashboard.config.subagents.oracle = vec![SubagentChoice {
                model: "advisor".into(),
                effort: Some("high".into()),
            }];
        }
        dashboard.begin_new_wizard();
        let Mode::New(wizard) = &mut dashboard.mode else {
            panic!("new");
        };
        wizard.step = WizardStep::Review;
        dashboard.take_subagent_discovery();
        let Mode::New(wizard) = &mut dashboard.mode else {
            unreachable!()
        };
        assert_eq!(
            wizard.subagents.policy,
            if configured {
                SubagentPolicy::Mjolnir {
                    orchestrators: false,
                    straightforward: None,
                    subtle: None,
                }
            } else {
                SubagentPolicy::Native
            }
        );
        let screen = drawn(&mut dashboard, 140, 40).join("\n");
        assert!(screen.contains("Sub-agents"));
        if !configured {
            assert!(screen.contains("Set up Mjolnir sub-agents"));
        }
        output.push_str(&format!("=== configured={configured} ===\n{screen}\n"));
        let Mode::New(wizard) = &dashboard.mode else {
            unreachable!()
        };
        let DashboardAction::CreateSession { subagents, .. } =
            dashboard.create_session_action_without_closing(wizard)
        else {
            panic!("create");
        };
        assert_eq!(subagents, None);
        if configured {
            let Mode::New(wizard) = &mut dashboard.mode else {
                unreachable!()
            };
            wizard.form.borrow_mut().focus(WizardControl::Orchestrators);
            drawn(&mut dashboard, 140, 40);
            dashboard.handle_key(key(KeyCode::Char(' ')));
            dashboard.take_subagent_discovery();
            let wizard = new_wizard(&dashboard);
            let DashboardAction::CreateSession {
                subagents: Some(policy),
                ..
            } = dashboard.create_session_action_without_closing(wizard)
            else {
                panic!("orchestrator opt-in must submit the delegation policy");
            };
            assert!(policy.orchestrators_enabled());
            let screen = drawn(&mut dashboard, 140, 40).join("\n");
            assert!(screen.contains("Orchestrators"));
            output.push_str(&format!("=== orchestrators enabled ===\n{screen}\n"));
        }
        // None is available even without configured Mjolnir models.
        let Mode::New(wizard) = &mut dashboard.mode else {
            unreachable!()
        };
        wizard.form.borrow_mut().focus(WizardControl::Subagents);
        drawn(&mut dashboard, 140, 40);
        dashboard.handle_key(key(KeyCode::Enter));
        dashboard.handle_key(key(KeyCode::End));
        let screen = drawn(&mut dashboard, 140, 40).join("\n");
        output.push_str(&format!(
            "=== configured={configured}, selecting None ===\n{screen}\n"
        ));
        dashboard.handle_key(key(KeyCode::Enter));
        dashboard.take_subagent_discovery();
        let Mode::New(wizard) = &dashboard.mode else {
            unreachable!()
        };
        let action = dashboard.create_session_action_without_closing(wizard);
        assert!(
            matches!(
                &action,
                DashboardAction::CreateSession {
                    subagents: Some(SubagentPolicy::None),
                    ..
                }
            ),
            "{action:?}"
        );
        output.push_str(&format!("action: {action:?}\n"));
        // The remembered selection must survive opening another draft.
        dashboard
            .state
            .last_subagent_policies
            .insert(String::new(), SubagentPolicy::None);
        dashboard.begin_new_wizard();
        dashboard.take_subagent_discovery();
        assert_eq!(
            new_wizard(&dashboard).subagents.policy,
            SubagentPolicy::None
        );
    }
    // DSH has sub-agents of its own, so Native is offered. Create starts on
    // the remembered choice, falls back to Native when a remembered Mjolnir is
    // unconfigured, and submits what it shows.
    let mjolnir = SubagentPolicy::Mjolnir {
        orchestrators: false,
        straightforward: None,
        subtle: None,
    };
    for (remembered, configured, expected) in [
        (SubagentPolicy::Native, true, SubagentPolicy::Native),
        (mjolnir.clone(), true, mjolnir.clone()),
        (mjolnir.clone(), false, SubagentPolicy::Native),
    ] {
        let mut dashboard = dashboard_with_session(stopped_session());
        dashboard.config.profiles.get_mut("codex-1").unwrap().kind = HarnessKind::Dsh;
        if configured {
            dashboard.config.subagents.straightforward = vec![SubagentChoice {
                model: "model".into(),
                effort: None,
            }];
        }
        dashboard
            .state
            .last_subagent_policies
            .insert(String::new(), remembered.clone());
        dashboard.begin_new_wizard();
        let dsh = ProfileChoice::Profile("codex-1".into());
        let Mode::New(wizard) = &mut dashboard.mode else {
            panic!("new");
        };
        wizard.set_profile_choice(dsh);
        wizard.step = WizardStep::Review;
        dashboard.take_subagent_discovery();
        assert_eq!(new_wizard(&dashboard).subagents.selected(), expected);
        assert_eq!(
            new_wizard(&dashboard).subagents.policies(),
            ["Native", "Mjolnir", "None"]
        );
        let Mode::New(wizard) = &mut dashboard.mode else {
            unreachable!()
        };
        wizard.form.borrow_mut().focus(WizardControl::Subagents);
        drawn(&mut dashboard, 140, 40);
        dashboard.handle_key(key(KeyCode::Enter));
        let screen = drawn(&mut dashboard, 140, 40).join("\n");
        output.push_str(&format!(
            "=== DSH, remembered {remembered:?}, configured={configured} ===\n{screen}\n"
        ));
        dashboard.handle_key(key(KeyCode::Enter));
        let Mode::New(wizard) = &dashboard.mode else {
            unreachable!()
        };
        let DashboardAction::CreateSession { subagents, .. } =
            dashboard.create_session_action_without_closing(wizard)
        else {
            panic!("create");
        };
        assert_eq!(subagents, Some(expected));
    }
    mj_core::golden::assert_golden(env!("CARGO_MANIFEST_DIR"), "create-delegation", &output);
}

#[test]
fn move_unconfigured_delegation_retains_none_until_changed() {
    use mj_core::subagent::SubagentPolicy;
    let mut session = running_session();
    session.project_directory = Some("/work/project".into());
    session.target_template_id = "local".into();
    session.subagents = Some(SubagentPolicy::None);
    let mut dashboard = dashboard_with_session(session);
    *dashboard.config = single_raw_config();
    dashboard.begin_move();
    dashboard.take_subagent_discovery();
    let Mode::Resume(wizard) = &mut dashboard.mode else {
        panic!("move");
    };
    assert_eq!(wizard.subagents.policy, SubagentPolicy::None);
    assert!(
        wizard
            .subagents
            .unavailable_reason()
            .unwrap()
            .contains("Settings")
    );
    assert!(!wizard.subagents.select_policy(1));
    let Mode::Resume(wizard) = &dashboard.mode else {
        unreachable!()
    };
    assert!(wizard.subagent_change(&dashboard).is_none());
    assert!(
        drawn(&mut dashboard, 140, 40)
            .join("\n")
            .contains("Set up Mjolnir sub-agents")
    );
}

#[test]
fn delegation_rejects_disabled_mjolnir_on_create_and_move() {
    use mj_core::subagent::SubagentPolicy;
    let mut draft = subagents::SubagentDraft::new(SubagentPolicy::Native);
    let mut config = config();
    draft.update_choices("claude-1", &config);
    assert!(!draft.select_policy(1));
    assert!(draft.unavailable_reason().unwrap().contains("Settings"));
    config.profiles.get_mut("claude-1").unwrap().kind = HarnessKind::Kimi;
    draft.update_choices("claude-1", &config);
    assert!(!draft.select_policy(1));
    assert!(
        draft
            .unavailable_reason()
            .unwrap()
            .contains("Claude, Codex, DSH, or OpenCode")
    );
    // DSH has native sub-agents now, so it lists all three and keeps Native.
    // Unconfigured Mjolnir stays disabled.
    config.profiles.get_mut("claude-1").unwrap().kind = HarnessKind::Dsh;
    draft.update_choices("claude-1", &config);
    assert_eq!(draft.policies(), ["Native", "Mjolnir", "None"]);
    assert_eq!(draft.enabled_policies(), [true, false, true]);
    assert_eq!(draft.selected(), SubagentPolicy::Native);
    assert!(!draft.select_policy(1));
    assert!(draft.select_policy(2));
    assert_eq!(draft.selected(), SubagentPolicy::None);
    // Antigravity has no native sub-agents of its own, so Native reads as None.
    config.profiles.get_mut("claude-1").unwrap().kind = HarnessKind::Antigravity;
    draft.update_choices("claude-1", &config);
    assert_eq!(draft.policies(), ["Mjolnir", "None"]);
    assert_eq!(draft.enabled_policies(), [false, true]);
    assert_eq!(draft.selected(), SubagentPolicy::None);
    assert!(!draft.select_policy(0));
    assert!(
        !draft.select_policy(1),
        "Native shown as None is already None"
    );
    assert_eq!(draft.selected(), SubagentPolicy::None);
}

// Hard-won: P2 review: changing Create's profile stranded remembered Mjolnir on an unsupported harness.
#[test]
fn create_delegation_tracks_profile_availability_in_both_directions() {
    use mj_core::config::SubagentChoice;
    use mj_core::subagent::SubagentPolicy;
    let mut dashboard = dashboard_with_session(stopped_session());
    let choice = SubagentChoice {
        model: "model".into(),
        effort: None,
    };
    dashboard.config.subagents.straightforward = vec![choice.clone()];
    dashboard.config.subagents.subtle = vec![choice];
    dashboard.config.profiles.get_mut("claude-1").unwrap().kind = HarnessKind::Grok;
    dashboard.state.last_subagent_policies.insert(
        "codex-1".into(),
        SubagentPolicy::Mjolnir {
            orchestrators: false,
            straightforward: Some(Box::new(SubagentChoice {
                model: "codex-model".into(),
                effort: None,
            })),
            subtle: None,
        },
    );
    dashboard.state.last_subagent_policies.insert(
        "claude-1".into(),
        SubagentPolicy::Mjolnir {
            orchestrators: false,
            straightforward: Some(Box::new(SubagentChoice {
                model: "grok-model".into(),
                effort: None,
            })),
            subtle: None,
        },
    );
    dashboard.begin_new_wizard();
    let supported = ProfileChoice::Profile("codex-1".into());
    let unsupported = ProfileChoice::Profile("claude-1".into());
    for (profile, expected) in [
        (
            supported.clone(),
            SubagentPolicy::Mjolnir {
                orchestrators: false,
                straightforward: Some(Box::new(SubagentChoice {
                    model: "codex-model".into(),
                    effort: None,
                })),
                subtle: None,
            },
        ),
        (unsupported.clone(), SubagentPolicy::Native),
        (
            supported.clone(),
            SubagentPolicy::Mjolnir {
                orchestrators: false,
                straightforward: Some(Box::new(SubagentChoice {
                    model: "codex-model".into(),
                    effort: None,
                })),
                subtle: None,
            },
        ),
    ] {
        let Mode::New(wizard) = &mut dashboard.mode else {
            panic!("new");
        };
        wizard.set_profile_choice(profile);
        dashboard.take_subagent_discovery();
        let Mode::New(wizard) = &dashboard.mode else {
            unreachable!()
        };
        assert_eq!(wizard.subagents.policy, expected);
        assert!(wizard.subagents.error().is_none());
    }
    // A same-profile explicit choice survives availability refreshes. Switching
    // profiles loads that destination's saved policy.
    let Mode::New(wizard) = &mut dashboard.mode else {
        unreachable!()
    };
    wizard.set_profile_choice(unsupported.clone());
    dashboard.take_subagent_discovery();
    let Mode::New(wizard) = &mut dashboard.mode else {
        unreachable!()
    };
    wizard
        .subagents
        .apply(&Interaction::ComboBoxCommit(WizardControl::Subagents, 0));
    wizard.set_profile_choice(supported.clone());
    dashboard.take_subagent_discovery();
    assert_eq!(
        new_wizard(&dashboard).subagents.policy,
        SubagentPolicy::Mjolnir {
            orchestrators: false,
            straightforward: Some(Box::new(SubagentChoice {
                model: "codex-model".into(),
                effort: None,
            })),
            subtle: None,
        }
    );
}

// Hard-won: P2 review: Create did not reconcile delegation after global availability changed.
#[test]
fn create_delegation_tracks_config_availability_without_overwriting_explicit_choices() {
    use mj_core::config::SubagentChoice;
    use mj_core::subagent::SubagentPolicy;
    let mut dashboard = dashboard_with_session(stopped_session());
    dashboard.begin_new_wizard();
    let supported = ProfileChoice::Profile("codex-1".into());
    let Mode::New(wizard) = &mut dashboard.mode else {
        panic!("new");
    };
    wizard.set_profile_choice(supported.clone());
    wizard.step = WizardStep::Review;
    let choice = SubagentChoice {
        model: "model".into(),
        effort: None,
    };
    dashboard.config.subagents.straightforward = vec![choice.clone()];
    dashboard.config.subagents.subtle = vec![choice.clone()];
    dashboard.set_profile_capabilities(Default::default());
    assert_eq!(
        new_wizard(&dashboard).subagents.policy,
        SubagentPolicy::Mjolnir {
            orchestrators: false,
            straightforward: None,
            subtle: None
        }
    );
    // Subtle is optional: straightforward alone keeps Mjolnir available.
    dashboard.config.subagents.subtle.clear();
    dashboard.set_profile_capabilities(Default::default());
    assert_eq!(
        new_wizard(&dashboard).subagents.policy,
        SubagentPolicy::Mjolnir {
            orchestrators: false,
            straightforward: None,
            subtle: None
        }
    );
    // Subtle alone is never enough.
    dashboard.config.subagents.straightforward.clear();
    dashboard.config.subagents.subtle = vec![choice.clone()];
    dashboard.set_profile_capabilities(Default::default());
    assert_eq!(
        new_wizard(&dashboard).subagents.policy,
        SubagentPolicy::Native
    );
    assert!(new_wizard(&dashboard).subagents.error().is_none());
    assert_eq!(new_wizard(&dashboard).subagents.create_selection(), None);
    dashboard.config.subagents.straightforward = vec![choice.clone()];
    dashboard.set_profile_capabilities(Default::default());
    let Mode::New(wizard) = &mut dashboard.mode else {
        unreachable!()
    };
    assert_eq!(
        wizard.subagents.policy,
        SubagentPolicy::Mjolnir {
            orchestrators: false,
            straightforward: None,
            subtle: None
        }
    );
    assert_eq!(wizard.subagents.create_selection(), None);
    wizard
        .subagents
        .apply(&Interaction::ComboBoxCommit(WizardControl::Subagents, 1));
    dashboard.config.subagents.straightforward.clear();
    dashboard.set_profile_capabilities(Default::default());
    assert_eq!(
        new_wizard(&dashboard).subagents.policy,
        SubagentPolicy::Native
    );
    dashboard.config.subagents.straightforward = vec![choice];
    dashboard
        .state
        .last_subagent_policies
        .insert(String::new(), SubagentPolicy::Native);
    dashboard.set_profile_capabilities(Default::default());
    assert_eq!(
        new_wizard(&dashboard).subagents.policy,
        SubagentPolicy::Mjolnir {
            orchestrators: false,
            straightforward: None,
            subtle: None
        }
    );
    assert_eq!(
        new_wizard(&dashboard).subagents.create_selection(),
        Some(SubagentPolicy::Mjolnir {
            orchestrators: false,
            straightforward: None,
            subtle: None,
        })
    );
}

/// "New session with these settings" on a sub-agent that works in its
/// parent's managed worktree must start a top-level session that asks for a
/// worktree of its own in the parent's source directory (never the parent's
/// worktree path), takes delegation and review from the owning session (the
/// child's own are fixed by the launch), and replaces a profile that can no
/// longer be used instead of refusing. A profile that is still configured
/// names its provider instead, so the daemon picks the profile inside it.
#[test]
fn new_session_like_a_child_in_a_managed_worktree_is_top_level_with_its_own_worktree() {
    let mut parent = legacy_managed_session(running_session());
    parent.target_template_id = "localhost".into();
    // Mjolnir delegation with no sub-agent model configured, and an oracle
    // with no oracle model: the copy cannot keep either.
    parent.subagents = Some(mj_core::subagent::SubagentPolicy::Mjolnir {
        orchestrators: false,
        straightforward: None,
        subtle: None,
    });
    parent.oracle = true;
    parent.review = Some(Box::new(mj_core::config::SessionReview::Off));
    parent.no_github_credentials = true;
    let worktree_root = parent.project_directory.clone().unwrap();
    let mut child = running_session();
    child.id = "child-session".into();
    child.target_template_id = "localhost".into();
    child.project_directory = parent.project_directory.clone();
    child.managed_worktree = None;
    child.subagents = Some(mj_core::subagent::SubagentPolicy::None);
    child.oracle = false;
    child.review = None;
    child.no_github_credentials = true;
    // Size overrides are a container's; a bare runtime has none to carry.
    child.last_profile = "retired-profile".into();
    let relation = mj_core::subagent::SubagentMetadata {
        kind: mj_core::subagent::SubagentKind::Worker,
        child_session_id: child.id.clone(),
        parent_session_id: parent.id.clone(),
        task_name: "Inspect parser".into(),
        profile_id: child.last_profile.clone(),
        model: None,
        effort: None,
        working_directory: Default::default(),
        request_key: "request-1".into(),
        created_at: child.created_at.clone(),
        noticed_turn: None,
        reported_finish: None,
        handback_tool: false,
        orchestrator: false,
    };
    let mut dashboard = dashboard_with_session(parent.clone());
    dashboard
        .config
        .targets
        .insert("localhost".into(), TargetTemplate::LocalBare);
    let mut state = dashboard.state.clone();
    state
        .environment_owners
        .insert(child.id.clone(), relation.parent_session_id.clone());
    state.sessions.insert(child.id.clone(), child.clone());
    state.subagents.insert(child.id.clone(), relation);
    dashboard.set_state(state);

    let DashboardAction::CreateSession {
        project_directory,
        create_managed_worktree,
        subagents,
        review,
        profile_id,
        carried,
        ..
    } = dashboard.begin_new_session_like(&child.id)
    else {
        panic!("the copy creates a session without a dialog");
    };
    assert_eq!(project_directory, Some(PathBuf::from("/srv/project")));
    assert_ne!(project_directory, Some(worktree_root));
    assert_eq!(create_managed_worktree, Some(true));
    assert_eq!(subagents, Some(mj_core::subagent::SubagentPolicy::Native));
    assert_eq!(review, Some(mj_core::config::SessionReview::Off));
    // The profile the wizard itself would open on.
    assert_eq!(
        Some(profile_id.clone()),
        dashboard.default_offered_profile_id()
    );
    assert!(carried.no_github_credentials);
    let note = carried.note.expect("the replaced profile is reported");
    assert!(
        note.contains("retired-profile") && note.contains(&profile_id),
        "{note}"
    );
    assert!(
        note.contains("Sub-agents: Mjolnir is not available")
            && note.contains("so this session uses Native."),
        "{note}"
    );
    assert!(
        note.contains("Oracle is not available") && note.contains("starts without it."),
        "{note}"
    );

    // The parent's own profile is still configured, so the copy asks for its
    // provider and lets the daemon choose the profile inside it.
    let copy_of_parent = |dashboard: &mut DashboardState| {
        let DashboardAction::CreateSession {
            profile_id,
            provider,
            carried,
            ..
        } = dashboard.begin_new_session_like(&parent.id)
        else {
            panic!("the copy creates a session without a dialog");
        };
        assert!(profile_id.is_empty(), "{profile_id:?}");
        assert_eq!(
            provider,
            Some(dashboard.config.profiles[&parent.last_profile].quota_provider())
        );
        let note = carried.note.unwrap_or_default();
        assert!(!note.contains(&parent.last_profile), "{note}");
    };
    copy_of_parent(&mut dashboard);
    // An exhausted or logged-out source profile no longer forces a replacement
    // either: its provider still has profiles the daemon can choose from.
    crate::test_support::answer_availability(&mut dashboard, |dashboard| {
        let mut answer = crate::test_support::availability_answer(dashboard, &[], &[]);
        answer.profiles.insert(
            parent.last_profile.clone(),
            mj_client::availability::AvailabilityVerdict::Missing {
                reason: "gone".into(),
            },
        );
        answer
    });
    copy_of_parent(&mut dashboard);
}

/// "New session with these settings" carries the owner's requested allocation,
/// including when the selected session borrows its owner's container.
#[test]
fn new_session_like_carries_the_container_owners_size() {
    let mut source = running_session();
    source.resource_allocation = Some(SessionResourceAllocation::Container {
        cpus: 4,
        memory_bytes: 6 << 30,
    });
    let mut dashboard = dashboard_with_session(source.clone());

    let DashboardAction::CreateSession {
        resource_allocation,
        ..
    } = dashboard.begin_new_session_like(&source.id)
    else {
        panic!("the copy creates a session without a dialog");
    };

    assert_eq!(resource_allocation, source.resource_allocation);

    // Hard-won: 6ddd61a06: a sub-agent's copy read the child's own size,
    // which is not updated when its parent's container is resized.
    let mut child = running_session();
    child.id = "resized-child".into();
    child.project_directory = source.project_directory.clone();
    let relation = mj_core::subagent::SubagentMetadata {
        kind: mj_core::subagent::SubagentKind::Worker,
        child_session_id: child.id.clone(),
        parent_session_id: source.id.clone(),
        task_name: "Inspect parser".into(),
        profile_id: child.last_profile.clone(),
        model: None,
        effort: None,
        working_directory: Default::default(),
        request_key: "request-1".into(),
        created_at: child.created_at.clone(),
        noticed_turn: None,
        reported_finish: None,
        handback_tool: false,
        orchestrator: false,
    };
    let mut state = dashboard.state.clone();
    state
        .environment_owners
        .insert(child.id.clone(), relation.parent_session_id.clone());
    state.sessions.insert(child.id.clone(), child.clone());
    state.subagents.insert(child.id.clone(), relation);
    dashboard.set_state(state);
    let DashboardAction::CreateSession {
        resource_allocation,
        ..
    } = dashboard.begin_new_session_like(&child.id)
    else {
        panic!("the copy of a sub-agent creates a session without a dialog");
    };
    assert_eq!(resource_allocation, source.resource_allocation);
}

/// A copied launch skips the new-session key, so it must wait for the host's
/// Git identity check the way a fast-start launch does, then run as copied.
// Hard-won: aa2206c29: the copied launch bypassed the Git identity gate.
#[test]
fn new_session_like_waits_for_the_git_identity_check() {
    let mut source = legacy_managed_session(running_session());
    source.target_template_id = "localhost".into();
    let mut dashboard = dashboard_with_session(source.clone());
    dashboard
        .config
        .targets
        .insert("localhost".into(), TargetTemplate::LocalBare);
    dashboard.require_git_identity_check();

    assert_eq!(
        dashboard.begin_new_session_like(&source.id),
        DashboardAction::CheckGitIdentity
    );
    dashboard.apply_git_identity_check(Ok(mj_client::daemon::GitIdentity {
        name: Some("Ada".into()),
        email: Some("ada@example.test".into()),
        per_directory: false,
    }));
    assert!(matches!(
        dashboard.take_git_identity_followup(),
        Some(DashboardAction::CreateSession { .. })
    ));
}

#[test]
fn borrowed_subagent_move_keeps_target_and_skips_target_edits() {
    for orchestrator in [false, true] {
        let mut session = running_session();
        session.target_template_id = "localhost".into();
        session.subagents = Some(mj_core::subagent::SubagentPolicy::Mjolnir {
            orchestrators: false,
            straightforward: None,
            subtle: None,
        });
        session.additional_mounts = vec![AdditionalMount {
            source: PathBuf::from("/shared"),
            destination: PathBuf::from("/shared"),
            access: MountAccess::Ro,
        }];
        session.resource_allocation = Some(SessionResourceAllocation::Container {
            cpus: 4,
            memory_bytes: 8 << 30,
        });
        let mounts = session.additional_mounts.clone();
        let resources = session.resource_allocation.clone();
        let mut dashboard = dashboard_with_session(session.clone());
        *dashboard.config = standard_local_targets_config();
        dashboard
            .config
            .subagents
            .primary
            .push(mj_core::config::SubagentChoice {
                model: "claude-sonnet".into(),
                effort: None,
            });
        dashboard.config.subagents.straightforward = dashboard.config.subagents.primary.clone();
        dashboard.state.subagents.insert(
            session.id.clone(),
            mj_core::subagent::SubagentMetadata {
                kind: mj_core::subagent::SubagentKind::Worker,
                child_session_id: session.id.clone(),
                parent_session_id: "parent".into(),
                task_name: "Inspect parser".into(),
                profile_id: session.last_profile.clone(),
                model: None,
                effort: None,
                working_directory: Default::default(),
                request_key: "request-1".into(),
                created_at: session.created_at.clone(),
                noticed_turn: None,
                reported_finish: None,
                handback_tool: false,
                orchestrator,
            },
        );
        dashboard.config.disabled_targets = dashboard.config.targets.keys().cloned().collect();
        assert!(dashboard.offered_target_indices().is_empty());
        dashboard
            .state
            .environment_owners
            .insert(session.id.clone(), "parent".into());
        dashboard.focus_sessions();
        assert_eq!(dashboard.begin_move(), DashboardAction::None);
        assert_eq!(
            nth_key(&dashboard.config.targets, resume_wizard(&dashboard).target),
            "localhost"
        );
        let action = dashboard.handle_key(key(KeyCode::Enter));
        let DashboardAction::MoveSession {
            target_template_id,
            additional_mounts,
            resource_allocation,
            clear_resource_allocation,
            subagents,
            oracle,
            ..
        } = action
        else {
            panic!("subagent Move prepares directly from Profile");
        };
        assert_eq!(target_template_id, "localhost");
        assert_eq!(additional_mounts, mounts);
        assert_eq!(resource_allocation, resources);
        assert!(!clear_resource_allocation);
        dashboard.take_subagent_discovery();
        let wizard = resume_wizard(&dashboard);
        assert!(!wizard.subagents.orchestrators_available());
        assert_eq!(wizard.step, WizardStep::Review);
        assert!(wizard.target_step_skipped);
        assert_eq!(wizard.subagent_choice_applies(&dashboard), orchestrator);
        if !orchestrator {
            assert!(subagents.is_none());
            assert!(oracle.is_none());
        }
        press_back(&mut dashboard);
        assert_eq!(resume_wizard(&dashboard).step, WizardStep::Profile);
    }
}
