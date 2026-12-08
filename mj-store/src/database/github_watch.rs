//! Durable GitHub polling cursors and per-session watches.

use super::*;
use mj_core::github_item::GithubEventKind;
use mj_core::mailbox::{GithubQueryChange, LifecycleRecipient, MailboxEvent, MailboxEventBody};

pub(super) fn clear_github_subscriptions_with(
    connection: &Connection,
    session_id: &str,
    ordinal: u64,
) -> Result<()> {
    connection.execute(
        "DELETE FROM github_watch_subscriptions WHERE session_id = ?1",
        [session_id],
    )?;
    connection.execute(
        "DELETE FROM github_query_subscriptions WHERE session_id = ?1",
        [session_id],
    )?;
    connection.execute(
        "DELETE FROM github_watch_self_actions WHERE session_id = ?1",
        [session_id],
    )?;
    connection.execute_batch("DELETE FROM github_watch_items WHERE NOT EXISTS (SELECT 1 FROM github_watch_subscriptions s WHERE s.owner = github_watch_items.owner AND s.repo = github_watch_items.repo AND s.number = github_watch_items.number)")?;
    connection.execute(
        "INSERT INTO github_watch_tool_cursors(session_id, scanned_update_ordinal, clear_ordinal)
         VALUES (?1, MAX(COALESCE((SELECT update_ordinal FROM materialized_transcript_items WHERE session_id = ?1 ORDER BY update_ordinal DESC LIMIT 1), -1), ?2), ?2)
         ON CONFLICT(session_id) DO UPDATE SET scanned_update_ordinal = excluded.scanned_update_ordinal, clear_ordinal = excluded.clear_ordinal",
        params![session_id, ordinal],
    )?;
    Ok(())
}

fn github_clear_frontier_with(connection: &Connection, session_id: &str) -> Result<Option<u64>> {
    let (clear_ordinal, applied_ordinal): (u64, u64) = connection.query_row(
        "SELECT COALESCE((SELECT through_ordinal FROM mailbox_reset_frontiers WHERE session_id=?1), 0),
                COALESCE((SELECT applied_event_ordinal FROM materialized_sessions WHERE session_id=?1), 0)",
        [session_id],
        |row| Ok((row.get(0)?, row.get(1)?)),
    )?;
    if applied_ordinal < clear_ordinal {
        return Ok(None);
    }
    Ok(Some(clear_ordinal))
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct GithubRepoCursor {
    pub updated_at: String,
    pub watch_started_at: String,
    pub reconciled_through: String,
    /// Where the one-time read of the repository's whole history stops: the
    /// main feed's cursor when a query subscription first needed the history.
    /// `None` until then.
    pub history_until: Option<String>,
    /// How far the history read has got. With `history_until`, the point to
    /// resume from; a restart at `history_until` reads that second again.
    pub history_through: Option<String>,
    /// The history read finished its range. Reaching `history_until` is not
    /// enough: items tied at that time may remain on later pages.
    pub history_complete: bool,
}

impl GithubRepoCursor {
    /// The range the history read still has to cover, as `(from, until)`.
    pub fn history_remaining(&self) -> Option<(&str, &str)> {
        let (until, through) = self
            .history_until
            .as_deref()
            .zip(self.history_through.as_deref())?;
        (!self.history_complete).then_some((through, until))
    }
}

/// What the feed says about an item beyond its text: the state a query tests.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct GithubItemFacets {
    pub open: bool,
    pub labels: Vec<String>,
    pub assignees: Vec<String>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub struct GithubSeenItem {
    pub number: i64,
    pub kind: String,
    pub title: String,
    pub url: String,
    pub author: String,
    pub body: String,
    pub created_at: String,
    pub updated_at: String,
    /// `None` for an item stored without them.
    pub facets: Option<GithubItemFacets>,
}

/// A session's subscription to a GitHub search query.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct GithubQuerySubscription {
    pub id: i64,
    pub session_id: String,
    pub owner: String,
    pub repo: String,
    pub follow: bool,
    pub created_at: String,
    pub query: String,
}

