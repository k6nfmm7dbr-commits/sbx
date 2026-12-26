#!/bin/sh
# Only the guest receives the read-only CD and the second serial device.
set -eu
exec </dev/null >/dev/ttyS0 2>&1
cd /run/fixture
read -r init prior rev nonce < args
trap 'echo "GATE: guest exit $?"; sync; poweroff' EXIT
echo "GATE: provisioning $init"
case $init in
  systemd)
    export DEBIAN_FRONTEND=noninteractive
    for src in /etc/apt/sources.list /etc/apt/sources.list.d/debian.sources; do
      if [ -f "$src" ]; then sed -i 's|http://deb.debian.org|https://deb.debian.org|g;s|http://security.debian.org|https://security.debian.org|g' "$src"; fi
    done
    apt-get -o Acquire::ForceIPv4=true -o APT::Update::Error-Mode=any update
    apt-get -o Acquire::ForceIPv4=true install -y --no-install-recommends ca-certificates curl jq nftables openssl python3 sqlite3 iproute2 util-linux ;;
  openrc)
    apk add --no-progress bash coreutils ca-certificates curl flock jq nftables openssl python3 sqlite iproute2
    [ ! -L /run/lock ] && [ "$(stat -c %u /run/lock)" = 0 ] || exit 1
    chmod +t /run/lock ;;
  *) exit 1 ;;
esac
env -i HOME=/root LANG=C.UTF-8 PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin \
  SBX_DISPOSABLE_VM=1 bash ./fullinstall_remote.sh "$init" "$prior" "$rev"
printf 'PASS %s\n' "$nonce" >/dev/ttyS1
