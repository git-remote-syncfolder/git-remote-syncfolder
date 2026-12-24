![git-remote-syncfolder logo](docs/logo.svg)

# git-remote-syncfolder

Use a synced folder as a Git remote.

You can sync the folder through cloud storage such as Dropbox or iCloud Drive, sync it
directly between machines with Syncthing, or share it on a mounted network drive.
The helper is designed to avoid the corruption and lost pushes a bare repository can suffer
in such a folder, and keeps diverged pushes as conflict branches you can merge.

## Status

Experimental. Keep at least one full, up-to-date checkout, so the synced folder is not your
only copy of the data.

## Why use a synced folder for Git?

If you already sync files between your machines, you can use the same setup for Git:

- **No server or hosting account:** the sync tool you already use is enough.
- **Works offline:** you push and fetch locally, and the changes sync once you are online.
- **You choose where the data is stored:** with Syncthing, for example, only on your own machines.

An SSH remote on one of your machines also works, but that machine must be reachable whenever
you push or fetch, which can mean setting up SSH and a VPN such as Tailscale. If you are happy
with your Git server or hosting service, there is no need to switch.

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

`git-remote-syncfolder` is a Git remote helper that sits between the file system and Git.
Git calls it for `syncfolder::{path}` remote URLs.

It gives each checkout its own push log. Even when two machines
push to `main`, they write separate files. The helper reads both logs to decide what Git sees.

When pushes diverge, the newest push (by the pusher's clock) keeps the branch name.
The others appear as `sync-conflict/{short checkout ID}/{branch}`.
If a log arrives before its objects, the helper keeps the last complete version until they arrive.

![A laptop and a desktop both push to main before the folder syncs. Pushing a merge clears the conflict branch and keeps both changes on main.](docs/two-pushes.gif)

For more details, see [Design](docs/design.md).

## Install

Follow instructions in [Install](docs/install.md).

## Usage

To create the remote from an existing Git repository, use the following commands.
The first push creates the folder (and intermediate folders, if missing):

    git remote add origin syncfolder::~/sync/project
    git push -u origin main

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

Shows a summary of all commands.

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

### Configuration

Settings are ordinary [Git configuration](https://git-scm.com/docs/git-config). Each checkout has its
own; add `--global` to set one for all your checkouts on this machine:

    git config syncfolder.automerge true

| Setting | Default | Effect |
| --- | --- | --- |
| `syncfolder.automerge` | `false` | Show diverged branches merged if they merge without conflicts. |

#### `syncfolder.automerge`

If set, `git fetch` and `git pull` show [diverged pushes](#conflicting-pushes) to a
branch as one merge, for example for tools that store their data in Git. Fetching stores nothing in the
folder: the merge is published once someone pushes on top of it. Pushes that conflict stay conflict
refs, as do tags and pushes based on commits that a force push or a deletion dropped.

- **Use `git pull --rebase`** (or set `pull.rebase`): if another push arrives that was made before its
  author saw the others, the branch can move to a new merge that is not a fast-forward.
- **A clean merge can still be wrong:** Git merges text line by line and knows nothing about its
  meaning. `.gitattributes` applies, so `*.json -merge` keeps concurrent changes to a JSON file apart.
  Custom merge drivers are not run; Git merges such files as text.

## Requirements

- macOS or Linux. Windows is not supported; use WSL there.
- Git 2.43 or newer.

## Differences from a regular Git remote

### Conflicting pushes

Two pushes conflict if they

- **diverge:** they set the same branch or tag to different values, and neither includes the other, or
- **clash:** their names cannot exist side by side, like `feature` and `feature/x`, or differ only in
  case (on every system).

What happens depends on when they meet:

- **Before your push:** if the other push has already synced to your machine, yours is rejected, as on
  a server. `--force` overrides a diverged push, but not a clashing name.
- **After syncing:** both are kept. The newest, by the pushing machine's clock, keeps its name; each
  other one becomes the conflict ref `sync-conflict/{short checkout ID}/{name}`.

A fetch or push reports conflict refs, and `--status` lists them all. To clear one:

- **Diverged branch:** push a merge that includes both tips to the original branch.
- **Clashing name, or change kept another way** (such as by cherry-picking): push the change under
  another name if you still need it, then delete the conflict ref.

Refs whose name has a `sync-conflict` part (case-insensitive) can only be deleted.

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

| Project | How it works | What `git-remote-syncfolder` does differently |
| --- | --- | --- |
| [git-remote-bundlestore](https://github.com/joevalleyfield/git-remote-bundlestore) | Stores **Git bundles** and a push journal in a synced folder. Major compaction creates a self-contained bundle you can clone with Git. | Each push updates a [recovery snapshot](#recovery) you can clone with plain Git. During partial sync, fetch uses the last complete logs instead of asking you to retry. |
| [git-remote-dropbox](https://github.com/anishathalye/git-remote-dropbox) | Uses the Dropbox API directly, bypassing the desktop sync client. | You can use any folder sync tool, push offline and let the folder sync when you reconnect. |
| [git-remote-rclone](https://github.com/datalad/git-remote-rclone) | Uses rclone to transfer a compressed archive of a bare repository. | New objects go into separate packs, so the sync tool can upload small changes without resending the whole repository. |
| [repocapsule](https://github.com/ertug/repocapsule) | Runs a local Git server that clients reach through regular `http://` remote URLs. It stores each repository as one **encrypted Git bundle** in a synced folder. | No server to run. New objects go into separate packs instead of rewriting the whole repository on each push. Diverged pushes become conflict branches and don't block fetch or push. No built-in encryption. |

## Contributing

Questions, bug reports, improvement proposals and ideas are welcome! Please open an
issue on [GitLab](https://gitlab.com/git-remote-syncfolder/git-remote-syncfolder/-/issues)
or [GitHub](https://github.com/git-remote-syncfolder/git-remote-syncfolder/issues).
Merge and pull requests are currently not accepted.

## License

[MIT](LICENSE) © 2026 Matthias Toggweiler