pub struct NewGithubQuerySubscription {
    pub session_id: String,
    pub owner: String,
    pub repo: String,
    pub follow: bool,
    pub clear_ordinal: u64,
    pub created_at: String,
    pub query: String,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct GithubQuerySubscribed {
    pub id: i64,
    /// Whether the repository's history was already read, so matching started.
    pub active: bool,
}

/// Decides, inside the write transaction that stores an item, whether the item
/// is in the result set of a stored query. The store does not know the query
/// language; the caller supplies it.
pub trait GithubQueryMatcher: Send {
    /// `None` when the subscription's query cannot be evaluated for this item,
    /// either because the stored text no longer parses or because the item has
    /// no facets. The subscription is then skipped for the item.
    fn matches(
        &mut self,
        subscription: &GithubQuerySubscription,
        item: &GithubSeenItem,
    ) -> Option<bool>;
}

/// A matcher for writers that have no queries to evaluate.
pub struct NoGithubQueries;

impl GithubQueryMatcher for NoGithubQueries {
    fn matches(&mut self, _: &GithubQuerySubscription, _: &GithubSeenItem) -> Option<bool> {
        None
    }
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum GithubSubscriptionRole {
    Creator,
    Participant,
}
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct GithubWatchSubscription {
    pub session_id: String,
    pub role: GithubSubscriptionRole,
    pub subscribed_at: String,
}
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct GithubItemWatch {
    pub owner: String,
    pub repo: String,
    pub number: i64,
    pub kind: String,
    pub title: String,
    pub url: String,
    pub created_at: String,
    pub timeline_at: String,
    pub timeline_id: i64,
    pub review_comments_at: String,
    pub review_comments_id: i64,
    pub processed_at: String,
    pub recorded_updated_at: Option<String>,
}
#[derive(Debug, Clone)]
pub struct GithubSelfAction {
    pub tool_stable_id: String,
    pub github_event_kind: Option<GithubEventKind>,
    pub github_event_id: Option<i64>,
    pub started_at_ms: i64,
    pub completed_at_ms: i64,
}
pub struct GithubWatchRegistration {
    pub owner: String,
    pub repo: String,
    pub number: i64,
    pub session_id: String,
    pub clear_ordinal: u64,
    pub role: GithubSubscriptionRole,
    pub subscribed_at: String,
    pub kind: String,
    pub title: String,
    pub url: String,
    pub created_at: String,
    pub self_action: Option<GithubSelfAction>,
}
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct GithubSessionTurnWindow {
    pub started_at_ms: i64,
    pub completed_at_ms: Option<i64>,
}
/// Initialize the watch boundary once, before the first network request.
pub fn github_repo_cursor(owner: &str, repo: &str) -> Result<GithubRepoCursor> {
    let owner = owner.to_owned();
    let repo = repo.to_owned();
    submit_database_write("github_repo_cursor", move |connection| {
        let now = Utc::now().to_rfc3339();
        connection.execute(
            "INSERT INTO github_watch_cursors(owner, repo, updated_at, watch_started_at, reconciled_through)
             VALUES (?1, ?2, ?3, ?3, ?3) ON CONFLICT(owner, repo) DO NOTHING",
            params![owner, repo, now],
        )?;
        Ok(connection.query_row(
            "SELECT updated_at, watch_started_at, reconciled_through, history_until, history_through, history_complete FROM github_watch_cursors WHERE owner=?1 AND repo=?2",
            params![owner, repo],
            |row| Ok(GithubRepoCursor { updated_at: row.get(0)?, watch_started_at: row.get(1)?, reconciled_through: row.get(2)?, history_until: row.get(3)?, history_through: row.get(4)?, history_complete: row.get(5)? }),
        )?)
    })
}

pub enum GithubFeedProgress {
    Main(String),
    Reconciled(String),
    /// The one-time read of the whole history. `complete` only when the range
    /// has been read to its end.
    History {
        through: String,
        complete: bool,
    },
}

/// Recording never depends on classification or delivery. Each page is durable.
///
/// The page's items, its cursor, and every query-subscription decision it
/// causes are one transaction, so a page is either part of a subscription's
/// baseline or compared against it, never both and never neither.
pub fn record_github_page(
    owner: String,
    repo: String,
    items: Vec<GithubSeenItem>,
    progress: GithubFeedProgress,
    mut matcher: impl GithubQueryMatcher + 'static,
) -> Result<()> {
    let enqueued = submit_database_write("record_github_page", move |connection| {
        let tx = connection.transaction()?;
        let subscriptions = query_subscriptions_for_repository(&tx, &owner, &repo)?;
        let mut enqueued = false;
        for item in &items {
            enqueued |= write_seen_item(&tx, &owner, &repo, item, &subscriptions, &mut matcher)?;
        }
        match progress {
            GithubFeedProgress::Main(through) => {
                tx.execute(
                    "UPDATE github_watch_cursors SET updated_at=?3 WHERE owner=?1 AND repo=?2
                     AND julianday(updated_at) <= julianday(?3)",
                    params![owner, repo, through],
                )?;
            }
            GithubFeedProgress::Reconciled(through) => {
                tx.execute(
                    "UPDATE github_watch_cursors SET reconciled_through=?3 WHERE owner=?1 AND repo=?2
                     AND julianday(reconciled_through) <= julianday(?3)",
                    params![owner, repo, through],
                )?;
            }
            GithubFeedProgress::History { through, complete } => {
                tx.execute(
                    "UPDATE github_watch_cursors SET history_through=?3,
                         history_complete = history_complete OR ?4
                     WHERE owner=?1 AND repo=?2 AND history_until IS NOT NULL
                     AND (history_through IS NULL OR julianday(history_through) <= julianday(?3))",
                    params![owner, repo, through, complete],
                )?;
            }
        }
        tx.commit()?;
        Ok(enqueued)
    })?;
    if enqueued {
        crate::mailbox_outbox::notify_mailbox_outbox_changed();
    }
    Ok(())
}

fn history_is_complete(tx: &Connection, owner: &str, repo: &str) -> Result<bool> {
    Ok(tx
        .query_row(
            "SELECT history_complete FROM github_watch_cursors WHERE owner=?1 AND repo=?2",
            params![owner, repo],
            |row| row.get(0),
        )
        .optional()?
        .unwrap_or(false))
}

fn query_subscriptions_for_repository(
    tx: &Connection,
    owner: &str,
    repo: &str,
) -> Result<Vec<GithubQuerySubscription>> {
    let mut statement = tx.prepare(
        "SELECT id, session_id, owner, repo, follow, created_at, query
         FROM github_query_subscriptions WHERE owner=?1 AND repo=?2 ORDER BY id",
    )?;
    statement
        .query_map(params![owner, repo], query_subscription_from_row)?
        .map(|row| row.map_err(Into::into))
        .collect()
}

fn query_subscription_from_row(
    row: &rusqlite::Row<'_>,
) -> rusqlite::Result<GithubQuerySubscription> {
    Ok(GithubQuerySubscription {
        id: row.get(0)?,
        session_id: row.get(1)?,
        owner: row.get(2)?,
        repo: row.get(3)?,
        follow: row.get(4)?,
        created_at: row.get(5)?,
        query: row.get(6)?,
    })
}

const SEEN_ITEM_COLUMNS: &str = "i.number, i.kind, i.title, i.url, i.author, i.body, i.created_at, i.updated_at, f.state, f.labels, f.assignees";
const SEEN_ITEM_JOIN: &str = "github_seen_items i LEFT JOIN github_seen_item_facets f ON f.owner=i.owner AND f.repo=i.repo AND f.number=i.number";

fn seen_item_from_row(row: &rusqlite::Row<'_>) -> rusqlite::Result<GithubSeenItem> {
    let json = |index: usize| -> rusqlite::Result<Option<Vec<String>>> {
        row.get::<_, Option<String>>(index)?
            .map(|text| {
                serde_json::from_str(&text).map_err(|error| {
                    rusqlite::Error::FromSqlConversionFailure(
                        index,
                        rusqlite::types::Type::Text,
                        Box::new(error),
                    )
                })
            })
            .transpose()
    };
    let state: Option<String> = row.get(8)?;
    let facets = match (state, json(9)?, json(10)?) {
        (Some(state), Some(labels), Some(assignees)) => Some(GithubItemFacets {
            open: state == "open",
            labels,
            assignees,
        }),
        _ => None,
    };
    Ok(GithubSeenItem {
        number: row.get(0)?,
        kind: row.get(1)?,
        title: row.get(2)?,
        url: row.get(3)?,
        author: row.get(4)?,
        body: row.get(5)?,
        created_at: row.get(6)?,
        updated_at: row.get(7)?,
        facets,
    })
}

fn load_seen_item_in(
    tx: &Connection,
    owner: &str,
    repo: &str,
    number: i64,
) -> Result<Option<GithubSeenItem>> {
    Ok(tx
        .query_row(
            &format!("SELECT {SEEN_ITEM_COLUMNS} FROM {SEEN_ITEM_JOIN} WHERE i.owner=?1 AND i.repo=?2 AND i.number=?3"),
            params![owner, repo, number],
            seen_item_from_row,
        )
        .optional()?)
}

/// How `item` came to match `subscription`, if it did so just now. `previous` is
/// the item's stored state before this write. Nothing is dropped for lack of
/// information: an item whose earlier state is unknown is reported as new when
/// it was created after the subscription, and as unconfirmed otherwise.
fn query_change(
    matcher: &mut dyn GithubQueryMatcher,
    subscription: &GithubQuerySubscription,
    item: &GithubSeenItem,
    previous: Option<&GithubSeenItem>,
) -> Option<GithubQueryChange> {
    if earlier(&item.updated_at, &subscription.created_at)
        || matcher.matches(subscription, item) != Some(true)
    {
        return None;
    }
    let before = previous
        .filter(|previous| previous.facets.is_some())
        .and_then(|previous| matcher.matches(subscription, previous));
    match before {
        Some(true) => None,
        Some(false) => Some(GithubQueryChange::Entered),
        None if earlier(&item.created_at, &subscription.created_at) => {
            Some(GithubQueryChange::Unconfirmed)
        }
        None => Some(GithubQueryChange::New),
    }
}

/// Store an item's newest state and decide, against its previous state, which
/// query subscriptions of the repository it has just entered. Pending ones
/// count too: the history read is what makes their baseline complete, not what
/// switches them on. Returns whether mail was queued.
fn write_seen_item(
    tx: &Connection,
    owner: &str,
    repo: &str,
    item: &GithubSeenItem,
    subscriptions: &[GithubQuerySubscription],
    matcher: &mut dyn GithubQueryMatcher,
) -> Result<bool> {
    let previous = if subscriptions.is_empty() {
        None
    } else {
        load_seen_item_in(tx, owner, repo, item.number)?
    };
    let stored = tx.execute(
        "INSERT INTO github_seen_items(owner, repo, number, kind, title, url, author, body, created_at, updated_at)
         VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7, ?8, ?9, ?10)
         ON CONFLICT(owner, repo, number) DO UPDATE SET kind=excluded.kind, title=excluded.title,
            url=excluded.url, author=excluded.author, body=excluded.body,
            created_at=excluded.created_at, updated_at=excluded.updated_at
         WHERE julianday(excluded.updated_at) >= julianday(github_seen_items.updated_at)",
        params![owner, repo, item.number, item.kind, item.title, item.url, item.author, item.body, item.created_at, item.updated_at],
    )? > 0;
    if !stored {
        return Ok(false);
    }
    match &item.facets {
        Some(facets) => {
            tx.execute(
                "INSERT INTO github_seen_item_facets(owner, repo, number, updated_at, state, labels, assignees)
                 VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7)
                 ON CONFLICT(owner, repo, number) DO UPDATE SET updated_at=excluded.updated_at,
                    state=excluded.state, labels=excluded.labels, assignees=excluded.assignees",
                params![
                    owner,
                    repo,
                    item.number,
                    item.updated_at,
                    if facets.open { "open" } else { "closed" },
                    serde_json::to_string(&facets.labels)?,
                    serde_json::to_string(&facets.assignees)?,
                ],
            )?;
        }
        // Facets for an older state of this item would be read as its current one.
        None => {
            tx.execute(
                "DELETE FROM github_seen_item_facets WHERE owner=?1 AND repo=?2 AND number=?3",
                params![owner, repo, item.number],
            )?;
        }
    }
    let mut enqueued = false;
    for subscription in subscriptions {
        if let Some(change) = query_change(matcher, subscription, item, previous.as_ref()) {
            enqueued |= deliver_query_match(tx, subscription, item, change)?;
        }
    }
    Ok(enqueued)
}

/// Queue the match for the subscribing session, and with `follow` register the
/// item as `gh_subscribe(target)` would. The event key names the item's state,
/// so replaying the commit cannot deliver one match twice.
fn deliver_query_match(
    tx: &Connection,
    subscription: &GithubQuerySubscription,
    item: &GithubSeenItem,
    change: GithubQueryChange,
) -> Result<bool> {
    let key = format!(
        "github-query:{}:{}/{}#{}:{}",
        subscription.id, subscription.owner, subscription.repo, item.number, item.updated_at
    );
    let body = &item.body[..item
        .body
        .floor_char_boundary(mj_core::mailbox::MAILBOX_COMMENT_BODY_LIMIT)];
    let json = github_mailbox_event_json(
        &key,
        MailboxEventBody::GithubQueryMatch {
            subscription_id: format!("ghq-{}", subscription.id),
            query: subscription.query.clone(),
            item_kind: if item.kind == "pull_request" {
                mj_core::github_item::GithubItemKind::PullRequest
            } else {
                mj_core::github_item::GithubItemKind::Issue
            },
            number: item.number as u64,
            title: item.title.clone(),
            author: item.author.clone(),
            body: body.to_owned(),
            change,
            repo: Some(format!("{}/{}", subscription.owner, subscription.repo)),
        },
        true,
        &item.updated_at,
    )?;
    let enqueued = enqueue_github_event(tx, &key, &subscription.session_id, &json, true)?;
    if subscription.follow {
        // From the state that matched, so a comment after it is not missed.
        register_github_watch(
            tx,
            &GithubWatchRegistration {
                owner: subscription.owner.clone(),
                repo: subscription.repo.clone(),
                number: item.number,
                session_id: subscription.session_id.clone(),
                clear_ordinal: 0,
                role: GithubSubscriptionRole::Participant,
                subscribed_at: item.updated_at.clone(),
                kind: item.kind.clone(),
                title: item.title.clone(),
                url: item.url.clone(),
                created_at: item.created_at.clone(),
                self_action: None,
            },
        )?;
    }
    Ok(enqueued)
}

