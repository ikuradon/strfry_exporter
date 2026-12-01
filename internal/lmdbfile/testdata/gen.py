#!/usr/bin/env python3
"""Generate LMDB fixtures for internal/lmdbfile tests.

Run inside Debian bookworm (same liblmdb0 0.9.24 as production strfry):

    just fixtures

It writes, per case, data.mdb + lock.mdb copied while the environment is
still open (so the reader table is populated) and expected.json holding the
values reported by liblmdb itself (py-lmdb env.info()/readers() taken live,
and `mdb_stat -ef` run against a scratch copy for the free-list tree).
"""
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile

import lmdb

OUT = sys.argv[1] if len(sys.argv) > 1 else os.path.dirname(os.path.abspath(__file__))


def mdb_stat_ef(src):
    with tempfile.TemporaryDirectory() as tmp:
        shutil.copy(os.path.join(src, "data.mdb"), tmp)
        out = subprocess.run(["mdb_stat", "-ef", tmp], check=True, capture_output=True, text=True).stdout
    def grab(pattern, text):
        return int(re.search(pattern, text).group(1))
    env_part, free_part = out.split("Freelist Status", 1)
    return {
        "map_size": grab(r"Map size: (\d+)", env_part),
        "last_page": grab(r"Number of pages used: (\d+)", env_part) - 1,
        "last_txn_id": grab(r"Last transaction ID: (\d+)", env_part),
        "page_size": grab(r"Page size: (\d+)", env_part),
        "max_readers": grab(r"Max readers: (\d+)", env_part),
        "free_depth": grab(r"Tree depth: (\d+)", free_part),
        "free_branch": grab(r"Branch pages: (\d+)", free_part),
        "free_leaf": grab(r"Leaf pages: (\d+)", free_part),
        "free_overflow": grab(r"Overflow pages: (\d+)", free_part),
        "free_entries": grab(r"Entries: (\d+)", free_part),
        "free_pages": grab(r"Free pages: (\d+)", free_part),
        "raw": out,
    }


def parse_readers(text):
    readers = []
    for line in text.splitlines():
        parts = line.split()
        if len(parts) != 3 or not parts[0].isdigit():
            continue
        pid, _tid, txnid = parts
        readers.append({"pid": int(pid), "txnid": None if txnid == "-" else int(txnid)})
    return readers


def populate(env):
    events = env.open_db(b"Event")
    idx = env.open_db(b"Event__created_at", dupsort=True)
    payload = env.open_db(b"EventPayload", integerkey=True)
    for batch in range(20):
        with env.begin(write=True) as txn:
            for i in range(batch * 100, batch * 100 + 100):
                key = i.to_bytes(8, "little")
                txn.put(key, os.urandom(64), db=events)
                txn.put((1700000000 + i // 3).to_bytes(8, "big"), key, db=idx)
                size = 6000 if i % 50 == 0 else 300  # some overflow pages
                txn.put(key, os.urandom(size), db=payload)
    # churn so the free list has entries
    for batch in range(10):
        with env.begin(write=True) as txn:
            for i in range(batch * 150, batch * 150 + 150, 2):
                txn.delete(i.to_bytes(8, "little"), db=payload)


def write_case(name, env, path, extra):
    dest = os.path.join(OUT, name)
    os.makedirs(dest, exist_ok=True)
    info = env.info()
    readers = parse_readers(env.readers())
    shutil.copy(os.path.join(path, "data.mdb"), dest)
    shutil.copy(os.path.join(path, "lock.mdb"), dest)
    stat = mdb_stat_ef(dest)
    expected = {
        "lmdb_version": ".".join(map(str, lmdb.version())),
        "page_size": env.stat()["psize"],
        "map_size": info["map_size"],
        "last_page": info["last_pgno"],
        "last_txn_id": info["last_txnid"],
        "max_readers": info["max_readers"],
        "num_readers": info["num_readers"],
        "readers": readers,
        "mdb_stat": stat,
    }
    expected.update(extra)
    # Only the two meta pages are ever read by the exporter; keep the fixture
    # small by truncating the rest (the original size is recorded).
    data = os.path.join(dest, "data.mdb")
    expected["data_file_size"] = os.path.getsize(data)
    os.truncate(data, 2 * expected["page_size"])
    with open(os.path.join(dest, "expected.json"), "w") as f:
        json.dump(expected, f, indent=2, sort_keys=True)
        f.write("\n")
    print(name, {k: v for k, v in expected.items() if k != "mdb_stat"})


def main():
    with tempfile.TemporaryDirectory() as path:
        env = lmdb.open(path, map_size=64 << 20, max_dbs=16, max_readers=126)
        populate(env)

        # case "lagging": one snapshot held open while more writes land
        old = env.begin()
        old.get(b"x")
        with env.begin(write=True) as txn:
            txn.put(b"after", b"1")
        with env.begin(write=True) as txn:
            txn.put(b"after2", b"2")
        current = env.begin()  # at the latest txn: lag 0
        current.get(b"x")
        write_case("lagging", env, path, {"active_readers": 2})

        # case "idle": readers released (slots stay claimed, txnid reset)
        old.abort()
        current.abort()
        write_case("idle", env, path, {"active_readers": 0})
        env.close()


if __name__ == "__main__":
    main()
