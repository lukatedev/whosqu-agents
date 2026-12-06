"""Prepare cutover and rollback copies inside an isolated scratch workspace."""

import argparse
import fcntl
import json
import os
import re
import secrets
import shutil
import sqlite3
import stat
import subprocess
import sys
import tempfile
from contextlib import closing, contextmanager
from pathlib import Path

LEDGER = "privacy-ledger.jsonl"
PENDING = ".restore-pending"
SCRATCH = Path("/tmp")


def safe_tree(root):
    """Check the complete tree before any copy or command can follow a path."""
    with Path("/proc/self/mountinfo").open() as mounts:
        for line in mounts:
            mount = line.split()[4]
            path = Path(re.sub(r"\\([0-7]{3})", lambda m: chr(int(m[1], 8)), mount))
            if path == root or root in path.parents:
                raise ValueError("mounted paths are forbidden in a shadow workspace")

    for path in [root, *root.rglob("*")]:
        info = path.lstat()
        if info.st_uid != os.getuid() or not (
            stat.S_ISDIR(info.st_mode)
            or (stat.S_ISREG(info.st_mode) and info.st_nlink == 1)
        ):
            raise ValueError(
                "shadow workspaces require owned directories and regular single-link files"
            )


def workspace(raw):
    path = Path(raw)
    if (
        not re.fullmatch(r"whosqu-shadow\.[A-Za-z0-9_]+", path.name)
        or path.parent != SCRATCH
        or path.resolve(strict=True) != path
        or not path.is_dir()
        or stat.S_IMODE(path.stat().st_mode) != 0o700
    ):
        raise ValueError("use the private /tmp workspace from shadow-cutover.sh init")
    safe_tree(path)
    if (path / ".shadow-workspace").read_text() != "whosqu shadow workspace v1\n":
        raise ValueError("unrecognized shadow workspace")
    return path


@contextmanager
def lock(root):
    with (root / ".shadow-workspace").open("rb") as marker:
        fcntl.flock(marker, fcntl.LOCK_EX | fcntl.LOCK_NB)
        yield


def refuse_existing(path):
    if path.exists() or path.is_symlink():
        raise ValueError(f"{path.name} already exists")


def omit_credentials(_dir, names):
    env_prefix = "." + "env"
    return {
        name
        for name in names
        if (
            name == "run"
            or name == ".venv"
            or name.startswith((env_prefix, "wa-session", "credentials"))
            or Path(name).suffix.lower() in {".age", ".identity", ".key", ".pem"}
        )
    }


def databases(home):
    paths = [home / "engine.db", *sorted(home.glob("agents/*/agent.db"))]
    if len(paths) < 2 or not all(path.is_file() for path in paths):
        raise ValueError("expected engine.db and at least one tenant database")
    return paths


def quote_identifier(name):
    return '"' + name.replace('"', '""') + '"'


def inventory(home):
    result = {}
    for path in databases(home):
        with closing(sqlite3.connect(path.as_uri() + "?mode=ro", uri=True)) as db:
            if db.execute("PRAGMA integrity_check").fetchall() != [("ok",)]:
                raise ValueError(
                    f"SQLite integrity check failed for {path.relative_to(home)}"
                )
            if db.execute("PRAGMA foreign_key_check").fetchone():
                raise ValueError(
                    f"SQLite foreign key check failed for {path.relative_to(home)}"
                )
            tables = db.execute(
                "SELECT name FROM pragma_table_list WHERE schema='main' AND type='table'"
                " AND name NOT LIKE 'sqlite_%'"
            ).fetchall()
            result[path.relative_to(home)] = {
                name: db.execute(
                    "SELECT count(*) FROM " + quote_identifier(name)
                ).fetchone()[0]
                for (name,) in tables
            }
    return result


