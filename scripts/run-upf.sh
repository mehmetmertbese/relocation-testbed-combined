#!/usr/bin/env bash
# run-upf.sh [start|stop|restart|status]: U17 on this site PC.
#
# As upstream scripts/docker_setup.sh (af_packet): a "pause" container owns
# the namespace, the site links are moved into it, and bess, bess-web,
# bess-pfcp and bess-routectl share it. FRR (pathspace u17) runs in the same
# namespace and supplies the routes that bess-routectl copies into BESS.
#
# "stop" moves the links back to the host before removing the namespace. Do
# that rather than "docker rm pause": with link multiplexing the links are VLAN
# devices, and the kernel deletes them along with their namespace.
source /local/repository/scripts/common.sh
source /local/upf-run/env

RUN=/local/upf-run
VERSION=$(cat /local/upf/VERSION)
BESS_IMG=upf-bess:$VERSION
PFCP_IMG=upf-pfcp:$VERSION
NS=pause
N3_LINK=192.168.${S}3.2
N6_LINK=192.168.${S}6.2
N4_IP=192.168.${S}4.2
N4_GW=192.168.${S}4.1
IFS_ALL="$ACCESS_IF $CORE_IF $N4_IF"

nsx() { ip netns exec "$NS" "$@"; }

frr_stop() {
	pkill -f -- "-N u17" 2>/dev/null || true
	sleep 1
}

frr_start() {
	frr_stop
	mkdir -p /var/run/frr/u17 /var/log/frr
	chown -R frr:frr /var/run/frr/u17 /var/log/frr
	nsx /usr/lib/frr/zebra -N u17 -d -A 127.0.0.1 -f /etc/frr/u17/frr.conf
	sleep 1
	nsx /usr/lib/frr/bgpd -N u17 -d -A 127.0.0.1 -f /etc/frr/u17/frr.conf
	log "FRR (u17) started in namespace $NS"
}

stop() {
	frr_stop
	docker rm -f bess-web bess-routectl bess-pfcp bess >/dev/null 2>&1 || true
	if [ -e "/var/run/netns/$NS" ]; then
		for i in $IFS_ALL; do nsx ip link set "$i" netns 1 2>/dev/null || true; done
	fi
	docker rm -f "$NS" >/dev/null 2>&1 || true
	rm -f "/var/run/netns/$NS"
	for pair in "$ACCESS_IF $N3_LINK" "$CORE_IF $N6_LINK" "$N4_IF $N4_IP"; do
		set -- $pair
		ip link set "$1" up 2>/dev/null || true
		ip addr replace "$2/30" dev "$1" 2>/dev/null || true
	done
	log "U17 stopped"
}

netns() {
	if ! { docker inspect -f '{{.State.Running}}' "$NS" 2>/dev/null | grep -q true &&
		[ -e "/var/run/netns/$NS" ] && nsx ip link show "$ACCESS_IF" >/dev/null 2>&1; }; then
		docker rm -f "$NS" >/dev/null 2>&1 || true
		rm -f "/var/run/netns/$NS"
		docker run --name "$NS" -td --restart unless-stopped --hostname "$(hostname -s)" \
			registry.k8s.io/pause:3.9 >/dev/null
		mkdir -p /var/run/netns
		ln -sf "$(docker inspect --format='{{.NetworkSettings.SandboxKey}}' "$NS")" "/var/run/netns/$NS"
		for i in $IFS_ALL; do
			ip addr flush dev "$i"
			ip link set "$i" netns "$NS"
		done
		log "namespace $NS created"
	fi
	# Idempotent configuration (also repairs a half-configured namespace).
	for i in $IFS_ALL; do
		nsx ip link set "$i" up
		nsx ip link set "$i" promisc off
		nsx ip link set dev "$i" xdp off 2>/dev/null || true
	done
	nsx ip addr flush dev "$ACCESS_IF"
	nsx ip addr add "$U17_N3/32" dev "$ACCESS_IF"     # first address: pfcpiface's N3 address
	nsx ip addr add "$N3_LINK/30" dev "$ACCESS_IF"    # BGP peering with the DC-PE
	nsx ip addr replace "$N6_LINK/30" dev "$CORE_IF"
	nsx ip addr replace "$N4_IP/30" dev "$N4_IF"
	# Only BGP-learned routes should reach BESS: drop Docker's default route.
	nsx ip route del default 2>/dev/null || true
	# N4: the proxy (core node) is reached through VRF N4 on the DC-PE.
	nsx ip route replace "$N4_CORE/32" via "$N4_GW" dev "$N4_IF"
	nsx iptables -C OUTPUT -p icmp --icmp-type port-unreachable -j DROP 2>/dev/null ||
		nsx iptables -I OUTPUT -p icmp --icmp-type port-unreachable -j DROP
	log "namespace $NS configured"
}

