#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Builds the boot medium for servers (PLAN.md 3.13.5): kernel, a few tools and vr-provision, all in memory. Ubuntu Server
# itself is not on it, the assistant downloads it. The result starts with BIOS and UEFI (Secure Boot), from a USB stick and
# as a CD, also as the virtual drive of a remote management controller.
# Needs an Ubuntu of the same release, go, dpkg-dev, mtools, cpio, zstd and internet, but no root: the packages are only
# unpacked, never installed. Needs a real Linux file system (not /mnt/c in WSL).
# Usage: image/build-server.sh [version]   → dist/vanilla-server-<version>.iso
set -euo pipefail
cd "$(dirname "$0")/.."
export PATH="$PATH:/usr/sbin:/sbin" LC_ALL=C CGO_ENABLED=0 GOFLAGS=-buildvcs=false
VERSION=${1:-0.0.0~dev$(date -u +%Y%m%d%H%M)}
for c in go dpkg-deb mcopy mkfs.vfat cpio zstd apt-get; do
	command -v "$c" >/dev/null || { echo "$c is missing" >&2; exit 1; }
done
REL=$(. /etc/os-release; echo "$VERSION_ID")
[ "$REL" = 26.04 ] || { echo "please build on Ubuntu 26.04, this is $REL" >&2; exit 1; }
umask 022
W=dist/server-medium
S=$PWD/$W/sys I=$PWD/$W/initrd M=$PWD/$W/iso
rm -rf "$S" "$I" "$M"
mkdir -p "$S" "$I" "$M/boot/grub/i386-pc" "$M/.disk" "$W/debs/partial"

echo "== Packages"
mapfile -t pkgs < <(grep -v '^\s*#' image/packages-server-medium.txt | awk 'NF {print $1}')
: >"$W/status" # an empty system, so that apt also names what is installed here
apt-get -qq --download-only --no-install-recommends -y -o Debug::NoLocking=1 -o Dir::State::status="$PWD/$W/status" \
	-o Dir::Cache::archives="$PWD/$W/debs" install "${pkgs[@]}" >"$W/apt.log" 2>&1 || { tail "$W/apt.log" >&2; exit 1; }
# Exactly the versions apt chose now, not older ones from an earlier build
apt-get -qq --print-uris --no-install-recommends -y -o Debug::NoLocking=1 -o Dir::State::status="$PWD/$W/status" \
	-o Dir::Cache::archives=/nonexistent install "${pkgs[@]}" | awk '{print $2}' >"$W/list"
while read -r d; do dpkg-deb --fsys-tarfile "$W/debs/$d" | tar -x -C "$S" --no-same-owner --no-same-permissions --keep-directory-symlink; done <"$W/list"
KV=$(cd "$S/usr/lib/modules" 2>/dev/null || cd "$S/lib/modules"; ls | tail -1)
MODS=$S/usr/lib/modules/$KV
[ -d "$MODS" ] || MODS=$S/lib/modules/$KV
# Programs of the packages run with their own libraries
LD=$S/usr/lib64/ld-linux-x86-64.so.2
[ -e "$LD" ] || LD=$S/usr/lib/x86_64-linux-gnu/ld-linux-x86-64.so.2
LIBS=$S/usr/lib/x86_64-linux-gnu
own() { local p=$1; shift; "$LD" --library-path "$LIBS" "$S/$p" "$@"; }

echo "== Start environment (kernel $KV)"
mkdir -p "$I"/{dev,proc,sys,run,tmp,etc/ssl/certs,mnt,root,usr/bin,usr/sbin,usr/lib/x86_64-linux-gnu,usr/lib64,usr/share/keyrings}
for d in bin sbin lib lib64; do ln -s "usr/$d" "$I/$d"; done
bb=usr/bin/busybox
install -m755 "$S/$bb" "$I/$bb"
for a in $("$S/$bb" --list | grep -vx busybox); do ln -sf busybox "$I/usr/bin/$a"; done
ln -sf ../bin/busybox "$I/usr/sbin/init"
# The real programs replace busybox where its small version is not enough
for p in sfdisk wipefs mdadm blkid mkfs.vfat mkfs.fat mke2fs mkfs.ext4 tar gpgv kmod; do
	src=usr/sbin/$p; [ -e "$S/$src" ] || src=usr/bin/$p
	[ -e "$S/$src" ] || { echo "$p is not in the packages" >&2; exit 1; }
	rm -f "$I/usr/bin/$p"
	cp -L "$S/$src" "$I/usr/sbin/$p"
	"$LD" --library-path "$LIBS" --list "$S/$src" | awk '$2=="=>" {print $3}' >>"$W/libs.tmp"
