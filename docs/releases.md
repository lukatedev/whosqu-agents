# Releases and Packaging

## Release Policy

All active development happens directly on `main`. Because `main` always contains work in progress, unfinished features, and unverified experiments, **building directly from `main` is not recommended for normal use** and may fail or behave unexpectedly.

**GitHub Releases are the only approved builds marked safe for use.**

- We do not publish separate GitHub pre-releases. Every published release is an approved, tested build (`0.0.x` / `0.x.y` during alpha and beta, until `1.0.0` marks the stable release).
- Every release ships:
  1. **Precompiled Linux packages** (`amd64` and `arm64`) for **Arch Linux** (`.pkg.tar.zst`), **Debian / Ubuntu** (`.deb`), and **Fedora / RHEL** (`.rpm`), containing `/usr/bin/whosqu` and `/usr/bin/whosqu-wa-bridge`.
  2. **A verified source archive** (`whosqu-agents-<version>-src.tar.gz`) for users who prefer to compile from source instead of installing a precompiled package.
  3. **`SHA256SUMS.txt`** covering every artifact in the release.

## Installing Precompiled Packages

Download the package for your distribution and `SHA256SUMS.txt` from the [GitHub Releases](https://github.com/lukatedev/whosqu-agents/releases) page, verify the checksum, and install:

```sh
sha256sum --ignore-missing -c SHA256SUMS.txt
```

### Arch Linux

```sh
sudo pacman -U whosqu-agents-<version>-1-x86_64.pkg.tar.zst
```

### Debian / Ubuntu

```sh
sudo apt install ./whosqu-agents_<version>_amd64.deb
```

### Fedora / RHEL

```sh
sudo dnf install ./whosqu-agents-<version>-1.x86_64.rpm
```

Install `bubblewrap` if it is not already present so MCP helpers and document parsers run isolated (`bwrap --ro-bind / / true`).

## Compiling from Source (Safely)

If you want to compile from source, **always use the `whosqu-agents-<version>-src.tar.gz` archive attached to a GitHub Release** rather than cloning `main`:

```sh
tar -xzf whosqu-agents-<version>-src.tar.gz
cd whosqu-agents-<version>
make build
```

To also build the isolated WhatsApp bridge (`cmd/whosqu-wa-bridge`):

```sh
(cd cmd/whosqu-wa-bridge && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o ../../dist/whosqu-wa-bridge .)
```

## Building Release Packages (Maintainers)

From a clean, verified commit (`make predeploy` green):

```sh
make packages VERSION=0.0.1
```

This writes `.pkg.tar.zst`, `.deb`, `.rpm`, `whosqu-agents-<VERSION>-src.tar.gz`, and `SHA256SUMS.txt` under `dist/packages/`.
