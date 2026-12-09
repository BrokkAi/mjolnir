// Fixture fleet for the product mock: three daemons, five projects and about
// twenty sessions in every attention state. Nothing here comes from a daemon.

export type Attention =
  | 'needs_input'
  | 'failed'
  | 'important'
  | 'unread'
  | 'working'
  | 'unreachable'
  | 'idle';

export type TargetKind = 'local' | 'container' | 'ssh' | 'ec2';

export interface Host {
  id: string;
  name: string;
  detail: string;
  daemon: string;
  status: 'connected' | 'reconnecting';
}

export interface Session {
  id: string;
  title: string;
  project: string;
  hostId: string;
  target: TargetKind;
  harness: string;
  model: string;
  profile: string;
  attention: Attention;
  parentId?: string;
  role?: string;
  branch: string;
  age: string;
  snippet: string;
  files: number;
  add: number;
  del: number;
  review: 'none' | 'running' | 'clean' | 'findings';
  tokens: string;
}

export type TranscriptItem =
  | { kind: 'user'; text: string }
  | { kind: 'agent'; text: string }
  | { kind: 'tool'; tool: 'bash' | 'read' | 'edit' | 'search' | 'agent'; title: string; detail?: string; status: 'ok' | 'running' | 'failed'; duration?: string }
  | { kind: 'question'; id: string; prompt: string; detail?: string; options: string[]; answer?: string }
  | { kind: 'notice'; tone: 'info' | 'danger' | 'ok'; text: string };

export interface DiffFile {
  path: string;
  add: number;
  del: number;
  /** Unified diff hunks; absent for files the mock does not expand. */
  hunks?: { start: [number, number]; lines: string[] }[];
}

export interface Finding {
  id: string;
  severity: 'P1' | 'P2' | 'P3';
  title: string;
  body: string;
  file: string;
  line: number;
  reviewer: string;
  status: 'open' | 'fixed' | 'dismissed';
}

export interface Quota {
  profile: string;
  provider: string;
  window: number;
  week: number;
  resets: string;
}

export const hosts: Host[] = [
  { id: 'laptop', name: 'laptop', detail: 'This computer', daemon: 'Go 3.0.0', status: 'connected' },
  { id: 'forge', name: 'forge', detail: 'SSH · 32 cores · tailnet', daemon: 'Rust 3.0.0', status: 'connected' },
  { id: 'ec2', name: 'ec2-build-7', detail: 'EC2 c7i.8xlarge · us-east-1', daemon: 'Go 3.0.0', status: 'reconnecting' },
];

export const quotas: Quota[] = [
  { profile: 'claude-max-a', provider: 'Claude', window: 62, week: 41, resets: '2h 10m' },
  { profile: 'claude-max-b', provider: 'Claude', window: 18, week: 77, resets: '4h 02m' },
  { profile: 'codex-pro', provider: 'Codex', window: 35, week: 22, resets: '1h 45m' },
];

const s = (session: Session): Session => session;

