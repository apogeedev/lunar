#!/bin/sh
# Runs as root in the lab container, under docker's --init. Fails closed: the
# container exits rather than serve SSH with outbound network open.
set -eu

key=/etc/ssh/ssh_host_ed25519_key
[ -f "$key" ] || ssh-keygen -q -t ed25519 -N '' -C lab-host -f "$key"
install -d -m 0755 /run/sshd

auth=/home/lunar/.ssh/authorized_keys
if [ ! -f "$auth" ]; then
  [ -n "${LAB_AUTHORIZED_KEY:-}" ] || { echo "lab: LAB_AUTHORIZED_KEY is empty" >&2; exit 1; }
  printf '%s\n' "$LAB_AUTHORIZED_KEY" > "$auth"
  chown lunar:lunar "$auth"
  chmod 0600 "$auth"
fi

# Only loopback, replies on accepted connections, and inbound SSH. Every new
# outbound connection is rejected at once, so a probe fails fast.
block() {
  "$1" -F OUTPUT && "$1" -A OUTPUT -o lo -j ACCEPT \
    && "$1" -A OUTPUT -m conntrack --ctstate ESTABLISHED,RELATED -j ACCEPT \
    && "$1" -A OUTPUT -j REJECT
}
blocked() { "$1" -S OUTPUT | grep -qx -- '-A OUTPUT -j REJECT.*'; }
block iptables && blocked iptables \
  || { echo "lab: cannot block outbound IPv4 (needs --cap-add NET_ADMIN)" >&2; exit 1; }
# Whenever the kernel has an IPv6 stack, whether or not an address is up yet.
# (procfs files report size 0, so "test -s" cannot tell whether one is empty.)
if [ -e /proc/net/if_inet6 ] || [ -e /proc/sys/net/ipv6 ]; then
  block ip6tables && blocked ip6tables \
    || { echo "lab: cannot block outbound IPv6" >&2; exit 1; }
fi

# First start of a fixture lab: two writable working folders, one with a space.
# An empty lab (LAB_FIXTURES=0) is a fresh account with nothing of Lunar's.
marker=/var/lib/lab-initialized
if [ ! -f "$marker" ]; then
  if [ "${LAB_FIXTURES:-1}" = 1 ]; then
    su lunar -s /bin/sh -c 'mkdir -p "$HOME/work/alpha" "$HOME/work/beta folder" \
      && printf "alpha\n" > "$HOME/work/alpha/README" \
      && printf "beta\n" > "$HOME/work/beta folder/README"'
  fi
  : > "$marker"
fi

/usr/sbin/sshd -t -f /etc/ssh/sshd_config
exec /usr/sbin/sshd -D -e -f /etc/ssh/sshd_config
