# Related work

| Tool | Storage | Runs as | Offline | Diverged pushes | Push uploads | Recovery |
| --- | --- | --- | :-: | --- | --- | --- |
| **git-remote-syncfolder** | any synced folder | Git helper | ✅ | conflict branch | changes | [regular `git clone`](../README.md#recovery) |
| [git-remote-bundlestore](https://github.com/joevalleyfield/git-remote-bundlestore) | any synced folder | Git helper | ✅ | conflict branch | changes, sometimes all | clone the last snapshot, add each newer push by hand |
| [repocapsule](https://github.com/ertug/repocapsule) | any synced folder | local server | ✅ | blocked | all | decrypt, clone |
| [git-remote-dropbox](https://github.com/anishathalye/git-remote-dropbox) | Dropbox API | Git helper | ❌ | rejected | changes | download, copy into a new repository |
| [git-remote-rclone](https://github.com/datalad/git-remote-rclone) | rclone service | Git helper | ❌ | can be lost | all | download, unpack, clone |

- **Runs as:** either kind must be installed on each machine. Git starts a *Git helper* only when needed; a
  *local server* must keep running.
- **Offline:** you can push without a connection, and the folder syncs later.
- **Diverged pushes:** what happens if two machines push different commits to the same branch.
  - *conflict branch:* both are kept, one of them as an extra branch.
  - *blocked:* both are kept, but nobody can fetch or push until the conflict is resolved.
  - *rejected:* the second push fails, as on a server.
  - *can be lost:* one push can overwrite the other.
- **Push uploads:** only the changes, or all content of the repository.
- **Recovery:** the steps to get the latest state back without the tool.

## Compared to git-remote-bundlestore

git-remote-bundlestore is the most similar tool. The main advantages of `git-remote-syncfolder`:

- Two machines can push before the folder syncs, and both pushes stay readable. In bundlestore 0.2.0, this
  can [permanently break clone and fetch](https://github.com/joevalleyfield/git-remote-bundlestore/issues/1).
- Pushes stay small: it does not regularly upload the whole repository again.
- Fetches stay fast in large repositories.
- Fetch works while the folder is still syncing.
- Replaced files are deleted only after a wait, so that the new ones can upload first.
- Recovery is a regular `git clone`.

Downside: our implementation is more complex.
