"""Prepare cutover and rollback copies inside an isolated scratch workspace."""

import argparse
import fcntl
import json
import os
import re
import secrets
import shlex
import shutil
import sqlite3
import stat
import subprocess
import sys
import tempfile
import time
from contextlib import closing, contextmanager
from pathlib import Path

import yaml

LEDGER = "privacy-ledger.jsonl"
PENDING = ".restore-pending"
SCRATCH = Path("/tmp")
VALID_LEDGER_KINDS = frozenset({"erase", "opt_out", "opt_in"})
TENANT_ID_RE = re.compile(r"^[a-z0-9](?:[a-z0-9-]{0,62}[a-z0-9])?$")
OUTBOX_HELD_ERROR = "Held on restore to prevent replay"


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


def write_private(path, text):
    fd, tmp = tempfile.mkstemp(prefix=f".{path.name}.", dir=path.parent)
    try:
        with os.fdopen(fd, "w") as f:
            f.write(text)
            f.flush()
            os.fsync(f.fileno())
        os.chmod(tmp, 0o600)
        os.replace(tmp, path)
    except BaseException:
        Path(tmp).unlink(missing_ok=True)
        raise


def quiesce_outbox(home):
    now_ms = time.time_ns() // 1_000_000
    for path in databases(home):
        with closing(sqlite3.connect(path)) as db, db:
            cols = {row[1] for row in db.execute("PRAGMA table_info(outbox)")}
            if cols:
                if not {"state", "lease_until", "dead_at", "next_attempt_at", "error"} <= cols:
                    raise ValueError("unknown outbox schema")
                db.execute(
                    "UPDATE outbox SET state='dead', next_attempt_at=0,"
                    " lease_until=NULL, error=?, dead_at=?"
                    " WHERE state IN ('pending','claimed')",
                    (OUTBOX_HELD_ERROR, now_ms),
                )


def disable_external_channels(runtime_path):
    raw = runtime_path.read_text()
    try:
        node = yaml.compose(raw, Loader=yaml.SafeLoader)
    except yaml.YAMLError as exc:
        raise ValueError(f"invalid runtime.yaml in {runtime_path.parent.name}: {exc}") from exc
    if node is None:
        return
    if not isinstance(node, yaml.MappingNode):
        raise ValueError(f"invalid runtime.yaml in {runtime_path.parent.name}: expected mapping")
    changed = False
    for key_node, val_node in node.value:
        if not isinstance(key_node, yaml.ScalarNode) or key_node.value != "channels":
            continue
        if isinstance(val_node, yaml.ScalarNode) and val_node.tag == "tag:yaml.org,2002:null":
            continue
        if not isinstance(val_node, yaml.SequenceNode):
            raise ValueError(f"invalid channels in {runtime_path.parent.name}/runtime.yaml")
        new_items = []
        for item in val_node.value:
            if not isinstance(item, yaml.MappingNode):
                raise ValueError(f"invalid channel entry in {runtime_path.parent.name}/runtime.yaml")
            ch_type = None
            disabled_count = 0
            disabled_true = True
            for ck, cv in item.value:
                if isinstance(ck, yaml.ScalarNode) and ck.value == "type":
                    ch_type = cv.value if isinstance(cv, yaml.ScalarNode) else None
                elif isinstance(ck, yaml.ScalarNode) and ck.value == "disabled":
                    disabled_count += 1
                    is_true = (
                        isinstance(cv, yaml.ScalarNode)
                        and cv.tag == "tag:yaml.org,2002:bool"
                        and cv.value.lower() == "true"
                    )
                    if not is_true:
                        disabled_true = False
            if ch_type != "fake" and not (disabled_count == 1 and disabled_true):
                pairs = [
                    (ck, cv)
                    for ck, cv in item.value
                    if not (isinstance(ck, yaml.ScalarNode) and ck.value == "disabled")
                ]
                pairs.append(
                    (
                        yaml.ScalarNode("tag:yaml.org,2002:str", "disabled"),
                        yaml.ScalarNode("tag:yaml.org,2002:bool", "true"),
                    )
                )
                item = yaml.MappingNode(item.tag, pairs, flow_style=item.flow_style)
                changed = True
            new_items.append(item)
        val_node.value = new_items
    if changed:
        write_private(runtime_path, yaml.serialize(node, Dumper=yaml.SafeDumper))


def quiesce_runtime(home):
    agents_dir = home / "agents"
    if not agents_dir.is_dir():
        return
    for agent in sorted(agents_dir.iterdir()):
        if agent.is_dir():
            runtime_path = agent / "runtime.yaml"
            if runtime_path.is_file():
                disable_external_channels(runtime_path)


def quiesce(home):
    quiesce_outbox(home)
    quiesce_runtime(home)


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


def prepare(root, migrate_flags=()):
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
        command(root, migrated, "migrate", "v1", "--src", legacy, *migrate_flags, "--dry-run")
        command(root, migrated, "migrate", "v1", "--src", legacy, *migrate_flags)
        global_rules = legacy / "global" / "rules.md"
        if global_rules.is_file():
            (migrated / "global").mkdir(exist_ok=True)
            shutil.copyfile(global_rules, migrated / "global" / "rules.md")
        if (legacy / LEDGER).is_file():
            merge_ledger((legacy / LEDGER,), migrated / LEDGER, entity_key="tenant")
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


