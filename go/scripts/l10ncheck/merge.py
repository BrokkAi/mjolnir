#!/usr/bin/env python3
"""Git merge driver for the translation catalogs.

Two changes that add messages next to each other in a catalog conflict as
text although they do not conflict as catalogs. This merges a catalog entry
by entry: an entry one side changed takes that side; an entry both changed
the same way takes it; the files that use a message (source.json's "in")
are the union of both sides. When both sides give one message different
translations, the result keeps ours, lists each such message, and exits 1 so
Git marks the file conflicted for a person to choose.

Install once per clone (the repository's .gitattributes names the driver):

    git config merge.l10n-catalog.name "translation catalog"
    git config merge.l10n-catalog.driver "python3 go/scripts/l10ncheck/merge.py %O %A %B"

Usage: merge.py BASE OURS THEIRS; the result is written to OURS.
"""

import json
import sys

MISSING = object()


def load(path):
    with open(path, encoding="utf-8") as file:
        text = file.read()
    return json.loads(text) if text.strip() else {}


def entries(catalog):
    """Every entry of a catalog, keyed by (section, context, message)."""
    flat = {}
    for key, value in catalog.items():
        if key == "messages":
            for message, entry in value.items():
                flat[("messages", "", message)] = entry
        elif key == "contexts":
            for context, messages in value.items():
                for message, entry in messages.items():
                    flat[("contexts", context, message)] = entry
        else:
            flat[(key, "", "")] = value
    return flat


def unflatten(flat):
    catalog = {"messages": {}, "contexts": {}}
    for (section, context, message), value in flat.items():
        if section == "messages":
            catalog["messages"][message] = value
        elif section == "contexts":
            catalog["contexts"].setdefault(context, {})[message] = value
        else:
            catalog[section] = value
    return catalog


def merge_entry(base, ours, theirs):
    """The merged entry, or None and the two sides when they conflict."""
    if ours == theirs:
        return ours, None
    if ours == base:
        return theirs, None
    if theirs == base:
        return ours, None
    # source.json: the files that use a message are both sides' files.
    if isinstance(ours, dict) and isinstance(theirs, dict) and "in" in ours and "in" in theirs:
        if ours.get("other") == theirs.get("other"):
            merged = dict(ours)
            merged["in"] = sorted(set(ours["in"]) | set(theirs["in"]))
            return merged, None
    if ours is MISSING:
        return theirs, None
    if theirs is MISSING:
        return ours, None
    return ours, (ours, theirs)


def main():
    if len(sys.argv) != 4:
        sys.exit("usage: merge.py BASE OURS THEIRS")
    base_path, ours_path, theirs_path = sys.argv[1:]
    try:
        base, ours, theirs = (entries(load(path)) for path in (base_path, ours_path, theirs_path))
    except (OSError, ValueError) as error:
        print(f"translation catalog merge: {error}; leaving the text merge to Git", file=sys.stderr)
        sys.exit(1)
    merged, conflicts = {}, []
    for key in sorted(set(base) | set(ours) | set(theirs), key=lambda k: (k[0], k[1], k[2])):
        value, conflict = merge_entry(base.get(key, MISSING), ours.get(key, MISSING), theirs.get(key, MISSING))
        if value is not MISSING:
            merged[key] = value
        if conflict:
            conflicts.append((key, conflict))
    with open(ours_path, "w", encoding="utf-8") as file:
        file.write(json.dumps(unflatten(merged), ensure_ascii=False, indent=2, sort_keys=True) + "\n")
    for (section, context, message), (ours_value, theirs_value) in conflicts:
        where = f" in the context {context!r}" if context else ""
        print(
            f"translation catalog merge: {message!r}{where} is {json.dumps(ours_value, ensure_ascii=False)} "
            f"on our side and {json.dumps(theirs_value, ensure_ascii=False)} on theirs; kept ours",
            file=sys.stderr,
        )
    sys.exit(1 if conflicts else 0)


if __name__ == "__main__":
    main()
