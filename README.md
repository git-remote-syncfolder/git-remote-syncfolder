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

- **Silent loss of a push:** machine A pushes to `main`. This can trigger Git's automatic
  cleanup in A's copy of the bare repository, which may move `main` into `packed-refs`.
  Before syncing, B pushes to `main` too. After sync, Git prefers B's `refs/heads/main`.
  Fetches and clones miss A's change, with no conflict copy to warn you.
- **Conflicting branch files:** if both machines update the same file, the sync tool may
  rename one copy in a way that hides it from Git.
- **Half-synced files:** a branch can point to commits that have not arrived yet, and Git fails
  with missing-object errors until they do.

## How git-remote-syncfolder works

`git-remote-syncfolder` is a Git remote helper that sits between the file system and Git.
Git calls it for `syncfolder::{path}` remote URLs.

It gives each checkout its own push log. Even when two machines
push to `main`, they write separate files. The helper reads both logs to decide what Git sees.

What happens if your push conflicts with an earlier one? If the earlier push has already synced to your
machine, yours is rejected, as on a server. Otherwise, both are kept: the newest push keeps the branch name,
and the other appears as `sync-conflict/{short checkout ID}/{branch}`.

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

Then use Git as usual: `git fetch`, `git pull` and `git push`. A few things, such as conflicting pushes,
[differ from a regular Git remote](#differences-from-a-regular-git-remote).

### Direct commands

You can also run the helper directly.
This is optional and not required for regular usage.

Commands that take a remote name have to be run in a checkout.
If the checkout has no unique syncfolder remote, name it explicitly.

#### Help

    git-remote-syncfolder --help

Shows a summary of all commands.

#### Version

    git-remote-syncfolder --version

Shows the installed version.

#### Status

    git-remote-syncfolder --status [{remote}]

Lists the remote's refs with who pushed them and when, and why conflict refs (branches, tags, ...) exist.
It shows the state of the last fetch or push and changes nothing.

#### Log

    git-remote-syncfolder --log [{remote}] [{git log options}]

Shows the pushes of all checkouts with `git log`, newest first; options like `--oneline` are passed
on. It shows the state of the last fetch or push and changes nothing.

#### Garbage collection

    git-remote-syncfolder --gc [--expire={time}] [--dry-run] [{remote}]

Deletes content that no branch or tag has needed since `{time}`, such as a large file you force-pushed
away. The default is `2.weeks.ago`
([date format](https://git-scm.com/docs/git-gc#Documentation/git-gc.txt-gcpruneExpire)).
`--dry-run` only shows what it would do.

#### Manual cleanup

    git-remote-syncfolder --cleanup-assume-uploads-done [--dry-run] [{remote}]

Runs the [cleanup](#cleanup) now. Only run this command if you are sure that all files have uploaded, as
it skips the one-day wait. `--dry-run` only shows what it would do.

### Configuration

Settings are ordinary [Git configuration](https://git-scm.com/docs/git-config). Each checkout has its
own; add `--global` to set one for all your checkouts on this machine. For example:

    git config syncfolder.automerge true

| Setting | Possible values | Default |
| --- | --- | --- |
| `syncfolder.automerge` | `true`, `false` | `false` |

#### `syncfolder.automerge`

If `true`, the remote shows [diverged pushes](#conflicting-pushes) to a branch as one merge, for
example for tools that store their data in Git. Fetching stores nothing in the folder: the merge is
published once someone pushes on top of it. Pushes that do not merge cleanly stay conflict refs, as
do tags and pushes based on commits that a force push or a deletion dropped.

- **Use `git pull --rebase`** (or set `pull.rebase`): if another push arrives that was made before its
  author saw the others, the branch can move to a new merge that is not a fast-forward.
- **Control merging with `.gitattributes`:** for example, `*.json -merge` keeps concurrent changes to
  a JSON file apart. The newer push's version of `.gitattributes` applies. Custom merge drivers are
  not run; Git merges such files as text.

## Differences from a regular Git remote

### Conflicting pushes

Two pushes conflict if they

- **diverge:** they set the same branch or tag to different values, and neither includes the other, or
- **clash:** their names cannot exist side by side, like `feature` and `feature/x`, or differ only in
  case (on every system).

What happens depends on when they meet:

- **Before your push:** if the other push has already synced to your machine, yours is rejected, as on
  a server. `--force` overrides a diverged push, but not a clashing name.
- **After syncing:** both are kept. The newest keeps its name; each other one becomes the
  conflict ref `sync-conflict/{short checkout ID}/{name}`.

A fetch or push reports conflict refs, and `--status` lists them all. To clear one:

- **Diverged branch:** push a merge that includes both tips to the original branch.
- **Clashing name, or change kept another way** (such as by cherry-picking): push the change under
  another name if you still need it, then delete the conflict ref.

Refs whose name has a `sync-conflict` part (case-insensitive) can only be deleted.

### Online-only files (placeholders)

Keep the folder available offline if the sync tool can make files or folders online-only (listed by
the sync tool, but downloaded only when read). Otherwise, on macOS and Windows, each command first
downloads them and says so. If the sync tool cannot download them, as offline, the command stops with
a message, or hangs until you press Ctrl-C, depending on the sync tool. Some sync tools do not mark
online-only files; these look empty and count as not synced yet.

### Cleanup

Git stores content in files called packs. A pack is redundant if a newer one holds everything in it that
is still needed. This happens when a push merges small packs, or when `--gc` copies needed content out of
a pack. Cleanup deletes redundant packs. It never loses needed content.

| Cleanup | Runs | Deletes redundant packs |
| --- | --- | --- |
| **automatic** | after each push and `--gc` | once the newer pack is a day old |
| **manual** | `--cleanup-assume-uploads-done` | at once |

The day gives the sync tool time to upload the newer pack first. It is a heuristic, because there is no
generic way to know whether a file has uploaded. If a machine is lost before the upload, push from a
checkout that has the content.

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

See how similar projects differ in [Related work](docs/related-work.md).

## Contributing

Questions, bug reports, improvement proposals and ideas are welcome! Please open an
issue on [GitLab](https://gitlab.com/git-remote-syncfolder/git-remote-syncfolder/-/issues)
or [GitHub](https://github.com/git-remote-syncfolder/git-remote-syncfolder/issues).
Merge and pull requests are currently not accepted.

## License

[MIT](LICENSE) © 2026 Matthias Toggweiler
