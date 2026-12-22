#!/bin/sh
# ncurses.sh
set -euo pipefail

cd "$SRCDIR"
curl -LfsS -o ncurses-6.6.tar.gz https://ftp.gnu.org/gnu/ncurses/ncurses-6.6.tar.gz
echo "355b4cbbed880b0381a04c46617b7656e362585d52e9cf84a67e2009b749ff11  ncurses-6.6.tar.gz" | sha256sum -c -

tar --no-same-owner -xf ncurses-6.6.tar.gz
cd "ncurses-6.6"

CFLAGS="-O2" ./configure \
    --prefix=/usr \
    --mandir=/usr/share/man \
    --with-shared \
    --with-normal \
    --without-debug \
    --without-ada \
    --with-cxx-binding \
    --with-cxx-shared \
    --enable-widec \
    --enable-pc-files \
    --with-pkg-config-libdir=/usr/lib/pkgconfig \
    --enable-ext-colors \
    --enable-ext-mouse \
    --with-versioned-syms

make -j"$(nproc)"
make DESTDIR="$PKGDIR" install

for lib in ncurses ncurses++ form panel menu; do
    rm -f "$PKGDIR/usr/lib/lib${lib}.so"
    printf 'INPUT(-l%sw)\n' "$lib" > "$PKGDIR/usr/lib/lib${lib}.so"
    ln -sf "${lib}w.pc" "$PKGDIR/usr/lib/pkgconfig/${lib}.pc"
done

rm -f "$PKGDIR/usr/lib/libcurses.so"
printf 'INPUT(-lncursesw)\n' > "$PKGDIR/usr/lib/libcurses.so"
ln -sf libncursesw.a "$PKGDIR/usr/lib/libcurses.a"

cat > "$PKGDIR/metadata.toml" <<'EOF'
name = "ncurses"
version = "6.6"
release = 1
description = "Console display library"
license = "MIT-open-group"
dependencies = ["glibc"]
conflicts = []
EOF
