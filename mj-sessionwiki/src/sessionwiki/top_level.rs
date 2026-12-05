//! Select native parents before handing discovered files to SessionWiki.

use std::collections::{BTreeMap, BTreeSet, HashMap};
use std::path::{Path, PathBuf};

use anyhow::{Context, Result};
use sessionwiki::adapters::{Adapter, Discovered, Store};
use sessionwiki::model::Session;

use mj_core::config::HarnessKind;
use mj_core::state::State;

use crate::database::NativeConversations;
use crate::import::NativeScanCache;

use super::harness_tools::harness_for_tool;

struct PreparedFiles {
    adapter: Box<dyn Adapter>,
    discovered: Discovered,
}

/// One ownership view shared by index discovery, cleanup, and every Mjolnir
/// read of the shared SessionWiki index.
#[derive(Debug, Clone, Default)]
pub(super) struct Snapshot {
    child_session_ids: BTreeSet<String>,
    child_native_ids: BTreeSet<String>,
    /// Top-level sessions Mjolnir records, whether or not they are indexed.
    top_level_session_ids: BTreeSet<String>,
    /// Every sub-agent keyed by its Mjolnir id and lowercased native id, so a
    /// query for a child can say where its report lives instead of "absent".
    child_pointers: BTreeMap<String, ChildPointer>,
    /// Lowercased native id of each top-level session to its Mjolnir id. A
    /// Mjolnir row's indexed path is synthetic, so its native UUID resolves
    /// here and nowhere else.
    native_to_session: BTreeMap<String, String>,
}

/// Where a sub-agent's work can be found when its transcript is not indexed.
#[derive(Debug, Clone, PartialEq, Eq)]
pub(super) struct ChildPointer {
    pub child_session_id: String,
    pub parent_session_id: String,
}

impl Snapshot {
    /// The ownership view of `state`, widened by every identity each session's
    /// row has been overwritten from (`logged`, by session id, as the store's
    /// conversation log holds it). A record's `native_session_id` names the
    /// identity as of the last lifecycle handoff, so a session that ran
    /// `/clear` and has been handed off since owns two conversations, and both
    /// belong to it: a clear starts the agent over, it does not give the
    /// conversation away. A running session's current post-clear conversation
    /// is recognized from its next handoff, which writes the row.
    ///
    /// Every native id has exactly one owner here, and each map below is
    /// derived from that one decision, so the maps cannot disagree about who
    /// owns a conversation.
    pub(super) fn from_state(state: &State, logged: &NativeConversations) -> Self {
        let child_session_ids: BTreeSet<String> = state
            .subagents
            .keys()
            .chain(
                state
                    .sessions
                    .keys()
                    .filter(|id| state.is_subagent_session(id)),
            )
            .cloned()
            .collect();
        let top_level_session_ids: BTreeSet<String> = state
            .sessions
            .keys()
            .filter(|id| !child_session_ids.contains(*id))
            .cloned()
            .collect();

        // One owner per native id, lowercased. Ownership is the session that
        // holds the conversation now, and otherwise the session that most
        // recently stopped holding it: the identity a record names beats every
        // logged claim, and among logged claims the highest `released_seq`
        // wins, so a conversation a session imported and then cleared away from
        // stays that session's rather than flipping back to an earlier holder.
        // The lowest Mjolnir session id only breaks a tie between equal
        // sequences, and between current claims, which nothing in the store
        // keeps unique; either way the owner does not depend on map order.
        let mut logged_owners: BTreeMap<String, (i64, String)> = BTreeMap::new();
        for (session_id, conversations) in logged {
            if !state.sessions.contains_key(session_id) {
                continue;
            }
            for ((_, native_session_id), released_seq) in conversations {
                let native_session_id = native_session_id.to_ascii_lowercase();
                match logged_owners.entry(native_session_id) {
                    std::collections::btree_map::Entry::Vacant(slot) => {
                        slot.insert((*released_seq, session_id.clone()));
                    }
                    std::collections::btree_map::Entry::Occupied(mut slot) => {
                        if *released_seq > slot.get().0 {
                            slot.insert((*released_seq, session_id.clone()));
                        }
                    }
                }
            }
        }
        let mut current: BTreeMap<String, &str> = BTreeMap::new();
        for (session_id, record) in state.sessions.iter() {
            let Some(native_session_id) = record.native_session_id.as_deref() else {
                continue;
            };
            let native_session_id = native_session_id.to_ascii_lowercase();
            match current.entry(native_session_id) {
                std::collections::btree_map::Entry::Vacant(slot) => {
                    slot.insert(session_id.as_str());
                }
                std::collections::btree_map::Entry::Occupied(mut slot) => {
                    if session_id.as_str() < *slot.get() {
                        slot.insert(session_id.as_str());
                    }
                }
            }
        }
        let mut owners: BTreeMap<String, String> = logged_owners
            .into_iter()
            .map(|(native_session_id, (_, session_id))| (native_session_id, session_id))
            .collect();
        for (native_session_id, session_id) in current {
            owners.insert(native_session_id, session_id.to_owned());
        }

        let mut child_native_ids = BTreeSet::new();
        let mut child_pointers = BTreeMap::new();
        let mut native_to_session = BTreeMap::new();
        for (native_session_id, owner) in &owners {
            if child_session_ids.contains(owner) {
                child_native_ids.insert(native_session_id.clone());
                if let Some(metadata) = state.subagents.get(owner) {
                    child_pointers.insert(
                        native_session_id.clone(),
                        ChildPointer {
                            child_session_id: owner.clone(),
                            parent_session_id: metadata.parent_session_id.clone(),
                        },
                    );
                }
            } else if top_level_session_ids.contains(owner) {
                native_to_session.insert(native_session_id.clone(), owner.clone());
            }
        }
        // A sub-agent relation is also found by the child's Mjolnir id.
        for (id, metadata) in state.subagents.iter() {
            child_pointers.insert(
                id.clone(),
                ChildPointer {
                    child_session_id: id.clone(),
                    parent_session_id: metadata.parent_session_id.clone(),
                },
            );
        }
        Self {
            child_session_ids,
            child_native_ids,
            top_level_session_ids,
            child_pointers,
            native_to_session,
        }
    }

