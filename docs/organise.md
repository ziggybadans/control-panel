# Organise: reviewed plans of moves over the pool

The Organise page tidies the storage pool without being able to lose data.
A plan of moves is written by a planning session that can only read the
pool. It's imported into the panel and reviewed there, and nothing moves
until it's run from the page, a batch or a single op at a time if you like.

```
 read-only planning (claude account)          the panel (root)
 ─────────────────────────────────────        ─────────────────────────────────
 planner.py catalog   metadata walk           Import plan     validate, store
 planner.py hash      duplicate candidates    Check           re-stat, no changes
 planner.py plan      plan file  ──────────►  Run             journaled renames
 planner.py check     still matches?          Undo / Recover  put things back
```

## What it guarantees

- **Nothing is deleted or overwritten.** Every move is one
  `renameat2(RENAME_NOREPLACE)`, which the kernel refuses if the destination
  exists. The engine has no code path that removes a file. The only removal
  is `rmdir` of an empty folder: one the engine created itself, or one an
  `rmdir` op names (a folder a move or a gather emptied). The kernel refuses
  `rmdir` of a folder with anything in it, so no file and no non-empty
  folder can go, and undoing an `rmdir` op recreates the folder.
- **No data is copied.** Moves happen directly on the pool's branch drives,
  each file on the drive it's already on. A folder spread over several
  drives is renamed on each of them. A move never crosses a filesystem, so
  it can't become a copy-then-delete, and it needs no free space.
- **Nothing moves that changed since the plan was made.** Every op carries
  what the planner saw: type, size and modification time (to the
  nanosecond), and for folders their entry count. Each op re-checks all of
  that right before it acts, and refuses if anything differs.
- **No symlink tricks.** On Linux every path is resolved by the kernel with
  symbolic links, `/proc` magic links, escapes and mount crossings all
  refused (`openat2` with `RESOLVE_NO_SYMLINKS|RESOLVE_BENEATH|RESOLVE_NO_XDEV`),
  and every rename, mkdir and rmdir works on those directory handles. A
  symlink planted anywhere in a path can't redirect a move, a keeper
  comparison, or a protect check: the op refuses instead.
- **Only the same object is moved back.** A rename keeps a file's inode, so
  each step records it. A rename only goes ahead if the source is still
  that inode, and undo or recovery only act if the inode is still there. A
  look-alike that took its place is left alone.
- **Duplicates are only gathered, and only when proven identical.** A
  `gather` op moves a copy into the root's duplicates folder only after
  four checks. It's compared byte for byte with its keeper, the copy that
  stays. The keeper must be a different file (not the same inode) and
  outside the duplicates folder. Its `._` sidecar must be byte-identical to
  the keeper's, unless the plan explicitly chooses to move a differing one,
  because sidecars carry Mac metadata such as Finder tags and resource
  forks. So every file always has an identical copy outside the duplicates
  folder. Nothing is deleted; empty the duplicates folder yourself once
  you're sure.
- **Every step can be traced and reversed.** Each step is written to the
  plan's journal, and fsync'd, before it happens. A failed op reverses the
  steps it had done. A finished op can be undone, and an op interrupted by a
  crash or power loss is flagged and can be recovered. Recovery looks at the
  drives themselves to see which steps actually happened.
- **Protected and pinned paths.** Per root, `protect` lists trees nothing
  may move out of, into, or above, such as app-owned folders like `Plex`.
  `pin` lists folders that must stay where they are, such as share roots;
  their contents may still move. Both are enforced at import and again
  before every op.
- **Fails closed.** Before every op the drives are checked again, and the
  run stops if any of these is true:
  - a branch isn't a mountpoint (a drive that failed to mount leaves an
    empty folder behind);
  - mergerfs's live branch list doesn't match the one pinned in config;
  - the root is a folder inside a FUSE filesystem rather than the mergerfs
    mount itself.

  Runs also wait while snapraid syncs or scrubs, and snapraid waits for
  organise jobs. If the journal can't be written, the run stops at that
  step and reverses it. A plan whose journal can't be read shows its ops as
  *unknown* and can't be deleted.

What it doesn't do: the panel never decides *what* to move. It runs exactly
the plan you imported and reviewed.

## Setting it up

Add the pool to `/etc/control-panel/config.yaml` and restart the panel:

```yaml
organise:
  roots:
    - name: pool
      path: /media/pool          # the mergerfs mount
      branches:                  # required: must match mergerfs exactly
        - /mnt/drives/2tb-1
        - /mnt/drives/2tb-2
        - /mnt/drives/4tb-1
        - /mnt/drives/4tb-2
      duplicates: users/ziggy/_duplicates   # a new, dedicated folder
      transient:                 # download folders: never accepted as keepers
        - Plex/Torrents
      protect:                   # app-owned: never touched
        - Plex
        - torrents
        - users/ziggy/Media/Lightroom
        - lost+found
      pin:                       # share roots stay put; their contents may move
        - users
        - users/ziggy
        - users/glen
        - users/spike
        - public
```

