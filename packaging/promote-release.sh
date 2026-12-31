#!/bin/sh
# Makes an approved release candidate the official release: the same
# signed files, now the newest release that consoles with the default
# update source install.
#
#   ./packaging/promote-release.sh 0.43.0 [release.key notes.md]
#
# With a key and a notes file the release gets these notes first, in the
# signed manifest too (packaging/release-notes.sh).
# Afterwards merge the tested commit into main (git merge --ff-only vVERSION).
set -eu
VERSION=${1:?usage: promote-release.sh <version> [release.key notes.md]}
gh release view "v$VERSION" --repo Max-Zit/backupzit --json isPrerelease --jq .isPrerelease | grep -q true ||
    { echo "v$VERSION is not a release candidate" >&2; exit 1; }
# The website, the README and the console's Recovery page link to
# releases/latest/download/backupzit-recovery-linux.iso, so an official
# release without it breaks those links (0.47.1 to 0.47.3 shipped without).
gh release view "v$VERSION" --repo Max-Zit/backupzit --json assets --jq '.assets[].name' |
    grep -qx "backupzit-recovery-linux.iso" ||
    { echo "v$VERSION has no backupzit-recovery-linux.iso: build it (packaging/linux-recovery/build-iso.sh) and upload it first" >&2; exit 1; }
# The signatures of Microsoft Defender change after the candidate was
# published: the same installers are scanned again (needs Windows).
SCAN="$(dirname "$0")/../dist/.promote-scan"
rm -rf "$SCAN" && mkdir -p "$SCAN"
trap 'rm -rf "$SCAN"' EXIT
gh release download "v$VERSION" --repo Max-Zit/backupzit --pattern '*.msi' --dir "$SCAN"
powershell -NoProfile -ExecutionPolicy Bypass -File "$(dirname "$0")/windows/defender-scan.ps1" "$(cygpath -m "$SCAN")/*.msi" ||
    { echo "the Windows installers did not pass the Defender scan; v$VERSION stays a candidate" >&2; exit 1; }
if [ -n "${3:-}" ]; then
    sh "$(dirname "$0")/release-notes.sh" "$VERSION" "$2" "$3"
fi
gh release edit "v$VERSION" --repo Max-Zit/backupzit --prerelease=false --latest
echo "v$VERSION is the official release"
