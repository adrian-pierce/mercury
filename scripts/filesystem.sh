#!/bin/sh
# filesystem.sh
set -euo pipefail

install -d -m 0755 \
    "$PKGDIR/boot" "$PKGDIR/dev" "$PKGDIR/home" "$PKGDIR/mnt" \
    "$PKGDIR/opt" "$PKGDIR/proc" "$PKGDIR/run" "$PKGDIR/srv" \
    "$PKGDIR/srv/ftp" "$PKGDIR/srv/http" "$PKGDIR/sys" \
    "$PKGDIR/run/lock" \
    "$PKGDIR/etc" "$PKGDIR/etc/ld.so.conf.d" "$PKGDIR/etc/profile.d" \
    "$PKGDIR/etc/skel" "$PKGDIR/etc/pam.d" \
    "$PKGDIR/etc/modules-load.d" "$PKGDIR/etc/modprobe.d" \
    "$PKGDIR/etc/sysctl.d" \
    "$PKGDIR/usr" "$PKGDIR/usr/bin" "$PKGDIR/usr/include" \
    "$PKGDIR/usr/lib" "$PKGDIR/usr/lib/ld.so.conf.d" \
    "$PKGDIR/usr/lib/sysctl.d" "$PKGDIR/usr/lib/tmpfiles.d" \
    "$PKGDIR/usr/local" "$PKGDIR/usr/local/bin" "$PKGDIR/usr/local/etc" \
    "$PKGDIR/usr/local/games" "$PKGDIR/usr/local/include" \
    "$PKGDIR/usr/local/lib" "$PKGDIR/usr/local/man" \
    "$PKGDIR/usr/local/sbin" "$PKGDIR/usr/local/share" \
    "$PKGDIR/usr/local/share/man" "$PKGDIR/usr/local/src" \
    "$PKGDIR/usr/share" "$PKGDIR/usr/share/doc" "$PKGDIR/usr/share/locale" \
    "$PKGDIR/usr/share/misc" "$PKGDIR/usr/src" \
    "$PKGDIR/usr/share/man" \
    "$PKGDIR/usr/share/man/man1" "$PKGDIR/usr/share/man/man2" \
    "$PKGDIR/usr/share/man/man3" "$PKGDIR/usr/share/man/man4" \
    "$PKGDIR/usr/share/man/man5" "$PKGDIR/usr/share/man/man6" \
    "$PKGDIR/usr/share/man/man7" "$PKGDIR/usr/share/man/man8" \
    "$PKGDIR/var" "$PKGDIR/var/cache" "$PKGDIR/var/empty" \
    "$PKGDIR/var/games" "$PKGDIR/var/lib" "$PKGDIR/var/lib/misc" \
    "$PKGDIR/var/local" "$PKGDIR/var/log" "$PKGDIR/var/log/old" \
    "$PKGDIR/var/opt" "$PKGDIR/var/spool" "$PKGDIR/var/spool/mail"

install -d -m 1777 "$PKGDIR/tmp" "$PKGDIR/var/tmp"
install -d -m 0700 "$PKGDIR/root"

ln -s usr/bin "$PKGDIR/bin"
ln -s usr/bin "$PKGDIR/sbin"
ln -s usr/lib "$PKGDIR/lib"
ln -s usr/lib "$PKGDIR/lib64"
ln -s bin "$PKGDIR/usr/sbin"
ln -s lib "$PKGDIR/usr/lib64"

ln -s ../run "$PKGDIR/var/run"
ln -s ../run/lock "$PKGDIR/var/lock"

ln -s ../proc/mounts "$PKGDIR/etc/mtab"
ln -s ../usr/lib/os-release "$PKGDIR/etc/os-release"

cat > "$PKGDIR/etc/passwd" <<'EOF'
root:x:0:0::/root:/bin/bash
EOF

cat > "$PKGDIR/etc/group" <<'EOF'
root:x:0:
wheel:x:10:
EOF

cat > "$PKGDIR/etc/shadow" <<'EOF'
root:!::0:::::
EOF

chmod 0600 "$PKGDIR/etc/shadow"

cat > "$PKGDIR/etc/gshadow" <<'EOF'
root:!:::
wheel:!:::
EOF

chmod 0600 "$PKGDIR/etc/gshadow"

cat > "$PKGDIR/etc/shells" <<'EOF'
/bin/sh
/bin/bash
EOF

cat > "$PKGDIR/etc/hosts" <<'EOF'
127.0.0.1 localhost
::1       localhost
EOF

cat > "$PKGDIR/etc/host.conf" <<'EOF'
multi on
EOF

cat > "$PKGDIR/etc/resolv.conf" <<'EOF'
# Populated by the network manager. Add nameservers here for static config.
EOF

cat > "$PKGDIR/etc/nsswitch.conf" <<'EOF'
passwd: files
group: files
shadow: files
gshadow: files
hosts: files dns
networks: files
protocols: files
services: files
ethers: files
rpc: files
EOF

cat > "$PKGDIR/etc/ld.so.conf" <<'EOF'
include /etc/ld.so.conf.d/*.conf
EOF

cat > "$PKGDIR/etc/profile" <<'EOF'
# /etc/profile
if [ -d /etc/profile.d ]; then
    for script in /etc/profile.d/*.sh; do
        [ -r "$script" ] && . "$script"
    done
    unset script
fi
EOF

cat > "$PKGDIR/etc/profile.d/locale.sh" <<'EOF'
if [ -f /etc/locale.conf ]; then
    . /etc/locale.conf
    export LANG
fi
EOF

cat > "$PKGDIR/etc/locale.conf" <<'EOF'
# LANG=C.UTF-8
EOF

cat > "$PKGDIR/etc/fstab" <<'EOF'
# <file system> <dir> <type> <options> <dump> <pass>
EOF

cat > "$PKGDIR/etc/issue" <<'EOF'
Mercury Linux \r (\l)
EOF

cat > "$PKGDIR/etc/securetty" <<'EOF'
console
tty1
tty2
tty3
tty4
tty5
tty6
EOF

: > "$PKGDIR/etc/environment"
: > "$PKGDIR/etc/subuid"
: > "$PKGDIR/etc/subgid"

cat > "$PKGDIR/etc/skel/.bashrc" <<'EOF'
[ -r /etc/bash.bashrc ] && . /etc/bash.bashrc
EOF

cat > "$PKGDIR/etc/skel/.profile" <<'EOF'
[ -r /etc/profile ] && . /etc/profile
EOF

cat > "$PKGDIR/usr/lib/os-release" <<'EOF'
NAME="MercuryLinux"
ID="mcx"
ID_LIKE="mcx"
PRETTY_NAME="Mercury Linux"
BUILD_ID=rolling
ANSI_COLOR="1;34"
HOME_URL="https://github.com/adrian-pierce/mercury"
BUG_REPORT_URL="https://github.com/adrian-pierce/mercury/issues"
EOF

cat > "$PKGDIR/metadata.toml" <<'EOF'
name = "filesystem"
version = "24.12.2026"
release = 1
description = "Base filesystem layout, symlinks, and default files"
license = "MIT"
dependencies = []
conflicts = []
EOF
