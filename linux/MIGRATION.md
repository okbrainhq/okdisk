# Migrating Swift OKDisk destinations to Linux v2

`linux/migration/okdisk-migrate` copies the payloads of existing Swift OKDisk destination trees into
**fresh, separate** v2 directories. The migration runs side by side with the old backups: they are
only ever read, never converted in place, and never enrolled as v2 storage. Each step is an explicit
operator action. Where the replicas don't agree, the tool reports the problem and waits for the
operator to decide. It never guesses.

The tool is a single-file Python 3 (stdlib only) program. It talks to v2 only through the CLI
contract below, so it works against the C core (or any implementation of the contract).

```
okdiskctl --state STATE mkdir NAME R                      -> stdout JSON containing "id"
okdiskctl --state STATE put DIRID PATH INPUTFILE [IDEMPOTENCY_KEY]
okdiskctl --state STATE get DIRID PATH OUTPUTFILE
```

## What the tool reads (Swift layout)

```
<dest>/okdisk.store.json                       identity: schema_version 1, app "OKDisk", store_id
<dest>/okdisk.metadata.jsonl                   optional pre-redesign log (latest folder.upsert/remove)
<dest>/data/hosts/<hostname>/<folder_id>/folder.json   marker (version 1, source_path, replica_count, ...)
<dest>/data/hosts/<hostname>/<folder_id>/tree/...      the mirrored payload
<dest>/tmp/, <dest>/.okdisk.lock               Swift internals: never migrated (leftovers in tmp/ are reported)
```

A folder is identified as `<hostname>/<folder_id>` (folder_id = 64 hex chars). All folders found on
the given destinations are inventoried, including folders that belong to other hosts. A folder only
counts as a replica set across destinations when they have the same key. Destinations with a
missing or invalid `okdisk.store.json`, or with a duplicate `store_id` (a cloned disk, or the same
disk given twice), are errors.

## Safety properties

