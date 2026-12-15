import argparse
import hashlib
from pathlib import Path


def digest(path):
    return hashlib.sha256(path.read_bytes().replace(b"\r\n", b"\n")).hexdigest()


def main():
    parser = argparse.ArgumentParser(description="Compare shared protobuf source hashes.")
    parser.add_argument("local", type=Path)
    parser.add_argument("peer", type=Path)
    args = parser.parse_args()
    local_hash = digest(args.local)
    peer_hash = digest(args.peer)
    print(f"{local_hash}  {args.local}")
    print(f"{peer_hash}  {args.peer}")
    if local_hash != peer_hash:
        parser.exit(1, "Protobuf sources differ. Update both companion branches before merging.\n")


if __name__ == "__main__":
    main()
