#!/usr/bin/env bash
# Cuts this directory's pieces out of Samba's captures in test/pcap-corpus/smb, as tshark prints
# them, each compressed. Run it after a change to those captures, or for a new piece. It needs
# tshark and python3. To read a piece: gzip -dc open.pdml.gz.
set -euo pipefail
cd "$(dirname "$0")"
corpus=../../../pcap-corpus/smb
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

# print FILE FILTER PIECE: the TCP and SMB parts of the frames FILTER keeps. tshark reads its
# standard input, since Ubuntu's AppArmor profile limits the files it may open.
print() {
	TZ=UTC tshark -r - -Y "$2" -T pdml -J "tcp smb smb2" <"$1" |
		sed -e 's/ time="[^"]*" capture_file="[^"]*"//' | gzip -9n >"$3.pdml.gz"
}

print $corpus/session/reference.pcap 'frame.number in {3,4,73,74}' session
print $corpus/session/reference.pcap 'frame.number in {93..96}' smb1
print $corpus/io/reference.pcap 'frame.number in {15..28}' open
print $corpus/io/reference.pcap 'frame.number in {51,52,65,66}' creates
print $corpus/durable/reference.pcap 'frame.number in {79,80}' contexts
print $corpus/io/reference.pcap 'frame.number in {390,391}' chain
print $corpus/lease/reference.pcap 'frame.number in {81..92}' lease
print $corpus/lock/reference.pcap 'frame.number in {298..301}' cancel
print $corpus/info/reference.pcap 'frame.number in {59..62}' listing
print $corpus/info/reference.pcap 'frame.number in {205..208}' volume
print $corpus/sd/reference.pcap 'frame.number in {33,34}' descriptor

# What no capture holds, made of the frames of an open and its reply: the server closes in place of
# replying; the reply ends early; the reply is encrypted, with no key to read it.
python3 - "$corpus/io/reference.pcap" "$tmp" <<'PY'
import struct, sys

data = open(sys.argv[1], "rb").read()
frames, at = [], 24
while at < len(data):
    size = struct.unpack("<I", data[at + 8:at + 12])[0]
    frames.append((data[at:at + 8], data[at + 16:at + 16 + size]))
    at += 16 + size

ETHERNET, IP, TCP_FLAGS, FIN_ACK = 14, 20, 13, 0x11
request, (when, reply) = frames[14], frames[15]
payload = ETHERNET + IP + 4 * (reply[ETHERNET + IP + 12] >> 4)


def answer(name, message, flags=None):
    """request, then a reply frame holding message, as one capture."""
    head = bytearray(reply[:payload])
    body = struct.pack(">I", len(message)) + message if message else b""
    head[ETHERNET + 2:ETHERNET + 4] = struct.pack(">H", payload - ETHERNET + len(body))
    if flags:
        head[ETHERNET + IP + TCP_FLAGS] = flags
    with open(f"{sys.argv[2]}/{name}.pcap", "wb") as out:
        out.write(data[:24])
        for stamp, frame in (request, (when, bytes(head) + body)):
            out.write(stamp + struct.pack("<II", len(frame), len(frame)) + frame)


message = reply[payload + 4:]
answer("closed", b"", FIN_ACK)
answer("malformed", message[:80])
session = message[40:48]
answer("encrypted", b"\xfdSMB" + bytes(range(1, 33)) + struct.pack("<IHH", len(message), 0, 1) + session + message[::-1])
PY
for made in closed malformed encrypted; do
	print "$tmp/$made.pcap" 'smb2 || tcp.flags.fin == 1' $made
done
