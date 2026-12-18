{
  lib,
  buildGoModule,
  git,
  version,
}:

buildGoModule {
  pname = "git-remote-syncfolder";
  inherit version;
  src = lib.fileset.toSource {
    root = ./.;
    fileset = lib.fileset.unions [
      ./go.mod
      ./main.go
      ./main_test.go
      ./README.md
      ./internal
      ./e2e
    ];
  };

  # No dependencies.
  vendorHash = null;

  # Installs build without running the tests; the flake's checks output runs them.
  doCheck = false;

  # Pure Go, as the design requires.
  env.CGO_ENABLED = 0;

  # Nix builds without .git, so Go cannot stamp the commit itself.
  ldflags = [
    "-s"
    "-w"
    "-X"
    "gitlab.com/git-remote-syncfolder/git-remote-syncfolder/internal/version.Stamp=${version}"
  ];

  # The end-to-end tests drive plain git on temporary repositories.
  nativeCheckInputs = [ git ];

  meta = {
    description = "Use a synced folder as a Git remote";
    homepage = "https://gitlab.com/git-remote-syncfolder/git-remote-syncfolder";
    license = lib.licenses.mit;
    mainProgram = "git-remote-syncfolder";
    platforms = lib.platforms.linux ++ lib.platforms.darwin;
  };
}
