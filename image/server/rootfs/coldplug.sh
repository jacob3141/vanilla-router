#!/bin/sh
# SPDX-License-Identifier: AGPL-3.0-or-later
# Loads the drivers for what is there. Three rounds, because a controller only shows its devices once its driver runs.
echo "Looking for hardware ..."
for m in sd_mod nvme usb-storage uas usbhid hid-generic nls_iso8859-1 vfat ext4; do modprobe -qb "$m"; done
for wait in 2 3 2; do
	find /sys/devices -name modalias -exec cat {} + 2>/dev/null | sort -u | xargs modprobe -qab 2>/dev/null
	sleep $wait
done
exit 0
