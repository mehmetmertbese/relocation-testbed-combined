#!/usr/bin/env bash
# setup-dn.sh: the data network host behind dn-pe (VRF N6), with a UDP echo
# on 10.60.0.2:9000 for probe.py. The UE pool is reached through the transport.
source /local/repository/scripts/common.sh
exec > >(tee -a "$LOG_DIR/setup.log") 2>&1

install_base
IF=$(iface_by_ip "$DN_IP")
ip route replace "$UE_POOL" via "$DN_LINK_PE" dev "$IF"
sysctl -qw net.ipv4.conf.all.rp_filter=0 "net.ipv4.conf.$IF.rp_filter=0"

cat >/etc/systemd/system/dn-echo.service <<EOF
[Unit]
Description=UDP echo on the DN address (for probe.py)
After=network-online.target

[Service]
ExecStart=/usr/bin/python3 $REPO/scripts/dn_echo.py --bind $DN_IP --port 9000
Restart=always

[Install]
WantedBy=multi-user.target
EOF
systemctl daemon-reload
systemctl enable --now dn-echo
log "DN: $DN_IP on $IF, echo on :9000, UE pool via dn-pe"
mark_done
