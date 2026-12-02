#!/usr/bin/env python3
"""UDP echo server for the DN side: sends every datagram back to its sender."""
import argparse
import socket

ap = argparse.ArgumentParser()
ap.add_argument("--bind", default="10.107.0.1")
ap.add_argument("--port", type=int, default=9000)
a = ap.parse_args()

s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
s.bind((a.bind, a.port))
while True:
    data, peer = s.recvfrom(65535)
    s.sendto(data, peer)
