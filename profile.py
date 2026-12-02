"""U17 relocation testbed: SR-MPLS L3VPN transport, two UPF sites and a PFCP proxy.

Ten nodes:

* Transport (AS 65000, FRR): `core-p` (P router and VPNv4 route reflector),
  `agg-pe` (gNB side, VRF N3), `edge-dc-pe` and `central-dc-pe` (VRFs N3, N6, N4),
  `dn-pe` (data network side, VRF N6). IS-IS L2 with SR-MPLS.
* `edge-site`, `central-site`: unit U17, i.e. BESS-UPF (af_packet) plus an FRR
  instance (AS 65100) that announces U17's N3 address 10.30.17.1 and UE pool
  10.100.17.0/28 with a role community. LOCAL_PREF follows the role
  (takeover 300 > primary 200 > backup 100).
* `gnb`: GTP-U endpoint 10.31.0.2. `dn-host`: data network 10.60.0.2 (UDP echo).
* `core`: SMF (pfcpsim) and the PFCP proxy, attached to central-dc-pe (VRF N4).

Instructions:
Setup runs at boot. The site nodes build the BESS images (20 to 40 minutes).
Follow it with `tail -f /local/logs/setup.log`; `/local/setup.done` appears on
each node when it has finished. Then:

    # core
    sudo /local/repository/scripts/sessions.sh create 4
    # gnb
    sudo /local/repository/scripts/probe.py
    # any PE
    sudo /local/repository/scripts/show-u17.sh --watch
    # central-site: move the transport to central
    sudo /local/repository/scripts/set-role.sh takeover

See README.md in the repository for the address plan and the test procedure.
"""

import geni.portal as portal
import geni.rspec.pg as pg

UBUNTU22 = "urn:publicid:IDN+emulab.net+image+emulab-ops//UBUNTU22-64-STD"

pc = portal.Context()
# Hardware. Precedence per node: pinNodes > per-node override > role type > default.
NODE_ROLES = [  # (node, role)
    ("core-p", "router"), ("agg-pe", "router"), ("edge-dc-pe", "router"),
    ("central-dc-pe", "router"), ("dn-pe", "router"),
    ("edge-site", "site"), ("central-site", "site"),
    ("gnb", "gnb"), ("dn-host", "dnhost"), ("core", "core"),
]
pc.defineParameterGroup("hw", "Node types")
pc.defineParameter("hwtype", "Default (empty for any)", portal.ParameterType.NODETYPE, "", groupId="hw",
                   longDescription="Used for every node whose role type below is left empty.")
pc.defineParameter("gnbHwtype", "gNB", portal.ParameterType.NODETYPE, "", groupId="hw")
pc.defineParameter("routerHwtype", "Routers (core-p and the four PEs)", portal.ParameterType.NODETYPE, "",
                   groupId="hw")
pc.defineParameter("siteHwtype", "UPF sites (edge-site, central-site)", portal.ParameterType.NODETYPE, "",
                   groupId="hw",
                   longDescription="Pick a type with a DPDK-capable NIC if you plan DPDK mode "
                   "(the profile itself runs BESS in af_packet mode, which works on any NIC).")
pc.defineParameter("coreHwtype", "Core (SMF and PFCP proxy)", portal.ParameterType.NODETYPE, "", groupId="hw")
pc.defineParameter("dnhostHwtype", "DN host", portal.ParameterType.NODETYPE, "", groupId="hw")
ROLE_PARAM = {"router": "routerHwtype", "site": "siteHwtype", "gnb": "gnbHwtype",
              "dnhost": "dnhostHwtype", "core": "coreHwtype"}

def override_param(node):
    return "hw_" + node.replace("-", "_")

pc.defineParameterGroup("hwnode", "Per-node type overrides")
for node, role in NODE_ROLES:
    if role in ("router", "site"):  # roles with more than one node
        pc.defineParameter(override_param(node), node, portal.ParameterType.NODETYPE, "",
                           groupId="hwnode", advanced=True,
                           longDescription="Overrides the %s type for %s only." % (role, node))
pc.defineParameter("pinNodes", "Pin roles to specific machines (optional)", portal.ParameterType.STRING, "",
                   longDescription="Comma-separated node=machine pairs, e.g. "
                   "'edge-site=pc705,central-site=pc706,core=pc710'. The machine name is the "
                   "cluster's node name (component ID). Unlisted nodes are chosen by CloudLab.")
pc.defineParameter("image", "Disk image", portal.ParameterType.IMAGE, UBUNTU22, advanced=True)
pc.defineParameter("upfRef", "omec-project/upf git ref", portal.ParameterType.STRING, "main")
pc.defineParameter("autoStart", "Build and start everything at boot", portal.ParameterType.BOOLEAN, True)
pc.defineParameter("multiplex", "Carry all links as VLANs over one port per node",
                   portal.ParameterType.BOOLEAN, True, advanced=True)
