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
    --with-shared \
    --with-normal \
    --without-ada \
    --enable-widec \
    --without-debug \
    --enable-pc-files \
    --with-cxx-shared \
    --with-cxx-binding \
    --enable-ext-mouse \
    --enable-ext-colors \
    --with-versioned-syms \
    --mandir=/usr/share/man \
    --with-pkg-config-libdir=/usr/lib/pkgconfig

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

find "$PKGDIR/usr/share/man" -type f -regex '.*\.[1-9][a-z]*$' -exec gzip -9n {} +
if [ -d "$PKGDIR/usr/share/info" ]; then
    find "$PKGDIR/usr/share/info" -type f -name '*.info' -exec gzip -9n {} +
fi

cat > "$PKGDIR/metadata.toml" <<'EOF'
name = "ncurses"
version = "6.6"
release = 1
description = "Console display library"
license = "MIT-open-group"
dependencies = ["glibc"]
conflicts = []
EOF