export const sessions: Session[] = [
  s({ id: 'contract', title: 'Contract tests for /api/v1 against both daemons', project: 'mjolnir', hostId: 'laptop', target: 'container', harness: 'Claude Code', model: 'fable-5.2', profile: 'claude-max-a', attention: 'needs_input', branch: 'contract-tests', age: '2m', snippet: 'Which routes should the first schema cover?', files: 6, add: 412, del: 38, review: 'none', tokens: '1.8M' }),
  s({ id: 'contract-go', parentId: 'contract', role: 'implementer', title: 'Port the schema validator to a Go test helper', project: 'mjolnir', hostId: 'laptop', target: 'container', harness: 'Codex', model: 'gpt-5-codex', profile: 'codex-pro', attention: 'working', branch: 'contract-tests', age: 'now', snippet: 'Running go test ./internal/server/...', files: 2, add: 96, del: 0, review: 'none', tokens: '310k' }),
  s({ id: 'contract-survey', parentId: 'contract', role: 'explorer', title: 'Survey serde skip rules in viewer_types.rs', project: 'mjolnir', hostId: 'laptop', target: 'container', harness: 'Claude Code', model: 'haiku-5.5', profile: 'claude-max-a', attention: 'idle', branch: 'contract-tests', age: '18m', snippet: 'Reported 41 optional and 12 nullable fields', files: 0, add: 0, del: 0, review: 'none', tokens: '88k' }),

  s({ id: 'retry', title: 'Retry accepted startup settings', project: 'mjolnir', hostId: 'forge', target: 'container', harness: 'Claude Code', model: 'opus-5.5', profile: 'claude-max-b', attention: 'important', branch: 'master', age: '6m', snippet: 'Review round 2 found 2 issues. Push is blocked.', files: 3, add: 148, del: 27, review: 'findings', tokens: '2.4M' }),
  s({ id: 'retry-rev-a', parentId: 'retry', role: 'reviewer', title: 'Reviewer A', project: 'mjolnir', hostId: 'forge', target: 'container', harness: 'Claude Code', model: 'opus-5.5', profile: 'claude-max-b', attention: 'idle', branch: 'master', age: '6m', snippet: '1 finding (P1)', files: 0, add: 0, del: 0, review: 'none', tokens: '140k' }),
  s({ id: 'retry-rev-b', parentId: 'retry', role: 'reviewer', title: 'Reviewer B', project: 'mjolnir', hostId: 'forge', target: 'container', harness: 'Codex', model: 'gpt-5-codex', profile: 'codex-pro', attention: 'idle', branch: 'master', age: '7m', snippet: '2 findings (P2, P3)', files: 0, add: 0, del: 0, review: 'none', tokens: '165k' }),

  s({ id: 'flaky', title: 'Fix flaky checkpoint barrier test on macOS', project: 'mjolnir', hostId: 'forge', target: 'ssh', harness: 'Codex', model: 'gpt-5-codex', profile: 'codex-pro', attention: 'failed', branch: 'master', age: '11m', snippet: 'Turn failed: provider returned 529 three times', files: 1, add: 12, del: 4, review: 'none', tokens: '640k' }),

  s({ id: 'terraform', title: 'Terraform: split state per region', project: 'infra', hostId: 'laptop', target: 'container', harness: 'Claude Code', model: 'sonnet-5.5', profile: 'claude-max-a', attention: 'needs_input', branch: 'state-split', age: '14m', snippet: 'Approve the 3-step migration plan?', files: 0, add: 0, del: 0, review: 'none', tokens: '220k' }),

  s({ id: 'kotlin', title: 'Analyzer: incremental index for Kotlin', project: 'brokk', hostId: 'ec2', target: 'ec2', harness: 'Claude Code', model: 'fable-5.2', profile: 'claude-max-b', attention: 'working', branch: 'kotlin-incremental', age: 'now', snippet: 'Waiting on 3 sub-agents', files: 22, add: 1840, del: 412, review: 'none', tokens: '6.1M' }),
  s({ id: 'kotlin-parser', parentId: 'kotlin', role: 'implementer', title: 'Incremental parser cache', project: 'brokk', hostId: 'ec2', target: 'ec2', harness: 'Claude Code', model: 'sonnet-5.5', profile: 'claude-max-b', attention: 'working', branch: 'kotlin-incremental', age: 'now', snippet: 'Editing ParserCache.kt', files: 7, add: 620, del: 140, review: 'none', tokens: '1.2M' }),
  s({ id: 'kotlin-symbols', parentId: 'kotlin', role: 'implementer', title: 'Symbol table invalidation', project: 'brokk', hostId: 'ec2', target: 'ec2', harness: 'Codex', model: 'gpt-5-codex', profile: 'codex-pro', attention: 'working', branch: 'kotlin-incremental', age: '1m', snippet: 'Running ./gradlew :analyzer:test', files: 9, add: 710, del: 201, review: 'none', tokens: '1.6M' }),
  s({ id: 'kotlin-tests', parentId: 'kotlin', role: 'implementer', title: 'Golden tests for partial re-index', project: 'brokk', hostId: 'ec2', target: 'ec2', harness: 'Claude Code', model: 'sonnet-5.5', profile: 'claude-max-a', attention: 'needs_input', branch: 'kotlin-incremental', age: '4m', snippet: 'Allow ./gradlew publishToMavenLocal?', files: 4, add: 380, del: 12, review: 'none', tokens: '540k' }),
  s({ id: 'kotlin-bench', parentId: 'kotlin', role: 'explorer', title: 'Benchmark cold vs warm index', project: 'brokk', hostId: 'ec2', target: 'ec2', harness: 'Claude Code', model: 'haiku-5.5', profile: 'claude-max-a', attention: 'idle', branch: 'kotlin-incremental', age: '22m', snippet: 'Warm re-index is 14x faster on 40k files', files: 2, add: 130, del: 59, review: 'none', tokens: '210k' }),

  s({ id: 'opencode', title: 'Upgrade OpenCode pin to 2.3.0', project: 'mjolnir', hostId: 'forge', target: 'container', harness: 'Claude Code', model: 'sonnet-5.5', profile: 'claude-max-b', attention: 'unread', branch: 'master', age: '25m', snippet: 'Done. Pin updated, 4 files changed, tests pass.', files: 4, add: 61, del: 58, review: 'clean', tokens: '410k' }),
  s({ id: 'anvil-stream', title: 'Anvil client: streaming retries', project: 'anvil', hostId: 'forge', target: 'ssh', harness: 'Codex', model: 'gpt-5-codex', profile: 'codex-pro', attention: 'unread', branch: 'stream-retry', age: '41m', snippet: 'Pushed 2 commits. One question left open in the summary.', files: 5, add: 203, del: 77, review: 'clean', tokens: '900k' }),

  s({ id: 'sidebar', title: 'Desktop inbox sidebar: attention ordering', project: 'mjolnir', hostId: 'laptop', target: 'local', harness: 'Claude Code', model: 'fable-5.2', profile: 'claude-max-a', attention: 'working', branch: 'master', age: 'now', snippet: 'Editing desktop/src/components/Sidebar.tsx', files: 3, add: 240, del: 12, review: 'none', tokens: '380k' }),
  s({ id: 'bisect', title: 'Bisect the gradle sync regression', project: 'brokk', hostId: 'ec2', target: 'ec2', harness: 'Codex', model: 'gpt-5-codex', profile: 'codex-pro', attention: 'working', branch: 'master', age: '3m', snippet: 'git bisect: 5 revisions left', files: 0, add: 0, del: 0, review: 'none', tokens: '1.1M' }),
  s({ id: 'anvil-migrate', title: 'Anvil: schema migration dry run', project: 'anvil', hostId: 'forge', target: 'container', harness: 'Claude Code', model: 'sonnet-5.5', profile: 'claude-max-b', attention: 'working', branch: 'migrate-0042', age: '1m', snippet: 'Review running (round 1)', files: 6, add: 188, del: 20, review: 'running', tokens: '730k' }),

  s({ id: 'jev', title: 'Migrate the jev corpus to v4 labels', project: 'mjolnir', hostId: 'ec2', target: 'ec2', harness: 'Claude Code', model: 'sonnet-5.5', profile: 'claude-max-a', attention: 'unreachable', branch: 'jev-v4', age: '1h', snippet: 'Worker unreachable since 09:12', files: 31, add: 2210, del: 1980, review: 'none', tokens: '3.0M' }),
  s({ id: 'windows-docs', title: 'Docs: rewrite the install page for Windows', project: 'docs-site', hostId: 'laptop', target: 'local', harness: 'Claude Code', model: 'sonnet-5.5', profile: 'claude-max-a', attention: 'idle', branch: 'master', age: '2h', snippet: 'Pushed. Nothing waiting.', files: 2, add: 84, del: 61, review: 'clean', tokens: '150k' }),
  s({ id: 'clippy', title: 'Nightly: Windows clippy failures', project: 'mjolnir', hostId: 'forge', target: 'container', harness: 'Codex', model: 'gpt-5-codex', profile: 'codex-pro', attention: 'idle', branch: 'master', age: '3h', snippet: 'Pushed. Nightly dispatched.', files: 3, add: 19, del: 22, review: 'clean', tokens: '260k' }),
  s({ id: 'pace', title: 'Quota dashboard pace line', project: 'mjolnir', hostId: 'laptop', target: 'local', harness: 'Claude Code', model: 'sonnet-5.5', profile: 'claude-max-a', attention: 'idle', branch: 'master', age: '5h', snippet: 'Suspended with a checkpoint', files: 0, add: 0, del: 0, review: 'none', tokens: '95k' }),
  s({ id: 'notes', title: 'Release notes for 3.0.1', project: 'docs-site', hostId: 'laptop', target: 'local', harness: 'Claude Code', model: 'haiku-5.5', profile: 'claude-max-a', attention: 'idle', branch: 'master', age: '1d', snippet: 'Draft ready', files: 1, add: 46, del: 0, review: 'none', tokens: '40k' }),
];

