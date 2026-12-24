#!/bin/sh
# bash.sh
set -euo pipefail

cd "$SRCDIR"
curl -LfsS -o bash-5.3.tar.gz https://ftp.gnu.org/gnu/bash/bash-5.3.tar.gz
echo "0d5cd86965f869a26cf64f4b71be7b96f90a3ba8b3d74e27e8e9d9d5550f31ba  bash-5.3.tar.gz" | sha256sum -c -

tar --no-same-owner -xf bash-5.3.tar.gz
cd "bash-5.3"

gpg --keyserver keyserver.ubuntu.com --recv-keys 7C0135FB088AAF6C66C650B9BB5869F064EA74AB

# Fetching and applying patches
# Bash 5.3 has 20 patches as of 24-12-26 (DD-MM-YY)
for i in $(seq -w 1 20); do
    p="bash53-0${i}"
    curl -LfsS -O "https://ftp.gnu.org/gnu/bash/bash-5.3-patches/${p}"
    curl -LfsS -O "https://ftp.gnu.org/gnu/bash/bash-5.3-patches/${p}.sig"
    gpg --verify "${p}.sig" "${p}" || { echo "FAILED: ${p}"; exit 1; }
    patch -p0 < "${p}" || { echo "PATCH FAILED: ${p}"; exit 1; }
done

CFLAGS="-O2" ./configure \
    --prefix=/usr \
    --with-curses \
    --without-bash-malloc \
    --docdir=/usr/share/doc/bash

make -j"$(nproc)"
make DESTDIR="$PKGDIR" install
ln -sf bash "$PKGDIR/usr/bin/sh"

find "$PKGDIR/usr/share/man" -type f -regex '.*\.[1-9][a-z]*$' -exec gzip -9n {} +
find "$PKGDIR/usr/share/info" -type f -name '*.info' -exec gzip -9n {} +

cat > "$PKGDIR/metadata.toml" <<'EOF'
name = "bash"
version = "5.3.20"
release = 1
description = "The GNU Bourne Again shell"
license = "GPL-3.0-or-later"
dependencies = ["glibc", "ncurses"]
conflicts = []

post-install = """
grep -qxF '/usr/bin/bash' /etc/shells 2>/dev/null || echo '/usr/bin/bash' >> /etc/shells
"""
EOF
