#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-or-later
#
# Builds the package vanilla-server_<version>_amd64.deb for servers in the home network (PLAN.md 3.13, no root, needs go
# and dpkg-deb). It has the same version as vanilla-router and comes from the same package source.
# Usage: packaging/build-server-deb.sh [version]   → dist/vanilla-server_<version>_amd64.deb
set -euo pipefail
cd "$(dirname "$0")/.."
VERSION=${1:-0.0.0~dev$(date -u +%Y%m%d%H%M)}
OUT=dist
umask 022
STAGE=$(mktemp -d)
chmod 755 "$STAGE"
trap 'rm -rf "$STAGE"' EXIT

mkdir -p "$STAGE/usr/sbin"
CGO_ENABLED=0 GOFLAGS=-buildvcs=false go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o "$STAGE/usr/sbin/vr-server" ./cmd/vr-server
install -Dm644 -t "$STAGE/usr/lib/systemd/system" packaging/server/systemd/*
install -Dm644 packaging/server/sysusers.conf "$STAGE/usr/lib/sysusers.d/vanilla-server.conf"
install -Dm644 packaging/server/config.json "$STAGE/etc/vanilla-server/config.json"
install -Dm644 packaging/server/51vanilla-server "$STAGE/etc/apt/apt.conf.d/51vanilla-server"
install -Dm644 LICENSE "$STAGE/usr/share/doc/vanilla-server/copyright"
KEYRING=${VR_ARCHIVE_KEYRING:-packaging/repo/vanilla-router-archive-keyring.gpg}
install -Dm644 "$KEYRING" "$STAGE/usr/share/keyrings/vanilla-router-archive-keyring.gpg"
install -Dm644 packaging/repo/vanilla-router.sources "$STAGE/etc/apt/sources.list.d/vanilla-router.sources"

DEPENDS=$(grep -v '^\s*#' packaging/server/packages.txt | awk 'NF {print $1}' | paste -sd, - | sed 's/,/, /g; s/\bsystemd,/systemd (>= 257),/')
mkdir -p "$STAGE/DEBIAN"
cat >"$STAGE/DEBIAN/control" <<EOF
Package: vanilla-server
Version: $VERSION
Architecture: amd64
Maintainer: vanilla-router <vanilla-router@invalid>
Depends: $DEPENDS
Conflicts: vanilla-router
Section: net
Priority: optional
Homepage: https://github.com/jacob3141/vanilla-router
Description: Connects a server with the vanilla-router of its home network
 The router switches the server on when it is needed and shows how it is doing. The server switches itself off
 when nothing needs it any more. Connect it with: vr-server pair
EOF
cat >"$STAGE/DEBIAN/postinst" <<'EOF'
#!/bin/sh
set -e
if [ "$1" = configure ]; then
	systemd-sysusers vanilla-server.conf
	if [ -d /run/systemd/system ]; then systemctl daemon-reload || true; fi
	if [ -z "$2" ]; then
		systemctl enable vr-server-helper.service vr-server.service || true
	fi
	if [ -d /run/systemd/system ]; then systemctl restart vr-server-helper.service vr-server.service || true; fi
fi
EOF
cat >"$STAGE/DEBIAN/prerm" <<'EOF'
#!/bin/sh
set -e
if [ "$1" = remove ]; then
	systemctl disable --now vr-server.service vr-server-helper.service || true
fi
EOF
cat >"$STAGE/DEBIAN/postrm" <<'EOF'
#!/bin/sh
set -e
if [ -d /run/systemd/system ]; then systemctl daemon-reload || true; fi
if [ "$1" = purge ]; then
	rm -rf /var/lib/vanilla-server
fi
EOF
chmod 755 "$STAGE"/DEBIAN/p*
(cd "$STAGE" && find etc -type f | sed 's|^|/|') >"$STAGE/DEBIAN/conffiles"

mkdir -p "$OUT"
DEB="$OUT/vanilla-server_${VERSION}_amd64.deb"
dpkg-deb --root-owner-group -Zxz --build "$STAGE" "$DEB" >/dev/null
echo "done: $DEB"
