## Relation checklist

You have no query tool; gather these relations with grep and file reads.
Keep using the checklist above and look for callers across files, paths to
calls and writes, error exits, field reads and writes, locks held at calls,
and value flow. Read the source at each relevant location before stating a
relation. State only what you find; an incomplete search does not prove there
are no other relations.
For each changed function or affected caller reading a helper, option, map,
collection or fallback, state the empty, missing, default, tie and error cases.
Stay on off-diff relations the diff triggers; omit unrelated hunks and speculation
about other subsystems. Check paths against the diff or repository before searching.
