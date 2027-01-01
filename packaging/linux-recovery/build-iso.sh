#!/bin/sh
# Builds the BackupZit Linux recovery ISO: a small Debian 12 live system
# (BIOS and UEFI, CD or USB) that starts the agent in recovery mode, with the
# tools a Linux system restore needs (gdisk, LVM, ext4/XFS/FAT tools).
#
#   sudo ./build-iso.sh <version> <path/to/backupzit-agent (linux/amd64)>
#
# Runs on Debian 12 (or a Proxmox VE node) with live-build installed:
#   apt install live-build
# Output: backupzit-recovery-linux-<version>.iso in the current directory.
set -eu
# live-build bind-mounts /proc, /sys and /dev into its chroot and unmounts
# them again. The host's mounts are shared (systemd), so that would also
# unmount host mounts such as /sys/fs/cgroup (on a Proxmox node no VM could
# start any more). Run in a mount namespace of its own instead.
if [ -z "${BZ_ISO_NS:-}" ] && command -v unshare >/dev/null; then
	exec env BZ_ISO_NS=1 unshare --mount --propagation slave sh "$0" "$@"
fi
VERSION=${1:?usage: build-iso.sh <version> <agent binary>}
AGENT=${2:?usage: build-iso.sh <version> <agent binary>}
OUT=$(pwd)
WORK=${WORK:-/var/tmp/backupzit-live}
SRC=$(cd "$(dirname "$0")" && pwd)

# WORK is emptied: only a folder an earlier build made, or none.
if [ -n "$(ls -A "$WORK" 2>/dev/null)" ] && [ ! -d "$WORK/config/includes.chroot" ] && [ ! -d "$WORK/.build" ]; then
    echo "$WORK is not empty and not from an earlier build; choose another folder with WORK=..." >&2
    exit 1
fi
rm -rf "$WORK" && mkdir -p "$WORK" && cd "$WORK"
lb config \
    --distribution bookworm \
    --archive-areas "main" \
    --debian-installer none \
    --binary-images iso-hybrid \
    --apt-recommends false \
    --memtest none \
    --iso-volume "BACKUPZIT_RECOVERY" \
    --iso-application "BackupZit recovery" \
    --iso-publisher "MaxZit" \
    --bootappend-live "boot=live components quiet hostname=backupzit-recovery username=root"

# Boot the live system automatically after 5 seconds (BIOS and UEFI menus).
mkdir -p config/bootloaders
cp -r /usr/share/live/build/bootloaders/isolinux /usr/share/live/build/bootloaders/grub-pc config/bootloaders/
sed -i "s/^timeout .*/timeout 50/" config/bootloaders/isolinux/isolinux.cfg
printf "
set timeout=5
" >> config/bootloaders/grub-pc/config.cfg

cat > config/package-lists/backupzit.list.chroot <<'PKGS'
live-boot
live-config
live-config-systemd
systemd-sysv
linux-image-amd64
firmware-linux-free
util-linux
fdisk
gdisk
parted
dosfstools
e2fsprogs
xfsprogs
lvm2
thin-provisioning-tools
kmod
udev
iproute2
iputils-ping
ca-certificates
less
nano
openssh-client
PKGS

mkdir -p config/includes.chroot/usr/local/bin config/includes.chroot/etc/systemd/network \
         config/includes.chroot/etc/systemd/system/getty@tty1.service.d config/includes.chroot/etc/profile.d config/hooks/live
install -m 0755 "$AGENT" config/includes.chroot/usr/local/bin/backupzit-agent
install -m 0755 "$SRC/bz-recovery-start" config/includes.chroot/usr/local/bin/bz-recovery-start
# Where to get the source code of the GPL software, in the live system and on
# the ISO (the hook below lists the exact Debian packages).
SOURCES="$SRC/../appliance/SOURCE-CODE.txt"
[ -f "$SOURCES" ] || SOURCES="$SRC/SOURCE-CODE.txt"
mkdir -p config/includes.chroot/usr/share/doc/backupzit config/includes.binary
install -m 0644 "$SOURCES" config/includes.chroot/usr/share/doc/backupzit/SOURCE-CODE.txt
install -m 0644 "$SOURCES" config/includes.binary/SOURCE-CODE.txt
# The agent's license (AGPLv3) and the licenses of what it contains ship
# with it, in the live system and on the ISO: from the repository, or from
# the agent package the binary was taken from (its LICENSE is "copyright").
LIC="" TPL=""
for d in "$SRC/../.." "$(dirname "$AGENT")/../share/doc/backupzit-agent"; do
    for l in "$d/LICENSE" "$d/copyright"; do
        if [ -z "$LIC" ] && [ -f "$l" ] && [ -f "$d/THIRD_PARTY_LICENSES.txt" ]; then LIC="$l" TPL="$d/THIRD_PARTY_LICENSES.txt"; fi
    done