    /// The child `id_or_prefix` names: an exact Mjolnir or native id first,
    /// then a prefix that only one child shares.
    pub(super) fn child_pointer(&self, id_or_prefix: &str) -> Option<&ChildPointer> {
        self.exact_child_pointer(id_or_prefix).or_else(|| {
            let prefix = id_or_prefix.to_ascii_lowercase();
            let mut matches = self
                .child_pointers
                .iter()
                .filter(|(key, _)| key.starts_with(&prefix))
                .map(|(_, pointer)| pointer);
            let first = matches.next()?;
            // A child is keyed by both its Mjolnir and native ids.
            matches.all(|pointer| pointer == first).then_some(first)
        })
    }

    pub(super) fn exact_child_pointer(&self, id: &str) -> Option<&ChildPointer> {
        self.child_pointers
            .get(id)
            .or_else(|| self.child_pointers.get(&id.to_ascii_lowercase()))
    }

    pub(super) fn exact_native_session_id(&self, id: &str) -> Option<&str> {
        self.native_to_session
            .get(&id.to_ascii_lowercase())
            .map(String::as_str)
    }

    pub(super) fn native_session_ids(&self, id: &str) -> Vec<&str> {
        let wanted = id.to_ascii_lowercase();
        self.native_to_session
            .iter()
            .filter(|(native, _)| {
                **native == wanted || (wanted.contains('-') && native.starts_with(&wanted))
            })
            .map(|(_, session)| session.as_str())
            .collect()
    }

    /// The Mjolnir id of the top-level session whose native id is `id` (or,
    /// for a dashed UUID prefix, uniquely starts with it). A bare hex prefix is
    /// never read as a native id: it may be a prefix of a Mjolnir id.
    pub(super) fn resolve_native_session_id(&self, id_or_prefix: &str) -> Option<&str> {
        let wanted = id_or_prefix.to_ascii_lowercase();
        if let Some(session) = self.native_to_session.get(&wanted) {
            return Some(session);
        }
        if !wanted.contains('-') {
            return None;
        }
        let mut matches = self
            .native_to_session
            .iter()
            .filter(|(native, _)| native.starts_with(&wanted))
            .map(|(_, session)| session.as_str());
        let first = matches.next()?;
        matches.all(|session| session == first).then_some(first)
    }

    /// The top-level session Mjolnir records under `id` or a prefix only it
    /// has, whether or not SessionWiki has indexed it yet.
    pub(super) fn known_top_level(&self, id_or_prefix: &str) -> Option<&str> {
        if let Some(id) = self.top_level_session_ids.get(id_or_prefix) {
            return Some(id);
        }
        let mut matches = self
            .top_level_session_ids
            .iter()
            .filter(|id| id.starts_with(id_or_prefix));
        let first = matches.next()?;
        matches.next().is_none().then_some(first.as_str())
    }