/// Save a query subscription for a session that has not been cleared or closed,
/// or return the session's identical one. The first subscription in a
/// repository starts the history read. In the same transaction, report the
/// stored items that changed since `created_at` and match now, which a feed
/// page committed between the cutoff and this insert would otherwise have
/// skipped.
pub fn insert_github_query_subscription(
    new: NewGithubQuerySubscription,
    mut matcher: impl GithubQueryMatcher + 'static,
) -> Result<Option<GithubQuerySubscribed>> {
    let (subscribed, enqueued) = submit_database_write(
        "insert_github_query_subscription",
        move |connection| {
            let tx = connection.transaction()?;
            if github_clear_frontier_with(&tx, &new.session_id)? != Some(new.clear_ordinal) {
                return Ok((None, false));
            }
            let live: bool = tx.query_row(
                "SELECT EXISTS(SELECT 1 FROM sessions WHERE session_id=?1 AND state <> 'destroyed-with-data-loss')",
                [&new.session_id],
                |row| row.get(0),
            )?;
            if !live {
                return Ok((None, false));
            }
            tx.execute(
                "INSERT INTO github_watch_cursors(owner, repo, updated_at, watch_started_at, reconciled_through)
                 VALUES (?1, ?2, ?3, ?3, ?3) ON CONFLICT(owner, repo) DO NOTHING",
                params![new.owner, new.repo, Utc::now().to_rfc3339()],
            )?;
            // The first subscription that needs the history starts its read.
            tx.execute(
                "UPDATE github_watch_cursors SET history_until=updated_at, history_through=?3
                 WHERE owner=?1 AND repo=?2 AND history_until IS NULL",
                params![new.owner, new.repo, GITHUB_HISTORY_START],
            )?;
            let active = history_is_complete(&tx, &new.owner, &new.repo)?;
            // The same request again, such as a replay after a daemon handoff,
            // finds the subscription it made.
            let existing = tx
                .query_row(
                    "SELECT id FROM github_query_subscriptions
                     WHERE session_id=?1 AND owner=?2 AND repo=?3 AND query=?4 AND follow=?5",
                    params![new.session_id, new.owner, new.repo, new.query, new.follow],
                    |row| row.get(0),
                )
                .optional()?;
            if let Some(id) = existing {
                tx.commit()?;
                return Ok((Some(GithubQuerySubscribed { id, active }), false));
            }
            tx.execute(
                "INSERT INTO github_query_subscriptions(session_id, owner, repo, follow, clear_ordinal, created_at, query)
                 VALUES (?1, ?2, ?3, ?4, ?5, ?6, ?7)",
                params![
                    new.session_id,
                    new.owner,
                    new.repo,
                    new.follow,
                    new.clear_ordinal,
                    new.created_at,
                    new.query,
                ],
            )?;
            let subscription = GithubQuerySubscription {
                id: tx.last_insert_rowid(),
                session_id: new.session_id,
                owner: new.owner,
                repo: new.repo,
                follow: new.follow,
                created_at: new.created_at,
                query: new.query,
            };
            let items = {
                let mut statement = tx.prepare(&format!(
                    "SELECT {SEEN_ITEM_COLUMNS} FROM {SEEN_ITEM_JOIN}
                     WHERE i.owner=?1 AND i.repo=?2 AND julianday(i.updated_at) >= julianday(?3)
                     ORDER BY i.number"
                ))?;
                statement
                    .query_map(
                        params![
                            subscription.owner,
                            subscription.repo,
                            subscription.created_at
                        ],
                        seen_item_from_row,
                    )?
                    .collect::<rusqlite::Result<Vec<_>>>()?
            };
            let mut enqueued = false;
            for item in &items {
                // An item stored without facets cannot be tested; the feed
                // rewrites it with them on its next change.
                if let Some(change) = query_change(&mut matcher, &subscription, item, None) {
                    enqueued |= deliver_query_match(&tx, &subscription, item, change)?;
                }
            }
            let id = subscription.id;
            tx.commit()?;
            Ok((Some(GithubQuerySubscribed { id, active }), enqueued))
        },
    )?;
    if enqueued {
        crate::mailbox_outbox::notify_mailbox_outbox_changed();
    }
    Ok(subscribed)
}

/// The first instant the history read asks GitHub for. GitHub's issues
/// endpoint returns no items for a `since` anywhere on 1970-01-01 (verified
/// 2026-12-07), so the read starts before GitHub's launch in 2008, which no
/// item can precede.
const GITHUB_HISTORY_START: &str = "2007-01-01T00:00:00Z";

/// The session's query subscriptions, each with whether its repository's
/// history is read, which is the one thing that makes a subscription active.
pub fn list_github_query_subscriptions(
    session_id: &str,
) -> Result<Vec<(GithubQuerySubscription, bool)>> {
    let connection = open_reader(&database_path())?;
    let mut statement = connection.prepare(
        "SELECT s.id, s.session_id, s.owner, s.repo, s.follow, s.created_at, s.query,
                COALESCE(c.history_complete, 0)
         FROM github_query_subscriptions s
         LEFT JOIN github_watch_cursors c ON c.owner=s.owner AND c.repo=s.repo
         WHERE s.session_id=?1 ORDER BY s.id",
    )?;
    statement
        .query_map([session_id], |row| {
            Ok((query_subscription_from_row(row)?, row.get(7)?))
        })?
        .map(|row| row.map_err(Into::into))
        .collect()
}

/// Whether `session_id` owned subscription `id`; only its owner can delete it.
pub fn delete_github_query_subscription(session_id: String, id: i64) -> Result<bool> {
    submit_database_write("delete_github_query_subscription", move |connection| {
        Ok(connection.execute(
            "DELETE FROM github_query_subscriptions WHERE id=?1 AND session_id=?2",
            params![id, session_id],
        )? > 0)
    })
}

/// The repositories whose history read was asked for and is not finished, with
/// the sessions that hold a query subscription there.
pub fn load_github_history_pending() -> Result<Vec<(String, String, String)>> {
    let connection = open_reader(&database_path())?;
    let mut statement = connection.prepare(
        "SELECT DISTINCT s.owner, s.repo, s.session_id
         FROM github_query_subscriptions s
         JOIN github_watch_cursors c ON c.owner=s.owner AND c.repo=s.repo
         WHERE c.history_until IS NOT NULL AND c.history_complete = 0
         ORDER BY s.owner, s.repo, s.session_id",
    )?;
    statement
        .query_map([], |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)))?
        .map(|row| row.map_err(Into::into))
        .collect()
}

/// Every repository with a query subscription and the sessions that hold one.
pub fn load_github_query_subscribers() -> Result<Vec<(String, String, String)>> {
    let connection = open_reader(&database_path())?;
    let mut statement = connection.prepare(
        "SELECT DISTINCT owner, repo, session_id FROM github_query_subscriptions ORDER BY owner, repo, session_id",
    )?;
    statement
        .query_map([], |row| Ok((row.get(0)?, row.get(1)?, row.get(2)?)))?
        .map(|row| row.map_err(Into::into))
        .collect()
}

/// Claim before requesting pages so failures and restarts cannot exceed the hourly rate.
pub fn claim_github_reconciliation(owner: String, repo: String, now_ms: i64) -> Result<bool> {
    submit_database_write("claim_github_reconciliation", move |connection| {
        Ok(connection.execute(
            "UPDATE github_watch_cursors SET last_reconciled_at_ms=?3
             WHERE owner=?1 AND repo=?2 AND (last_reconciled_at_ms IS NULL OR last_reconciled_at_ms <= ?4)",
            params![owner, repo, now_ms, now_ms.saturating_sub(3_600_000)],
        )? != 0)
    })
}

pub fn load_github_seen_items(owner: &str, repo: &str) -> Result<Vec<GithubSeenItem>> {
    let connection = open_reader(&database_path())?;
    let mut statement = connection.prepare(&format!(
        "SELECT {SEEN_ITEM_COLUMNS} FROM {SEEN_ITEM_JOIN}
         WHERE i.owner=?1 AND i.repo=?2 ORDER BY i.created_at, i.number"
    ))?;
    statement
        .query_map(params![owner, repo], seen_item_from_row)?
        .map(|row| row.map_err(Into::into))
        .collect()
}

/// Whether a row was stored. A key already present, and a target that is gone,
/// store nothing.
fn enqueue_github_event(
    tx: &Connection,
    key: &str,
    target: &str,
    json: &str,
    wake: bool,
) -> Result<bool> {
    Ok(tx.execute(
        "INSERT INTO mailbox_outbox(event_key, target_session_id, event_json, wake, unpark, created_at)
         VALUES (?1, ?2, ?3, ?4, 0, ?5) ON CONFLICT(event_key) DO NOTHING",
        params![key, target, json, wake, Utc::now().to_rfc3339()],
    )? > 0)
}

fn github_mailbox_event_json(
    key: &str,
    body: MailboxEventBody,
    wake: bool,
    timestamp: &str,
) -> Result<String> {
    let created_at_ms = chrono::DateTime::parse_from_rfc3339(timestamp)
        .context("invalid GitHub timeline timestamp")?
        .timestamp_millis()
        .max(0) as u64;
    Ok(serde_json::to_string(&MailboxEvent {
        key: key.to_owned(),
        source: "github".into(),
        wake,
        created_at_ms,
        body,
    })?)
}

type TurnWindows = BTreeMap<String, Option<Vec<GithubSessionTurnWindow>>>;

