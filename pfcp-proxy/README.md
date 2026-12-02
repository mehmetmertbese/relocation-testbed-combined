# pfcp-proxy

An N4 (PFCP) proxy that presents **one logical UPF** to the SMF and forwards
sessions to real UPFs behind it, so that sessions can later be moved between
UPFs without the SMF noticing (U17 edge ↔ central relocation).

Built on `github.com/wmnsk/go-pfcp` v0.0.24, the same version
`omec-project/upf` (pfcpiface) uses.

## Status: milestone 2, migration

**Pass-through (milestone 1):**
- **Associations and heartbeats end at the proxy.** The SMF sees one Node ID
  and one Recovery Time Stamp.
- **SEID translation and rewriting.** The proxy rewrites SEIDs, the Node ID
  and the F-SEID. Everything else passes through byte for byte.
- **Per-session journal.** It records the rule set in force and the F-TEIDs
  and UE IPs the UPF chose.
- **Duplicate detection and retransmission.**

**Migration (milestone 2):**
- **`POST /v1/migrate {"to", "window", "drain_ms"}`** replays every session
  from the journal onto the target UPF (CHOOSE replaced by the learned
  F-TEIDs and UE IPs, as in a restoration). Up to `window` replays run in
  parallel. After that, every Modification and Deletion from the SMF goes to
  both copies (phase `dual-write`).
- **SMF requests during replay** for a session still being copied are
  queued, then sent to both copies, so both see them in the same order.
  Sessions created during a migration are replayed as well.
- **Reports from the copy** are absorbed until commit, so the SMF hears only
  from the UPF that carries the traffic.
- **`POST /v1/migrate/commit`**, called after the transport has moved, makes
  the target the active UPF. After `drain_ms`, the old copies are deleted.
  Without `{"force": true}`, commit refuses if any session failed to replay.
- **`POST /v1/migrate/abort`** deletes the copies. It only works before
  commit.
- **`GET /v1/migrate`** shows the phase, counts, failures, `replay_seconds`
  and `drain_seconds`.
- **Usage continuity.** The old UPF's final usage (from its Deletion Response,
  and from reports it sends while draining) is added to the new UPF's next
  usage report for the same URR. A session deleted before that gets a final
  usage report with the carried amount (trigger TERMR). This assumes each
  usage report carries the usage since the previous report.
- **UPF loss.**
  - If the lost UPF's sessions have dual-write copies, the proxy fails over
    to them and the SMF notices nothing.
  - Otherwise, the proxy starts a new Recovery Time Stamp (the SMF sees a UPF
    restart on its next heartbeat, TS 23.527 4.3) and drops all sessions.
- **UP Function Features.** The SMF is shown only the features every UPF
  supports (bitwise AND).

**Tests:** a fake SMF and two fake UPFs over UDP cover:
- pass-through
- replay with explicit F-TEIDs
- a Modification queued during replay
- absorbed reports from the copy
- commit and drain with usage carry-over (applied once)
- abort
- failover to a copy
- loss without a copy
- the feature intersection
- the HTTP API

**Still open:**
- **Duplicate TEIDs on the target.** pfcpiface doesn't mark explicitly
  supplied TEIDs as used, so after a migration it could give a new session a
  TEID a migrated session already holds. The fix is in pfcpiface (or SMF-side
  TEID allocation in the lab).
- **Session Set Deletion** is ignored.
- **Create Traffic Endpoint, MAR, SRR, TSC** are forwarded but not journaled,
  so they don't survive a migration.
- **PFD Management** isn't replayed to a UPF that associates later.
- **One proxy per unit.** Moving several units onto one UPF means one proxy
  each.

## Build

```
go mod tidy          # fetches go-pfcp v0.0.24 and writes go.sum
go build -o pfcp-proxy ./cmd/pfcp-proxy
go test -race ./...
```

Go ≥ 1.24.

## Run

```
./pfcp-proxy -upf edge=192.168.113.2 -upf central=192.168.123.2
```

| Flag | Default | Meaning |
|---|---|---|
| `-upf name=ip[:port]` | required, repeatable | a UPF behind the proxy (port 8805 if omitted) |
| `-active name` | first `-upf` | the UPF that holds new sessions |
| `-node-ip ip` | detected | proxy Node ID and F-SEID address; default is the source IP of the route toward the active UPF |
| `-listen` | `:8805` | N4 socket, used toward both the SMF and the UPFs |
| `-http` | `:8081` | status API (8081 avoids pfcpiface's 8080 on a shared host) |
| `-hb` | `5s` | heartbeat interval toward UPFs |

The proxy tells the SMF and the UPFs apart by source address: packets from a
configured `-upf` address are UPF side, and everything else is SMF side.

### Wiring it in

1. **SMF:** wherever your SMF configuration names the UPF's N4 address or
   Node ID, put the proxy's address instead. The SMF must never talk to a UPF
   directly.
2. **UPFs (pfcpiface):** let the proxy associate. `cpiface.peers: []` is fine
   (the proxy initiates), or list the proxy's IP. Keep `enable_ue_ip_alloc:
   false` if the SMF allocates UE IPs.
3. **Order:** start BESS and pfcpiface, then the proxy, then the SMF. The
   proxy rejects the SMF's association while the active UPF isn't associated,
   just as pfcpiface does while BESS is down.

### Status API

```
curl -s localhost:8081/v1/upfs
curl -s localhost:8081/v1/sessions
```

`/v1/sessions` lists every session: proxy SEID, SMF SEID, legs (UPF, UPF SEID,
state) and the rules in force, with each PDR's TEID (marked `choose` if the UPF
allocated it), UE IP, FAR/QER/URR IDs and each FAR's apply action, destination
and outer header creation. Compare it with `compare_sessions.py`-style tooling
against pfcpiface's `/v1/sessions` export.

## Layout

```
cmd/pfcp-proxy/main.go   flags, node IP detection, status API
proxy/proxy.go           transactions, association/heartbeat, SEID translation, fan-out
proxy/journal.go         rule journal, CHOOSE learning, replay builder, summaries
proxy/ies.go             raw message/IE helpers (rewrite only what must change)
proxy/status.go          /v1/sessions, /v1/upfs
proxy/proxy_test.go      fake SMF + fake UPF end-to-end test over UDP
```
