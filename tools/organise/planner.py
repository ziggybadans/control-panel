#!/usr/bin/env python3
"""Planner for the control panel's Organise page. Standard library only.

Runs as the read-only `claude` account on the server: it can read the pool
but never change it. It writes only to its own working folder (default
~/organise). The output is a plan file that the user imports and runs from
the panel, where every move is re-checked, journaled and undoable.

  planner.py catalog              walk the pool once (metadata only) into catalog.db
  planner.py hash --read-contents hash duplicate candidates (reads file contents)
  planner.py dupes                list confirmed duplicate groups
  planner.py plan spec.json       write a plan file from a spec
  planner.py check plan.json      re-stat a plan's paths against what it expects

`catalog`, `dupes`, `plan` and `check` only look at metadata. `hash` opens
files: on the server that updates their access times (relatime), so it
refuses to run without --read-contents, which needs the user's go-ahead.

A spec batch is "moves", "gather" (duplicates) or "prune" (rmdir ops for
folders a move or gather emptied: {"under": [...], "emptiedSince":
"<earlier catalog.db>", "renamedBy": [plan files that ran]}; only folders
that held a real file then and hold nothing now, children first;
Finder-only folders are listed, not removed).

See docs/organise.md for the plan format, the spec format and the workflow.
"""

import argparse
import hashlib
import json
import os
import queue
import sqlite3
import stat
import sys
import threading
import time
from datetime import datetime, timezone

FORMAT = "control-panel/organise-plan"
PART = 64 * 1024        # bytes hashed at each end in stage 1
CHUNK = 4 * 1024 * 1024  # read size for full hashes


def log(*a):
    print(time.strftime("%H:%M:%S"), *a, file=sys.stderr, flush=True)


