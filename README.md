# git-remote-syncfolder

A Git remote helper that allows a synced folder to act as storage for a Git remote.

**Status:** experimental

## Why not just a bare Git repository?

In a synced folder, an ordinary bare repository usually works, but the following problems can
happen:

- **Concurrent pushes:** the sync tool keeps one version of the file holding the branch. Whether
  the other version stays visible to Git depends on how that tool names it: sometimes it appears
  as an extra branch, sometimes not at all.
- **Half-synced files:** a branch can point to commits that have not arrived yet, and Git fails
  with missing-object errors until they do.

The helper does not depend on how the sync tool handles conflicting copies: every checkout writes
only its own files, so no copy is ever made, and when pushes diverge, the newest keeps the branch
name and the others appear as `{branch}-{checkout ID}`. It also uses a checkout's state only once
all its objects have arrived, so no branch points at missing objects.

For more details, see [Design](docs/design.md).

## Usage

Install the helper, so `git-remote-syncfolder` is on `PATH` (see [Install](#install)).
Git runs it for `syncfolder::{path}` URLs.

Create the remote from an existing repository. The first push creates the folder
(and intermediate directories, if missing):

    git remote add origin syncfolder::~/sync/project
    git push -u origin main

To create a fresh repository, first do the following:

    git init -b main ~/checkouts/project && cd ~/checkouts/project
    git commit --allow-empty -m "Initial commit"

Clone it on another machine, once the folder has synced:

    git clone syncfolder::~/sync/project

Then use Git as usual: `git fetch`, `git pull` and `git push`.

To list the remote's refs with who pushed them and when, and why conflict and renamed names exist:

    git-remote-syncfolder --status [{remote}]

To show the pushes of all checkouts with `git log`, newest first (options like `--oneline` are passed on):

    git-remote-syncfolder --log [{remote}] [{git log options}]

Both run in a checkout, show the state of the last fetch or push, and change nothing. If the
checkout has no unique syncfolder remote, you have to name it explicitly.

## Requirements

- macOS or Linux. Windows is not supported; use WSL there.
- Git 2.32 or newer (older versions ignore `GIT_CONFIG_GLOBAL`, which keeps your Git config out of the helper's internal Git calls).

## Install

Goal: `git-remote-syncfolder` is on `PATH`.

GUI apps are not started from a shell, so they don't see a `PATH` set in shell profiles. IntelliJ
and VS Code load the login-shell environment at startup, so restart them after installing. On
macOS, for apps that don't, set the `PATH` for all apps with
`sudo launchctl config user path "$PATH"` and reboot.

### Go

    go install gitlab.com/git-remote-syncfolder/git-remote-syncfolder@main

This puts the binary in `$(go env GOPATH)/bin`, which is usually not on `PATH`. Add it in your
login-shell profile (`~/.zprofile` for zsh, `~/.profile` for bash):

    export PATH="$PATH:$(go env GOPATH)/bin"

### Nix

    nix profile add gitlab:git-remote-syncfolder/git-remote-syncfolder

### Home Manager

Example `flake.nix`:

```nix
{
  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixpkgs-unstable";
    home-manager.url = "github:nix-community/home-manager";
    home-manager.inputs.nixpkgs.follows = "nixpkgs";
    git-remote-syncfolder.url = "gitlab:git-remote-syncfolder/git-remote-syncfolder";
  };

  outputs = inputs@{ nixpkgs, home-manager, ... }: {
    homeConfigurations.me = home-manager.lib.homeManagerConfiguration {
      pkgs = nixpkgs.legacyPackages.x86_64-linux; # or aarch64-linux, aarch64-darwin, x86_64-darwin
      modules = [ ./home.nix ];
      extraSpecialArgs = { inherit inputs; };
    };
  };
}
```

Example `home.nix`:

```nix
{ pkgs, inputs, ... }:
let
  system = pkgs.stdenv.hostPlatform.system;
  git-remote-syncfolder = inputs.git-remote-syncfolder.packages.${system}.default;
in {
  home.packages = [
    git-remote-syncfolder
  ];
}
```

Activate it with `home-manager switch --flake .`.

## Recovery

Without the helper, you can still copy your data out of the folder. This is read-only: never push
to these repositories directly.

Each `{checkout ID}.git` holds the branches and tags of that checkout's last push. Show each last
push, with its date and author `{hostname}:{path} {checkout ID}`:

    for r in ~/sync/project/*.git; do
      git -C "$r" log -1 refs/syncfolder/log
    done

Clone the one you want (`--no-local` makes the clone independent of the folder):

    git clone --no-local ~/sync/project/{checkout ID}.git ~/checkouts/restored

## Contributing

Questions, bug reports, improvement proposals and ideas are welcome! Please open an
issue on [GitLab](https://gitlab.com/git-remote-syncfolder/git-remote-syncfolder/-/issues)
or [GitHub](https://github.com/git-remote-syncfolder/git-remote-syncfolder/issues).
Merge and pull requests are currently not accepted.

## License

[MIT](LICENSE) © 2026 Matthias Toggweiler
