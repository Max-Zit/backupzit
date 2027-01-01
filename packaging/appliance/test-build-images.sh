#!/bin/sh
# Tests that build-images.sh deletes only the VM it made, with stand-ins for the
# commands of Proxmox VE (nothing of the real system is used).
#   ./packaging/appliance/test-build-images.sh
set -eu
HERE=$(cd "$(dirname "$0")" && pwd)
tmp=$(mktemp -d "${TMPDIR:-/tmp}/backupzit-imgtest.XXXXXX")
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/bin" "$tmp/src"
cp "$HERE/build-images.sh" "$tmp/src/"
printf '#!/bin/sh\nexit ${ISO_FAILS:-0}\n' > "$tmp/src/build-iso.sh"
cat > "$tmp/bin/pvesh" <<'STUB'
#!/bin/sh
[ -z "${NO_ANSWER:-}" ] || exit 1
echo "$GUESTS"
STUB
cat > "$tmp/bin/qm" <<'STUB'
#!/bin/sh
echo "$*" >> "$QM_LOG"
[ "$1" = "${QM_FAILS:-}" ] && exit 1
[ "$1" != status ] || echo "status: stopped"
exit 0
STUB
chmod +x "$tmp/bin/"* "$tmp/src/"*
touch "$tmp/backupzit-server_1.2.3_amd64.deb"
export QM_LOG="$tmp/qm.log"
failed=0

# check NAME WANT [VAR=VALUE...]: runs the build, which always fails somewhere,
# and looks whether VM 9400 was deleted (WANT yes or no).
check() {
    name=$1 want=$2; shift 2
    : > "$QM_LOG"
    if env PATH="$tmp/bin:$PATH" OUTDIR="$tmp" "$@" sh "$tmp/src/build-images.sh" "$tmp/backupzit-server_1.2.3_amd64.deb" >/dev/null 2>&1; then
        echo "FAIL $name: the build did not fail"; failed=1
    fi
    got=no; grep -q '^destroy 9400' "$QM_LOG" && got=yes
    if [ "$got" = "$want" ]; then echo "ok   $name"; else echo "FAIL $name: deleted $got, want $want"; failed=1; fi
}
check "the ID belongs to another guest" no GUESTS='[{"id":"qemu/9400","type":"qemu","vmid":9400,"node":"pve2"}]'
check "the guests cannot be listed" no NO_ANSWER=1 GUESTS=
check "the installer ISO fails" no GUESTS='[{"vmid":94001}]' ISO_FAILS=1
check "the ID is taken meanwhile" no GUESTS='[]' QM_FAILS=create
check "the start of our VM fails" yes GUESTS='[{"vmid":94001},{"vmid":1}]' QM_FAILS=start
exit $failed