export const transcripts: Record<string, TranscriptItem[]> = {
  contract: [
    { kind: 'user', text: 'Write the /api/v1 contract once as OpenAPI, generate the TypeScript types from it, and add a contract test that runs against the Rust and the Go daemon.' },
    { kind: 'agent', text: 'I will start from what the web viewer already calls, since those routes have three hand-written copies of their types today.\n\nPlan:\n- Read the route tables in both servers\n- Draft `api/openapi.yaml` for sessions, transcript and events\n- Generate `types.ts` and diff it against the hand-written file\n- Add `tests/e2e/api_contract.py` and run it against both builds' },
    { kind: 'tool', tool: 'search', title: 'Search route tables', detail: 'mj-server/src/server/api/routes.rs · go/internal/server/server_api_routes.go', status: 'ok', duration: '1.2s' },
    { kind: 'tool', tool: 'agent', title: 'Sub-agent: Survey serde skip rules in viewer_types.rs', detail: 'explorer · haiku-5.5 · finished, 41 optional and 12 nullable fields', status: 'ok', duration: '3m 40s' },
    { kind: 'tool', tool: 'edit', title: 'Write api/openapi.yaml', detail: '+186 lines', status: 'ok' },
    { kind: 'tool', tool: 'edit', title: 'Edit web/src/api/types.ts', detail: '+31 −38', status: 'ok' },
    { kind: 'tool', tool: 'bash', title: 'python3 tests/e2e/api_contract.py --daemon rust', detail: '23 routes checked, 23 match', status: 'ok', duration: '48s' },
    { kind: 'tool', tool: 'agent', title: 'Sub-agent: Port the schema validator to a Go test helper', detail: 'implementer · gpt-5-codex · running', status: 'running' },
    { kind: 'agent', text: 'The Rust daemon passes for the 23 routes the viewer uses. The Go helper is in progress.\n\nThe remaining 48 routes are used by `mj` itself and by the public API. Covering them now roughly triples the schema. I need a decision before I go further.' },
    { kind: 'question', id: 'scope', prompt: 'Which routes should the first schema cover?', detail: 'This changes how large the first commit is, and what the contract test blocks on.', options: ['Only the 23 viewer routes', 'Viewer routes plus the documented public API', 'All 71 routes'] },
  ],
  retry: [
    { kind: 'user', text: 'An accepted startup setting is lost when the worker restarts before the result is learned. Make it retryable.' },
    { kind: 'agent', text: 'The setting was removed from the pending set when the worker accepted it, so a lost result left nothing to retry. I now keep it until the result arrives, and retry with the same command ID.' },
    { kind: 'tool', tool: 'edit', title: 'Edit mj-controller/src/controller/startup.rs', detail: '+121 −27', status: 'ok' },
    { kind: 'tool', tool: 'bash', title: 'cargo test -p brokk-mj-controller startup', detail: '14 passed', status: 'ok', duration: '1m 12s' },
    { kind: 'notice', tone: 'info', text: 'Review requested: round 1, two reviewers.' },
    { kind: 'agent', text: 'Round 1 found that the retry had no backoff. I added one and requested review again.' },
    { kind: 'notice', tone: 'danger', text: 'Review round 2: 2 open findings (P1, P2). Push is blocked until they are fixed or overridden.' },
  ],
  terraform: [
    { kind: 'user', text: 'Split the single Terraform state into one state per region. Do not touch production until I approve.' },
    { kind: 'tool', tool: 'bash', title: 'terraform state list | wc -l', detail: '412 resources', status: 'ok', duration: '6s' },
    { kind: 'agent', text: 'There are 412 resources across three regions. Moving them needs `terraform state mv` against the live backend, which I have not run.' },
    { kind: 'question', id: 'plan', prompt: 'Approve the 3-step migration plan?', detail: '1. Back up the current state to S3.\n2. Move us-east-1, then eu-west-1, then ap-south-1, verifying an empty plan after each.\n3. Remove the old backend block.', options: ['Approve', 'Approve step 1 only', 'Reject and discuss'] },
  ],
  kotlin: [
    { kind: 'user', text: 'Make the Kotlin analyzer re-index only the files that changed.' },
    { kind: 'agent', text: 'I split this into four parts and gave each to a sub-agent so they can run on separate subscriptions:\n\n- Incremental parser cache\n- Symbol table invalidation\n- Golden tests for partial re-index\n- Benchmark cold vs warm index' },
    { kind: 'tool', tool: 'agent', title: 'Sub-agent: Benchmark cold vs warm index', detail: 'explorer · finished, warm re-index is 14x faster on 40k files', status: 'ok', duration: '9m' },
    { kind: 'tool', tool: 'agent', title: 'Sub-agent: Incremental parser cache', detail: 'implementer · running', status: 'running' },
    { kind: 'tool', tool: 'agent', title: 'Sub-agent: Symbol table invalidation', detail: 'implementer · running', status: 'running' },
    { kind: 'tool', tool: 'agent', title: 'Sub-agent: Golden tests for partial re-index', detail: 'implementer · waiting on you: permission to run a command', status: 'running' },
  ],
  'kotlin-tests': [
    { kind: 'user', text: 'Write golden tests for partial re-index. Use the fixtures under analyzer/src/test/resources/kotlin.' },
    { kind: 'tool', tool: 'edit', title: 'Write PartialReindexGoldenTest.kt', detail: '+212 lines', status: 'ok' },
    { kind: 'agent', text: 'The tests depend on the snapshot build of the analyzer API, which is not in the local Maven repository.' },
    { kind: 'question', id: 'perm', prompt: 'Allow `./gradlew publishToMavenLocal`?', detail: 'Runs in the session container on ec2-build-7. Writes to ~/.m2 inside the container only.', options: ['Allow once', 'Always allow in this session', 'Deny'] },
  ],
  flaky: [
    { kind: 'user', text: 'checkpoint_barrier_survives_restart fails about one run in twenty on macOS. Find out why.' },
    { kind: 'tool', tool: 'bash', title: 'cargo test -p brokk-mj-checkpoint barrier -- --test-threads=1', detail: '200 runs, 9 failures', status: 'ok', duration: '6m 03s' },
    { kind: 'agent', text: 'The failure is real, not load. The barrier file is renamed before its directory is synced, and APFS can report the old name for a moment.' },
    { kind: 'notice', tone: 'danger', text: 'Turn failed: the provider returned 529 (overloaded) three times. Nothing was lost; the session is idle.' },
  ],
};

