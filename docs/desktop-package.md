# Desktop package

`whosqu-desktop` combines the Whosqu engine and the prebuilt SuperDash Electron 45 application in one Linux package for amd64 and arm64. It provides, conflicts with, and replaces `whosqu-agents`; the two packages cannot be installed together.

## Build

Build SuperDash separately for both architectures first. The default sibling checkout must contain `release/linux-unpacked` and `release/linux-arm64-unpacked`; each tree must include the executable `superdash-whosqu` and `chrome-sandbox`. Override its location with `SUPERDASH_DIR`. The Go toolchain, the bridge build dependencies, and nFPM v2.41.3 must be available. The Go module cache must already contain nFPM and its dependencies for an offline build.

```sh
make packages-desktop VERSION=v0.0.2-alpha.1 SUPERDASH_DIR=../superdash-whosqu
```

The target builds the engine for both architectures and creates Arch Linux, Debian, and RPM packages and `SHA256SUMS.txt` in `dist/packages-desktop/`. Remove old artifacts from that directory before producing a new release so the checksum file lists only the intended release. The package version script strips an optional `v` and SemVer build metadata. Debian and RPM use `~` for prereleases; Arch removes prerelease separators (for example, `0.0.2alpha1`). This Arch mapping can collide for distinct prerelease identifiers and does not preserve SemVer prerelease ordering relative to a final release; choose release versions accordingly.

## Install

Verify the checksums from a trusted release and install the package matching your architecture using your distribution's package manager:

```sh
cd dist/packages-desktop
sha256sum -c SHA256SUMS.txt
sudo apt install ./whosqu-desktop_<version>_<architecture>.deb
# Fedora/RHEL: sudo dnf install ./whosqu-desktop-<version>.<architecture>.rpm
# Arch: sudo pacman -U ./whosqu-desktop-<version>-<release>-<architecture>.pkg.tar.zst
```

Use the actual package filename in place of the placeholders. Open SuperDash from the application menu or run `superdash-whosqu`. Engine setup and service configuration still follow the instructions in the [README](../README.md).

## Contents and security

The package installs the engine and bridge in `/usr/bin`, the existing hardened systemd unit in `/usr/lib/systemd/system`, and the unpacked Electron app in `/opt/superdash-whosqu`. It also installs a launcher symlink, desktop entry, and hicolor icon. `bubblewrap` remains recommended for the engine's MCP sandbox.

Chromium's sandbox remains enabled. Its `chrome-sandbox` helper is installed root-owned with mode 4755; package installation must preserve the owner and setuid bit. Filesystems mounted `nosuid` or local security policy can prevent this helper from working. Resolve sandbox support on the host rather than disabling it. The helper is privileged code, so only install packages and Electron builds from trusted sources and keep them updated. The package does not start or configure the engine automatically.