def backup(source, destination):
    refuse_existing(destination)
    if not source.is_dir():
        raise ValueError(f"missing {source.name} directory")
    # Copy a cold source before opening SQLite. Even a read-only SQLite
    # connection can create or update copied WAL shared-memory sidecars.
    with tempfile.TemporaryDirectory(prefix=".backup-", dir=destination.parent) as tmp:
        raw, snapshot = Path(tmp) / "raw", Path(tmp) / "snapshot"
        shutil.copytree(source, raw, ignore=omit_credentials)
        shutil.copytree(raw, snapshot)
        for path in databases(raw):
            target = snapshot / path.relative_to(raw)
            for suffix in ("", "-wal", "-shm", "-journal"):
                Path(str(target) + suffix).unlink(missing_ok=True)
            with (
                closing(sqlite3.connect(path.as_uri() + "?mode=ro", uri=True)) as src,
                closing(sqlite3.connect(target)) as dest,
            ):
                src.backup(dest)
        if inventory(raw) != inventory(snapshot):
            raise ValueError("backup row counts differ from the copied source")
        for path in [snapshot, *snapshot.rglob("*")]:
            path.chmod(0o700 if path.is_dir() else 0o600)
        snapshot.rename(destination)


def quiesce(home):
    for path in databases(home):
        with closing(sqlite3.connect(path)) as db, db:
            cols = {row[1] for row in db.execute("PRAGMA table_info(outbox)")}
            if cols:
                if not {"state", "lease_until", "dead_at"} <= cols:
                    raise ValueError("unknown outbox schema")
                db.execute(
                    "UPDATE outbox SET state='dead', lease_until=NULL, dead_at=unixepoch()"
                    " WHERE state IN ('pending','claimed')"
                )
    for agent in (home / "agents").iterdir():
        if agent.is_dir():
            (agent / "runtime.yaml").write_text("paused: true\nchannels: []\n")


def command(root, home, *args):
    edition = root / "bin" / "edition"
    core = root / "bin" / "core"
    if not all(path.is_file() and os.access(path, os.X_OK) for path in (edition, core)):
        raise ValueError(
            "copy the private edition and core executables to bin/edition and bin/core"
        )
    process_env = {
        "HOME": str(root),
        "PATH": "/usr/bin:/bin",
        "XDG_CONFIG_HOME": str(root / "config"),
        "XDG_DATA_HOME": str(root / "data"),
        "XDG_CACHE_HOME": str(root / "cache"),
        "WHOSQU_HOME": str(home),
        "WHOSQU_CORE_BINARY": str(core),
        "WHOSQU_MASTER_KEY_FILE": str(root / "shadow-master.key"),
    }
    subprocess.run(
        [edition, "--home", home, "--admin", "http://127.0.0.1:7879", *args],
        cwd=root,
        check=True,
        env=process_env,
    )


def prepare(root):
    source = root / "source"
    snapshot = root / "legacy-snapshot"
    shadow = root / "shadow"
    key = root / "shadow-master.key"
    for path in (snapshot, shadow, key):
        refuse_existing(path)
    backup(source, snapshot)
    with key.open("x") as f:
        f.write(secrets.token_hex(32) + "\n")

    with tempfile.TemporaryDirectory(prefix=".migration-", dir=root) as tmp:
        tmp = Path(tmp)
        legacy = tmp / "legacy"
        migrated = tmp / "shadow"
        backup(snapshot, legacy)
        command(root, migrated, "migrate", "v1", "--src", legacy, "--dry-run")
        command(root, migrated, "migrate", "v1", "--src", legacy)
        global_rules = legacy / "global" / "rules.md"
        if global_rules.is_file():
            (migrated / "global").mkdir(exist_ok=True)
            shutil.copyfile(global_rules, migrated / "global" / "rules.md")
        if (legacy / LEDGER).is_file():
            shutil.copyfile(legacy / LEDGER, migrated / LEDGER)
            (migrated / PENDING).touch()
            command(root, migrated, "privacy", "apply")
        quiesce(migrated)
        inventory(migrated)
        command(root, migrated, "doctor", "--security")
        migrated.rename(shadow)
    print("shadow prepared; use the serve subcommand to bind 127.0.0.1:7879")


