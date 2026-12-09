#!/usr/bin/env python3
"""Compare Rust serde shapes (rust_serde.py) with Go type shapes (gotypes).

Usage: python3 -I compare.py <rust_shapes.json> <go_types.json> <out_dir>

Writes <out_dir>/results.json (one record per Rust serde type) and
<out_dir>/summary.md (counts per crate and per difference class). See
README.md in this directory for the filters it applies.
"""
import json
import os
import re
import sys
from collections import Counter, defaultdict

# ----------------------------------------------------------------- helpers
CRATE_DIR = {
    "mj-core": "internal/core",
    "mj-import": "internal/mjimport",
    "mj-worker-bin": "internal/workerbin",
    "mj-cli": "internal/cli",
    "voice-worker": "voice-worker",
}


# Go packages that hold part of a crate's types besides its main package.
CRATE_EXTRA_DIRS = {
    "mj-client": ["internal/wiretypes"],
}


def go_dir_of(crate):
    if crate in CRATE_DIR:
        return CRATE_DIR[crate]
    return "internal/" + crate[3:].replace("-", "")


def go_dirs_of(crate):
    return [go_dir_of(crate)] + CRATE_EXTRA_DIRS.get(crate, [])


def pascal(s):
    return "".join(p[:1].upper() + p[1:] for p in re.split(r"[_\-]", s) if p)


def low(s):
    return s.lower()


def apply_rule(name, rule, is_variant):
    if not rule:
        return name
    if is_variant:
        words = [w for w in re.findall(r"[A-Z][^A-Z]*|^[^A-Z]+", name) if w]
    else:
        words = [w for w in name.split("_") if w]
    if rule == "lowercase":
        return name.lower() if is_variant else "".join(words).lower()
    if rule == "UPPERCASE":
        return name.upper()
    if rule == "PascalCase":
        return name if is_variant else "".join(w[:1].upper() + w[1:] for w in words)
    if rule == "camelCase":
        p = "".join(w[:1].upper() + w[1:] for w in words)
        return p[:1].lower() + p[1:]
    if rule == "snake_case":
        return "_".join(w.lower() for w in words) if is_variant else name
    if rule == "SCREAMING_SNAKE_CASE":
        return "_".join(w.upper() for w in words)
    if rule == "kebab-case":
        return "-".join(w.lower() for w in words)
    if rule == "SCREAMING-KEBAB-CASE":
        return "-".join(w.upper() for w in words)
    return name + "?rule:" + rule


def risk_group(rel):
    p = rel
    if p.startswith("mj-core/src/relay") or p.startswith("mj-core/src/worker_protocol") or \
            p.startswith("mj-core/src/mailbox") or p.startswith("mj-core/src/worker_launch") or \
            p.startswith("mj-core/src/acp") or p.startswith("mj-worker"):
        return "relay/worker"
    if p.startswith("mj-store") or p.startswith("mj-core/src/storage") or p.startswith("mj-core/src/state") \
            or p.startswith("mj-core/src/history") or p.startswith("mj-core/src/subagent") \
            or p.startswith("mj-core/src/continuation") or p.startswith("mj-core/src/work_facts") \
            or p.startswith("mj-core/src/goal") or p.startswith("mj-core/src/native_agent") \
            or p.startswith("mj-core/src/transcript") or p.startswith("mj-core/src/draft"):
        return "store/state"
    if p.startswith("mj-checkpoint") or p.startswith("mj-core/src/move_workspace") \
            or p.startswith("mj-session-runtime") or p.startswith("mj-core/src/worker_suspend") \
            or p.startswith("mj-core/src/ec2_records") or p.startswith("mj-core/src/upgrade"):
        return "checkpoint/handoff"
    if p.startswith("mj-server") or p.startswith("mj-client") or p.startswith("mj-daemon") \
            or p.startswith("mj-controller"):
        return "http-api"
    if p.startswith("mj-core/src/config"):
        return "config"
    return "other"


PRED_CLASS = [
    (r"is_none$", "none"),
    (r"(::)?is_empty$|Vec::is_empty|String::is_empty|Map::is_empty|Set::is_empty", "empty"),
    (r"is_false$|Not::not$|not$", "false"),
    (r"is_zero|is_default|Default::default|is_unset", "zero"),
]


def pred_class(p):
    if not p:
        return None
    for rx, cls in PRED_CLASS:
        if re.search(rx, p):
            return cls
    return "custom"


# ------------------------------------------------------------ Rust shapes
def attr(d, key, side):
    """Value of serde attr `key` for side 'ser' or 'de' (rename-like attrs)."""
    return d.get(key + "__" + side)


def field_keys(fields, rule_ser, rule_de, container_default=False):
    out = []
    for f in fields:
        if "unparsed" in f:
            out.append({"unparsed": f["unparsed"]})
            continue
        a = f["attrs"]
        skip_both = bool(a.get("skip"))
        skip_ser = skip_both or bool(a.get("skip_serializing"))
        skip_de = skip_both or bool(a.get("skip_deserializing"))
        rust = f["rust"]
        ren_s, ren_d = attr(a, "rename", "ser"), attr(a, "rename", "de")
        ser = ren_s if ren_s else apply_rule(rust, rule_ser, False)
        de = ren_d if ren_d else apply_rule(rust, rule_de, False)
        out.append({
            "rust": rust, "ser": ser, "de": de, "alias": a.get("alias", []),
            "skip_ser": skip_ser, "skip_de": skip_de,
            "skip_if": a.get("skip_serializing_if"),
            "default": bool(a.get("default")) or container_default,
            "flatten": bool(a.get("flatten")),
            "custom": [k for k in ("with", "serialize_with", "deserialize_with") if a.get(k)],
            "type": f["type"],
            "borrowed": f["type"].startswith("&"),
            "option": bool(re.match(r"(&('[a-z_]+\\s+)?(mut\\s+)?)?(std::)?(option::)?Option<", f["type"])),
        })
    return out


def rust_container(t):
    a = t["attrs"]
    return {
        "rule_ser": attr(a, "rename_all", "ser"),
        "rule_de": attr(a, "rename_all", "de"),
        "fields_rule_ser": attr(a, "rename_all_fields", "ser"),
        "fields_rule_de": attr(a, "rename_all_fields", "de"),
        "deny": bool(a.get("deny_unknown_fields")),
        "transparent": bool(a.get("transparent")),
        "tag": a.get("tag"),
        "content": a.get("content"),
        "untagged": bool(a.get("untagged")),
        "proxy": [k for k in ("from", "into", "try_from") if a.get(k)],
        "proxy_names": {k: a[k] for k in ("from", "into", "try_from") if a.get(k)},
        "default": bool(a.get("default")),
    }


def rust_repr(c):
    if c["untagged"]:
        return "untagged"
    if c["tag"] and c["content"]:
        return "adjacent"
    if c["tag"]:
        return "internal"
    return "external"


def variants_of(t, c):
    out = []
    for v in t.get("variants", []):
        a = v["attrs"]
        ren_s, ren_d = attr(a, "rename", "ser"), attr(a, "rename", "de")
        ser = ren_s if ren_s else apply_rule(v["rust"], c["rule_ser"], True)
        de = ren_d if ren_d else apply_rule(v["rust"], c["rule_de"], True)
        # variant fields: variant-level rename_all, else container rename_all_fields
        rs = attr(a, "rename_all", "ser") or c["fields_rule_ser"]
        rd = attr(a, "rename_all", "de") or c["fields_rule_de"]
        out.append({
            "rust": v["rust"], "ser": ser, "de": de, "alias": a.get("alias", []),
            "skip_ser": bool(a.get("skip") or a.get("skip_serializing")),
            "skip_de": bool(a.get("skip") or a.get("skip_deserializing")),
            "other": bool(a.get("other")), "untagged": bool(a.get("untagged")),
            "kind": v["kind"],
            "fields": field_keys(v["fields"], rs, rd, bool(a.get("default"))),
        })
    return out