export function transcriptFor(session: Session): TranscriptItem[] {
  return (
    transcripts[session.id] ?? [
      { kind: 'user', text: session.title + '.' },
      { kind: 'tool', tool: 'search', title: 'Search the repository', status: 'ok', duration: '2s' },
      { kind: 'tool', tool: 'edit', title: 'Edit ' + session.files + ' files', detail: '+' + session.add + ' −' + session.del, status: 'ok' },
      session.attention === 'working'
        ? { kind: 'tool', tool: 'bash', title: session.snippet, status: 'running' }
        : { kind: 'agent', text: session.snippet },
    ]
  );
}

const contractDiff: DiffFile[] = [
  {
    path: 'api/openapi.yaml',
    add: 186,
    del: 0,
    hunks: [
      {
        start: [0, 1],
        lines: [
          '+openapi: 3.1.0',
          '+info:',
          '+  title: Mjolnir API',
          '+  version: "1"',
          '+paths:',
          '+  /api/v1/sessions:',
          '+    get:',
          '+      operationId: listSessions',
          '+      responses:',
          '+        "200":',
          '+          headers:',
          '+            Mj-Api-Version: { schema: { const: "1" } }',
          '+          content:',
          '+            application/json:',
          '+              schema: { $ref: "#/components/schemas/SessionList" }',
        ],
      },
    ],
  },
  {
    path: 'web/src/api/types.ts',
    add: 31,
    del: 38,
    hunks: [
      {
        start: [1, 1],
        lines: [
          '-// Wire types for the Mjolnir viewer API.',
          '-//',
          '-// Every shape below was read from the Rust serde definitions.',
          '+// Generated from api/openapi.yaml. Do not edit by hand.',
          '+// Regenerate with: npm run generate:api',
          ' ',
          ' export type JsonValue = string | number | boolean | null | JsonValue[] | { [key: string]: JsonValue };',
        ],
      },
      {
        start: [18, 17],
        lines: [
          ' export type SessionAttention =',
          "   | 'needs_input'",
          "   | 'important'",
          "-  | 'unread'",
          "-  | 'failed'",
          "+  | 'unread' | 'failed'",
          "   | 'unreachable'",
        ],
      },
    ],
  },
  {
    path: 'tests/e2e/api_contract.py',
    add: 142,
    del: 0,
    hunks: [
      {
        start: [0, 1],
        lines: [
          '+"""Check every documented route of a running daemon against api/openapi.yaml."""',
          '+',
          '+def check(daemon: Daemon, schema: Schema) -> list[Mismatch]:',
          '+    mismatches = []',
          '+    for route in schema.routes():',
          '+        response = daemon.call(route)',
          '+        mismatches += schema.validate(route, response)',
          '+    return mismatches',
        ],
      },
    ],
  },
  { path: 'go/internal/server/contract_helper_test.go', add: 47, del: 0 },
  { path: '.github/workflows/ci.yml', add: 3, del: 0 },
  { path: '.github/workflows/go.yml', add: 3, del: 0 },
];