/// Whether `session_id` itself caused a GitHub action: the action's author is
/// the shared credential's account, and it happened during one of the
/// session's turns. The session already knows what it did, so delivering it,
/// even without a wake, would echo it into its context. Runs inside the write
/// transaction that decides delivery. A session whose turns cannot be read gets
/// the event.
fn authored_during_session_turn(
    tx: &rusqlite::Transaction<'_>,
    windows_by_session: &mut TurnWindows,
    credential_login: Option<&str>,
    author_login: Option<&str>,
    created_at: Option<&str>,
    session_id: &str,
) -> bool {
    let Some((credential_login, author_login)) = credential_login.zip(author_login) else {
        return false;
    };
    if !credential_login.eq_ignore_ascii_case(author_login) {
        return false;
    }
    let Some(created_at_ms) = created_at
        .and_then(|at| chrono::DateTime::parse_from_rfc3339(at).ok())
        .map(|at| at.timestamp_millis())
    else {
        return false;
    };
    let created_at_ms = floor_to_second(created_at_ms);
    let windows = windows_by_session
        .entry(session_id.to_owned())
        .or_insert_with(|| match session_turn_windows(tx, session_id) {
            Ok(windows) => Some(windows),
            Err(error) => {
                tracing::warn!(
                    %session_id,
                    error = %format!("{error:#}"),
                    "could not read transcript turn windows for GitHub activity; delivering it"
                );
                None
            }
        });
    windows.as_ref().is_some_and(|windows| {
        windows.iter().any(|window| {
            created_at_ms >= floor_to_second(window.started_at_ms)
                && window
                    .completed_at_ms
                    .is_none_or(|completed_at_ms| created_at_ms < ceil_to_second(completed_at_ms))
        })
    })
}

fn floor_to_second(timestamp_ms: i64) -> i64 {
    timestamp_ms.div_euclid(1_000) * 1_000
}

fn ceil_to_second(timestamp_ms: i64) -> i64 {
    let floor = floor_to_second(timestamp_ms);
    if floor == timestamp_ms {
        timestamp_ms
    } else {
        floor + 1_000
    }
}

/// Reconstruct turn intervals from the same persisted start and completion
/// facts exposed by the transcript projection. An unmatched start counts only
/// when the materialized projection still names it as the active turn.
/// Turns the harness starts on its own have neither fact; see
/// [`harness_turn_windows`].
fn session_turn_windows(
    tx: &rusqlite::Transaction<'_>,
    session_id: &str,
) -> Result<Vec<GithubSessionTurnWindow>> {
    let bodies = {
        let mut statement = tx.prepare(
            "SELECT body FROM api_events
             WHERE session_id=?1
               AND json_extract(body, '$.type') IN ('turn_started', 'turn_ended')
             ORDER BY seq",
        )?;
        statement
            .query_map([session_id], |row| row.get::<_, String>(0))?
            .collect::<rusqlite::Result<Vec<_>>>()?
    };
    let mut starts = BTreeMap::<String, i64>::new();
    let mut prompt_turn_starts = BTreeSet::new();
    let mut windows = Vec::new();
    for body in bodies {
        let event: mj_core::storage::ApiEventData = serde_json::from_str(&body)?;
        match event {
            mj_core::storage::ApiEventData::TurnStarted { turn } => {
                prompt_turn_starts.insert(turn.turn_start_position as i64);
                if turn.steered_into.is_none() {
                    starts.insert(turn.command_id, turn.started_at_ms);
                }
            }
            mj_core::storage::ApiEventData::TurnEnded { turn } => {
                if let Some(started_at_ms) = starts.remove(&turn.command_id) {
                    windows.push(GithubSessionTurnWindow {
                        started_at_ms,
                        completed_at_ms: Some(turn.completed_at_ms),
                    });
                }
            }
            _ => {}
        }
    }
    let (running, active_turn_json): (bool, Option<String>) = tx
        .query_row(
            "SELECT execution_state='running', active_turn_json
             FROM materialized_sessions WHERE session_id=?1",
            [session_id],
            |row| Ok((row.get(0)?, row.get(1)?)),
        )
        .optional()?
        .unwrap_or_default();
    let active_turn = active_turn_json
        .map(|json| serde_json::from_str::<Option<MaterializedTurn>>(&json))
        .transpose()?
        .flatten();
    let harness_turn_running = running && active_turn.is_none();
    if let Some(active_turn) = active_turn {
        let started_at_ms = starts
            .remove(
                active_turn
                    .steered_into
                    .as_deref()
                    .unwrap_or(&active_turn.command_id),
            )
            .unwrap_or(active_turn.started_at_ms);
        windows.push(GithubSessionTurnWindow {
            started_at_ms,
            completed_at_ms: None,
        });
    }
    windows.extend(harness_turn_windows(
        tx,
        session_id,
        &prompt_turn_starts,
        harness_turn_running,
    )?);
    Ok(windows)
}

/// A turn the harness starts on its own, such as work a finished background
/// command woke, records a turn completion but no prompt turn start. Its "Agent continued on its own"
/// marker starts it. The agent's last message, thought or tool call before
/// the next turn or restart ends it. A running session with no active prompt
/// is still in the last such turn.
fn harness_turn_windows(
    tx: &rusqlite::Transaction<'_>,
    session_id: &str,
    prompt_turn_starts: &BTreeSet<i64>,
    harness_turn_running: bool,
) -> Result<Vec<GithubSessionTurnWindow>> {
    let markers = {
        let mut statement = tx.prepare(
            "SELECT position, stable_id GLOB ?2, created_at_ms
             FROM materialized_transcript_items
             WHERE session_id=?1 AND (stable_id GLOB ?2 OR stable_id GLOB ?3)
             ORDER BY position",
        )?;
        statement
            .query_map(
                params![
                    session_id,
                    format!("{}*", mj_core::transcript::HARNESS_TURN_ITEM_PREFIX),
                    format!("{}*", mj_core::transcript::SESSION_RESTART_ITEM_PREFIX),
                ],
                |row| Ok((row.get::<_, i64>(0)?, row.get::<_, bool>(1)?, row.get(2)?)),
            )?
            .collect::<rusqlite::Result<Vec<(i64, bool, i64)>>>()?
    };
    let boundaries = markers
        .iter()
        .map(|(position, ..)| *position)
        .chain(prompt_turn_starts.iter().copied())
        .collect::<BTreeSet<_>>();
    let mut last_work = tx.prepare(
        "SELECT MAX(last_changed_at_ms) FROM materialized_transcript_items
         WHERE session_id=?1 AND position > ?2 AND position < ?3
           AND (stable_id GLOB 'agent:*' OR stable_id GLOB 'thought:*'
                OR stable_id GLOB 'tool:*')",
    )?;
    let mut windows = Vec::new();
    for (position, starts_turn, started_at_ms) in markers {
        // A prompt with no text starts its turn with the same marker.
        if !starts_turn || prompt_turn_starts.contains(&position) {
            continue;
        }
        let next = boundaries.range(position + 1..).next().copied();
        let completed_at_ms = if next.is_none() && harness_turn_running {
            None
        } else {
            let last_changed_at_ms: Option<i64> = last_work.query_row(
                params![session_id, position, next.unwrap_or(i64::MAX)],
                |row| row.get(0),
            )?;
            // A turn that produced nothing could not have posted anything.
            let Some(last_changed_at_ms) = last_changed_at_ms else {
                continue;
            };
            Some(last_changed_at_ms)
        };
        windows.push(GithubSessionTurnWindow {
            started_at_ms,
            completed_at_ms,
        });
    }
    Ok(windows)
}

#[doc(hidden)]
pub fn seed_github_test_turns(
    session_id: &str,
    completed_start_ms: i64,
    completed_at_ms: i64,
    active_start_ms: i64,
) -> Result<()> {
    let session_id = session_id.to_owned();
    submit_database_write("seed_github_test_turns", move |connection| {
        let completed_start = serde_json::json!({
            "type": "turn_started",
            "data": {"turn": {
                "command_id": "completed-turn",
                "turn_start_position": 1,
                "started_at_ms": completed_start_ms
            }}
        });
        let completed_end = serde_json::json!({
            "type": "turn_ended",
            "data": {"turn": {
                "command_id": "completed-turn",
                "completed_ordinal": 1,
                "completed_at_ms": completed_at_ms,
                "outcome": {"kind": "completed"}
            }}
        });
        let active_start = serde_json::json!({
            "type": "turn_started",
            "data": {"turn": {
                "command_id": "active-turn",
                "turn_start_position": 2,
                "started_at_ms": active_start_ms
            }}
        });
        let active_turn = serde_json::json!({
            "command_id": "active-turn",
            "turn_start_position": 2,
            "started_at_ms": active_start_ms
        });
        let tx = connection.transaction()?;
        for (timestamp, event) in [
            (completed_start_ms, completed_start),
            (completed_at_ms, completed_end),
            (active_start_ms, active_start),
        ] {
            tx.execute(
                "INSERT INTO api_events(session_id, recorded_at_ms, body) VALUES (?1, ?2, ?3)",
                params![session_id, timestamp, event.to_string()],
            )?;
        }
        tx.execute(
            "INSERT INTO materialized_sessions(session_id, execution_state,
                    running_started_at_ms, active_turn_json)
             VALUES (?1, 'running', ?2, ?3)
             ON CONFLICT(session_id) DO UPDATE SET execution_state='running',
                    running_started_at_ms=excluded.running_started_at_ms,
                    active_turn_json=excluded.active_turn_json",
            params![session_id, active_start_ms, active_turn.to_string()],
        )?;
        tx.commit()?;
        Ok(())
    })
}

#[doc(hidden)]
pub fn seed_github_repo_start(owner: &str, repo: &str, at: &str) -> Result<()> {
    let owner = owner.to_owned();
    let repo = repo.to_owned();
    let at = at.to_owned();
    submit_database_write("seed_github_repo_start", move |connection| {
        connection.execute(
            "UPDATE github_watch_cursors SET updated_at=?3, watch_started_at=?3,
            reconciled_through=?3, last_reconciled_at_ms=NULL WHERE owner=?1 AND repo=?2",
            params![owner, repo, at],
        )?;
        Ok(())
    })
}