- **`branches:`** is required for a mergerfs pool. It must match mergerfs's
  live branch list exactly, and each branch must be a mountpoint, or nothing
  runs. This is how a drive that drops out is noticed.
- **`duplicates:`** is where gathers put copies. Without it nothing is
  gathered: a plan can't name its own folder. Nothing else may move into or
  out of it, and no keeper may be inside it. Use a new folder, not one that
  holds real data.
- **`transient:`** lists trees whose contents can vanish on their own, such
  as download folders an app cleans up. A copy there is never accepted as a
  keeper.
- **mergerfs `func.getattr=newest`** is required. Folder change detection
  works out, from the copies on each drive, the folder time mergerfs shows
  under that policy, which is what the planner saw. mergerfs (checked
  against 2.33.5) compares whole seconds only: of the copies with the newest
  second, the one on the later branch in mergerfs's branch order wins, and
  its time is shown with its own nanoseconds. That isn't always the copy
  with the most nanoseconds, so the engine follows the same rule. With any
  other policy, runs are blocked.
- **Where plans live:** plans and journals are under
  `<data_dir>/organise/`. A plan deleted from the list goes to `.trash`,
  along with its journal.

In `--mock` mode, with no roots configured, the panel seeds a throwaway
two-drive pool under `<data_dir>/mock-organise` with a sample plan, so the
page can be tried with real renames.

## Using the page

1. **Import plan** (top right) and pick the plan file. It's validated
   against the root's rules. Problems are listed and nothing is stored;
   warnings (such as order-dependent ops) are shown but don't block it.
2. **Check all** (or Check on a batch) re-stats every op against the drives
   and marks each one *ready* or *blocked*, with the reason. It changes
   nothing, and skips the byte comparison.
3. **Run** a single op, a batch, a selection, or everything. A batch or a
   selection starts as soon as you click Run; **Run all** asks you to type
   the plan id, and a single op shows its move first. Ops run in plan order.
   Done ops are skipped, an op that refuses doesn't stop the others, and an
   op that needs attention stops the run.
4. **Undo** moves done ops back, last first, after checking each one is
   unchanged and its old place is still free. An empty folder an `rmdir`
   op removed is recreated with its permissions, owner and (as far as it
   can be) its time; parents come back before their children.
5. **Recover** (on an op needing attention) reverses whatever an interrupted
   run left in place. If the drives are ambiguous (both or neither of a
   rename's paths exist), it refuses and explains. Sort it out by hand, then
   use **Resolved…**, which only changes the op's status.

Cancelling a job stops it between ops, or abandons a byte comparison, which
only reads. A move in progress always finishes or rolls back first, and so
does a panel shutdown.

## Plan format

JSON, `format: "control-panel/organise-plan"`, `version: 1`. Unknown fields
are rejected, so a typo can't silently drop a safety setting. Paths are
relative to the root, with no leading or trailing slash and no `.`/`..`.

```json
{
  "format": "control-panel/organise-plan",
  "version": 1,
  "id": "2026-12-01-backups",
  "title": "Group backup sets by device",
  "root": "pool",
  "createdAt": "2026-12-01T10:00:00Z",
  "createdBy": "planning session",
  "notes": "free text shown on the page",
  "duplicatesDir": "users/ziggy/_duplicates",
  "batches": [
    {
      "id": "desktop-pc",
      "title": "Desktop PC backups → Backups/Desktop PC/<date>",
      "notes": "optional",
      "ops": [
        {
          "id": "desktop-2024-04-28",
          "kind": "move",
          "from": "users/ziggy/Backups/Desktop PC (28-04-2024)",
          "to": "users/ziggy/Backups/Desktop PC/2024-04-28",
          "expect": { "type": "dir", "mtimeNs": 1714298400123456789, "children": 3, "bytes": 322122547200 },
          "note": "optional"
        },
        {
          "id": "dup-00001",
          "kind": "gather",
          "from": "users/ziggy/Media/2022/Mixed/x.mp4",
          "to": "users/ziggy/_duplicates/Media/2022/Mixed/x.mp4",
          "expect": { "type": "file", "size": 1048576, "mtimeNs": 1667200000000000000 },
          "with": [
            { "from": "users/ziggy/Media/2022/Mixed/._x.mp4",
              "to": "users/ziggy/_duplicates/Media/2022/Mixed/._x.mp4",
              "expect": { "type": "file", "size": 4096, "mtimeNs": 1667200000000000000 } }
          ],
          "keeper": {
            "path": "users/ziggy/Media/2022/Videos/x.mp4",
            "expect": { "type": "file", "size": 1048576, "mtimeNs": 1667100000000000000 },
            "verify": "bytes"
          }
        }
      ]
    }
  ]
}
```

- `id`s (plan, batch, op): 1–100 of `a-z 0-9 . _ -`, unique. A plan id can
  only be imported once.
- `expect`: files need `size` and `mtimeNs`. Folders need both `mtimeNs`
  and `children`. A folder's `mtimeNs` is compared with the time mergerfs
  shows for it with `func.getattr=newest` (the copy with the newest whole
  second, the later branch on a tie; see Setting it up), and
  `children` is the number of entries directly inside. Folder times only
  move in coarse kernel ticks, so the count catches quick edits the time
  misses. `bytes` is display only.
- `with`: at most one companion, and only the item's own macOS sidecar
  (`dir/._name` → `newdir/._newname`). It travels in the same
  all-or-nothing unit.
- `gather`: needs a `keeper` of the same size, and the file can't be empty.
  Its `to` must be inside the root's duplicates folder (`duplicatesDir` may
  restate it, not change it). `verify` is always `bytes`. `sidecar` is
  `match` (the default) or `move`. With `match`, the keeper's `._` sidecar
  must be byte-identical to this copy's. With `move`, a differing sidecar is
  moved anyway, and its metadata goes when the duplicates are emptied. A
  keeper may never be gathered itself or sit inside the duplicates folder.
  Move ops may not touch the duplicates folder.