const retryDiff: DiffFile[] = [
  {
    path: 'mj-controller/src/controller/startup.rs',
    add: 121,
    del: 27,
    hunks: [
      {
        start: [204, 204],
        lines: [
          '     fn on_accepted(&mut self, id: CommandId) {',
          '-        self.pending.remove(&id);',
          '+        // Keep the setting until its result is learned, so a worker',
          '+        // restart in between leaves something to retry.',
          '+        self.pending.mark_accepted(&id);',
          '     }',
          ' ',
          '     fn on_worker_reconnected(&mut self) {',
          '+        for setting in self.pending.accepted() {',
          '+            self.send(setting.clone());',
          '+        }',
          '     }',
        ],
      },
      {
        start: [236, 241],
        lines: [
          '     fn retry_later(&mut self, id: CommandId) {',
          '+        self.backoff = (self.backoff * 2).min(MAX_BACKOFF);',
          '+        self.timer.arm(id, self.backoff);',
          '     }',
        ],
      },
    ],
  },
  { path: 'mj-controller/src/controller/startup/tests.rs', add: 24, del: 0 },
  { path: 'mj-session-types/src/startup.rs', add: 3, del: 0 },
];

export function diffFor(session: Session): DiffFile[] {
  if (session.id === 'contract') return contractDiff;
  if (session.id === 'retry') return retryDiff;
  if (session.files === 0) return [];
  return [
    {
      path: 'src/' + session.id.replace(/-/g, '_') + '.ts',
      add: session.add,
      del: session.del,
      hunks: [{ start: [10, 10], lines: [' // The real app loads this from GET /sessions/{id}/diff.', '-const before = true;', '+const after = true;'] }],
    },
  ];
}