pub fn load_github_seen_item(
    owner: &str,
    repo: &str,
    number: i64,
) -> Result<Option<GithubSeenItem>> {
    let reader = open_reader(&database_path())?;
    load_seen_item_in(&reader, owner, repo, number)
}
pub fn upsert_github_seen_item(owner: String, repo: String, item: GithubSeenItem) -> Result<()> {
    observe_github_seen_item(owner, repo, item, NoGithubQueries)
}
/// Store one item's state, deciding query matches exactly as a feed page does.
pub fn observe_github_seen_item(
    owner: String,
    repo: String,
    item: GithubSeenItem,
    mut matcher: impl GithubQueryMatcher + 'static,
) -> Result<()> {
    let enqueued = submit_database_write("observe_github_seen_item", move |connection| {
        let tx = connection.transaction()?;
        let subscriptions = query_subscriptions_for_repository(&tx, &owner, &repo)?;
        let enqueued = write_seen_item(&tx, &owner, &repo, &item, &subscriptions, &mut matcher)?;
        tx.commit()?;
        Ok(enqueued)
    })?;
    if enqueued {
        crate::mailbox_outbox::notify_mailbox_outbox_changed();
    }
    Ok(())
}
pub fn load_github_watches(owner: &str, repo: &str) -> Result<Vec<GithubItemWatch>> {
    let c = open_reader(&database_path())?;
    let mut st=c.prepare("SELECT w.owner,w.repo,w.number,w.kind,w.title,w.url,w.created_at,w.timeline_at,w.timeline_id,w.review_comments_at,w.review_comments_id,w.processed_at,s.updated_at FROM github_watch_items w LEFT JOIN github_seen_items s ON s.owner=w.owner AND s.repo=w.repo AND s.number=w.number WHERE w.owner=?1 AND w.repo=?2 ORDER BY w.number")?;
    st.query_map(params![owner, repo], |r| {
        Ok(GithubItemWatch {
            owner: r.get(0)?,
            repo: r.get(1)?,
            number: r.get(2)?,
            kind: r.get(3)?,
            title: r.get(4)?,
            url: r.get(5)?,
            created_at: r.get(6)?,
            timeline_at: r.get(7)?,
            timeline_id: r.get(8)?,
            review_comments_at: r.get(9)?,
            review_comments_id: r.get(10)?,
            processed_at: r.get(11)?,
            recorded_updated_at: r.get(12)?,
        })
    })?
    .map(|r| r.map_err(Into::into))
    .collect()
}
pub fn load_github_watched_repositories() -> Result<Vec<(String, String)>> {
    let c = open_reader(&database_path())?;
    let mut st = c.prepare(
        "SELECT DISTINCT owner,repo FROM github_watch_subscriptions ORDER BY owner,repo",
    )?;
    st.query_map([], |r| Ok((r.get(0)?, r.get(1)?)))?
        .map(|r| r.map_err(Into::into))
        .collect()
}
pub fn first_github_watch_subscribed_session(owner: &str, repo: &str) -> Result<Option<String>> {
    let c = open_reader(&database_path())?;
    Ok(c.query_row("SELECT session_id FROM github_watch_subscriptions WHERE owner=?1 AND repo=?2 ORDER BY session_id LIMIT 1",params![owner,repo],|r|r.get(0)).optional()?)
}
pub fn load_github_watch_repo_sessions(owner: &str, repo: &str) -> Result<Vec<String>> {
    let c = open_reader(&database_path())?;
    let mut st = c.prepare(
        "SELECT DISTINCT session_id FROM github_watch_subscriptions WHERE owner=?1 AND repo=?2 ORDER BY session_id",
    )?;
    st.query_map(params![owner, repo], |r| r.get(0))?
        .map(|r| r.map_err(Into::into))
        .collect()
}
pub fn has_github_creator_subscription(owner: &str, repo: &str, number: i64) -> Result<bool> {
    let c = open_reader(&database_path())?;
    Ok(c.query_row("SELECT EXISTS(SELECT 1 FROM github_watch_subscriptions WHERE owner=?1 AND repo=?2 AND number=?3 AND role='creator')",params![owner,repo,number],|r|r.get(0))?)
}
pub fn load_github_watch_subscriptions(
    owner: &str,
    repo: &str,
    number: i64,
) -> Result<Vec<GithubWatchSubscription>> {
    let c = open_reader(&database_path())?;
    let mut st=c.prepare("SELECT session_id,role,subscribed_at FROM github_watch_subscriptions WHERE owner=?1 AND repo=?2 AND number=?3 ORDER BY session_id")?;
    let rows = st.query_map(params![owner, repo, number], |r| {
        Ok((
            r.get::<_, String>(0)?,
            r.get::<_, String>(1)?,
            r.get::<_, String>(2)?,
        ))
    })?;
    rows.map(|row| {
        let (session_id, role, subscribed_at) = row?;
        let role = match role.as_str() {
            "creator" => GithubSubscriptionRole::Creator,
            "participant" => GithubSubscriptionRole::Participant,
            _ => bail!("unknown GitHub subscription role {role}"),
        };
        Ok(GithubWatchSubscription {
            session_id,
            role,
            subscribed_at,
        })
    })
    .collect()
}
pub fn commit_github_watch_registration(reg: GithubWatchRegistration) -> Result<bool> {
    ensure!(
        matches!(reg.kind.as_str(), "issue" | "pull_request"),
        "unknown GitHub item kind {}",
        reg.kind
    );
    submit_database_write("commit_github_watch_registration", move |c| {
        commit_github_watch_registration_with(c, reg)
    })
}

fn commit_github_watch_registration_with(
    c: &mut Connection,
    reg: GithubWatchRegistration,
) -> Result<bool> {
    let tx = c.transaction()?;
    if github_clear_frontier_with(&tx, &reg.session_id)? != Some(reg.clear_ordinal) {
        return Ok(false);
    }
    let live:bool=tx.query_row("SELECT EXISTS(SELECT 1 FROM sessions WHERE session_id=?1 AND state <> 'destroyed-with-data-loss')",[&reg.session_id],|r|r.get(0))?;
    if !live {
        return Ok(false);
    }
    register_github_watch(&tx, &reg)?;
    if let Some(a) = reg.self_action {
        tx.execute("INSERT INTO github_watch_self_actions VALUES (?1,?2,?3,?4,?5,?6,?7,?8,?9) ON CONFLICT(owner,repo,number,session_id,tool_stable_id) DO UPDATE SET github_event_kind=CASE WHEN (excluded.github_event_id IS NOT NULL AND excluded.github_event_kind IS NOT NULL) OR (github_watch_self_actions.github_event_id IS NULL AND (excluded.github_event_id IS NOT NULL OR excluded.github_event_kind IS NOT NULL)) THEN excluded.github_event_kind ELSE github_watch_self_actions.github_event_kind END,github_event_id=CASE WHEN (excluded.github_event_id IS NOT NULL AND excluded.github_event_kind IS NOT NULL) OR (github_watch_self_actions.github_event_id IS NULL AND (excluded.github_event_id IS NOT NULL OR excluded.github_event_kind IS NOT NULL)) THEN excluded.github_event_id ELSE github_watch_self_actions.github_event_id END,started_at_ms=excluded.started_at_ms,completed_at_ms=excluded.completed_at_ms",params![reg.owner,reg.repo,reg.number,reg.session_id,a.tool_stable_id,a.github_event_kind.map(GithubEventKind::as_str),a.github_event_id,a.started_at_ms,a.completed_at_ms])?;
    }
    tx.commit()?;
    Ok(true)
}

/// Record that a session follows an item, keeping the earliest start.
fn register_github_watch(tx: &Connection, reg: &GithubWatchRegistration) -> Result<()> {
    let role = match reg.role {
        GithubSubscriptionRole::Creator => "creator",
        GithubSubscriptionRole::Participant => "participant",
    };
    tx.execute("INSERT INTO github_watch_subscriptions VALUES (?1,?2,?3,?4,?5,?6) ON CONFLICT(owner,repo,number,session_id) DO UPDATE SET role=CASE WHEN excluded.role='creator' THEN 'creator' ELSE github_watch_subscriptions.role END, subscribed_at=CASE WHEN julianday(excluded.subscribed_at)<julianday(github_watch_subscriptions.subscribed_at) THEN excluded.subscribed_at ELSE github_watch_subscriptions.subscribed_at END",params![reg.owner,reg.repo,reg.number,reg.session_id,role,reg.subscribed_at])?;
    tx.execute("INSERT INTO github_watch_items(owner,repo,number,kind,title,url,created_at,timeline_at,timeline_id,review_comments_at,review_comments_id,processed_at) VALUES (?1,?2,?3,?4,?5,?6,?7,?8,0,?8,0,?8) ON CONFLICT(owner,repo,number) DO UPDATE SET kind=excluded.kind,title=excluded.title,url=excluded.url,timeline_id=CASE WHEN julianday(excluded.timeline_at)<julianday(github_watch_items.timeline_at) THEN 0 ELSE github_watch_items.timeline_id END,review_comments_at=CASE WHEN julianday(excluded.timeline_at)<julianday(github_watch_items.timeline_at) THEN excluded.timeline_at ELSE github_watch_items.review_comments_at END,review_comments_id=CASE WHEN julianday(excluded.timeline_at)<julianday(github_watch_items.timeline_at) THEN 0 ELSE github_watch_items.review_comments_id END,processed_at=CASE WHEN julianday(excluded.timeline_at)<julianday(github_watch_items.timeline_at) THEN excluded.timeline_at ELSE github_watch_items.processed_at END,timeline_at=CASE WHEN julianday(excluded.timeline_at)<julianday(github_watch_items.timeline_at) THEN excluded.timeline_at ELSE github_watch_items.timeline_at END",params![reg.owner,reg.repo,reg.number,reg.kind,reg.title,reg.url,reg.created_at,reg.subscribed_at])?;
    Ok(())
}