def be_gentle():
    """Lowest CPU and I/O priority: this shares the disks with Plex."""
    try:
        os.nice(19)
    except OSError:
        pass
    try:
        import subprocess
        subprocess.run(["ionice", "-c3", "-p", str(os.getpid())], check=False,
                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    except OSError:
        pass


def open_db(work):
    os.makedirs(work, exist_ok=True)
    os.environ.setdefault("SQLITE_TMPDIR", work)
    con = sqlite3.connect(os.path.join(work, "catalog.db"))
    con.executescript("""
      PRAGMA journal_mode=WAL;
      CREATE TABLE IF NOT EXISTS meta(k TEXT PRIMARY KEY, v TEXT);
      CREATE TABLE IF NOT EXISTS e(rel TEXT PRIMARY KEY, type TEXT, size INT, mtns INT,
                                   ctns INT, nlink INT);
      CREATE TABLE IF NOT EXISTS h(rel TEXT PRIMARY KEY, size INT, mtns INT, part TEXT, full TEXT);
    """)
    return con


def meta(con, k, default=None):
    row = con.execute("SELECT v FROM meta WHERE k=?", (k,)).fetchone()
    return row[0] if row else default


# --- catalog ----------------------------------------------------------------

def cmd_catalog(a):
    """One metadata walk of the pool into catalog.db (replaces the old one)."""
    be_gentle()
    root = os.path.abspath(a.root)
    tmp = os.path.join(a.work, "catalog.db.new")
    for p in (tmp, tmp + "-wal", tmp + "-shm"):
        if os.path.exists(p):
            os.remove(p)
    con = sqlite3.connect(tmp)
    con.executescript("""
      PRAGMA journal_mode=OFF; PRAGMA synchronous=OFF;
      CREATE TABLE meta(k TEXT PRIMARY KEY, v TEXT);
      CREATE TABLE e(rel TEXT PRIMARY KEY, type TEXT, size INT, mtns INT, ctns INT, nlink INT);
      CREATE TABLE h(rel TEXT PRIMARY KEY, size INT, mtns INT, part TEXT, full TEXT);
    """)
    started = time.time()
    rows, n, skipped = [], 0, 0
    stack = [""]
    while stack:
        rel = stack.pop()
        try:
            it = os.scandir(os.path.join(root, rel) if rel else root)
        except OSError as e:
            log("can't list", rel or "/", "-", e)
            continue
        with it:
            for ent in it:
                child = f"{rel}/{ent.name}" if rel else ent.name
                try:
                    child.encode("utf-8")
                except UnicodeEncodeError:
                    skipped += 1
                    log("skipping a name that isn't valid UTF-8 under", rel or "/")
                    continue
                try:
                    st = ent.stat(follow_symlinks=False)
                except OSError as e:
                    log("can't stat", child, "-", e)
                    continue
                if stat.S_ISDIR(st.st_mode):
                    t = "d"
                    stack.append(child)
                elif stat.S_ISREG(st.st_mode):
                    t = "f"
                elif stat.S_ISLNK(st.st_mode):
                    t = "l"
                else:
                    t = "o"
                rows.append((child, t, st.st_size if t == "f" else 0, st.st_mtime_ns, st.st_ctime_ns, st.st_nlink))
                n += 1
                if len(rows) >= 50000:
                    con.executemany("INSERT INTO e VALUES (?,?,?,?,?,?)", rows)
                    rows.clear()
                    log(f"{n:,} entries")
    con.executemany("INSERT INTO e VALUES (?,?,?,?,?,?)", rows)
    con.execute("CREATE INDEX ix_e_size ON e(size)")
    now = datetime.now(timezone.utc).isoformat(timespec="seconds")
    con.executemany("INSERT INTO meta VALUES (?,?)", [
        ("root", root), ("walked_at", now), ("entries", str(n)), ("skipped", str(skipped))])
    con.commit()
    con.close()
    # Keep hashes for files that haven't changed since they were hashed.
    old = os.path.join(a.work, "catalog.db")
    if os.path.exists(old):
        con = sqlite3.connect(tmp)
        con.execute("ATTACH ? AS old", (old,))
        con.execute("""INSERT INTO h SELECT o.* FROM old.h o JOIN e ON e.rel=o.rel
                       AND e.size=o.size AND e.mtns=o.mtns""")
        con.commit()
        con.close()
    os.replace(tmp, old)
    log(f"catalog: {n:,} entries in {time.time() - started:.0f}s ({skipped} skipped) -> {old}")


# --- hashing ----------------------------------------------------------------

def drive_of(root, rel):
    """The branch drive holding rel, from mergerfs's allpaths xattr ("?"
    when unknown: not mergerfs, or a platform without getxattr)."""
    if not hasattr(os, "getxattr"):
        return "?"
    try:
        raw = os.getxattr(os.path.join(root, rel), "user.mergerfs.allpaths")
    except OSError:
        return "?"
    first = raw.split(b"\0")[0].decode("utf-8", "replace")
    tail = "/" + rel
    return first[: -len(tail)] if first.endswith(tail) else "?"


def hash_file(path, size, part_only):
    h = hashlib.blake2b(digest_size=20)
    h.update(size.to_bytes(8, "little"))
    with open(path, "rb") as f:
        if part_only:
            h.update(f.read(PART))
            if size > 2 * PART:
                f.seek(size - PART)
                h.update(f.read(PART))
        else:
            while True:
                b = f.read(CHUNK)
                if not b:
                    break
                h.update(b)
    return h.hexdigest()


def run_hashes(root, jobs, part_only, label):
    """Hash (rel, size) jobs with one reader per drive (parallel across
    drives, sequential on each). Yields (rel, size, digest)."""
    by_drive = {}
    for rel, size in jobs:
        by_drive.setdefault(drive_of(root, rel), []).append((rel, size))
    results = queue.Queue(maxsize=1000)
    total = sum(s for _, s in jobs) if not part_only else len(jobs)
    done = [0]

    def worker(items):
        for rel, size in items:
            try:
                d = hash_file(os.path.join(root, rel), size, part_only)
            except OSError as e:
                log("can't read", rel, "-", e)
                d = None
            results.put((rel, size, d))
        results.put(None)

    threads = [threading.Thread(target=worker, args=(items,), daemon=True) for items in by_drive.values()]
    for t in threads:
        t.start()
    log(f"{label}: {len(jobs):,} files across {len(by_drive)} drive(s)")
    finished, last = 0, time.time()
    while finished < len(threads):
        r = results.get()
        if r is None:
            finished += 1
            continue
        rel, size, d = r
        done[0] += size if not part_only else 1
        if time.time() - last > 30:
            last = time.time()
            log(f"{label}: {100 * done[0] / max(total, 1):.1f}%")
        if d:
            yield rel, size, d


def cmd_hash(a):
    if not a.read_contents:
        sys.exit("hash reads file contents (which updates their access times on the server).\n"
                 "Run it only with the user's go-ahead, adding --read-contents.")
    be_gentle()
    con = open_db(a.work)
    root = meta(con, "root") or a.root
    rows = con.execute("SELECT rel, size, mtns, ctns, nlink FROM e WHERE type='f' AND size>=?",
                       (a.min_size,)).fetchall()
    # Candidates: sizes shared by two or more distinct files. The read-only
    # view hides inode numbers, so names of one hardlinked file are matched
    # by link count > 1 plus identical size, mtime and ctime, and count once.
    # (Without the link count, copies made in the same kernel tick would be
    # mistaken for one file.) Sidecars travel with their files instead.
    by_size = {}
    for rel, size, mtns, ctns, nlink in rows:
        if os.path.basename(rel).startswith("._"):
            continue
        key = (mtns, ctns) if nlink > 1 else rel
        by_size.setdefault(size, {}).setdefault(key, rel)
    cands = [(rel, size) for size, g in by_size.items() if len(g) > 1 for rel in g.values()]
    known = {r: (s, m, p, f) for r, s, m, p, f in con.execute("SELECT rel, size, mtns, part, full FROM h")}
    mt = {rel: mtns for rel, _, mtns, _, _ in rows}

    def fresh(rel, size):
        k = known.get(rel)
        return k and k[0] == size and k[1] == mt[rel]

    todo = [(r, s) for r, s in cands if not (fresh(r, s) and known[r][2])]
    log(f"stage 1 (first and last {PART // 1024} KiB): {len(cands):,} candidates, {len(todo):,} to hash")
    for rel, size, d in run_hashes(root, todo, True, "stage 1"):
        con.execute("INSERT OR REPLACE INTO h(rel,size,mtns,part,full) VALUES (?,?,?,?,NULL)",
                    (rel, size, mt[rel], d))
    con.commit()

    groups = {}
    for rel, size, part in con.execute("SELECT rel, size, part FROM h WHERE part IS NOT NULL"):
        groups.setdefault((size, part), []).append(rel)
    need = [(r, s) for (s, _), rels in groups.items() if len(rels) > 1 for r in rels]
    known = {r: f for r, f in con.execute("SELECT rel, full FROM h")}
    todo = [(r, s) for r, s in need if not known.get(r)]
    log(f"stage 2 (full read): {len(need):,} files still match, {len(todo):,} to read "
        f"({sum(s for _, s in todo) / 2**30:.1f} GiB)")
    n = 0
    for rel, _, d in run_hashes(root, todo, False, "stage 2"):
        con.execute("UPDATE h SET full=? WHERE rel=?", (d, rel))
        n += 1
        if n % 200 == 0:
            con.commit()
    con.commit()
    con.execute("INSERT OR REPLACE INTO meta VALUES ('hashed_at', ?)",
                (datetime.now(timezone.utc).isoformat(timespec="seconds"),))
    con.commit()
    log("hashing done")


def dup_groups(con, min_size, exclude=None):
    """Confirmed duplicate groups. Copies inside `exclude` (the duplicates
    folder) are left out entirely: a copy already gathered never counts as
    a keeper, so gathering can never leave a file only in that folder."""
    groups = {}
    for rel, size, full in con.execute("SELECT rel, size, full FROM h WHERE full IS NOT NULL AND size>=?", (max(min_size, 1),)):
        if exclude and within(rel, exclude):
            continue
        groups.setdefault((full, size), []).append(rel)
    return {k: sorted(v) for k, v in groups.items() if len(v) > 1}


def cmd_dupes(a):
    con = open_db(a.work)
    groups = dup_groups(con, a.min_size, a.exclude)
    spare = sum(size * (len(rels) - 1) for (_, size), rels in groups.items())
    print(f"{len(groups):,} confirmed duplicate groups; {spare / 2**30:.1f} GiB in extra copies")
    for (full, size), rels in sorted(groups.items(), key=lambda kv: -kv[0][1] * (len(kv[1]) - 1))[: a.top]:
        print(f"\n{size / 2**20:,.1f} MiB x{len(rels)}  {full[:12]}")
        for r in rels:
            print("   ", r)


# --- plans ------------------------------------------------------------------

def within(p, d):
    return p == d or p.startswith(d + "/")


def expect_for(root, rel, con=None):
    st = os.lstat(os.path.join(root, rel))
    if stat.S_ISREG(st.st_mode):
        return {"type": "file", "size": st.st_size, "mtimeNs": st.st_mtime_ns}
    if stat.S_ISDIR(st.st_mode):
        e = {"type": "dir", "mtimeNs": st.st_mtime_ns,
             "children": len(os.listdir(os.path.join(root, rel)))}
        if con is not None:
            row = con.execute("SELECT sum(size) FROM e WHERE type='f' AND rel>=? AND rel<?",
                              (rel + "/", rel + "0")).fetchone()  # "0" sorts right after "/"
            if row and row[0] is not None:
                e["bytes"] = row[0]
        return e
    raise ValueError(f"{rel} is neither a file nor a folder")


def sidecar(root, rel):
    """macOS AppleDouble partner ("._name") of rel, if present."""
    d, name = os.path.split(rel)
    side = os.path.join(d, "._" + name) if d else "._" + name
    return side if os.path.lexists(os.path.join(root, side)) else None


def mirror(dup_dir, rel):
    """Where a gathered copy goes: its path mirrored under the duplicates
    folder, relative to the folder that holds the duplicates folder."""
    base = os.path.dirname(dup_dir)
    tail = rel[len(base) + 1:] if base and within(rel, base) else rel
    return f"{dup_dir}/{tail}"


def keeper_rank(rel, keepers, gather_from):
    """Rank a copy as keeper: only copies under a listed keepers root and
    outside every gather folder qualify (None otherwise). A copy anywhere
    else, such as a download folder that cleans itself up, never keeps."""
    if any(within(rel, g) for g in gather_from):
        return None
    for i, k in enumerate(keepers):
        if within(rel, k):
            return (i, len(rel), rel)
    return None


def cmd_plan(a):
    spec = json.load(open(a.spec))
    con = open_db(a.work) if os.path.exists(os.path.join(a.work, "catalog.db")) else None
    root = spec.get("mount") or (meta(con, "root") if con else None) or a.root
    dup_dir = spec.get("duplicatesDir")
    plan = {
        "format": FORMAT, "version": 1, "id": spec["id"], "title": spec["title"], "root": spec["root"],
        "createdAt": datetime.now(timezone.utc).isoformat(timespec="seconds"),
        "createdBy": spec.get("createdBy", "planner.py"), "notes": spec.get("notes", ""),
        "batches": [],
    }
    if dup_dir:
        plan["duplicatesDir"] = dup_dir
    gathered, keepers_used, problems = set(), set(), []
    for b in spec["batches"]:
        ops = []
        for i, m in enumerate(b.get("moves", [])):
            try:
                op = {"id": m.get("id") or f"{b['id']}-{i + 1:03d}", "kind": "move",
                      "from": m["from"], "to": m["to"], "expect": expect_for(root, m["from"], con)}
            except (OSError, ValueError) as e:
                problems.append(f"{b['id']}: {m['from']}: {e}")
                continue
            if m.get("note"):
                op["note"] = m["note"]
            side = sidecar(root, m["from"])
            if side:
                d, name = os.path.split(m["to"])
                op["with"] = [{"from": side, "to": f"{d}/._{name}" if d else f"._{name}",
                               "expect": expect_for(root, side)}]
            ops.append(op)
        g = b.get("gather")
        if g:
            if not con:
                sys.exit("gather batches need catalog.db with hashes (run catalog, then hash)")
            if not dup_dir:
                sys.exit("gather batches need duplicatesDir in the spec")
            src, keep = g["from"], g.get("keepers", [])
            if not keep:
                sys.exit(f"batch {b['id']}: gather needs a keepers list (where copies that stay may live)")
            # A hardlinked name frees nothing when gathered: leave those.
            linked = {r for (r,) in con.execute("SELECT rel FROM e WHERE type='f' AND nlink>1")}
            n = 0
            for (_, size), rels in sorted(dup_groups(con, g.get("minSize", 1 << 20), dup_dir).items()):
                if not any(within(r, s) for r in rels for s in src):
                    continue
                rels = [r for r in rels if r not in gathered]
                if len(rels) < 2:
                    continue
                ranked = [(keeper_rank(r, keep, src), r) for r in rels]
                ranked = [x for x in ranked if x[0] is not None]
                if not ranked:
                    continue  # no copy in a trusted place: leave the whole group
                keeper = min(ranked)[1]
                for r in rels:
                    if r == keeper or r in keepers_used or r in linked or not any(within(r, s) for s in src):
                        continue
                    if g.get("limit") and n >= g["limit"]:
                        break
                    try:
                        exp, kexp = expect_for(root, r), expect_for(root, keeper)
                    except (OSError, ValueError) as e:
                        problems.append(f"{b['id']}: {r}: {e}")
                        continue
                    if exp["type"] != "file" or kexp["type"] != "file" or exp["size"] != kexp["size"]:
                        continue  # changed since hashing: rerun catalog and hash
                    n += 1
                    op = {"id": f"{b['id']}-{n:05d}", "kind": "gather", "from": r, "to": mirror(dup_dir, r),
                          "expect": exp,
                          "keeper": {"path": keeper, "expect": kexp, "verify": "bytes",
                                     "sidecar": g.get("sidecars", "match")},
                          "note": f"blake2b-160 match ({size / 2**20:,.1f} MiB)"}
                    side = sidecar(root, r)
                    if side:
                        op["with"] = [{"from": side, "to": mirror(dup_dir, side), "expect": expect_for(root, side)}]
                    ops.append(op)
                    gathered.add(r)
                    keepers_used.add(keeper)
        pr = b.get("prune")
        if pr:
            if not con:
                sys.exit("prune batches need catalog.db (run catalog first)")
            out_path = a.out or os.path.join(a.work, f"{spec['id']}.json")
            ops += prune_ops(con, root, b["id"], pr, dup_dir, out_path)
        if ops:
            batch = {"id": b["id"], "title": b["title"], "ops": ops}
            if b.get("notes"):
                batch["notes"] = b["notes"]
            plan["batches"].append(batch)
    out = a.out or os.path.join(a.work, f"{spec['id']}.json")
    tmp = out + ".tmp"
    with open(tmp, "w") as f:
        json.dump(plan, f, indent=1, ensure_ascii=False)
        f.write("\n")
    os.replace(tmp, out)
    nops = sum(len(b["ops"]) for b in plan["batches"])
    log(f"wrote {out}: {len(plan['batches'])} batches, {nops} ops")
    for p in problems:
        log("left out:", p)
    if problems:
        sys.exit(1)


# Files the Finder and Windows leave behind. A folder holding only these
# isn't empty: it's left alone and listed, for the user to decide.
JUNK_NAMES = {".DS_Store", "Thumbs.db", "desktop.ini", "Desktop.ini", "Icon\r", ".localized"}


def is_junk(name):
    return name in JUNK_NAMES or name.startswith("._")


def never_pruned(d, dup_dir):
    """Folders a prune batch never lists: the root's top level, the share
    roots and their top folders, app-owned trees, the duplicates folder."""
    parts = d.split("/")
    if len(parts) <= 1 or parts[0] in ("Plex", "public", "torrents", "lost+found"):
        return True
    if parts[0] == "users" and len(parts) <= 3:
        return True
    if any(p.startswith("crafty-backups") for p in parts):
        return True
    if len(parts) >= 4 and parts[0] == "users" and parts[2:4] == ["Media", "Lightroom"]:
        return True
    return bool(dup_dir) and (within(d, dup_dir) or within(dup_dir, d))


def prune_ops(con, root, bid, pr, dup_dir, out_path):
    """rmdir ops for folders a move or a gather emptied: under the given
    folders, those whose subtree held at least one real file in the earlier
    catalog and holds nothing now (so folders that were always empty are
    never touched), children before parents. A folder holding only Finder
    or Windows files, or holding a folder that stays, is left alone and
    listed next to the plan. Each folder is looked at live before it's
    listed; anything not empty now stays (and so does every folder above)."""
    since = os.path.expanduser(pr["emptiedSince"])
    if not os.path.exists(since):
        sys.exit(f"batch {bid}: emptiedSince catalog {since} not found")
    if not con.execute("SELECT 1 FROM pragma_database_list WHERE name='before'").fetchone():
        con.execute("ATTACH ? AS before", (since,))
    elif con.execute("SELECT file FROM pragma_database_list WHERE name='before'").fetchone()[0] != os.path.abspath(since):
        sys.exit("every prune batch in a spec must use the same emptiedSince catalog")
    since_at = (con.execute("SELECT v FROM before.meta WHERE k='walked_at'").fetchone() or ["?"])[0]
    # real[d]: entries other than folders and Finder/Windows files anywhere
    # under d. junk_here: folders with Finder/Windows files directly in them.
    dirs, real, junk_here, kids = set(), {}, set(), {}
    for u in pr["under"]:
        u = u.strip("/")
        dirs.add(u)
        for (d,) in con.execute("SELECT rel FROM e WHERE type='d' AND rel>=? AND rel<?", (u + "/", u + "0")):
            dirs.add(d)
            kids.setdefault(os.path.dirname(d), []).append(d)
        for (r,) in con.execute("SELECT rel FROM e WHERE type!='d' AND rel>=? AND rel<?", (u + "/", u + "0")):
            d = os.path.dirname(r)
            if is_junk(os.path.basename(r)):
                junk_here.add(d)
                continue
            while True:
                real[d] = real.get(d, 0) + 1
                if d == u or "/" not in d:
                    break
                d = os.path.dirname(d)

    # Moves of plans that have run since the earlier catalog, so a folder
    # renamed after it was emptied is compared at the path it had then.
    renames = []
    for pth in pr.get("renamedBy", []):
        done = json.load(open(os.path.expanduser(pth)))
        renames += [(o["to"], o["from"]) for bb in done["batches"] for o in bb["ops"] if o.get("kind") == "move"]

    def earlier(d):
        for to, frm in reversed(renames):
            if within(d, to):
                d = frm + d[len(to):]
        return d

    def held_files(d):
        d, n = earlier(d), 0
        for (r,) in con.execute("SELECT rel FROM before.e WHERE type='f' AND rel>=? AND rel<?", (d + "/", d + "0")):
            if not is_junk(os.path.basename(r)):
                n += 1
        return n

    planned, junk_only, holds_kept, gone_live, always_empty, excluded = set(), [], [], [], 0, 0
    ops = []
    for d in sorted((d for d in dirs if not real.get(d)), key=lambda d: (-d.count("/"), d)):
        if never_pruned(d, dup_dir):
            excluded += 1
            continue
        n = held_files(d)
        if not n:
            always_empty += 1  # never held a real file: left as it is
            continue
        if d in junk_here:
            junk_only.append(d)
            continue
        stays = [k for k in kids.get(d, []) if k not in planned]
        if stays:
            holds_kept.append((d, stays))
            continue
        full = os.path.join(root, d)
        try:
            st = os.lstat(full)
            names = os.listdir(full) if stat.S_ISDIR(st.st_mode) else None
        except OSError as e:
            gone_live.append(f"{d}: {e}")
            continue
        if names is None:
            gone_live.append(f"{d}: not a folder now")
            continue
        left = [x for x in names if f"{d}/{x}" not in planned]
        if left:
            gone_live.append(f"{d}: not empty now ({len(left)} entries)")
            continue
        planned.add(d)
        ops.append({"id": f"{bid}-{len(ops) + 1:05d}", "kind": "rmdir", "from": d, "expect": {"type": "dir"},
                    "note": f"held {n} file{'s' if n != 1 else ''} at {since_at}; empty now"})
    side = os.path.splitext(out_path)[0] + f"-{bid}-left-alone.txt"
    with open(side, "w") as f:
        f.write(f"Folders prune batch {bid} leaves alone (emptied since {since_at}, but not removable)\n\n")
        f.write(f"Holding only Finder/Windows files ({len(junk_only)}): remove those files first if you want them gone\n")
        for d in junk_only:
            names = sorted(x for x in (os.listdir(os.path.join(root, d)) if os.path.isdir(os.path.join(root, d)) else []))
            f.write(f"  {d}    [{', '.join(names)}]\n")
        f.write(f"\nHolding a folder that stays ({len(holds_kept)})\n")
        for d, stays in holds_kept:
            f.write(f"  {d}    [keeps {', '.join(os.path.basename(s) for s in stays[:5])}{' …' if len(stays) > 5 else ''}]\n")
        f.write(f"\nNot empty or not a folder when looked at now ({len(gone_live)})\n")
        for x in gone_live:
            f.write(f"  {x}\n")
        f.write(f"\nAlways empty (never held a file), not listed: {always_empty}; in excluded areas: {excluded}\n")
    log(f"prune {bid}: {len(ops)} empty folders to remove; left alone: {len(junk_only)} holding only Finder/Windows "
        f"files, {len(holds_kept)} holding a folder that stays, {len(gone_live)} not empty now, {always_empty} always "
        f"empty, {excluded} in excluded areas -> {side}")
    return ops


def cmd_check(a):
    """Compare a plan's expectations with the pool now (metadata only)."""
    plan = json.load(open(a.plan))
    con = open_db(a.work) if os.path.exists(os.path.join(a.work, "catalog.db")) else None
    root = a.mount or (meta(con, "root") if con else None) or a.root
    ok = bad = 0
    removed = set()  # folders rmdir ops earlier in the plan remove
    for b in plan["batches"]:
        for op in b["ops"]:
            if op.get("kind") == "rmdir":
                rel, msgs = op["from"], []
                full = os.path.join(root, rel)
                try:
                    st = os.lstat(full)
                    if not stat.S_ISDIR(st.st_mode):
                        msgs.append(f"{rel}: not a folder")
                    else:
                        left = sorted(x for x in os.listdir(full) if f"{rel}/{x}" not in removed)
                        if left:
                            msgs.append(f"{rel}: not empty ({len(left)} entries: {', '.join(left[:5])})")
                except OSError as e:
                    msgs.append(f"{rel}: {e}")
                removed.add(rel)
                if msgs:
                    bad += 1
                    print(f"{op['id']}: " + "; ".join(msgs))
                else:
                    ok += 1
                continue
            items = [(op["from"], op["expect"])] + [(w["from"], w["expect"]) for w in op.get("with", [])]
            if op.get("keeper"):
                items.append((op["keeper"]["path"], op["keeper"]["expect"]))
            msgs = []
            for rel, exp in items:
                try:
                    now = expect_for(root, rel)
                except (OSError, ValueError) as e:
                    msgs.append(f"{rel}: {e}")
                    continue
                for k in ("type", "size", "mtimeNs", "children"):
                    if k in exp and exp[k] != now.get(k):
                        msgs.append(f"{rel}: {k} {exp[k]} -> {now.get(k)}")
            for rel in [op["to"]] + [w["to"] for w in op.get("with", [])]:
                if os.path.lexists(os.path.join(root, rel)):
                    msgs.append(f"{rel}: destination already exists")
            if msgs:
                bad += 1
                print(f"{op['id']}: " + "; ".join(msgs))
            else:
                ok += 1
    print(f"{ok} ops match the pool, {bad} don't")
    sys.exit(1 if bad else 0)


def main():
    p = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    p.add_argument("--work", default=os.path.expanduser("~/organise"), help="working folder (default ~/organise)")
    p.add_argument("--root", default="/media/pool", help="the pool as this account sees it")
    sub = p.add_subparsers(dest="cmd", required=True)
    sub.add_parser("catalog", help="walk the pool (metadata only)")
    h = sub.add_parser("hash", help="hash duplicate candidates (reads contents)")
    h.add_argument("--read-contents", action="store_true", help="confirm the user agreed to reading file contents")
    h.add_argument("--min-size", type=int, default=1 << 20)
    d = sub.add_parser("dupes", help="list confirmed duplicate groups")
    d.add_argument("--min-size", type=int, default=1 << 20)
    d.add_argument("--top", type=int, default=50)
    d.add_argument("--exclude", help="leave out copies under this folder (the duplicates folder)")
    pl = sub.add_parser("plan", help="write a plan file from a spec")
    pl.add_argument("spec")
    pl.add_argument("--out")
    c = sub.add_parser("check", help="compare a plan with the pool now")
    c.add_argument("plan")
    c.add_argument("--mount")
    a = p.parse_args()
    os.makedirs(a.work, exist_ok=True)
    {"catalog": cmd_catalog, "hash": cmd_hash, "dupes": cmd_dupes, "plan": cmd_plan, "check": cmd_check}[a.cmd](a)


if __name__ == "__main__":
    main()
