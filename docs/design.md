# Design

Git wants one answer to “where does `main` point?” But two machines can push different
answers before their folders sync. If both wrote their answer to the same file in the folder, one
answer could get lost.

So `git-remote-syncfolder` gives **each checkout its own push log**. No two checkouts write
the same file.

1. **Push:** store the new Git objects. Then add one entry per changed branch or tag to your
   own log.
2. **Sync:** the sync tool copies the files, in any order.
3. **Fetch:** read all logs and combine them into one set of branches and tags.

Every checkout that has the same logs and objects computes the same result.

## Words

| Word | Meaning |
| --- | --- |
| **checkout** | One local Git repository that uses the folder as a remote. |
| **push log** | The list of all pushes of one checkout. |
| **log commit** | One push in a push log. |
| **entry** | One line of a log commit: one ref and its new value. |
| **ref** | A branch, a tag or another Git name. |
| **tip** | The commit or tag object that a ref points to. |
| **view** | The branches and tags you see after all logs are combined. |
| **conflict ref** | An extra name for a push that lost against a newer one. |
| **pack** | A file that holds many Git objects. |
| **cache** | A private Git repository in your checkout. It holds the logs and the view. |

## Assumptions

- **Sync can be late or incomplete.** Files and deletions arrive in any order. For a while,
  each machine can see a different, incomplete folder.
- **Only `git-remote-syncfolder` changes the folder.** Nobody edits it by hand.

## Example: two pushes to `main`

A laptop and a desktop start at the same commit. Each makes a change and runs
`git push origin main`. Neither has seen the other's push.

| Push time | Checkout | Commit | After sync and `git fetch origin` |
| --- | --- | --- | --- |
| 10:00 | Laptop | Change A | `origin/sync-conflict/a13e9c02/main` |
| 10:05 | Desktop | Change B | `origin/main` |

The newer push keeps the name. Nothing is lost: the older push gets a conflict ref.

To combine them on the laptop:

1. `git merge origin/main` brings in Change B.
2. `git push origin main` pushes the merge.

The conflict ref disappears. `main` now has both changes.

## Folder layout

![The synced folder holds one repository per checkout and a shared object store. The laptop checkout keeps its own cache under .git/syncfolder/.](layout.svg)

The URL `syncfolder::~/sync/project` names the root folder. In it is `v1-sha1/` (or
`v1-sha256/`), which contains:

