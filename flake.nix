{
  description = "Use a synced folder as a Git remote";

  # Builds all outputs; 26.05-darwin is the last branch with Intel Macs.
  # Branch, not a revision: flake.lock pins it.
  inputs.nixpkgs.url = "github:NixOS/nixpkgs/nixpkgs-26.05-darwin";

  outputs =
    { self, nixpkgs }:
    let
      systems = nixpkgs.lib.systems.flakeExposed;
      d = self.lastModifiedDate;
      version = "${builtins.substring 0 4 d}-${builtins.substring 4 2 d}-${builtins.substring 6 2 d}_${
        if self ? rev then builtins.substring 0 8 self.rev else "dirty"
      }";
    in
    {
      packages = nixpkgs.lib.genAttrs systems (system: {
        default = nixpkgs.legacyPackages.${system}.callPackage ./package.nix { inherit version; };
      });
      checks = nixpkgs.lib.genAttrs systems (system: {
        default = self.packages.${system}.default.overrideAttrs { doCheck = true; };
      });
    };
}
