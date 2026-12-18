# Design

## Idea

Each checkout writes only its own files in the synced folder.
So the sync tool never has two versions of one file.
The helper reads all checkouts' files and combines them into one remote.

## Folder layout

```
README.txt                what the folder is, the same text in every version
v1-{format}/              this version's data; object format: sha1 or sha256
  objects/pack/           the store: shared objects
  {checkout ID}.git/      checkout repo: one bare repo per checkout
```

The remote URL names the folder, never a version folder in it.

### Versions

Each layout version keeps its data in its own folder `v{n}-{suffix}`:
`v`, the version number (from 1, without leading zeros), a dash, and a suffix the version defines.
This naming and `README.txt` never change; everything inside a version folder may change with the next version.

- A version writes only in its own folder, and `README.txt` if missing.
- A missing folder reads as an empty remote, with a warning.
  The first push creates it: the version folder first, then `README.txt`.
- A helper checks the folder's top level in this order.
  Only version entries (names starting with `v`, digits and a dash), old markers and `README.txt` count;
  everything else is ignored.
  1. A newer version's entry: refused; upgrade git-remote-syncfolder.
  2. A marker file `git-remote-syncfolder-marker-*` from a release before version folders:
     refused; push to a new folder to migrate. Its number is unrelated to version numbers.
  3. A version entry that is not this version's, such as `v0-…`, `v01-…` or a sync tool's conflicted copy,
     or folders for both object formats: refused, naming them.
  4. This version's folder: used.
  5. Only `README.txt`: refused, as the folder may not have synced completely.
  6. Anything else, even an empty folder: refused.

### Contents

Paths in this document are inside `v1-{format}/`.

- A checkout ID is 32 hex characters: a hash of a random seed, the machine and the checkout's Git directory.
  The seed is stored in the local `remote.{name}.syncfolderid` config.
  The machine is its machine ID, or else its hostname; the machine ID is never stored or shown.
  Names of conflict refs (branches, tags, ...) and the helper's messages show only its first eight characters.
- Objects go into new pack files, each named by its content hash, so packs never conflict.
- Each checkout repo uses the shared objects via `alternates`.
- A push writes its pack in `{checkout ID}.git/syncfolder/` first, then moves it to `objects/pack/`.
  So the store never holds a partial pack.

## Push records

- A checkout repo holds a log: the ref `refs/syncfolder/log`.
- Each push adds one commit to it, so a push arrives completely or not at all.
- The commit lists the pushed refs and their new values.
  Each pushed value of a ref is an entry; a later push can replace it (see Replacing).
- It also records the push date and the checkout's readable name (`{hostname}:{path}`).
- The plain branches in a checkout repo are only a snapshot for recovery.
  The helper does not read them.
- After each push, the checkout repacks its repo geometrically (`git repack --geometric=2`),
  so its file count stays bounded.

## Partial sync

The sync tool may deliver a log before its objects.
The helper accepts a checkout's log only once the objects of its entries that no accepted push replaced are present.
Objects of replaced entries may be gone (see Garbage collection).
Until then, it keeps using the last accepted log.

Logs can replace each other's entries, so the helper decides all changed logs together.
It first tries to accept them all.
It drops each log that lacks objects of an entry no accepted or still-tried log replaced, keeping its earlier one,
and repeats until no log drops.
So the order in which it reads them does not matter.

A folder log whose commits have not all synced yet does not mean the folder was replaced.
Only a missing log, or a complete one without the cached log, resets the cache.
If objects of an accepted log go missing, the helper keeps the refs.
Until they are back, a fetch or a push that needs them, and cannot restore them, fails.
If a ref's value itself is missing, the failure names the ref.

Since a log is accepted only with these objects, a missing object was deleted, not delayed.
At worst, another pack holding it is still syncing; restoring it then only adds a duplicate.
So each push, even a dry run, first checks the values of accepted entries that no push replaced.
In one commit walk, it also checks the commits below them.
It puts what its local repo has of the missing objects back as a new pack.
Objects no checkout has can only come back from the sync tool's version history.
Until then they block only what needs them: a new log is checked only for its new values,
and a push excludes only values the store has.
A fetch warns of these missing values, which it may need, and names both repairs:
push from a checkout that has them, or restore their packs from the sync tool's version history.

## Online-only files

A sync tool may keep files online-only: listed, but downloaded only when read.
Offline, the read waits (Dropbox) or fails after a few seconds (iCloud Drive).
On macOS, File Provider sync tools such as Dropbox and iCloud Drive mark them, and checking the mark downloads nothing.
Directories can be online-only too, and listing one downloads it.
So each command first downloads the online-only directories on the way to the folder, top down,
then the version folder's online-only files and directories by reading or listing them.
It says so once, before the first download, with how many files and how large, as far as known:
files in online-only directories are not counted.
It downloads each at most once per run.
If one stays online-only, as offline or before another machine has finished uploading it,
the command stops and names it: Git fails on a pack it cannot read, so nothing else may run.
Online-only files without the mark, as in Dropbox's older macOS mode, read as empty and count as not synced yet.