pub struct MappedGithubEvent {
    pub key: String,
    pub github_id: Option<i64>,
    pub github_event_kind: Option<GithubEventKind>,
    pub body: MailboxEventBody,
    pub author: Option<String>,
    pub timestamp: String,
    pub lifecycle: bool,
}
pub struct GithubItemProgress {
    pub timeline_at: String,
    pub timeline_id: i64,
    pub review_comments_at: String,
    pub review_comments_id: i64,
    pub processed_at: String,
}
fn set_recipient(body: &mut MailboxEventBody, role: GithubSubscriptionRole) {
    let value = match role {
        GithubSubscriptionRole::Creator => LifecycleRecipient::Creator,
        GithubSubscriptionRole::Participant => LifecycleRecipient::Interested,
    };
    match body {
        MailboxEventBody::GithubComment { recipient, .. }
        | MailboxEventBody::GithubReview { recipient, .. }
        | MailboxEventBody::GithubReviewComment { recipient, .. }
        | MailboxEventBody::GithubPullRequestLifecycle { recipient, .. } => *recipient = value,
        _ => (),
    }
}
fn earlier(a: &str, b: &str) -> bool {
    match (
        chrono::DateTime::parse_from_rfc3339(a),
        chrono::DateTime::parse_from_rfc3339(b),
    ) {
        (Ok(a), Ok(b)) => a < b,
        _ => a < b,
    }
}
// The context boundary excludes tools from an earlier cleared conversation.
fn min_unsettled_worker_tool_tx(tx: &Connection, worker_id: &str) -> Result<Option<i64>> {
    let after = materialized::last_materialized_context_boundary(tx, worker_id)?;
    Ok(tx.query_row(
        "SELECT MIN(created_at_ms) FROM materialized_transcript_items WHERE session_id=?1 AND item_kind='tool' AND settled=0 AND (?2 IS NULL OR position>?2)",
        params![worker_id, after],
        |row| row.get(0),
    )?)
}

pub fn commit_github_timeline(
    watch: GithubItemWatch,
    progress: GithubItemProgress,
    events: Vec<MappedGithubEvent>,
    credential_login: Option<String>,
    active_workers_by_owner: BTreeMap<String, Vec<String>>,
) -> Result<bool> {
    let (committed, enqueued) = submit_database_write("commit_github_timeline", move |c| {
        commit_github_timeline_with(
            c,
            watch,
            progress,
            events,
            credential_login,
            active_workers_by_owner,
        )
    })?;
    if enqueued {
        crate::mailbox_outbox::notify_mailbox_outbox_changed();
    }
    Ok(committed)
}

fn commit_github_timeline_with(
    c: &mut Connection,
    watch: GithubItemWatch,
    progress: GithubItemProgress,
    events: Vec<MappedGithubEvent>,
    credential_login: Option<String>,
    active_workers_by_owner: BTreeMap<String, Vec<String>>,
) -> Result<(bool, bool)> {
    let tx = c.transaction()?;
    let subscribers = {
        let mut st=tx.prepare("SELECT session_id,role,subscribed_at FROM github_watch_subscriptions WHERE owner=?1 AND repo=?2 AND number=?3 ORDER BY session_id")?;
        st.query_map(params![watch.owner, watch.repo, watch.number], |r| {
            Ok((
                r.get::<_, String>(0)?,
                r.get::<_, String>(1)?,
                r.get::<_, String>(2)?,
            ))
        })?
        .collect::<rusqlite::Result<Vec<_>>>()?
    };
    if subscribers.is_empty() {
        tx.execute(
            "DELETE FROM github_watch_items WHERE owner=?1 AND repo=?2 AND number=?3",
            params![watch.owner, watch.repo, watch.number],
        )?;
        tx.commit()?;
        return Ok((false, false));
    }
    let actions = {
        let mut st=tx.prepare("SELECT session_id,github_event_kind,github_event_id,started_at_ms,completed_at_ms FROM github_watch_self_actions WHERE owner=?1 AND repo=?2 AND number=?3")?;
        st.query_map(params![watch.owner, watch.repo, watch.number], |r| {
            Ok((
                r.get::<_, String>(0)?,
                r.get::<_, Option<String>>(1)?,
                r.get::<_, Option<i64>>(2)?,
                r.get::<_, i64>(3)?,
                r.get::<_, i64>(4)?,
            ))
        })?
        .collect::<rusqlite::Result<Vec<_>>>()?
    };
    let mut windows = TurnWindows::new();
    let mut enqueued = false;
    let mut deferred = false;
    let mut unsettled_by_worker: BTreeMap<String, Option<i64>> = BTreeMap::new();
    for event in &events {
        let mut attributed = actions
            .iter()
            .filter(|a| {
                event.github_id.is_some()
                    && event.github_event_kind.is_some()
                    && a.2 == event.github_id
                    && a.1.as_deref().and_then(GithubEventKind::parse) == event.github_event_kind
            })
            .map(|a| a.0.as_str())
            .collect::<BTreeSet<_>>();
        if attributed.is_empty()
            && credential_login
                .as_deref()
                .zip(event.author.as_deref())
                .is_some_and(|(a, b)| a.eq_ignore_ascii_case(b))
            && let Ok(at) = chrono::DateTime::parse_from_rfc3339(&event.timestamp)
        {
            let ms = at.timestamp_millis();
            attributed.extend(
                actions
                    .iter()
                    .filter(|a| {
                        a.2.is_none()
                            && (a.1.is_none()
                                || a.1.as_deref().and_then(GithubEventKind::parse)
                                    == event.github_event_kind)
                            && ms >= floor_to_second(a.3).saturating_sub(1000)
                            && ms <= ceil_to_second(a.4).saturating_add(1000)
                    })
                    .map(|a| a.0.as_str()),
            );
        }
        'subscriber: for (session, role, subscribed_at) in &subscribers {
            if earlier(&event.timestamp, subscribed_at) {
                continue;
            }
            if attributed.is_empty()
                && credential_login
                    .as_deref()
                    .zip(event.author.as_deref())
                    .is_some_and(|(a, b)| a.eq_ignore_ascii_case(b))
                && let Ok(at) = chrono::DateTime::parse_from_rfc3339(&event.timestamp)
                && let Some(workers) = active_workers_by_owner.get(session)
            {
                for worker in workers {
                    if !unsettled_by_worker.contains_key(worker) {
                        let min = min_unsettled_worker_tool_tx(&tx, worker)?;
                        unsettled_by_worker.insert(worker.clone(), min);
                    }
                    if unsettled_by_worker[worker]
                        .is_some_and(|min| min <= at.timestamp_millis().saturating_add(1000))
                    {
                        deferred = true;
                        continue 'subscriber;
                    }
                }
            }
            if if attributed.is_empty() {
                authored_during_session_turn(
                    &tx,
                    &mut windows,
                    credential_login.as_deref(),
                    event.author.as_deref(),
                    Some(&event.timestamp),
                    session,
                )
            } else {
                attributed.contains(session.as_str())
            } {
                continue;
            }
            let role = match role.as_str() {
                "creator" => GithubSubscriptionRole::Creator,
                "participant" => GithubSubscriptionRole::Participant,
                _ => bail!("unknown GitHub subscription role {role}"),
            };
            if role==GithubSubscriptionRole::Creator && tx.query_row("SELECT EXISTS(SELECT 1 FROM mailbox_outbox WHERE event_key=?1 AND target_session_id=?2)",params![event.key,session],|r|r.get::<_,bool>(0))? {continue}
            let key = format!("{}:{}", event.key, session);
            let mut body = event.body.clone();
            set_recipient(&mut body, role);
            let json = github_mailbox_event_json(&key, body, true, &event.timestamp)?;
            enqueued |= enqueue_github_event(&tx, &key, session, &json, true)?;
        }
    }
    if !deferred {
        tx.execute("UPDATE github_watch_items SET timeline_at=?4,timeline_id=?5,review_comments_at=?6,review_comments_id=?7,processed_at=?8 WHERE owner=?1 AND repo=?2 AND number=?3 AND timeline_at=?9 AND timeline_id=?10 AND review_comments_at=?11 AND review_comments_id=?12 AND processed_at=?13",params![watch.owner,watch.repo,watch.number,progress.timeline_at,progress.timeline_id,progress.review_comments_at,progress.review_comments_id,progress.processed_at,watch.timeline_at,watch.timeline_id,watch.review_comments_at,watch.review_comments_id,watch.processed_at])?;
    }
    tx.commit()?;
    Ok((true, enqueued))
}

