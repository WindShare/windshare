#!/usr/bin/env bash
# Run only inside the disposable router container created by run.sh.
set -euo pipefail
[[ -f /.dockerenv && $(ip -o link show | wc -l) -eq 1 ]]
trap 'cat /tmp/igd.log 2>/dev/null || true; nft list ruleset' ERR

# The peers own their namespaces for the lifetime of this container.
# Using PIDs avoids the bind mounts required by ip netns add.
unshare -n sleep 60 &
sender=$!
unshare -n sleep 60 &
receiver=$!
for pid in "$sender" "$receiver"; do
    until [[ ! /proc/$$/ns/net -ef /proc/$pid/ns/net ]]; do sleep .01; done
done
lan() { nsenter -n -t "$sender" "$@"; }
wan() { nsenter -n -t "$receiver" "$@"; }
for link in lan wan; do
    ip link add "$link" type veth peer name endpoint
    ip link set "$link" addrgenmode none
    ip link set "$link" up
    ip -6 addr add fe80::1/64 dev "$link" nodad
    if [[ $link == lan ]]; then peer=$sender; else peer=$receiver; fi
    ip link set endpoint netns "$peer"
    "$link" ip link set lo up
    "$link" ip link set endpoint addrgenmode none
    "$link" ip link set endpoint up
    "$link" ip -6 addr add fe80::2/64 dev endpoint nodad
    "$link" ip -6 route add default via fe80::1 dev endpoint
done
# The product deliberately rejects documentation prefixes. All global-scope
# addresses below exist only in this network with no external interface.
ip addr add 192.168.1.1/24 dev lan
ip addr add 192.0.2.1/24 dev wan
ip -6 addr add 2001:db9:1::1/64 dev lan nodad
ip -6 addr add 2001:db9:2::1/64 dev wan nodad
lan ip -6 addr add 2001:db9:1::10/64 dev endpoint nodad
lan ip -6 addr add 2001:db9:1::20/64 dev endpoint nodad
wan ip -6 addr add 2001:db9:2::10/64 dev endpoint nodad

# No established-flow exception, otherwise outbound checks could make a
# broken pinhole implementation pass the data-channel test.
nft -f - <<'EOF'
table inet filter {
    chain miniupnpd {}
    chain prerouting_miniupnpd {}
    chain postrouting_miniupnpd {}
    chain forward {
        type filter hook forward priority 0; policy drop;
        iifname "lan" accept
        jump miniupnpd
        iifname "wan" meta l4proto udp counter drop
    }
}
EOF
cat > /tmp/igd.conf <<'EOF'
ext_ifname=wan
listening_ip=lan
enable_natpmp=no
enable_upnp=yes
port=5000
EOF
./miniupnpd -d -f /tmp/igd.conf >/tmp/igd.log 2>&1 &
igd=$!
for _ in {1..100}; do
    if ss -lnut | grep -q ':1900 '; then break; fi
    sleep .05
done
kill -0 "$igd"
wan /peer -test.run '^TestReceiver$' -test.v -test.timeout 25s &
peer=$!
lan /peer -test.run '^TestSender$' -test.v -test.timeout 25s &
local_peer=$!
for _ in {1..100}; do
    if nft list chain inet filter forward | grep -Eq 'counter packets [1-9]'; then
        nft list chain inet filter forward
        touch /tmp/blocked
        break
    fi
    sleep .05
done
wait "$local_peer"
wait "$peer"
nft list chain inet filter miniupnpd
if nft list chain inet filter miniupnpd | grep -q 'accept'; then exit 1; fi