- `rmdir` ("Remove empty folder" on the page) removes one folder, never
  recursively: `{"id": "…", "kind": "rmdir", "from": "users/ziggy/Backups/Backups",
  "expect": {"type": "dir"}}`, with no `to`, companion or keeper, and no
  `mtimeNs`, `children` or `bytes`. Instead, when it runs it checks the
  folder is still there, a real folder (not a symlink or a file) on every
  drive that has it, and empty on all of them, and records each drive's
  inode. Each drive's copy is then removed with `unlinkat(AT_REMOVEDIR)`
  through the same `openat2` handles as a move, only if it's still that
  inode; the kernel refuses a non-empty folder. A folder that gained an
  entry, isn't the folder checked, or is gone fails the op ("isn't empty:
  3 entries"), and a copy already removed on another drive is recreated.
  Plan-time times and entry counts aren't compared, because removing a
  folder's children changes both (and an earlier op in the same plan may be
  what emptied it). Never inside or above the duplicates folder, or a
  protected or pinned path. Put children before parents; a parent placed
  first gets a warning, and it would refuse because it isn't empty yet.
- Two ops may not share a source or a destination, and nothing may move into
  itself. A source inside another op's source, or a keeper that another op
  moves, gives a warning: order matters, and the later op refuses if its
  source has gone.

The engine removes a folder from each drive itself, so mergerfs's own
`rmdir` policy (`epall` by default: every drive with the path) isn't
involved. mergerfs lists a folder as the union of every drive's entries, so
a folder that looks empty in the pool is empty on every drive, and the
engine counts each drive's entries anyway.

Check a plan offline with `control-panel organise validate plan.json`. Add
`--config /etc/control-panel/config.yaml` to apply the root's protect/pin
rules too.

## The planner (tools/organise/planner.py)

Standard-library Python 3. It runs as the read-only `claude` account, and
its working files go in `~/organise`.

```sh
python3 planner.py catalog                 # one metadata walk into catalog.db
python3 planner.py hash --read-contents    # duplicate candidates: needs the user's OK
python3 planner.py dupes                   # confirmed duplicate groups, biggest first
python3 planner.py plan spec.json          # writes ~/organise/<id>.json
python3 planner.py check ~/organise/<id>.json
```

- `catalog` only stats. Hashes from an earlier run are kept for files whose
  size and mtime haven't changed.
