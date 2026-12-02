# relocation-testbed: U17 relocation over SR-MPLS with a PFCP proxy

One CloudLab profile combining the two parts of the work:

- **Transport:** the active site is chosen by BGP role communities over an
  SR-MPLS L3VPN.
- **Control plane:** a PFCP (N4) proxy presents U17 as one logical UPF to the
  SMF.

```
 gnb ── agg-pe ── edge-dc-pe ── edge-site (U17: BESS + FRR)
10.31.0.2  │ (N3)    (N3, N6, N4)
           │
         core-p  (P + VPNv4 RR, 10.255.0.1)
          │    \
          │     central-dc-pe ── central-site (U17: BESS + FRR)
          │     (N3, N6, N4)  └─ core (pfcpsim + pfcp-proxy, 10.40.0.2)
          │
        dn-pe (VRF N6) ── dn-host 10.60.0.2
```

The edge DC hangs off `agg-pe`, one hop from the gNB side. The central DC
and the DN are behind `core-p`, so central is always the longer path, as in
a real edge deployment.

## Address plan

| | Address | Notes |
|---|---|---|
| Loopbacks | 10.255.0.N/32, SID index N (label 16000+N) | 1 core-p, 2 agg-pe, 3 edge-dc-pe, 4 central-dc-pe, 5 dn-pe |
| Core links | 10.0.XY.0/31, X < Y: X .1, Y .0 | core-p–agg-pe 10.0.12, agg-pe–edge-dc-pe 10.0.23, core-p–central-dc-pe 10.0.14, core-p–dn-pe 10.0.15; IS-IS L2, SR-MPLS |
| VRFs | N3 = table/RT 103, N4 = 104, N6 = 106 | RD `<loopback>:<table>` |
| gNB link | 10.31.0.0/30 | agg-pe .1 (VRF N3), gnb .2 = GTP-U endpoint |
| DN link | 10.60.0.0/30 | dn-pe .1 (VRF N6), dn-host .2 (UDP echo :9000) |
| Core link | 10.40.0.0/30 | central-dc-pe .1 (VRF N4), core .2 = proxy N4 |
| Site links | 192.168.SV.0/30, PE .1, site .2 | S = 1 edge, 2 central; V = 3 N3, 6 N6, 4 N4 |
| U17 | N3 10.30.17.1/32, UE pool 10.100.17.0/28 | announced by **both** sites, AS 65100 |
| UPF N4 | edge 192.168.14.2, central 192.168.24.2 | unique per site; reached through VRF N4 |

**Role ladder.** Each site tags its announcements with the large community
`65000:1:<role>` plus `65000:4:17` (the unit tag). The DC-PEs map the role to
LOCAL_PREF: takeover 300, primary 200, backup 100. At boot, edge is primary
and central is backup.

## How a site works

On `edge-site` and `central-site`, the three site links are moved into the
UPF's `pause` network namespace, as upstream `docker_setup.sh` does for
af_packet mode. That namespace holds:

- **BESS-UPF**: `bess`, `bess-pfcp`, `bess-routectl`, and `bess-web` (the GUI on :8000).
- **An FRR instance** (pathspace `u17`, AS 65100). It peers with the DC-PE on
  the N3 and N6 links, announces 10.30.17.1/32 and the UE pool with the
  site's role, and learns the gNB and DN routes. `bess-routectl` copies those
  routes into BESS, so BESS's next hops come from BGP. There are no static
  routes apart from the one to the proxy over N4.

The N3 link carries 10.30.17.1 as its first address, which is the address
pfcpiface uses as N3, and 192.168.S3.2 for the BGP session.

## Deploying

1. Push this directory to a public GitHub repository.
2. In CloudLab, create a profile from it (Experiments → Create Experiment
   Profile → Git Repo).
3. Instantiate. The parameters are:
   - **Node types** (group): **gnbHwtype**, **routerHwtype** (core-p and the
     four PEs), **siteHwtype** (edge-site and central-site, the UPF and later
     DPDK nodes), **coreHwtype** (SMF and proxy) and **dnhostHwtype**. Empty
     means "use **hwtype**", the default type, and an empty hwtype means any
     type.
   - **Per-node type overrides** (advanced group): `hw_core_p`, `hw_agg_pe`,
     `hw_edge_dc_pe`, `hw_central_dc_pe`, `hw_dn_pe`, `hw_edge_site` and
     `hw_central_site` override the router or site type for one node, e.g. a
     bigger machine for central-site only.
     Precedence per node: **pinNodes** > per-node override > role type > hwtype.
   - **pinNodes**: pin roles to specific machines, e.g.
     `edge-site=pc705,central-site=pc706,core=pc710`. A pinned machine fixes
     its own hardware type. Unknown node names, malformed entries and a
     machine used twice are rejected when you instantiate.
   - **upfRef**: the omec-project/upf git ref to build.
   - **autoStart**.
   - **multiplex** (advanced, on by default): every link becomes a VLAN, so
     each node needs only one experiment port.

Watch the setup with `tail -f /local/logs/setup.log`. Each node creates
`/local/setup.done` when it has finished. The sites take 20–40 minutes to
build the BESS images; the other nodes take a few minutes.

