"""Read a checkpoint from an isolated test instance."""

import hashlib
import json
import sqlite3


def read_mirror(data, session_id, *, live=False):
    """Return generation, build, manifest and seal from the same publication.

    Only a live poll may follow a publication that overtook the file read.
    """
    def current():
        with sqlite3.connect(f"file:{data / 'mj.sqlite3'}?mode=ro", uri=True) as db:
            return db.execute("""
                SELECT m.generation, m.build_dir, m.manifest_sha256, m.manifest_json,
                    EXISTS(SELECT 1 FROM session_mirror_seals s
                           WHERE s.session_id=m.session_id AND s.generation=m.generation)
                FROM session_mirrors m WHERE m.session_id=?""", (session_id,)).fetchone()

    row = current()
    while row is not None:
        generation, build, digest, inline, sealed = row
        if digest is None:
            raw = inline
        else:
            try:
                raw = (data / "session-mirrors" / session_id / build / "manifest.json").read_bytes()
            except FileNotFoundError:
                if not live or not (row := current()) or row[0] <= generation:
                    raise
                continue
            if hashlib.sha256(raw).hexdigest() != digest or inline:
                raise ValueError(f"invalid published manifest for {session_id}/{build}")
        return generation, build, json.loads(raw), sealed
    return None
