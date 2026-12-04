#!/usr/bin/env python3
"""Normalize a tshark PDML capture into a canonical structural skeleton.

The skeleton is the *shape* of a protocol exchange — which fields and options
appear on the wire, in which nesting — with all volatile / payload-dependent
values stripped. Diffing two skeletons surfaces STRUCTURAL divergence (a field
DittoFS omits or adds versus a reference server) while ignoring legitimate
byte-level differences (timestamps, sequence numbers, nonces, session IDs,
encrypted blobs, addresses).

This is the oracle behind the AD pcap corpus (#1237): the reference captures
come from official servers (Samba AD-DC, knfsd, Windows), and a DittoFS capture
that yields a different skeleton for the same operation is a wire-interop bug.

Usage:
    tshark -r cap.pcap -T pdml [-d tcp.port==N,nbss] > cap.pdml
    normalize.py --proto kerberos < cap.pdml > cap.skel

--proto restricts the skeleton to packets containing that top-level protocol
tree (kerberos, ldap, nfs, smb2, spnego, ...). Repeat --proto to keep several.
A run that keeps no field at all exits 1 with a message on stderr: a capture
where nothing decoded is a failure, never an empty skeleton that matches
another empty one.

ponytail: the skeleton is one sorted set of field paths over every packet, so
it holds each (operation, status) pair once, whichever request it answered,
and for NFSv3 and MOUNT, whose status sits flat beside the procedure, each
status once per capture. A wrong size, a reordered listing, a handle used in
the wrong request, or a status answered to the wrong one of several like
requests passes unseen unless it makes a pair, or for NFSv3 and MOUNT a
status, occur on one side only; RFC 20 section 8.2 asks for a comparison
request by request. The upgrade is a per-packet ordered skeleton keyed by the
RPC transaction ID, with volatile values replaced by tokens numbered by first
appearance, built when a divergence of that class is found by other means or
section 8.2 is held to its words.
"""

import argparse
import re
import sys
import xml.etree.ElementTree as ET

# Field-name prefixes whose VALUES are volatile. We keep the field NAME in the
# skeleton (its presence is structural) but never its value, so these are about
# fields we drop ENTIRELY because even their presence is noise (framing,
# transport, timestamps, crypto material).
DROP_FIELDS = (
    # transport / framing — never part of application-protocol structure
    "frame", "eth", "ip", "ipv6", "tcp", "udp", "nbss", "t'",
    # generic crypto / opaque material whose presence is request-specific
    "kerberos.cipher", "kerberos.etype_info", "kerberos.checksum",
    "kerberos.authenticator", "kerberos.encrypted", "kerberos.ticket.data",
    "gss-api.OID", "spnego.mechToken", "gss-api",
    "smb2.session_id", "smb2.msg_id", "smb2.seqnum", "smb2.credits",
    "smb2.tree_id", "smb2.buffer_code", "smb2.signature",
    "nfs.verifier", "nfs.clientid", "nfs.seqid",
    "nfs.cookie", "nfs.fh", "nfs.fhandle", "ldap.messageID",
    # Wireshark's request and response tracking: about the capture, not the
    # wire, and on a call only when its reply was captured too
    "rpc.repframe", "rpc.reqframe", "rpc.time",
    # tshark's marker for an empty XDR array: an array is told empty by its
    # missing count (rpc.array.len) and elements, so the marker would make an
    # empty list a line of its own that a list with entries lacks
    "rpc.array_no_values",
)

# Field names whose presence IS structural but value should be kept because the
# value names a wire feature (an enum / flag / type). For these we append the
# `showname`-derived enum label, not the raw bytes.
KEEP_ENUM = (
    "kerberos.msg_type", "kerberos.padata_type", "kerberos.addr_type",
    "kerberos.NameType", "spnego.negResult", "ldap.protocolOp",
    "ldap.resultCode", "smb2.cmd", "smb2.nt_status", "smb2.class",
    "smb2.infolevel", "smb2.security.info", "nfs.opcode", "nfs.status",
    "nfs.attr", "nfs.ace.type", "nfs.ace.flag", "nfs.ace.mask",
    "nfs.fattr4.bitmap", "nfs.secinfo.flavor",
    # NFSv3's and MOUNT's procedure and MOUNT's status sit flat in the
    # program's tree; NFSv4's procedure tells NULL from COMPOUND
    "nfs.procedure_v3", "nfs.procedure_v4", "mount.procedure_v3",
    "mount.status",
    # an RPC reply's refusals, which no program status shows
    "rpc.msgtyp", "rpc.replystat", "rpc.state_accept", "rpc.state_reject",
    "rpc.state_auth", "rpc.auth.flavor",
)