    /// SessionWiki derives its key from the full path, while Mjolnir tracks
    /// native IDs. Match the native ID so standalone sync cannot expose a
    /// child transcript under another tool's partition.
    pub(super) fn owns_indexed_child(
        &self,
        session_id: &str,
        path: &str,
        tool: &str,
        kind: &str,
    ) -> bool {
        kind != "main"
            || (tool == super::TOOL && self.child_session_ids.contains(session_id))
            || self
                .child_native_ids
                .contains(&session_id.to_ascii_lowercase())
            || sessionwiki::index::native_id_of(path)
                .is_some_and(|native_id| self.child_native_ids.contains(&native_id))
    }

    pub(super) fn owns_session(&self, session_id: &str) -> bool {
        self.child_session_ids.contains(session_id)
    }

    #[cfg(test)]
    pub(super) fn for_test_top_level(session_id: &str) -> Self {
        Self {
            top_level_session_ids: BTreeSet::from([session_id.to_owned()]),
            ..Self::default()
        }
    }

    #[cfg(test)]
    pub(super) fn for_test_child(child: &str, parent: &str) -> Self {
        let pointer = ChildPointer {
            child_session_id: child.to_owned(),
            parent_session_id: parent.to_owned(),
        };
        Self {
            child_session_ids: BTreeSet::from([child.to_owned()]),
            child_pointers: BTreeMap::from([(child.to_owned(), pointer)]),
            ..Self::default()
        }
    }

    #[cfg(test)]
    pub(super) fn for_test_native(session_id: &str, native_id: &str) -> Self {
        Self {
            top_level_session_ids: BTreeSet::from([session_id.to_owned()]),
            native_to_session: BTreeMap::from([(
                native_id.to_ascii_lowercase(),
                session_id.to_owned(),
            )]),
            ..Self::default()
        }
    }

    #[cfg(test)]
    pub(super) fn for_test(child_session_ids: BTreeSet<String>) -> Self {
        Self {
            child_session_ids,
            ..Self::default()
        }
    }
}

/// Load the ownership snapshot used to classify rows a standalone SessionWiki
/// sync may have discovered independently.
pub(super) fn current_snapshot() -> Result<Snapshot> {
    let state = crate::database::load_state().context("load session ownership for SessionWiki")?;
    let logged = crate::database::session_native_conversations()
        .context("load the native conversation log for SessionWiki")?;
    Ok(Snapshot::from_state(&state, &logged))
}

/// Whether a native Claude or Codex transcript is a child, using the same
/// bounded summary parser and cache as sync-side discovery.
fn native_is_child(kind: HarnessKind, path: &Path, cache: &NativeScanCache) -> Result<bool> {
    Ok(!cache.index_eligible(kind, path)?)
}

/// The separator SessionWiki puts between a store's path and an entry in it.
const STORE_KEY_SEPARATOR: char = '\u{1f}';

/// Classify one row as a child. SessionWiki's `kind` remains one signal, while
/// Mjolnir native-id ownership and the shared native summary classifier cover
/// rows a standalone sync may have mislabeled as `main`.
pub(super) fn is_child(
    row: &sessionwiki::index::SessionRow,
    snapshot: &Snapshot,
    cache: &NativeScanCache,
) -> Result<bool> {
    if snapshot.owns_indexed_child(&row.session_id, &row.path, &row.tool, &row.kind) {
        return Ok(true);
    }
    if let Some(kind @ (HarnessKind::Codex | HarnessKind::Claude)) = harness_for_tool(&row.tool) {
        let path = Path::new(&row.path);
        if kind == HarnessKind::Claude
            && path
                .components()
                .any(|component| component.as_os_str() == "subagents")
        {
            return Ok(true);
        }
        // Store keys and retained transcripts need not name a file. Their
        // indexed kind and ownership above remain the classification signals.
        // A store key joins its database path and entry with U+001F, which
        // Windows rejects as a path, so it is never probed as a file.
        if sessionwiki::index::native_id_of(&row.path).is_none()
            || row.path.contains(STORE_KEY_SEPARATOR)
            || !path
                .try_exists()
                .with_context(|| format!("check indexed source {}", path.display()))?
        {
            return Ok(false);
        }
        return native_is_child(kind, Path::new(&row.path), cache)
            .with_context(|| format!("classify indexed {} session {}", row.tool, row.session_id));
    }
    Ok(false)
}