## Combining packs

A push writes one pack; after each push, a checkout combines the store's packs to keep their number small.
`--gc` combines them too, but also drops garbage (see Garbage collection); a push drops none.

- Packs rank by generation (highest first, see below), then by object count (most first), then by name.
- A pack keeps all its objects; only `--gc` lets a pack older than `{time}` drop its garbage.
- A pack is covered if each object it keeps is also kept by an earlier-ranked pack that is not older than it;
  different objects may use different packs.
  So an object's newest copy never moves into an older pack,
  and a pack younger than `{time}` keeps protecting a push whose log has not arrived yet.
  A pack whose objects only older packs also keep stays until a newer pack, such as a merge, covers it;
  one may never come.
- A covered pack goes once a cover at least a day old exists for each object it keeps.
  So of the packs keeping an object, the earliest-ranked one stays, however stale the views were,
  until `--gc` deletes it as garbage.
- The day lets a pack this machine wrote upload before the deletions it allows;
  otherwise, losing the machine in between would lose objects that had already synced everywhere.
  This is a heuristic, as time offline or asleep counts too.
  If it fails, the next push of a checkout that has the objects restores them (see Partial sync).
  `--gc --confirm-uploads-done` skips the day: the user confirms this machine's packs have uploaded;
  another machine's have anyway.
  A run deletes before it writes, so its own new pack never covers a deletion in that run.
- Ages are file modification times, a future one counting as now.
  A new pack's time is the later of now and its inputs' times, so it is never older than an input.
  If the sync tool loses modification times, the waits may be wrong,
  but the earliest-ranked pack keeping an object still stays.
- Packs are grouped by file size, in powers of 8.
  A run merges the lowest group with at least eight uncovered packs that may be inputs;
  with `--gc`, the uncovered packs that drop garbage join it.
  It writes at most one new pack, holding what these inputs keep.
  A garbage-dropping pack also leaves out each input's objects that a cover of that input already keeps, to upload less.
  With the new pack, the inputs are covered at once, so they are not inputs again; they go once it is a day old.
  If the deletions reach a peer first, it keeps its earlier state or sees objects as not synced yet,
  until the new pack arrives.
- Only a complete pack whose whole content hashes to its trailer may cover, be deleted or be an input.
  Packs still syncing are never touched.

### Generations

A new pack must rank before its inputs to cover them; otherwise they would never go.
Object count alone cannot ensure it: a garbage-dropping pack can be smaller than an input,
and a merge can match its largest input.

So packs rank first by generation.
A generation marker is a tiny blob with the content `git-remote-syncfolder generation {n}` and a newline.
A pack's generation is the highest `n` for which it holds markers 1 to `n`.
A new pack holds every marker up to one more than the highest generation in the store,
unless it holds all its inputs' objects, markers included, and more than any one input.
Either way, it ranks before its inputs.
A pack holding all objects of another holds its markers too, so it never ranks later.

## Combining the logs

All checkouts compute the same view, the refs they show, from the same logs.

1. An entry (see Push records) is hidden if a later push replaced it (see below).
2. An entry is also hidden if another entry's commit contains it.
   A fast-forward simply wins.
3. The remaining entries are live.
   If there is one, it is the ref.
4. If there are several, the pushes diverged.
   The newest push keeps the name.
   Each other one becomes a conflict ref (see Conflict refs), unless it holds the same value.
   `HEAD` gets none; it just shows the newest.