start() {
	netns
	frr_start
	docker rm -f bess-web bess-routectl bess-pfcp bess >/dev/null 2>&1 || true

	docker run --name bess -td --restart unless-stopped \
		--ulimit memlock=-1 -v /dev/hugepages:/dev/hugepages \
		-v "$RUN/conf":/opt/bess/bessctl/conf \
		--net container:"$NS" --cap-add IPC_LOCK --cap-add NET_ADMIN \
		"$BESS_IMG" -grpc-url=0.0.0.0:10514 >/dev/null
	log "waiting for bessd"
	local ok=""
	for _ in $(seq 90); do
		if docker exec bess ./bessctl show version >/dev/null 2>&1; then ok=1; break; fi
		if ! docker inspect -f '{{.State.Running}}' bess 2>/dev/null | grep -q true; then
			log "bess exited:"; docker logs --tail 30 bess 2>&1 || true; exit 1
		fi
		sleep 2
	done
	[ -n "$ok" ] || { log "bessd not answering:"; docker logs --tail 30 bess 2>&1 || true; exit 1; }
	for attempt in 1 2 3; do
		docker exec bess ./bessctl run up4 && break
		log "bessctl run up4 failed (attempt $attempt)"
		[ "$attempt" = 3 ] && exit 1
		sleep 5
	done

	docker run --name bess-web -d --restart unless-stopped \
		--net container:bess --entrypoint bessctl \
		"$BESS_IMG" http 0.0.0.0 8000 >/dev/null
	docker run --name bess-pfcp -td --restart on-failure \
		--net container:"$NS" -v "$RUN/conf/upf.jsonc":/conf/upf.jsonc \
		"$PFCP_IMG" -config /conf/upf.jsonc >/dev/null
	docker run --name bess-routectl -td --restart unless-stopped \
		-v "$RUN/conf/route_control.py":/route_control.py \
		--net container:"$NS" --pid container:bess --entrypoint /route_control.py \
		"$BESS_IMG" -i "$ACCESS_IF" "$CORE_IF" >/dev/null
	log "U17 at $SITE running: N3 $U17_N3, N4 $N4_IP, role $(cat "$RUN/role" 2>/dev/null || echo ?), GUI http://$N4_IP:8000"
}

status() {
	docker ps --filter name=bess --filter name="$NS" --format '{{.Names}}\t{{.Status}}'
	echo "--- addresses and routes in $NS"
	nsx ip -br addr 2>/dev/null || echo "(no namespace)"
	nsx ip route 2>/dev/null || true
	echo "--- BGP"
	vtysh -N u17 -c "show bgp ipv4 unicast summary" 2>/dev/null || echo "(FRR u17 not running)"
	echo "--- pfcpiface log"
	docker logs --tail 10 bess-pfcp 2>&1 || true
}

case ${1:-start} in
start) start ;;
stop) stop ;;
restart) stop; start ;;
status) status ;;
*) echo "usage: $0 [start|stop|restart|status]" >&2; exit 1 ;;
esac