/// One query's view of which indexed rows are visible. A row whose source
/// cannot be classified (a moved or deleted native file) is hidden for this
/// query with a notice; unlike [`is_child`] callers that prune, a read must
/// never fail wholesale because one row is unreadable. Each session is
/// classified at most once per query.
pub(super) struct QueryVisibility<'a> {
    ownership: &'a Snapshot,
    cache: &'a NativeScanCache,
    hidden: HashMap<String, bool>,
    notices: Vec<String>,
}

impl<'a> QueryVisibility<'a> {
    pub(super) fn new(ownership: &'a Snapshot, cache: &'a NativeScanCache) -> Self {
        Self {
            ownership,
            cache,
            hidden: HashMap::new(),
            notices: Vec::new(),
        }
    }

    pub(super) fn ownership(&self) -> &'a Snapshot {
        self.ownership
    }

    /// Whether the query must leave `row` out: it is a child, or it could not
    /// be classified (reported once as a notice and at WARN).
    pub(super) fn is_child_lenient(&mut self, row: &sessionwiki::index::SessionRow) -> bool {
        if let Some(hidden) = self.hidden.get(&row.session_id) {
            return *hidden;
        }
        let hidden = match is_child(row, self.ownership, self.cache) {
            Ok(child) => child,
            Err(error) => {
                tracing::warn!(session_id = %row.session_id, error = %format!("{error:#}"),
                    "skipping an indexed session whose source could not be classified");
                self.notice(format!(
                    "session {} was skipped: its source could not be classified ({})",
                    row.session_id,
                    error.root_cause()
                ));
                true
            }
        };
        self.hidden.insert(row.session_id.clone(), hidden);
        hidden
    }

    /// Report something the answer could not say on its own. Repeats collapse.
    pub(super) fn notice(&mut self, notice: String) {
        if !self.notices.contains(&notice) {
            self.notices.push(notice);
        }
    }

    pub(super) fn take_notices(&mut self) -> Vec<String> {
        std::mem::take(&mut self.notices)
    }
}

impl Adapter for PreparedFiles {
    fn native_id(&self, key: &str) -> Option<String> {
        self.adapter.native_id(key)
    }

    fn name(&self) -> &'static str {
        self.adapter.name()
    }

    fn root(&self) -> Option<PathBuf> {
        self.adapter.root()
    }

    fn reconcile_scope(&self) -> Option<String> {
        self.adapter.reconcile_scope()
    }

    fn discover(&self) -> Discovered {
        Discovered {
            files: self.discovered.files.clone(),
            had_error: self.discovered.had_error,
        }
    }

    fn parse(&self, path: &Path) -> Result<Session> {
        self.adapter.parse(path)
    }

    fn store(&self) -> Option<Store> {
        self.adapter.store()
    }

    fn parse_key(&self, key: &str) -> Result<Session> {
        self.adapter.parse_key(key)
    }

    fn modified_at(&self, key: &str) -> Option<chrono::DateTime<chrono::Utc>> {
        self.adapter.modified_at(key)
    }

    fn path_key_depth(&self) -> Option<usize> {
        self.adapter.path_key_depth()
    }
}

/// Discovery and removal consume the same classification snapshot. An
/// unreadable source is neither indexed nor classified for deletion, and
/// prevents reconciliation of its incomplete listing.
pub(super) fn prepare(
    adapters: Vec<Box<dyn Adapter>>,
    cache: &NativeScanCache,
) -> (Vec<Box<dyn Adapter>>, BTreeSet<String>) {
    let mut prepared: Vec<Box<dyn Adapter>> = Vec::with_capacity(adapters.len());
    let mut excluded = BTreeSet::new();
    for adapter in adapters {
        let kind = match harness_for_tool(adapter.name()) {
            Some(kind @ (HarnessKind::Codex | HarnessKind::Claude)) => kind,
            _ => {
                prepared.push(adapter);
                continue;
            }
        };
        let Discovered {
            files,
            mut had_error,
        } = adapter.discover();
        let mut selected = Vec::with_capacity(files.len());
        for path in files {
            match native_is_child(kind, &path, cache) {
                Ok(false) => selected.push(path),
                Ok(true) => {
                    excluded.insert(path.to_string_lossy().into_owned());
                }
                Err(error) => {
                    had_error = true;
                    tracing::warn!(tool = adapter.name(), path = %path.display(), %error,
                        "could not classify a native session for SessionWiki");
                }
            }
        }
        prepared.push(Box::new(PreparedFiles {
            adapter,
            discovered: Discovered {
                files: selected,
                had_error,
            },
        }));
    }
    (prepared, excluded)
}

