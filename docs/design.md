# Design

Git expects one answer to “where does `main` point?” Two machines can push different
answers before their folders sync. Instead of making both machines update the same
branch file, `git-remote-syncfolder` gives **each checkout its own push log**.

1. **Push.** Write the new Git objects to a shared store. Record the branch and tag
   changes together in the pushing checkout's log.
2. **Sync.** The sync tool copies files in any order. If a log arrives before its
   objects, the helper keeps using the last complete version of that log.
3. **Fetch.** Combine the usable logs into one set of branches and tags. With the
   same logs and objects, every checkout computes the same result.

## Assumptions

- **Sync can be delayed or incomplete.** The sync tool may deliver files and deletions
  in any order, so each machine can temporarily see a different, incomplete folder.
- **All changes originate in `git-remote-syncfolder`.** The sync tool only propagates
  those changes. The design assumes no manual edits or other arbitrary modifications.

## Two pushes to `main`

A laptop and a desktop start at the same commit. Each makes a different change and runs
`git push origin main` before the folder syncs. Neither push has seen the other.

| Push time (pusher's clock) | Checkout | Commit | After sync and `git fetch origin` |
| --- | --- | --- | --- |
| 10:00 | Laptop | Change A | `origin/sync-conflict/a13e9c02/main` |
| 10:05 | Desktop | Change B | `origin/main` |

The newer push keeps the name. On the laptop, `main` still points to Change A.
`git merge origin/main` brings in Change B. Pushing the merge with `git push origin main`
removes the conflict branch from the remote. Both changes are now on `main`.

## Folder layout

![The synced folder holds one repository per checkout and a shared object store. The laptop checkout keeps its own cache under .git/syncfolder/.](layout.svg)

`syncfolder::~/sync/project` names the root. Inside `v1-sha1/` (or `v1-sha256/`):

- **`{checkout ID}.git/`** is a bare Git repository with one writer. Its `refs/syncfolder/log`
  points to a chain of commits, one per push. Its ordinary branches and tags are a
  [recovery snapshot](../README.md#recovery) of the combined view at its last push, without
  [conflict refs](#which-refs-does-git-see). The helper reads the log, never the snapshot.
- **`objects/pack/`** holds the project's Git objects in packs named by content. All checkout
  repositories use this store through Git's `objects/info/alternates`. Different contents
  get different names, so checkouts can add packs independently.

**Outside the synced folder**, the helper keeps a private bare repository in the Git
common directory, usually `.git/syncfolder/{checkout ID}/`. Linked worktrees share it.
This cache holds the last accepted logs and the combined view. Git fetches from it.
`--status` and `--log` read it without refreshing it.

### What's in a push log?

A log commit records the push time and checkout (`hostname:path`). Its message has one
**entry** per changed ref (branch, tag, etc.). For example, with IDs shortened:

```text
refs/heads/main updated to 79ba2c1, replaces 533c8ef
refs/tags/preview deleted, replaces 8415bf2
```

`79ba2c1` is a **project commit**. `533c8ef` is a **log commit** whose entry for `main`
this push replaces. Other refs in that log commit are unaffected. Keeping these two
histories separate lets the helper record a deletion or force push even when the new
project history no longer contains the old one.

## Fetch: build the remote view

1. Lock the local cache and read the tip of each checkout's log.
2. [Accept complete updates](#which-logs-are-ready) and keep the earlier state for the rest.
3. [Combine the accepted logs](#which-refs-does-git-see) and write the resulting refs to the cache.
4. Run `git upload-pack` on the cache, hiding `refs/syncfolder/`. Hold the lock until the
   transfer ends so another session cannot reset the cache underneath it.

### Which logs are ready?

Suppose the laptop receives the desktop's log before the pack containing Change B.
The laptop warns and still shows Change A as `origin/main`. Once the pack arrives,
the next fetch shows both branches. An update to several refs in one push appears
all at once.

One log can replace entries in another, so checking logs one at a time could require
objects that garbage collection has already removed. Instead:

1. Fetch all changed logs into temporary refs. Try every readable update together,
   using the cached versions for unchanged or unreadable logs.
2. Cross out replaced entries in this tentative set. For each proposed log, check only
   values that were not already among the cache's unreplaced tips. Walk their objects,
   stopping at previously accepted tips that are still present.
3. If a walk fails, set that log aside and fall back to its cached version, if any.
   Repeat step 2: an entry that the rejected log replaced may now need its objects again.
4. When no more logs drop out, save the remaining updates. Each failed round removes at
   least one candidate, so this finishes regardless of directory order.

### Which refs does Git see?

1. **Apply replacements.** Cross out every entry named by a replacement, including those
   named by deletes. Group the remaining values by ref. A delete supplies no value:
   a concurrent update it never saw survives.
2. **Prefer fast-forwards.** Hide a commit if another candidate for that ref descends
   from it. Follow tags to commits for this comparison. Keep an explicit rewrite even
   if it points back to an ancestor: the rewind was intentional.
3. **Name the tips.** The newest remaining push gets the original name. Use the pushing
   machine's clock, not the project commit date or arrival order. Break ties by smaller
   checkout ID, then smaller log commit ID.
4. **Expose divergence.** For each other tip whose value differs from the winner's,
   insert `sync-conflict/{short ID}/` after the namespace, e.g.
   `refs/heads/sync-conflict/a13e9c02/main`. The short ID is the first eight characters
   of the checkout ID. `HEAD` gets no conflict ref.
5. **Resolve name clashes.** Assign names newest first. If `feature` and `feature/x`,
   or `Topic` and `topic`, meet after sync, give the older one a conflict name even
   when the values match. If that name also clashes, warn and list it in `--status`.

### Automatic merging

With `syncfolder.automerge` set, a checkout computes merges as part of its view. It writes
neither logs nor objects to the folder, so checkouts never merge each other's merges.
For each visible branch with several tips:

1. **Skip the branch** if a tip is an explicit rewrite, or if only some tips contain what
   a force push or delete dropped: a merge could bring it back. Check the entries that
   each tip builds on, since GC may have deleted the commits, and the dropped commits
   that are still there, since a tip can contain them without its log telling. Only if
   both traces are gone can a merge bring something back.
2. **Merge from the oldest push to the newest** with `git merge-tree`, the newer one as first
   parent. A later push then extends the merge others already fetched. If a push
   conflicts, start again from it; the older ones stay conflict refs. Any other error
   leaves the branch unmerged.
3. **Show the result** as the branch, without the conflict refs it includes.

The commit's author, message and date (that of the newer push) are fixed, and the merge uses
the newer push's `.gitattributes` but no user configuration. So checkouts with the same logs
normally compute the same commit.

A push on top of a merge publishes it like any other new history. A force push or delete
replaces every entry in it; otherwise they would reappear. Everything else, such
as recovery snapshots, accepting logs, repair and GC, uses the unmerged view. Therefore
merges live in the cache's `merges/` directory, apart from its own objects: a computed merge
must not hide that the same commit, pushed by someone else, has not synced yet. The directory
goes once no stored branch is a merge. While it exists, partial clones get complete history,
since nobody may be able to send an outdated merge later.

If a merge produces an object the shared store already holds, Git may update that pack's
modification time. This only delays its cleanup.

### HEAD and unusable names

The cache skips refs it cannot store with a warning. `HEAD` must point to a visible
branch. Otherwise prefer `main`, then the first branch by name. With no branch, leave
the cache's `HEAD` alone.

## Push: publish one log commit

1. **Refresh** the cache as for fetch and [try to repair missing objects](#missing-objects).
   Keep the cache locked through the push.
2. **Let Git check the update.** Copy the objects of the advertised push targets into
   the working repository without moving local refs. Include original names hidden by
   clashes. Git can now check fast-forwards, tag updates and `--force-with-lease`.
3. **Prepare the entries.** For each ref, record the new value or deletion and
   [what it replaces](#which-entries-does-a-push-replace). Mark a commit update that
   does not contain the shown tip as a rewrite (`force`).
4. **Check the proposed view.** Reject the whole batch if any update breaks the
   [push rules](#push-rules). A dry run stops here.
5. **Write the objects first.** Stop if Git cannot read this checkout's log ref.
   Pack the new history, excluding present tips of unreplaced entries. Stage the pack in
   `{checkout ID}.git/syncfolder/`, then move it into `objects/pack/`, index last.
   Discard empty packs.
6. **Publish the push.** Append one commit to this checkout's log and advance
   `refs/syncfolder/log`. Update the recovery snapshot as far as possible.
   [Combine shared packs](#combining-packs) and repack the checkout's own log objects
   with `git repack --geometric=2`. Once 16 of the snapshot's refs are loose files, try
   to pack them into `packed-refs`, not counting per-worktree refs such as `refs/bisect/`,
   which Git never packs. The log ref stays a file of its own, so files synced out of
   order never hide it. Refresh the cache.

### Which entries does a push replace?

Start with the entries for this ref that the checkout has seen and that no push has
already replaced. Replace the winner, this checkout's own entries, and entries hidden
by fast-forwards. For each other live tip, replace it only if the new value includes it.

This explains why a merge clears the example conflict, but a push from a third checkout
that only builds on Change B leaves Change A available. A push cannot replace
an entry it hasn't seen.

Deleting a conflict ref targets just its entry on the original ref. Use this when the
change is no longer needed or you kept it another way, such as by cherry-picking.

### Push rules

- A push needs a named remote and matching object format. Branches must point to commits.
- A push cannot target `HEAD` or create or update a branch named `HEAD`. When the remote
  has no `HEAD`, prefer the current branch if published, then `main`, then the first
  branch by name. If the chosen branch was pushed from `HEAD`, leave the choice to
  the cache's fallback rule.
- `refs/syncfolder/` is private. A ref without a namespace, such as `refs/stash`,
  or with a `sync-conflict` path component (case-insensitive) accepts only deletes.
- A pushed name must fit alongside the other names, including case and path prefixes.
  A push can free a clashing name by deleting it in the same batch.

## Missing objects

When packs are combined, a deletion can arrive before the replacement pack. If objects
disappear **after acceptance**, the helper keeps the accepted refs. A fetch or push fails
if a tip it needs is missing; a gap deeper in history can also break a transfer.

1. Before a push (even a dry run) or `--gc`, check the tips of unreplaced entries and
   walk their commit history.
2. If a tip or commit is missing, walk the reachable objects again with the working
   repository available. Pack what it can supply that the store lacks, then refresh.
3. If the writing machine was lost before uploading its pack, push from a checkout
   that has the missing history or restore the packs from the sync tool's version history.

## Storage maintenance

Two waits serve different purposes. **Two weeks** by default protects checkouts with
an older view. **One day** gives a replacement pack time to upload before deletions sync.

### Garbage collection

Only `--gc` discards unreachable project data. `--expire` sets the cutoff (default
`2.weeks.ago`). An entry's replacement date is the earliest push time that replaced it.

1. Refresh and repair. Stop if the store cannot reach every object needed by unreplaced
   entries, or if Git cannot read the log of an accepted checkout. Otherwise a gap could
   hide objects that are still in use.
2. **Keep** everything reachable from those entries, plus what is still reachable from
   entries first replaced at or after the cutoff.
3. **Collect** everything reachable from entries first replaced before the cutoff,
   minus the keep set. Walk both sets in full: a file removed and later restored
   can occur in both. Objects neither walk sees may belong to a push still syncing.
4. Combine packs, dropping garbage only from packs older than the cutoff. An old pack
   containing only garbage can go immediately.

**Why can GC take two runs?** A pack is a single file. Here, commits A and B share
a pack, but only B is garbage. Compare the history on the left with the packs on the right.

![After the two-week grace period, GC copies A into a new pack. A day later, another run deletes the old pack, leaving A and C.](gc.gif)

A machine offline beyond the cutoff, a skewed clock or a copied checkout can leave a
machine relying on objects another has collected. Its next push can restore missing
history from its local repository.

### Combining packs

Push and `--gc` use the same algorithm. A normal push keeps every object. Only complete
packs whose contents match their checksum can cover another pack, be merged or be deleted.

1. **Rank** packs by highest generation, then most objects, then name.
2. **Find redundant packs.** A pack is *covered* if every object it must keep is also
   kept by a higher-ranked pack at least as new. Different objects can have different
   covers. Ranking prevents two machines from each deleting the other's last copy.
3. **Delete** a covered pack only when each retained object has a cover at least a day
   old. This one-day wait is a heuristic: it gives the sync tool time to upload the
   covering packs. `--gc --confirm-uploads-done` skips the wait for existing packs.
4. **Choose inputs.** Group uncovered packs by file size in powers of eight. Take the
   smallest size group with at least eight eligible packs. For GC, also take uncovered
   packs that can drop garbage.
5. **Write at most one pack.** Merge what the inputs keep. When dropping garbage, omit
   objects already covered for their input. Only a later run can use the new pack
   to delete its inputs, even with `--confirm-uploads-done`.

**Generation** lets a smaller GC output outrank its inputs. A pack's generation is the
largest `n` for which it contains marker blobs 1 through `n`, each holding
`git-remote-syncfolder generation {number}` and a newline. A merge that contains all
inputs and more objects than any single input already outranks them. Otherwise write
markers through one above the highest generation at the start of the run.

**Age** uses file modification times, counting future times as now. A merge takes the
later of now and its inputs' times. The one-day wait is an estimate: a sleeping machine
or a sync tool that changes timestamps can defeat it.

## Folder and checkout identity

### Opening a folder

1. On macOS, download marked online-only directories along the path to the root
   before listing them.
2. Treat a missing root as an empty remote and warn. The first push creates the
   version directory before writing the common `README.txt`.
3. In an existing root, look for `v{number}-` entries, `git-remote-syncfolder-marker-*`
   and `README.txt`. Ignore unrelated files. A newer version requires an upgrade;
   a legacy marker requires migrating by pushing to a new folder.
4. Require exactly one supported version directory. Reject mixed formats, malformed
   version entries such as `v01-sha1`, and conflicted copies. A lone `README.txt`
   may indicate incomplete sync. An existing empty folder is not a remote.
5. On macOS, download marked online-only files and directories in the version folder.

The helper announces the wait once and stops if a marked placeholder remains.
Unmarked empty placeholders look like files that have not synced yet.

### Resetting the cache

The cache tracks accepted logs under `refs/syncfolder/logs/{ID}` and candidates under
`refs/syncfolder/tmp/{ID}`. Reset it if the synced folder root or this checkout's previously
recorded repository disappears, or if the object format changes.

For a peer, reset if a complete log no longer contains the accepted tip. If the log
ref itself is missing, first check whether the peer repository still holds that tip.
Keep the cache if it does, if a log's commits are still arriving, or if Git cannot
read the peer's refs.

### Copied checkouts

1. Derive the 32-hex-digit checkout ID from a local random seed
   (`remote.{name}.syncfolderid`), the machine ID (or hostname) and the absolute Git
   common directory. Moving to another path or machine normally changes the ID.
2. A cloned VM can keep the same ID. Before anything else, compare this checkout's log in the
   folder with its last known tip, `refs/syncfolder/self`. If the log does not descend from
   that tip, another copy has written under the same ID.
3. Take a new ID and stop the command: run it again, and push again what the other copy's log
   replaced. This check only covers history under the current ID.