# --------------------------------------------------------------- Go shapes
def parse_tag(tag, key):
    m = re.search(r'(?:^|\s)%s:"([^"]*)"' % key, tag or "")
    if not m:
        return None
    parts = m.group(1).split(",")
    return {"name": parts[0], "opts": parts[1:]}


class GoIndex:
    def __init__(self, data):
        self.types = data["types"]
        self.file_lits = data["file_literals"]
        self.anon_structs = data.get("anon_structs", [])
        self.by_dir_name = {}
        self.by_name = defaultdict(list)
        self.by_dir = defaultdict(list)
        for t in self.types:
            self.by_dir_name.setdefault((t["dir"], t["name"]), t)
            self.by_name[t["name"]].append(t)
            self.by_dir[t["dir"]].append(t)
        self.by_dir_lower = defaultdict(dict)
        self.by_lower = defaultdict(list)
        for t in self.types:
            self.by_dir_lower[t["dir"]].setdefault(low(t["name"]), t)
            self.by_lower[low(t["name"])].append(t)

    def resolve_embedded(self, owner, name):
        base = name.lstrip("*").split("[")[0].split(".")[-1]
        if "." in name:  # other package: search by name
            c = self.by_name.get(base, [])
            return c[0] if c else None
        return self.by_dir_name.get((owner["dir"], base))


def has_custom(t, kinds=("MarshalJSON", "UnmarshalJSON", "MarshalText", "UnmarshalText",
                        "MarshalTOML", "UnmarshalTOML")):
    return [m for m in t.get("methods", []) if m in kinds]


def go_keys(idx, gt, seen=None):
    return go_keys_impl(idx, gt, seen)


def go_keys_plain(idx, gt, seen=None):
    g2 = dict(gt)
    g2["marshal_fields"] = []
    return go_keys_impl(idx, g2, seen)


def go_keys_impl(idx, gt, seen=None):
    """Return list of key records for a Go struct (json view)."""
    seen = seen or set()
    if (gt["dir"], gt["name"]) in seen:
        return []
    seen = seen | {(gt["dir"], gt["name"])}
    keys = []
    if gt.get("marshal_fields"):
        # A hand-written MarshalJSON lists the members it writes (serdeObject
        # calls, jsonvalue.Member / transcriptMember literals, Object.Set). They
        # decide emission; the type's tagged fields supply the rest.
        by_key = {}
        for mf in gt["marshal_fields"]:
            prev = by_key.get(mf["key"])
            # A key written both unconditionally and conditionally is
            # conditional (the conditional arm is the real policy).
            if prev is None or mf["mode"] != "always":
                by_key[mf["key"]] = mf
        out_keys = []
        base = go_keys_plain(idx, gt, seen)
        used = set()
        for k in base:
            mf = by_key.get(k["key"])
            if mf is not None:
                k = dict(k)
                k["omitempty"] = mf["mode"] in ("unless", "conditional")
                k["omitzero"] = False
                k["marshal"] = True
                used.add(k["key"])
            if k["tagged"] or k["key"] in by_key:
                out_keys.append(k)
        for key, mf in by_key.items():
            if key in used:
                continue
            out_keys.append({"key": key, "field": key, "type": "?", "omitempty": mf["mode"] in ("unless", "conditional"),
                             "omitzero": False, "tagged": True, "toml": None, "toml_omit": False,
                             "serde_default": False, "embedded": False, "marshal": True, "cond": mf.get("cond")})
        return out_keys
    for f in gt.get("fields", []):
        tag = parse_tag(f["tag"], "json")
        toml = parse_tag(f["tag"], "toml")
        serde = parse_tag(f["tag"], "serde")
        name = f["name"]
        exported = name[:1].isupper() or (f["embedded"] and f["type"].lstrip("*")[:1].isupper())
        if tag and tag["name"] == "-" and not tag["opts"]:
            # `json:"-"` beside custom marshalling is how the port writes a
            # `#[serde(flatten)]` field: the marshaller merges it by hand.
            if has_custom(gt) and exported:
                inner = idx.resolve_embedded(gt, f["type"])
                if inner and inner["kind"] == "struct":
                    for k in go_keys(idx, inner, seen):
                        k["via"] = name
                        k["flatten_dash"] = True
                        keys.append(k)
            continue
        if f["embedded"] and not (tag and tag["name"]):
            inner = idx.resolve_embedded(gt, f["type"])
            if inner and inner["kind"] == "struct":
                for k in go_keys(idx, inner, seen):
                    k["via"] = name
                    keys.append(k)
                continue
        if not exported:
            continue
        opts = (tag or {}).get("opts", [])
        keys.append({
            "key": (tag["name"] if tag and tag["name"] else (toml["name"] if toml and toml["name"] else name)),
            "field": name, "type": f["type"],
            "omitempty": "omitempty" in opts, "omitzero": "omitzero" in opts,
            "tagged": bool((tag and tag["name"]) or (toml and toml["name"])),
            "toml": (toml["name"] if toml and toml["name"] else None),
            "toml_omit": bool(toml and ("omitempty" in toml["opts"] or "omitzero" in toml["opts"])),
            "serde_default": bool(serde and "default" in (serde["name"].split(",") + serde["opts"])),
            "embedded": f["embedded"],
        })
    # Anonymous or local mirror structs inside a MarshalJSON method decide
    # what is written; their tags override the type's own for the same key.
    mirror = list(gt.get("marshal_anon", []))
    for ref in gt.get("marshal_refs", []):
        rt_ = idx.by_dir_name.get((gt["dir"], ref))
        # A named struct the marshaller builds is the wire form when it is
        # named after the type (fooWire, fooJSON, fooWireOut ...).
        if rt_ and re.fullmatch(re.escape(low(gt["name"])) + r"(wire|wireout|json|jsonwire|raw|record|repr|mirror|serialize|output)",
                                low(ref)):
            mirror += rt_.get("fields", [])
    for f in mirror:
        tag = parse_tag(f["tag"], "json")
        if not tag or not tag["name"] or tag["name"] == "-":
            continue
        opts = tag["opts"]
        for k in keys:
            if k["key"] == tag["name"]:
                k["omitempty"] = "omitempty" in opts
                k["omitzero"] = "omitzero" in opts
                k["marshal_override"] = True
                break
        else:
            keys.append({"key": tag["name"], "field": f["name"], "type": f["type"],
                         "omitempty": "omitempty" in opts, "omitzero": "omitzero" in opts,
                         "tagged": True, "toml": None, "toml_omit": False, "serde_default": False,
                         "embedded": False, "marshal_override": True})
    if has_custom(gt) and any(k.get("marshal_override") and k["tagged"] for k in keys):
        # The mirror struct is the wire form; untagged fields of the type are
        # in-memory state.
        keys = [k for k in keys if k["tagged"]]
    for k in keys:
        if k["key"] in gt.get("omit_keys", []):
            k["omitzero"] = True
    return keys


def norm(s):
    return re.sub(r"[_\-]", "", s).lower()


def find_untagged(gkeys, key):
    """A Go field with no tag whose name equals the Rust key ignoring case and
    underscores: the wire name then comes from custom marshalling code."""
    for k in gkeys:
        if not k["tagged"] and norm(k["field"]) == norm(key):
            return k
    return None


INT_RUST = {"u8": (8, False), "u16": (16, False), "u32": (32, False), "u64": (64, False), "usize": (64, False),
            "u128": (128, False), "i8": (8, True), "i16": (16, True), "i32": (32, True), "i64": (64, True),
            "isize": (64, True), "i128": (128, True)}
INT_GO = {"uint8": (8, False), "uint16": (16, False), "uint32": (32, False), "uint64": (64, False), "uint": (64, False),
          "int8": (8, True), "int16": (16, True), "int32": (32, True), "int64": (64, True), "int": (64, True)}


