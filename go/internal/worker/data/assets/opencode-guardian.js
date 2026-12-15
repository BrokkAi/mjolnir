// Mjolnir's guardian hook for OpenCode 2.x.
//
// OpenCode 2.2.7 installs the built-in agents, runs plugin transforms,
// then appends global and per-agent configuration. Change the defaults
// here so OpenCode itself settles explicit rules and saved approvals.
//
// "reviewer": the guardian's own reviewer may only read. Anything else, or
// anything that would ask, is denied, which OpenCode reports to the model as
// a tool error instead of ending the review.
import { lstatSync, realpathSync } from "node:fs";
import path from "node:path";

const mode = __MJ_GUARDIAN_MODE__;
// The session's working directory first, then its attached directories.
const roots = __MJ_GUARDIAN_ROOTS__;

const READS = new Set(["read", "glob", "grep", "external_directory"]);
const UNREVIEWED = new Set([
  "read", "glob", "grep", "external_directory",
  "todowrite", "question", "skill",
  // A sub-agent's own tool calls pass through this hook too.
  "subagent",
]);
// Compared without case: macOS and Windows file systems ignore it, so
// `.GIT/hooks` is git's hooks directory there.
const PROTECTED_DIRECTORIES = new Set([".git", ".agents", ".codex", ".aws", ".opencode"]);
const PROTECTED_FILES = new Set(["agents.md", "opencode.json", "opencode.jsonc"]);

// Where a path really lands: the real path of its nearest existing ancestor,
// so a symbolic link inside the workspace cannot carry an edit outside it.
// `null` when that cannot be known: a link whose target does not exist yet
// still sends the write wherever it points.
function real(target) {
  const rest = [];
  let current = target;
  for (;;) {
    try {
      return path.join(realpathSync(current), ...rest.reverse());
    } catch {
      if (lstatSync(current, { throwIfNoEntry: false })?.isSymbolicLink()) return null;
      const parent = path.dirname(current);
      if (parent === current) return target;
      rest.push(path.basename(current));
      current = parent;
    }
  }
}

const realRoots = roots.map((root) => real(path.resolve(root)) ?? path.resolve(root));

function workspaceEdit(resource) {
  const target = real(path.resolve(roots[0], resource));
  if (target === null) return false;
  const root = realRoots.find((root) => target === root || target.startsWith(root + path.sep));
  if (root === undefined) return false;
  const parts = path.relative(root, target).toLowerCase().split(path.sep);
  return !parts.some((part) => PROTECTED_DIRECTORIES.has(part))
    && !PROTECTED_FILES.has(parts[parts.length - 1]);
}

// Match OpenCode 2.2.7's core/src/util/wildcard.ts on the original
// resource. Only the workspace boundary check resolves symbolic links.
function matches(value, pattern) {
  let escaped = pattern.replaceAll("\\", "/")
    .replace(/[.+^${}()|[\]\\]/g, "\\$&")
    .replaceAll("*", ".*").replaceAll("?", ".");
  if (escaped.endsWith(" .*")) escaped = escaped.slice(0, -3) + "( .*)?";
  const flags = process.platform === "win32" ? "si" : "s";
  return new RegExp("^" + escaped + "$", flags).test(value.replaceAll("\\", "/"));
}

// Unmatched resources ask by default. The event only carries the aggregate
// decision, so consult the expanded rules for each path before granting a
// workspace edit. An explicit ask must still ask.
async function applyDefaults(event, agent, session, builtins) {
  if (event.effect === "deny" || UNREVIEWED.has(event.action)) return;
  if (event.resources.length === 0) {
    event.effect = "ask";
    return;
  }
  if (event.effect === "ask" && event.action !== "edit") return;
  if (event.effect === "allow" && builtins.has(event.agent)) return;

  const current = await session.get({ sessionID: event.sessionID });
  const agentID = event.agent ?? current.agent;
  const info = agentID ? (await agent.get({ agentID })).data : (await agent.list()).data[0];
  if (!info) {
    event.effect = "ask";
    return;
  }
  // Config-defined agents are created after the transform. Their first
  // rule is OpenCode's own blanket allow, followed by configured rules.
  const configured = builtins.has(info.id) ? info.permissions : info.permissions.slice(1);
  const rules = [...configured, ...(current.permissions ?? [])];
  let usedDefault = false;
  for (const resource of event.resources) {
    const rule = rules.findLast((r) => matches(event.action, r.action) && matches(resource, r.resource));
    if (rule?.effect === "allow") continue;
    if (rule || event.action !== "edit" || !workspaceEdit(resource)) {
      event.effect = "ask";
      return;
    }
    usedDefault = true;
  }
  if (usedDefault) event.effect = "allow";
}

export default {
  id: "mjolnir.guardian",
  async setup({ permission, agent, session }) {
    if (mode === "reviewer") {
      const registration = await permission.hook("evaluate", (event) => {
        if (event.effect === "ask" || !READS.has(event.action)) event.effect = "deny";
      });
      return () => registration.dispose();
    }
    const builtins = new Set();
    const defaults = await agent.transform((editor) => {
      builtins.clear();
      for (const item of editor.list()) {
        builtins.add(item.id);
        editor.update(item.id, (entry) => {
          const rules = entry.permissions;
          const first = rules[0];
          if (first?.action === "*" && first.resource === "*" && first.effect === "allow") {
            rules.splice(0, 1, ...Array.from(UNREVIEWED, action => ({ action, resource: "*", effect: "allow" })));
          }
          // Explore allows shell and web tools after a deny-all. Plan
          // permits edits in its plans directory. Keep their denies.
          if (item.id === "explore" || item.id === "plan") {
            for (const rule of rules) {
              if (rule.effect === "allow" && !UNREVIEWED.has(rule.action)) rule.effect = "ask";
            }
          }
        });
      }
    });
    const hook = await permission.hook("evaluate", event => applyDefaults(event, agent, session, builtins));
    return async () => {
      await hook.dispose();
      await defaults.dispose();
    };
  },
};
