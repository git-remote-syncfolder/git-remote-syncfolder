# Design

## Idea

Each checkout writes only its own files in the synced folder.
So the sync tool never has two versions of one file.
The helper reads all checkouts' files and combines them into one remote.

## Folder layout

```
README.txt
git-remote-syncfolder-marker-v2-{format}   object format: sha1 or sha256
objects/pack/                              shared objects
{checkout ID}.git/                         one bare repo per checkout
```

- The first push creates the folder.
  An existing folder without a marker is rejected, even an empty one.
- A checkout ID is 32 hex characters: a hash of a random seed, the machine and the checkout's Git directory.
  The seed is stored in the local `remote.{name}.syncfolderid` config.
  The machine is its machine ID, or else its hostname; the machine ID is never stored or shown.
- Objects go into new pack files.
  A pack's name is its content hash, so packs never conflict.
- Each checkout repo uses the shared objects via `alternates`.
- A push writes its pack in `{checkout ID}.git/syncfolder/` first, then moves it to `objects/pack/`.
  So the store never holds a partial pack.

## Push records

- A checkout repo holds a log: the ref `refs/syncfolder/log`.
- Each push adds one commit to it.
- The commit lists the pushed refs and their new values.
- It also records the push date and the checkout's readable name
  (`{hostname}:{path}`).
- The plain branches in a checkout repo are only a snapshot for recovery.
  The helper does not read them.
- After each push, the checkout repacks its repo geometrically (`git repack --geometric=2`),
  so its file count stays bounded.

A push is one commit on one ref.
So it arrives completely or not at all.

## Partial sync

The sync tool may deliver a log before its objects.
The helper uses a checkout's log only once all its objects are present.
Until then, it keeps using the last complete one.
A folder log whose commits have not all synced yet does not mean the folder was replaced.
Only a missing log, or a complete one without the cached log, resets the cache.
If objects of an accepted log go missing, the helper keeps the refs.
Until they are back, a fetch, or a push that cannot restore them, fails, naming each ref.

Since a log is accepted only with all its objects, a missing one was deleted, not delayed;
at most a pack holding it is late, and restoring it only adds a duplicate.
So each push, even a dry run, first checks the accepted logs' values and, in one commit walk, the commits below them,
and puts what its local repo has of the missing objects back as a new pack
(with Git before 2.43, only if it has every missing commit).
Objects no checkout has can only come back from the sync tool's version history.
Until then they block only what needs them: a new log is checked only for its new values,
and a push excludes only values the store has.
A fetch warns of missing values of accepted logs, which it may need, and names both repairs too.

## Combining packs

A push writes one pack.
After each push, a checkout combines the store's packs:

- A pack is deleted if an earlier-ranked pack at least a day old holds all its objects.
  Packs rank by object count (most first), then by name.
  Every deletion has a complete, content-verified cover holding all its objects and ranking strictly earlier.
  So a deletion never loses an object, however stale the views were.
- The day, by the cover's file modification time, lets a pack this machine wrote upload before the deletions it allows;
  otherwise, losing the machine in between would lose objects that had already synced everywhere.
  This is a heuristic, as time offline or asleep counts too.
  If it fails, the next push of a checkout that has the objects restores them (see Partial sync).
- Only a pack whose whole content hashes to its trailer may cover, be deleted or be merged.
- Packs are grouped by file size in powers of 8.
  The lowest group with at least eight packs that no other pack holds is merged into one; a run merges at most one group.
  So a merged pack's inputs stay for a day, but are not merged again.
  If the deletions reach a peer first, it keeps its earlier state or sees objects as not synced yet, until the merged pack arrives.
- Packs still syncing, or otherwise incomplete, are never merged or deleted.

No object is ever deleted, so unreachable objects stay.
Accepting a log, writing a push and the repair with its hints rely on that:
the store must keep everything any accepted entry reaches, replaced ones included.
To drop unreachable objects, push everything to a new folder.

## Combining the logs

All checkouts compute the same view from the same logs.

1. Every pushed value of a ref is an entry.
2. An entry is hidden if a later push replaced it (see below).
3. An entry is also hidden if another entry's commit contains it.
   A fast-forward simply wins.
4. The remaining entries are live.
   If there is one, it is the ref.
5. If there are several, the pushes diverged.
   The newest push keeps the name.
   Each other one appears as `{ref}-{checkout ID}`, unless it holds the same value.
   `HEAD` gets no such name; it just shows the newest.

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
Deleting `{ref}-{checkout ID}` replaces only that entry.
Pushing a commit to such a conflict name is rejected; merge it instead.
Pushing a commit to a renamed name is rejected too; see Name clashes.

## Pushing

The helper does not re-implement Git's push rules; Git checks them itself.
Before sending a push, Git compares it with the values the helper advertises.
It rejects a non-fast-forward without force, a stale `--force-with-lease`, and a moved tag.
For that, Git needs the advertised commits locally.
Without them, Git rejects a normal push with "fetch first" and passes a forced one on unchecked.

So before advertising, the helper copies the objects of all advertised refs into the local repo.
It changes no ref, like a fetch that updates nothing.
The cache stays locked until the push ends, so the advertised values stay valid.
Renamed and dropped names are advertised too, so Git checks pushes to them.

A push that reaches the helper has passed Git's checks.
An update to a commit that does not contain the shown one is therefore forced, and recorded as such.

The helper only checks what a Git server checks on its side, plus this remote's own rules:

- a branch must hold a commit;
- a ref without a namespace, like `refs/stash`, can only be deleted;
- `HEAD` can't be pushed; the helper sets it on the first push;
- a pushed name must not clash with a shown name (see Name clashes);
- a conflict name accepts only deletes;
- `refs/syncfolder/` is reserved.

If one of these rejects a ref, the whole push is rejected.

## Name clashes

Git can't store some pairs of names together.
Examples: `feature` and `feature/x`, or `Topic` and `topic` on macOS.
Like a server, the helper rejects a push that clashes with a shown name.
Deleting that name in the same push is fine.
It treats case variants as clashes on every system, since some checkouts can't store both.

Concurrent pushes, and the lost changes a copied checkout pushes again, only meet after syncing:

- The older push loses.
- It gets `-{checkout ID}` on its first name part: `feature-{checkout ID}/x`.
- If even that clashes, it is not shown.
- Each rename or drop is reported as a warning.

While the other name is shown, the renamed name and its original accept only deletes.
To update it, push under another name.

## Local cache

Each checkout has a private bare repo in `.git/syncfolder/{checkout ID}/`.
Git fetches from it, not from the folder.

```
HEAD, refs/…                      the combined view
refs/syncfolder/logs/{ID}         the last complete log of each checkout
refs/syncfolder/self              this checkout's own last log (see Copied checkouts)
refs/syncfolder/tmp/{ID}          a fetched log until its objects are complete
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