def rust_basic(ty):
    """Coarse class of a Rust field type: (class, detail) or None when named."""
    ty = re.sub(r"^&('[a-z_]+\s+)?(mut\s+)?", "", ty.strip())
    for _ in range(4):
        m = re.match(r"(?:std::option::|option::)?Option<(.*)>$", ty) or re.match(r"(?:std::boxed::)?Box<(.*)>$", ty)
        if not m:
            break
        ty = m.group(1).strip()
    base = ty.split("<")[0].split("::")[-1]
    if base in ("String", "str", "PathBuf", "Path", "OsString", "OsStr"):
        return ("string", None)
    if base == "bool":
        return ("bool", None)
    if base in INT_RUST:
        return ("int", INT_RUST[base])
    if base in ("f32", "f64"):
        return ("float", None)
    if re.match(r"Vec<u8>$", ty):
        return ("bytes", None)
    if base in ("Vec", "VecDeque", "BTreeSet", "HashSet", "IndexSet"):
        return ("list", None)
    if base in ("BTreeMap", "HashMap", "IndexMap", "Map"):
        return ("map", None)
    return None


def go_basic(ty, go, owner):
    ty = ty.strip().lstrip("*")
    if ty == "string":
        return ("string", None)
    if ty == "bool":
        return ("bool", None)
    if ty in INT_GO:
        return ("int", INT_GO[ty])
    if ty in ("float32", "float64"):
        return ("float", None)
    if ty == "[]byte":
        return ("bytes", None)
    if ty.startswith("[]") or ty.startswith("[") and "]" in ty[:5]:
        return ("list", None)
    if ty.startswith("map["):
        return ("map", None)
    base = ty.split(".")[-1].split("[")[0]
    t = go.by_dir_name.get((owner["dir"], base)) if "." not in ty else None
    if t and t["kind"] == "named" and not t.get("alias") and not has_custom(t):
        u = t.get("underlying", "")
        if u in ("string", "bool", "float32", "float64") or u in INT_GO:
            return go_basic(u, go, owner)
    return None


def go_type_class(ty):
    ty = ty.strip()
    if ty.startswith("*") or ty in ("any", "interface{}", "json.RawMessage") or ty.startswith("Option["):
        return "none"
    if ty.startswith("[]") and ty != "[]byte":
        return "empty"
    if ty.startswith("map["):
        return "empty"
    if ty == "string":
        return "empty"
    if ty == "bool":
        return "false"
    if re.match(r"u?int(8|16|32|64)?$|float(32|64)$", ty):
        return "zero"
    return "custom"


def go_name_pool(idx, gt, depth=2, seen=None):
    seen = seen or set()
    seen.add((gt["dir"], gt["name"]))
    pool = set(gt.get("literals", []))
    for lit in list(pool):
        # Raw JSON text such as `{"event":"level","value":` names members too.
        pool.update(re.findall(r'"([A-Za-z0-9_\-]+)"\s*[:,}]', lit))
        pool.update(re.findall(r'[:,{]\s*"([A-Za-z0-9_\-]+)"', lit))
    for f in gt.get("anon_fields", []):
        for k in ("json", "toml"):
            tg = parse_tag(f["tag"], k)
            if tg and tg["name"]:
                pool.add(tg["name"])
    if depth:
        for ref in gt.get("refs", []):
            rt = idx.by_dir_name.get((gt["dir"], ref))
            if rt and (rt["dir"], rt["name"]) not in seen:
                pool |= go_name_pool(idx, rt, depth - 1, seen)
    for c in gt.get("consts", []):
        if isinstance(c.get("value"), str):
            pool.add(c["value"])
    for f in gt.get("fields", []):
        for k in ("json", "toml"):
            tg = parse_tag(f["tag"], k)
            if tg and tg["name"]:
                pool.add(tg["name"])
    return pool


# ------------------------------------------------------------------ main
def name_candidates(rt):
    n = rt["name"]
    mods = [m for m in rt["mod"] if m != "tests"]
    file_mod = os.path.splitext(os.path.basename(rt["file"]))[0]
    dir_mods = rt["file"].split("/")[2:-1]
    segs = dir_mods + ([file_mod] if file_mod not in ("mod", "lib") else []) + mods
    cands = [n, pascal(rt["crate"][3:] if rt["crate"].startswith("mj-") else rt["crate"]) + n]
    if segs:
        cands.append(pascal(segs[-1]) + n)
        cands.append("".join(pascal(s) for s in segs) + n)
        cands.append(pascal(file_mod) + n)
    return cands


def main():
    rust = json.load(open(sys.argv[1]))
    go = GoIndex(json.load(open(sys.argv[2])))
    out_dir = sys.argv[3]
    os.makedirs(out_dir, exist_ok=True)

    rtypes = rust["types"]
    rindex = defaultdict(list)
    for t in rtypes:
        rindex[t["name"]].append(t)

    # stubs for hand-implemented serde on types without a derive
    have = {(t["file"], t["name"]) for t in rtypes}
    for m in rust["manual_impls"]:
        pass
    manual_by_type = defaultdict(list)
    for m in rust["manual_impls"]:
        manual_by_type[(m["file"], m["type"])].append(m)

    results = []
    used_go = {}

    def candidates(rt):
        dirs = go_dirs_of(rt["crate"])
        found = []
        seen = set()

        def add(g, how):
            k = (g["dir"], g["name"])
            if k not in seen:
                seen.add(k)
                found.append((g, how))
        for d in dirs:
            for cn in name_candidates(rt):
                g = go.by_dir_name.get((d, cn))
                if g:
                    add(g, "exact" if cn == rt["name"] else "module-prefixed")
        for d in dirs:
            for cn in name_candidates(rt):
                g = go.by_dir_lower[d].get(low(cn))
                if g:
                    add(g, "case-insensitive")
        for cn in name_candidates(rt):
            for g in go.by_name.get(cn, []):
                add(g, "other-package")
        for cn in name_candidates(rt):
            for g in go.by_lower.get(low(cn), []):
                add(g, "other-package-ci")
        return found

    # pass 1: candidate lists
    cand = {id(t): candidates(t) for t in rtypes}

    def rust_keys_of(rt):
        rkeys = set()
        c = rust_container(rt)
        if rt["shape"] == "struct":
            for f in field_keys(rt["fields"], c["rule_ser"], c["rule_de"]):
                if "ser" in f:
                    rkeys.add(f["ser"])
        elif rt["shape"] == "enum":
            for v in variants_of(rt, c):
                rkeys.add(v["ser"])
        return rkeys

    def go_keys_of(g):
        if g["kind"] == "struct":
            tagged = {k["key"] for k in go_keys(go, g) if k["tagged"]}
            return tagged or go_name_pool(go, g)
        return {c_["value"] for c_ in g.get("consts", []) if isinstance(c_.get("value"), str)} | set(g.get("literals", []))

    def coverage(rt, g):
        rk = rust_keys_of(rt)
        if len(rk) < 2:
            return 0.0
        return len(rk & go_keys_of(g)) / len(rk)

    def jaccard(rt, g):
        rk, gk = rust_keys_of(rt), go_keys_of(g)
        return len(rk & gk) / max(1, len(rk | gk))

    def score(rt, g):
        """Crude similarity used only to choose among several candidates."""
        rkeys = set()
        c = rust_container(rt)
        if rt["shape"] == "struct":
            for f in field_keys(rt["fields"], c["rule_ser"], c["rule_de"]):
                if "ser" in f:
                    rkeys.add(f["ser"])
        elif rt["shape"] == "enum":
            for v in variants_of(rt, c):
                rkeys.add(v["ser"])
        if g["kind"] == "struct":
            gk = {k["key"] for k in go_keys(go, g)} | set(g.get("literals", []))
        else:
            gk = {c_["value"] for c_ in g.get("consts", []) if isinstance(c_.get("value"), str)} | set(g.get("literals", []))
        pen = 0 if g["dir"] in go_dirs_of(rt["crate"]) else -0.05
        if not rkeys and not gk:
            return 0.5 + pen
        return len(rkeys & gk) / max(1, len(rkeys | gk)) + pen

    for rt in rtypes:
        cs = cand[id(rt)]
        if len(cs) > 1:
            cs.sort(key=lambda gh: -score(rt, gh[0]))
        # A same-named type in another package is accepted only when its
        # keys resemble the Rust type's; otherwise it is another type.
        keep, rej = [], []
        for g, how in cs:
            if how.startswith("other") and score(rt, g) < 0.3:
                rej.append("%s.%s" % (g["dir"], g["name"]))
            else:
                keep.append((g, how))
        if not keep:
            # Renamed or private Go type: same keys, name contained in either.
            pool_ = [t for d in go_dirs_of(rt["crate"]) for t in go.by_dir[d]]
            best = None
            for g in pool_:
                sc = coverage(rt, g)
                jc = jaccard(rt, g)
                ln, rn = low(g["name"]), low(rt["name"])
                if (rn in ln or ln in rn) and sc >= 0.8:
                    how, rank = "renamed(name+keys)", (1, jc)
                elif jc >= 0.9:
                    how, rank = "renamed(keys only)", (0, jc)
                else:
                    continue
                if best is None or rank > best[0]:
                    best = (rank, g, how)
            if best:
                keep = [(best[1], best[2])]
        cand[id(rt)] = keep
        rt["_rejected"] = rej

    # Several Rust types may share a name inside one crate (two
    # `PodmanWorkspaceStorage`); the Go port prefixes all but one with the
    # module name. Give each a distinct Go type, best score first.
    groups = defaultdict(list)
    for rt in rtypes:
        groups[(rt["crate"], rt["name"])].append(rt)
    for grp in groups.values():
        if len(grp) < 2:
            continue
        pairs = []
        for rt in grp:
            for g, how in candidates(rt):
                pairs.append((score(rt, g) + (0.5 if how == "module-prefixed" else 0), id(rt), rt, g, how))
        pairs.sort(key=lambda p: -p[0])
        taken_rt, taken_g = set(), set()
        for sc, _, rt, g, how in pairs:
            key = (g["dir"], g["name"])
            if id(rt) in taken_rt or key in taken_g:
                continue
            taken_rt.add(id(rt))
            taken_g.add(key)
            cand[id(rt)] = [(g, how)] + [x for x in cand[id(rt)] if x[0] is not g]
        for rt in grp:
            if id(rt) not in taken_rt:
                cand[id(rt)] = []

    for rt in rtypes:
        rec = compare_type(rt, cand[id(rt)], go, rindex, manual_by_type)
        results.append(rec)

    # Missing types: look for a Go type with the same keys under another name.
    keysig = {}
    for g in go.types:
        if g["kind"] == "struct":
            ks = {k["key"] for k in go_keys(go, g) if k["tagged"]}
            ks |= {norm(x) for x in g.get("literals", [])}
            keysig[(g["dir"], g["name"])] = (g, {norm(x) for x in ks})
    for rec, rt in zip(results, rtypes):
        if rec["status"] != "missing":
            continue
        c = rust_container(rt)
        if rt["shape"] == "struct":
            rk = {norm(f["ser"]) for f in field_keys(rt["fields"], c["rule_ser"], c["rule_de"]) if "ser" in f}
        elif rt["shape"] == "enum":
            rk = {norm(v["ser"]) for v in variants_of(rt, c)}
        else:
            rk = set()
        best = []
        for (dr, nm), (g, ks) in keysig.items():
            if len(rk) >= 2:
                sc = len(rk & ks) / len(rk)
                if sc >= 0.8:
                    best.append((sc, g["dir"] + "." + g["name"]))
        best.sort(reverse=True)
        if best:
            rec["notes"].append("Go types holding the same keys: " + ", ".join("%s(%.2f)" % (n, s_) for s_, n in best[:4]))
        rec["rust_keyset"] = sorted(rk)
    mark_store_only(results, rtypes)
    unresolved, stale = write_summary(results, rust, go, out_dir)
    json.dump({"rust_commit": rust.get("rust_commit", "unknown"), "types": results},
              open(os.path.join(out_dir, "results.json"), "w"), indent=1)
    print("types: %d, findings without a verdict: %d, stale verdicts: %d (see %s)" % (
        len(results), unresolved, stale, os.path.join(out_dir, "summary.md")))
    if "--check" in sys.argv and (unresolved or stale):
        sys.exit(2)


