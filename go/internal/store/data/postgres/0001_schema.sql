-- Revision 1 of the PostgreSQL daemon store.
--
-- The migration runner (postgres_migrate.go) runs this file in one
-- transaction with search_path set to the store's own schema, so nothing here
-- names that schema. {{trgm}} is the schema holding the pg_trgm extension.
--
-- Conventions:
--   * TEXT columns are COLLATE "C": the store compares and orders by bytes,
--     whatever collation the operator's database has.
--   * JSON documents stay TEXT, so what was written is read back byte for
--     byte. Read into one through mj_json, never by a bare cast.
--   * row_seq keeps insertion order where a query lists rows in it.
--   * Flags are BIGINT 0/1.

-- mj_json reads a stored JSON document. PostgreSQL refuses to extract
-- anything from a document that holds \u0000 or half a surrogate pair
-- anywhere, and tool output recorded in a transcript holds both; those
-- escapes read as U+FFFD here. The stored text is not changed.
CREATE FUNCTION mj_json(document TEXT) RETURNS JSONB
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
RETURN CASE
    WHEN strpos(document, '\u0000') = 0 AND strpos(document, '\ud') = 0 AND strpos(document, '\uD') = 0
        THEN document::jsonb
    ELSE regexp_replace(regexp_replace(regexp_replace(document,
            '(?<!\\)((?:\\\\)*)\\u0000', '\1\\ufffd', 'g'),
            '(?<!\\)((?:\\\\)*)\\u[dD][89abAB][0-9a-fA-F]{2}(?!\\u[dD][c-fC-F][0-9a-fA-F]{2})', '\1\\ufffd', 'g'),
            '(?<!\\)(?<!\\u[dD][89abAB][0-9a-fA-F]{2})((?:\\\\)*)\\u[dD][c-fC-F][0-9a-fA-F]{2}', '\1\\ufffd', 'g')::jsonb
END;

-- mj_path reads a stored path, which is bytes because a path need not be
-- UTF-8; one that is not reads with its odd bytes escaped.
CREATE FUNCTION mj_path(path BYTEA) RETURNS TEXT
LANGUAGE plpgsql IMMUTABLE STRICT
AS $$
BEGIN
    RETURN convert_from(path, 'UTF8');
EXCEPTION WHEN character_not_in_repertoire OR untranslatable_character THEN
    RETURN encode(path, 'escape');
END
$$;

