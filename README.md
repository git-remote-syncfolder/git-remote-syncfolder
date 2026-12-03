# git-remote-syncfolder

A Git remote helper that allows a synced folder (e.g. Syncthing, Dropbox, iCloud) to act as storage for a Git remote.

**CAUTION**: Work in progress

## Why not just a bare Git repository?

In a synced folder, an ordinary bare repository fails in two ways. When two machines push before the folder has synced,
the sync tool keeps only one of the branch updates, and the other machine's commits silently drop out of the branch.
While files are still syncing, a branch can also point to commits that have not arrived yet, and Git fails with
missing-object errors until they arrive.

## License

[MIT](LICENSE) © 2026 Matthias Toggweiler
