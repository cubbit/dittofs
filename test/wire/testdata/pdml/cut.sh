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

# A capture: its header, then for each frame a stamp, the length kept, the length sent and the frame.
FILE_HEADER, STAMP, LENGTHS = 24, 8, "<II"
RECORD_HEADER = STAMP + struct.calcsize(LENGTHS)
# A frame: the Ethernet header, which ends in the length or type, and the IP and TCP headers.
ETHERNET, IP, IP_LENGTH, TCP_OFFSET, TCP_FLAGS, FIN_ACK = 14, 20, 2, 12, 13, 0x11
WORD, OFFSET_SHIFT = 4, 4  # TCP's data offset: the high four bits of its byte, in words of four bytes
DIRECT_TCP = ">I"  # what stands before an SMB2 message: its length
SESSION_ID, SESSION_ID_SIZE = 40, 8  # in the SMB2 header
MALFORMED = 80  # bytes: the SMB2 header and the start of a CREATE's reply
# An encrypted message's header: these, the signature and the nonce, then ENCRYPTED and the session.
SIGNATURE_SIZE, NONCE_SIZE = 16, 16
PROTOCOL_ID, SIGNATURE_AND_NONCE, ENCRYPTED = b"\xfdSMB", bytes(range(1, SIGNATURE_SIZE + NONCE_SIZE + 1)), 1
OPEN = 14  # the open's request in the capture, from 0; its reply is the frame after

data = open(sys.argv[1], "rb").read()
frames, at = [], FILE_HEADER
while at < len(data):
    size, _ = struct.unpack_from(LENGTHS, data, at + STAMP)
    frame = at + RECORD_HEADER
    frames.append((data[at:at + STAMP], data[frame:frame + size]))
    at = frame + size

request, (when, reply) = frames[OPEN], frames[OPEN + 1]
payload = ETHERNET + IP + WORD * (reply[ETHERNET + IP + TCP_OFFSET] >> OFFSET_SHIFT)


def answer(name, message, flags=None):
    """request, then a reply frame holding message, as one capture."""
    head = bytearray(reply[:payload])
    body = struct.pack(DIRECT_TCP, len(message)) + message if message else b""
    struct.pack_into(">H", head, ETHERNET + IP_LENGTH, payload - ETHERNET + len(body))
    if flags:
        head[ETHERNET + IP + TCP_FLAGS] = flags
    with open(f"{sys.argv[2]}/{name}.pcap", "wb") as out:
        out.write(data[:FILE_HEADER])
        for stamp, frame in (request, (when, bytes(head) + body)):
            out.write(stamp + struct.pack(LENGTHS, len(frame), len(frame)) + frame)


message = reply[payload + struct.calcsize(DIRECT_TCP):]
answer("closed", b"", FIN_ACK)
answer("malformed", message[:MALFORMED])
session = message[SESSION_ID:SESSION_ID + SESSION_ID_SIZE]
transform = PROTOCOL_ID + SIGNATURE_AND_NONCE + struct.pack("<IHH", len(message), 0, ENCRYPTED) + session
answer("encrypted", transform + message[::-1])
PY
for made in closed malformed encrypted; do
	print "$tmp/$made.pcap" 'smb2 || tcp.flags.fin == 1' $made
done
