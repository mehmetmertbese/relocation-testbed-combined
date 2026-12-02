# shellcheck shell=bash disable=SC2034
# Shared addresses and helpers. Source this file; don't run it.
set -euo pipefail

REPO=/local/repository
LOG_DIR=/local/logs
mkdir -p "$LOG_DIR"

# ---------------------------------------------------------------- address plan
# Transport (AS 65000): IS-IS L2 + SR-MPLS, VPNv4 via the route reflector on core-p.
#   loopbacks 10.255.0.N, prefix-SID index N (label 16000+N):
#   1 core-p (P + RR), 2 agg-pe, 3 edge-dc-pe, 4 central-dc-pe, 5 dn-pe
#   core links 10.0.XY.0/31 between routers X < Y (X gets .1, Y gets .0):
#   core-p-agg-pe 10.0.12, agg-pe-edge-dc-pe 10.0.23, core-p-central-dc-pe 10.0.14,
#   core-p-dn-pe 10.0.15. The edge DC is one hop from agg-pe, central two.
# VRFs (RT 65000:<table>): N3 = 103, N4 = 104, N6 = 106
# Sites (AS 65100, FRR inside the UPF namespace), S = 1 edge, 2 central:
#   N3 link 192.168.S3.0/30, N6 link 192.168.S6.0/30, N4 link 192.168.S4.0/30 (PE .1, site .2)
U17_N3=10.30.17.1          # U17's N3 address, announced by both sites
UE_POOL=10.100.17.0/28     # U17's UE pool, announced by both sites
GNB_LINK_PE=10.31.0.1      # agg-pe, VRF N3
GNB_IP=10.31.0.2           # gNB GTP-U endpoint
DN_LINK_PE=10.60.0.1       # dn-pe, VRF N6
DN_IP=10.60.0.2            # DN host (UDP echo on :9000)
CORE_LINK_PE=10.40.0.1     # central-dc-pe, VRF N4
N4_CORE=10.40.0.2          # core node: PFCP proxy (N4) and pfcpsim behind it
N4_EDGE=192.168.14.2       # upf at edge-site
N4_CENTRAL=192.168.24.2    # upf at central-site

# Role ladder: large community 65000:1:<role> -> LOCAL_PREF on the DC-PEs.
ROLE_TAKEOVER=300
ROLE_PRIMARY=200
ROLE_BACKUP=100
UNIT_TAG=65000:4:17        # identifies unit U17

log() { echo "[$(date '+%F %T')] $*"; }

# iface_by_ip IP: name of the interface carrying IP (waits up to 5 minutes).
iface_by_ip() {
	local ip=$1 name i
	for i in $(seq 60); do
		name=$(ip -o -4 addr show | awk -v ip="$ip" '{split($4, a, "/"); if (a[1] == ip) {sub("@.*", "", $2); print $2; exit}}')
		if [ -n "$name" ]; then
			echo "$name"
			return 0
		fi
		sleep 5
	done
	echo "no interface carries $ip" >&2
	return 1
}

apt_prepare() {
	export DEBIAN_FRONTEND=noninteractive
	# At boot, unattended-upgrades often holds the dpkg lock: wait instead of failing.
	echo 'DPkg::Lock::Timeout "1200";' >/etc/apt/apt.conf.d/99lock-timeout
}

install_base() {
	log "installing base packages"
	apt_prepare
	apt-get update -q
	apt-get install -y -q git make curl jq tcpdump python3 iproute2 ethtool socat
}

install_docker() {
	if ! command -v docker >/dev/null; then
		log "installing Docker"
		curl -fsSL https://get.docker.com | sh
	fi
	systemctl enable --now docker
	local user
	user=$(geni-get user_urn 2>/dev/null | awk -F+ '{print $4}') || true
	[ -n "${user:-}" ] && usermod -aG docker "$user" || true
}

# FRR from the FRR project's repository (frr-stable).
install_frr() {
	if command -v vtysh >/dev/null; then
		return
	fi
	log "installing FRR"
	apt_prepare
	curl -fsSL https://deb.frrouting.org/frr/keys.gpg >/usr/share/keyrings/frrouting.gpg
	echo "deb [signed-by=/usr/share/keyrings/frrouting.gpg] https://deb.frrouting.org/frr $(lsb_release -s -c) frr-stable" \
		>/etc/apt/sources.list.d/frr.list
	apt-get update -q
	apt-get install -y -q frr frr-pythontools
}

mark_done() {
	touch /local/setup.done
	log "setup finished"
}