params = pc.bindParameters()

request = pc.makeRequestRSpec()

M31 = "255.255.255.254"
M30 = "255.255.255.252"

# name: [(node, ip, mask)]   (see scripts/common.sh for the plan)
LINKS = {
    # core links 10.0.XY.0/31 between routers X < Y: X gets .1, Y gets .0
    # The edge DC hangs off agg-pe (one hop from the gNB side); central and dn via core-p.
    "core-agg":     [("core-p", "10.0.12.1", M31), ("agg-pe", "10.0.12.0", M31)],
    "agg-edge":     [("agg-pe", "10.0.23.1", M31), ("edge-dc-pe", "10.0.23.0", M31)],
    "core-central": [("core-p", "10.0.14.1", M31), ("central-dc-pe", "10.0.14.0", M31)],
    "core-dn":      [("core-p", "10.0.15.1", M31), ("dn-pe", "10.0.15.0", M31)],
    # access links
    "gnb":          [("agg-pe", "10.31.0.1", M30), ("gnb", "10.31.0.2", M30)],
    "dn":           [("dn-pe", "10.60.0.1", M30), ("dn-host", "10.60.0.2", M30)],
    "smf":          [("central-dc-pe", "10.40.0.1", M30), ("core", "10.40.0.2", M30)],
    # site links 192.168.SV.0/30: S = 1 edge, 2 central; V = 3 N3, 6 N6, 4 N4
    "edge-n3":      [("edge-dc-pe", "192.168.13.1", M30), ("edge-site", "192.168.13.2", M30)],
    "edge-n6":      [("edge-dc-pe", "192.168.16.1", M30), ("edge-site", "192.168.16.2", M30)],
    "edge-n4":      [("edge-dc-pe", "192.168.14.1", M30), ("edge-site", "192.168.14.2", M30)],
    "central-n3":   [("central-dc-pe", "192.168.23.1", M30), ("central-site", "192.168.23.2", M30)],
    "central-n6":   [("central-dc-pe", "192.168.26.1", M30), ("central-site", "192.168.26.2", M30)],
    "central-n4":   [("central-dc-pe", "192.168.24.1", M30), ("central-site", "192.168.24.2", M30)],
}

S = "sudo bash /local/repository/scripts/"
COMMANDS = {
    "core-p": S + "setup-router.sh core-p",
    "agg-pe": S + "setup-router.sh agg-pe",
    "edge-dc-pe": S + "setup-router.sh edge-dc-pe",
    "central-dc-pe": S + "setup-router.sh central-dc-pe",
    "dn-pe": S + "setup-router.sh dn-pe",
    "edge-site": S + "setup-site.sh edge %s primary" % params.upfRef,
    "central-site": S + "setup-site.sh central %s backup" % params.upfRef,
    "gnb": S + "setup-gnb.sh",
    "dn-host": S + "setup-dn.sh",
    "core": S + "setup-core.sh",
}

pins = {}
for item in [x.strip() for x in params.pinNodes.split(",") if x.strip()]:
    if "=" not in item:
        pc.reportError(portal.ParameterError("pinNodes: '%s' is not node=machine" % item, ["pinNodes"]))
        continue
    node_name, machine = [x.strip() for x in item.split("=", 1)]
    if node_name not in COMMANDS:
        pc.reportError(portal.ParameterError(
            "pinNodes: unknown node '%s' (nodes: %s)" % (node_name, ", ".join(sorted(COMMANDS))), ["pinNodes"]))
        continue
    if machine in pins.values():
        pc.reportError(portal.ParameterError("pinNodes: machine '%s' is used twice" % machine, ["pinNodes"]))
        continue
    pins[node_name] = machine
pc.verifyParameters()

nodes = {}
for name, cmd in COMMANDS.items():
    n = request.RawPC(name)
    n.disk_image = params.image
    role = dict(NODE_ROLES)[name]
    hw = (getattr(params, override_param(name), "") if role in ("router", "site") else "") \
        or getattr(params, ROLE_PARAM[role]) or params.hwtype
    if name in pins:
        n.component_id = pins[name]   # a pinned machine fixes the hardware type
    elif hw:
        n.hardware_type = hw
    if not params.autoStart:
        cmd = "echo autoStart off: run %s by hand" % cmd.replace("sudo bash ", "")
    n.addService(pg.Execute(shell="bash", command=cmd))
    nodes[name] = n

for link_name, members in LINKS.items():
    link = request.Link(link_name)
    if params.multiplex:
        link.link_multiplexing = True
        link.vlan_tagging = True
        link.best_effort = True
    for node_name, ip, mask in members:
        iface = nodes[node_name].addInterface("if-" + link_name)
        iface.addAddress(pg.IPv4Address(ip, mask))
        link.addInterface(iface)

pc.printRequestRSpec(request)