- **`{checkout ID}.git/`**: one bare Git repository per checkout. Only that checkout writes it.
  - `refs/syncfolder/log` is the push log.
  - The normal branches and tags are a [recovery snapshot](../README.md#recovery): the view at
    the last push, without conflict refs. The helper never reads them.
- **`objects/pack/`**: the Git objects of the project, shared by all checkouts. A pack is named
  after its content. So different packs never have the same name, and all checkouts can add
  packs safely. The checkout repositories find them through Git's `objects/info/alternates`.

The **cache** is not in the synced folder. It is in your checkout, usually at
`.git/syncfolder/{checkout ID}/`. Linked worktrees share it. Git fetches from the cache.
`--status` and `--log` only read it.

### What is in a push log?

Each push is one log commit. It stores the time and the checkout (`hostname:path`). Its
message has one entry per changed ref. For example, with short IDs:

```text
refs/heads/main updated to 79ba2c1, replaces 533c8ef
refs/tags/preview deleted, replaces 8415bf2
```

- `79ba2c1` is a commit of your **project**.
- `533c8ef` is a **log commit**. This push replaces its entry for `main`, and only that entry.

Why two histories? After a delete or a force push, the project history no longer shows what
was there before. The log still does.

## Fetch: build the view

1. Lock the cache. Read the newest commit of each log.
2. Accept the logs that are [ready](#which-logs-are-ready). Keep the earlier version of the
   others.
3. [Combine](#which-refs-does-git-see) the accepted logs. Write the result to the cache.
4. Let Git fetch from the cache with `git upload-pack`. Hide the private refs in
   `refs/syncfolder/`. Keep the lock until the transfer ends, so no other command resets the
   cache during the transfer.

### Which logs are ready?

A log can arrive before its objects. Then the helper warns and keeps the last complete version
of that log.

In the example, the laptop first gets the desktop's log, but not the pack with Change B. It
still shows Change A as `origin/main`. When the pack arrives, the next fetch shows both. One
push of several refs appears all at once.

A log can replace entries of another log. The objects of a replaced entry may already be gone.
So the helper does not check the logs one by one. It checks them together:

1. Fetch all changed logs. Assume that all of them are ready.
2. Ignore all replaced entries.
3. For each changed log, check that all objects of its new values are there. Skip a value
   that the cache already accepted, unless a push has replaced that entry. If the folder still has
   such a value, do not check its history again.
4. Is something missing? Put that log back to its earlier version, if there is one. Then
   repeat from step 2, because entries it replaced count again.
5. Is nothing missing? Accept the remaining logs.

Each round removes at least one log, so this always ends. The order of the logs does not
matter.

### Which refs does Git see?

1. **Remove replaced entries.** Deletes replace entries too. A delete only removes what its
   checkout had seen. A push it had not seen stays.
2. **Hide what is included.** If one tip contains another tip of the same ref, hide the
   contained one. The push time does not matter here. For tags, compare the commits they point
   to. Exception: this step never hides a force push, even if it goes back to an older commit.
   That was intentional.
3. **Pick the winner.** The newest push keeps the name. The clock of the pushing machine
   counts, not the commit date and not the order of arrival. But a push always counts as newer
   than those it replaces, even if its clock was behind. So it also wins over the conflicts it
   has seen. If two pushes are equally new, the smaller checkout ID wins, then the smaller log
   commit ID.
4. **Name the others.** Each other tip with a different value gets a conflict ref, such as
   `refs/heads/sync-conflict/a13e9c02/main`. The short ID is the first eight characters of the
   checkout ID. `HEAD` never gets a conflict ref.
5. **Solve name clashes.** `feature` and `feature/x` cannot exist together. The same is true
   for `Topic` and `topic`. The newer push keeps its name. The older one gets a conflict ref,
   even if both have the same value. If that name clashes too, the ref is not shown. The helper
   warns, and `--status` lists it.

### Automatic merging

With `syncfolder.automerge`, a checkout merges conflicting pushes in its own view. It writes
nothing to the folder. So checkouts never merge each other's merges.

For each shown branch with several tips:

1. **Skip it if a merge could bring back dropped commits.** That is possible if
   - a tip is a force push, or
   - only some of the tips contain what a force push or delete dropped.

   To find out, the helper checks two things:
   - The logs. But they do not know every commit that a tip contains.
   - The dropped commits. But garbage collection may have deleted them.

   If neither check finds a problem, the helper merges. In rare cases, both checks miss a problem.
   Then the merge brings something back.

   Also skip the branch if one of its conflict refs hides another conflict ref.
2. **Merge from the oldest push to the newest**, with `git merge-tree`. The newer push is the
   first parent. So a later push extends a merge that others already have. If a push conflicts,
   start again from that push. The older ones stay conflict refs. After any other error, the
   branch stays unmerged.
3. **Show the merge** as the branch. Hide the conflict refs it includes.

All checkouts normally compute the same merge commit. Its author, message and date are fixed;
the date is that of the newer push. The `.gitattributes` of the newer push apply. User settings
do not.

If you push on top of a merge, the merge is published like any other commit. A force push or
delete replaces all pushes in the merge. Otherwise they would come back.

Everything else ignores computed merges: recovery snapshots, accepting logs, repair and garbage
collection. For this reason the merges are in their own directory, `merges/` in the cache.
Otherwise a computed merge could hide that the same commit, pushed by someone else, has not
arrived yet. The directory is deleted when no branch needs it. While it exists, partial clones
get all objects. They could not load them later, because an old merge may be gone by then.

Merging can update the modification time of a shared pack. This only delays its cleanup.

### HEAD and names that cannot be stored

`HEAD` tells Git which branch to check out after a clone. It must point to a branch that is
shown. If it does not, the helper uses `main`, or else the first branch by name. If there is no
branch, `HEAD` stays as it is.

The cache may be unable to store a ref name. Then the helper skips it and warns.

## Push: add one log commit

1. **Refresh** the cache, as for a fetch. [Repair missing objects](#missing-objects). Keep the
   cache locked until the push is done.
2. **Let Git check the push.** Git needs the current remote commits for this, so copy them into
   your repository. Your branches do not move. Git then checks fast-forwards, tags and
   `--force-with-lease`. Refs that lost their name in a clash are checked too.
3. **Prepare the entries.** Each entry has the new value, or a delete, and
   [what it replaces](#what-does-a-push-replace). If the new commit does not contain the shown
   one, mark the entry as `force`.
4. **Check the result.** If one ref breaks the [push rules](#push-rules), reject the whole push.
   A dry run stops here.
5. **Store the objects.** Stop if Git cannot read this checkout's log. Put the new history into a
   new pack. Take each entry that is not replaced. If the folder has its value, leave out
   everything reachable from that value. Drop an empty pack. Build the pack in
   `{checkout ID}.git/syncfolder/`, then move it to `objects/pack/`. Move the index last.
6. **Write the log.** Add one log commit and move `refs/syncfolder/log` to it. Now the push
   counts.
7. **Clean up.**
   - Update the recovery snapshot. Skip refs that cannot be stored.
   - [Combine shared packs](#combining-packs).
   - Repack this checkout's log with `git repack --geometric=2`.
   - If 16 or more snapshot refs are single files, pack them into `packed-refs`. This does not
     count refs that Git never packs, such as `refs/bisect/`. The log ref always stays its own
     file, so files that sync out of order never hide it.
   - Refresh the cache.

### What does a push replace?

A push can only replace entries it has seen. For the pushed ref, it replaces:

- the winner,
- this checkout's own entries,
- entries that are hidden because another tip contains them,
- every other tip that the new value contains.

All other tips stay. In the example, the merge contains both changes, so it clears the
conflict. If a third checkout only builds on Change B, Change A stays as a conflict ref.

Deleting a conflict ref replaces only that one entry. Do this if you do not need the change, or
if you kept it another way, such as by cherry-picking.

### Push rules

- A push needs a named remote. The folder and the repository must use the same object format.
- A branch must point to a commit.
- You cannot push to `HEAD` or to a branch named `HEAD`. You can delete such a branch.
- `refs/syncfolder/` is private.
- Refs with a `sync-conflict` part, in upper or lower case, accept only deletes. The same is true
  for refs without a namespace, such as `refs/stash`.
- A new name must not clash with a shown name. You can delete the other name in the same push.

The helper sets `HEAD` itself if the remote has none. It prefers your current branch if that is
published, then `main`, then the first branch by name. If you pushed that branch with
`git push origin HEAD`, it does not store a choice. The
[normal fallback](#head-and-names-that-cannot-be-stored) then applies.

## Missing objects

After packs are combined, the deletion of an old pack can arrive before the new pack. Then
objects are missing for a while. The helper keeps the refs it has accepted. A fetch or push fails
if it needs a missing tip. A gap deeper in the history can also stop a transfer.

**Repair** runs before each push, also before a dry run, and before `--gc`:

1. Check the tips of all entries that are not replaced, and all commits below them.
2. Is something missing? Look for it in your own repository. Put what you have into a new pack.
   Then refresh.

A failed repair stops the push.

If a machine is lost before it uploaded its pack, push from a checkout that still has the
commits. Or restore the pack with the version history of your sync tool.

## Storage maintenance

There are two waiting times:

- **Two weeks** (the default) protect checkouts that have not synced for a while.
- **One day** gives a new pack time to upload before the old packs are deleted.

### Garbage collection

Only `--gc` deletes project data that nobody needs. `--expire` sets the limit. The default is
`2.weeks.ago`.

1. **Refresh and repair.** Stop if needed objects are missing, or if Git cannot read a changed log
   of an accepted checkout. Otherwise something that is still in use could look like garbage.
2. **Find what to keep:** everything reachable from
   - entries that are not replaced, and
   - entries that were first replaced at the limit or later.

   The time of a replacement is the push time of the earliest push that replaced the entry.
3. **Find the garbage:** everything reachable from entries that were first replaced before the
   limit, minus what to keep. Check both sets completely, because a file can be removed and come
   back later. Leave all other objects alone. They may belong to a push that is still syncing.
4. **Combine packs** and leave out the garbage. Only packs older than the limit lose garbage. An
   old pack with nothing but garbage is deleted at once.

**Why can this take two runs?** A pack is one file. In this picture, commits A and B are in the
same pack, but only B is garbage.

![After the two-week grace period, GC copies A into a new pack. A day later, another run deletes the old pack, leaving A and C.](gc.gif)

Sometimes a machine still needs objects that another machine deleted. This can happen if it was
offline longer than the limit, if a clock is wrong, or if a checkout was copied. Its next push
restores what its own repository still has.

### Combining packs

Each push and each `--gc` tidy up the packs in the same way. A push keeps every object. Only
complete packs with a correct checksum take part.

1. **Sort the packs.** First by highest generation, then by most objects, then by name. All
   machines get the same order. So two machines never delete each other's last copy.
2. **Find packs that are not needed.** A pack is *covered* if packs earlier in the order hold
   everything it must keep. Those packs must not be older than it. Several packs can cover it
   together.
3. **Delete covered packs**, but only if each object to keep is in a covering pack that is at
   least one day old.
   `--gc --confirm-uploads-done` skips this wait.
4. **Choose packs to merge.** Group the other packs by size, in powers of eight. Take the group
   with the smallest packs that has at least eight of them. `--gc` also takes packs that can lose
   garbage.
5. **Write at most one new pack.** If garbage is left out, also leave out objects that are
   already covered. A later run deletes the old packs, even with `--confirm-uploads-done`.

**Generation:** a pack without garbage can be smaller than the packs it replaces. It must still
come first in the order, so it gets a higher generation: one more than the highest at the start of
the run. The pack stores generation `n` as small marker objects 1 to `n`. Each holds the line
`git-remote-syncfolder generation {number}`, with a line break at the end.

A pack that leaves out garbage always gets new markers. A merge that keeps everything needs no new
markers if it holds more objects than every input. Then it comes first anyway.

**Age:** the age of a pack is its file modification time. A time in the future counts as now. A
merged pack gets the current time, or that of its newest input if that is later.

The one-day wait is only an estimate. It can be too short if a machine sleeps, or if the sync tool
changes file times.

## Folder and checkout identity

### Opening a folder

1. On macOS, download online-only folders on the way to the root.
2. Is the root missing? Treat it as an empty remote and warn. The first push creates the version
   folder, then `README.txt`.
3. Look for the version folder. Ignore files that do not belong to the helper. Stop with a message
   if there is
   - a newer version: upgrade the helper,
   - an old marker file (`git-remote-syncfolder-marker-*`): push to a new folder,
   - more than one version folder, or one with a wrong name such as `v01-sha1` or a conflicted
     copy,
   - only a `README.txt`: the sync may be incomplete,
   - an empty folder or a folder with other files: it is not a remote.
4. On macOS, download the online-only files and folders in the version folder; on Windows, the files.

The helper says once that it waits for downloads. It stops if a file stays online-only. Some sync
tools do not mark such files; they look empty. The helper treats them as not synced yet.

### Resetting the cache

The cache keeps the accepted logs in `refs/syncfolder/logs/{ID}`.

The helper empties the cache and starts again if

- the synced folder is gone,
- this checkout's repository in the folder is gone,
- the object format changed, or
- the log of another checkout no longer contains what was accepted.

It keeps the cache if commits of a log are still arriving, or if Git cannot read the log. If the
log ref of another checkout is missing, it keeps the cache only if that repository still has the
accepted log commit.

### Copied checkouts

Each checkout has an ID of 32 hex digits. It is computed from

- a random seed in the Git configuration (`remote.{name}.syncfolderid`),
- the machine ID, or else the hostname, and
- the absolute path of the Git directory that all worktrees share.

So a checkout that you copy or move normally gets a new ID.

A cloned virtual machine can keep the same ID. Then two checkouts write the same log, and the sync
tool keeps only one version. The helper notices this:

1. It remembers the newest commit of this checkout's log in `refs/syncfolder/self`, even before it
   accepts that log.
2. At the start, and again after each push, it checks that the log in the folder still contains
   that commit, or the commit of the push. If not, another copy wrote the log.
3. It gives this checkout a new ID and stops. Run the command again. Then push again what is missing
   from the folder.

This only works for pushes under the current ID.
