// SPDX-License-Identifier: AGPL-3.0-or-later

package backup

import (
	"strings"

	"vanilla-router/internal/config"
)

// SetupScript prepares a server once: rsync, a user without a password and without rights, the folder, the key and the
// permission to switch the computer off. All values were checked by config.Validate. It can be run again, for example
// after a new key was made: then the old one goes away.
func SetupScript(s config.BackupServer) string {
	r := strings.NewReplacer("{{USER}}", s.User, "{{DIR}}", s.Path, "{{KEY}}", s.PublicKey)
	return r.Replace(`#!/bin/sh
# Prepares this computer as a backup server for vanilla-router. Run as root.
set -eu
[ "$(id -u)" = 0 ] || { echo "Please run this as root (sudo)."; exit 1; }
U='{{USER}}'; D='{{DIR}}'; K='{{KEY}}'
[ -x /usr/bin/systemctl ] || { echo "This computer does not use systemd."; exit 1; }

need=
for p in rsync sudo ethtool; do command -v $p >/dev/null || need="$need $p"; done
[ -x /usr/sbin/sshd ] || need="$need openssh-server"
if [ -n "$need" ]; then
	# The script itself comes from standard input, so nothing else may read from there
	if command -v apt-get >/dev/null; then apt-get update </dev/null; DEBIAN_FRONTEND=noninteractive apt-get install -y $need </dev/null
	elif command -v dnf >/dev/null; then dnf install -y $need </dev/null
	else echo "Please install:$need"; exit 1; fi
fi

if [ "$U" != root ]; then
	id "$U" >/dev/null 2>&1 || useradd --system --create-home --home-dir "/var/lib/$U" --shell /bin/sh "$U"
	# Only this one command, so that the router can switch this computer off
	echo "$U ALL=(root) NOPASSWD: /usr/bin/systemctl poweroff" >"/etc/sudoers.d/vr-backup-$U"
	chmod 440 "/etc/sudoers.d/vr-backup-$U"
fi

H=$(getent passwd "$U" | cut -d: -f6)
G=$(id -gn "$U")
if [ ! -d "$D" ]; then
	mkdir -p "$D"
	chown "$U:$G" "$D"
	chmod 700 "$D"
elif [ "$(stat -c %U "$D")" != "$U" ]; then
	echo "Note: $D already existed and belongs to $(stat -c %U "$D"). It was not changed, $U must be able to write there."
fi
install -d -m 700 -o "$U" -g "$G" "$H/.ssh"
A="$H/.ssh/authorized_keys"
touch "$A"
grep -v ' vanilla-router-backup$' "$A" >"$A.new" || true
echo "restrict $K" >>"$A.new"
chown "$U:$G" "$A.new"
chmod 600 "$A.new"
mv "$A.new" "$A"

if /usr/sbin/sshd -T 2>/dev/null | grep '^allowusers' >/dev/null && ! /usr/sbin/sshd -T 2>/dev/null | grep '^allowusers' | grep -w -- "$U" >/dev/null; then
	echo "Note: the SSH server only allows certain users (AllowUsers). Please add $U there."
fi

# Wake-on-LAN stays on after every start
I=$(ip -o route show default | sed -n 's/.* dev \([^ ]*\).*/\1/p' | head -n 1)
if [ -n "$I" ]; then
	cat >/etc/systemd/system/vr-backup-wol.service <<EOT
[Unit]
Description=Wake-on-LAN for the backups of vanilla-router
After=network.target

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=$(command -v ethtool) -s $I wol g
ExecStop=$(command -v ethtool) -s $I wol g

[Install]
WantedBy=multi-user.target
EOT
	systemctl daemon-reload
	systemctl enable vr-backup-wol.service >/dev/null 2>&1
	if systemctl restart vr-backup-wol.service 2>/dev/null; then echo "Wake-on-LAN is on for $I."
	else echo "Note: $I does not support Wake-on-LAN, or it is off in the BIOS."; fi
fi

echo
echo "Done. Fingerprint of this computer, please compare it in the web interface:"
for f in /etc/ssh/ssh_host_ed25519_key.pub /etc/ssh/ssh_host_ecdsa_key.pub /etc/ssh/ssh_host_rsa_key.pub; do
	if [ -f "$f" ]; then ssh-keygen -l -f "$f" | cut -d' ' -f2; break; fi
done
`)
}
