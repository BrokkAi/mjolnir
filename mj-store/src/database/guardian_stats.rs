use super::*;
use mj_core::config::HarnessKind;
use mj_core::guardian::{GuardianProviderStats, GuardianReviewRecord, GuardianStats};

pub fn record_guardian_review(record: &GuardianReviewRecord) -> Result<()> {
    record_guardian_review_at(&database_path(), record)
}

pub fn record_guardian_review_at(path: &Path, record: &GuardianReviewRecord) -> Result<()> {
    let connection = open(path)?;
    let label = |value: serde_json::Value| -> Result<String> {
        value
            .as_str()
            .map(str::to_owned)
            .context("guardian enum is not a string")
    };
    connection.execute(
        "INSERT OR IGNORE INTO guardian_reviews(session_id,request_id,created_at_ms,harness,stage,outcome,stage1_status,stage1_elapsed_ms) VALUES (?1,?2,?3,?4,?5,?6,?7,?8)",
        params![record.session_id, record.request_id, record.created_at_ms, record.harness.id(), label(serde_json::to_value(record.stage)?)?, label(serde_json::to_value(record.outcome)?)?, label(serde_json::to_value(record.stage1_status)?)?, record.stage1_elapsed_ms.map(i64::try_from).transpose()?],
    )?;
    Ok(())
}

pub fn load_guardian_stats() -> Result<GuardianStats> {
    load_guardian_stats_from(&database_path())
}

pub fn load_guardian_stats_from(path: &Path) -> Result<GuardianStats> {
    let mut connection = open_reader(path)?;
    let tx = connection.transaction()?;
    let mut statement =
        tx.prepare("SELECT harness, stage, stage1_elapsed_ms FROM guardian_reviews")?;
    let rows = statement.query_map([], |row| {
        Ok((
            row.get::<_, String>(0)?,
            row.get::<_, String>(1)?,
            row.get::<_, Option<u64>>(2)?,
        ))
    })?;
    let mut providers: BTreeMap<String, (u64, u64, Vec<u64>)> = BTreeMap::new();
    let mut all_latency = Vec::new();
    for row in rows {
        let (harness, stage, elapsed) = row?;
        let entry = providers.entry(harness).or_default();
        match stage.as_str() {
            "local" => entry.0 += 1,
            "stage2" => entry.1 += 1,
            _ => continue,
        }
        if let Some(ms) = elapsed {
            entry.2.push(ms);
            all_latency.push(ms);
        }
    }
    let mut stats = GuardianStats::default();
    for (harness, (local, stage2, mut latency)) in providers {
        if local + stage2 == 0 {
            continue;
        }
        let kind = HarnessKind::ALL
            .iter()
            .copied()
            .find(|kind| kind.id() == harness);
        let (avg, p50) = latency_stats(&mut latency);
        stats.total_reviews += local + stage2;
        stats.local_reviews += local;
        stats.stage2_reviews += stage2;
        stats.local_scored += latency.len() as u64;
        stats.providers.push(GuardianProviderStats {
            display_name: kind
                .map_or_else(|| harness.clone(), |kind| kind.display_name().to_owned()),
            harness,
            total_reviews: local + stage2,
            local_reviews: local,
            stage2_reviews: stage2,
            local_scored: latency.len() as u64,
            avg_local_latency_ms: avg,
            p50_local_latency_ms: p50,
        });
    }
    stats.providers.sort_by(|a, b| {
        b.total_reviews
            .cmp(&a.total_reviews)
            .then_with(|| {
                let order = |name: &str| {
                    HarnessKind::ALL
                        .iter()
                        .position(|kind| kind.id() == name)
                        .unwrap_or(usize::MAX)
                };
                order(&a.harness).cmp(&order(&b.harness))
            })
            .then_with(|| a.harness.cmp(&b.harness))
    });
    (stats.avg_local_latency_ms, stats.p50_local_latency_ms) = latency_stats(&mut all_latency);
    Ok(stats)
}

fn latency_stats(values: &mut [u64]) -> (Option<f64>, Option<u64>) {
    if values.is_empty() {
        return (None, None);
    }
    values.sort_unstable();
    let n = values.len();
    let avg = values.iter().map(|v| *v as f64).sum::<f64>() / n as f64;
    let a = values[(n - 1) / 2];
    let b = values[n / 2];
    (Some(avg), Some(a + (b - a) / 2))
}