pub struct SessionClearState {
    pub clear_ordinal: u64,
    pub clear_boundary_ms: Option<i64>,
}
pub fn load_session_clear_state(session_id: &str) -> Result<Option<SessionClearState>> {
    let mut c = open_reader(&database_path())?;
    let tx = c.transaction()?;
    let Some(clear_ordinal) = github_clear_frontier_with(&tx, session_id)? else {
        return Ok(None);
    };
    let clear_boundary_ms=tx.query_row("SELECT created_at_ms FROM materialized_transcript_items WHERE session_id=?1 AND stable_id GLOB ?2 ORDER BY position DESC LIMIT 1",params![session_id,format!("{}*",mj_core::archive::CONTEXT_BOUNDARY_PREFIX)],|r|r.get(0)).optional()?;
    Ok(Some(SessionClearState {
        clear_ordinal,
        clear_boundary_ms,
    }))
}
pub struct GithubSettledTool {
    pub stable_id: String,
    pub position: u64,
    pub update_ordinal: i64,
    pub created_at_ms: i64,
    pub last_changed_at_ms: i64,
    pub call: agent_client_protocol::v1::schema::ToolCall,
    pub terminal_outputs: Vec<mj_core::transcript::TerminalOutputRecord>,
}
pub struct GithubToolScanBatch {
    pub tools: Vec<GithubSettledTool>,
    pub next_cursor_ordinal: i64,
    pub clear_ordinal: u64,
}
pub fn load_github_session_tool_batch(session_id: &str) -> Result<Option<GithubToolScanBatch>> {
    let path = database_path();
    let mut c = open_reader(&path)?;
    let tx = c.transaction()?;
    let (scanned,_): (i64,u64)=tx.query_row("SELECT scanned_update_ordinal,clear_ordinal FROM github_watch_tool_cursors WHERE session_id=?1",[session_id],|r|Ok((r.get(0)?,r.get(1)?))).optional()?.unwrap_or((-1,0));
    let Some(clear_ordinal) = github_clear_frontier_with(&tx, session_id)? else {
        return Ok(None);
    };
    let max:Option<i64>=tx.query_row("SELECT update_ordinal FROM materialized_transcript_items WHERE session_id=?1 ORDER BY update_ordinal DESC LIMIT 1",[session_id],|r|r.get(0)).optional()?;
    let Some(max) = max.filter(|max| *max > scanned) else {
        return Ok(None);
    };
    let after = materialized::last_materialized_context_boundary(&tx, session_id)?;
    let unsettled:Option<i64>=tx.query_row("SELECT MIN(update_ordinal) FROM materialized_transcript_items WHERE session_id=?1 AND item_kind='tool' AND settled=0 AND (?2 IS NULL OR position>?2)",params![session_id,after],|r|r.get(0))?;
    let rows = {
        let mut st=tx.prepare("SELECT stable_id,position,update_ordinal,created_at_ms,last_changed_at_ms,body_json,detail_offset,detail_len FROM materialized_transcript_items WHERE session_id=?1 AND item_kind='tool' AND settled=1 AND update_ordinal>?2 AND (?3 IS NULL OR position>?3) ORDER BY update_ordinal,position,stable_id")?;
        st.query_map(params![session_id, scanned, after], |r| {
            Ok((
                r.get::<_, String>(0)?,
                r.get::<_, u64>(1)?,
                r.get::<_, i64>(2)?,
                r.get::<_, i64>(3)?,
                r.get::<_, i64>(4)?,
                r.get::<_, String>(5)?,
                r.get::<_, Option<u64>>(6)?,
                r.get::<_, Option<u32>>(7)?,
            ))
        })?
        .collect::<rusqlite::Result<Vec<_>>>()?
    };
    let mut tools = Vec::new();
    for (
        stable_id,
        position,
        update_ordinal,
        created_at_ms,
        last_changed_at_ms,
        json,
        offset,
        len,
    ) in rows
    {
        let summary = match serde_json::from_str::<TranscriptBody>(&json) {
            Ok(v) => v,
            Err(error) => {
                tracing::warn!(%stable_id,%error,"invalid GitHub tool body");
                continue;
            }
        };
        let data_dir = tool_details::data_dir_from(&path);
        let mut body = match (offset, len) {
            (Some(offset), Some(len)) => {
                match tool_details::read_tool_detail(data_dir, session_id, &stable_id, offset, len)
                {
                    Ok(body) => body,
                    Err(error) => {
                        tracing::warn!(%stable_id, %error, "cannot read GitHub tool detail; using summary");
                        summary
                    }
                }
            }
            _ => summary,
        };
        if let Err(reason) = materialized::hydrate_full_tool_terminal_outputs(
            &tx, data_dir, session_id, &stable_id, &mut body,
        )? {
            tracing::warn!(%stable_id, %reason, "cannot hydrate full GitHub terminal output");
        }
        let TranscriptBody::Tool {
            call,
            terminal_outputs,
            ..
        } = body
        else {
            continue;
        };
        match call.decode() {
            Ok(call) => tools.push(GithubSettledTool {
                stable_id,
                position,
                update_ordinal,
                created_at_ms,
                last_changed_at_ms,
                call,
                terminal_outputs,
            }),
            Err(error) => tracing::warn!(%stable_id,%error,"invalid GitHub tool call"),
        }
    }
    let candidate = tools.iter().map(|t| t.update_ordinal).max().unwrap_or(max);
    let next_cursor_ordinal = unsettled
        .map_or(candidate, |u| candidate.min(u.saturating_sub(1)))
        .max(scanned);
    if tools.is_empty() && next_cursor_ordinal == scanned {
        return Ok(None);
    }
    Ok(Some(GithubToolScanBatch {
        tools,
        next_cursor_ordinal,
        clear_ordinal,
    }))
}
pub fn advance_github_tool_cursor(
    session_id: String,
    scanned_update_ordinal: i64,
    clear_ordinal: u64,
) -> Result<()> {
    submit_database_write("advance_github_tool_cursor", move |c| {
        let tx = c.transaction()?;
        if github_clear_frontier_with(&tx, &session_id)? == Some(clear_ordinal) {
            tx.execute("INSERT INTO github_watch_tool_cursors(session_id,scanned_update_ordinal,clear_ordinal) VALUES (?1,?2,?3) ON CONFLICT(session_id) DO UPDATE SET scanned_update_ordinal=MAX(github_watch_tool_cursors.scanned_update_ordinal,excluded.scanned_update_ordinal) WHERE github_watch_tool_cursors.clear_ordinal=excluded.clear_ordinal",params![session_id,scanned_update_ordinal,clear_ordinal])?;
        }
        tx.commit()?;
        Ok(())
    })
}

/// A pending tool begun before the candidate could still publish its create URL.
pub fn has_unsettled_tools_before(session_id: &str, cutoff_ms: i64) -> Result<bool> {
    let c = open_reader(&database_path())?;
    let after = materialized::last_materialized_context_boundary(&c, session_id)?;
    Ok(c.query_row("SELECT EXISTS(SELECT 1 FROM materialized_transcript_items WHERE session_id=?1 AND item_kind='tool' AND settled=0 AND created_at_ms<=?2 AND (?3 IS NULL OR position>?3))", params![session_id,cutoff_ms,after], |r|r.get(0))?)
}
/// Settled tools whose execution overlaps the second containing a feed item.
pub fn load_github_overlapping_tool_items(
    session_id: &str,
    at_ms: i64,
) -> Result<Vec<GithubSettledTool>> {
    let path = database_path();
    let mut c = open_reader(&path)?;
    let tx = c.transaction()?;
    let after = materialized::last_materialized_context_boundary(&tx, session_id)?;
    let rows = {
        let mut st=tx.prepare("SELECT stable_id,position,update_ordinal,created_at_ms,last_changed_at_ms,body_json,detail_offset,detail_len FROM materialized_transcript_items WHERE session_id=?1 AND item_kind='tool' AND settled=1 AND created_at_ms<=?2 AND last_changed_at_ms>=?3 AND (?4 IS NULL OR position>?4) ORDER BY update_ordinal,position,stable_id")?;
        st.query_map(
            params![
                session_id,
                at_ms.saturating_add(1000),
                at_ms.saturating_sub(1000),
                after
            ],
            |r| {
                Ok((
                    r.get::<_, String>(0)?,
                    r.get::<_, u64>(1)?,
                    r.get::<_, i64>(2)?,
                    r.get::<_, i64>(3)?,
                    r.get::<_, i64>(4)?,
                    r.get::<_, String>(5)?,
                    r.get::<_, Option<u64>>(6)?,
                    r.get::<_, Option<u32>>(7)?,
                ))
            },
        )?
        .collect::<rusqlite::Result<Vec<_>>>()?
    };
    let mut tools = Vec::new();
    let data_dir = tool_details::data_dir_from(&path);
    for (
        stable_id,
        position,
        update_ordinal,
        created_at_ms,
        last_changed_at_ms,
        json,
        offset,
        len,
    ) in rows
    {
        let summary = match serde_json::from_str::<TranscriptBody>(&json) {
            Ok(body) => body,
            Err(error) => {
                tracing::warn!(%stable_id,%error,"invalid GitHub tool body");
                continue;
            }
        };
        let mut body = match (offset, len) {
            (Some(offset), Some(len)) => {
                match tool_details::read_tool_detail(data_dir, session_id, &stable_id, offset, len)
                {
                    Ok(body) => body,
                    Err(error) => {
                        tracing::warn!(%stable_id,%error,"cannot read GitHub tool detail; using summary");
                        summary
                    }
                }
            }
            _ => summary,
        };
        if let Err(reason) = materialized::hydrate_full_tool_terminal_outputs(
            &tx, data_dir, session_id, &stable_id, &mut body,
        )? {
            tracing::warn!(%stable_id,%reason,"cannot hydrate GitHub terminal output");
        }
        let TranscriptBody::Tool {
            call,
            terminal_outputs,
            ..
        } = body
        else {
            continue;
        };
        match call.decode() {
            Ok(call) => tools.push(GithubSettledTool {
                stable_id,
                position,
                update_ordinal,
                created_at_ms,
                last_changed_at_ms,
                call,
                terminal_outputs,
            }),
            Err(error) => tracing::warn!(%stable_id,%error,"invalid GitHub tool call"),
        }
    }
    Ok(tools)
}