STORE_ONLY_KEEP = {"key-missing-in-go", "variant-field-missing", "variant-name", "variant-type-missing"}
INTEROP_GROUPS = {"relay/worker", "checkpoint/handoff", "http-api", "config"}


def mark_store_only(results, rtypes):
    """A type in the store/state group that no relay, checkpoint, HTTP or
    config type refers to is persisted only in the SQLite store. Go starts
    from an empty store (flag day), so only what Go forgets to persist
    matters there, not names or emit policy."""
    by_name = defaultdict(list)
    for i, rt in enumerate(rtypes):
        by_name[rt["name"]].append(i)
    refs = defaultdict(set)
    for i, rt in enumerate(rtypes):
        texts = [f.get("type", "") for f in rt.get("fields", [])]
        for v in rt.get("variants", []):
            texts += [f.get("type", "") for f in v["fields"]]
        for t in texts:
            for name in re.findall(r"\b[A-Z][A-Za-z0-9_]*", t):
                for j in by_name.get(name, []):
                    refs[i].add(j)
        for k in ("from", "into", "try_from"):
            nm = rt["attrs"].get(k)
            if nm:
                for j in by_name.get(nm.split("::")[-1], []):
                    refs[i].add(j)
    reach = set()
    stack = [i for i, r in enumerate(results) if r["group"] in INTEROP_GROUPS]
    while stack:
        i = stack.pop()
        if i in reach:
            continue
        reach.add(i)
        stack.extend(refs[i])
    for i, r in enumerate(results):
        r["interop"] = i in reach
        r["store_only"] = r["group"] == "store/state" and i not in reach
        if r["store_only"]:
            keep = [x for x in r["diffs"] if x["cls"] in STORE_ONLY_KEEP]
            r["suppressed_store_only"] = len(r["diffs"]) - len(keep)
            r["diffs"] = keep
            if r["status"] == "differs" and not keep:
                r["status"] = "match"


def compare_type(rt, cands, go, rindex, manual_by_type):
    c = rust_container(rt)
    rec = {
        "crate": rt["crate"], "name": rt["name"], "kind": rt["shape"], "file": rt["file"],
        "line": rt["line"], "group": risk_group(rt["file"]), "ser": rt["ser"], "de": rt["de"],
        "manual": [m["trait"] for m in manual_by_type.get((rt["file"], rt["name"]), [])],
        "go": None, "match": None, "status": None, "diffs": [], "notes": [],
        "deny_unknown": c["deny"],
    }
    if c["proxy"]:
        rec["notes"].append("proxy:" + ",".join("%s=%s" % kv for kv in c["proxy_names"].items()))
    if rt.get("_rejected"):
        rec["notes"].append("rejected same-name Go types: " + ", ".join(rt["_rejected"][:3]))
    if rt.get("local"):
        # A function-local Rust type: look for any Go struct (anonymous or
        # local) in the crate's package that carries all of its keys.
        rk = set()
        if rt["shape"] == "struct":
            for f in field_keys(rt["fields"], c["rule_ser"], c["rule_de"]):
                if "ser" in f and not (f["skip_ser"] and f["skip_de"]):
                    rk.add(f["ser"] if not f["skip_ser"] else f["de"])
        else:
            for v in variants_of(rt, c):
                rk.add(v["ser"])
        hit = None
        for a in go.anon_structs:
            if a["dir"] in go_dirs_of(rt["crate"]) and rk and rk <= set(a["keys"]):
                hit = a
                break
        if hit is None and rk:
            for a in go.anon_structs:
                if rk <= set(a["keys"]):
                    hit = a
                    break
        rec["notes"].append("local type; keys %s" % sorted(rk))
        if hit:
            rec["status"] = "match"
            rec["match"] = "local-anon"
            rec["go"] = "%s (anonymous/local struct)" % hit["dir"]
            rec["go_loc"] = "%s:%d" % (hit["file"], hit["line"])
            return rec
    if not cands:
        rec["status"] = "missing"
        return rec
    g, how = cands[0]
    rec["go"] = "%s.%s" % (g["dir"], g["name"])
    rec["go_loc"] = "%s:%d" % (g["file"], g["line"])
    rec["match"] = how
    if len(cands) > 1:
        rec["notes"].append("other candidates: " + ", ".join("%s.%s" % (x[0]["dir"], x[0]["name"]) for x in cands[1:4]))
    if g["kind"] == "struct" and not any(k["tagged"] for k in go_keys(go, g)):
        for suffix in ("json", "wire", "raw", "record", "repr", "serde"):
            comp = go.by_dir_lower[g["dir"]].get(low(g["name"]) + suffix)
            if comp and comp["kind"] == "struct" and any(k["tagged"] for k in go_keys(go, comp)):
                rec["notes"].append("compared against companion wire type %s" % comp["name"])
                g = comp
                rec["go"] = "%s.%s" % (g["dir"], g["name"])
                rec["go_loc"] = "%s:%d" % (g["file"], g["line"])
                break
    customs = has_custom(g)
    rec["go_custom"] = customs
    if "into" in c["proxy"]:
        # `into = X` writes X's shape; X is a serde type compared on its own.
        rec["status"] = "proxy"
        return rec
    if c["proxy"]:
        rec["notes"].append("reads through %s (decode side only); writes its own fields" % c["proxy_names"])
    if rt["shape"] == "struct":
        if c["transparent"] or (len(rt["fields"]) == 1 and False):
            compare_newtype(rec, rt, g, go, c)
        else:
            compare_struct(rec, rt, g, go, c, rindex)
    elif rt["shape"] == "tuple":
        compare_tuple(rec, rt, g, go, c)
    elif rt["shape"] == "enum":
        compare_enum(rec, rt, g, go, c)
    else:
        rec["status"] = "match" if True else "?"
    EMIT = {"emit-policy", "emit-predicate", "option-vs-value", "variant-emit-policy", "key-only-in-go",
            "variant-field-only-in-go", "variant-only-in-go"}
    DECODE = {"alias-not-mirrored"}
    if not rt["ser"]:
        rec["diffs"] = [x for x in rec["diffs"] if x["cls"] not in EMIT]
    if not rt["de"]:
        rec["diffs"] = [x for x in rec["diffs"] if x["cls"] not in DECODE]
    if rec["status"] is None:
        rec["status"] = "differs" if rec["diffs"] else "match"
    return rec


