#!/bin/sh
# sed.sh
set -euo pipefail

cd "$SRCDIR"
curl -LfsS -o "sed-4.10.tar.xz" "https://ftp.gnu.org/gnu/sed/sed-4.10.tar.xz"
echo "b8e72182b2ec96a3574e2998c47b7aaa64cc20ce000d8e9ac313cc07cecf28c7  sed-4.10.tar.xz" | sha256sum -c -

tar --no-same-owner -xf "sed-4.10.tar.xz"
cd "sed-4.10"

CFLAGS="-O2" ./configure \
    --prefix=/usr \
    --without-selinux \
    ac_cv_search_setfilecon=no

make -j"$(nproc)"
make DESTDIR="$PKGDIR" install

find "$PKGDIR/usr/share/man" -type f -regex '.*\.[1-9][a-z]*$' -exec gzip -9n {} +
find "$PKGDIR/usr/share/info" -type f -name '*.info' -exec gzip -9n {} +

cat > "$PKGDIR/metadata.toml" <<'EOF'
name = "sed"
version = "4.10"
release = 1
description = "The GNU stream editor"
license = "GPL-3.0-or-later"
dependencies = ["glibc", "acl", "attr"]
conflicts = []
EOF
