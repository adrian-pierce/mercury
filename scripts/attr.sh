#!/bin/sh
# attr.sh
set -euo pipefail

cd "$SRCDIR"
curl -LfsS -o "attr-2.6.0.tar.xz" "https://download.savannah.nongnu.org/releases/attr/attr-2.6.0.tar.xz"
echo "6c8a2148a7b85043b68492bce43316b0e2e214fc4e628c7ede078e76e216330b  attr-2.6.0.tar.xz" | sha256sum -c -

tar --no-same-owner -xf "attr-2.6.0.tar.xz"
cd "attr-2.6.0"

CFLAGS="-O2" ./configure \
    --prefix=/usr \
    --disable-static

make -j"$(nproc)"
make DESTDIR="$PKGDIR" install

find "$PKGDIR/usr/share/man" -type f -regex '.*\.[1-9][a-z]*$' -exec gzip -9n {} +
if [ -d "$PKGDIR/usr/share/info" ]; then
    find "$PKGDIR/usr/share/info" -type f -name '*.info' -exec gzip -9n {} +
fi

cat > "$PKGDIR/metadata.toml" <<'EOF'
name = "attr"
version = "2.6.0"
release = 1
description = "Extended attribute support library and utilities"
license = "LGPL-2.1-or-later AND GPL-2.0-or-later"
dependencies = ["glibc"]
conflicts = []
EOF
