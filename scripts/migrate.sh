#!/usr/bin/env bash
# migrate.sh: drive a U17 migration through the proxy (run on the core node).
#
#   migrate.sh prepare <upf> [window] [drain_ms]   replay all sessions onto <upf>, then dual-write
#   migrate.sh wait                               block until dual-write (or failure)
#   migrate.sh commit [force]                     after the transport cutover: <upf> becomes active,
#                                                 the old copies are drained and deleted
#   migrate.sh abort                              before commit: remove the copies
#   migrate.sh status
#
# Full sequence, edge -> central:
#   core:          migrate.sh prepare central-site && migrate.sh wait
#   central-site:  set-role.sh takeover            (the transport moves)
#   core:          migrate.sh commit
#   then tidy up the roles: edge-site set-role.sh backup, central-site set-role.sh primary
source /local/repository/scripts/common.sh
API="http://localhost:8081/v1/migrate"

post() { curl -s -X POST -H 'Content-Type: application/json' -d "${2:-{\}}" "$API$1" | jq .; }

case ${1:-status} in
prepare)
	to=${2:?usage: migrate.sh prepare <upf> [window] [drain_ms]}
	post "" "{\"to\": \"$to\", \"window\": ${3:-16}, \"drain_ms\": ${4:-500}}"
	;;
wait)
	while true; do
		ph=$(curl -s "$API" | jq -r .phase)
		case $ph in
		dual-write) curl -s "$API" | jq '{phase, sessions, replayed, replay_seconds, failures}'; exit 0 ;;
		failed | aborted) curl -s "$API" | jq .; exit 1 ;;
		esac
		sleep 0.2
	done
	;;
commit)
	if [ "${2:-}" = force ]; then post /commit '{"force": true}'; else post /commit; fi
	;;
abort) post /abort ;;
status) curl -s "$API" | jq . ;;
*)
	echo "usage: $0 prepare <upf> [window] [drain_ms] | wait | commit [force] | abort | status" >&2
	exit 1
	;;
esac