def d(rec, cls, detail, **kw):
    rec["diffs"].append(dict(cls=cls, detail=detail, **kw))


def compare_newtype(rec, rt, g, go, c):
    if g["kind"] == "struct" and not has_custom(g) and any(k["tagged"] for k in go_keys(go, g)):
        d(rec, "representation", "Rust transparent/newtype serialises as its inner value; Go is a plain tagged object")


def compare_tuple(rec, rt, g, go, c):
    n = len(rt["fields"])
    if n == 1:
        if g["kind"] == "struct" and not has_custom(g) and any(k["tagged"] for k in go_keys(go, g)):
            d(rec, "representation", "Rust newtype serialises as its inner value; Go is a plain tagged object")
    else:
        if not has_custom(g):
            d(rec, "representation", "Rust tuple struct is a JSON array of %d; Go type has no custom marshalling" % n)


def expand_flatten(rfields, rt, rindex, depth=3, keep=frozenset()):
    """Replace `#[serde(flatten)] x: T` by T's own fields when T is a Rust
    serde struct we know; maps and Value stay as catch-alls."""
    out = []
    for f in rfields:
        if not f.get("flatten") or depth == 0 or f["rust"] in keep:
            out.append(f)
            continue
        ty = re.sub(r"^(Option<|Box<)+", "", f["type"]).rstrip(">")
        base = ty.split("<")[0].split("::")[-1]
        inner = [t for t in rindex.get(base, []) if t["shape"] == "struct" and not t["attrs"].get("flatten")]
        same_crate = [t for t in inner if t["crate"] == rt["crate"]]
        inner = same_crate or inner
        if len(inner) >= 1 and ty.split("<")[0].split("::")[-1] not in ("HashMap", "BTreeMap", "Map", "Value", "IndexMap"):
            ic = rust_container(inner[0])
            sub = field_keys(inner[0]["fields"], ic["rule_ser"], ic["rule_de"], ic["default"])
            for s_ in expand_flatten(sub, inner[0], rindex, depth - 1):
                s_ = dict(s_)
                s_["via_flatten"] = f["rust"]
                out.append(s_)
        else:
            out.append(f)
    return out


