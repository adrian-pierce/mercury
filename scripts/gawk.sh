#!/bin/sh
# gawk.sh
set -euo pipefail

cd "$SRCDIR"
curl -LfsS -o "gawk-5.4.2.tar.xz" "https://ftp.gnu.org/gnu/gawk/gawk-5.4.2.tar.xz"
echo "b95e4909533b5f988c6b5e5539b3b3ddf76e7d7df02ca2e5b5b7d6f62db78e6a  gawk-5.4.2.tar.xz" | sha256sum -c -

tar --no-same-owner -xf "gawk-5.4.2.tar.xz"
cd "gawk-5.4.2"

CFLAGS="-O2" ./configure \
    --prefix=/usr \
    --disable-pma \
    --disable-mpfr \
    --disable-static

make -j"$(nproc)"
make DESTDIR="$PKGDIR" install

find "$PKGDIR/usr/share/man" -type f -regex '.*\.[1-9][a-z]*$' -exec gzip -9n {} +
find "$PKGDIR/usr/share/info" -type f -name '*.info' -exec gzip -9n {} +

cat > "$PKGDIR/metadata.toml" <<'EOF'
name = "gawk"
version = "5.4.2"
release = 1
description = "The GNU version of awk"
license = "GPL-3.0-or-later"
dependencies = ["glibc"]
conflicts = []
EOF