#[cfg(test)]
mod tests {
    use super::*;
    use mj_core::guardian::{
        GuardianReviewOutcomeKind as Outcome, GuardianReviewStage as Stage,
        GuardianStage1Status as Status,
    };

    #[test]
    fn guardian_stats_migration_recording_sort_and_latency() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("store.sqlite");
        let db = open(&path).unwrap();
        super::super::schema::restore_pre185_materialized_sessions(&db);
        db.execute_batch("DROP TABLE guardian_reviews; DELETE FROM schema_migrations WHERE version>=171; UPDATE schema_compatibility SET minimum_compatible_version=169; PRAGMA user_version=170;").unwrap();
        drop(db);
        forget_verified_schema(&path);
        let db = open(&path).unwrap();
        let version: i64 = db
            .pragma_query_value(None, "user_version", |r| r.get(0))
            .unwrap();
        assert_eq!(version, super::super::SCHEMA_VERSION);
        let floor: i64 = db
            .query_row(
                "SELECT minimum_compatible_version FROM schema_compatibility WHERE singleton=1",
                [],
                |r| r.get(0),
            )
            .unwrap();
        assert_eq!(floor, super::super::schema::MINIMUM_COMPATIBLE_VERSION);
        drop(db);
        assert!(
            load_guardian_stats_from(&path)
                .unwrap()
                .providers
                .is_empty()
        );
        for (i, (harness, stage, latency)) in [
            (HarnessKind::Claude, Stage::Local, Some(10)),
            (HarnessKind::Codex, Stage::Stage2, Some(30)),
            (HarnessKind::Codex, Stage::Local, Some(20)),
            (HarnessKind::Claude, Stage::Stage2, None),
        ]
        .into_iter()
        .enumerate()
        {
            record_guardian_review_at(
                &path,
                &GuardianReviewRecord {
                    session_id: "session".into(),
                    request_id: i.to_string(),
                    created_at_ms: 5,
                    harness,
                    stage,
                    outcome: Outcome::Allow,
                    stage1_status: Status::Allow,
                    stage1_elapsed_ms: latency,
                },
            )
            .unwrap();
        }
        let stats = load_guardian_stats_from(&path).unwrap();
        assert_eq!(stats.total_reviews, 4);
        assert_eq!(stats.local_scored, 3);
        assert_eq!(stats.avg_local_latency_ms, Some(20.0));
        assert_eq!(stats.p50_local_latency_ms, Some(20));
        assert_eq!(
            stats.providers[0].harness,
            HarnessKind::ALL
                .iter()
                .find(|k| **k == HarnessKind::Codex || **k == HarnessKind::Claude)
                .unwrap()
                .id()
        );
        let codex = stats
            .providers
            .iter()
            .find(|p| p.harness == "codex")
            .unwrap();
        assert_eq!(codex.p50_local_latency_ms, Some(25));
    }
    #[test]
    fn guardian_stats_deduplicates_requests_per_session() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("store.sqlite");
        let mut record = GuardianReviewRecord {
            session_id: "first".into(),
            request_id: "request".into(),
            created_at_ms: 1,
            harness: HarnessKind::Codex,
            stage: Stage::Local,
            outcome: Outcome::Allow,
            stage1_status: Status::Allow,
            stage1_elapsed_ms: Some(10),
        };
        record_guardian_review_at(&path, &record).unwrap();
        record.stage1_elapsed_ms = Some(100);
        record_guardian_review_at(&path, &record).unwrap();
        let stats = load_guardian_stats_from(&path).unwrap();
        assert_eq!(stats.total_reviews, 1);
        assert_eq!(stats.local_scored, 1);
        assert_eq!(stats.avg_local_latency_ms, Some(10.0));
        record.session_id = "second".into();
        record_guardian_review_at(&path, &record).unwrap();
        let stats = load_guardian_stats_from(&path).unwrap();
        assert_eq!(stats.total_reviews, 2);
        assert_eq!(stats.local_scored, 2);
        assert_eq!(stats.avg_local_latency_ms, Some(55.0));
    }
}
