#!/bin/sh
# glibc.sh
set -euo pipefail

cd "$SRCDIR"
curl -LfsS -o "glibc-2.44.tar.xz" "https://ftp.gnu.org/gnu/glibc/glibc-2.44.tar.xz"
echo "37f600f2bef3c5e8300147059568b2a2e40a7ad6ccc65ce942556d49429cc667  glibc-2.44.tar.xz" | sha256sum -c -

tar --no-same-owner -xf "glibc-2.44.tar.xz"
cd "glibc-2.44"

mkdir "build"
cd "build"

CFLAGS="-O2" CXXFLAGS="-O2" ../configure \
    --prefix=/usr \
    --disable-nscd \
    --disable-werror \
    --enable-bind-now \
    --disable-profile \
    --enable-kernel=5.10 \
    --enable-stack-protector=strong \
    libc_cv_slibdir=/usr/lib

make -j"$(nproc)"
make install DESTDIR="$PKGDIR"

cat > "$PKGDIR/metadata.toml" <<'EOF'
name = "glibc"
version = "2.44"
release = 1
description = "The GNU C Library"
license = "GPL-2.0-or-later AND LGPL-2.1-or-later"
dependencies = ["filesystem"]
conflicts = []

post-install = """
ldconfig -r / || true
"""
EOF
