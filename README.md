# git-remote-syncfolder

Use a synced folder as a Git remote

## Status

Experimental

## Why not just a bare Git repository?

In a synced folder, an ordinary bare repository usually works, but the following problems can
occur:

- **Silent loss of a push:** machines A and B both push to `main` successfully. Before
  sync, `git gc` in A's copy of the bare repository moves `main` into `packed-refs`.
  After sync, Git prefers B's `refs/heads/main`. A fresh clone misses A's change, with
  no conflict copy to warn you. A later `git gc` can delete the unreachable commit.
- **Conflicting branch files:** if both machines update the same file, the sync tool may
  rename one copy in a way that hides it from Git.
- **Half-synced files:** a branch can point to commits that have not arrived yet, and Git fails
  with missing-object errors until they do.

## How git-remote-syncfolder works

`git-remote-syncfolder` gives each checkout its own push log. Even when two machines
push to `main`, they write separate files. The helper reads both logs to decide what Git sees.

When pushes diverge, the newest push (by the pusher's clock) keeps the branch name.
The others appear as `sync-conflict/{short checkout ID}/{branch}`.
If a log arrives before its objects, the helper keeps the last complete version until they arrive.

![Two machines push changes A and B to main before the folder syncs. Pushing a merge clears the conflict branch and keeps both changes on main.](docs/two-pushes.gif)

For more details, see [Design](docs/design.md).

## Install

Follow instructions in [Install](docs/install.md).

## Usage

### Indirect, as a Git remote helper

For regular usage, you don't need to invoke the command directly.
Git runs the command `git-remote-syncfolder` for `syncfolder::{path}` URLs.

To create the remote from an existing Git repository, use the following commands.
The first push creates the folder (and intermediate directories, if missing):

    git remote add origin syncfolder::~/sync/project
    git push -u origin main

To create a fresh Git repository first, you can run, for example:

    git init -b main ~/checkouts/project && cd ~/checkouts/project
    git commit --allow-empty -m "Initial commit"

To clone the repository on another machine, once the folder has synced:

    git clone syncfolder::~/sync/project

Then use Git as usual: `git fetch`, `git pull` and `git push`.

### Direct commands

You can also run the helper directly.
This is optional and not required for regular usage.

Commands that take a remote name have to be run in a checkout.
If the checkout has no unique syncfolder remote, name it explicitly.

#### Help

    git-remote-syncfolder --help

Shows a summary of all commands; unlike the others, it needs no checkout or remote.

#### Status

    git-remote-syncfolder --status [{remote}]

Lists the remote's refs with who pushed them and when, and why conflict refs (branches, tags, ...) exist.
It shows the state of the last fetch or push and changes nothing.

#### Log

    git-remote-syncfolder --log [{remote}] [{git log options}]

Shows the pushes of all checkouts with `git log`, newest first; options like `--oneline` are passed
on. It shows the state of the last fetch or push and changes nothing.

#### Garbage collection

    git-remote-syncfolder --gc [--expire={time}] [--confirm-uploads-done] [{remote}]

Deletes objects that no branch or tag needs any more, such as a large file that was force-pushed
away. Only what became unneeded before `{time}` is deleted; the default is `2.weeks.ago` ([Git's
date format](https://git-scm.com/docs/git-gc#Documentation/git-gc.txt-gcpruneExpire), as in `git prune`).
A checkout offline for longer keeps its data locally, and its next push restores what it still needs.

A pack older than `{time}` holding only garbage goes at once. A pack whose needed objects GC moves
into a new pack goes only after the [one-day wait](#one-day-wait-before-deleting-redundant-packs),
so GC may need a second run a day later; the first run says when.

To skip the wait, run `--gc --confirm-uploads-done` once the sync tool has uploaded this machine's
packs.

## Requirements

- macOS or Linux. Windows is not supported; use WSL there.
- Git 2.43 or newer.

## Differences from a regular Git remote

### Conflicting ref names

- Diverged pushes to a branch or tag are all kept: the newest, by the pushing machine's clock, keeps
  the name; each other one with a different value becomes `sync-conflict/{short checkout ID}/{name}`.
- A push whose name clashes with an existing one, like `feature/x` with `feature`, is rejected, as on a
  server; names that differ only in case clash too, on every system. Clashing pushes that meet only
  after syncing turn the older one into `sync-conflict/{short checkout ID}/{name}` too, even if both
  hold the same value.
- A fetch or push reports conflict refs, and `--status` lists them all. Pushing a merge that
  includes both tips to the original branch clears the conflict. If you keep the change another
  way, such as by cherry-picking, you can delete the conflict ref yourself.
- A ref whose name has a `sync-conflict` part (case-insensitive) can only be deleted.

### Online-only files (placeholders)

Keep the folder available offline if the sync tool can make files or folders online-only (listed by
the sync tool, but downloaded only when read). Otherwise, on macOS, each command first downloads them
and says so. If the sync tool cannot download them, as offline, the command waits until you press
Ctrl-C (Dropbox) or stops with a message (iCloud Drive). In Dropbox's older macOS mode, where
`~/Dropbox` is not in `~/Library/CloudStorage`, online-only files look empty and count as not synced
yet.

### One-day wait before deleting redundant packs

A push or `--gc` may merge packs into a new one. A later push or `--gc` deletes the merged packs once
the new one is a day old, uploaded or not. The day lets the sync tool upload it before the deletions sync.
If the machine that wrote it is lost before uploading it, a push from a checkout that has the objects
restores them.
`--gc --confirm-uploads-done` skips the wait.

For details, see [Design](docs/design.md).

## Recovery

Without the helper, you can still copy your data out of the folder. This is read-only: never push
to these repositories directly.

Each `v1-{format}/{checkout ID}.git` holds the branches and tags of that checkout's last push.
Show each last push, with its date and author `{hostname}:{path} {checkout ID}`:

    for r in ~/sync/project/v1-*/*.git; do git -C "$r" log -1 refs/syncfolder/log; done

Clone the one you want (`--no-local` makes the clone independent of the folder):

    git clone --no-local ~/sync/project/v1-sha1/{checkout ID}.git ~/checkouts/restored

After `--gc`, an older checkout repo may name objects that are gone, so clone the one with the newest push.

## Related work

| Remote helper | How it works | What `git-remote-syncfolder` does differently |
| --- | --- | --- |
| [git-remote-bundlestore](https://github.com/joevalleyfield/git-remote-bundlestore) | Takes a similar approach, using Git bundles and a push journal in a synced folder. New branches can duplicate history until compaction. Incomplete sync may require retrying a fetch. After merging, you delete the extra branch yourself.<br><br>Major compaction creates a self-contained bundle you can clone with Git. Compaction normally deletes superseded bundles immediately. With `worm-gc` enabled, the default 24-hour cutoff applies to the **old bundle**. | New branches reuse existing history. While objects are still syncing, the helper uses the last complete push log from each checkout. Pushing a merge of both tips automatically removes the conflict branch.<br><br>Each push updates a [recovery snapshot](#recovery) you can clone with Git using the shared object store. By default, a later push or `--gc` deletes redundant packs only when the **replacement pack** is [at least a day old](#one-day-wait-before-deleting-redundant-packs), giving it time to upload. |
| [git-remote-dropbox](https://github.com/anishathalye/git-remote-dropbox) | Uses the Dropbox API directly, bypassing the desktop sync client. | You can use any folder sync tool, push offline and let the folder sync when you reconnect. |
| [git-remote-rclone](https://github.com/datalad/git-remote-rclone) | Uses rclone to transfer a compressed archive of a bare repository. | New objects go into separate packs, so the sync tool can upload small changes without resending the whole repository. |

## Contributing

Questions, bug reports, improvement proposals and ideas are welcome! Please open an
issue on [GitLab](https://gitlab.com/git-remote-syncfolder/git-remote-syncfolder/-/issues)
or [GitHub](https://github.com/git-remote-syncfolder/git-remote-syncfolder/issues).
Merge and pull requests are currently not accepted.

## License

[MIT](LICENSE) © 2026 Matthias Toggweiler
