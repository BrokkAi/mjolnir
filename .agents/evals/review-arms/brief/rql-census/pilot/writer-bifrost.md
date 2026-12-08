## Bifrost tools

The `bifrost` MCP tools are the permitted network call. They analyze the same
commit you have checked out (HEAD) and nothing later. Right after reading the
diff, call `analyze_diff` with `{}` for changed symbols and added or removed
call edges. Read the text output (`content[0].text`) or targeted fields rather
than dumping raw `structuredContent`, which can truncate. Keep using grep and
source reads with the same checklist; use the tools for facts that grep finds
poorly: callers across files, paths to calls and writes, error exits, field
reads and writes, locks held at calls, and value flow.

Follow up with `query_code` (callers, guarded paths, state events and contract
cases), `scan_usages_by_location` and `flow_query` on key changed symbols and
closely related sibling handlers and state producers in the same module, such
as code that reads or sets the same flag, key, lock or state the diff touches.
For each changed function or affected caller reading a helper, option, map,
collection or fallback, state the empty, missing, default, tie and error cases.
Stay on off-diff relations the diff triggers; omit unrelated hunks and speculation
about other subsystems. Check `where` paths against the diff or repository first:
an incorrect path can return no results.

Prefer `query_code` contract cases, guarded paths and state events, and read the
exact callee lines for return, guard and state contracts. Use `flow_query` only
on a specific expression, call or return token, never a function header, brace
or leading whitespace; if a point is refused, move to the call or return column
or use `query_code`.

How to read results:
- `query_code` returns `results`, `truncated` and `diagnostics`. A diagnostic
  such as `semantic_analysis_partial` or `execution_budget_exhausted` means the
  answer may be incomplete. Zero rows with a diagnostic is not "none". State
  only the rows you got; do not claim "no other callers" unless no diagnostic
  says the answer is partial.
- `flow_query` and `analyze_diff` report completeness per answer; treat
  `incomplete` the same way.
- Anchors in results are `path` plus `start_line`. Read the source at an anchor
  before you state a relation from it.

Find the declaration first with `search_symbols` or `get_symbol_locations` if
you are unsure of a name or file. Use the file path in `where` and keep
`limit` small. Replace `FILE` and `NAME`; `"kind": "callable"` matches both
functions and methods.

`query_code` recipes (copy the JSON as the tool arguments):

- Callers of a changed function, two levels:
  `{"where":["FILE"],"match":{"kind":"callable","name":"NAME"},"steps":[{"op":"enclosing_decl"},{"op":"callers","depth":2}],"limit":20}`
- Guarded paths from a function to the calls it makes (guards on each route):
  `{"where":["FILE"],"match":{"kind":"callable","name":"NAME"},"steps":[{"op":"procedure_of"},{"op":"guarded_paths","event":"call","depth":0}],"limit":20}`
  Use `"event":"write"` for writes, `"event":"return"` or `"raise"` for exits.
- Error, return and panic exits of a function (Rust only):
  `{"where":["FILE"],"match":{"kind":"callable","name":"NAME"},"steps":[{"op":"procedure_of"},{"op":"contract_cases","kind":"error","depth":1}],"limit":20}`
  `kind` is one of `return`, `error`, `panic`, `all`.
- Field reads, writes and initializations inside a function:
  `{"where":["FILE"],"languages":["rust"],"match":{"kind":"callable","name":"NAME"},"steps":[{"op":"procedure_of"},{"op":"state_events_of","event_class":["establish","kill","read"],"subject":["property"]}],"limit":30}`
- Locks held at each call a function makes:
  `{"where":["FILE"],"match":{"kind":"callable","name":"NAME"},"steps":[{"op":"enclosing_decl"},{"op":"call_sites_from"},{"op":"locks_held_at"}],"limit":30}`

Other tools:

- `flow_query`: is there a control path or value flow between two source
  points? Points are `path` with 1-based `line` and `column` on the token.
  `{"question":"control_path","from":[{"path":"FILE","line":L1,"column":C1}],"to":[{"path":"FILE","line":L2,"column":C2}]}`
  `question` is `control_path`, `value_flow` or `call_path`. `value_flow` can
  take more than a minute.
- `analyze_diff`: symbols the diff changes and the call edges it adds or
  removes. Call it with no arguments; the server fixes the base and HEAD.
- `scan_usages_by_location`, `get_symbol_sources`, `usage_graph`: usages,
  source and the usage graph of the symbol at a location.

Send one call at a time. Do not use tools to judge the change; the rules above
still apply to what you write.
