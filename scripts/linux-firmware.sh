#!/bin/sh
# linux-firmware.sh
set -euo pipefail

cd "$SRCDIR"
FIRMWARE_COMMIT="b50f6f2c307df1b7338fae0122ba8fc37df819e7"

git init linux-firmware
cd "linux-firmware"
git remote add origin https://gitlab.com/kernel-firmware/linux-firmware.git
git fetch --depth 1 origin "$FIRMWARE_COMMIT"
git checkout FETCH_HEAD

VER=$(git log -1 --format=%cd --date=format:%Y%m%d)

rm -rf ".git"
make install DESTDIR="$PKGDIR"
install -Dm644 WHENCE "$PKGDIR/lib/firmware/WHENCE"

cat > "$PKGDIR/metadata.toml" <<EOF
name = "linux-firmware"
version = "${VER}"
release = 1
description = "The Linux kernel firmware files"
license = "LicenseRef-WHENCE"
dependencies = []
conflicts = []
EOF
