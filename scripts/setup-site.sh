#!/usr/bin/env bash
# setup-site.sh <edge|central> [upf-git-ref] [initial-role]
#
# A site PC runs unit U17: BESS-UPF (omec-project/upf, af_packet mode) and an
# FRR instance (AS 65100), both in the UPF's "pause" network namespace:
#   N3 link: 10.30.17.1/32 (first address = pfcpiface's N3) + 192.168.S3.2/30
#   N6 link: 192.168.S6.2/30
#   N4 link: 192.168.S4.2/30 (pfcpiface, reached by the proxy through VRF N4)
# FRR announces 10.30.17.1/32 on N3 and the UE pool on N6 with the site's role
# community, and learns the gNB and DN routes that route_control.py copies
# into BESS. Defaults: edge primary, central backup.
source /local/repository/scripts/common.sh
exec > >(tee -a "$LOG_DIR/setup.log") 2>&1

SITE=${1:?usage: setup-site.sh <edge|central> [upf-ref] [primary|backup]}
REF=${2:-main}
case $SITE in
edge) S=1; DEFAULT_ROLE=primary ;;
central) S=2; DEFAULT_ROLE=backup ;;
*) echo "site must be edge or central" >&2; exit 1 ;;
esac
ROLE=${3:-$DEFAULT_ROLE}

install_base
install_docker
install_frr
systemctl disable --now frr || true   # FRR runs only inside the UPF namespace here

log "hugepages"
echo 2048 >/proc/sys/vm/nr_hugepages
grep -q hugetlbfs /proc/mounts || mount -t hugetlbfs nodev /dev/hugepages

RUN=/local/upf-run
mkdir -p "$RUN"
if [ ! -f "$RUN/env" ]; then
	log "finding interfaces"
	cat >"$RUN/env" <<EOF
SITE=$SITE
S=$S
ACCESS_IF=$(iface_by_ip "192.168.${S}3.2")
CORE_IF=$(iface_by_ip "192.168.${S}6.2")
N4_IF=$(iface_by_ip "192.168.${S}4.2")
EOF
fi
source "$RUN/env"
log "interfaces: access=$ACCESS_IF core=$CORE_IF n4=$N4_IF"

log "building omec-project/upf at $REF (output in $LOG_DIR/upf-build.log)"
[ -d /local/upf ] || git clone https://github.com/omec-project/upf.git /local/upf
git -C /local/upf fetch -q --all --tags || true
git -C /local/upf checkout -q "$REF"
if ! docker image inspect "upf-bess:$(cat /local/upf/VERSION)" >/dev/null 2>&1; then
	(cd /local/upf && make docker-build) >"$LOG_DIR/upf-build.log" 2>&1 || {
		log "image build failed, see $LOG_DIR/upf-build.log"
		exit 1
	}
fi

log "UPF configuration"
N4_IP=192.168.${S}4.2
rm -rf "$RUN/conf"
cp -r /local/upf/conf "$RUN/conf"
python3 - "$RUN/conf/upf.jsonc" "$ACCESS_IF" "$CORE_IF" "$N4_IP" <<'EOF'
import json, sys
path, access, core, n4 = sys.argv[1:]
c = json.loads("\n".join(l for l in open(path) if not l.lstrip().startswith("//")))
c.update({"mode": "af_packet", "access": {"ifname": access}, "core": {"ifname": core},
          "workers": 1, "enable_hbTimer": False, "n4_addr": n4})
cp = c.setdefault("cpiface", {})
cp.update({"peers": [], "hostname": n4, "enable_ue_ip_alloc": False, "http_port": "8080"})
cp.setdefault("dnn", "internet")
json.dump(c, open(path, "w"), indent=2)
EOF

log "FRR configuration for U17 (role $ROLE)"
case $ROLE in
primary) RV=$ROLE_PRIMARY ;; backup) RV=$ROLE_BACKUP ;; takeover) RV=$ROLE_TAKEOVER ;;
*) echo "role must be primary, backup or takeover" >&2; exit 1 ;;
esac
mkdir -p /etc/frr/u17 /var/run/frr/u17
cat >/etc/frr/u17/frr.conf <<EOF
frr defaults traditional
hostname $SITE-u17
log file /var/log/frr/u17.log informational
!
ip prefix-list U17-N3 seq 5 permit $U17_N3/32
ip prefix-list U17-N6 seq 5 permit $UE_POOL
!
route-map TO-PE-N3 permit 10
 match ip address prefix-list U17-N3
 set large-community 65000:1:$RV $UNIT_TAG
!
route-map TO-PE-N6 permit 10
 match ip address prefix-list U17-N6
 set large-community 65000:1:$RV $UNIT_TAG
!
router bgp 65100
 bgp router-id 192.168.${S}3.2
 no bgp ebgp-requires-policy
 no bgp network import-check
 bgp route-map delay-timer 0
 neighbor 192.168.${S}3.1 remote-as 65000
 neighbor 192.168.${S}3.1 advertisement-interval 0
 neighbor 192.168.${S}6.1 remote-as 65000
 neighbor 192.168.${S}6.1 advertisement-interval 0
 !
 address-family ipv4 unicast
  network $U17_N3/32
  network $UE_POOL
  neighbor 192.168.${S}3.1 send-community all
  neighbor 192.168.${S}3.1 route-map TO-PE-N3 out
  neighbor 192.168.${S}6.1 send-community all
  neighbor 192.168.${S}6.1 route-map TO-PE-N6 out
 exit-address-family
!
EOF
mkdir -p /var/log/frr
chown -R frr:frr /etc/frr/u17 /var/run/frr/u17 /var/log/frr
echo "$ROLE" >"$RUN/role"

bash "$REPO/scripts/run-upf.sh" start
mark_done