/// Excluded rows must be removed before reconciliation; otherwise the library
/// archives them and leaves their transcripts searchable. Include archive-only
/// copies so a later cache rebuild cannot bring a child back.
pub(super) fn prune(
    connection: &mut rusqlite::Connection,
    excluded: &BTreeSet<String>,
    ownership: &Snapshot,
) -> Result<usize> {
    // Classification of existing rows and deletion share one SQLite snapshot.
    let transaction = connection.transaction()?;
    let ids: BTreeSet<String> = transaction
        .prepare(
            "SELECT session_id, path, kind, tool FROM files
             UNION SELECT session_id, path, kind, tool FROM archive",
        )?
        .query_map([], |row| {
            Ok((
                row.get::<_, String>(0)?,
                row.get::<_, String>(1)?,
                row.get::<_, String>(2)?,
                row.get::<_, String>(3)?,
            ))
        })?
        .collect::<rusqlite::Result<Vec<_>>>()?
        .into_iter()
        .filter(|(id, path, kind, tool)| {
            excluded.contains(path) || ownership.owns_indexed_child(id, path, tool, kind)
        })
        .map(|(id, _, _, _)| id)
        .collect();
    if ids.is_empty() {
        return Ok(0);
    }
    for id in &ids {
        // FTS5 external-content tables need the old text before deleting it.
        transaction
            .execute(
                "INSERT INTO msgs(msgs, rowid, text)
             SELECT 'delete', id, text FROM messages WHERE session_id = ?1",
                [id],
            )
            .context("remove a child session from the full-text index")?;
        for table in ["messages", "archive", "tags", "notes", "summaries", "files"] {
            transaction
                .execute(&format!("DELETE FROM {table} WHERE session_id = ?1"), [id])
                .with_context(|| format!("remove child session {id} from {table}"))?;
        }
    }
    transaction
        .commit()
        .context("commit top-level-only index cleanup")?;
    tracing::info!(
        sessions = ids.len(),
        "removed sub-agent sessions from SessionWiki"
    );
    Ok(ids.len())
}

#[cfg(test)]
mod tests {
    use super::super::tags::testing;
    use super::*;

    fn write(path: &Path, text: &str) {
        std::fs::create_dir_all(path.parent().unwrap()).unwrap();
        std::fs::write(path, text).unwrap();
    }

    /// `relative` under `root` with this platform's separators, the spelling
    /// discovery produces and the index stores as text.
    fn under(root: &Path, relative: &str) -> PathBuf {
        relative
            .split('/')
            .fold(root.to_path_buf(), |path, part| path.join(part))
    }

    // Hard-won: 92ae7603: Mjolnir read compressed Codex rollout headers as plain text.
    #[test]
    fn compressed_codex_rollouts_index_parents_and_exclude_children() {
        let _held = testing::lock();
        let (_index, mut connection) = testing::isolated_index();
        let home = tempfile::tempdir().unwrap();
        let parent_id = "019a0000-0000-7000-8000-000000000001";
        let child_id = "019a0000-0000-7000-8000-000000000002";
        let parent = home
            .path()
            .join("sessions")
            .join(format!("rollout-{parent_id}.jsonl.zst"));
        let child = home
            .path()
            .join("archived_sessions")
            .join(format!("rollout-{child_id}.jsonl.zst"));
        for (path, id, source) in [
            (&parent, parent_id, serde_json::json!("cli")),
            (
                &child,
                child_id,
                serde_json::json!({"subagent": {"parent_thread_id": parent_id}}),
            ),
        ] {
            std::fs::create_dir_all(path.parent().unwrap()).unwrap();
            let text = format!(
                "{}\n{}\n",
                serde_json::json!({"type":"session_meta", "payload":{"id":id,"source":source}}),
                serde_json::json!({"type":"event_msg", "payload":{"type":"user_message","message":"compressed quokka"}})
            );
            std::fs::write(
                path,
                ruzstd::encoding::compress_to_vec(
                    text.as_bytes(),
                    ruzstd::encoding::CompressionLevel::Fastest,
                ),
            )
            .unwrap();
        }
        let cache = NativeScanCache::new();
        let (adapters, excluded) = prepare(
            vec![
                Box::new(sessionwiki::adapters::Codex::in_home(home.path())),
                Box::new(sessionwiki::adapters::Codex::archived_in(home.path())),
            ],
            &cache,
        );
        assert!(adapters.iter().all(|adapter| !adapter.discover().had_error));
        assert_eq!(
            excluded,
            BTreeSet::from([child.to_string_lossy().into_owned()])
        );
        sessionwiki::index::sync_with(&mut connection, &adapters, None).unwrap();
        let ownership = Snapshot::default();
        prune(&mut connection, &excluded, &ownership).unwrap();
        let rows = super::super::query_rows_from(
            &connection,
            "",
            10,
            &BTreeSet::new(),
            false,
            &mut QueryVisibility::new(&ownership, &cache),
        )
        .unwrap();
        assert_eq!(rows.len(), 1);
        assert_eq!(rows[0].native_id.as_deref(), Some(parent_id));
    }