-- The store's own records: which store this is, and which builds may use it.
CREATE TABLE mj_metadata (
    singleton BIGINT PRIMARY KEY CHECK(singleton = 1),
    -- Which store this is. No two stores have the same one, and a copy of a
    -- store has the original's.
    store_id TEXT COLLATE "C" NOT NULL CHECK(length(store_id) > 0),
    -- What the store's workers are stamped with. Two stores can have the same
    -- one: it can be the instance's name.
    owner TEXT COLLATE "C" NOT NULL CHECK(length(owner) > 0),
    instance_name TEXT COLLATE "C" NOT NULL,
    revision BIGINT NOT NULL CHECK(revision > 0),
    minimum_compatible_revision BIGINT NOT NULL
        CHECK(minimum_compatible_revision > 0 AND minimum_compatible_revision <= revision),
    -- A store made to receive another one's records is unusable until they
    -- are all there; the transaction that adds them clears this.
    importing BOOLEAN NOT NULL,
    imported_from TEXT COLLATE "C",
    imported_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE mj_schema_migrations (
    revision BIGINT PRIMARY KEY CHECK(revision > 0),
    name TEXT COLLATE "C" NOT NULL,
    applied_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Who may act for a resource. epoch grows with every change of owner, so a
-- former owner's late write can be told from the current owner's.
CREATE TABLE mj_leases (
    kind TEXT COLLATE "C" NOT NULL,
    id TEXT COLLATE "C" NOT NULL,
    owner TEXT COLLATE "C" NOT NULL,
    epoch BIGINT NOT NULL CHECK(epoch > 0),
    acquired_at TIMESTAMPTZ NOT NULL,
    expires_at TIMESTAMPTZ NOT NULL,
    PRIMARY KEY(kind, id)
);

-- Starts a writing transaction: waits for the store's other writers, then
-- makes sure that the daemon writing is still the one the store belongs to.
-- leader_epoch is the number of its term, NULL for a process that is not a
-- daemon. Each statement in here sees what is committed when it starts, so the
-- check sees a term that began during the wait.
CREATE FUNCTION mj_begin_write(write_lock BIGINT, leader_epoch BIGINT) RETURNS void
LANGUAGE plpgsql VOLATILE AS $$
BEGIN
    PERFORM pg_advisory_xact_lock(write_lock);
    IF leader_epoch IS NOT NULL AND NOT EXISTS (
        SELECT 1 FROM mj_leases WHERE kind = 'store' AND id = 'leader' AND epoch = leader_epoch
    ) THEN
        RAISE EXCEPTION 'another daemon has taken over the store' USING ERRCODE = 'MJ001';
    END IF;
END $$;

-- The last number given out for each cursor that readers resume from. An
-- identity column numbers rows before they commit, so a reader can pass a row
-- that commits later with a smaller number and never see it. Taking a number
-- here locks the cursor's row until the transaction ends: numbers become
-- visible in order, a rolled-back one is given out again, and none is reused
-- after its row is deleted.
CREATE TABLE mj_sequences (
    name TEXT COLLATE "C" PRIMARY KEY,
    value BIGINT NOT NULL CHECK(value >= 0)
);

CREATE FUNCTION mj_next_sequence(sequence_name TEXT) RETURNS BIGINT
LANGUAGE sql VOLATILE STRICT SET search_path FROM CURRENT
AS $$
    INSERT INTO mj_sequences AS s (name, value) VALUES (sequence_name, 1)
    ON CONFLICT (name) DO UPDATE SET value = s.value + 1
    RETURNING value
$$;

-- What each transaction changed, written by that transaction. Another daemon
-- follows it to keep its own copy current; NOTIFY only says to look sooner.
CREATE TABLE mj_change_outbox (
    seq BIGINT PRIMARY KEY DEFAULT mj_next_sequence('mj_change_outbox'),
    kind TEXT COLLATE "C" NOT NULL,
    key TEXT COLLATE "C" NOT NULL,
    recorded_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- --- The daemon's tables ---

CREATE TABLE session_contexts (
    session_id TEXT COLLATE "C" PRIMARY KEY,
    bundle_id TEXT COLLATE "C" NOT NULL,
    created_at TEXT COLLATE "C" NOT NULL,
    workspace_id TEXT COLLATE "C" NOT NULL DEFAULT 'default',
    profile_id TEXT COLLATE "C"
);

CREATE TABLE session_mounts (
    session_id TEXT COLLATE "C" NOT NULL,
    ordinal BIGINT NOT NULL CHECK(ordinal >= 0),
    source BYTEA NOT NULL,
    destination BYTEA NOT NULL,
    read_only BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY(session_id, ordinal),
    UNIQUE(session_id, destination)
);

CREATE TABLE session_checkpoints (
    session_id TEXT COLLATE "C" PRIMARY KEY,
    archive_path BYTEA NOT NULL,
    sha256 TEXT COLLATE "C" NOT NULL CHECK(sha256 ~ '^[0-9a-f]{64}$'),
    created_at TEXT COLLATE "C" NOT NULL,
    event_frontier BIGINT NOT NULL CHECK(event_frontier >= 0)
);

CREATE TABLE mount_history (
    host TEXT COLLATE "C" NOT NULL CHECK(length(trim(host)) > 0),
    source BYTEA NOT NULL,
    ordinal BIGINT NOT NULL CHECK(ordinal >= 0),
    PRIMARY KEY(host, ordinal),
    UNIQUE(host, source)
);

CREATE TABLE materialized_sessions (
    session_id TEXT COLLATE "C" PRIMARY KEY,
    projection_generation BIGINT NOT NULL DEFAULT 0,
    applied_event_ordinal BIGINT NOT NULL DEFAULT 0 CHECK(applied_event_ordinal >= 0),
    applied_event_digest TEXT COLLATE "C" NOT NULL DEFAULT '0000000000000000000000000000000000000000000000000000000000000000' CHECK(applied_event_digest ~ '^[0-9a-f]{64}$'),
    last_activity_at_ms BIGINT,
    execution_state TEXT COLLATE "C" NOT NULL DEFAULT 'idle' CHECK(execution_state IN ('idle','running','closing','closed')),
    running_started_at_ms BIGINT,
    session_title TEXT COLLATE "C" CHECK(session_title IS NULL OR length(trim(session_title)) > 0),
    configuration_json TEXT COLLATE "C" NOT NULL DEFAULT '{}',
    pending_elicitations_json TEXT COLLATE "C" NOT NULL DEFAULT '[]',
    active_turn_json TEXT COLLATE "C" CHECK(active_turn_json IS NULL OR active_turn_json IS JSON),
    last_turn_outcome_json TEXT COLLATE "C" CHECK(last_turn_outcome_json IS NULL OR last_turn_outcome_json IS JSON),
    input_required_event_frontier BIGINT NOT NULL DEFAULT 0 CHECK(input_required_event_frontier >= 0),
    operator_away_event_frontier BIGINT NOT NULL DEFAULT 0 CHECK(operator_away_event_frontier >= 0),
    last_command_result_json TEXT COLLATE "C",
    last_agent_text_at_ms BIGINT,
    CHECK( (execution_state = 'running' AND running_started_at_ms IS NOT NULL) OR (execution_state != 'running' AND running_started_at_ms IS NULL) )
);

CREATE TABLE materialized_transcript_items (
    session_id TEXT COLLATE "C" NOT NULL,
    stable_id TEXT COLLATE "C" NOT NULL CHECK(length(trim(stable_id)) > 0),
    position BIGINT NOT NULL CHECK(position > 0),
    latest_content_event_ordinal BIGINT CHECK(latest_content_event_ordinal IS NULL OR latest_content_event_ordinal >= position),
    created_at_ms BIGINT NOT NULL,
    last_changed_at_ms BIGINT NOT NULL CHECK(last_changed_at_ms >= created_at_ms),
    body_json TEXT COLLATE "C" NOT NULL,
    detail_offset BIGINT,
    detail_len BIGINT,
    item_kind TEXT COLLATE "C" NOT NULL DEFAULT '',
    settled BIGINT NOT NULL DEFAULT 1,
    update_ordinal BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY(session_id, stable_id)
);

CREATE TABLE materialized_queued_prompts (
    session_id TEXT COLLATE "C" NOT NULL,
    ordinal BIGINT NOT NULL CHECK(ordinal >= 0),
    command_id TEXT COLLATE "C" NOT NULL CHECK(length(trim(command_id)) > 0),
    content_json TEXT COLLATE "C" NOT NULL,
    queued_at_ms BIGINT NOT NULL,
    kind_json TEXT COLLATE "C" NOT NULL DEFAULT '"prompt"',
    accepted_ordinal BIGINT CHECK(accepted_ordinal IS NULL OR accepted_ordinal > 0),
    PRIMARY KEY(session_id, ordinal),
    UNIQUE(session_id, command_id)
);

CREATE TABLE profile_config_cache (
    profile TEXT COLLATE "C" NOT NULL,
    model TEXT COLLATE "C" NOT NULL,
    fingerprint TEXT COLLATE "C" NOT NULL,
    observed_at BIGINT NOT NULL,
    body TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY(profile, model)
);

CREATE TABLE api_config_results (
    session_id TEXT COLLATE "C" NOT NULL,
    command_id TEXT COLLATE "C" NOT NULL,
    error TEXT COLLATE "C",
    PRIMARY KEY(session_id, command_id)
);

CREATE TABLE workspaces (
    workspace_id TEXT COLLATE "C" PRIMARY KEY CHECK(length(trim(workspace_id)) > 0),
    name TEXT COLLATE "C" NOT NULL CHECK(length(trim(name)) BETWEEN 1 AND 64),
    name_key TEXT COLLATE "C" NOT NULL UNIQUE CHECK(length(trim(name_key)) BETWEEN 1 AND 64),
    created_at TEXT COLLATE "C" NOT NULL,
    last_opened_at TEXT COLLATE "C" NOT NULL
);

CREATE TABLE client_read_frontiers (
    client_id TEXT COLLATE "C" NOT NULL CHECK(length(trim(client_id)) > 0),
    workspace_id TEXT COLLATE "C" NOT NULL,
    session_id TEXT COLLATE "C" NOT NULL,
    through_event_ordinal BIGINT NOT NULL DEFAULT 0 CHECK(through_event_ordinal >= 0),
    updated_at TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY(client_id, workspace_id, session_id)
);

CREATE TABLE client_session_state (
    client_id TEXT COLLATE "C" NOT NULL CHECK(length(trim(client_id)) > 0),
    workspace_id TEXT COLLATE "C" NOT NULL,
    session_id TEXT COLLATE "C" NOT NULL,
    draft TEXT COLLATE "C" NOT NULL DEFAULT '',
    updated_at TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY(client_id, workspace_id, session_id)
);

CREATE TABLE host_container_sizes (
    host TEXT COLLATE "C" PRIMARY KEY CHECK(length(trim(host)) > 0),
    cpus BIGINT NOT NULL CHECK(cpus > 0),
    memory_bytes BIGINT NOT NULL CHECK(memory_bytes > 0)
);

CREATE TABLE turn_review_state (
    session_id TEXT COLLATE "C" PRIMARY KEY,
    baselines TEXT COLLATE "C" NOT NULL,
    reviewed_through_ordinal BIGINT NOT NULL CHECK(reviewed_through_ordinal >= 0),
    prior_review TEXT COLLATE "C",
    pending_forward TEXT COLLATE "C",
    child_session_id TEXT COLLATE "C",
    push_findings TEXT COLLATE "C",
    pending_followup BIGINT NOT NULL DEFAULT 0 CHECK(pending_followup IN (0, 1)),
    forward_attempts BIGINT NOT NULL DEFAULT 0 CHECK(forward_attempts BETWEEN 0 AND 255),
    declined_findings TEXT COLLATE "C",
    open_reviews TEXT COLLATE "C" NOT NULL DEFAULT '[]',
    review_chains TEXT COLLATE "C"
);

CREATE TABLE workspace_pane_sizes (
    workspace_id TEXT COLLATE "C" PRIMARY KEY,
    sessions TEXT COLLATE "C" NOT NULL CHECK(sessions IN ('minimized', 'standard', 'maximized')),
    targets TEXT COLLATE "C" NOT NULL CHECK(targets IN ('minimized', 'standard', 'maximized')),
    quota TEXT COLLATE "C" NOT NULL CHECK(quota IN ('minimized', 'standard', 'maximized')),
    CHECK((sessions = 'maximized')::int + (targets = 'maximized')::int + (quota = 'maximized')::int <= 1)
);

CREATE TABLE session_moves (
    session_id TEXT COLLATE "C" PRIMARY KEY,
    operation_id TEXT COLLATE "C" NOT NULL UNIQUE,
    operation_json TEXT COLLATE "C" NOT NULL CHECK(operation_json IS JSON),
    source_environment_id TEXT COLLATE "C",
    close_requested_operation_id TEXT COLLATE "C" NULL
);

CREATE TABLE api_idempotency (
    key TEXT COLLATE "C" PRIMARY KEY CHECK(length(trim(key)) BETWEEN 1 AND 128),
    session_id TEXT COLLATE "C" NOT NULL,
    created_at_ms BIGINT NOT NULL
);

CREATE TABLE subagent_sessions (
    child_session_id TEXT COLLATE "C" PRIMARY KEY,
    parent_session_id TEXT COLLATE "C" NOT NULL,
    request_key TEXT COLLATE "C" NOT NULL,
    record_json TEXT COLLATE "C" NOT NULL CHECK(record_json IS JSON),
    notification_epoch BIGINT NOT NULL DEFAULT 0 CHECK(notification_epoch >= 0),
    parked_host_loss_suppressed BIGINT NOT NULL DEFAULT 0,
    row_seq BIGINT GENERATED BY DEFAULT AS IDENTITY,
    CHECK(child_session_id <> parent_session_id),
    UNIQUE(parent_session_id, request_key)
);

CREATE TABLE api_events (
    seq BIGINT PRIMARY KEY DEFAULT mj_next_sequence('api_events'),
    session_id TEXT COLLATE "C" NOT NULL,
    recorded_at_ms BIGINT NOT NULL,
    body TEXT COLLATE "C" NOT NULL CHECK(body IS JSON)
);

CREATE TABLE api_session_activity (
    session_id TEXT COLLATE "C" PRIMARY KEY,
    body TEXT COLLATE "C" NOT NULL CHECK(body IS JSON)
);

CREATE TABLE host_snapshot_cache (
    id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
    session_id TEXT COLLATE "C" NOT NULL,
    host TEXT COLLATE "C" NOT NULL,
    sha256 TEXT COLLATE "C" NOT NULL,
    path TEXT COLLATE "C" NOT NULL,
    written_at TEXT COLLATE "C" NOT NULL
);

CREATE TABLE ec2_move_grants (
    security_group_id TEXT COLLATE "C" NOT NULL,
    cidr_ip TEXT COLLATE "C" NOT NULL,
    port BIGINT NOT NULL,
    state TEXT COLLATE "C" NOT NULL,
    users_json TEXT COLLATE "C" NOT NULL CHECK(users_json IS JSON),
    absent_checks BIGINT NOT NULL DEFAULT 0,
    attempt_id BIGINT NOT NULL DEFAULT 0,
    updated_at TEXT COLLATE "C" NOT NULL,
    region TEXT COLLATE "C",
    aws_profile TEXT COLLATE "C",
    PRIMARY KEY (security_group_id, cidr_ip, port)
);

CREATE TABLE daemon_instance_metadata (
    singleton BIGINT PRIMARY KEY CHECK(singleton = 1),
    instance_id TEXT COLLATE "C" NOT NULL,
    created_at TEXT COLLATE "C" NOT NULL
);

CREATE TABLE role_assignment_state (
    id BIGINT PRIMARY KEY CHECK (id = 1),
    snapshot_json TEXT COLLATE "C" NOT NULL,
    updated_at_ms BIGINT NOT NULL
);

CREATE TABLE role_assignment_changes (
    id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
    changed_at_ms BIGINT NOT NULL,
    summary TEXT COLLATE "C" NOT NULL
);

CREATE TABLE quota_preferred_profiles (
    profile_id TEXT COLLATE "C" PRIMARY KEY
);

CREATE TABLE guardian_reviews (
    id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
    session_id TEXT COLLATE "C" NOT NULL,
    request_id TEXT COLLATE "C" NOT NULL,
    created_at_ms BIGINT NOT NULL,
    harness TEXT COLLATE "C" NOT NULL,
    stage TEXT COLLATE "C" NOT NULL,
    outcome TEXT COLLATE "C" NOT NULL,
    stage1_status TEXT COLLATE "C" NOT NULL,
    stage1_elapsed_ms BIGINT,
    UNIQUE(session_id, request_id)
);

CREATE TABLE session_mount_access (
    session_id TEXT COLLATE "C" NOT NULL,
    source BYTEA NOT NULL,
    destination BYTEA NOT NULL,
    access TEXT COLLATE "C" NOT NULL CHECK(access IN ('rw')),
    PRIMARY KEY(session_id, destination)
);

CREATE TABLE workspace_layouts (
    workspace_id TEXT COLLATE "C" PRIMARY KEY,
    layout TEXT COLLATE "C" NOT NULL
);

CREATE TABLE native_agents (
    owner TEXT COLLATE "C" NOT NULL,
    child TEXT COLLATE "C" NOT NULL,
    staging BIGINT NOT NULL CHECK(staging IN (0,1)),
    body TEXT COLLATE "C" NOT NULL CHECK(body IS JSON),
    PRIMARY KEY(owner, child, staging)
);

CREATE TABLE native_agent_transcript (
    owner TEXT COLLATE "C" NOT NULL,
    child TEXT COLLATE "C" NOT NULL,
    staging BIGINT NOT NULL,
    stable_id TEXT COLLATE "C" NOT NULL,
    position BIGINT NOT NULL,
    body TEXT COLLATE "C" NOT NULL CHECK(body IS JSON),
    PRIMARY KEY(owner, child, staging, stable_id)
);

CREATE TABLE native_agent_replay (
    owner TEXT COLLATE "C" PRIMARY KEY
);

CREATE TABLE quota_reset_cache (
    identity TEXT COLLATE "C" PRIMARY KEY,
    body TEXT COLLATE "C" NOT NULL
);

CREATE TABLE subagent_handbacks (
    child_session_id TEXT COLLATE "C" PRIMARY KEY,
    handback_command_id TEXT COLLATE "C",
    handback_message TEXT COLLATE "C",
    handback_recorded_at_ms BIGINT,
    reminder_command_id TEXT COLLATE "C",
    reminder_for_command_id TEXT COLLATE "C",
    reminder_sent_at_ms BIGINT,
    reminder_failed_for_command_id TEXT COLLATE "C",
    awaited_ordinal BIGINT,
    report_dir TEXT COLLATE "C"
);

CREATE TABLE stopped_subagents (
    parent_session_id TEXT COLLATE "C" NOT NULL,
    child_session_id TEXT COLLATE "C" NOT NULL,
    record_json TEXT COLLATE "C" NOT NULL CHECK(record_json IS JSON),
    row_seq BIGINT GENERATED BY DEFAULT AS IDENTITY,
    PRIMARY KEY(parent_session_id, child_session_id)
);

CREATE TABLE checkpoint_operations (
    session_id TEXT COLLATE "C" PRIMARY KEY,
    command_id TEXT COLLATE "C" NOT NULL UNIQUE,
    related_command_ids TEXT COLLATE "C" NOT NULL DEFAULT '[]' CHECK(related_command_ids IS JSON)
);

CREATE TABLE startup_steps (
    sequence BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
    session_id TEXT COLLATE "C" NOT NULL,
    group_id TEXT COLLATE "C",
    command_id TEXT COLLATE "C" NOT NULL UNIQUE,
    step_json TEXT COLLATE "C" NOT NULL,
    phase TEXT COLLATE "C" NOT NULL DEFAULT 'pending' CHECK (phase IN ('pending', 'delivering', 'accepted', 'cancelling', 'rejecting', 'done', 'failed', 'dismissed')),
    error TEXT COLLATE "C",
    accepted_ordinal BIGINT
);

CREATE TABLE delegation_effects (
    parent_session_id TEXT COLLATE "C" NOT NULL,
    request_id TEXT COLLATE "C" NOT NULL,
    phase TEXT COLLATE "C" NOT NULL,
    prepared_json TEXT COLLATE "C",
    result_json TEXT COLLATE "C",
    receipt_pending BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY(parent_session_id, request_id)
);

CREATE TABLE worker_restart_intents (
    session_id TEXT COLLATE "C" PRIMARY KEY,
    operation_id TEXT COLLATE "C" NOT NULL,
    target_json TEXT COLLATE "C" NOT NULL,
    desired_build TEXT COLLATE "C" NOT NULL,
    phase TEXT COLLATE "C" NOT NULL CHECK(phase IN ('prepared', 'swapping', 'awaiting_readiness')),
    staged_aws_profile TEXT COLLATE "C"
);

CREATE TABLE retained_move_sources (
    operation_id TEXT COLLATE "C" PRIMARY KEY,
    session_id TEXT COLLATE "C" NOT NULL,
    source_json TEXT COLLATE "C" NOT NULL,
    exclusions_json TEXT COLLATE "C" NOT NULL,
    created_at TEXT COLLATE "C" NOT NULL,
    environment_id TEXT COLLATE "C"
);

CREATE TABLE session_turn_usage (
    session_id TEXT COLLATE "C" NOT NULL,
    command_id TEXT COLLATE "C" NOT NULL,
    completed_ordinal BIGINT NOT NULL,
    turn_start_position BIGINT,
    body TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY(session_id, command_id)
);

CREATE TABLE session_provider_cost (
    session_id TEXT COLLATE "C" PRIMARY KEY,
    body TEXT COLLATE "C" NOT NULL
);

CREATE TABLE subagent_accounting (
    child_session_id TEXT COLLATE "C" PRIMARY KEY,
    parent_session_id TEXT COLLATE "C" NOT NULL,
    task_name TEXT COLLATE "C" NOT NULL,
    kind TEXT COLLATE "C",
    category TEXT COLLATE "C",
    CHECK(child_session_id <> parent_session_id)
);

CREATE TABLE session_turn_selections (
    session_id TEXT COLLATE "C" NOT NULL,
    command_id TEXT COLLATE "C" NOT NULL,
    model TEXT COLLATE "C",
    effort TEXT COLLATE "C",
    profile TEXT COLLATE "C",
    category TEXT COLLATE "C",
    started_at_ms BIGINT,
    harness_kind TEXT COLLATE "C",
    model_identity TEXT COLLATE "C",
    row_seq BIGINT GENERATED BY DEFAULT AS IDENTITY,
    PRIMARY KEY(session_id, command_id)
);

CREATE TABLE project_catalog (
    bundle_id TEXT COLLATE "C" PRIMARY KEY,
    project_key TEXT COLLATE "C" NOT NULL UNIQUE,
    snapshot_json TEXT COLLATE "C" NOT NULL CHECK(snapshot_json IS JSON),
    hidden BIGINT NOT NULL DEFAULT 0 CHECK(hidden IN (0,1))
);

CREATE TABLE project_aliases (
    bundle_id TEXT COLLATE "C" PRIMARY KEY,
    canonical_id TEXT COLLATE "C" NOT NULL,
    snapshot_json TEXT COLLATE "C" NOT NULL CHECK(snapshot_json IS JSON),
    config_pending BIGINT NOT NULL DEFAULT 0 CHECK(config_pending IN (0,1))
);

CREATE TABLE project_session_aliases (
    session_id TEXT COLLATE "C" NOT NULL,
    bundle_id TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY(session_id,bundle_id)
);

CREATE TABLE project_locations (
    host TEXT COLLATE "C" NOT NULL,
    directory BYTEA NOT NULL,
    checkout_root BYTEA NOT NULL,
    repository_root BYTEA NOT NULL,
    identity_json TEXT COLLATE "C" NOT NULL CHECK(identity_json IS JSON),
    seen_at TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY(host, directory)
);

CREATE TABLE project_seed_homes (
    harness TEXT COLLATE "C" NOT NULL,
    home BYTEA NOT NULL,
    PRIMARY KEY(harness, home)
);

CREATE TABLE project_seed_failures (
    harness TEXT COLLATE "C" NOT NULL,
    home BYTEA NOT NULL,
    directory BYTEA NOT NULL,
    error TEXT COLLATE "C" NOT NULL,
    source_file BIGINT NOT NULL CHECK(source_file IN (0,1)),
    PRIMARY KEY(harness,home,directory)
);

CREATE TABLE project_discovery_changes (
    sequence BIGINT PRIMARY KEY DEFAULT mj_next_sequence('project_discovery_changes'),
    session_id TEXT COLLATE "C" NOT NULL,
    directory BYTEA,
    managed_worktree TEXT COLLATE "C",
    target_template_id TEXT COLLATE "C" NOT NULL
);

CREATE TABLE project_discovery_progress (
    singleton BIGINT PRIMARY KEY CHECK(singleton=1),
    sequence BIGINT NOT NULL DEFAULT 0
);

CREATE TABLE project_discovery_failures (
    sequence BIGINT PRIMARY KEY,
    error TEXT COLLATE "C" NOT NULL
);

CREATE TABLE mailbox_outbox (
    event_key TEXT COLLATE "C" PRIMARY KEY,
    target_session_id TEXT COLLATE "C" NOT NULL,
    event_json TEXT COLLATE "C" NOT NULL,
    wake BIGINT NOT NULL CHECK(wake IN (0, 1)),
    unpark BIGINT NOT NULL DEFAULT 0 CHECK(unpark IN (0, 1)),
    created_at TEXT COLLATE "C" NOT NULL,
    accepted_at TEXT COLLATE "C",
    accepted_command_id TEXT COLLATE "C",
    accepted_ordinal BIGINT,
    failure TEXT COLLATE "C"
);

CREATE TABLE prompt_history (
    history_id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
    session_id TEXT COLLATE "C" NOT NULL,
    event_ordinal BIGINT CHECK(event_ordinal IS NULL OR event_ordinal >= 0),
    submitted_at TEXT COLLATE "C" NOT NULL,
    text TEXT COLLATE "C" NOT NULL CHECK(length(trim(text)) > 0),
    command_id TEXT COLLATE "C",
    UNIQUE(session_id, event_ordinal)
);

CREATE TABLE session_restart_intents (
    session_id TEXT COLLATE "C" PRIMARY KEY,
    operation_id TEXT COLLATE "C" NOT NULL,
    phase TEXT COLLATE "C" NOT NULL CHECK(phase IN ('stopping', 'restoring_in_place', 'recreating_container', 'cancel_requested', 'fallback')),
    updated_at TEXT COLLATE "C" NOT NULL,
    checkpoint_sha256 TEXT COLLATE "C",
    checkpoint_started BIGINT NOT NULL DEFAULT 0 CHECK(checkpoint_started IN (0, 1)),
    container_recreation_acknowledged BIGINT NOT NULL DEFAULT 0 CHECK(container_recreation_acknowledged IN (0, 1)),
    automatic BIGINT NOT NULL DEFAULT 0 CHECK(automatic IN (0, 1)),
    container_upgrade_json TEXT COLLATE "C",
    handoff_json TEXT COLLATE "C" CHECK(handoff_json IS NULL OR handoff_json IS JSON)
);

CREATE TABLE github_watch_cursors (
    owner TEXT COLLATE "C" NOT NULL,
    repo TEXT COLLATE "C" NOT NULL,
    updated_at TEXT COLLATE "C" NOT NULL,
    watch_started_at TEXT COLLATE "C" NOT NULL,
    reconciled_through TEXT COLLATE "C" NOT NULL,
    last_reconciled_at_ms BIGINT,
    PRIMARY KEY(owner, repo)
);

CREATE TABLE github_seen_items (
    owner TEXT COLLATE "C" NOT NULL,
    repo TEXT COLLATE "C" NOT NULL,
    number BIGINT NOT NULL,
    kind TEXT COLLATE "C" NOT NULL,
    title TEXT COLLATE "C" NOT NULL,
    url TEXT COLLATE "C" NOT NULL,
    author TEXT COLLATE "C" NOT NULL,
    body TEXT COLLATE "C" NOT NULL,
    created_at TEXT COLLATE "C" NOT NULL,
    updated_at TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY(owner, repo, number)
);

CREATE TABLE mailbox_reset_frontiers (
    session_id TEXT COLLATE "C" PRIMARY KEY,
    through_ordinal BIGINT NOT NULL CHECK(through_ordinal >= 0)
);

CREATE TABLE operator_away (
    singleton BIGINT PRIMARY KEY CHECK(singleton=1),
    away BIGINT NOT NULL CHECK(away IN (0,1)),
    revision BIGINT NOT NULL DEFAULT 0 CHECK(revision >= 0),
    changed_at_ms BIGINT
);

CREATE TABLE operator_away_workers (
    session_id TEXT COLLATE "C" PRIMARY KEY,
    protocol BIGINT NOT NULL
);

CREATE TABLE operator_away_requests (
    session_id TEXT COLLATE "C" NOT NULL,
    requested_seq BIGINT NOT NULL,
    elicitation_id TEXT COLLATE "C" NOT NULL,
    request TEXT COLLATE "C" NOT NULL,
    period BIGINT NOT NULL,
    resolved_seq BIGINT,
    action TEXT COLLATE "C",
    PRIMARY KEY(session_id, requested_seq)
);

CREATE TABLE subagent_preference (
    profile_id TEXT COLLATE "C" PRIMARY KEY,
    policy TEXT COLLATE "C" NOT NULL CHECK(policy IS JSON)
);

CREATE TABLE quota_history (
    id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
    identity TEXT COLLATE "C" NOT NULL,
    profile_id TEXT COLLATE "C" NOT NULL,
    harness TEXT COLLATE "C" NOT NULL,
    sampled_at_epoch_seconds BIGINT NOT NULL,
    body TEXT COLLATE "C" NOT NULL CHECK(body IS JSON)
);

CREATE TABLE oracle_preference (
    profile_id TEXT COLLATE "C" PRIMARY KEY,
    enabled BIGINT NOT NULL CHECK(enabled IN (0, 1))
);

CREATE TABLE environments (
    environment_id TEXT COLLATE "C" PRIMARY KEY,
    owner_session_id TEXT COLLATE "C" NOT NULL,
    target_lease_id TEXT COLLATE "C",
    phase TEXT COLLATE "C" NOT NULL CHECK(phase IN ('active', 'retiring', 'reclaimed')),
    placement_json TEXT COLLATE "C" NOT NULL CHECK(placement_json IS JSON),
    row_seq BIGINT GENERATED BY DEFAULT AS IDENTITY
);

CREATE TABLE environment_bindings (
    session_id TEXT COLLATE "C" PRIMARY KEY,
    environment_id TEXT COLLATE "C" NOT NULL
);

CREATE TABLE environment_reports (
    environment_id TEXT COLLATE "C" NOT NULL,
    child_session_id TEXT COLLATE "C" NOT NULL,
    report_dir TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY(environment_id,child_session_id,report_dir)
);

CREATE TABLE detached_drafts (
    draft_id TEXT COLLATE "C" PRIMARY KEY CHECK(length(trim(draft_id)) > 0),
    workspace_id TEXT COLLATE "C" NOT NULL,
    session_id TEXT COLLATE "C",
    source TEXT COLLATE "C" NOT NULL CHECK(length(trim(source)) > 0),
    owner_pid BIGINT CHECK(owner_pid IS NULL OR owner_pid > 0),
    saved_at TEXT COLLATE "C" NOT NULL,
    revision BIGINT CHECK(revision IS NULL OR revision > 0),
    text TEXT COLLATE "C" NOT NULL CHECK(length(text) > 0 OR revision IS NOT NULL),
    recovered_at TEXT COLLATE "C"
);

CREATE TABLE sessions (
    session_id TEXT COLLATE "C" PRIMARY KEY,
    title TEXT COLLATE "C" NOT NULL CHECK(length(trim(title)) > 0),
    harness_kind TEXT COLLATE "C" NOT NULL,
    last_profile TEXT COLLATE "C" NOT NULL,
    target_template_id TEXT COLLATE "C" NOT NULL,
    state TEXT COLLATE "C" NOT NULL CHECK(state IN ( 'provisioning','running','disconnected','checkpointing','closing','destroying', 'stopped','parked','startup-cleanup','lost','error','destroyed-with-data-loss' )),
    native_session_id TEXT COLLATE "C",
    acp_session_title TEXT COLLATE "C" CHECK(acp_session_title IS NULL OR length(trim(acp_session_title)) > 0),
    session_title_override TEXT COLLATE "C" CHECK(session_title_override IS NULL OR length(trim(session_title_override)) > 0),
    updated_at TEXT COLLATE "C" NOT NULL,
    viewed_through_event_ordinal BIGINT NOT NULL DEFAULT 0 CHECK(viewed_through_event_ordinal >= 0),
    last_error TEXT COLLATE "C",
    resource_allocation TEXT COLLATE "C",
    last_checkpoint_error TEXT COLLATE "C",
    project_directory BYTEA,
    managed_worktree TEXT COLLATE "C",
    draft_input TEXT COLLATE "C" NOT NULL DEFAULT '',
    archived BIGINT NOT NULL DEFAULT 0 CHECK(archived IN (0, 1)),
    create_managed_worktree BIGINT CHECK(create_managed_worktree IN (0, 1)),
    mjolnir_subagents BIGINT CHECK(mjolnir_subagents IN (0, 1)),
    closing_consent TEXT COLLATE "C" CHECK(closing_consent IS NULL OR closing_consent IS JSON),
    container_workspace TEXT COLLATE "C",
    build_cache_json TEXT COLLATE "C",
    launch_base TEXT COLLATE "C",
    target_runtime_json TEXT COLLATE "C",
    launch_branch TEXT COLLATE "C",
    publication_json TEXT COLLATE "C",
    checkout_json TEXT COLLATE "C",
    subagents TEXT COLLATE "C" CHECK(subagents IS NULL OR subagents IS JSON),
    project_json TEXT COLLATE "C" CHECK(project_json IS NULL OR project_json IS JSON),
    review_json TEXT COLLATE "C",
    no_project_memory BIGINT NOT NULL DEFAULT 0,
    no_mailbox BIGINT NOT NULL DEFAULT 0,
    oracle BIGINT NOT NULL DEFAULT 1 CHECK(oracle IN (0, 1)),
    oracle_choice TEXT COLLATE "C" CHECK(oracle_choice IS NULL OR oracle_choice IS JSON),
    no_github_credentials BIGINT NOT NULL DEFAULT 0,
    notifications_ignored BIGINT NOT NULL DEFAULT 0 CHECK(notifications_ignored IN (0,1)),
    dismissed_failure_json TEXT COLLATE "C",
    failure_generation BIGINT NOT NULL DEFAULT 0,
    supervisors BIGINT NOT NULL DEFAULT 0,
    staged_aws_profile TEXT COLLATE "C",
    close_kind TEXT COLLATE "C",
    work_complete_ignored BIGINT NOT NULL DEFAULT 0 CHECK(work_complete_ignored IN (0,1))
);

CREATE TABLE hidden_native_sessions (
    harness_kind TEXT COLLATE "C" NOT NULL,
    native_session_id TEXT COLLATE "C" NOT NULL CHECK(length(trim(native_session_id)) > 0),
    hidden_at TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY(harness_kind, native_session_id)
);

CREATE TABLE push_devices (
    endpoint TEXT COLLATE "C" PRIMARY KEY,
    subscription TEXT COLLATE "C" NOT NULL,
    enrollment TEXT COLLATE "C" NOT NULL,
    retry_at BIGINT NOT NULL DEFAULT 0
);

CREATE TABLE push_observation (
    singleton BIGINT PRIMARY KEY CHECK(singleton=1),
    away BIGINT NOT NULL
);

CREATE TABLE push_episodes (
    session TEXT COLLATE "C" PRIMARY KEY,
    identity TEXT COLLATE "C" NOT NULL,
    payload TEXT COLLATE "C" NOT NULL,
    signature TEXT COLLATE "C" NOT NULL,
    eligible BIGINT NOT NULL
);

CREATE TABLE push_episode_counters (
    session TEXT COLLATE "C" PRIMARY KEY,
    sequence BIGINT NOT NULL
);

CREATE TABLE push_deliveries (
    endpoint TEXT COLLATE "C" NOT NULL,
    episode TEXT COLLATE "C" NOT NULL,
    payload TEXT COLLATE "C" NOT NULL,
    accepted BIGINT NOT NULL DEFAULT 0,
    retry_at BIGINT NOT NULL DEFAULT 0,
    failures BIGINT NOT NULL DEFAULT 0,
    error TEXT COLLATE "C",
    PRIMARY KEY(endpoint,episode)
);

CREATE TABLE session_create_intents (
    session_id TEXT COLLATE "C" PRIMARY KEY,
    operation_id TEXT COLLATE "C" NOT NULL,
    remember_launch_choices BIGINT NOT NULL CHECK(remember_launch_choices IN (0, 1)),
    created_at TEXT COLLATE "C" NOT NULL
);

CREATE TABLE review_reports (
    parent_session_id TEXT COLLATE "C" NOT NULL,
    review_id TEXT COLLATE "C" NOT NULL,
    role TEXT COLLATE "C" NOT NULL,
    ordinal BIGINT NOT NULL,
    command_id TEXT COLLATE "C" NOT NULL,
    child_session_id TEXT COLLATE "C",
    profile TEXT COLLATE "C" NOT NULL DEFAULT '',
    model TEXT COLLATE "C",
    effort TEXT COLLATE "C",
    handback TEXT COLLATE "C",
    verdict TEXT COLLATE "C",
    finished_at_ms BIGINT,
    resolution TEXT COLLATE "C",
    updated_at_ms BIGINT NOT NULL,
    PRIMARY KEY(parent_session_id, review_id, role)
);

CREATE TABLE push_entries (
    identity TEXT COLLATE "C" PRIMARY KEY,
    session TEXT COLLATE "C",
    completed_ordinal BIGINT,
    visible BIGINT NOT NULL,
    baseline BIGINT NOT NULL,
    first_seen_at_ms BIGINT NOT NULL,
    phone_eligible BIGINT NOT NULL DEFAULT 0
);

CREATE TABLE push_entry_deliveries (
    endpoint TEXT COLLATE "C" NOT NULL,
    identity TEXT COLLATE "C" NOT NULL,
    accepted BIGINT NOT NULL DEFAULT 0 CHECK(accepted IN (0,1,3)),
    flight_session TEXT COLLATE "C",
    retry_at BIGINT NOT NULL DEFAULT 0,
    failures BIGINT NOT NULL DEFAULT 0,
    error TEXT COLLATE "C",
    PRIMARY KEY(endpoint, identity)
);

CREATE TABLE push_entry_cutover (
    singleton BIGINT PRIMARY KEY CHECK(singleton=1)
);

CREATE TABLE alert_baseline (
    identity TEXT COLLATE "C" PRIMARY KEY
);

CREATE TABLE alert_events (
    sequence BIGINT PRIMARY KEY DEFAULT mj_next_sequence('alert_events'),
    identity TEXT COLLATE "C" NOT NULL UNIQUE,
    destination TEXT COLLATE "C" NOT NULL,
    session_title TEXT COLLATE "C" NOT NULL,
    text TEXT COLLATE "C" NOT NULL,
    kind TEXT COLLATE "C" NOT NULL
);

CREATE TABLE supervisor_preference (
    profile_id TEXT COLLATE "C" PRIMARY KEY,
    enabled BIGINT NOT NULL
);

CREATE TABLE target_secret_scrub_pending (
    singleton BIGINT PRIMARY KEY CHECK(singleton = 1)
);

CREATE TABLE pending_retired_logins (
    session_id TEXT COLLATE "C" NOT NULL,
    operation_id TEXT COLLATE "C" NOT NULL CHECK(length(trim(operation_id)) > 0),
    source_profile_id TEXT COLLATE "C" NOT NULL CHECK(length(trim(source_profile_id)) > 0),
    harness_kind TEXT COLLATE "C" NOT NULL CHECK(length(trim(harness_kind)) > 0),
    store_id TEXT COLLATE "C" NOT NULL CHECK(length(trim(store_id)) > 0),
    PRIMARY KEY (session_id, operation_id)
);

CREATE TABLE store_fence (
    singleton BIGINT PRIMARY KEY CHECK(singleton = 1),
    destination TEXT COLLATE "C" NOT NULL,
    fenced_at TEXT COLLATE "C" NOT NULL,
    fenced_host TEXT COLLATE "C" NOT NULL,
    fenced_data_dir BYTEA NOT NULL,
    note TEXT COLLATE "C"
);

CREATE TABLE session_targets (
    session_id TEXT COLLATE "C" PRIMARY KEY,
    kind TEXT COLLATE "C" NOT NULL,
    host TEXT COLLATE "C",
    resource_id TEXT COLLATE "C",
    address TEXT COLLATE "C",
    workspace BYTEA,
    worker_id TEXT COLLATE "C",
    workspace_storage TEXT COLLATE "C",
    borrowed_from TEXT COLLATE "C",
    machine_id TEXT COLLATE "C",
    data_root BYTEA
);

CREATE TABLE environment_workers (
    lease_id TEXT COLLATE "C" PRIMARY KEY,
    environment_id TEXT COLLATE "C" NOT NULL,
    worker_session_id TEXT COLLATE "C" NOT NULL,
    kind TEXT COLLATE "C" NOT NULL,
    host TEXT COLLATE "C",
    resource_id TEXT COLLATE "C",
    address TEXT COLLATE "C",
    workspace BYTEA,
    worker_id TEXT COLLATE "C",
    workspace_storage TEXT COLLATE "C",
    borrowed_from TEXT COLLATE "C",
    target_template_id TEXT COLLATE "C" NOT NULL,
    machine_id TEXT COLLATE "C",
    data_root BYTEA,
    runtime_json TEXT COLLATE "C" CHECK(runtime_json IS NULL OR runtime_json IS JSON)
);

CREATE TABLE session_memory_keys (
    session_id TEXT COLLATE "C" PRIMARY KEY,
    memory_key TEXT COLLATE "C" NOT NULL CHECK(length(trim(memory_key)) > 0)
);

CREATE TABLE github_watch_subscriptions (
    owner TEXT COLLATE "C" NOT NULL,
    repo TEXT COLLATE "C" NOT NULL,
    number BIGINT NOT NULL,
    session_id TEXT COLLATE "C" NOT NULL,
    role TEXT COLLATE "C" NOT NULL,
    subscribed_at TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY(owner, repo, number, session_id)
);

CREATE TABLE github_watch_tool_cursors (
    session_id TEXT COLLATE "C" PRIMARY KEY,
    scanned_update_ordinal BIGINT NOT NULL DEFAULT -1,
    clear_ordinal BIGINT NOT NULL DEFAULT 0
);

CREATE TABLE github_watch_self_actions (
    owner TEXT COLLATE "C" NOT NULL,
    repo TEXT COLLATE "C" NOT NULL,
    number BIGINT NOT NULL,
    session_id TEXT COLLATE "C" NOT NULL,
    tool_stable_id TEXT COLLATE "C" NOT NULL,
    github_event_kind TEXT COLLATE "C",
    github_event_id BIGINT,
    started_at_ms BIGINT NOT NULL,
    completed_at_ms BIGINT NOT NULL,
    PRIMARY KEY(owner, repo, number, session_id, tool_stable_id)
);

CREATE TABLE github_watch_items (
    owner TEXT COLLATE "C" NOT NULL,
    repo TEXT COLLATE "C" NOT NULL,
    number BIGINT NOT NULL,
    kind TEXT COLLATE "C" NOT NULL,
    title TEXT COLLATE "C" NOT NULL,
    url TEXT COLLATE "C" NOT NULL,
    created_at TEXT COLLATE "C" NOT NULL,
    timeline_at TEXT COLLATE "C" NOT NULL DEFAULT '',
    timeline_id BIGINT NOT NULL DEFAULT 0,
    review_comments_at TEXT COLLATE "C" NOT NULL DEFAULT '',
    review_comments_id BIGINT NOT NULL DEFAULT 0,
    processed_at TEXT COLLATE "C" NOT NULL DEFAULT '',
    PRIMARY KEY(owner, repo, number)
);

CREATE TABLE mailbox_delivery_state (
    session_id TEXT COLLATE "C" NOT NULL,
    event_key TEXT COLLATE "C" NOT NULL,
    sender_session_id TEXT COLLATE "C",
    from_parent BIGINT NOT NULL DEFAULT 0,
    delivery_path TEXT COLLATE "C",
    carrier_command_id TEXT COLLATE "C",
    explicitly_acknowledged BIGINT NOT NULL DEFAULT 0,
    accepted_ordinal BIGINT,
    claimed_ordinal BIGINT,
    updated_at_ms BIGINT NOT NULL,
    discarded_reason TEXT COLLATE "C",
    pin_id TEXT COLLATE "C",
    PRIMARY KEY(session_id, event_key)
);

CREATE TABLE subagent_turn_handbacks (
    session_id TEXT COLLATE "C" NOT NULL,
    root_command_id TEXT COLLATE "C" NOT NULL,
    message TEXT COLLATE "C" NOT NULL,
    recorded_at_ms BIGINT NOT NULL,
    PRIMARY KEY(session_id, root_command_id)
);

CREATE TABLE session_mirrors (
    session_id TEXT COLLATE "C" PRIMARY KEY,
    generation BIGINT NOT NULL,
    capture_ordinal BIGINT NOT NULL,
    published_at TEXT COLLATE "C" NOT NULL,
    build_dir TEXT COLLATE "C" NOT NULL,
    manifest_json TEXT COLLATE "C" NOT NULL
);

CREATE TABLE session_mirror_seals (
    session_id TEXT COLLATE "C" PRIMARY KEY,
    generation BIGINT NOT NULL
);

CREATE TABLE session_suspend_generations (
    session_id TEXT COLLATE "C" PRIMARY KEY,
    generation BIGINT NOT NULL,
    history_only BIGINT NOT NULL DEFAULT 0
);

CREATE TABLE session_steering (
    session_id TEXT COLLATE "C" PRIMARY KEY,
    through_ordinal BIGINT NOT NULL CHECK(through_ordinal >= 0),
    through_digest TEXT COLLATE "C" NOT NULL CHECK(through_digest ~ '^[0-9a-f]{64}$'),
    steering_json TEXT COLLATE "C" NOT NULL
);

CREATE TABLE session_notices (
    command_id TEXT COLLATE "C" PRIMARY KEY,
    session_id TEXT COLLATE "C" NOT NULL,
    text TEXT COLLATE "C" NOT NULL,
    created_at_ms BIGINT NOT NULL,
    words TEXT COLLATE "C",
    row_seq BIGINT GENERATED BY DEFAULT AS IDENTITY
);

CREATE TABLE mailbox_delivery_attempts (
    event_key TEXT COLLATE "C" PRIMARY KEY,
    attempt_id TEXT COLLATE "C" NOT NULL,
    command_id TEXT COLLATE "C" NOT NULL,
    uncertain_reason TEXT COLLATE "C"
);

CREATE TABLE session_native_conversations (
    session_id TEXT COLLATE "C" NOT NULL,
    harness_kind TEXT COLLATE "C" NOT NULL,
    native_session_id TEXT COLLATE "C" NOT NULL,
    released_seq BIGINT NOT NULL,
    PRIMARY KEY(session_id, harness_kind, native_session_id)
);

CREATE TABLE github_query_subscriptions (
    id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
    session_id TEXT COLLATE "C" NOT NULL,
    owner TEXT COLLATE "C" NOT NULL,
    repo TEXT COLLATE "C" NOT NULL,
    follow BIGINT NOT NULL,
    clear_ordinal BIGINT NOT NULL,
    created_at TEXT COLLATE "C" NOT NULL,
    query TEXT COLLATE "C" NOT NULL
);

CREATE TABLE github_query_requests (
    session_id TEXT COLLATE "C" NOT NULL,
    request_id TEXT COLLATE "C" NOT NULL,
    subscription_id BIGINT NOT NULL,
    PRIMARY KEY(session_id, request_id)
);

CREATE TABLE github_query_cancellations (
    session_id TEXT COLLATE "C" NOT NULL,
    subscription_id BIGINT NOT NULL,
    PRIMARY KEY(session_id, subscription_id)
);

CREATE TABLE decision_cards (
    decision_id TEXT COLLATE "C" PRIMARY KEY,
    session_id TEXT COLLATE "C" NOT NULL,
    status TEXT COLLATE "C" NOT NULL,
    created_at_ms BIGINT NOT NULL,
    change_seq BIGINT NOT NULL,
    resolved_at_ms BIGINT,
    proposed_away_period BIGINT,
    response_kind TEXT COLLATE "C" NOT NULL DEFAULT '',
    chosen_option_id TEXT COLLATE "C" NOT NULL DEFAULT '',
    response_note TEXT COLLATE "C" NOT NULL DEFAULT '',
    headline TEXT COLLATE "C" NOT NULL,
    recommendation TEXT COLLATE "C" NOT NULL DEFAULT '',
    summary TEXT COLLATE "C" NOT NULL DEFAULT '',
    options_json TEXT COLLATE "C" NOT NULL,
    evidence_json TEXT COLLATE "C" NOT NULL DEFAULT '[]',
    context_qa_json TEXT COLLATE "C" NOT NULL DEFAULT '[]',
    kind TEXT COLLATE "C" NOT NULL DEFAULT '',
    review_root TEXT COLLATE "C",
    review_round BIGINT,
    review_id TEXT COLLATE "C",
    created_seq BIGINT NOT NULL DEFAULT 0
);

CREATE TABLE decision_card_sequence (
    singleton BIGINT PRIMARY KEY CHECK(singleton = 1),
    seq BIGINT NOT NULL
);

CREATE TABLE decision_card_appends (
    decision_id TEXT COLLATE "C" NOT NULL,
    request_id TEXT COLLATE "C" NOT NULL,
    session_id TEXT COLLATE "C" NOT NULL,
    created_at_ms BIGINT NOT NULL,
    append_seq BIGINT NOT NULL,
    evidence_json TEXT COLLATE "C" NOT NULL DEFAULT '[]',
    context_qa_json TEXT COLLATE "C" NOT NULL DEFAULT '[]',
    user_question TEXT COLLATE "C",
    PRIMARY KEY(decision_id, request_id),
    UNIQUE(decision_id, append_seq)
);

CREATE TABLE subagent_report_marks (
    child_session_id TEXT COLLATE "C" PRIMARY KEY,
    input_seq BIGINT NOT NULL DEFAULT 1,
    checked_seq BIGINT NOT NULL DEFAULT 0
);

CREATE TABLE session_failure_facts (
    session_id TEXT COLLATE "C" PRIMARY KEY,
    kind TEXT COLLATE "C" NOT NULL,
    text TEXT COLLATE "C" NOT NULL,
    words TEXT COLLATE "C"
);

CREATE TABLE ec2_host_replacements (
    target_name TEXT COLLATE "C" PRIMARY KEY,
    replacement_id TEXT COLLATE "C" NOT NULL,
    old_operation TEXT COLLATE "C" NOT NULL,
    old_instance_id TEXT COLLATE "C" NOT NULL,
    region TEXT COLLATE "C" NOT NULL,
    account TEXT COLLATE "C" NOT NULL,
    aws_profile TEXT COLLATE "C",
    completed_new_operation TEXT COLLATE "C",
    current_attempt_index BIGINT NOT NULL DEFAULT 0,
    current_attempt_operation TEXT COLLATE "C",
    current_attempt_disposition TEXT COLLATE "C",
    phase TEXT COLLATE "C" NOT NULL,
    started_at TEXT COLLATE "C" NOT NULL,
    updated_at TEXT COLLATE "C" NOT NULL,
    placements_json TEXT COLLATE "C" NOT NULL,
    sessions_to_resume_json TEXT COLLATE "C" NOT NULL,
    resumed_sessions_json TEXT COLLATE "C" NOT NULL,
    reap_timestamps_json TEXT COLLATE "C" NOT NULL,
    last_error TEXT COLLATE "C"
);

CREATE TABLE oracle_pool_rounds (
    owner_session_id TEXT COLLATE "C" NOT NULL,
    request_id TEXT COLLATE "C" NOT NULL,
    created_at_ms BIGINT NOT NULL,
    delivered_event_key TEXT COLLATE "C",
    PRIMARY KEY (owner_session_id, request_id)
);

CREATE TABLE oracle_pool_members (
    owner_session_id TEXT COLLATE "C" NOT NULL,
    request_id TEXT COLLATE "C" NOT NULL,
    ordinal BIGINT NOT NULL,
    choice_json TEXT COLLATE "C" NOT NULL,
    dispatch_key TEXT COLLATE "C" NOT NULL UNIQUE,
    child_session_id TEXT COLLATE "C",
    outcome_json TEXT COLLATE "C",
    row_seq BIGINT GENERATED BY DEFAULT AS IDENTITY,
    PRIMARY KEY (owner_session_id, request_id, ordinal)
);

CREATE TABLE materialized_accepted_commands (
    session_id TEXT COLLATE "C" NOT NULL,
    command_id TEXT COLLATE "C" NOT NULL CHECK(length(trim(command_id)) > 0),
    accepted_ordinal BIGINT NOT NULL CHECK(accepted_ordinal > 0),
    command_digest TEXT COLLATE "C" NOT NULL,
    terminal_ordinal BIGINT CHECK(terminal_ordinal IS NULL OR terminal_ordinal > 0),
    discarded BIGINT NOT NULL DEFAULT 0 CHECK(discarded IN (0, 1)),
    PRIMARY KEY(session_id, command_id)
);

CREATE TABLE session_keep_s3 (
    session_id TEXT COLLATE "C" PRIMARY KEY,
    bucket TEXT COLLATE "C" NOT NULL,
    prefix TEXT COLLATE "C" NOT NULL,
    region TEXT COLLATE "C" NOT NULL,
    account TEXT COLLATE "C" NOT NULL,
    aws_profile TEXT COLLATE "C",
    is_default_bucket BIGINT NOT NULL DEFAULT 0,
    manifest_json TEXT COLLATE "C" NOT NULL,
    updated_at_ms BIGINT NOT NULL
);

CREATE TABLE ec2_keep_s3_bucket_setup (
    bucket_key TEXT COLLATE "C" PRIMARY KEY,
    created_at_ms BIGINT NOT NULL
);

CREATE TABLE descendant_interrupts (
    child_id TEXT COLLATE "C" NOT NULL,
    turn_id TEXT COLLATE "C" NOT NULL,
    command_id TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY(child_id, turn_id, command_id)
);

CREATE TABLE session_work_complete (
    session_id TEXT COLLATE "C" PRIMARY KEY,
    state TEXT COLLATE "C" NOT NULL,
    episode_id TEXT COLLATE "C" NOT NULL,
    completed_ordinal BIGINT NOT NULL,
    completed_at_ms BIGINT NOT NULL,
    idle_since_ms BIGINT NOT NULL,
    armed_at_ms BIGINT NOT NULL,
    updated_at_ms BIGINT NOT NULL
);

CREATE TABLE review_runs (
    parent_session_id TEXT COLLATE "C" NOT NULL,
    review_id TEXT COLLATE "C" NOT NULL,
    root TEXT COLLATE "C" NOT NULL,
    chain_round BIGINT NOT NULL DEFAULT 0,
    base_commit TEXT COLLATE "C",
    head_commit TEXT COLLATE "C",
    previous_head TEXT COLLATE "C",
    current_tree TEXT COLLATE "C",
    stacked TEXT COLLATE "C",
    changed_files BIGINT NOT NULL DEFAULT 0,
    changed_lines BIGINT NOT NULL DEFAULT 0,
    verdict TEXT COLLATE "C" NOT NULL,
    complete BIGINT NOT NULL CHECK(complete IN (0, 1)),
    checkin_armed BIGINT NOT NULL DEFAULT 0 CHECK(checkin_armed IN (0, 1)),
    override_count BIGINT NOT NULL DEFAULT 0,
    overridden_at_ms BIGINT,
    finished_at_ms BIGINT NOT NULL,
    PRIMARY KEY (parent_session_id, review_id, root)
);

CREATE TABLE activity_read_frontier (
    id BIGINT PRIMARY KEY CHECK(id=1),
    revision BIGINT NOT NULL,
    read_through_seq BIGINT NOT NULL,
    high_water_seq BIGINT NOT NULL,
    evicted_through_seq BIGINT NOT NULL,
    decision_seq BIGINT NOT NULL DEFAULT 0
);

CREATE TABLE session_activity_cutoffs (
    session_id TEXT COLLATE "C" PRIMARY KEY,
    important_read_through_ordinal BIGINT NOT NULL,
    legacy_important_ordinal BIGINT NOT NULL DEFAULT 0
);

CREATE TABLE activity_feed_entries (
    seq BIGINT PRIMARY KEY,
    state TEXT COLLATE "C" NOT NULL,
    event_key TEXT COLLATE "C" NOT NULL UNIQUE,
    entry_json TEXT COLLATE "C" NOT NULL
);

CREATE TABLE internal_inference_usage (
    id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
    created_at_ms BIGINT NOT NULL,
    purpose TEXT COLLATE "C" NOT NULL,
    profile_id TEXT COLLATE "C" NOT NULL,
    model TEXT COLLATE "C" NOT NULL,
    session_id TEXT COLLATE "C",
    input_tokens BIGINT NOT NULL DEFAULT 0 CHECK(input_tokens >= 0),
    output_tokens BIGINT NOT NULL DEFAULT 0 CHECK(output_tokens >= 0),
    thought_tokens BIGINT NOT NULL DEFAULT 0 CHECK(thought_tokens >= 0),
    cached_read_tokens BIGINT NOT NULL DEFAULT 0 CHECK(cached_read_tokens >= 0),
    cached_write_tokens BIGINT NOT NULL DEFAULT 0 CHECK(cached_write_tokens >= 0),
    elapsed_ms BIGINT NOT NULL DEFAULT 0 CHECK(elapsed_ms >= 0)
);

CREATE TABLE history_meta (
    key TEXT COLLATE "C" PRIMARY KEY,
    value TEXT COLLATE "C" NOT NULL
);

CREATE TABLE history_sessions (
    session_id TEXT COLLATE "C" PRIMARY KEY,
    source TEXT COLLATE "C" NOT NULL,
    backfill_state TEXT COLLATE "C" NOT NULL DEFAULT 'complete',
    backfill_pos BIGINT NOT NULL DEFAULT 0,
    backfill_key TEXT COLLATE "C" NOT NULL DEFAULT '',
    tool TEXT COLLATE "C" NOT NULL,
    harness TEXT COLLATE "C" NOT NULL DEFAULT '',
    root_key TEXT COLLATE "C" NOT NULL DEFAULT '',
    source_key TEXT COLLATE "C" NOT NULL DEFAULT '',
    change_token TEXT COLLATE "C" NOT NULL DEFAULT '',
    source_mtime BIGINT NOT NULL DEFAULT 0,
    source_size BIGINT NOT NULL DEFAULT 0,
    profile TEXT COLLATE "C" NOT NULL DEFAULT '',
    target TEXT COLLATE "C" NOT NULL DEFAULT '',
    native_id TEXT COLLATE "C" NOT NULL DEFAULT '',
    clear_pos BIGINT NOT NULL DEFAULT 0,
    sort_at_ms BIGINT NOT NULL DEFAULT 0,
    started_at_ms BIGINT,
    ended_at_ms BIGINT,
    archived_at_ms BIGINT,
    project TEXT COLLATE "C" NOT NULL DEFAULT '',
    title TEXT COLLATE "C" NOT NULL DEFAULT ''
);

CREATE TABLE history_messages (
    id BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
    session_id TEXT COLLATE "C" NOT NULL,
    item_key TEXT COLLATE "C" NOT NULL,
    sort_pos BIGINT NOT NULL,
    role TEXT COLLATE "C" NOT NULL,
    created_at_ms BIGINT,
    text TEXT COLLATE "C" NOT NULL,
    UNIQUE(session_id, item_key)
);

CREATE TABLE history_actions (
    action_key TEXT COLLATE "C" PRIMARY KEY,
    session_id TEXT COLLATE "C" NOT NULL,
    message_id BIGINT NOT NULL,
    stable_id TEXT COLLATE "C" NOT NULL DEFAULT '',
    tool_name TEXT COLLATE "C" NOT NULL,
    status TEXT COLLATE "C" NOT NULL,
    is_error BIGINT NOT NULL DEFAULT 0,
    exit_code BIGINT,
    signal TEXT COLLATE "C" NOT NULL DEFAULT '',
    duration_ms BIGINT,
    started_at_ms BIGINT,
    command_preview TEXT COLLATE "C" NOT NULL DEFAULT '',
    error_snippet TEXT COLLATE "C" NOT NULL DEFAULT '',
    params_json TEXT COLLATE "C"
);

CREATE TABLE history_native_ownership (
    harness TEXT COLLATE "C" NOT NULL,
    native_id TEXT COLLATE "C" NOT NULL,
    session_id TEXT COLLATE "C" NOT NULL,
    PRIMARY KEY (harness, native_id)
);

CREATE TABLE activity_native_arrivals (
    seq BIGINT PRIMARY KEY DEFAULT mj_next_sequence('activity_native_arrivals'),
    owner TEXT COLLATE "C" NOT NULL,
    source TEXT COLLATE "C" NOT NULL,
    generation BIGINT NOT NULL,
    request TEXT COLLATE "C" NOT NULL,
    raised BIGINT,
    message TEXT COLLATE "C"
);

-- Added after every table exists, because some refer to each other. They can
-- be deferred so that the importer may load tables in any order.
ALTER TABLE session_mounts ADD CONSTRAINT session_mounts_session_id_fkey FOREIGN KEY (session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE session_checkpoints ADD CONSTRAINT session_checkpoints_session_id_fkey FOREIGN KEY (session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE materialized_sessions ADD CONSTRAINT materialized_sessions_session_id_fkey FOREIGN KEY (session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE materialized_transcript_items ADD CONSTRAINT materialized_transcript_items_session_id_fkey FOREIGN KEY (session_id) REFERENCES materialized_sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE materialized_queued_prompts ADD CONSTRAINT materialized_queued_prompts_session_id_fkey FOREIGN KEY (session_id) REFERENCES materialized_sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE api_config_results ADD CONSTRAINT api_config_results_session_id_fkey FOREIGN KEY (session_id) REFERENCES materialized_sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE client_read_frontiers ADD CONSTRAINT client_read_frontiers_workspace_id_fkey FOREIGN KEY (workspace_id) REFERENCES workspaces (workspace_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE client_read_frontiers ADD CONSTRAINT client_read_frontiers_session_id_fkey FOREIGN KEY (session_id) REFERENCES session_contexts (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE client_session_state ADD CONSTRAINT client_session_state_workspace_id_fkey FOREIGN KEY (workspace_id) REFERENCES workspaces (workspace_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE client_session_state ADD CONSTRAINT client_session_state_session_id_fkey FOREIGN KEY (session_id) REFERENCES session_contexts (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE turn_review_state ADD CONSTRAINT turn_review_state_session_id_fkey FOREIGN KEY (session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE workspace_pane_sizes ADD CONSTRAINT workspace_pane_sizes_workspace_id_fkey FOREIGN KEY (workspace_id) REFERENCES workspaces (workspace_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE session_moves ADD CONSTRAINT session_moves_session_id_fkey FOREIGN KEY (session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE session_moves ADD CONSTRAINT session_moves_source_environment_id_fkey FOREIGN KEY (source_environment_id) REFERENCES environments (environment_id) ON DELETE SET NULL DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE api_idempotency ADD CONSTRAINT api_idempotency_session_id_fkey FOREIGN KEY (session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE subagent_sessions ADD CONSTRAINT subagent_sessions_child_session_id_fkey FOREIGN KEY (child_session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE subagent_sessions ADD CONSTRAINT subagent_sessions_parent_session_id_fkey FOREIGN KEY (parent_session_id) REFERENCES sessions (session_id) DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE api_events ADD CONSTRAINT api_events_session_id_fkey FOREIGN KEY (session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE api_session_activity ADD CONSTRAINT api_session_activity_session_id_fkey FOREIGN KEY (session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE session_mount_access ADD CONSTRAINT session_mount_access_session_id_fkey FOREIGN KEY (session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE workspace_layouts ADD CONSTRAINT workspace_layouts_workspace_id_fkey FOREIGN KEY (workspace_id) REFERENCES workspaces (workspace_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE native_agents ADD CONSTRAINT native_agents_owner_fkey FOREIGN KEY (owner) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE native_agent_transcript ADD CONSTRAINT native_agent_transcript_owner_child_staging_fkey FOREIGN KEY (owner, child, staging) REFERENCES native_agents (owner, child, staging) ON DELETE CASCADE ON UPDATE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE native_agent_replay ADD CONSTRAINT native_agent_replay_owner_fkey FOREIGN KEY (owner) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE stopped_subagents ADD CONSTRAINT stopped_subagents_parent_session_id_fkey FOREIGN KEY (parent_session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE checkpoint_operations ADD CONSTRAINT checkpoint_operations_session_id_fkey FOREIGN KEY (session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE worker_restart_intents ADD CONSTRAINT worker_restart_intents_session_id_fkey FOREIGN KEY (session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE retained_move_sources ADD CONSTRAINT retained_move_sources_environment_id_fkey FOREIGN KEY (environment_id) REFERENCES environments (environment_id) ON DELETE SET NULL DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE session_turn_usage ADD CONSTRAINT session_turn_usage_session_id_fkey FOREIGN KEY (session_id) REFERENCES session_contexts (session_id) DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE session_provider_cost ADD CONSTRAINT session_provider_cost_session_id_fkey FOREIGN KEY (session_id) REFERENCES session_contexts (session_id) DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE subagent_accounting ADD CONSTRAINT subagent_accounting_child_session_id_fkey FOREIGN KEY (child_session_id) REFERENCES session_contexts (session_id) DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE subagent_accounting ADD CONSTRAINT subagent_accounting_parent_session_id_fkey FOREIGN KEY (parent_session_id) REFERENCES session_contexts (session_id) DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE session_turn_selections ADD CONSTRAINT session_turn_selections_session_id_fkey FOREIGN KEY (session_id) REFERENCES session_contexts (session_id) DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE project_aliases ADD CONSTRAINT project_aliases_canonical_id_fkey FOREIGN KEY (canonical_id) REFERENCES project_catalog (bundle_id) DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE project_session_aliases ADD CONSTRAINT project_session_aliases_session_id_fkey FOREIGN KEY (session_id) REFERENCES session_contexts (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE project_discovery_failures ADD CONSTRAINT project_discovery_failures_sequence_fkey FOREIGN KEY (sequence) REFERENCES project_discovery_changes (sequence) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE prompt_history ADD CONSTRAINT prompt_history_session_id_fkey FOREIGN KEY (session_id) REFERENCES session_contexts (session_id) DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE session_restart_intents ADD CONSTRAINT session_restart_intents_session_id_fkey FOREIGN KEY (session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE mailbox_reset_frontiers ADD CONSTRAINT mailbox_reset_frontiers_session_id_fkey FOREIGN KEY (session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE operator_away_workers ADD CONSTRAINT operator_away_workers_session_id_fkey FOREIGN KEY (session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE operator_away_requests ADD CONSTRAINT operator_away_requests_session_id_fkey FOREIGN KEY (session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE environments ADD CONSTRAINT environments_target_lease_id_fkey FOREIGN KEY (target_lease_id) REFERENCES environment_workers (lease_id) ON DELETE SET NULL DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE environment_bindings ADD CONSTRAINT environment_bindings_session_id_fkey FOREIGN KEY (session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE environment_bindings ADD CONSTRAINT environment_bindings_environment_id_fkey FOREIGN KEY (environment_id) REFERENCES environments (environment_id) DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE environment_reports ADD CONSTRAINT environment_reports_environment_id_fkey FOREIGN KEY (environment_id) REFERENCES environments (environment_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE detached_drafts ADD CONSTRAINT detached_drafts_workspace_id_fkey FOREIGN KEY (workspace_id) REFERENCES workspaces (workspace_id) DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE detached_drafts ADD CONSTRAINT detached_drafts_session_id_fkey FOREIGN KEY (session_id) REFERENCES session_contexts (session_id) DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE sessions ADD CONSTRAINT sessions_session_id_fkey FOREIGN KEY (session_id) REFERENCES session_contexts (session_id) DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE push_deliveries ADD CONSTRAINT push_deliveries_endpoint_fkey FOREIGN KEY (endpoint) REFERENCES push_devices (endpoint) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE session_create_intents ADD CONSTRAINT session_create_intents_session_id_fkey FOREIGN KEY (session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE push_entry_deliveries ADD CONSTRAINT push_entry_deliveries_endpoint_fkey FOREIGN KEY (endpoint) REFERENCES push_devices (endpoint) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE push_entry_deliveries ADD CONSTRAINT push_entry_deliveries_identity_fkey FOREIGN KEY (identity) REFERENCES push_entries (identity) DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE alert_events ADD CONSTRAINT alert_events_identity_fkey FOREIGN KEY (identity) REFERENCES push_entries (identity) DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE pending_retired_logins ADD CONSTRAINT pending_retired_logins_session_id_fkey FOREIGN KEY (session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE session_targets ADD CONSTRAINT session_targets_session_id_fkey FOREIGN KEY (session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE environment_workers ADD CONSTRAINT environment_workers_environment_id_fkey FOREIGN KEY (environment_id) REFERENCES environments (environment_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE session_memory_keys ADD CONSTRAINT session_memory_keys_session_id_fkey FOREIGN KEY (session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE github_watch_tool_cursors ADD CONSTRAINT github_watch_tool_cursors_session_id_fkey FOREIGN KEY (session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE mailbox_delivery_state ADD CONSTRAINT mailbox_delivery_state_session_id_fkey FOREIGN KEY (session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE subagent_turn_handbacks ADD CONSTRAINT subagent_turn_handbacks_session_id_fkey FOREIGN KEY (session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE session_mirrors ADD CONSTRAINT session_mirrors_session_id_fkey FOREIGN KEY (session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE session_mirror_seals ADD CONSTRAINT session_mirror_seals_session_id_fkey FOREIGN KEY (session_id) REFERENCES session_mirrors (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE session_suspend_generations ADD CONSTRAINT session_suspend_generations_session_id_fkey FOREIGN KEY (session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE session_steering ADD CONSTRAINT session_steering_session_id_fkey FOREIGN KEY (session_id) REFERENCES materialized_sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE session_notices ADD CONSTRAINT session_notices_session_id_fkey FOREIGN KEY (session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE mailbox_delivery_attempts ADD CONSTRAINT mailbox_delivery_attempts_event_key_fkey FOREIGN KEY (event_key) REFERENCES mailbox_outbox (event_key) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE session_native_conversations ADD CONSTRAINT session_native_conversations_session_id_fkey FOREIGN KEY (session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE decision_cards ADD CONSTRAINT decision_cards_session_id_fkey FOREIGN KEY (session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE decision_card_appends ADD CONSTRAINT decision_card_appends_decision_id_fkey FOREIGN KEY (decision_id) REFERENCES decision_cards (decision_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE decision_card_appends ADD CONSTRAINT decision_card_appends_session_id_fkey FOREIGN KEY (session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE subagent_report_marks ADD CONSTRAINT subagent_report_marks_child_session_id_fkey FOREIGN KEY (child_session_id) REFERENCES subagent_sessions (child_session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE session_failure_facts ADD CONSTRAINT session_failure_facts_session_id_fkey FOREIGN KEY (session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE oracle_pool_rounds ADD CONSTRAINT oracle_pool_rounds_owner_session_id_fkey FOREIGN KEY (owner_session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE oracle_pool_members ADD CONSTRAINT oracle_pool_members_owner_session_id_request_id_fkey FOREIGN KEY (owner_session_id, request_id) REFERENCES oracle_pool_rounds (owner_session_id, request_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE materialized_accepted_commands ADD CONSTRAINT materialized_accepted_commands_session_id_fkey FOREIGN KEY (session_id) REFERENCES materialized_sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE session_keep_s3 ADD CONSTRAINT session_keep_s3_session_id_fkey FOREIGN KEY (session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE descendant_interrupts ADD CONSTRAINT descendant_interrupts_child_id_fkey FOREIGN KEY (child_id) REFERENCES subagent_sessions (child_session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE session_work_complete ADD CONSTRAINT session_work_complete_session_id_fkey FOREIGN KEY (session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE review_runs ADD CONSTRAINT review_runs_parent_session_id_fkey FOREIGN KEY (parent_session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE session_activity_cutoffs ADD CONSTRAINT session_activity_cutoffs_session_id_fkey FOREIGN KEY (session_id) REFERENCES sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE history_messages ADD CONSTRAINT history_messages_session_id_fkey FOREIGN KEY (session_id) REFERENCES history_sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE history_actions ADD CONSTRAINT history_actions_session_id_fkey FOREIGN KEY (session_id) REFERENCES history_sessions (session_id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;
ALTER TABLE history_actions ADD CONSTRAINT history_actions_message_id_fkey FOREIGN KEY (message_id) REFERENCES history_messages (id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE;

CREATE INDEX session_contexts_bundle ON session_contexts(bundle_id, session_id);
CREATE INDEX materialized_transcript_position ON materialized_transcript_items(session_id, position, stable_id);
CREATE INDEX session_contexts_workspace ON session_contexts(workspace_id, session_id);
CREATE INDEX client_session_state_age ON client_session_state(updated_at);
CREATE INDEX subagent_sessions_parent ON subagent_sessions(parent_session_id, child_session_id);
CREATE INDEX api_events_session ON api_events(session_id, seq);
CREATE INDEX host_snapshot_cache_host_sha256 ON host_snapshot_cache(host, sha256);
CREATE INDEX host_snapshot_cache_session ON host_snapshot_cache(session_id);
CREATE INDEX host_snapshot_cache_written_at ON host_snapshot_cache(written_at);
CREATE INDEX idx_role_assignment_changes_time ON role_assignment_changes (changed_at_ms);
CREATE INDEX idx_guardian_reviews_harness ON guardian_reviews(harness);
CREATE INDEX idx_guardian_reviews_created ON guardian_reviews(created_at_ms);
CREATE INDEX native_agent_transcript_position ON native_agent_transcript(owner, child, staging, position);
CREATE INDEX startup_steps_group_sequence ON startup_steps(group_id, sequence) WHERE group_id IS NOT NULL;
CREATE INDEX startup_steps_pending ON startup_steps(session_id, sequence) WHERE phase IN ('pending', 'delivering', 'accepted', 'cancelling', 'rejecting');
CREATE INDEX delegation_effects_receipt_cleanup ON delegation_effects(parent_session_id, request_id) WHERE receipt_pending = 1;
CREATE INDEX session_turn_usage_order ON session_turn_usage(session_id, completed_ordinal);
CREATE INDEX subagent_accounting_parent ON subagent_accounting(parent_session_id);
CREATE INDEX prompt_history_session_recent ON prompt_history(session_id, history_id DESC);
CREATE INDEX prompt_history_recent ON prompt_history(history_id DESC);
CREATE INDEX quota_history_profile_time ON quota_history(profile_id, sampled_at_epoch_seconds, id);
CREATE UNIQUE INDEX prompt_history_command ON prompt_history(session_id, command_id) WHERE command_id IS NOT NULL;
CREATE INDEX mailbox_outbox_target ON mailbox_outbox(target_session_id);
CREATE INDEX detached_drafts_workspace_recent ON detached_drafts(workspace_id, saved_at DESC);
CREATE UNIQUE INDEX detached_drafts_terminal_revision ON detached_drafts(source, session_id) WHERE revision IS NOT NULL;
CREATE INDEX session_turn_usage_completed_time ON session_turn_usage(((mj_json(body) ->> 'completed_at_ms')::bigint), session_id);
CREATE INDEX materialized_sessions_active_usage ON materialized_sessions(((mj_json(active_turn_json) ->> 'started_at_ms')::bigint), session_id, (mj_json(active_turn_json) ->> 'command_id')) WHERE active_turn_json IS NOT NULL;
CREATE INDEX review_reports_finished ON review_reports(parent_session_id, finished_at_ms DESC NULLS LAST);
CREATE INDEX push_visible_entries ON push_entries(identity) WHERE visible=1;
CREATE INDEX push_queued_entry_deliveries ON push_entry_deliveries(endpoint, identity) WHERE accepted=0;
CREATE INDEX push_entry_flights ON push_entry_deliveries(endpoint, flight_session) WHERE accepted=3;
CREATE INDEX alert_events_destination ON alert_events(destination);
CREATE INDEX push_entries_session ON push_entries(session);
CREATE INDEX api_idempotency_session ON api_idempotency(session_id);
CREATE INDEX environments_owner ON environments(owner_session_id, phase);
CREATE INDEX environments_target_lease ON environments(target_lease_id) WHERE target_lease_id IS NOT NULL;
CREATE INDEX environment_bindings_environment ON environment_bindings(environment_id);
CREATE INDEX retained_move_sources_environment ON retained_move_sources(environment_id) WHERE environment_id IS NOT NULL;
CREATE INDEX session_moves_source_environment ON session_moves(source_environment_id) WHERE source_environment_id IS NOT NULL;
CREATE INDEX mailbox_outbox_subagent_messages ON mailbox_outbox(target_session_id) WHERE event_key LIKE 'subagent-message-%';
CREATE INDEX mailbox_outbox_pending_target ON mailbox_outbox(target_session_id, created_at, event_key) WHERE accepted_at IS NULL;
CREATE INDEX materialized_sessions_pending_elicitations ON materialized_sessions(session_id) WHERE pending_elicitations_json != '[]';
CREATE INDEX materialized_transcript_update_ordinal ON materialized_transcript_items (session_id, update_ordinal, position, stable_id);
CREATE INDEX materialized_transcript_unsettled ON materialized_transcript_items (session_id, position, stable_id) WHERE settled = 0;
CREATE INDEX environment_worker_identity ON environment_workers(worker_session_id);
CREATE INDEX environment_workers_environment ON environment_workers(environment_id, worker_session_id, lease_id);
CREATE INDEX github_watch_subscriptions_session ON github_watch_subscriptions(session_id);
CREATE INDEX github_watch_self_actions_item ON github_watch_self_actions(owner, repo, number);
CREATE INDEX github_watch_self_actions_session ON github_watch_self_actions(session_id);
CREATE INDEX session_notices_session ON session_notices(session_id, created_at_ms);
CREATE INDEX mailbox_delivery_attempts_uncertain ON mailbox_delivery_attempts(uncertain_reason) WHERE uncertain_reason IS NOT NULL;
CREATE INDEX session_native_conversations_released_seq ON session_native_conversations(released_seq);
CREATE INDEX github_query_subscriptions_session ON github_query_subscriptions(session_id);
CREATE INDEX github_query_subscriptions_repo ON github_query_subscriptions(owner, repo);
CREATE INDEX idx_decision_cards_open_session ON decision_cards(session_id, created_at_ms DESC) WHERE status = 'open';
CREATE INDEX idx_decision_cards_change_seq ON decision_cards(change_seq);
CREATE INDEX idx_decision_cards_session ON decision_cards(session_id);
CREATE INDEX idx_decision_card_appends_session ON decision_card_appends(session_id);
CREATE UNIQUE INDEX idx_decision_cards_open_review_gate ON decision_cards(session_id, review_root, review_round) WHERE status = 'open' AND kind = 'review_checkin';
CREATE INDEX subagent_report_marks_unchecked ON subagent_report_marks(child_session_id) WHERE input_seq <> checked_seq;
CREATE UNIQUE INDEX oracle_pool_rounds_open ON oracle_pool_rounds(owner_session_id) WHERE delivered_event_key IS NULL;
CREATE INDEX startup_steps_session_sequence ON startup_steps(session_id, sequence, group_id, phase);
CREATE INDEX review_runs_finished_at_ms ON review_runs(finished_at_ms);
CREATE INDEX internal_inference_usage_created ON internal_inference_usage(created_at_ms);
CREATE INDEX internal_inference_usage_session ON internal_inference_usage(session_id, profile_id, purpose);
CREATE INDEX idx_history_sessions_sort ON history_sessions(sort_at_ms DESC, session_id DESC);
CREATE INDEX idx_history_sessions_project ON history_sessions(project, started_at_ms DESC NULLS LAST, session_id DESC);
CREATE INDEX idx_history_sessions_native ON history_sessions(harness, native_id) WHERE native_id <> '';
CREATE INDEX idx_history_sessions_source ON history_sessions(source, root_key, source_key) WHERE source_key <> '';
CREATE INDEX idx_history_messages_order ON history_messages(session_id, sort_pos, item_key);
CREATE INDEX idx_history_messages_role_order ON history_messages(session_id, role, sort_pos, item_key);
CREATE INDEX idx_history_actions_session ON history_actions(session_id, started_at_ms DESC NULLS LAST, action_key DESC);
CREATE UNIQUE INDEX idx_history_actions_message ON history_actions(message_id);
CREATE INDEX idx_history_actions_started ON history_actions(started_at_ms DESC NULLS LAST, action_key DESC);
CREATE INDEX idx_history_actions_tool ON history_actions(tool_name, started_at_ms DESC NULLS LAST, action_key DESC);
CREATE INDEX idx_decision_created_seq ON decision_cards(created_seq);

-- --- Search ---

-- A prompt matches when its folded text contains the folded query. The
-- daemon folds both (one owner, whatever the server's locale does with case).
ALTER TABLE prompt_history ADD COLUMN folded_text TEXT COLLATE "C" NOT NULL;
CREATE INDEX prompt_history_folded_text ON prompt_history USING gin (folded_text {{trgm}}.gin_trgm_ops);

-- A message's words, in chunks: one tsvector holds at most 1 MB and tells
-- positions apart only up to 16383, and a long message exceeds both. The
-- daemon splits and stems the text (history_words.go) and writes these rows
-- with it.
CREATE TABLE history_message_words (
    message_id BIGINT NOT NULL REFERENCES history_messages(id) ON DELETE CASCADE DEFERRABLE INITIALLY IMMEDIATE,
    chunk BIGINT NOT NULL CHECK(chunk >= 0),
    words TSVECTOR NOT NULL,
    PRIMARY KEY(message_id, chunk)
);
CREATE INDEX history_message_words_words ON history_message_words USING gin (words);

-- --- Rows every store has ---

INSERT INTO workspaces(workspace_id, name, name_key, created_at, last_opened_at)
SELECT 'default', 'default', 'default', at, at
FROM (SELECT to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS.MS"Z"') AS at);
INSERT INTO project_discovery_progress(singleton) VALUES (1);
INSERT INTO operator_away(singleton, away, revision) VALUES (1, 0, 0);
INSERT INTO decision_card_sequence(singleton, seq) VALUES (1, 0);
INSERT INTO activity_read_frontier(id, revision, read_through_seq, high_water_seq, evicted_through_seq)
VALUES (1, 1, 0, 0, 0);

-- --- Triggers: what must hold whichever code writes the row ---

CREATE FUNCTION mj_require_workspace() RETURNS trigger
LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM workspaces WHERE workspace_id = NEW.workspace_id) THEN
        RAISE EXCEPTION 'unknown workspace' USING ERRCODE = 'foreign_key_violation';
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER session_contexts_workspace BEFORE INSERT OR UPDATE OF workspace_id ON session_contexts
    FOR EACH ROW EXECUTE FUNCTION mj_require_workspace();

-- Prompt history holds what a person typed into a top-level session.
CREATE FUNCTION mj_skip_child_prompt() RETURNS trigger
LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM sessions WHERE session_id = NEW.session_id)
        OR EXISTS (SELECT 1 FROM subagent_sessions WHERE child_session_id = NEW.session_id) THEN
        RETURN NULL;
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER prompt_history_top_level_only BEFORE INSERT ON prompt_history
    FOR EACH ROW EXECUTE FUNCTION mj_skip_child_prompt();

-- Rows addressed to a session that is gone are dropped, not stored.
CREATE FUNCTION mj_skip_gone_session() RETURNS trigger
LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
DECLARE
    target TEXT;
BEGIN
    IF TG_TABLE_NAME = 'mailbox_outbox' THEN
        target := NEW.target_session_id;
    ELSE
        target := NEW.session_id;
    END IF;
    IF NOT EXISTS (SELECT 1 FROM sessions
                   WHERE session_id = target AND state <> 'destroyed-with-data-loss') THEN
        RETURN NULL;
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER mailbox_outbox_live_target BEFORE INSERT ON mailbox_outbox
    FOR EACH ROW EXECUTE FUNCTION mj_skip_gone_session();
CREATE TRIGGER github_watch_subscriptions_live_session BEFORE INSERT ON github_watch_subscriptions
    FOR EACH ROW EXECUTE FUNCTION mj_skip_gone_session();
CREATE TRIGGER github_watch_self_actions_live_session BEFORE INSERT ON github_watch_self_actions
    FOR EACH ROW EXECUTE FUNCTION mj_skip_gone_session();

-- A reclaimed environment is kept only while something still refers to it.
CREATE FUNCTION mj_drop_unbound_environment() RETURNS trigger
LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
BEGIN
    DELETE FROM environments e
        WHERE e.environment_id = OLD.environment_id AND e.phase = 'reclaimed'
          AND NOT EXISTS (SELECT 1 FROM environment_bindings b WHERE b.environment_id = OLD.environment_id)
          AND NOT EXISTS (SELECT 1 FROM sessions s WHERE s.session_id = e.owner_session_id);
    RETURN NULL;
END $$;
CREATE TRIGGER reclaimed_environment_binding_deleted AFTER DELETE ON environment_bindings
    FOR EACH ROW EXECUTE FUNCTION mj_drop_unbound_environment();

-- What a session leaves behind that no foreign key removes, when its row is
-- deleted and when it is destroyed but its row stays.
CREATE FUNCTION mj_drop_session_rows() RETURNS trigger
LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
BEGIN
    DELETE FROM mailbox_outbox WHERE target_session_id = OLD.session_id;
    DELETE FROM github_watch_subscriptions WHERE session_id = OLD.session_id;
    DELETE FROM github_watch_self_actions WHERE session_id = OLD.session_id;
    DELETE FROM github_watch_tool_cursors WHERE session_id = OLD.session_id;
    DELETE FROM github_watch_items i WHERE NOT EXISTS (
        SELECT 1 FROM github_watch_subscriptions s
        WHERE s.owner = i.owner AND s.repo = i.repo AND s.number = i.number);
    DELETE FROM github_query_subscriptions WHERE session_id = OLD.session_id;
    DELETE FROM github_query_cancellations WHERE session_id = OLD.session_id;
    DELETE FROM github_query_requests WHERE session_id = OLD.session_id;
    DELETE FROM decision_card_appends WHERE session_id = OLD.session_id;
    DELETE FROM decision_cards WHERE session_id = OLD.session_id;
    IF TG_OP = 'DELETE' THEN
        DELETE FROM startup_steps WHERE session_id = OLD.session_id AND group_id IS NULL
            AND jsonb_typeof(mj_json(step_json) #> '{Prompt,prompt}') = 'array';
        DELETE FROM prompt_history WHERE session_id = OLD.session_id;
        DELETE FROM environments e WHERE e.owner_session_id = OLD.session_id AND e.phase = 'reclaimed'
            AND NOT EXISTS (SELECT 1 FROM environment_bindings b WHERE b.environment_id = e.environment_id);
        DELETE FROM review_reports WHERE parent_session_id = OLD.session_id;
        DELETE FROM alert_events WHERE destination = OLD.session_id
            OR identity IN (SELECT identity FROM push_entries WHERE session = OLD.session_id);
    END IF;
    RETURN NULL;
END $$;
CREATE TRIGGER session_rows_deleted AFTER DELETE ON sessions
    FOR EACH ROW EXECUTE FUNCTION mj_drop_session_rows();
CREATE TRIGGER session_rows_destroyed AFTER UPDATE OF state ON sessions
    FOR EACH ROW WHEN (NEW.state = 'destroyed-with-data-loss') EXECUTE FUNCTION mj_drop_session_rows();

-- A dismissed failure is dismissed only until the next one.
CREATE FUNCTION mj_clear_dismissed_failure() RETURNS trigger
LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
BEGIN
    NEW.dismissed_failure_json := NULL;
    NEW.failure_generation := NEW.failure_generation + 1;
    RETURN NEW;
END $$;
CREATE TRIGGER clear_dismissed_failure BEFORE UPDATE OF state, last_error ON sessions
    FOR EACH ROW WHEN (NEW.state IS DISTINCT FROM OLD.state OR NEW.last_error IS DISTINCT FROM OLD.last_error)
    EXECUTE FUNCTION mj_clear_dismissed_failure();

CREATE FUNCTION mj_clear_parked_host_loss() RETURNS trigger
LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
BEGIN
    UPDATE subagent_sessions SET parked_host_loss_suppressed = 0
        WHERE child_session_id = NEW.session_id AND parked_host_loss_suppressed <> 0;
    RETURN NULL;
END $$;
CREATE TRIGGER clear_parked_host_loss_suppression AFTER UPDATE OF state ON sessions
    FOR EACH ROW WHEN (NEW.state <> 'lost') EXECUTE FUNCTION mj_clear_parked_host_loss();

-- A close that was asked of one move does not carry over to the next.
CREATE FUNCTION mj_invalidate_move_close_intent() RETURNS trigger
LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
BEGIN
    IF NEW.operation_id IS DISTINCT FROM OLD.operation_id
        OR mj_json(NEW.operation_json) ->> 'cancellation_requested' IN ('false', '0') THEN
        NEW.close_requested_operation_id := NULL;
    END IF;
    RETURN NEW;
END $$;
CREATE TRIGGER invalidate_move_close_intent BEFORE UPDATE OF operation_id, operation_json ON session_moves
    FOR EACH ROW WHEN (NEW.close_requested_operation_id IS NOT NULL)
    EXECUTE FUNCTION mj_invalidate_move_close_intent();

CREATE FUNCTION mj_subagent_registered() RETURNS trigger
LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
BEGIN
    UPDATE subagent_accounting SET kind = COALESCE(mj_json(NEW.record_json) ->> 'kind', 'worker')
        WHERE child_session_id = NEW.child_session_id;
    IF TG_OP = 'INSERT' THEN
        DELETE FROM prompt_history WHERE session_id = NEW.child_session_id;
        INSERT INTO subagent_report_marks(child_session_id) VALUES (NEW.child_session_id)
            ON CONFLICT DO NOTHING;
    END IF;
    RETURN NULL;
END $$;
CREATE TRIGGER subagent_registered AFTER INSERT OR UPDATE OF record_json ON subagent_sessions
    FOR EACH ROW EXECUTE FUNCTION mj_subagent_registered();

-- Project discovery reads the directories sessions were given, in order.
CREATE FUNCTION mj_record_project_directory() RETURNS trigger
LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
BEGIN
    INSERT INTO project_discovery_changes(session_id, directory, managed_worktree, target_template_id)
        VALUES (NEW.session_id, NEW.project_directory, NEW.managed_worktree, NEW.target_template_id);
    RETURN NULL;
END $$;
CREATE TRIGGER project_discovery_insert AFTER INSERT ON sessions
    FOR EACH ROW WHEN (NEW.project_directory IS NOT NULL OR NEW.managed_worktree IS NOT NULL)
    EXECUTE FUNCTION mj_record_project_directory();
CREATE TRIGGER project_discovery_update
    AFTER UPDATE OF project_directory, managed_worktree, target_template_id ON sessions
    FOR EACH ROW WHEN ((NEW.project_directory IS NOT NULL OR NEW.managed_worktree IS NOT NULL)
        AND (NEW.project_directory IS DISTINCT FROM OLD.project_directory
             OR NEW.managed_worktree IS DISTINCT FROM OLD.managed_worktree
             OR NEW.target_template_id IS DISTINCT FROM OLD.target_template_id))
    EXECUTE FUNCTION mj_record_project_directory();

-- The native conversations a session has left, latest last.
CREATE FUNCTION mj_log_replaced_native_conversation() RETURNS trigger
LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
BEGIN
    INSERT INTO session_native_conversations AS c (session_id, harness_kind, native_session_id, released_seq)
        VALUES (OLD.session_id, OLD.harness_kind, OLD.native_session_id,
                (SELECT COALESCE(max(released_seq), 0) + 1 FROM session_native_conversations))
        ON CONFLICT (session_id, harness_kind, native_session_id)
        DO UPDATE SET released_seq = EXCLUDED.released_seq;
    RETURN NULL;
END $$;
CREATE TRIGGER sessions_log_replaced_native_conversation AFTER UPDATE OF native_session_id, harness_kind ON sessions
    FOR EACH ROW WHEN (OLD.native_session_id IS NOT NULL
        AND (OLD.native_session_id IS DISTINCT FROM NEW.native_session_id
             OR OLD.harness_kind IS DISTINCT FROM NEW.harness_kind))
    EXECUTE FUNCTION mj_log_replaced_native_conversation();

-- input_seq counts the changes to everything a child's report is computed
-- from. The trigger's argument names the column holding the child.
CREATE FUNCTION mj_mark_report_input() RETURNS trigger
LANGUAGE plpgsql SET search_path FROM CURRENT AS $$
DECLARE
    before_id TEXT;
    after_id TEXT;
BEGIN
    IF TG_ARGV[0] = 'session_id' THEN
        IF TG_OP <> 'INSERT' THEN before_id := OLD.session_id; END IF;
        IF TG_OP <> 'DELETE' THEN after_id := NEW.session_id; END IF;
    ELSIF TG_ARGV[0] = 'target_session_id' THEN
        IF TG_OP <> 'INSERT' THEN before_id := OLD.target_session_id; END IF;
        IF TG_OP <> 'DELETE' THEN after_id := NEW.target_session_id; END IF;
    ELSE
        IF TG_OP <> 'INSERT' THEN before_id := OLD.child_session_id; END IF;
        IF TG_OP <> 'DELETE' THEN after_id := NEW.child_session_id; END IF;
    END IF;
    UPDATE subagent_report_marks SET input_seq = input_seq + 1
        WHERE child_session_id IN (before_id, after_id);
    RETURN NULL;
END $$;
CREATE TRIGGER subagent_report_marks_input AFTER UPDATE OF record_json, parent_session_id ON subagent_sessions
    FOR EACH ROW EXECUTE FUNCTION mj_mark_report_input('child_session_id');
CREATE TRIGGER subagent_report_marks_input AFTER UPDATE ON sessions
    FOR EACH ROW EXECUTE FUNCTION mj_mark_report_input('session_id');
CREATE TRIGGER subagent_report_marks_input AFTER INSERT OR UPDATE OR DELETE ON materialized_sessions
    FOR EACH ROW EXECUTE FUNCTION mj_mark_report_input('session_id');
CREATE TRIGGER subagent_report_marks_input AFTER INSERT OR UPDATE OR DELETE ON materialized_queued_prompts
    FOR EACH ROW EXECUTE FUNCTION mj_mark_report_input('session_id');
CREATE TRIGGER subagent_report_marks_input AFTER INSERT OR UPDATE OR DELETE ON session_turn_usage
    FOR EACH ROW EXECUTE FUNCTION mj_mark_report_input('session_id');
CREATE TRIGGER subagent_report_marks_input AFTER INSERT OR UPDATE OR DELETE ON subagent_handbacks
    FOR EACH ROW EXECUTE FUNCTION mj_mark_report_input('child_session_id');
CREATE TRIGGER subagent_report_marks_input AFTER INSERT OR UPDATE OR DELETE ON subagent_turn_handbacks
    FOR EACH ROW EXECUTE FUNCTION mj_mark_report_input('session_id');
CREATE TRIGGER subagent_report_marks_input AFTER INSERT OR UPDATE OR DELETE ON mailbox_outbox
    FOR EACH ROW EXECUTE FUNCTION mj_mark_report_input('target_session_id');
CREATE TRIGGER subagent_report_marks_input AFTER INSERT OR UPDATE OR DELETE ON mailbox_delivery_state
    FOR EACH ROW EXECUTE FUNCTION mj_mark_report_input('session_id');
CREATE TRIGGER subagent_report_marks_input AFTER INSERT OR UPDATE OR DELETE ON startup_steps
    FOR EACH ROW EXECUTE FUNCTION mj_mark_report_input('session_id');

-- --- Change capture ---

-- While the session setting mj.capture is on, the records a transaction
-- changes are collected in the connection's temporary table mj_changed, where
-- the writer reads them before it commits. The first argument is the kind of
-- record, the second the column holding its key.
CREATE FUNCTION mj_capture_change() RETURNS trigger
LANGUAGE plpgsql AS $$
DECLARE
    keys TEXT[] := '{}';
BEGIN
    IF TG_OP <> 'INSERT' THEN
        CASE TG_ARGV[1]
            WHEN 'session_id' THEN keys := keys || OLD.session_id::text;
            WHEN 'owner_session_id' THEN keys := keys || OLD.owner_session_id::text;
            WHEN 'child_session_id' THEN keys := keys || OLD.child_session_id::text;
            WHEN 'profile_id' THEN keys := keys || OLD.profile_id::text;
            WHEN 'singleton' THEN keys := keys || OLD.singleton::text;
            WHEN 'host' THEN keys := keys || OLD.host::text;
            WHEN 'project:host' THEN keys := keys || ('project:' || OLD.host);
            WHEN 'owner,child' THEN keys := keys || json_build_array(OLD.owner, OLD.child)::text;
        END CASE;
    END IF;
    IF TG_OP <> 'DELETE' THEN
        CASE TG_ARGV[1]
            WHEN 'session_id' THEN keys := keys || NEW.session_id::text;
            WHEN 'owner_session_id' THEN keys := keys || NEW.owner_session_id::text;
            WHEN 'child_session_id' THEN keys := keys || NEW.child_session_id::text;
            WHEN 'profile_id' THEN keys := keys || NEW.profile_id::text;
            WHEN 'singleton' THEN keys := keys || NEW.singleton::text;
            WHEN 'host' THEN keys := keys || NEW.host::text;
            WHEN 'project:host' THEN keys := keys || ('project:' || NEW.host);
            WHEN 'owner,child' THEN keys := keys || json_build_array(NEW.owner, NEW.child)::text;
        END CASE;
    END IF;
    INSERT INTO pg_temp.mj_changed(kind, key)
        SELECT TG_ARGV[0], changed FROM unnest(keys) AS changed ON CONFLICT DO NOTHING;
    RETURN NULL;
END $$;

CREATE TRIGGER mj_capture AFTER INSERT OR UPDATE OR DELETE ON sessions
    FOR EACH ROW WHEN (current_setting('mj.capture', true) = 'on') EXECUTE FUNCTION mj_capture_change('session', 'session_id');
CREATE TRIGGER mj_capture AFTER INSERT OR UPDATE OR DELETE ON session_contexts
    FOR EACH ROW WHEN (current_setting('mj.capture', true) = 'on') EXECUTE FUNCTION mj_capture_change('session', 'session_id');
CREATE TRIGGER mj_capture AFTER INSERT OR UPDATE OR DELETE ON session_targets
    FOR EACH ROW WHEN (current_setting('mj.capture', true) = 'on') EXECUTE FUNCTION mj_capture_change('session', 'session_id');
CREATE TRIGGER mj_capture AFTER INSERT OR UPDATE OR DELETE ON session_mounts
    FOR EACH ROW WHEN (current_setting('mj.capture', true) = 'on') EXECUTE FUNCTION mj_capture_change('session', 'session_id');
CREATE TRIGGER mj_capture AFTER INSERT OR UPDATE OR DELETE ON session_mount_access
    FOR EACH ROW WHEN (current_setting('mj.capture', true) = 'on') EXECUTE FUNCTION mj_capture_change('session', 'session_id');
CREATE TRIGGER mj_capture AFTER INSERT OR UPDATE OR DELETE ON session_checkpoints
    FOR EACH ROW WHEN (current_setting('mj.capture', true) = 'on') EXECUTE FUNCTION mj_capture_change('session', 'session_id');
CREATE TRIGGER mj_capture AFTER INSERT OR UPDATE OR DELETE ON session_mirrors
    FOR EACH ROW WHEN (current_setting('mj.capture', true) = 'on') EXECUTE FUNCTION mj_capture_change('session', 'session_id');
CREATE TRIGGER mj_capture AFTER INSERT OR UPDATE OR DELETE ON session_suspend_generations
    FOR EACH ROW WHEN (current_setting('mj.capture', true) = 'on') EXECUTE FUNCTION mj_capture_change('session', 'session_id');
CREATE TRIGGER mj_capture AFTER INSERT OR UPDATE OR DELETE ON environment_bindings
    FOR EACH ROW WHEN (current_setting('mj.capture', true) = 'on') EXECUTE FUNCTION mj_capture_change('environment_owner', 'session_id');
CREATE TRIGGER mj_capture AFTER INSERT OR UPDATE OR DELETE ON environments
    FOR EACH ROW WHEN (current_setting('mj.capture', true) = 'on') EXECUTE FUNCTION mj_capture_change('environment', 'owner_session_id');
CREATE TRIGGER mj_capture AFTER INSERT OR UPDATE OR DELETE ON subagent_sessions
    FOR EACH ROW WHEN (current_setting('mj.capture', true) = 'on') EXECUTE FUNCTION mj_capture_change('relation', 'child_session_id');
CREATE TRIGGER mj_capture AFTER INSERT OR UPDATE OR DELETE ON subagent_preference
    FOR EACH ROW WHEN (current_setting('mj.capture', true) = 'on') EXECUTE FUNCTION mj_capture_change('preference', 'profile_id');
CREATE TRIGGER mj_capture AFTER INSERT OR UPDATE OR DELETE ON operator_away
    FOR EACH ROW WHEN (current_setting('mj.capture', true) = 'on') EXECUTE FUNCTION mj_capture_change('operator_away', 'singleton');
CREATE TRIGGER mj_capture AFTER INSERT OR UPDATE OR DELETE ON mount_history
    FOR EACH ROW WHEN (current_setting('mj.capture', true) = 'on') EXECUTE FUNCTION mj_capture_change('mount_history', 'host');
CREATE TRIGGER mj_capture AFTER INSERT OR UPDATE OR DELETE ON project_locations
    FOR EACH ROW WHEN (current_setting('mj.capture', true) = 'on') EXECUTE FUNCTION mj_capture_change('mount_history', 'project:host');
CREATE TRIGGER mj_capture AFTER INSERT OR UPDATE OR DELETE ON host_container_sizes
    FOR EACH ROW WHEN (current_setting('mj.capture', true) = 'on') EXECUTE FUNCTION mj_capture_change('container_size', 'host');
CREATE TRIGGER mj_capture AFTER INSERT OR UPDATE OR DELETE ON session_moves
    FOR EACH ROW WHEN (current_setting('mj.capture', true) = 'on') EXECUTE FUNCTION mj_capture_change('move', 'session_id');
CREATE TRIGGER mj_capture AFTER INSERT OR UPDATE OR DELETE ON native_agents
    FOR EACH ROW WHEN (current_setting('mj.capture', true) = 'on') EXECUTE FUNCTION mj_capture_change('native_agent', 'owner,child');
CREATE TRIGGER mj_capture AFTER INSERT OR UPDATE OR DELETE ON startup_steps
    FOR EACH ROW WHEN (current_setting('mj.capture', true) = 'on') EXECUTE FUNCTION mj_capture_change('startup', 'session_id');
CREATE TRIGGER mj_capture AFTER INSERT OR UPDATE OR DELETE ON subagent_handbacks
    FOR EACH ROW WHEN (current_setting('mj.capture', true) = 'on') EXECUTE FUNCTION mj_capture_change('report', 'child_session_id');
CREATE TRIGGER mj_capture AFTER INSERT OR UPDATE OR DELETE ON materialized_queued_prompts
    FOR EACH ROW WHEN (current_setting('mj.capture', true) = 'on') EXECUTE FUNCTION mj_capture_change('turn', 'session_id');
CREATE TRIGGER mj_capture AFTER INSERT OR DELETE ON materialized_sessions
    FOR EACH ROW WHEN (current_setting('mj.capture', true) = 'on') EXECUTE FUNCTION mj_capture_change('turn', 'session_id');
-- Every streamed event updates this row; only these columns are published.
CREATE TRIGGER mj_capture_turn AFTER UPDATE ON materialized_sessions
    FOR EACH ROW WHEN (current_setting('mj.capture', true) = 'on' AND (
        OLD.session_id IS DISTINCT FROM NEW.session_id
        OR OLD.execution_state IS DISTINCT FROM NEW.execution_state
        OR OLD.running_started_at_ms IS DISTINCT FROM NEW.running_started_at_ms
        OR OLD.active_turn_json IS DISTINCT FROM NEW.active_turn_json
        OR OLD.last_turn_outcome_json IS DISTINCT FROM NEW.last_turn_outcome_json
        OR OLD.last_command_result_json IS DISTINCT FROM NEW.last_command_result_json
        OR OLD.pending_elicitations_json IS DISTINCT FROM NEW.pending_elicitations_json))
    EXECUTE FUNCTION mj_capture_change('turn', 'session_id');
-- A projection page can resolve a form and raise an identical one before it
-- commits, leaving the session's pending forms unchanged.
CREATE TRIGGER mj_capture AFTER INSERT ON api_events
    FOR EACH ROW WHEN (current_setting('mj.capture', true) = 'on'
        AND mj_json(NEW.body) ->> 'type' IN ('input_required', 'input_resolved'))
    EXECUTE FUNCTION mj_capture_change('turn', 'session_id');

-- mj_flag is whether the member at path of a stored document is true, as 0 or
-- 1. A missing document, text that is no document and a missing member are 0.
CREATE FUNCTION mj_flag(document TEXT, VARIADIC path TEXT[]) RETURNS BIGINT
LANGUAGE sql IMMUTABLE PARALLEL SAFE
RETURN CASE WHEN document IS JSON
    THEN CASE WHEN mj_json(document) #> path IN ('true'::jsonb, '1'::jsonb) THEN 1 ELSE 0 END
    ELSE 0 END;

-- mj_elements is the elements of an array, and nothing for anything else.
CREATE FUNCTION mj_elements(list JSONB) RETURNS SETOF JSONB
LANGUAGE sql IMMUTABLE PARALLEL SAFE
AS $$ SELECT jsonb_array_elements(CASE WHEN jsonb_typeof(list) = 'array' THEN list ELSE '[]'::jsonb END) $$;

-- mj_time is the instant a stored timestamp names, NULL for text that names
-- none. Timestamps of different origin compare by it, never as text.
CREATE FUNCTION mj_time(stamp text) RETURNS timestamptz
LANGUAGE sql STABLE PARALLEL SAFE
RETURN CASE WHEN stamp ~ '^\d{4}-\d{2}-\d{2}[T ]\d{2}:\d{2}' THEN stamp::timestamptz END;

-- A writer looks at what it changed before it commits: it checks that the
-- result is a valid state and records it in mj_change_outbox. This runs at
-- the commit of any transaction that captured a change, and refuses the one
-- that skipped that.
CREATE FUNCTION mj_refuse_unchecked() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
    IF current_setting('mj.checked', true) IS DISTINCT FROM 'on' THEN
        RAISE EXCEPTION 'a store write tried to commit without its state check (% %)', NEW.kind, NEW.key;
    END IF;
    RETURN NULL;
END $$;