done
sort -u "$W/libs.tmp" | while read -r l; do cp -L "$l" "$I/usr/lib/x86_64-linux-gnu/"; done
rm "$W/libs.tmp"
cp -L "$LD" "$I/usr/lib64/ld-linux-x86-64.so.2"
for l in modprobe depmod insmod lsmod modinfo; do rm -f "$I/usr/bin/$l"; ln -sf kmod "$I/usr/sbin/$l"; done
[ ! -e "$S/etc/mke2fs.conf" ] || cp "$S/etc/mke2fs.conf" "$I/etc/"
cat "$S"/usr/share/ca-certificates/mozilla/*.crt >"$I/etc/ssl/certs/ca-certificates.crt"
cp "$S/usr/share/keyrings/ubuntu-archive-keyring.gpg" "$I/usr/share/keyrings/"
cp image/server/rootfs/inittab "$I/etc/"
install -m755 image/server/rootfs/init "$I/init"
install -m755 image/server/rootfs/{coldplug,udhcpc}.sh "$I/etc/"
ln -sf vr-provision "$I/usr/sbin/chroot" # see chroot() there
rm -f "$I/usr/bin/chroot"
echo "root:x:0:0:root:/root:/bin/sh" >"$I/etc/passwd"
echo "root:x:0:" >"$I/etc/group"

echo "== Drivers"
# Network, disks, USB and input. No graphics, sound or Wi-Fi: the assistant only needs a text screen and a cable.
depmod -b "$S/usr" "$KV" # normally happens while installing the package
D=$I/usr/lib/modules/$KV
mkdir -p "$D"
cp "$MODS"/modules.{order,builtin,builtin.modinfo} "$D/"
(cd "$MODS" && find kernel -path '*/net/ethernet/*' -o -path 'kernel/drivers/net/phy/*' -o -path 'kernel/drivers/net/mdio/*' \
	-o -path 'kernel/drivers/net/usb/*' -o -path 'kernel/drivers/scsi/*' -o -path 'kernel/drivers/ata/*' -o -path 'kernel/drivers/nvme/*' \
	-o -path 'kernel/drivers/message/*' -o -path 'kernel/drivers/usb/host/*' -o -path 'kernel/drivers/usb/storage/*' \
	-o -path 'kernel/drivers/mmc/*' -o -path 'kernel/drivers/virtio/*' -o -path 'kernel/drivers/block/virtio*' -o -name 'virtio_net.ko*' \
	-o -name 'hid-generic.ko*' -o -name 'usbhid.ko*' -o -name 'vmd.ko*' -o -name 'vfat.ko*' -o -name 'fat.ko*' -o -name 'ext4.ko*' -o -name 'raid1.ko*' \
	-o -name 'nls_*.ko*' -o -name 'efivarfs.ko*' -o -name 'af_packet.ko*') | grep '\.ko' |
	grep -v -e '/net/ethernet/mellanox/mlxsw/' -e '/marvell/prestera/' >"$W/modules"
# plus everything these need
{ cat "$W/modules"; while read -r m; do grep -F "$m:" "$MODS/modules.dep" | cut -d: -f2; done <"$W/modules" | tr ' ' '\n'; } 2>/dev/null |
	awk 'NF' | sort -u >"$W/modules.all"
tar -C "$MODS" -cf - -T "$W/modules.all" | tar -C "$D" -xf -
depmod -b "$I/usr" "$KV"
# Firmware only for these drivers
while read -r m; do modinfo -F firmware "$D/$m"; done <"$W/modules.all" | sort -u | while read -r f; do
	for s in "$f" "$f.zst" "$f.xz"; do
		[ ! -e "$S/usr/lib/firmware/$s" ] || { mkdir -p "$I/usr/lib/firmware/$(dirname "$s")"; cp -L "$S/usr/lib/firmware/$s" "$I/usr/lib/firmware/$s"; }
	done
done

echo "== vr-provision and vanilla-server"
go build -trimpath -ldflags "-s -w -X main.version=$VERSION -X main.built=$(date +%s)" -o "$I/usr/sbin/vr-provision" ./cmd/vr-provision
bash packaging/build-server-deb.sh "$VERSION"
cp "dist/vanilla-server_${VERSION}_amd64.deb" "$I/usr/share/vanilla-server.deb"

echo "== Medium"
(cd "$I" && find . | sort | cpio --quiet -o -H newc -R 0:0) | zstd -q -T0 -15 >"$M/boot/initrd"
cp "$S/boot/vmlinuz-$KV" "$M/boot/vmlinuz"
cp image/server/grub.cfg "$M/boot/grub/grub.cfg"
echo "vanilla-server $VERSION" >"$M/.disk/info" # the signed GRUB finds the medium by this file
cp "$S"/usr/lib/grub/i386-pc/*.mod "$S"/usr/lib/grub/i386-pc/*.lst "$M/boot/grub/i386-pc/"
# The same system over the network: the router takes these files out of the ISO (internal/netboot)
mkdir -p "$M/netboot"
cat >"$W/netboot.cfg" <<'CFG'
set root=(tftp,$pxe_default_server)
set prefix=($root)/grub
configfile /grub/grub.cfg
CFG
own usr/bin/grub-mkimage -d "$S/usr/lib/grub/i386-pc" -O i386-pc-pxe -p /grub -c "$W/netboot.cfg" -o "$M/netboot/bios.0" \
	pxe tftp net normal configfile echo linux test minicmd boot gzio zstd vga video video_bochs video_cirrus vbe all_video gfxterm sleep reboot
SHIM=$S/usr/lib/shim/shimx64.efi.signed.latest
[ -e "$SHIM" ] || SHIM=$S/usr/lib/shim/shimx64.efi.signed
cp -L "$SHIM" "$M/netboot/shimx64.efi"
cp "$S/usr/lib/grub/x86_64-efi-signed/grubnetx64.efi.signed" "$M/netboot/grubx64.efi"
own usr/bin/grub-mkimage -d "$S/usr/lib/grub/i386-pc" -O i386-pc-eltorito -p /boot/grub -o "$M/boot/grub/eltorito.img" biosdisk iso9660
EFI=$W/efi.img
rm -f "$EFI"
truncate -s 8M "$EFI"
mkfs.vfat -n VR_EFI "$EFI" >/dev/null
mmd -i "$EFI" ::/EFI ::/EFI/BOOT
mcopy -i "$EFI" "$SHIM" ::/EFI/BOOT/BOOTX64.EFI
mcopy -i "$EFI" "$S/usr/lib/grub/x86_64-efi-signed/gcdx64.efi.signed" ::/EFI/BOOT/grubx64.efi
mcopy -i "$EFI" "$S/usr/lib/shim/mmx64.efi" ::/EFI/BOOT/mmx64.efi
ISO=dist/vanilla-server-$VERSION.iso
rm -f "$ISO"
own usr/bin/xorriso -as mkisofs -quiet -r -V VANILLA_SERVER -o "$ISO" \
	--grub2-mbr "$S/usr/lib/grub/i386-pc/boot_hybrid.img" -partition_offset 16 --mbr-force-bootable \
	-append_partition 2 0xEF "$EFI" -appended_part_as_gpt \
	-c /boot/boot.cat -b /boot/grub/eltorito.img -no-emul-boot -boot-load-size 4 -boot-info-table --grub2-boot-info \
	-eltorito-alt-boot -e '--interval:appended_partition_2:all::' -no-emul-boot "$M"
rm -rf "$S" "$I" "$M"
ls -lh "$ISO"
