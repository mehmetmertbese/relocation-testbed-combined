#!/usr/bin/env bash
# setup-router.sh <core-p|agg-pe|edge-dc-pe|central-dc-pe|dn-pe>
#
# Transport routers: IS-IS L2 with SR-MPLS on the core links, iBGP VPNv4 to the
# route reflector (core-p), and per-PE VRFs N3/N4/N6 bound to their links.
# On the DC-PEs, routes from the sites are ranked by their role community
# (ROLE-TO-LP: takeover 300 > primary 200 > backup 100).
source /local/repository/scripts/common.sh
exec > >(tee -a "$LOG_DIR/setup.log") 2>&1

NAME=${1:?usage: setup-router.sh <router name>}

# Per router: loopback index, local core-link addresses, and VRF links as
# VRF:local-ip:ce-ip (ce-ip empty when the link has no BGP neighbour).
case $NAME in
core-p) IDX=1; CORE_IPS="10.0.12.1 10.0.13.1 10.0.14.1 10.0.15.1"; VRF_LINKS="" ;;
agg-pe) IDX=2; CORE_IPS="10.0.12.0"; VRF_LINKS="N3:$GNB_LINK_PE:" ;;
edge-dc-pe) IDX=3; CORE_IPS="10.0.13.0"
	VRF_LINKS="N3:192.168.13.1:192.168.13.2 N6:192.168.16.1:192.168.16.2 N4:192.168.14.1:" ;;
central-dc-pe) IDX=4; CORE_IPS="10.0.14.0"
	VRF_LINKS="N3:192.168.23.1:192.168.23.2 N6:192.168.26.1:192.168.26.2 N4:192.168.24.1: N4:$CORE_LINK_PE:" ;;
dn-pe) IDX=5; CORE_IPS="10.0.15.0"; VRF_LINKS="N6:$DN_LINK_PE:" ;;
*) echo "unknown router $NAME" >&2; exit 1 ;;
esac
LO=10.255.0.$IDX
vrf_table() { case $1 in N3) echo 103 ;; N4) echo 104 ;; N6) echo 106 ;; esac; }

install_base
install_frr

# ---------------------------------------------------------------- kernel
log "kernel: forwarding, MPLS, VRFs"
modprobe mpls_router
modprobe mpls_iptunnel
modprobe vrf || true
sysctl -qw net.ipv4.ip_forward=1 net.mpls.platform_labels=1048575 \
	net.ipv4.conf.all.rp_filter=0 net.ipv4.conf.default.rp_filter=0
CORE_IFS=""
for ip in $CORE_IPS; do
	i=$(iface_by_ip "$ip")
	CORE_IFS="$CORE_IFS $i"
	sysctl -qw "net.mpls.conf.$i.input=1"
done
VRFS=$(for l in $VRF_LINKS; do echo "${l%%:*}"; done | sort -u | tr '\n' ' ')
for v in $VRFS; do
	ip link show "$v" >/dev/null 2>&1 || ip link add "$v" type vrf table "$(vrf_table "$v")"
	ip link set "$v" up
done
for l in $VRF_LINKS; do
	IFS=: read -r v lip _ <<<"$l"
	i=$(iface_by_ip "$lip")
	ip link set "$i" master "$v"
	sysctl -qw "net.ipv4.conf.$i.rp_filter=0"
done

# ---------------------------------------------------------------- FRR
log "FRR configuration"
sed -i 's/^bgpd=no/bgpd=yes/; s/^isisd=no/isisd=yes/' /etc/frr/daemons
{
	echo "frr defaults traditional"
	echo "hostname $NAME"
	echo "log syslog informational"
	echo "!"
	if echo "$VRF_LINKS" | grep -q ':[0-9.]*:[0-9]'; then
		cat <<EOF
bgp large-community-list standard ROLE-TAKEOVER permit 65000:1:$ROLE_TAKEOVER
bgp large-community-list standard ROLE-PRIMARY  permit 65000:1:$ROLE_PRIMARY
bgp large-community-list standard ROLE-BACKUP   permit 65000:1:$ROLE_BACKUP
!
route-map ROLE-TO-LP permit 10
 match large-community ROLE-TAKEOVER
 set local-preference $ROLE_TAKEOVER
route-map ROLE-TO-LP permit 20
 match large-community ROLE-PRIMARY
 set local-preference $ROLE_PRIMARY
route-map ROLE-TO-LP permit 30
 match large-community ROLE-BACKUP
 set local-preference $ROLE_BACKUP
route-map ROLE-TO-LP permit 100
!
EOF
	fi
	for v in $VRFS; do printf 'vrf %s\nexit-vrf\n!\n' "$v"; done
	cat <<EOF
interface lo
 ip address $LO/32
 ip router isis CORE
 isis passive
!
EOF
	for i in $CORE_IFS; do
		printf 'interface %s\n ip router isis CORE\n isis network point-to-point\n mpls enable\n!\n' "$i"
	done
	cat <<EOF
router isis CORE
 net 49.0001.0102.5500.000$IDX.00
 is-type level-2-only
 segment-routing on
 segment-routing global-block 16000 23999
 segment-routing prefix $LO/32 index $IDX
!
router bgp 65000
 bgp router-id $LO
 no bgp default ipv4-unicast
EOF
	if [ "$NAME" = core-p ]; then
		echo " bgp cluster-id $LO"
		for n in 2 3 4 5; do
			printf ' neighbor 10.255.0.%s remote-as 65000\n neighbor 10.255.0.%s update-source lo\n' "$n" "$n"
		done
		echo " !"
		echo " address-family ipv4 vpn"
		for n in 2 3 4 5; do
			printf '  neighbor 10.255.0.%s activate\n  neighbor 10.255.0.%s route-reflector-client\n  neighbor 10.255.0.%s send-community all\n' "$n" "$n" "$n"
		done
		echo " exit-address-family"
	else
		cat <<EOF
 neighbor 10.255.0.1 remote-as 65000
 neighbor 10.255.0.1 update-source lo
 !
 address-family ipv4 vpn
  neighbor 10.255.0.1 activate
  neighbor 10.255.0.1 send-community all
 exit-address-family
EOF
	fi
	echo "!"
	for v in $VRFS; do
		t=$(vrf_table "$v")
		CES=$(for l in $VRF_LINKS; do IFS=: read -r lv _ ce <<<"$l"; [ "$lv" = "$v" ] && [ -n "$ce" ] && echo "$ce"; done || true)
		echo "router bgp 65000 vrf $v"
		echo " bgp router-id $LO"
		echo " no bgp ebgp-requires-policy"
		for ce in $CES; do
			printf ' neighbor %s remote-as 65100\n neighbor %s advertisement-interval 0\n' "$ce" "$ce"
		done
		echo " !"
		echo " address-family ipv4 unicast"
		echo "  redistribute connected"
		for ce in $CES; do
			printf '  neighbor %s activate\n  neighbor %s send-community all\n  neighbor %s route-map ROLE-TO-LP in\n' "$ce" "$ce" "$ce"
		done
		cat <<EOF
  rd vpn export $LO:$t
  rt vpn both 65000:$t
  label vpn export auto
  export vpn
  import vpn
 exit-address-family
!
EOF
	done
} >/etc/frr/frr.conf
chown frr:frr /etc/frr/frr.conf
systemctl enable frr
systemctl restart frr
log "$NAME: loopback $LO, core links:$CORE_IFS, VRFs: ${VRFS:-none}"
mark_done
