#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Tests the IPMI driver (internal/bmc) against ipmi_sim of OpenIPMI. The simulator is only unpacked from Ubuntu's package,
# not installed, and listens on 127.0.0.1. No root needed.
set -euo pipefail
cd "$(dirname "$0")/../.."
W=$(mktemp -d)
trap 'kill $SIM 2>/dev/null || true; rm -rf "$W"' EXIT
(cd "$W" && apt-get -qq download openipmi libopenipmi0t64)
for d in "$W"/*.deb; do dpkg-deb -x "$d" "$W/r"; done
PORT=9623
cat >"$W/lan.conf" <<EOF
name "vr"
set_working_mc 0x20
  startlan 1
    addr 127.0.0.1 $PORT
    priv_limit admin
    allowed_auths_callback none md2 md5 straight
    allowed_auths_user none md2 md5 straight
    allowed_auths_operator none md2 md5 straight
    allowed_auths_admin none md2 md5 straight
    guid a123456789abcdefa123456789abcdef
  endlan
  user 1 true "" "test" user 10 none md2 md5 straight
  user 2 true "ipmiusr" "test" admin 10 none md2 md5 straight
  chassis_control "$W/power 0x20"
EOF
# The simulated server: a file with 0 or 1
cat >"$W/power" <<EOF
#!/bin/sh
f=$W/state/power
[ -e \$f ] || echo 0 >\$f
case "\$2 \$3" in
"get power") echo "power:\$(cat \$f)" ;;
"set power") echo "\$4" >\$f ;;
esac
EOF
chmod +x "$W/power"
mkdir -p "$W/state"
echo 'mc_setbmc 0x20
mc_add 0x20 0 no-device-sdrs 0x23 9 8 0x9f 0x1291 0xf02 persist_sdr
mc_enable 0x20' >"$W/emu"
export LD_LIBRARY_PATH="$W/r/usr/lib/x86_64-linux-gnu"
"$W/r/usr/bin/ipmi_sim" -c "$W/lan.conf" -f "$W/emu" -s "$W/state" -n >"$W/log" 2>&1 &
SIM=$!
unset LD_LIBRARY_PATH
sleep 1
kill -0 $SIM 2>/dev/null || { cat "$W/log"; exit 1; }
VR_IPMI_SIM=127.0.0.1:$PORT CGO_ENABLED=0 go test -count=1 -run TestIPMISim -v ./internal/bmc || { tail "$W/log"; exit 1; }
