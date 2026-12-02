#!/usr/bin/env python3
"""GTP-U probe for one U17 session.

Run on the gNB node. Sends GTP-U packets with the session's uplink TEID to
10.30.17.1, carrying UDP from the UE (port 81) to the DN echo server
(10.60.0.2:9000). The echo comes back through whichever site the transport
currently prefers, as downlink GTP-U. The TEID and UE IP come from the proxy's
session journal on the core node (over CloudLab's control network), so
nothing needs to be typed in.

Which site served a packet is not visible here (both sites use the same N3
address, by design): watch show-u17.sh on a PE or the BESS GUIs for that.

    sudo ./probe.py                  # session 0, 100 packets/s, until Ctrl-C
    sudo ./probe.py --pps 1000 --duration 30 --session 2
"""
import argparse
import json
import socket
import struct
import threading
import time
import urllib.request

GTP_PORT = 2152
MAGIC = b"U17P"
IP_PKTINFO = 8  # Linux


def load_env(path):
    env = {}
    with open(path) as f:
        for line in f:
            if "=" in line:
                k, v = line.strip().split("=", 1)
                env[k] = v
    return env


def ip_checksum(b):
    if len(b) % 2:
        b += b"\0"
    s = sum(struct.unpack("!%dH" % (len(b) // 2), b))
    while s >> 16:
        s = (s & 0xFFFF) + (s >> 16)
    return ~s & 0xFFFF


def ipv4_udp(src, dst, sport, dport, payload, ident):
    udp = struct.pack("!HHHH", sport, dport, 8 + len(payload), 0) + payload  # UDP checksum 0 is valid for IPv4
    hdr = struct.pack("!BBHHHBBH4s4s", 0x45, 0, 20 + len(udp), ident & 0xFFFF, 0, 64, 17, 0,
                      socket.inet_aton(src), socket.inet_aton(dst))
    hdr = hdr[:10] + struct.pack("!H", ip_checksum(hdr)) + hdr[12:]
    return hdr + udp


def gtpu(teid, inner):
    return struct.pack("!BBHI", 0x30, 0xFF, len(inner), teid) + inner


def parse_gtpu(data):
    """Return the inner UDP payload of a G-PDU, or None."""
    if len(data) < 8 or data[1] != 0xFF:
        return None
    flags = data[0]
    off = 8
    if flags & 0x07:
        off = 12
        nxt = data[11] if flags & 0x04 else 0
        while nxt:
            ln = data[off] * 4
            if ln == 0:
                return None
            nxt = data[off + ln - 1]
            off += ln
    inner = data[off:]
    if len(inner) < 28 or inner[0] >> 4 != 4 or inner[9] != 17:
        return None
    ihl = (inner[0] & 0x0F) * 4
    return inner[ihl + 8:]


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    fq = socket.getfqdn()
    core = "core." + fq.split(".", 1)[1] if "." in fq else "core"
    ap.add_argument("--proxy", default="http://%s:8081" % core, help="proxy status API")
    ap.add_argument("--session", type=int, default=0, help="index into /v1/sessions")
    ap.add_argument("--pps", type=float, default=100.0)
    ap.add_argument("--duration", type=float, default=0, help="seconds (0 = until Ctrl-C)")
    ap.add_argument("--gnb", default="10.31.0.2")
    ap.add_argument("--n3", default="10.30.17.1")
    ap.add_argument("--dn", default="10.60.0.2")
    ap.add_argument("--dn-port", type=int, default=9000)
    ap.add_argument("--ue-port", type=int, default=81, help="UE source port (any port works with the default app filter)")
    a = ap.parse_args()

    sessions = json.load(urllib.request.urlopen(a.proxy + "/v1/sessions", timeout=3))
    if not sessions:
        raise SystemExit("the proxy has no sessions; run sessions.sh create 1 first")
    s = sessions[a.session]
    pdrs = s["rules"]["pdrs"]
    ul = next(p for p in pdrs if p.get("source") == "access")
    # The uplink PDR may match on the TEID alone (pfcpsim does this); the UE IP
    # is then only in the downlink PDR.
    ue = ul.get("ue_ip") or next((p["ue_ip"] for p in pdrs if p.get("ue_ip")), None)
    teid = ul["teid"]
    if not ue:
        raise SystemExit("no UE IP in any PDR of this session")
    dl = [f for f in s["rules"]["fars"] if f.get("destination") == "access"]
    print("session %s on %s: UL TEID %#x -> %s, UE %s, DL TEID %s" % (
        s["proxy_seid"], ",".join(l["upf"] + "/" + l["state"] for l in s["legs"]), teid,
        ul.get("teid_addr"), ue, hex(dl[0]["ohc_teid"]) if dl and dl[0].get("ohc_teid") else "none yet"))

    link = {}  # interface name -> label; one N3 link on the gNB

    sock = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
    sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    sock.setsockopt(socket.IPPROTO_IP, IP_PKTINFO, 1)
    sock.bind((a.gnb, GTP_PORT))
    sock.settimeout(0.2)

    lock = threading.Lock()
    sent_at = {}
    got = {}  # seq -> (link, rtt)
    stop = threading.Event()

    def sender():
        seq, interval = 0, 1.0 / a.pps
        nxt = time.monotonic()
        while not stop.is_set():
            now = time.monotonic()
            payload = MAGIC + struct.pack("!Id", seq, now)
            pkt = gtpu(teid, ipv4_udp(ue, a.dn, a.ue_port, a.dn_port, payload, seq))
            with lock:
                sent_at[seq] = now
            sock.sendto(pkt, (a.n3, GTP_PORT))
            seq += 1
            nxt += interval
            delay = nxt - time.monotonic()
            if delay > 0:
                time.sleep(delay)

    th = threading.Thread(target=sender, daemon=True)
    start = time.monotonic()
    th.start()
    last_print, last_n = start, {"sent": 0, "recv": 0}
    try:
        while True:
            now = time.monotonic()
            if a.duration and now - start >= a.duration:
                break
            try:
                data, anc, _, _ = sock.recvmsg(65535, socket.CMSG_SPACE(12))
            except socket.timeout:
                data = None
            if data:
                p = parse_gtpu(data)
                if p and p[:4] == MAGIC:
                    seq, t0 = struct.unpack("!Id", p[4:16])
                    where = "?"
                    for lvl, typ, cd in anc:
                        if lvl == socket.IPPROTO_IP and typ == IP_PKTINFO:
                            ifname = socket.if_indextoname(struct.unpack("i", cd[:4])[0])
                            where = link.get(ifname, ifname)
                    with lock:
                        got.setdefault(seq, (where, time.monotonic() - t0))
            if now - last_print >= 1.0:
                with lock:
                    n_sent, n_recv = len(sent_at), len(got)
                    recent = [v for k, v in got.items() if k >= last_n["sent"]]
                by = {}
                for w, _ in recent:
                    by[w] = by.get(w, 0) + 1
                rtts = [r for _, r in recent]
                print("t=%6.1fs sent=%-6d recv=%-6d lost=%-6d this second: %s rtt=%s" % (
                    now - start, n_sent, n_recv, n_sent - n_recv,
                    " ".join("%s=%d" % kv for kv in sorted(by.items())) or "none",
                    "%.2fms" % (1000 * sum(rtts) / len(rtts)) if rtts else "-"))
                last_print, last_n = now, {"sent": n_sent, "recv": n_recv}
    except KeyboardInterrupt:
        pass
    stop.set()
    th.join()
    time.sleep(0.5)  # late replies
    try:
        while True:
            data, anc, _, _ = sock.recvmsg(65535, socket.CMSG_SPACE(12))
            p = parse_gtpu(data)
            if p and p[:4] == MAGIC:
                seq, t0 = struct.unpack("!Id", p[4:16])
                got.setdefault(seq, ("late", 0.0))
    except socket.timeout:
        pass

    n = len(sent_at)
    seqs = sorted(got)
    worst, worst_at = 0, None
    prev = -1
    for q in seqs + [n]:
        if q - prev - 1 > worst:
            worst, worst_at = q - prev - 1, prev + 1
        prev = q
    print("\nsent %d, received %d, lost %d (%.2f%%)" % (n, len(got), n - len(got),
                                                        100.0 * (n - len(got)) / max(n, 1)))
    if worst:
        print("longest gap: %d packets = %.1f ms, starting at seq %d" % (worst, 1000.0 * worst / a.pps, worst_at))


if __name__ == "__main__":
    main()