done
[ -n "$LIC" ] || { echo "LICENSE and THIRD_PARTY_LICENSES.txt not found (in the repository or the extracted agent package)" >&2; exit 1; }
for dst in config/includes.chroot/usr/share/doc/backupzit config/includes.binary; do
    install -m 0644 "$LIC" "$dst/LICENSE.txt"
    install -m 0644 "$TPL" "$dst/THIRD_PARTY_LICENSES.txt"
done
cat > config/includes.chroot/etc/systemd/network/80-dhcp.network <<'NET'
[Match]
Name=en* eth*

[Network]
DHCP=yes
NET
cat > config/includes.chroot/etc/systemd/system/getty@tty1.service.d/autologin.conf <<'GETTY'
[Service]
ExecStart=
ExecStart=-/sbin/agetty --autologin root --noclear %I $TERM
GETTY
cat > config/includes.chroot/etc/profile.d/zz-backupzit.sh <<'PROFILE'
# Start the recovery agent on the first console.
if [ "$(tty)" = /dev/tty1 ] && [ -z "${BZ_STARTED:-}" ]; then
    export BZ_STARTED=1
    /usr/local/bin/bz-recovery-start
fi
PROFILE
cat > config/hooks/live/0100-backupzit.hook.chroot <<'HOOK'
#!/bin/sh
set -e
systemctl enable systemd-networkd
echo "BackupZit recovery @VERSION@" > /etc/backupzit-recovery
dpkg-query -W -f '${Package} ${Version}\n' > /usr/share/doc/backupzit/debian-packages.txt
HOOK
sed -i "s/@VERSION@/$VERSION/" config/hooks/live/0100-backupzit.hook.chroot

# The live system looks for its medium on every disk of the computer and
# would start the first one that has a live folder, also one that a user of
# that computer put there. This hook runs after the system image was made:
# it adds the checksum of the image to the initrd, and the medium search
# (live-boot's matches_uuid) then takes only a medium with this very image.
cat > config/hooks/live/0900-own-medium.hook.binary <<'HOOK'
#!/bin/sh
set -e
[ -f live/filesystem.squashfs ]
T=$(mktemp -d)
mkdir -p "$T/conf" "$T/usr/lib/live/boot"
sha256sum < live/filesystem.squashfs | cut -d' ' -f1 > "$T/conf/backupzit-medium.sha256"
ls -A live > "$T/conf/backupzit-medium.names"
cat > "$T/usr/lib/live/boot/9995-backupzit-medium.sh" <<'CHECK'
#!/bin/sh
# Takes the place of live-boot's function: $1 is the mounted candidate.
matches_uuid ()
{
	# Hidden files (a Mac leaves some on a stick) are no images to live-boot.
	for f in "${1}"/live/*
	do
		[ -e "${f}" ] || [ -L "${f}" ] || continue
		# live-boot puts every image it finds here on top of the system: only
		# the files this medium was made with, and no folders.
		if [ -d "${f}" ] || ! grep -Fxq -e "${f##*/}" /conf/backupzit-medium.names
		then
			echo "BackupZit: ${f##*/} does not belong to this recovery system, medium not used" >&2
			return 1
		fi
	done
	[ -f "${1}/live/filesystem.squashfs" ] && [ ! -L "${1}/live/filesystem.squashfs" ] || return 1
	echo "BackupZit: checking the recovery system..." >&2
	sum="$(sha256sum < "${1}/live/filesystem.squashfs")"
	[ "${sum%% *}" = "$(cat /conf/backupzit-medium.sha256)" ] && return 0
	echo "BackupZit: not the system of this medium, not used" >&2
	return 1
}
CHECK
chmod 0755 "$T/usr/lib/live/boot/9995-backupzit-medium.sh"
(cd "$T" && find . -mindepth 1 | LC_ALL=C sort | cpio --quiet -o -H newc -R 0:0 | gzip -9n) > "$T.gz"
n=0
for i in live/initrd*; do
	[ -f "$i" ] && [ ! -L "$i" ] || continue
	cat "$T.gz" >> "$i"
	n=$((n+1))
done
rm -rf "$T" "$T.gz"
[ "$n" -gt 0 ]
HOOK

lb build
mv live-image-amd64.hybrid.iso "$OUT/backupzit-recovery-linux-$VERSION.iso"
echo "built $OUT/backupzit-recovery-linux-$VERSION.iso"
