#!/usr/bin/env bash
# setup-gnb.sh: the gNB side. GTP-U endpoint 10.31.0.2 on the link to agg-pe
# (VRF N3); U17's N3 address is reached through the transport.
source /local/repository/scripts/common.sh
exec > >(tee -a "$LOG_DIR/setup.log") 2>&1

install_base
IF=$(iface_by_ip "$GNB_IP")
ip route replace "$U17_N3/32" via "$GNB_LINK_PE" dev "$IF"
sysctl -qw net.ipv4.conf.all.rp_filter=0 "net.ipv4.conf.$IF.rp_filter=0"
log "gNB: $GNB_IP on $IF, U17 N3 $U17_N3 via agg-pe"
mark_done
