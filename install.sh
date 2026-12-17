#!/bin/sh
# Builds git-remote-syncfolder from main with a temporary Go and installs it to ~/.local/bin.
set -eu

# Any Go 1.21 or newer works: Go fetches the version go.mod needs itself.
go_version=1.27.5
case "$(uname -s) $(uname -m)" in
  "Darwin x86_64") platform=darwin-amd64 sha256=830cfc7aa9cac957f03908131bee2a0e0e5d5b22f1596e2b5dcdd8740e1ee597 ;;
  "Darwin arm64") platform=darwin-arm64 sha256=fc3e42ad253316ca380b8c79650e5949a2070035240bcba14020400eef19d2b0 ;;
  "Linux x86_64") platform=linux-amd64 sha256=174b28eaedab04ef98bf14ee72d24122d14f66fcde618c76028b61d9f88fff91 ;;
  "Linux aarch64" | "Linux arm64") platform=linux-arm64 sha256=6646f0fca41f88090aef3ebbfc2b93a80b33c329f16f8a140302809eea0ebbdb ;;
  *) echo "install.sh: unsupported platform: $(uname -s) $(uname -m)" >&2; exit 1 ;;
esac

bin="$HOME/.local/bin"
tmp=$(mktemp -d)
# Go's module cache is read-only.
trap 'chmod -R u+w "$tmp"; rm -rf "$tmp" "$bin/.git-remote-syncfolder.new"' EXIT
trap 'exit 1' HUP INT TERM

echo "Downloading Go $go_version..." >&2
curl -fsSL -o "$tmp/go.tar.gz" "https://go.dev/dl/go$go_version.$platform.tar.gz"
if command -v sha256sum >/dev/null 2>&1; then sum=$(sha256sum "$tmp/go.tar.gz"); else sum=$(shasum -a 256 "$tmp/go.tar.gz"); fi
if [ "${sum%% *}" != "$sha256" ]; then
  echo "install.sh: Go archive checksum mismatch" >&2
  exit 1
fi
tar -C "$tmp" -xzf "$tmp/go.tar.gz"

echo "Building from main..." >&2
# A temporary HOME keeps all of Go's state (modules, cache, telemetry) in $tmp.
env -u XDG_CONFIG_HOME -u XDG_CACHE_HOME HOME="$tmp/home" GOROOT="$tmp/go" GOBIN="$tmp/bin" CGO_ENABLED=0 \
  "$tmp/go/bin/go" install gitlab.com/git-remote-syncfolder/git-remote-syncfolder@main

# Copy, then rename, so a running or interrupted helper never sees a partial file.
mkdir -p "$bin"
cp "$tmp/bin/git-remote-syncfolder" "$bin/.git-remote-syncfolder.new"
mv -f "$bin/.git-remote-syncfolder.new" "$bin/git-remote-syncfolder"

echo "Installed $bin/git-remote-syncfolder" >&2
case ":$PATH:" in
  *":$bin:"*) ;;
  *) printf "%s is not on PATH; add this to your login-shell profile:\n  export PATH=\"\$HOME/.local/bin:\$PATH\"\n" "$bin" >&2 ;;
esac