    // Hard-won: 92ae7603: the native filter dropped the history adapter's store methods.
    #[test]
    fn codex_history_survives_preparation_and_prunes_native_and_owned_children() {
        let _held = testing::lock();
        let (_index, mut connection) = testing::isolated_index();
        let home = tempfile::tempdir().unwrap();
        let history_path = home.path().join("thread_history_1.sqlite");
        let history = rusqlite::Connection::open(&history_path).unwrap();
        history
            .execute_batch(
                "CREATE TABLE thread_items(thread_id TEXT NOT NULL, turn_id TEXT NOT NULL,
            item_id TEXT NOT NULL, rollout_ordinal INTEGER NOT NULL,
            created_at_ms INTEGER NOT NULL, item_json TEXT NOT NULL,
            item_type TEXT NOT NULL DEFAULT '', updated_at_ordinal INTEGER NOT NULL DEFAULT 0,
            started_at_ms INTEGER, completed_at_ms INTEGER,
            PRIMARY KEY (thread_id, turn_id, item_id));",
            )
            .unwrap();
        let registry = rusqlite::Connection::open(home.path().join("state_5.sqlite")).unwrap();
        registry
            .execute_batch(
                "CREATE TABLE threads(id TEXT PRIMARY KEY, rollout_path TEXT NOT NULL,
            cwd TEXT NOT NULL, title TEXT NOT NULL, source TEXT NOT NULL,
            thread_source TEXT, history_mode TEXT NOT NULL DEFAULT 'paginated');",
            )
            .unwrap();
        let parent = "019a0000-0000-7000-8000-000000000001";
        let native_child = "019a0000-0000-7000-8000-000000000002";
        let owned_child = "019a0000-0000-7000-8000-000000000003";
        for (id, source) in [
            (parent, "cli"),
            (native_child, "subagent"),
            (owned_child, "cli"),
        ] {
            registry
                .execute(
                    "INSERT INTO threads(id, rollout_path, cwd, title, source, thread_source)
                VALUES (?1, '', '/repo', 'registry title', 'cli', ?2)",
                    rusqlite::params![id, source],
                )
                .unwrap();
            let item = serde_json::json!({"type":"userMessage", "id":"u", "content":[{"type":"text", "text":"history quokka"}]}).to_string();
            history.execute("INSERT INTO thread_items(thread_id, turn_id, item_id, rollout_ordinal, created_at_ms, item_json)
                VALUES (?1, 't1', 'i1', 0, 1790000000000, ?2)", rusqlite::params![id, item]).unwrap();
        }
        let ownership = Snapshot {
            child_native_ids: BTreeSet::from([owned_child.to_owned()]),
            ..Snapshot::default()
        };
        let cache = NativeScanCache::new();
        for pass in 0..2 {
            let (adapters, excluded) = prepare(
                vec![Box::new(sessionwiki::adapters::CodexHistory::in_home(
                    home.path(),
                ))],
                &cache,
            );
            assert!(adapters[0].discover().files.is_empty());
            sessionwiki::index::sync_with(&mut connection, &adapters, None).unwrap();
            assert_eq!(
                prune(&mut connection, &excluded, &ownership).unwrap(),
                2,
                "pass {pass}"
            );
            let rows = super::super::query_rows_from(
                &connection,
                "",
                10,
                &BTreeSet::new(),
                false,
                &mut QueryVisibility::new(&ownership, &cache),
            )
            .unwrap();
            assert_eq!(rows.len(), 1, "pass {pass}");
            assert_eq!(rows[0].native_id.as_deref(), Some(parent));
            assert!(!rows[0].archived, "pass {pass}");
            let path: String = connection
                .query_row("SELECT path FROM files", [], |r| r.get(0))
                .unwrap();
            assert_eq!(path, format!("{}\u{1f}{parent}", history_path.display()));
        }
    }

    // Hard-won: 92ae7603: a history key or moved rollout made every listing fail.
    #[test]
    fn missing_sources_use_indexed_kind_and_keep_claude_subagent_paths_hidden() {
        let _held = testing::lock();
        let (_index, connection) = testing::isolated_index();
        let home = tempfile::tempdir().unwrap();
        testing::index_row(&connection, "missing", "codex");
        let path = home
            .path()
            .join("019a0000-0000-7000-8000-000000000001.jsonl");
        connection
            .execute("UPDATE files SET path = ?1", [path.to_string_lossy()])
            .unwrap();
        let mut row = sessionwiki::index::recent(&connection, 1, None, None, None, true)
            .unwrap()
            .remove(0);
        let ownership = Snapshot::default();
        let cache = NativeScanCache::new();
        assert!(!is_child(&row, &ownership, &cache).unwrap());
        row.kind = "sub".to_owned();
        assert!(is_child(&row, &ownership, &cache).unwrap());
        row.kind = "main".to_owned();
        row.tool = "claude-code".to_owned();
        row.path = home
            .path()
            .join("subagents")
            .join("missing.jsonl")
            .to_string_lossy()
            .into_owned();
        assert!(is_child(&row, &ownership, &cache).unwrap());
    }

    #[test]
    fn native_discovery_indexes_parents_and_never_hands_children_to_the_parser() {
        let _held = testing::lock();
        let (_index, mut connection) = testing::isolated_index();
        let home = tempfile::tempdir().unwrap();
        let codex = home.path().join("codex");
        let claude = home.path().join("claude");
        let parent = under(&codex, "sessions/rollout-parent.jsonl");
        let legacy = under(&codex, "sessions/rollout-legacy.jsonl");
        let exec_parent = under(&codex, "sessions/rollout-exec.jsonl");
        let child = under(&codex, "sessions/rollout-child.jsonl");
        let native_parent = under(&claude, "projects/project/parent.jsonl");
        let sdk_parent = under(&claude, "projects/project/sdk-parent.jsonl");
        let sidechain = under(&claude, "projects/project/sidechain.jsonl");
        let nested = under(
            &claude,
            "projects/project/parent/subagents/agent-child.jsonl",
        );
        let message = "\n{\"type\":\"event_msg\",\"payload\":{\"type\":\"user_message\",\"message\":\"quokka transcript\"}}\n";
        write(
            &parent,
            &format!(
                "{{\"type\":\"session_meta\",\"payload\":{{\"id\":\"parent\",\"source\":\"cli\"}}}}{message}"
            ),
        );
        write(
            &legacy,
            &format!("{{\"type\":\"session_meta\",\"payload\":{{\"id\":\"legacy\"}}}}{message}"),
        );
        write(
            &child,
            &format!(
                "{{\"type\":\"session_meta\",\"payload\":{{\"id\":\"child\",\"source\":{{\"subagent\":{{\"parent_thread_id\":\"parent\"}}}}}}}}{message}"
            ),
        );
        write(
            &exec_parent,
            &format!(
                "{{\"type\":\"session_meta\",\"payload\":{{\"id\":\"exec-parent\",\"source\":\"exec\"}}}}{message}"
            ),
        );
        let claude_message = "{\"type\":\"user\",\"message\":{\"role\":\"user\",\"content\":\"quokka transcript\"}}\n";
        write(&native_parent, claude_message);
        write(
            &sdk_parent,
            &format!("{{\"entrypoint\":\"sdk\"}}\n{claude_message}"),
        );
        write(
            &sidechain,
            &format!("{{\"isSidechain\":true}}\n{claude_message}"),
        );
        write(&nested, claude_message);
        let cache = NativeScanCache::new();
        let (adapters, excluded) = prepare(
            vec![
                Box::new(sessionwiki::adapters::Codex::in_home(codex)),
                Box::new(sessionwiki::adapters::ClaudeCode::in_home(claude)),
            ],
            &cache,
        );
        let discovered: BTreeSet<PathBuf> =
            adapters.iter().flat_map(|a| a.discover().files).collect();
        assert_eq!(
            discovered,
            BTreeSet::from([
                parent.clone(),
                legacy.clone(),
                exec_parent.clone(),
                native_parent.clone(),
                sdk_parent.clone(),
            ])
        );
        assert_eq!(
            excluded,
            [child, sidechain, nested]
                .into_iter()
                .map(|p| p.to_string_lossy().into_owned())
                .collect()
        );
        sessionwiki::index::sync_with(&mut connection, &adapters, None).unwrap();
        assert_eq!(
            prune(&mut connection, &excluded, &Snapshot::default()).unwrap(),
            0
        );
        let indexed: BTreeSet<PathBuf> = connection
            .prepare("SELECT path FROM files")
            .unwrap()
            .query_map([], |r| r.get::<_, String>(0))
            .unwrap()
            .map(|r| PathBuf::from(r.unwrap()))
            .collect();
        assert_eq!(indexed, discovered);
        assert!(parent.exists() && native_parent.exists());
    }

    #[test]
    fn unreadable_native_metadata_is_not_evidence_to_delete_a_session() {
        let home = tempfile::tempdir().unwrap();
        let path = home.path().join("sessions/rollout-broken.jsonl");
        write(&path, "this is not JSON\n");
        let (adapters, excluded) = prepare(
            vec![Box::new(sessionwiki::adapters::Codex::in_home(
                home.path().to_owned(),
            ))],
            &NativeScanCache::new(),
        );
        assert!(excluded.is_empty());
        let discovery = adapters[0].discover();
        assert!(discovery.had_error);
        assert!(discovery.files.is_empty());
    }

    #[test]
    fn pruning_removes_live_archived_and_misclassified_children_including_curation() {
        let _held = testing::lock();
        let (_index, mut connection) = testing::isolated_index();
        for id in [
            "parent",
            "child",
            "owned-child",
            "native-child",
            "archive-child",
        ] {
            testing::index_row(&connection, id, super::super::TOOL);
            connection
                .execute(
                    "INSERT INTO messages(session_id, role, text) VALUES (?1, 'user', 'quokka')",
                    [id],
                )
                .unwrap();
            connection
                .execute(
                    "INSERT INTO msgs(rowid, text) VALUES (?1, 'quokka')",
                    [connection.last_insert_rowid()],
                )
                .unwrap();
            connection
                .execute("INSERT INTO tags VALUES (?1, 'curated')", [id])
                .unwrap();
            connection
                .execute("INSERT INTO notes VALUES (?1, 'note', 'now')", [id])
                .unwrap();
            connection
                .execute("INSERT INTO summaries VALUES (?1, 'summary', 'now')", [id])
                .unwrap();
        }
        connection
            .execute(
                "UPDATE files SET kind = 'sub' WHERE session_id = 'child'",
                [],
            )
            .unwrap();
        // An archive can survive without its cache row, and must not rehydrate.
        connection.execute("INSERT INTO archive(session_id, path, mtime, size, tool, kind, transcript, touched, archived_at) VALUES ('archive-child', '/archive/child', 0, 0, 'codex', 'sub', '[]', '[]', 'now')", []).unwrap();
        connection
            .execute("DELETE FROM files WHERE session_id = 'archive-child'", [])
            .unwrap();
        let excluded = BTreeSet::from(["/checkpoints/native-child".to_owned()]);
        let children = BTreeSet::from(["owned-child".to_owned()]);
        let ownership = Snapshot {
            child_session_ids: children,
            ..Snapshot::default()
        };
        assert_eq!(prune(&mut connection, &excluded, &ownership).unwrap(), 4);
        assert_eq!(prune(&mut connection, &excluded, &ownership).unwrap(), 0);
        for table in ["files", "messages", "tags", "notes", "summaries"] {
            let ids: Vec<String> = connection
                .prepare(&format!("SELECT session_id FROM {table}"))
                .unwrap()
                .query_map([], |r| r.get(0))
                .unwrap()
                .map(Result::unwrap)
                .collect();
            assert_eq!(ids, ["parent"], "{table}");
        }
        assert_eq!(
            connection
                .query_row("SELECT count(*) FROM archive", [], |r| r.get::<_, i64>(0))
                .unwrap(),
            0
        );
        assert_eq!(
            sessionwiki::index::search(&connection, "quokka", 10, None, None)
                .unwrap()
                .len(),
            1
        );
        connection
            .execute(
                "INSERT INTO msgs(msgs, rank) VALUES ('integrity-check', 1)",
                [],
            )
            .unwrap();
    }
}