- **Legacy roots stay read-only.** Every path below a `--dest` is opened relative to an already-open
  directory fd with `O_NOFOLLOW` (and `O_NONBLOCK`, so FIFOs can't hang the scan). After each open,
  `fstat` confirms the type. Symlinks are never followed: a symlinked `tree/`, `folder.json`, or a
  symlinked directory inside a tree is reported, not traversed. Nothing is created, locked, renamed
  or deleted under a legacy root. The tests check this with an lstat/ctime/inode/hash snapshot, and
  they run `--apply` against a `chmod a-w` copy of the fixtures. We still recommend mounting old
  disks read-only (`mount -o ro`); `--require-read-only-mount` enforces it for `--apply`.
- **Isolation.** `--state`, `--journal` (and its `.lock`), the staging directory and `--output` must
  not be inside any legacy root. Each path is resolved once, physically: symlinks are resolved
  before any `..` is applied, so `link/../x` can't escape the check. The resolved path is then used
  for both the check and the write. The v2 state must also not contain a legacy root. Staging goes
  into `--work-dir`, or into the journal's directory if that isn't given. `$TMPDIR` is never used.
  Reports and the journal are written to a new file and renamed into place, so an existing file is
  never truncated. A target with more than one hard link is refused, because it could share an
  inode with a legacy file. `--output` may not name the mapping or the journal.
- **Regular files only.** Symlinks, FIFOs, sockets, devices, empty directories and names v2 can't
  carry verbatim (non-UTF-8, control characters, backslash) are listed as `skipped_*`. They are
  migrated only as an explicit omission (`accept_skipped`).
- **No guessing between replicas.** Every file is hashed (SHA-256) on every replica. Files that are
  absent from some replicas (`missing`) and files whose hashes or types differ (`disagreement`)
  block the folder until the operator resolves them.
- **Fresh directories.** `--apply` creates one new v2 directory per mapped folder with
  `okdiskctl mkdir`. It records its intent in the journal before calling `mkdir`, and saves the
  returned id before any `put`. It never reuses or adopts an existing v2 directory by name, and it
  never sends two folders to one directory.
- **Bytes uploaded equal bytes reviewed.** Each file is copied into a private staging file while it
  is hashed. The upload proceeds only if that hash equals the planned hash. After `put`, the file is
  read back with `get` and compared.

## Procedure

### 1. Inventory (read-only, no v2 calls)

```sh
linux/migration/okdisk-migrate inventory --dest /mnt/old-a --dest /mnt/old-b -o inventory.json
```

Pass **every** disk that may hold a replica. The JSON lists each folder with its source paths,
replica count, per-replica `last_synced_at`, file/byte counts, `replica_digest`, and `issues`. Add
`--list-files` to include the agreed file list. Exit codes: `0` = consistent, `2` = issues need
review, `1` = errors.

### 2. Write the mapping (operator decisions)

```json
{
  "migration_id": "office-2026-12",
  "folders": {
    "studio-mac.local/ed0b…b6be": {
      "v2_name": "docs",
      "v2_replicas": 2,
      "accept_skipped": true,
      "paths": {
        "readme.txt":         {"sha256": "<one of the observed hashes>"},
        "notes/2026/plan.md": {"skip": true}
      }
    },
    "studio-mac.local/eec8…5fd9": {
      "v2_name": "photos",
      "authoritative": {"store_id": "6F1C…0A11", "replica_digest": "<from inventory>"}
    },
    "studio-mac.local/5f4a…c1fa": {"v2_name": "old-projects", "accept_no_marker": true}
  }
}
```

Only the folders listed here are migrated. Every other folder is reported as `unmapped_folders`.
`migration_id` must stay the same across retries. Keys per folder:

| key | meaning |
| --- | --- |
| `v2_name` | name for the **new** v2 directory; unique within the mapping and journal (`[A-Za-z0-9][A-Za-z0-9._-]{0,127}`) |
| `v2_replicas` | `R` for `mkdir`. The default is the markers' `replica_count`, and it is required when the markers disagree or give no count (`v2_replicas_required`). |
| `plan_digest` | required for `--apply`; copied from the dry-run after review |
| `paths` | per-path choice for `missing`/`disagreement`/`skipped_*` entries: `{"sha256": H}` (must be a hash actually observed for that path) or `{"skip": true}`. Can also drop an agreed file. |
| `authoritative` | take one replica's view wholesale. It is bound to its `replica_digest`, so a replica that changed since review is refused. Its non-regular entries still need `accept_skipped`. `paths` entries override it. |
| `accept_missing_replicas` | acknowledge `replica_shortfall` (fewer trees than `replica_count`) and `replica_without_tree` (a marker with no `tree/`: added but never backed up) |
| `accept_skipped` | acknowledge that all `skipped_*` entries are not migrated |
| `accept_no_marker` | acknowledge `no_marker`, `legacy_log_only`, `legacy_removed` (the old log says the folder was removed), and `marker_problem` |

The `accept_*` flags must be JSON booleans. Unresolved `read_error`s (unreadable files, files that changed during the scan, a tree that isn't a
plain directory) can only be fixed at the source, followed by a re-run. A `source_path` disagreement
between markers and unexpected entries in a folder directory are informational notes. Two or more
files that would need to be both a file and a directory in v2 (`x` and `x/y`) block the folder as
`file_directory_collision`.

### 3. Dry-run (the default; read-only, no v2 calls)

```sh
linux/migration/okdisk-migrate migrate --dest /mnt/old-a --dest /mnt/old-b \
    --mapping mapping.json --state /srv/okdisk/state --journal /srv/okdisk/migration-journal.json
```

For each folder, `plans` shows `files`, `bytes`, `blocking` (what still needs a decision),
`notes`, and the `plan_digest`. The digest covers the folder key, `v2_name`, `R` and the exact
`(path, sha256, size)` list that would be uploaded. Review it, then copy each `plan_digest` into the
mapping. If a journal exists, the dry-run also reports its progress.

### 4. Apply

Prerequisite: the v2 storage (the admin's ordinary, distinct v2 storage directories behind `--state`)
must already be set up. Legacy destinations are never given to v2 in any form.

```sh
linux/migration/okdisk-migrate migrate --dest /mnt/old-a --dest /mnt/old-b \
    --mapping mapping.json --state /srv/okdisk/state --journal /srv/okdisk/migration-journal.json \
    --okdiskctl build/okdiskctl --apply [--require-read-only-mount] [--work-dir /srv/okdisk/staging]
```

`--apply` re-inventories and re-hashes everything. It refuses a folder whose plan no longer matches
its `plan_digest`. For each ready folder:

1. The journal records `mkdir_pending`, the tool runs `mkdir v2_name R`, and the journal records the
   returned `dir_id`.
2. For each file: stage and re-hash, journal `putting`, `put DIRID PATH STAGED KEY`, journal `put`,
   `get` and compare, journal `verified`.
3. The journal records `complete`.

`PATH` is the tree-relative path with `/` separators (for example `notes/2026/plan.md`). `KEY` is
`okmig1-` + a hash of (migration_id, dir_id, path, sha256), so a retry repeats the same request.

Exit codes: `0` = all mapped folders complete, `2` = some folders blocked or need operator action,
`1` = failure (rerun after fixing the cause). Only one `--apply` can run per journal (`flock`).

### Retries and recovery

- **Rerun the same command.** Verified files are skipped. Files left in `putting` or `put` are
  re-staged and re-sent with the same idempotency key, then verified. A completed folder makes no
  further v2 calls.
- **Content changed after the v2 directory was created** (the plan digest differs from the journal):
  the folder becomes `action_required`. Investigate it. To migrate the new content, give the folder
  a new `v2_name` in a new journal or migration.
- **Read-back mismatch**: the folder becomes `action_required` with `verify_failed` and is not
  retried automatically. Check the v2 core before doing anything else.
- **`mkdir` outcome unknown** (crash, timeout, non-zero exit, or unparseable output): the folder
  stays `mkdir_pending`. The tool never runs `mkdir` again for it and never looks a directory up by
  name. If v2 shows that the directory was created by this tool and is empty, rerun with
  `--recover-dir '<host>/<folder_id>=<id>'`. Otherwise use `--forget-pending '<host>/<folder_id>'`
  and choose a new `v2_name`; the old name stays reserved in the journal. If `okdiskctl` could not be
  executed at all, the pending entry is removed automatically.

## Limits and known gaps

- The v2 contract has no `list` or `stat`. The tool can't prove that a v2 directory is empty or
  enumerate extra content. Freshness comes from creating the directory itself and journaling its id.
  An operator-supplied `--recover-dir` id is trusted.
- The behaviour of `put` with an idempotency key is assumed to be "same key + same request = no-op
  success". If the core does not dedupe, a retried `put` simply rewrites identical bytes.
- Only file contents are migrated. Swift-side mtimes, permissions, xattrs, ACLs, empty directories,
  symlinks and special files are not. They are reported, and their omission must be acknowledged.
- `excluded_patterns`, schedules and the Swift `okdisk.db` are not migrated. Configure those in v2.
- The inventory reads and hashes every replica in full, so it costs one full read of each old disk.
  A run with `--apply` reads each uploaded file once more (staging), plus one v2 read-back.
- `.okdisk.lock` is not taken, because taking it would require writing to the legacy disk. Don't run
  the Swift app against these disks during migration; read-only mounts guarantee this.
- A file that changes while it is being read is reported as a `read_error`. Staging rejects bytes
  that differ from the inventory hash. The tool does not detect a change that happens after staging
  and restores the same bytes, but in that case the uploaded data is still exactly what was reviewed.
- Hostnames and folder ids are taken from directory names. A marker that contradicts its location is
  a `marker_problem`.

## Tests

```sh
python3 -B -m unittest discover -s linux/tests -p 'migration_test*.py' -v
```

`make test-migration` runs the same suite, and `make test` includes it. `make test-integration` also
runs `RealCoreMigrationTest`, which migrates a small legacy folder through the real `build/okdiskctl`
(it is skipped unless `OKDISK_CLI` is set).

The fixtures in `linux/tests/migration_fixtures/legacy_swift/` reproduce the Swift on-disk format
byte for byte: `JSONEncoder` pretty-printed, sorted keys, unescaped slashes, real
`okdiskFolderID`-derived ids, a pre-redesign `okdisk.metadata.jsonl`, a symlink in a tree, unicode
names, and user `data/`/`tmp/` directories inside a tree. `linux/tests/migration_fake_okdiskctl.py`
implements the CLI contract, with fault injection for crashes after `put`, failed `put`s, corrupted
`get`s and lost `mkdir` results.