def compare_struct(rec, rt, g, go, c, rindex):
    customs = has_custom(g)
    hidden = {norm(f["name"]) for f in g.get("fields", [])} if g["kind"] == "struct" else set()
    base_fields = field_keys(rt["fields"], c["rule_ser"], c["rule_de"], c["default"])
    # A flatten field the Go type holds under the same name (even unexported)
    # next to custom marshalling is merged by hand there.
    keep = {f["rust"] for f in base_fields if f.get("flatten") and customs and norm(f["rust"]) in hidden}
    rfields = expand_flatten(base_fields, rt, rindex, keep=keep)
    if g["kind"] != "struct":
        # Named string/int/slice/map for a Rust struct.
        d(rec, "representation", "Rust struct; Go type is %s %s" % (g["kind"], g.get("underlying", "")))
        return
    gkeys = go_keys(go, g)
    flat_names = {norm(f["rust"]) for f in field_keys(rt["fields"], c["rule_ser"], c["rule_de"]) if f.get("flatten")}
    gkeys = [k for k in gkeys if not k.get("flatten_dash") or norm(k["via"]) in flat_names]
    tagged_any = any(k["tagged"] for k in gkeys)
    opaque = (customs or not tagged_any) and not tagged_any
    pool = go_name_pool(go, g)
    gmap = {}
    for k in gkeys:
        gmap.setdefault(k["key"], k)
    rec["rust_keys"] = len(rfields)
    rec["go_keys"] = len(gkeys)
    if opaque:
        rec["notes"].append("custom:%s opaque" % ",".join(customs))
        rec["custom_opaque"] = True
    rser = [f for f in rfields if "ser" in f]
    handled = set()
    for f in rser:
        if f["flatten"]:
            continue
        if f["skip_ser"] and f["skip_de"]:
            k = gmap.get(f["ser"])
            if k and not opaque:
                d(rec, "go-extra-key", "Rust skips `%s` (serde skip); Go has it as `%s`" % (f["rust"], k["field"]),
                  key=f["ser"], risk="gap-or-internal")
            continue
        key = f["ser"]
        k = gmap.get(key)
        if k is None and f["de"] != key:
            k = gmap.get(f["de"])
        if k is None and customs and norm(f["rust"]) in hidden and not f.get("flatten"):
            rec.setdefault("custom_covered", []).append(key + " (unexported field)")
            continue
        if k is None and customs:
            u = find_untagged(gkeys, key)
            if u is not None:
                if key in pool or f["de"] in pool:
                    handled.add(u["key"])
                    rec.setdefault("custom_covered", []).append(key)
                    continue
                d(rec, "key-name", "Rust key `%s` maps to untagged Go field `%s` but the key is not in the custom marshalling code" % (key, u["field"]), key=key)
                handled.add(u["key"])
                continue
        if k is None:
            if opaque or customs or not tagged_any:
                if key in pool or f["de"] in pool:
                    rec.setdefault("custom_covered", []).append(key)
                    continue
            alt = [x for x in gkeys if re.sub(r"[_\-]", "", low(x["key"])) == re.sub(r"[_\-]", "", low(key))]
            if f["skip_ser"]:
                continue
            if alt:
                d(rec, "key-name", "Rust `%s` is `%s` in Go" % (key, alt[0]["key"]), key=key, go_key=alt[0]["key"])
                handled.add(alt[0]["key"])
            else:
                d(rec, "key-missing-in-go", "Rust key `%s` (field `%s`, %s) has no Go field" % (key, f["rust"], f["type"]),
                  key=key, rust_type=f["type"], skip_if=f["skip_if"])
            continue
        handled.add(k["key"])
        # emit policy
        r_skip = bool(f["skip_if"]) or f["skip_ser"]
        g_omit = k["omitempty"] or k["omitzero"]
        if f["skip_ser"] and not f["skip_de"]:
            if not g_omit:
                d(rec, "emit-policy", "Rust never writes `%s` (skip_serializing); Go writes it" % key, key=key)
        elif f["skip_if"] and not g_omit:
            d(rec, "emit-policy", "Rust omits `%s` when `%s`; Go always writes it" % (key, f["skip_if"]), key=key,
              rust_pred=f["skip_if"], go_type=k["type"], direction="rust-omits-go-writes")
        elif not f["skip_if"] and g_omit:
            d(rec, "emit-policy", "Rust always writes `%s`; Go omits it when empty (%s)" % (key, "omitzero" if k["omitzero"] else "omitempty"),
              key=key, go_type=k["type"], direction="rust-writes-go-omits")
        elif f["skip_if"] and g_omit:
            pc, gc = pred_class(f["skip_if"]), go_type_class(k["type"])
            if pc and gc and pc != "custom" and gc != "custom" and pc != gc:
                d(rec, "emit-predicate", "`%s`: Rust skips on %s (%s); Go %s on Go type `%s` (%s)" % (
                    key, pc, f["skip_if"], "omitempty" if k["omitempty"] else "omitzero", k["type"], gc),
                  key=key, rust_pred=f["skip_if"], go_type=k["type"])
        # optionality
        if not f["skip_if"] and not g_omit and not f["custom"]:
            gc = go_type_class(k["type"])
            if f["option"] and gc in ("zero", "false") or (f["option"] and k["type"] == "string"):
                d(rec, "option-vs-value", "Rust Option `%s` (%s) writes null when absent; Go `%s` writes a zero value" % (key, f["type"], k["type"]),
                  key=key, rust_type=f["type"], go_type=k["type"])
            elif (not f["option"]) and k["type"].startswith("*") and not f["type"].startswith("Box<") and not f["custom"] and not f["borrowed"]:
                d(rec, "option-vs-value", "Rust `%s` (%s) never null; Go `%s` can write null" % (key, f["type"], k["type"]),
                  key=key, rust_type=f["type"], go_type=k["type"])
        # coarse type class
        if not f["custom"] and not f.get("flatten") and k["type"] != "?":
            rb, gb = rust_basic(f["type"]), go_basic(k["type"], go, g)
            if rb and gb:
                if rb[0] != gb[0] and not (rb[0] in ("list", "bytes") and gb[0] in ("list", "bytes", "string")):
                    d(rec, "type-class", "`%s`: Rust %s (%s) vs Go %s (%s)" % (key, rb[0], f["type"], gb[0], k["type"]), key=key,
                      rust_type=f["type"], go_type=k["type"])
                elif rb[0] == "int":
                    (rw, rs), (gw, gs) = rb[1], gb[1]
                    # usize/isize and u128 map to Go int/int64 by the port's
                    # convention (counts and microsecond durations).
                    if (rw >= 64 and gw >= 64 and rs == gs) or (rw >= 64 and gw >= 64 and not rs and gs and rw == 64):
                        pass
                    elif rw == 128 and gw >= 64:
                        pass
                    elif gw < rw or rs != gs:
                        d(rec, "type-class", "`%s`: Rust %s vs Go %s differ in width/sign" % (key, f["type"], k["type"]), key=key,
                          rust_type=f["type"], go_type=k["type"])
        # toml tag vs json tag
        if k.get("toml") and k["toml"] != k["key"]:
            d(rec, "toml-json-name", "Go json name `%s` differs from toml name `%s`" % (k["key"], k["toml"]), key=key)
        # rename between ser/de
        if f["ser"] != f["de"] and not f["skip_de"]:
            rec.setdefault("notes", []).append("ser/de names differ for %s: %s/%s" % (f["rust"], f["ser"], f["de"]))
        if f["alias"] and not customs:
            d(rec, "alias-not-mirrored", "Rust alias %s on `%s`; Go decodes only `%s`" % (f["alias"], key, k["key"]), key=key,
              aliases=f["alias"])
        if f["custom"]:
            rec.setdefault("field_custom", []).append("%s:%s" % (key, "+".join(f["custom"])))
    # flatten
    for f in rfields:
        if f.get("flatten"):
            ty = re.sub(r"^(Option<|Box<)", "", f["type"]).rstrip(">")
            base = ty.split("<")[0].split("::")[-1]
            emb = [x for x in gkeys if x.get("embedded") or x.get("via")]
            catch = base in ("HashMap", "BTreeMap", "Map", "Value", "IndexMap")
            inner_ok = False
            for gf in g.get("fields", []):
                if gf["embedded"] and low(gf["type"].lstrip("*").split(".")[-1]) == low(base):
                    inner_ok = True
            if customs and not inner_ok:
                rec["notes"].append("flatten %s: custom marshalling, not verified" % f["rust"])
            elif not inner_ok:
                rec.setdefault("flatten_unmatched", []).append(f["rust"])
                d(rec, "flatten-not-mirrored", "Rust flattens `%s` (%s); Go has no embedded counterpart" % (f["rust"], f["type"]),
                  rust_field=f["rust"], rust_type=f["type"], catch_all=catch)
            else:
                # the inner fields are compared when the inner type is compared
                pass
    # Go-only keys
    rkeyset = {f["ser"] for f in rser} | {f["de"] for f in rser}
    flat_rust = [f for f in rfields if f.get("flatten")]
    for k in gkeys:
        if opaque or keep:
            break
        if k["key"] in rkeyset or k["key"] in handled:
            continue
        if any(a == k["key"] for f in rser for a in f["alias"]):
            continue
        if k.get("via") and flat_rust:
            continue
        if flat_rust and low(k["type"].lstrip("*")) in ("map[string]any", "json.rawmessage", "map[string]json.rawmessage"):
            continue
        d(rec, "key-only-in-go", "Go key `%s` (field `%s`, %s) has no Rust field" % (k["key"], k["field"], k["type"]),
          key=k["key"], go_type=k["type"])
    # member order: serde writes struct fields in declaration order; a Go
    # encoder writes tag order. The order is part of the bytes and digests.
    if rt["ser"] and not any(f.get("flatten") for f in rfields) and not keep and not g.get("marshal_fields"):
        mirror_fields = []
        if customs and g.get("marshal_anon"):
            mirror_fields = [parse_tag(f["tag"], "json") for f in g["marshal_anon"]]
        for ref in g.get("marshal_refs", []):
            rt_ = go.by_dir_name.get((g["dir"], ref))
            if rt_ and re.fullmatch(re.escape(low(g["name"])) + r"(wire|wireout|json|jsonwire|raw|record|repr|mirror|serialize|output)", low(ref)):
                mirror_fields = [parse_tag(f["tag"], "json") for f in rt_.get("fields", [])]
        if mirror_fields:
            go_order = [t["name"] for t in mirror_fields if t and t["name"] and t["name"] != "-"]
        else:
            go_order = [k["key"] for k in gkeys if not k.get("via")]
        rust_order = [f["ser"] for f in rser if not f["skip_ser"]]
        common = [k for k in rust_order if k in go_order]
        gcommon = [k for k in go_order if k in set(common)]
        if len(common) >= 2 and common != gcommon and len(set(go_order)) == len(go_order):
            i = next(i for i, (a, b) in enumerate(zip(common, gcommon)) if a != b)
            d(rec, "key-order", "Rust writes `%s` before `%s`; Go writes `%s` first (first mismatch at position %d)" % (
                common[i], common[i + 1] if i + 1 < len(common) else "", gcommon[i], i + 1), rust_order=common, go_order=gcommon)
    # container-level
    if c["deny"] and not deny_mirrored(g):
        rec["deny_not_mirrored"] = True


def deny_mirrored(g):
    for call in g.get("decode_calls", []):
        low_ = call.lower()
        if call == "DisallowUnknownFields" or "rejectunknown" in low_ or "disallow" in low_ or "deny" in low_:
            return True
        if ("strict" in low_ or "decode" in low_) and call.endswith("(true)"):
            return True
    return False


