#!/usr/bin/env bash
# show-u17.sh [--watch]: on any PE, which site the transport uses for U17.
source /local/repository/scripts/common.sh

show() {
	for spec in "N3 $U17_N3/32" "N6 $UE_POOL"; do
		set -- $spec
		echo "== VRF $1, $2"
		vtysh -c "show bgp vrf $1 ipv4 unicast $2" 2>/dev/null |
			grep -E "best|from|Local|localpref|Large Community|Paths" || echo "  (VRF $1 not on this router)"
	done
}

if [ "${1:-}" = --watch ]; then
	while true; do clear; date '+%T.%N'; show; sleep 1; done
else
	show
fi
