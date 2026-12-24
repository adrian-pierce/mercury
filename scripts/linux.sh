#!/bin/sh
# linux.sh
set -euo pipefail

cd "$SRCDIR"
curl -LfsS -o linux-7.3.10.tar.xz https://cdn.kernel.org/pub/linux/kernel/v7.x/linux-7.3.10.tar.xz
echo "42d0e97a7573f377b98f372b69a71c4e7551c9694937917134f076d4961030a1  linux-7.3.10.tar.xz" | sha256sum -c -

tar --no-same-owner -xf linux-7.3.10.tar.xz
cd "linux-7.3.10"

curl -LfsS -o .config https://raw.githubusercontent.com/adrian-pierce/mercury/main/misc/kernel_config
echo "22d3b33b4503f67a1c696c4e2ee5930bd8db8942de21b9fa0636b1d76248ce7b  .config" | sha256sum -c -

make olddefconfig
make -j"$(nproc)"

install -Dm644 .config "$PKGDIR/boot/config-7.3.10-mcx"

make INSTALL_MOD_PATH="$PKGDIR" INSTALL_MOD_STRIP=1 modules_install
rm -f "$PKGDIR"/lib/modules/*/build "$PKGDIR"/lib/modules/*/source

install -Dm644 arch/x86/boot/bzImage "$PKGDIR/boot/vmlinuz-7.3.10-mcx"
install -Dm644 System.map "$PKGDIR/boot/System.map-7.3.10-mcx"

cat > "$PKGDIR/metadata.toml" <<'EOF'
name = "linux"
version = "7.3.10"
release = 1
description = "The Linux kernel image and modules"
license = "GPL-2.0-only"
dependencies = ["filesystem", "linux-firmware", "kmod", "mkinitcpio"]
conflicts = []

post-install = """
depmod -a 7.3.10-mcx
mkinitcpio -k 7.3.10-mcx -g /boot/initramfs-7.3.10-mcx.img
"""

pre-remove = """
[ "$(uname -r)" != "7.3.10-mcx" ] || exit 1
"""

post-remove = """
rm -f /boot/initramfs-7.3.10-mcx.img
rm -rf /lib/modules/7.3.10-mcx
"""
EOF
