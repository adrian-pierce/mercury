#!/bin/sh
# libcap.sh
set -euo pipefail

cd "$SRCDIR"
curl -LfsS -o "libcap-2.78.tar.xz" "https://mirrors.edge.kernel.org/pub/linux/libs/security/linux-privs/libcap2/libcap-2.78.tar.xz"
echo "0d621e562fd932ccf67b9660fb018e468a683d7b827541df27813228c996bb11  libcap-2.78.tar.xz" | sha256sum -c -

tar --no-same-owner -xf "libcap-2.78.tar.xz"
cd "libcap-2.78"

sed -i '/install -m.*STA/d' libcap/Makefile
make prefix=/usr lib=lib sbindir=bin GOLANG=no RAISE_SETFCAP=no -j"$(nproc)"
make prefix=/usr lib=lib sbindir=bin GOLANG=no RAISE_SETFCAP=no DESTDIR="$PKGDIR" install

rm -f "$PKGDIR"/usr/lib/security/pam_cap.so
rmdir "$PKGDIR/usr/lib/security" 2>/dev/null || true

find "$PKGDIR/usr/share/man" -type f -regex '.*\.[1-9][a-z]*$' -exec gzip -9n {} +
if [ -d "$PKGDIR/usr/share/info" ]; then
    find "$PKGDIR/usr/share/info" -type f -name '*.info' -exec gzip -9n {} +
fi

cat > "$PKGDIR/metadata.toml" <<'EOF'
name = "libcap"
version = "2.78"
release = 1
description = "POSIX 1003.le capabilities"
license = "BSD-3-Clause OR GPL-2.0-only"
dependencies = ["glibc"]
conflicts = []
EOF