def compare_enum(rec, rt, g, go, c):
    repr_ = rust_repr(c)
    rec["repr"] = repr_
    variants = variants_of(rt, c)
    rec["variants"] = len(variants)
    customs = has_custom(g)
    pool = go_name_pool(go, g)
    file_pool = set(go.file_lits.get(g["file"], []))
    all_unit = all(v["kind"] == "unit" for v in variants)
    rec["unit_only"] = all_unit
    # ---- collect Go variants
    gvariants = {}
    if g["kind"] == "interface":
        meths = {m for m in g.get("iface_methods", []) if m[:1].islower()}
        for t in go.by_dir[g["dir"]]:
            if t is g:
                continue
            if meths and meths & set(t.get("methods", [])):
                gvariants[t["name"]] = t
            elif not meths and low(t["name"]).startswith(low(g["name"])) and t["kind"] == "struct":
                gvariants[t["name"]] = t
        rec["go_shape"] = "interface+%d variant types" % len(gvariants)
    elif g["kind"] == "named":
        rec["go_shape"] = "named %s, %d consts" % (g.get("underlying", ""), len(g.get("consts", [])))
    else:
        rec["go_shape"] = "struct"
        # struct that carries a kind: variants may be separate types named after variants
    for vt in gvariants.values():
        pool = pool | go_name_pool(go, vt)
    # ---- wire names
    str_consts = {x["value"] for x in g.get("consts", []) if isinstance(x.get("value"), str)}
    for v in variants:
        if repr_ == "untagged" or v["untagged"]:
            continue
        if v["skip_ser"] and v["skip_de"]:
            continue
        names = [v["ser"]] if not v["skip_ser"] else []
        if v["de"] != v["ser"] and not v["skip_de"]:
            names.append(v["de"])
        for al in v["alias"]:
            if al not in pool and al not in file_pool:
                d(rec, "alias-not-mirrored", "Rust variant `%s` alias `%s` not found in Go literals for `%s`" % (v["rust"], al, g["name"]),
                  variant=v["rust"], wire=al)
        for n in names:
            if all_unit and g["kind"] == "named" and str_consts:
                if n not in str_consts:
                    if n in pool or n in file_pool:
                        continue
                    d(rec, "variant-name", "Rust wire name `%s` (variant %s) is not a Go constant value" % (n, v["rust"]),
                      variant=v["rust"], wire=n)
                continue
            if n in pool:
                continue
            if n in file_pool:
                rec.setdefault("weak_variant_names", []).append(n)
                continue
            # variant type name check (interface form without literals: wire comes from tag)
            d(rec, "variant-name", "Rust wire name `%s` (variant %s) not found in Go literals for `%s`" % (n, v["rust"], g["name"]),
              variant=v["rust"], wire=n)
    # Go-only constant values for unit enums
    if all_unit and g["kind"] == "named" and str_consts:
        rnames = set()
        for v in variants:
            rnames |= {v["ser"], v["de"], *v["alias"]}
        for x in sorted(str_consts - rnames):
            d(rec, "variant-only-in-go", "Go constant value `%s` has no Rust variant" % x, wire=x)
        if len(str_consts) < len([v for v in variants if not (v["skip_ser"] and v["skip_de"])]) - 0 and False:
            pass
    # tag and content names
    if repr_ in ("internal", "adjacent") and (not customs or True):
        tags = [c["tag"]] + ([c["content"]] if c["content"] else [])
        for tg in tags:
            if tg and tg not in pool:
                if tg in file_pool:
                    rec.setdefault("weak_variant_names", []).append("tag:" + tg)
                else:
                    d(rec, "representation", "Rust %s tag/content key `%s` not found in Go literals/tags" % (repr_, tg), key=tg)
    if repr_ == "untagged" and not customs and g["kind"] != "interface":
        d(rec, "representation", "Rust untagged enum; Go type has no custom marshalling")
    if not all_unit and g["kind"] == "named" and not customs:
        d(rec, "representation", "Rust enum has data variants; Go type is a plain named %s" % g.get("underlying", ""))
    if not all_unit and g["kind"] == "struct" and not customs and not gvariants and repr_ != "untagged":
        d(rec, "representation", "Rust enum has data variants; Go type is a plain struct without custom marshalling")
    # ---- variant fields
    if not all_unit and gvariants:
        lowmap = {low(n): t for n, t in gvariants.items()}
        matched_go = set()
        for v in variants:
            gt = None
            for cn in (g["name"] + v["rust"], v["rust"], g["name"] + "".join(w for w in re.findall(r"[A-Z][a-z0-9]*", v["rust"]))):
                gt = lowmap.get(low(cn))
                if gt:
                    break
            if gt is None:
                suffix = [t for n, t in gvariants.items() if low(n).endswith(low(v["rust"]))]
                gt = suffix[0] if len(suffix) == 1 else None
            if v["skip_ser"] and v["skip_de"]:
                if gt is not None:
                    matched_go.add(gt["name"])
                continue
            if gt is None:
                d(rec, "variant-type-missing", "Rust variant `%s` has no Go variant type among %s" % (v["rust"], sorted(gvariants)[:8]),
                  variant=v["rust"])
                continue
            matched_go.add(gt["name"])
            compare_variant_fields(rec, v, gt, go, repr_, pool, (c["tag"], c["content"]), not rec["ser"])
        for extra in sorted(n for n in set(gvariants) - matched_go if low(n).startswith(low(g["name"]))):
            d(rec, "variant-only-in-go", "Go variant type `%s` has no Rust variant" % extra, variant=extra)
    elif not all_unit and g["kind"] == "struct" and not gvariants:
        # Kind-carrying struct: only check field key names via pool
        for v in variants:
            for f in v["fields"]:
                if "ser" in f and f["kind"] if False else ("ser" in f):
                    if f["flatten"] or f["skip_ser"]:
                        continue
                    if f["ser"] not in pool and f["ser"] not in file_pool and v["kind"] == "struct":
                        d(rec, "variant-field-missing", "variant `%s` field key `%s` not found in Go literals/fields of `%s`" % (v["rust"], f["ser"], g["name"]),
                          variant=v["rust"], key=f["ser"])
    elif not all_unit and g["kind"] == "named":
        pass
    if c["deny"] and not deny_mirrored(g):
        rec["deny_not_mirrored"] = True
    for dd in rec["diffs"][:0]:
        pass


def compare_variant_fields(rec, v, gt, go, repr_, outer_pool=frozenset(), tagkeys=(), de_only=False):
    if v["kind"] == "unit":
        return
    if gt["kind"] != "struct":
        # named type wrapping the payload (newtype variant)
        return
    gkeys = go_keys(go, gt)
    gmap = {}
    for k in gkeys:
        gmap.setdefault(k["key"], k)
    customs = has_custom(gt)
    pool = go_name_pool(go, gt)
    if v["kind"] == "tuple":
        # newtype variant: payload fields are the inner struct's; cannot map by name here
        rec.setdefault("notes", []).append("variant %s is a tuple/newtype variant (%d fields); Go %s keys %d" % (
            v["rust"], len(v["fields"]), gt["name"], len(gkeys)))
        return
    for f in v["fields"]:
        if "ser" not in f or f["flatten"]:
            continue
        if f["skip_ser"] and f["skip_de"]:
            continue
        k = gmap.get(f["ser"])
        if k is None and any(norm(gf["name"]) == norm(f["rust"]) for gf in gt.get("fields", [])) and \
                (f["ser"] in outer_pool or f["ser"] in pool or customs):
            # unexported or untagged Go field named like the Rust one; the
            # marshaller writes it.
            continue
        if k is None:
            u = find_untagged(gkeys, f["ser"])
            if u is not None and (f["ser"] in outer_pool or f["ser"] in pool):
                rec.setdefault("custom_covered", []).append("%s.%s" % (v["rust"], f["ser"]))
                continue
            if u is not None:
                d(rec, "variant-field-missing", "variant `%s`: Rust key `%s` maps to untagged Go field `%s` but the key is not in the custom marshalling code of `%s`" % (v["rust"], f["ser"], u["field"], gt["name"]), variant=v["rust"], key=f["ser"])
                continue
            if f["ser"] in pool and customs:
                continue
            if f["ser"] in outer_pool:
                rec.setdefault("custom_covered", []).append("%s.%s" % (v["rust"], f["ser"]))
                continue
            if f["skip_ser"]:
                continue
            d(rec, "variant-field-missing", "variant `%s`: Rust key `%s` (%s) has no field in Go `%s`" % (v["rust"], f["ser"], f["type"], gt["name"]),
              variant=v["rust"], key=f["ser"], rust_type=f["type"])
            continue
        r_skip = bool(f["skip_if"])
        g_omit = k["omitempty"] or k["omitzero"]
        if f["skip_if"] and not g_omit:
            d(rec, "variant-emit-policy", "variant `%s`: Rust omits `%s` when `%s`; Go `%s` always writes it" % (v["rust"], f["ser"], f["skip_if"], gt["name"]),
              variant=v["rust"], key=f["ser"])
        elif not f["skip_if"] and g_omit:
            d(rec, "variant-emit-policy", "variant `%s`: Rust always writes `%s`; Go `%s` omits when empty" % (v["rust"], f["ser"], gt["name"]),
              variant=v["rust"], key=f["ser"], go_type=k["type"])
    rkeys = {f["ser"] for f in v["fields"] if "ser" in f} | {f["de"] for f in v["fields"] if "de" in f}
    for k in gkeys:
        if not k["tagged"] and any(norm(k["field"]) == norm(x) for x in rkeys):
            continue
        if k["key"] in rkeys or k["key"] in tagkeys or (repr_ in ("internal", "adjacent") and k["key"] in ("type", "content", "url")):
            continue
        if any(f["flatten"] for f in v["fields"] if "flatten" in f):
            continue
        d(rec, "variant-field-only-in-go", "variant `%s`: Go `%s` key `%s` (%s) has no Rust field" % (v["rust"], gt["name"], k["key"], k["type"]),
          variant=v["rust"], key=k["key"])


