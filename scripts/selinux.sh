#!/bin/sh
# selinux.sh
set -euo pipefail

# --- libsepol ---
cd "$SRCDIR"
curl -LfsS -o "libsepol-3.12.1.tar.gz" "https://github.com/SELinuxProject/selinux/releases/download/v3.12.1/libsepol-3.12.1.tar.gz"
echo "cbbbf484ae5f1f8c7ece2b044bf0122e9502684eb4a061f52a8ca2b49e402e63  libsepol-3.12.1.tar.gz" | sha256sum -c -

tar --no-same-owner -xf "libsepol-3.12.1.tar.gz"
cd "libsepol-3.12.1"

make -j"$(nproc)"
make DESTDIR="$PKGDIR" PREFIX=/usr LIBDIR=/usr/lib SHLIBDIR=/usr/lib install

# --- libselinux ---
cd "$SRCDIR"
curl -LfsS -o "libselinux-3.12.1.tar.gz" "https://github.com/SELinuxProject/selinux/releases/download/v3.12.1/libselinux-3.12.1.tar.gz"
echo "a486a071e7bac9034a0c406d7b50940b2f7f51ebea95a875fbed8a18ac1c1adc  libselinux-3.12.1.tar.gz" | sha256sum -c -

tar --no-same-owner -xf "libselinux-3.12.1.tar.gz"
cd "libselinux-3.12.1"

make -j"$(nproc)" \
    LIBSEPOLA="$PKGDIR/usr/lib/libsepol.a" \
    CPPFLAGS="-I$PKGDIR/usr/include" \
    LDFLAGS="-L$PKGDIR/usr/lib -Wl,-rpath-link,$PKGDIR/usr/lib" \
    DISABLE_AUDIT=y

make DESTDIR="$PKGDIR" PREFIX=/usr LIBDIR=/usr/lib SHLIBDIR=/usr/lib install

cat > "$PKGDIR/metadata.toml" <<'EOF'
name = "selinux"
version = "3.12.1"
release = 1
description = "SELinux userspace runtime (includes libsepol)"
license = "LGPL-2.1-or-later AND LicenseRef-Public-Domain"
dependencies = ["glibc", "pcre2"]
conflicts = []
EOF