def drill(root):
    shadow = root / "shadow"
    snapshot = root / "shadow-snapshot"
    restored = root / "restored"
    refuse_existing(restored)
    backup(shadow, snapshot)
    with tempfile.TemporaryDirectory(prefix=".restore-", dir=root) as tmp:
        target = Path(tmp) / "restored"
        backup(snapshot, target)
        quiesce(target)
        if inventory(snapshot) != inventory(target):
            raise ValueError("restore row counts differ from the shadow snapshot")
        (target / PENDING).touch()
        latest = [str(shadow / LEDGER)] if (shadow / LEDGER).is_file() else []
        command(root, target, "privacy", "apply", *latest)
        inventory(target)
        command(root, target, "doctor", "--security")
        target.rename(restored)
    print(
        "restore drill passed: SQLite integrity, snapshot row counts and security doctor"
    )


def merge_rollback_ledger(held, latest):
    entries = {}
    for path in (held, latest):
        if not path.is_file():
            continue
        with path.open() as src:
            for line in src:
                entry = json.loads(line)
                if entry.get("v") != 1 or type(entry.get("at")) is not int:
                    raise ValueError("unsupported privacy ledger entry")
                fields = tuple(
                    entry.get(field) for field in ("kind", "tenant", "salt", "contact")
                )
                if not all(isinstance(value, str) and value for value in fields):
                    raise ValueError("invalid privacy ledger entry")
                entries.setdefault((entry["at"], *fields), entry)
    if entries:
        with held.open("w") as dest:
            for key in sorted(entries):
                dest.write(json.dumps(entries[key], separators=(",", ":")) + "\n")


def rollback(root):
    restored = root / "rollback-copy"
    refuse_existing(restored)
    with tempfile.TemporaryDirectory(prefix=".rollback-", dir=root) as tmp:
        target = Path(tmp) / "rollback"
        backup(root / "legacy-snapshot", target)
        quiesce(target)
        # The old edition must replay the merged ledger before serving.
        merge_rollback_ledger(target / LEDGER, root / "shadow" / LEDGER)
        (target / PENDING).touch()
        inventory(target)
        target.rename(restored)
    print("rollback copy restored; privacy replay is pending")


def main():
    parser = argparse.ArgumentParser(
        description=__doc__,
        epilog="Run init, place an existing cold home copy in source/ and the two "
        "local executables in bin/edition and bin/core, then run prepare. "
        "Run drill or rollback separately. Each output directory must be new.",
    )
    parser.add_argument(
        "script", choices=("cutover", "restore"), help=argparse.SUPPRESS
    )
    parser.add_argument(
        "action", choices=("init", "prepare", "serve", "drill", "rollback")
    )
    parser.add_argument("workspace", nargs="?")
    args = parser.parse_args()
    actions = {
        "cutover": {"init", "prepare", "serve"},
        "restore": {"drill", "rollback"},
    }
    if args.action not in actions[args.script]:
        parser.error("invalid action for this script")
    os.umask(0o077)
    if args.action == "init":
        if args.workspace:
            parser.error("init creates its own workspace")
        root = Path(tempfile.mkdtemp(prefix="whosqu-shadow.", dir=SCRATCH))
        (root / ".shadow-workspace").write_text("whosqu shadow workspace v1\n")
        (root / "source").mkdir()
        (root / "bin").mkdir()
        print(root)
        return
    if not args.workspace:
        parser.error("workspace is required")
    root = workspace(args.workspace)
    with lock(root):
        if args.action == "serve":
            shadow = root / "shadow"
            inventory(shadow)
            quiesce(shadow)
            command(root, shadow, "doctor", "--security")
            command(root, shadow, "run", "--admin", "127.0.0.1:7879", "--panel", "off")
        else:
            {"prepare": prepare, "drill": drill, "rollback": rollback}[args.action](
                root
            )


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError, sqlite3.Error, subprocess.CalledProcessError) as exc:
        sys.exit(f"shadow: {exc}")
