# git-remote-syncfolder

Use a synced folder as a Git remote

## Status

Experimental

## Why not just a bare Git repository?

In a synced folder, an ordinary bare repository usually works, but the following problems can
occur:

- **Concurrent pushes:** the file that represents the branch can conflict. Whether
  the other version stays visible to Git depends on how the sync tool names it.
- **Half-synced files:** a branch can point to commits that have not arrived yet, and Git fails
  with missing-object errors until they do.

`git-remote-syncfolder` is a Git remote helper that does not depend on how the sync tool handles
conflicting copies: every checkout writes only its own files, so no copy is ever made, and when
pushes diverge, the newest keeps the branch name and the others appear as
`sync-conflict/{short checkout ID}/{branch}`.
It also uses a checkout's state only once the objects its branches and tags need have arrived, so no
branch points at missing objects.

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

You can also run the helper yourself, in a checkout.
This is optional and not required for regular usage.

If the checkout has no unique syncfolder remote, name it explicitly.

#### Status

    git-remote-syncfolder --status [{remote}]

Lists the remote's refs with who pushed them and when, and why conflict branches exist.
It shows the state of the last fetch or push and changes nothing.

#### Log

    git-remote-syncfolder --log [{remote}] [{git log options}]

Shows the pushes of all checkouts with `git log`, newest first; options like `--oneline` are passed
on. It shows the state of the last fetch or push and changes nothing.

#### Garbage collection

    git-remote-syncfolder --gc [--expire={time}] [--confirm-uploads-done] [{remote}]

Deletes objects that no branch or tag needs any more, such as a large file that was force-pushed
away. Only what became unneeded before `{time}` is deleted; the default is `2.weeks.ago` (Git's
date format, as in `git prune`).

GC may need a second run a day later, so its new pack can upload first; the first run says when.
Once the sync tool has uploaded everything, `--gc --confirm-uploads-done` frees the space at once.

## Requirements

- macOS or Linux. Windows is not supported; use WSL there.
- Git 2.32 or newer (older Git versions ignore `GIT_CONFIG_GLOBAL`, which keeps your Git config out of the helper's internal Git calls).
  `--gc` needs Git 2.43 or newer.

## Recovery

Without the helper, you can still copy your data out of the folder. This is read-only: never push
to these repositories directly.

Each `v1-{format}/{checkout ID}.git` holds the branches and tags of that checkout's last push.
Show each last push, with its date and author `{hostname}:{path} {checkout ID}`:

    for r in ~/sync/project/v1-*/*.git; do
      git -C "$r" log -1 refs/syncfolder/log
    done

Clone the one you want (`--no-local` makes the clone independent of the folder):

    git clone --no-local ~/sync/project/v1-sha1/{checkout ID}.git ~/checkouts/restored

After `--gc`, an older checkout repo may name objects that are gone, so clone the one with the newest push.

## Contributing

Questions, bug reports, improvement proposals and ideas are welcome! Please open an
issue on [GitLab](https://gitlab.com/git-remote-syncfolder/git-remote-syncfolder/-/issues)
or [GitHub](https://github.com/git-remote-syncfolder/git-remote-syncfolder/issues).
Merge and pull requests are currently not accepted.

## License

[MIT](LICENSE) © 2026 Matthias Toggweiler
