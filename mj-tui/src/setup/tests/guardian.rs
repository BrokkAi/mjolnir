use super::*;
use mj_core::guardian::{
    GuardianGpuDevice, GuardianProviderStats, GuardianStats, GuardianStatsResponse,
};

fn provider(name: &str, local: u64, stage2: u64) -> GuardianProviderStats {
    GuardianProviderStats {
        harness: name.into(),
        display_name: name.into(),
        total_reviews: local + stage2,
        local_reviews: local,
        stage2_reviews: stage2,
        local_scored: 1,
        p50_local_latency_ms: Some(24),
        avg_local_latency_ms: Some(31.0),
    }
}

#[test]
fn guardian_stats_and_gpu_picker_update_on_background_result() {
    for ascii in [false, true] {
        let mut dashboard = dashboard_with_session(stopped_session());
        if ascii {
            let mut config = dashboard.config.clone();
            config.advanced.symbols = Some(mj_core::config::SymbolSet::Ascii);
            dashboard.set_config(config);
        }
        dashboard.begin_settings_section("guardian", None);
        let request = dashboard.take_guardian_stats_request().unwrap();
        let loading = drawn(&mut dashboard, 140, 60).join("\n");
        assert!(loading.contains("Loading Guardian stats"), "{loading}");
        dashboard.guardian_stats_finished(
            request,
            Ok(GuardianStatsResponse {
                stats: GuardianStats {
                    providers: vec![
                        provider("Codex", 3, 1),
                        provider("Claude", 1, 1),
                        provider("Unused", 0, 0),
                    ],
                    total_reviews: 6,
                    local_reviews: 4,
                    stage2_reviews: 2,
                    local_scored: 2,
                    p50_local_latency_ms: Some(24),
                    avg_local_latency_ms: Some(31.0),
                },
                available_gpus: vec![GuardianGpuDevice {
                    index: 0,
                    name: "Test GPU".into(),
                }],
            }),
        );
        let output = drawn(&mut dashboard, 140, 60).join("\n");
        assert!(
            output.contains("Local 67%") && output.contains("Stage 2 33%"),
            "{output}"
        );
        assert!(
            output.contains("Codex") && output.contains("Claude") && !output.contains("Unused"),
            "{output}"
        );
        assert!(
            output.contains("p50 24 ms") && output.contains("avg 31 ms"),
            "{output}"
        );
        assert!(
            output.contains(if ascii { "###" } else { "███" }),
            "{output}"
        );
        let dialog = setup_dialog_mut(&mut dashboard.mode).unwrap();
        let gpu = dialog
            .descriptors
            .iter()
            .find(|c| c.path.last().is_some_and(|p| p == "gpu_device"))
            .unwrap();
        assert!(matches!(gpu.kind, SettingKind::Choices(_)));
        choose(&mut dashboard, "gpu_device");
        let output = drawn(&mut dashboard, 140, 60).join("\n");
        assert!(output.contains("Test GPU"), "{output}");
    }
}

#[test]
fn guardian_stats_empty_failure_and_numeric_gpu() {
    let mut dashboard = dashboard_with_session(stopped_session());
    dashboard.begin_settings_section("guardian", None);
    let request = dashboard.take_guardian_stats_request().unwrap();
    dashboard.guardian_stats_finished(request, Ok(GuardianStatsResponse::default()));
    let output = drawn(&mut dashboard, 140, 60).join("\n");
    assert!(
        output.contains("No Guardian reviews recorded yet"),
        "{output}"
    );
    let dialog = setup_dialog_mut(&mut dashboard.mode).unwrap();
    let gpu = dialog
        .descriptors
        .iter()
        .find(|c| c.path.last().is_some_and(|p| p == "gpu_device"))
        .unwrap();
    assert!(matches!(gpu.kind, SettingKind::Field));
    dialog.open_page(vec![]);
    dialog.open_page(vec!["guardian".into()]);
    let request = dashboard.take_guardian_stats_request().unwrap();
    dashboard.guardian_stats_finished(request, Err("offline".into()));
    let output = drawn(&mut dashboard, 140, 60).join("\n");
    assert!(output.contains("offline"), "{output}");
}

#[test]
fn guardian_container_permission_choice_changes_draft() {
    let mut dashboard = dashboard_with_session(stopped_session());
    dashboard.begin_settings_section("guardian", None);
    let output = drawn(&mut dashboard, 140, 60).join("\n");
    assert!(
        output.contains("Containerized sessions") && output.contains("YOLO"),
        "{output}"
    );
    choose(&mut dashboard, "container_permissions");
    dashboard.handle_key(key(KeyCode::Down));
    dashboard.handle_key(key(KeyCode::Enter));
    let dialog = setup_dialog_mut(&mut dashboard.mode).unwrap();
    assert_eq!(
        dialog.draft["guardian"]["container_permissions"],
        "guardian"
    );
}