#[cfg(test)]
mod tests {
    use super::*;
    use agent_client_protocol::v1::schema::{
        ContentBlock, ContentChunk, SessionUpdate, TextContent, ToolCall, ToolCallStatus,
        ToolCallUpdate, ToolCallUpdateFields,
    };
    use mj_core::relay::{RelayEvent, RelayObservation, relay_event_digest};
    use mj_transcript::projection::{apply_committed_projection_event, project_relay_event};
    #[test]
    fn self_action_exact_id_is_scoped_to_event_kind() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("github-watch.sqlite");
        save_session_to(
            &path,
            &super::super::tests::session("session-1", "project-1"),
        )
        .unwrap();
        let mut connection = crate::database::schema::open_writer(&path).unwrap();
        let timestamp = "2026-01-01T00:00:00Z";
        let reg = GithubWatchRegistration {
            owner: "owner".into(),
            repo: "repo".into(),
            number: 1,
            session_id: "session-1".into(),
            clear_ordinal: 0,
            role: GithubSubscriptionRole::Participant,
            subscribed_at: timestamp.into(),
            kind: "pull_request".into(),
            title: "title".into(),
            url: "url".into(),
            created_at: timestamp.into(),
            self_action: Some(GithubSelfAction {
                tool_stable_id: "tool".into(),
                github_event_kind: Some(GithubEventKind::Comment),
                github_event_id: Some(42),
                started_at_ms: 0,
                completed_at_ms: 1,
            }),
        };
        assert!(commit_github_watch_registration_with(&mut connection, reg).unwrap());
        let watch = GithubItemWatch {
            owner: "owner".into(),
            repo: "repo".into(),
            number: 1,
            kind: "pull_request".into(),
            title: "title".into(),
            url: "url".into(),
            created_at: timestamp.into(),
            timeline_at: timestamp.into(),
            timeline_id: 0,
            review_comments_at: timestamp.into(),
            review_comments_id: 0,
            processed_at: timestamp.into(),
            recorded_updated_at: None,
        };
        let progress = GithubItemProgress {
            timeline_at: timestamp.into(),
            timeline_id: 42,
            review_comments_at: timestamp.into(),
            review_comments_id: 42,
            processed_at: timestamp.into(),
        };
        let events = [
            ("comment", Some(GithubEventKind::Comment)),
            ("review", Some(GithubEventKind::Review)),
            ("review_comment", Some(GithubEventKind::ReviewComment)),
            ("lifecycle", None),
        ]
        .into_iter()
        .map(|(key, kind)| MappedGithubEvent {
            key: key.into(),
            github_id: Some(42),
            github_event_kind: kind,
            body: MailboxEventBody::PlainText { text: key.into() },
            author: Some("author".into()),
            timestamp: timestamp.into(),
            lifecycle: kind.is_none(),
        })
        .collect();
        assert_eq!(
            commit_github_timeline_with(
                &mut connection,
                watch,
                progress,
                events,
                None,
                BTreeMap::new()
            )
            .unwrap(),
            (true, true)
        );
        let mut statement = connection
            .prepare("SELECT event_key FROM mailbox_outbox ORDER BY event_key")
            .unwrap();
        let keys = statement
            .query_map([], |row| row.get::<_, String>(0))
            .unwrap()
            .collect::<rusqlite::Result<Vec<_>>>()
            .unwrap();
        assert_eq!(
            keys,
            [
                "lifecycle:session-1",
                "review:session-1",
                "review_comment:session-1"
            ]
        );
    }
    fn agent_message(text: &str, message_id: &str) -> RelayObservation {
        RelayObservation::SessionUpdate {
            update: Box::new(SessionUpdate::AgentMessageChunk(
                ContentChunk::new(ContentBlock::Text(TextContent::new(text)))
                    .message_id(message_id),
            )),
        }
    }
    fn load_github_session_turn_windows_from(
        path: &Path,
        session_id: &str,
    ) -> Result<Vec<GithubSessionTurnWindow>> {
        let mut c = open_reader(path)?;
        let tx = c.transaction()?;
        session_turn_windows(&tx, session_id)
    }

    // Hard-won: #1763: a steered wake shifted the running turn's start.
    #[test]
    fn steered_wake_keeps_the_receiving_turn_window() -> Result<()> {
        let dir = tempfile::tempdir()?;
        let path = dir.path().join("steered-window.sqlite");
        save_session_to(&path, &super::super::tests::session("session-1", "project"))?;
        save_materialized_session_to(&path, &MaterializedSession::empty("session-1"))?;
        let connection = open(&path)?;
        let start = serde_json::json!({"type":"turn_started","data":{"turn":{"command_id":"T0","turn_start_position":1,"started_at_ms":100}}});
        let wake = serde_json::json!({"type":"turn_started","data":{"turn":{"command_id":"W1","turn_start_position":2,"started_at_ms":200,"steered_into":"T0"}}});
        for (time, body) in [(100, start), (200, wake)] {
            connection.execute(
                "INSERT INTO api_events(session_id,recorded_at_ms,body) VALUES ('session-1',?1,?2)",
                params![time, body.to_string()],
            )?;
        }
        let active = serde_json::json!({"command_id":"W1","turn_start_position":2,"started_at_ms":200,"steered_into":"T0"});
        connection.execute("UPDATE materialized_sessions SET active_turn_json=?1, execution_state='running', running_started_at_ms=100 WHERE session_id='session-1'", [active.to_string()])?;
        assert_eq!(
            load_github_session_turn_windows_from(&path, "session-1")?,
            vec![GithubSessionTurnWindow {
                started_at_ms: 100,
                completed_at_ms: None
            }]
        );
        let end = serde_json::json!({"type":"turn_ended","data":{"turn":{"command_id":"T0","completed_ordinal":3,"completed_at_ms":300,"outcome":{"kind":"completed"}}}});
        connection.execute(
            "INSERT INTO api_events(session_id,recorded_at_ms,body) VALUES ('session-1',300,?1)",
            [end.to_string()],
        )?;
        connection.execute("UPDATE materialized_sessions SET active_turn_json=NULL, execution_state='idle', running_started_at_ms=NULL WHERE session_id='session-1'", [])?;
        assert_eq!(
            load_github_session_turn_windows_from(&path, "session-1")?,
            vec![GithubSessionTurnWindow {
                started_at_ms: 100,
                completed_at_ms: Some(300)
            }]
        );
        Ok(())
    }
    // Hard-won: b4476dc76: comments a session posted in turns the harness started on its own still came back to it.
    #[test]
    fn turns_the_harness_starts_end_with_its_last_work_before_the_next_turn_or_restart() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("harness-turns.sqlite");
        save_session_to(
            &path,
            &super::super::tests::session("session-1", "project-1"),
        )
        .unwrap();
        let observations = [
            (
                1_000,
                RelayObservation::HarnessTurnStarted {
                    started_at_ms: 1_000,
                },
            ),
            (
                1_500,
                RelayObservation::SessionUpdate {
                    update: Box::new(SessionUpdate::ToolCall(ToolCall::new(
                        "comment",
                        "gh issue comment",
                    ))),
                },
            ),
            (
                4_000,
                RelayObservation::SessionUpdate {
                    update: Box::new(SessionUpdate::ToolCallUpdate(ToolCallUpdate::new(
                        "comment",
                        ToolCallUpdateFields::new().status(ToolCallStatus::Completed),
                    ))),
                },
            ),
            (5_000, agent_message("Posted.", "reply")),
            (
                5_200,
                RelayObservation::HarnessTurnSettled {
                    autonomous: None,
                    origin: None,
                    prompt_in_flight: false,
                },
            ),
            // A notice while idle is not the agent's work.
            (
                60_000,
                RelayObservation::Notice {
                    message: "Delivered 1 mailbox event".into(),
                },
            ),
            (
                100_000,
                RelayObservation::HarnessTurnStarted {
                    started_at_ms: 100_000,
                },
            ),
            (100_500, agent_message("Working.", "interrupted")),
            (200_000, RelayObservation::SessionRestarted),
            // A message after the restart does not stretch the interrupted turn.
            (300_000, agent_message("Resumed.", "resume-notice")),
            (
                400_000,
                RelayObservation::HarnessTurnStarted {
                    started_at_ms: 400_000,
                },
            ),
            (400_500, agent_message("Still working.", "running")),
        ];
        let mut current = load_materialized_session_from(&path, "session-1")
            .unwrap()
            .unwrap();
        apply_projection_page_test(&path, "session-1", |page| {
            for (recorded_at_ms, observation) in observations {
                let mut event = RelayEvent {
                    format: mj_core::relay::RELAY_EVENT_FORMAT_V1,
                    ordinal: current.applied_event_ordinal + 1,
                    previous_digest: current.applied_event_digest.clone(),
                    digest: String::new(),
                    recorded_at_ms,
                    command_id: None,
                    observation,
                };
                event.digest = relay_event_digest(&event)?;
                let mutation = project_relay_event(&current, &event)?.mutation;
                page.apply(
                    event.ordinal,
                    &event.previous_digest,
                    &event.digest,
                    &mutation,
                )?;
                apply_committed_projection_event(&mut current, &event, mutation)?;
            }
            Ok(())
        })
        .unwrap();
        let window = |started_at_ms, completed_at_ms| GithubSessionTurnWindow {
            started_at_ms,
            completed_at_ms,
        };
        assert_eq!(
            load_github_session_turn_windows_from(&path, "session-1").unwrap(),
            vec![
                window(1_000, Some(5_200)),
                window(100_000, Some(200_000)),
                window(400_000, None),
            ]
        );
    }
}
