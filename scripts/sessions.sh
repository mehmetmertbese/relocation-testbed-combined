#!/usr/bin/env bash
# sessions.sh create <count> [baseID] | modify <count> [baseID] | delete <count> [baseID] | show | reset | raw <args>
#
# Drives pfcpsim, which plays the SMF and talks only to the proxy.
# Run on the core node.
#   UE pool: 10.100.17.0/28 (at most 14 sessions)
#   gNB:     10.31.0.2
#   N3:      10.30.17.1 (pfcpsim puts it in the uplink F-TEID)
# Sessions use pfcpsim's default application filter (ip:any:any:allow:100),
# so any traffic from the UE matches.
source /local/repository/scripts/common.sh

ctl() { docker exec pfcpsim pfcpctl -s localhost:12345 "$@"; }
FLAG=/local/associated

associate() {
	[ -f "$FLAG" ] && return
	ctl service configure --n3-addr "$U17_N3" --remote-peer-addr "$N4_CORE"
	ctl service associate
	touch "$FLAG"
}

case ${1:-} in
create)
	# Like a PDU session setup: Establishment (downlink FAR = DROP, no gNB
	# tunnel yet), then the Modification that adds the gNB's F-TEID and
	# switches the downlink FAR to FORW. Sessions use pfcpsim's default app
	# filter (ip:any:any:allow:100), so all traffic matches.
	associate
	ctl session create --count "${2:-1}" --baseID "${3:-2}" --ue-pool "$UE_POOL" --gnb-addr "$GNB_IP"
	ctl session modify --count "${2:-1}" --baseID "${3:-2}" --ue-pool "$UE_POOL" --gnb-addr "$GNB_IP"
	;;
modify)
	ctl session modify --count "${2:-1}" --baseID "${3:-2}" --ue-pool "$UE_POOL" --gnb-addr "$GNB_IP"
	;;
delete)
	ctl session delete --count "${2:-1}" --baseID "${3:-2}"
	;;
show)
	curl -s "http://$N4_CORE:8081/v1/sessions" |
		jq -r '.[]? | [.proxy_seid, (.legs | map(.upf + ":" + .state) | join(",")),
			"ul-teid=\([.rules.pdrs[] | select(.source == "access") | .teid][0])",
			"ue=\([.rules.pdrs[] | select(.ue_ip != null) | .ue_ip][0])",
			"dl-teid=\([.rules.fars[] | select(.destination == "access") | .ohc_teid][0])"] | @tsv'
	;;
reset)
	# Forget the association, e.g. after the proxy restarted.
	ctl service disassociate || true
	rm -f "$FLAG"
	;;
raw)
	shift
	ctl "$@"
	;;
*)
	echo "usage: $0 create <count> [baseID] | modify <count> [baseID] | delete <count> [baseID] | show | reset | raw <args>" >&2
	exit 1
	;;
esac