## Checks, in order

```
# any router: IS-IS adjacencies, SR labels, VPNv4
sudo vtysh -c "show isis neighbor" -c "show mpls table" -c "show bgp ipv4 vpn summary"
# a DC-PE: which site wins for U17
sudo /local/repository/scripts/show-u17.sh
# a site: containers, namespace routes, BGP
sudo /local/repository/scripts/run-upf.sh status
# core: both UPFs associated with the proxy over VRF N4
curl -s localhost:8081/v1/upfs
```

## Test 1: pass-through over the transport

```
# core
sudo /local/repository/scripts/sessions.sh create 4      # Establishment + Modification (gNB tunnel)
/local/repository/scripts/sessions.sh show               # 4 sessions, edge-site:active, dl-teid set
# gnb
sudo /local/repository/scripts/probe.py --duration 10    # GTP-U through the active site
```

## Test 2: migration with transport cutover

```
# any PE: watch the transport
sudo /local/repository/scripts/show-u17.sh --watch
# gnb: traffic through U17
sudo /local/repository/scripts/probe.py --pps 1000
# core: copy all sessions to central (replay + dual-write)
sudo /local/repository/scripts/migrate.sh prepare central-site
sudo /local/repository/scripts/migrate.sh wait          # shows replay_seconds
# central-site: move the transport
sudo /local/repository/scripts/set-role.sh takeover
# core: make central active, drain and delete the copies on edge
sudo /local/repository/scripts/migrate.sh commit
sudo /local/repository/scripts/migrate.sh status        # drain_seconds
# tidy up the roles (no traffic change)
#   edge-site:    set-role.sh backup
#   central-site: set-role.sh primary
```

`probe.py`'s longest gap is the outage the UE sees. During that time, the
copy on central already holds every session, so the gap should be only the
BGP convergence. `/var/log/u17-roles.log` on central-site has the cutover
timestamp to line it up with.

To go back, run the same steps with `edge-site` as the target. To cancel
before the cutover, run `migrate.sh abort`.

## Viewing the GUIs

From your machine, tunnel through `core`, which can reach both UPFs' N4
addresses over VRF N4:

```
ssh -N -L 8000:192.168.14.2:8000 -L 8001:192.168.24.2:8000 \
       -L 8090:192.168.14.2:8080 -L 8091:192.168.24.2:8080 \
       -L 8081:localhost:8081  <user>@core.<experiment host suffix>
```

| URL | What |
|---|---|
| http://localhost:8000 | BESS GUI, edge-site |
| http://localhost:8001 | BESS GUI, central-site |
| http://localhost:8090/metrics | edge-site pfcpiface metrics |
| http://localhost:8091/metrics | central-site pfcpiface metrics |
| http://localhost:8081/v1/sessions | proxy journal |

## Notes and known limits

- **Not yet run on CloudLab as a whole.** The router configs follow the earlier
  relocation-lab, and the UPF and proxy parts come from relocation-mini, which
  does run. New and untested together: FRR running inside the UPF namespace,
  VRF N4, and the core node. Expect a first round of debugging there.
- **MTU.** Core links carry MPLS labels on 1500-byte VLANs. Small packets (the
  probe, PFCP, BGP) are fine. Full-size packets may need a larger MTU on the
  core links.
- **DPDK mode later.** The sites run BESS in af_packet mode on any NIC.
  For DPDK mode, the site links can't be multiplexed: DPDK takes over the
  whole physical port, so each site link needs its own port on a
  DPDK-capable NIC. That will need a per-link multiplexing option and a
  `upfMode` parameter, which this profile doesn't have yet.
- **Restarting a site:** use `run-upf.sh restart`. **Never** `docker rm pause`:
  the VLAN links are deleted together with the namespace.
- **Restarting the proxy** clears its journal. Afterwards, restart pfcpsim and
  run `sessions.sh reset`, and restart the active site's UPF to remove stale
  sessions.
- **Reusing a pfcpsim baseID** creates duplicate TEIDs and UE IPs. Use a new
  baseID, or delete the sessions first. The pool is a /28, so at most 14
  sessions.

## Files

```
profile.py                CloudLab profile (10 nodes, 13 links)
scripts/common.sh         address plan, install helpers
scripts/setup-router.sh   IS-IS/SR-MPLS, VPNv4, VRFs N3/N4/N6, role → LOCAL_PREF
scripts/setup-site.sh     BESS-UPF build + U17 FRR config (role at boot)
scripts/run-upf.sh        start|stop|restart|status of U17 (namespace, FRR, BESS)
scripts/set-role.sh       takeover|primary|backup on a site (the cutover)
scripts/show-u17.sh       which site the transport prefers (on a PE)
scripts/setup-core.sh     pfcp-proxy (systemd) + pfcpsim
scripts/sessions.sh       pfcpsim wrapper: create|modify|delete|show|reset
scripts/migrate.sh        proxy migration: prepare|wait|commit|abort|status
scripts/setup-gnb.sh      gNB endpoint;  scripts/probe.py: GTP-U probe
scripts/setup-dn.sh       DN host;       scripts/dn_echo.py: UDP echo
pfcp-proxy/               proxy source (milestone 2: migration)
```
