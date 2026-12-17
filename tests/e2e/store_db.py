"""The daemon's store, read and changed from a test through `mj database psql`.

`connect` is shaped like `sqlite3.connect`, which these tests used when the
store was a SQLite file: `?` parameters, `fetchone`, `fetchall`, `rowcount`.
Each statement runs on its own and is committed at once. Values come back as
JSON has them, so a BYTEA column needs `mj_path(column)` and a JSON column is
read with `mj_json(column)`.
"""

from __future__ import annotations

import json
import subprocess

# A parsed JSON object as its pairs, because a row can hold two columns of one
# name.
_Pairs = type("_Pairs", (list,), {})


class StoreError(RuntimeError):
    """A statement that the database or `mj` refused."""


def literal(value: object) -> str:
    if value is None:
        return "NULL"
    if isinstance(value, bool):
        return str(int(value))
    if isinstance(value, (int, float)):
        return str(value)
    if isinstance(value, bytes):
        return f"'\\x{value.hex()}'::bytea"
    return "'" + str(value).replace("'", "''") + "'"


def bind(sql: str, parameters) -> str:
    """Put the parameters in the place of each `?` outside quotes."""
    parts = sql.split("'")
    values = iter(parameters)
    for index in range(0, len(parts), 2):
        pieces = parts[index].split("?")
        parts[index] = pieces[0] + "".join(literal(next(values)) + piece for piece in pieces[1:])
    if next(values, None) is not None:
        raise ValueError(f"more parameters than placeholders: {sql}")
    return "'".join(parts)


class Result:
    def __init__(self, rows: list[tuple], rowcount: int):
        self.rows, self.rowcount = rows, rowcount

    def __iter__(self):
        return iter(self.rows)

    def fetchall(self) -> list[tuple]:
        return self.rows

    def fetchone(self) -> tuple | None:
        return self.rows[0] if self.rows else None


class Store:
    def __init__(self, mj: list[str], env: dict[str, str]):
        self.mj, self.env = [str(word) for word in mj], env

    def __enter__(self) -> Store:
        return self

    def __exit__(self, *_error) -> None:
        pass

    def close(self) -> None:
        pass

    def _psql(self, *statements: str) -> str:
        command = [*self.mj, "database", "psql", "--no-psqlrc", "--quiet", "--no-align", "--tuples-only",
                   "--set=ON_ERROR_STOP=1"]
        # One statement can hold more than an argument may.
        run = subprocess.run(command, env=self.env, input=";\n".join(statements) + ";\n",
                             text=True, capture_output=True, timeout=120)
        if run.returncode:
            raise StoreError(f"{statements[-1]}: {run.stderr.strip() or run.stdout.strip()}")
        return run.stdout

    def execute(self, sql: str, parameters=()) -> Result:
        statement = bind(sql, parameters).strip().rstrip(";")
        if statement.split(None, 1)[0].upper() in ("SELECT", "WITH"):
            lines = self._psql(f"SELECT row_to_json(found) FROM ({statement}) AS found").splitlines()
            rows = [tuple(value for _, value in json.loads(line, object_pairs_hook=_Pairs)) for line in lines]
            return Result([tuple(_plain(value) for value in row) for row in rows], len(rows))
        changed = self._psql("SET default_transaction_read_only = off",
                             f"WITH changed AS ({statement} RETURNING 1) SELECT count(*) FROM changed")
        return Result([], int(changed.strip()))

    def script(self, statements: str) -> None:
        """Run statements that return nothing, such as the ones that make a trigger."""
        self._psql("SET default_transaction_read_only = off", statements.strip().rstrip(";"))


def _plain(value):
    """A JSON value with its objects as dictionaries again."""
    if isinstance(value, _Pairs):
        return {key: _plain(item) for key, item in value}
    if isinstance(value, list):
        return [_plain(item) for item in value]
    return value


def connect(mj: list[str], env: dict[str, str]) -> Store:
    """The store of the instance that `mj` and `env` select."""
    return Store(mj, env)