def load_verdicts():
    path = os.environ.get("PARITY_VERDICTS") or os.path.join(os.path.dirname(os.path.abspath(__file__)), "verdicts.json")
    if os.path.exists(path):
        return json.load(open(path))
    return {"verdicts": {}, "hand_read": []}


DISCRIMINATOR_FIELDS = ("variant", "key", "wire", "go_key", "rust_field", "rust_pred", "skip_if", "rust_type",
                        "go_type", "direction", "aliases", "rust_order", "go_order")


def discriminator(dd):
    """What a finding concerns: the field, variant or key and the observed Rust
    and Go values that define it. A verdict is keyed by this, so a new
    difference of the same class on the same type is not covered by it."""
    parts = []
    for name in DISCRIMINATOR_FIELDS:
        value = dd.get(name)
        if value is None:
            continue
        if isinstance(value, (list, tuple)):
            value = ",".join(str(v) for v in value)
        parts.append("%s=%s" % (name, value))
    return "; ".join(parts) if parts else "detail=" + dd["detail"]


def finding_keys(r):
    out = []
    if r["status"] == "missing":
        out.append(("%s::%s::missing-type" % (r["file"], r["name"]), "missing-type", "no Go counterpart found"))
    for dd in r["diffs"]:
        out.append(("%s::%s::%s::%s" % (r["file"], r["name"], dd["cls"], discriminator(dd)), dd["cls"], dd["detail"]))
    return out


def write_summary(results, rust, go, out_dir):
    ver = load_verdicts()
    verdicts, hand_read = ver["verdicts"], set(ver.get("hand_read", []))
    lines = ["Rust commit: %s (go/RUST_TARGET)" % rust.get("rust_commit", "unknown"), ""]
    per_crate = defaultdict(Counter)
    for r in results:
        pc = per_crate[r["crate"]]
        pc["types"] += 1
        fk = finding_keys(r)
        unresolved = [k for k in fk if k[0] not in verdicts]
        confirmed = [k for k in fk if verdicts.get(k[0], {}).get("verdict") == "confirmed"]
        r["findings"] = [{"key": k, "class": cls, "detail": det, "verdict": verdicts.get(k, {}).get("verdict", "UNVERIFIED"),
                          "note": verdicts.get(k, {}).get("note", "")} for k, cls, det in fk]
        if r["status"] == "missing":
            pc["missing"] += 1
        elif r["status"] == "proxy":
            pc["proxy"] += 1
        elif not fk:
            pc["matched"] += 1
        else:
            pc["differs"] += 1
        pc["unverified"] += len(unresolved)
        pc["confirmed"] += len(confirmed)
        if r.get("go_custom") or r.get("go_shape", "").startswith("interface"):
            pc["custom"] += 1
            if "%s::%s" % (r["file"], r["name"]) in hand_read:
                pc["hand_read"] += 1
        if r["deny_unknown"]:
            pc["deny"] += 1
            if r.get("deny_not_mirrored"):
                pc["deny_unseen"] += 1
        if r.get("store_only"):
            pc["store_only"] += 1
    lines.append("| crate | serde types | matched | differing (after verdicts: confirmed) | missing type | proxy | custom Go (hand-read) | deny_unknown_fields (no Go evidence) | store-only |")
    lines.append("|---|---|---|---|---|---|---|---|---|")
    tot = Counter()
    for crate in sorted(per_crate):
        c_ = per_crate[crate]
        lines.append("| %s | %d | %d | %d (%d) | %d | %d | %d (%d) | %d (%d) | %d |" % (
            crate, c_["types"], c_["matched"], c_["differs"], c_["confirmed"], c_["missing"], c_["proxy"],
            c_["custom"], c_["hand_read"], c_["deny"], c_["deny_unseen"], c_["store_only"]))
        tot.update(c_)
    lines.append("| **total** | %d | %d | %d (%d) | %d | %d | %d (%d) | %d (%d) | %d |" % (
        tot["types"], tot["matched"], tot["differs"], tot["confirmed"], tot["missing"], tot["proxy"],
        tot["custom"], tot["hand_read"], tot["deny"], tot["deny_unseen"], tot["store_only"]))
    lines.append("")
    allcls = Counter()
    for r in results:
        for dd in r["diffs"]:
            allcls[dd["cls"]] += 1
    lines.append("Raw difference classes after filters: " + ", ".join("%s=%d" % kv for kv in allcls.most_common()))
    lines.append("")
    unresolved_all = [(r, f) for r in results for f in r["findings"] if f["verdict"] == "UNVERIFIED"]
    lines.append("## Findings without a verdict: %d" % len(unresolved_all))
    for r, f in unresolved_all:
        lines.append("- `%s` (%s, %s:%d): %s" % (f["key"], r["group"], r["file"], r["line"], f["detail"]))
    lines.append("")
    lines.append("## Findings with a verdict")
    for r in results:
        for f in r["findings"]:
            if f["verdict"] != "UNVERIFIED":
                lines.append("- [%s] `%s`: %s" % (f["verdict"], f["key"], f["note"]))
    lines.append("")
    live = {f["key"] for r in results for f in r["findings"]}
    stale = sorted(k for k in verdicts if k not in live)
    lines.append("## Stale verdicts (the discrepancy is gone; delete the entry): %d" % len(stale))
    for k in stale:
        lines.append("- `%s`" % k)
    lines.append("")
    cov = [r for r in results if r.get("custom_covered")]
    lines.append("## Types whose keys are covered only by name (unexported or untagged Go fields, or literals): %d" % len(cov))
    for r in cov:
        lines.append("- %s::%s -> %s: %s" % (r["file"], r["name"], r["go"], ", ".join(r["custom_covered"][:8])))
    weak = [r for r in results if r.get("weak_variant_names")]
    lines.append("")
    lines.append("## Types whose variant names appear only elsewhere in the same Go file: %d" % len(weak))
    for r in weak:
        lines.append("- %s::%s -> %s: %s" % (r["file"], r["name"], r["go"], ", ".join(r["weak_variant_names"][:8])))
    open(os.path.join(out_dir, "summary.md"), "w").write("\n".join(lines) + "\n")
    unresolved_n = len(unresolved_all)
    return unresolved_n, len(stale)


if __name__ == "__main__":
    main()