export const findings: Record<string, Finding[]> = {
  retry: [
    { id: 'f1', severity: 'P1', title: 'Reconnect replays a setting the worker already applied', body: 'on_worker_reconnected resends every accepted setting. A worker that applied the setting and lost only the acknowledgement applies it twice. Send the command ID and let the worker answer from its journal.', file: 'mj-controller/src/controller/startup.rs', line: 212, reviewer: 'Reviewer A · opus-5.5', status: 'open' },
    { id: 'f2', severity: 'P2', title: 'Backoff never resets after a success', body: 'retry_later doubles self.backoff but nothing sets it back, so one bad minute leaves every later retry at the maximum.', file: 'mj-controller/src/controller/startup.rs', line: 242, reviewer: 'Reviewer B · gpt-5-codex', status: 'open' },
    { id: 'f3', severity: 'P3', title: 'Test covers only the lost-acknowledgement path', body: 'Add the case where the worker restarts before accepting.', file: 'mj-controller/src/controller/startup/tests.rs', line: 88, reviewer: 'Reviewer B · gpt-5-codex', status: 'fixed' },
  ],
};

export const terminalLines: Record<string, string[]> = {
  contract: [
    '$ git status --short',
    ' M web/src/api/types.ts',
    '?? api/openapi.yaml',
    '?? tests/e2e/api_contract.py',
    '$ python3 tests/e2e/api_contract.py --daemon rust',
    'rust 3.0.0: 23 routes checked, 23 match',
  ],
};

export const projects = ['mjolnir', 'brokk', 'anvil', 'infra', 'docs-site'];