def parse_ledger_entry(line):
    entry = json.loads(line)
    if not isinstance(entry, dict):
        raise ValueError("invalid privacy ledger entry")
    if type(entry.get("v")) is not int or entry["v"] != 1:
        raise ValueError("unsupported privacy ledger entry")
    at = entry.get("at")
    if type(at) is not int or at <= 0:
        raise ValueError("invalid privacy ledger timestamp")
    kind = entry.get("kind")
    if not isinstance(kind, str) or kind not in VALID_LEDGER_KINDS:
        raise ValueError("invalid privacy ledger kind")
    has_agent = "agent" in entry and entry["agent"] is not None
    has_tenant = "tenant" in entry and entry["tenant"] is not None
    if has_agent and has_tenant and entry["agent"] != entry["tenant"]:
        raise ValueError("conflicting agent and tenant in privacy ledger entry")
    entity = entry["agent"] if has_agent else entry.get("tenant")
    if not isinstance(entity, str) or not TENANT_ID_RE.fullmatch(entity):
        raise ValueError("invalid privacy ledger tenant")
    salt = entry.get("salt")
    contact = entry.get("contact")
    if not (isinstance(salt, str) and salt and isinstance(contact, str) and contact):
        raise ValueError("invalid privacy ledger entry")
    identities = entry.get("identities")
    if identities is not None:
        if not isinstance(identities, list) or not all(
            isinstance(item, str) and item for item in identities
        ):
            raise ValueError("invalid privacy ledger identities")
    return entry, entity, has_agent, has_tenant


def normalize_ledger_entry(entry, entity, entity_key):
    out = {
        "v": entry["v"],
        "at": entry["at"],
        "kind": entry["kind"],
        entity_key: entity,
        "salt": entry["salt"],
        "contact": entry["contact"],
    }
    if entry.get("identities"):
        out["identities"] = list(entry["identities"])
    for key, value in entry.items():
        if key not in out and key not in ("agent", "tenant", "identities"):
            out[key] = value
    return out


def merge_ledger(sources, dest, entity_key=None):
    entries = {}
    held_has_agent = False
    held_has_tenant = False
    for idx, path in enumerate(sources):
        if not path.is_file():
            continue
        with path.open() as src:
            for line in src:
                if not line.strip():
                    continue
                entry, entity, has_agent, has_tenant = parse_ledger_entry(line)
                if idx == 0:
                    held_has_agent = held_has_agent or has_agent
                    held_has_tenant = held_has_tenant or has_tenant
                dedup_key = (
                    entry["at"],
                    entry["kind"],
                    entity,
                    entry["salt"],
                    entry["contact"],
                )
                entries.setdefault(dedup_key, (entry, entity))
    if not entries:
        return
    if entity_key is None:
        # Legacy v0 expects "agent"; only preserve "tenant" if the held ledger
        # exclusively used "tenant".
        entity_key = "tenant" if (held_has_tenant and not held_has_agent) else "agent"
    lines = [
        json.dumps(
            normalize_ledger_entry(entry, entity, entity_key),
            separators=(",", ":"),
        )
        + "\n"
        for _, (entry, entity) in sorted(entries.items())
    ]
    write_private(dest, "".join(lines))


def merge_rollback_ledger(held, latest):
    merge_ledger((held, latest), held, entity_key=None)


def rollback(root):
    restored = root / "rollback-copy"
    refuse_existing(restored)
    with tempfile.TemporaryDirectory(prefix=".rollback-", dir=root) as tmp:
        target = Path(tmp) / "rollback"
        backup(root / "legacy-snapshot", target)
        quiesce_outbox(target)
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
        "Run drill or rollback separately. Each output directory must be new. "
        "prepare passes extra migrate v1 flags through: put them after the workspace "
        "(prepare WORKSPACE --plan T=P --drop-profile T/P --enable-consent T "
        "--replace-provider OLD=NEW) or set MIGRATE_FLAGS='...'.",
    )
    parser.add_argument(
        "script", choices=("cutover", "restore"), help=argparse.SUPPRESS
    )
    parser.add_argument(
        "action", choices=("init", "prepare", "serve", "drill", "rollback")
    )
    parser.add_argument("workspace", nargs="?")
    args, extra = parser.parse_known_args()
    actions = {
        "cutover": {"init", "prepare", "serve"},
        "restore": {"drill", "rollback"},
    }
    if args.action not in actions[args.script]:
        parser.error("invalid action for this script")
    if args.action != "prepare" and extra:
        parser.error("unrecognized arguments: " + " ".join(extra))
    if extra and extra[0] == "--":
        extra = extra[1:]
    migrate_flags = shlex.split(os.environ.get("MIGRATE_FLAGS", "")) + extra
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
        safe_tree(root)
        if args.action == "serve":
            shadow = root / "shadow"
            inventory(shadow)
            quiesce(shadow)
            command(root, shadow, "doctor", "--security")
            command(root, shadow, "run", "--admin", "127.0.0.1:7879", "--panel", "off")
        else:
            if args.action == "prepare":
                prepare(root, migrate_flags)
            else:
                {"drill": drill, "rollback": rollback}[args.action](root)


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError, sqlite3.Error, subprocess.CalledProcessError) as exc:
        sys.exit(f"shadow: {exc}")