"Newest" is the push date (by the pushing computer's clock), not the commit date.
Ties go by checkout ID, then by push ID.

## Replacing

A push replaces the entries it has seen:

- every entry its new value contains;
- every earlier entry of the same checkout;
- the shown entry, even on a force push.

Other diverged entries that it does not contain stay live.
So a push never silently discards someone else's work.

A delete is a push without a value.
Deleting a conflict ref replaces only its entry.

## Pushing

The helper does not re-implement Git's push rules; Git checks them itself.
Before sending a push, Git compares it with the values the helper advertises.
It rejects a non-fast-forward without force, a stale `--force-with-lease`, and a moved tag.
For that, Git needs the advertised commits locally; without them, it rejects a normal push
with "fetch first" and passes a forced one on unchecked.

So before advertising, the helper copies the objects of all advertised refs into the local repo.
It changes no ref, like a fetch that updates nothing.
The cache stays locked until the push ends, so the advertised values stay valid.
The names of pushes that lost to a name clash are advertised too, so Git checks pushes to them.

A push reaching the helper has passed Git's checks,
so an update to a commit not containing the shown one is forced and recorded as such.

The helper only checks what a Git server checks on its side, plus this remote's own rules:

- a branch must hold a commit;
- a ref without a namespace, like `refs/stash`, can only be deleted;
- `HEAD` can't be pushed; the helper sets it on the first push;
- a pushed name must not clash with a shown name (see Conflict refs);
- a name with a `sync-conflict` part accepts only deletes;
- `refs/syncfolder/` is reserved.

If one of these rejects a ref, the whole push is rejected.

## Conflict refs

Git can't store some pairs of names together, such as `feature` and `feature/x`, or `Topic` and `topic`.
The helper treats case variants as clashes on every system, since some checkouts can't store both.
Like a server, it rejects a push whose name clashes with a shown name, unless the push deletes that name.

Concurrent pushes, and the lost changes a copied checkout pushes again, only meet after syncing.
A push then loses if pushes diverged (see Combining the logs), or if its name clashes with a newer push's.
A fetch reports it, and it is shown as a conflict ref:
its name gets `sync-conflict/{short ID}/` after the namespace, so `refs/heads/main` becomes `refs/heads/sync-conflict/{short ID}/main`.
`{short ID}` is the first eight characters of the pushing checkout's ID.

- To keep its change, get it where you want it, usually by merging, then delete the conflict ref.
- Pushes to a name with a `sync-conflict` part (case-insensitive) are rejected, except deletes.
  This keeps such names free for conflict refs.
- If a conflict ref still clashes, for example because two checkout IDs start with the same eight characters,
  it is not shown, with a warning; `--status` lists it.

## Local cache

Each checkout has a private bare repo in `.git/syncfolder/{checkout ID}/`.
Git fetches from it, not from the folder.

```
HEAD, refs/…                      the combined view
refs/syncfolder/logs/{ID}         the last accepted log of each checkout
refs/syncfolder/self              this checkout's own last log (see Copied checkouts)
refs/syncfolder/tmp/{ID}          a fetched log until the cache accepts or drops it
```

If a ref other than `HEAD` can't be stored there, only that ref is skipped, with a warning.
The cache is locked while a session uses it, so a reset never removes what a transfer reads.

An object in `HEAD`, which a server could not hold, is ignored with a warning, and so is a `HEAD` that points to a branch not shown.
Without a usable `HEAD`, the cache points it at `main`, or else at the first branch by name; without any branch, it keeps its old target.

`--status` and `--log` only read the cache: they show the state of the last fetch or push and change nothing.

## Copied checkouts

A checkout moved or copied to another path or machine gets a new ID at once, before it writes to the folder.
So each `{checkout ID}.git` keeps a single writer.

A copy at the same path with the same machine ID, such as in a cloned VM, keeps the ID.
The helper notices when the folder's log does not descend from `refs/syncfolder/self`, its own last log.
The next push then takes a new ID and pushes the lost changes again.
This works per ID: changes lost before the checkout's ID changes are not pushed again.

## Garbage collection

Garbage collection (GC) deletes objects no ref needs any more, such as a large file that was force-pushed away.
It runs only when called, never on its own:
`git-remote-syncfolder --gc [--expire={time}] [--confirm-uploads-done] [{remote}]`.
`{time}` uses Git's date format, as in `git prune --expire`; the default is `2.weeks.ago`.

### What is garbage

GC keeps everything reachable from:

1. the accepted entries no push replaced: every view needs them;
2. the entries a push replaced at or after `{time}`, by the date of the first push that replaced them.

Garbage is what the entries replaced before `{time}` reach, except what GC keeps.
Objects no accepted entry reaches are never garbage: they may belong to a log that has not synced yet.

GC starts like a push: it refreshes the cache and repairs what the folder lost (see Partial sync).
It then stops and names the refs unless the store holds everything the first group reaches:
a walk cannot see past a missing object, so what lies below it would look like garbage.
For the second group, GC keeps what the walk can still find.

Both the kept objects and the garbage come from full walks; excluding the kept values would shorten the walk,
but Git may then still list objects they reach, such as a file deleted and later added again.

### What GC changes

GC combines the packs with this garbage (see Combining packs); packs younger than `{time}` keep all their objects.
An old pack with garbage usually has no cover yet, so the first run writes one,
and a run at least a day later deletes the pack; GC says when.
To free the space sooner, wait until the sync tool has uploaded the new pack, then run `--gc --confirm-uploads-done`.
An old pack holding only garbage keeps nothing and goes at once.

GC reports what it deleted and what a later run will delete.
While old and new packs coexist, the folder needs room for both.

### Why waiting `{time}` is safe

GC judges garbage by its own view. An object it deletes could still matter to:

- a machine that has not seen the replacing push yet: it still shows that entry as live;
- a machine that pushed before seeing it: its push leaves out the objects below entries it saw as not replaced;
- a copied checkout whose log another copy overwrote: the entries its pushes replaced are back
  until its next push replaces them again (see Copied checkouts).

All three need a view older than `{time}`, such as a machine offline that long,
or a clock that is wrong by that much, since push dates come from the pushing computer.
Even then, nothing is lost while a checkout has the objects: its next push restores them (see Partial sync).
Until then, other machines show only the logs they can accept.

