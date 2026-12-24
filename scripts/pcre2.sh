#!/bin/sh
# pcre2.sh
set -euo pipefail

cd "$SRCDIR"
curl -LfsS -o "pcre2-10.50.tar.bz2" "https://github.com/PCRE2Project/pcre2/releases/download/pcre2-10.50/pcre2-10.50.tar.bz2"
echo "7fab184d17d8f24f52deb4eb3782af7484541913cbc75295c5d292b1cf9e1a1d  pcre2-10.50.tar.bz2" | sha256sum -c -

tar --no-same-owner -xf "pcre2-10.50.tar.bz2"
cd "pcre2-10.50"

CFLAGS="-O2" ./configure \
    --prefix=/usr \
    --enable-jit \
    --enable-unicode \
    --enable-pcre2-16 \
    --enable-pcre2-32

make -j"$(nproc)"
make DESTDIR="$PKGDIR" install

find "$PKGDIR/usr/share/man" -type f -regex '.*\.[1-9][a-z]*$' -exec gzip -9n {} +
if [ -d "$PKGDIR/usr/share/info" ]; then
    find "$PKGDIR/usr/share/info" -type f -name '*.info' -exec gzip -9n {} +
fi

cat > "$PKGDIR/metadata.toml" <<'EOF'
name = "pcre2"
version = "10.50"
release = 1
description = "Perl-Compatible Regular Expressions library (version 2)"
license = "BSD-3-Clause WITH PCRE2-exception"
dependencies = ["glibc"]
conflicts = []
EOF