# A stateid (RFC 8881 section 3.3.12) is compared by its parts: the seqid is a
# value, since a client acts on its increments; the other field is an
# opaque the server makes up, so it is dropped, unless the stateid is a
# special one (section 8.2.3: all zeros, all ones, the current stateid, whose
# other is all zeros or all ones), which is compared as it is. Keyed by the
# path under STATEID, never by name: nfs.seqid outside a stateid is an
# open-owner's sequence, which DROP_FIELDS drops.
STATEID = "nfs.stateid"
STATEID_SEQID = "nfs.stateid.seqid"
STATEID_OTHER = "nfs.stateid.other"

# The access masks whose bits are kept as values: each bit is a boolean with
# no NAME (n) label, and the opcode's annotation that also shows them is cut.
ACCESS_MASKS = ("nfs.access_check", "nfs.access_supported", "nfs.access_rights")

# An RPC message's type (RFC 5531 section 9): a reply's RPC fields are nested
# under its msgtyp, so they sit apart from a call's.
RPC_REPLY = "1"

# An enum label is cut after its first NAME (n), n decimal or hex: tshark
# appends annotations carrying a reply's values ("ACCESS (3), [Allowed: RD]",
# "ACL (12) (3 ACEs)"), which would put one operation under several paths.
ENUM_LABEL = re.compile(r".*?\((?:0x[0-9a-fA-F]+|[0-9]+)\)")


def dropped(name: str) -> bool:
    return any(name == d or name.startswith(d + ".") for d in DROP_FIELDS)


def is_enum(name: str) -> bool:
    return name in KEEP_ENUM


def enum_label(field) -> str:
    label = field.get("showname") or field.get("show") or ""
    # showname looks like "Type: AS-REQ (10)"; keep the symbolic part
    if ":" in label:
        label = label.split(":", 1)[1].strip()
    m = ENUM_LABEL.match(label)
    return m.group(0) if m else label


def special_stateid(stateid) -> bool:
    """True when the stateid's other is all zeros or all ones."""
    for f in stateid.iter("field"):
        if f.get("name") == STATEID_OTHER:
            raw = (f.get("value") or f.get("show") or "").lower()
            digits = "".join(c for c in raw if c in "0123456789abcdef")
            return digits != "" and len(set(digits)) == 1 and digits[0] in "0f"
    return False


def node_of(field, parent: str, stateid) -> str:
    """The field's step in its path, or "" when the field is dropped."""
    name = field.get("name", "")
    if stateid is not None:
        if name == STATEID_SEQID or (name == STATEID_OTHER and special_stateid(stateid)):
            return f"{name}={field.get('show', '')}"
        if name != STATEID:
            return ""
    if not name or dropped(name):
        return ""
    if is_enum(name):
        return f"{name}={enum_label(field)}"
    if parent in ACCESS_MASKS:
        return f"{name}={field.get('show', '')}"
    return name


def walk(elem, path, out, parent="", stateid=None, skip=None):
    """Collect structural field paths under elem into out (a set)."""
    for field in elem.findall("field"):
        if field is skip:
            continue
        name = field.get("name", "")
        inner = field if name == STATEID else stateid
        node = node_of(field, parent, stateid)
        if not node:
            # still descend: a dropped wrapper can contain kept children
            walk(field, path, out, parent, inner)
            continue
        child_path = path + "/" + node
        out.add(child_path)
        walk(field, child_path, out, name, inner)


def packet_skeleton(packet, protos):
    out = set()
    for proto in packet.findall("proto"):
        pname = proto.get("name", "")
        if protos and pname not in protos:
            continue
        if not protos and pname in ("frame", "eth", "ip", "ipv6", "tcp", "udp"):
            continue
        path, msgtyp = pname, None
        if pname == "rpc":
            msgtyp = next((f for f in proto.iter("field")
                           if f.get("name") == "rpc.msgtyp"), None)
            if msgtyp is not None and msgtyp.get("show") == RPC_REPLY:
                path = f"rpc/rpc.msgtyp={enum_label(msgtyp)}"
                out.add(path)
            else:
                msgtyp = None
        walk(proto, path, out, skip=msgtyp)
    return out


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--proto", action="append", default=[],
                    help="top-level proto tree(s) to keep (repeatable)")
    args = ap.parse_args()
    protos = set(args.proto)

    tree = ET.parse(sys.stdin)
    root = tree.getroot()

    skeleton = set()
    for packet in root.findall("packet"):
        skeleton |= packet_skeleton(packet, protos)

    if not skeleton:
        want = ", ".join(sorted(protos)) or "any protocol"
        print(f"normalize.py: no field of {want} in the capture", file=sys.stderr)
        sys.exit(1)

    out = "\n".join(sorted(skeleton))
    try:
        sys.stdout.write(out + "\n")
        sys.stdout.flush()
    except BrokenPipeError:
        # Downstream closed early (e.g. `| head`); exit quietly.
        try:
            sys.stdout.close()
        except BrokenPipeError:
            pass


if __name__ == "__main__":
    main()