- `hash` opens files, which updates their access times on the server, so it
  refuses without `--read-contents`. Stage 1 hashes size plus the first and
  last 64 KiB of every file that shares its size with another. Stage 2 reads
  in full only the files whose stage-1 hash still matches. It runs one reader
  per drive (from mergerfs's `user.mergerfs.allpaths` xattr) at idle I/O
  priority. Hardlinks of one file count once, and `._` sidecars are skipped
  (they travel with their files). It's resumable.
- `plan` stats every path fresh, so `expect` reflects the pool at planning
  time rather than when the catalog was made.

A spec describes moves and duplicate gathering:

```json
{
  "id": "2026-12-01-first-cleanup",
  "title": "First cleanup",
  "root": "pool",
  "mount": "/media/pool",
  "createdBy": "planning session 2026-12-01",
  "duplicatesDir": "users/ziggy/_duplicates",
  "batches": [
    { "id": "desktop-pc", "title": "Desktop PC backups → Backups/Desktop PC/<date>",
      "moves": [
        { "from": "users/ziggy/Backups/Desktop PC (28-04-2024)", "to": "users/ziggy/Backups/Desktop PC/2024-04-28" }
      ] },
    { "id": "dups-2022-mixed", "title": "Duplicates in Media/2022/Mixed",
      "gather": {
        "from": ["users/ziggy/Media/2022/Mixed"],
        "keepers": ["Plex/Media", "users/ziggy/Media/2022", "users/ziggy/Media/~Camera Cards~"],
        "minSize": 1048576, "sidecars": "match", "limit": 5000
      } }
  ]
}
```

For each confirmed duplicate group touching a `gather.from` folder, the
keeper is the copy with the best `keepers` rank, with shorter paths winning
ties. Only copies under a listed `keepers` root, and outside every `from`
folder, qualify. A group with no such copy is left alone, so never list a
download folder as a keeper root. Copies already in the duplicates folder
never count. Every other copy inside `from` is gathered to its path mirrored under
the duplicates folder. Hardlinked names are skipped, because gathering one
frees nothing. A `._` sidecar next to a moved or gathered file goes with
it. `sidecars: "move"` sets every gather's sidecar mode to `move` (default
`match`).

A `prune` batch lists the folders a plan emptied, as `rmdir` ops:

```json
{ "id": "empty-folders", "title": "Folders Plan 1 emptied",
  "prune": { "under": ["users/ziggy/Backups"], "emptiedSince": "~/organise/catalog.db" } }
```

`emptiedSince` is a catalog made before the plan that emptied them ran, and
`plan` compares it with the current one (`--work`). A folder is listed only
if its whole subtree held at least one real file then and holds nothing now,
so folders that were always empty (app and backup structures) are never
touched. Folders come deepest first, so children go before parents, and a
folder still holding a folder that stays isn't listed. A folder holding only
Finder or Windows files (`.DS_Store`, `._*`, `Thumbs.db`, `desktop.ini`,
`Icon\r`) isn't empty: it's left alone and listed in
`<plan>-<batch>-left-alone.txt` next to the plan, with the folders holding a
folder that stays, for you to decide. Every folder is looked at again live
before it's listed. Never listed: the root's top level, the share roots and
their top folders (`users/ziggy`, `users/ziggy/Backups`, …), Plex, public,
torrents, `crafty-backups*`, `Media/Lightroom` and the duplicates folder.
List the plan files that have run since the earlier catalog in `renamedBy`
(`"renamedBy": ["~/organise/<id>.json"]`), so a folder a plan renamed after
emptying it is compared at the path it had then; without it, such a folder
is treated as never having held a file, and left alone.

## Brief for a planning session

For a Claude Code session asked to plan the next cleanup:

- **Access.** Connect only as the read-only account:
  `ssh -i ~/.ssh/hadron_claude -o IdentitiesOnly=yes claude@192.168.8.123`
  (`claude@the-hadron` over Tailscale). Never as `ziggy`, never sudo. The
  pool there is read-only by construction: writes fail with EROFS.
- **Approvals.** Each SSH needs the user's approval in the session, so batch
  the work into a few calls. Run long jobs (a catalog walk takes about 10
  minutes for 1.6M entries; hashing can take hours) in the background, and
  wait rather than poll.
- **Contents.** Reading file contents (`hash`) needs the user's explicit OK
  first. Everything else is metadata only.
- **Toolkit.** Copy `tools/organise/planner.py` into `~/organise` on the
  server (`ssh … 'cat > ~/organise/planner.py' < tools/organise/planner.py`)
  and work there. The account's home is 16G with no network, memory capped
  at 15%. The previous survey's catalog is in `~/survey`.
- **What to plan.** Agree the folder scheme with the user before writing a
  plan. Never plan moves inside protected trees (Plex, torrents, the live
  Lightroom catalogue) or of the share roots. Move editing projects only as
  whole folders: Premiere and Resolve link media by absolute path. Leave
  backup sets the user is still working in alone.
- **Batches.** Keep them small and themed, so each one can be reviewed and
  run on its own: one batch per backup family, one per duplicate area.
  Renames of whole backup sets are cheap (one rename per set per drive) and
  belong in their own batches, ahead of duplicate gathering.
- **Emptied folders.** Keep the catalog from before a plan ran. Once it has
  run, a `prune` batch against that catalog lists the folders it emptied, in
  a plan of its own. Pass on the left-alone list: the Finder-only folders are
  the user's call.
- **Hand-off.** Validate before handing over (`control-panel organise
  validate`, also available inside the jail once the panel is upgraded),
  run `planner.py check`, then fetch the plan to the Mac
  (`ssh … 'cat ~/organise/<id>.json' > <id>.json`). Tell the user it's ready
  to import. Never commit plan files: they list personal file names.
