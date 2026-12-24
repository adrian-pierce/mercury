#!/bin/sh
# acl.sh
set -euo pipefail

cd "$SRCDIR"
curl -LfsS -o "acl-2.4.0.tar.xz" "https://download.savannah.nongnu.org/releases/acl/acl-2.4.0.tar.xz"
echo "e661131456d2708a01c614a0f400e11d7d1bfaeb6f3e74b75bb980b72f0161a3  acl-2.4.0.tar.xz" | sha256sum -c -

tar --no-same-owner -xf "acl-2.4.0.tar.xz"
cd "acl-2.4.0"

CFLAGS="-O2" ./configure \
    --prefix=/usr \
    --disable-static

make -j"$(nproc)"
make DESTDIR="$PKGDIR" install

rm -f "$PKGDIR/usr/lib/libacl.la"
rm -f "$PKGDIR/usr/lib/libattr.la"

find "$PKGDIR/usr/share/man" -type f -regex '.*\.[1-9][a-z]*$' -exec gzip -9n {} +
if [ -d "$PKGDIR/usr/share/info" ]; then
    find "$PKGDIR/usr/share/info" -type f -name '*.info' -exec gzip -9n {} +
fi

cat > "$PKGDIR/metadata.toml" <<'EOF'
name = "acl"
version = "2.4.0"
release = 1
description = "Access control list utilities, libraries, and headers"
license = "LGPL-2.1-or-later AND GPL-2.0-or-later"
dependencies = ["glibc"]
conflicts = []
EOF
