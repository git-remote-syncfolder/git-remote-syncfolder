# Install

Goal: `git-remote-syncfolder` is on `PATH`.

GUI apps are not started from a shell, so they don't see a `PATH` set in shell profiles. IntelliJ
and VS Code load the login-shell environment at startup, so restart them after installing. On
macOS, for apps that don't, set the `PATH` for all apps with
`sudo launchctl config user path "$PATH"` and reboot.

## Homebrew

    brew install git-remote-syncfolder/tap/git-remote-syncfolder

Update it with `brew upgrade`.

## Install script

    curl -fsSL https://gitlab.com/git-remote-syncfolder/git-remote-syncfolder/-/raw/main/install.sh | sh

This builds the main branch with a temporary Go, so Go need not be installed, and puts the binary in
`~/.local/bin`. Run it again to update.

If `~/.local/bin` is not on `PATH`, add it in your
login-shell profile (`~/.zprofile` for zsh, `~/.profile` for bash):

    export PATH="$HOME/.local/bin:$PATH"

## Go

    GOBIN="$HOME/.local/bin" go install gitlab.com/git-remote-syncfolder/git-remote-syncfolder@main

This puts the binary in `~/.local/bin`; add it to `PATH` as shown above.

## Nix

    nix profile add gitlab:git-remote-syncfolder/git-remote-syncfolder

## Home Manager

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
