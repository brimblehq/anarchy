#!/usr/bin/env python3
"""Prove source identity survives worker+gateway NAT in disposable namespaces.

The namespace link represents the tunnel transport. This test deliberately does
not claim Cilium interception, WireGuard encryption or provider-IP failover.
All routes, forwarding and nftables rules live inside the created namespaces.
"""
import argparse
import json
import os
import shutil
import subprocess
import sys
import time
import uuid


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--nat-only", action="store_true", help="only prove NAT/source identity; omit unsupported nft ct filter expressions (NOT production firewall acceptance)")
    args = parser.parse_args()
    if os.geteuid() != 0:
        raise SystemExit("run as root on Linux; only temporary namespaces are changed")
    for command in ("ip", "nft", "sysctl", "python3"):
        if not shutil.which(command):
            raise SystemExit(f"missing prerequisite: {command}")
    prefix = "be" + uuid.uuid4().hex[:8]
    worker, gateway, outside = (prefix + suffix for suffix in ("w", "g", "o"))
    created = []
    server = None

    def run(*args, namespace=None, input_text=None, check=True):
        command = (["ip", "netns", "exec", namespace] if namespace else []) + list(args)
        return subprocess.run(command, input=input_text, text=True, capture_output=True, check=check, timeout=15)

    def link(left, left_if, left_ip, right, right_if, right_ip):
        # Create the link inside an owned namespace; no host interface is added.
        run("ip", "link", "add", left_if, "type", "veth", "peer", "name", right_if, namespace=left)
        run("ip", "link", "set", right_if, "netns", right, namespace=left)
        for namespace, interface, address in ((left, left_if, left_ip), (right, right_if, right_ip)):
            run("ip", "addr", "add", address, "dev", interface, namespace=namespace)
            run("ip", "link", "set", interface, "up", namespace=namespace)

    client = """import socket,sys
s=socket.socket();s.settimeout(2);s.bind((sys.argv[1],0));s.connect(('203.0.113.1',19090))
s.sendall(b'GET / HTTP/1.0\\r\\nHost: echo.test\\r\\n\\r\\n')
data=b''
while True:
 chunk=s.recv(4096)
 if not chunk:break
 data+=chunk
print(data.split(b'\\r\\n\\r\\n',1)[1].decode())
"""
    try:
        for namespace in (worker, gateway, outside):
            run("ip", "netns", "add", namespace)
            created.append(namespace)
            run("ip", "link", "set", "lo", "up", namespace=namespace)
        link(worker, "wt", "100.127.0.2/30", gateway, "gt", "100.127.0.1/30")
        link(gateway, "wan", "203.0.113.20/24", outside, "ext", "203.0.113.1/24")
        run("ip", "addr", "add", "203.0.113.30/32", "dev", "wan", namespace=gateway)
        run("ip", "route", "add", "default", "via", "100.127.0.1", namespace=worker)
        run("ip", "route", "add", "10.250.1.0/24", "via", "100.127.0.2", namespace=gateway)
        run("sysctl", "-qw", "net.ipv4.ip_forward=1", namespace=gateway)
        for address in ("10.42.0.7/32", "10.42.0.8/32", "10.42.0.9/32", "10.250.1.10/32", "10.250.1.11/32"):
            run("ip", "addr", "add", address, "dev", "lo", namespace=worker)
        run("nft", "-f", "-", namespace=worker, input_text="""table ip brimble_test_worker {
chain nat_out { type nat hook postrouting priority srcnat; policy accept;
 oifname "wt" ip saddr 10.42.0.7 snat to 10.250.1.10
 oifname "wt" ip saddr 10.42.0.8 snat to 10.250.1.11
}
}
""")
        run("nft", "-f", "-", namespace=gateway, input_text="""table ip brimble_test_gateway {
set authorised { type ipv4_addr; elements = { 10.250.1.10, 10.250.1.11 }; }
chain forward { type filter hook forward priority filter; policy drop;
 CT_INVALID
 iifname "gt" oifname "wan" ip saddr @authorised accept
 iifname "wan" oifname "gt" RETURN_MATCH accept
}
chain nat_out { type nat hook postrouting priority srcnat; policy accept;
 oifname "wan" ip saddr 10.250.1.10 snat to 203.0.113.30
 oifname "wan" ip saddr 10.250.1.11 snat to 203.0.113.20
}
}
""".replace("CT_INVALID", "" if args.nat_only else "ct state invalid drop").replace("RETURN_MATCH", "ip daddr @authorised" if args.nat_only else "ct state established,related"))
        echo = """from http.server import BaseHTTPRequestHandler,HTTPServer
import json
class Echo(BaseHTTPRequestHandler):
 def do_GET(self):
  data=json.dumps({'source':self.client_address[0]}).encode()
  self.send_response(200);self.end_headers();self.wfile.write(data)
 def log_message(self,*args):pass
HTTPServer(('0.0.0.0',19090),Echo).serve_forever()
"""
        server = subprocess.Popen(["ip", "netns", "exec", outside, "python3", "-u", "-c", echo], stdout=subprocess.DEVNULL, stderr=subprocess.PIPE)
        observed = {}
        for source, expected in (("10.42.0.7", "203.0.113.30"), ("10.42.0.8", "203.0.113.20")):
            response = None
            for _ in range(20):
                response = run("python3", "-c", client, source, namespace=worker, check=False)
                if response.returncode == 0:
                    break
                time.sleep(0.05)
            if response.returncode:
                raise RuntimeError("source observation failed: " + response.stderr)
            actual = json.loads(response.stdout)["source"]
            if actual != expected:
                raise AssertionError(f"{source} escaped through {actual}, expected {expected}")
            observed[source] = actual
        if run("python3", "-c", client, "10.42.0.9", namespace=worker, check=False).returncode == 0:
            raise AssertionError("unclassified application bypassed gateway authorisation")
        run("nft", "delete", "element", "ip", "brimble_test_gateway", "authorised", "{ 10.250.1.10 }", namespace=gateway)
        if run("python3", "-c", client, "10.42.0.7", namespace=worker, check=False).returncode == 0:
            raise AssertionError("withdrawn dedicated application fell back to another source IP")
        print(json.dumps({"passed": True, "observed": observed, "unclassifiedBlocked": True,
                          "withdrawnBlocked": True, "transport": "isolated veth", "statefulFilterTested": not args.nat_only,
                          "ciliumTested": False, "wireguardTested": False}))
    except subprocess.CalledProcessError as error:
        raise SystemExit("isolated networking prerequisite/rule failed: " + error.stderr.strip()) from error
    finally:
        if server is not None:
            server.terminate()
            try:
                server.wait(timeout=3)
            except subprocess.TimeoutExpired:
                server.kill(); server.wait(timeout=3)
            server.stderr.close()
        for namespace in reversed(created):
            run("ip", "netns", "delete", namespace, check=False)


if __name__ == "__main__":
    main()
