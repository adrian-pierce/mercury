#!/bin/sh
# coreutils.sh
set -euo pipefail

cd "$SRCDIR"
curl -LfsS -o "coreutils-9.12.tar.xz" "https://ftp.gnu.org/gnu/coreutils/coreutils-9.12.tar.xz"
echo "a480198559733e9b3da999e90543ac6f888a2caa544d8d664c5a1f17e528e210  coreutils-9.12.tar.xz" | sha256sum -c -

tar --no-same-owner -xf "coreutils-9.12.tar.xz"
cd "coreutils-9.12"

CFLAGS="-O2" ./configure \
    --prefix=/usr \
    --disable-static \
    --disable-dependency-tracking \
    --enable-install-program=kill

make -j"$(nproc)"
make DESTDIR="$PKGDIR" install

find "$PKGDIR/usr/share/man" -type f -regex '.*\.[1-9][a-z]*$' -exec gzip -9n {} +
find "$PKGDIR/usr/share/info" -type f -name '*.info' -exec gzip -9n {} +

cat > "$PKGDIR/metadata.toml" <<'EOF'
name = "coreutils"
version = "9.12"
release = 1
description = "The base utilities of the GNU operating system"
license = "GPL-3.0-or-later"
dependencies = ["glibc", "attr", "acl", "libcap"]
conflicts = []
EOF
