# /// script
# requires-python = ">=3.10"
# dependencies = ["blake3==1.0.8", "cryptography==44.0.2"]
# ///
"""Writes testdata/vectors.json, the carver's golden vectors,
pkg/transform/transformtest/testdata/vectors.json, RFC 5's, and
pkg/remote/codec/testdata/v1/, RFC 4's block format version 1: a block with
its inputs and a header alone.

Run by hand, from the repository root, whenever RFC 2 §3.2 or §4.2, RFC 5
§2.4, §2.8 or Appendix B.1, or RFC 4 §3.2, changes:

    uv run pkg/carver/internal/carvetest/gen_vectors.py

It leaves pkg/remote/codec/testdata/v1/ as stored once written; pass
--rewrite-v1 to write it again.

uv reads the pinned dependencies above; without uv, `pip install
blake3==1.0.8 cryptography==44.0.2` and run the file with python3. blake3 is
the BLAKE3 team's binding of their Rust implementation, and cryptography's
HKDF, HMAC and AES-GCM are OpenSSL's, so the values here come from code the Go
carver and transforms do not share. CI never runs this script: each package's
vectors_test.go recomputes every value in Go and fails on any disagreement.
RFC 5's chain IDs and the block name's chain use one encoder, encode_chain.
"""

import itertools
import json
import pathlib
import struct
import sys

from blake3 import blake3
from cryptography.hazmat.primitives import hashes, hmac
from cryptography.hazmat.primitives.ciphers.aead import AESGCM
from cryptography.hazmat.primitives.kdf.hkdf import HKDF

GEAR_CONTEXT = "dittofs gear table v1"
CHUNKING_INPUT = b"dittofs chunking key v1"
NAME_CONTEXT = "dittofs content-defined block name v2"
CHAIN_CONTEXT = "dittofs transform chain id v1"
GEAR_BYTES = 2048


def pattern(n, start=0):
    """n bytes counting up from start, wrapping at 256."""
    return bytes((start + i) % 256 for i in range(n))


def derive_key(context, material, n):
    return blake3(material, derive_key_context=context).digest(length=n)


def keyed(key, data, n):
    return blake3(data, key=key).digest(length=n)


def gear(table):
    """The table's bytes with its first and last words, read little-endian."""
    words = struct.unpack("<256Q", table)
    return {"bytes": table.hex(), "first_word": str(words[0]), "last_word": str(words[-1])}


def encode_chain(transforms):
    """RFC 5 §2.8's encoded chain.

    transforms is a list, in stage order, of dicts with "id" (int),
    "version" (int), "length_key" (bytes) and "materials", a list of dicts
    with "kind" (ASCII str), "id" (bytes) and "fingerprint" (32 bytes).
    """
    if len(transforms) > 3:
        raise ValueError("a chain holds at most three transforms")
    out = bytearray([len(transforms)])
    for t in transforms:
        out += struct.pack(">HB", t["id"], t["version"])
        out += struct.pack(">I", len(t["length_key"])) + t["length_key"]
        materials = sorted(t["materials"], key=lambda m: (m["kind"].encode("ascii"), m["id"]))
        keys = [(m["kind"], m["id"]) for m in materials]
        if len(set(keys)) != len(keys):
            raise ValueError("a material appears twice")
        out.append(len(materials))
        for m in materials:
            kind = m["kind"].encode("ascii")
            if len(m["fingerprint"]) != 32:
                raise ValueError("a fingerprint is 32 bytes")
            out += struct.pack(">I", len(kind)) + kind
            out += struct.pack(">I", len(m["id"])) + m["id"]
            out += m["fingerprint"]
    return bytes(out)


def check_encode_chain():
    """encode_chain against bytes written by hand from RFC 5 §2.8's table,
    with two materials given out of order, so the sort and the material
    fields are pinned before any vector uses them."""
    got = encode_chain([{
        "id": 0x0002, "version": 1, "length_key": b"",
        "materials": [
            {"kind": "b", "id": b"\x01", "fingerprint": b"\xff" * 32},
            {"kind": "a", "id": b"\x02", "fingerprint": b"\xee" * 32},
        ],
    }])
    want = (
        bytes.fromhex("01" "0002" "01" "00000000" "02")
        + bytes.fromhex("00000001") + b"a" + bytes.fromhex("00000001" "02") + b"\xee" * 32
        + bytes.fromhex("00000001") + b"b" + bytes.fromhex("00000001" "01") + b"\xff" * 32
    )
    assert got == want, f"encode_chain gave {got.hex()}, want {want.hex()}"


def chain_id(transforms):
    return derive_key(CHAIN_CONTEXT, encode_chain(transforms), 32)


def block_name(scope, nonce, chain, ids):
    """RFC 2 §4.2: len(scope) ‖ scope ‖ nonce ‖ len(chain) ‖ chain ‖ h₁ … hₙ."""
    if len(scope) != 16 or len(nonce) != 16 or len(chain) != 32:
        raise ValueError("scope and nonce are 16 bytes, the chain ID 32")
    material = bytes([len(scope)]) + scope + nonce + bytes([len(chain)]) + chain + b"".join(ids)
    return derive_key(NAME_CONTEXT, material, 32)


def vectors():
    chunking_key = pattern(32, 0x40)
    chunk_id_key = pattern(32, 0x80)
    # Longer than one BLAKE3 chunk (1,024 bytes), so the tree is exercised.
    chunk_input = bytes(i % 251 for i in range(4096))

    # One transform: ID 0x0001, format version 1, a one-byte length key, no material.
    transforms = [{"id": 0x0001, "version": 1, "length_key": b"\x03", "materials": []}]
    chain = chain_id(transforms)
    scope = pattern(16, 0x10)
    nonce = pattern(16, 0xA0)
    ids = [pattern(32, start) for start in (0xC0, 0xE0, 0x00)]

    return {
        "gear_unkeyed": {"context": GEAR_CONTEXT, **gear(derive_key(GEAR_CONTEXT, b"", GEAR_BYTES))},
        "gear_keyed": {
            "key": chunking_key.hex(),
            "input": CHUNKING_INPUT.decode("ascii"),
            **gear(keyed(chunking_key, CHUNKING_INPUT, GEAR_BYTES)),
        },
        "chunk_id": {
            "key": chunk_id_key.hex(),
            "input": chunk_input.hex(),
            "id": keyed(chunk_id_key, chunk_input, 32).hex(),
        },
        "name": {
            "context": NAME_CONTEXT,
            "scope": scope.hex(),
            "nonce": nonce.hex(),
            "chain": {
                "context": CHAIN_CONTEXT,
                "transforms": [
                    {"id": t["id"], "version": t["version"], "length_key": t["length_key"].hex()}
                    for t in transforms
                ],
                "encoded": encode_chain(transforms).hex(),
                "id": chain.hex(),
            },
            "ids": [h.hex() for h in ids],
            "name": block_name(scope, nonce, chain, ids).hex(),
        },
    }


# RFC 5's labels (§2.5, Appendix B.1) and the IDs of the transforms its vectors
# name: zstd (Appendix A) and encryption (Appendix B).
KEY_CHECK = b"dittofs key check v1"
CHUNK_SALT = b"dittofs chunk salt v2"
CHUNK_KEY = b"dittofs chunk key v2"
CHUNK_NONCE = b"dittofs chunk nonce v2"
KEYS_OBJECT = b"dittofs keys object v1"
ZSTD_ID = 0x0001
ENCRYPT_ID = 0x0010


def prefixed(field):
    """A joined field of RFC 5 Appendix B.1: its length as 4 bytes,
    big-endian, then its bytes."""
    return struct.pack(">I", len(field)) + field


def hkdf(secret, salt, label):
    """HKDF-SHA256 with L = 32 and the label alone as info; a salt of None is
    RFC 5869's default, 32 zero bytes."""
    return HKDF(algorithm=hashes.SHA256(), length=32, salt=salt, info=label).derive(secret)


def hmac_sha256(key, data):
    h = hmac.HMAC(key, hashes.SHA256())
    h.update(data)
    return h.finalize()


def sha256(data):
    h = hashes.Hash(hashes.SHA256())
    h.update(data)
    return h.finalize()


def material(kind, mid, content):
    """One material of a chain: kind (ASCII str), ID and content (bytes)."""
    return {"kind": kind, "id": mid, "material": content, "fingerprint": hmac_sha256(content, KEY_CHECK)}


def chain_vector(transforms):
    """A chain ID with its inputs, each transform's materials in the order
    given, which need not be the order encode_chain sorts them into."""
    return {
        "transforms": [
            {
                "id": t["id"],
                "version": t["version"],
                "length_key": t["length_key"].hex(),
                "materials": [
                    {"kind": m["kind"], "id": m["id"].hex(), "material": m["material"].hex()}
                    for m in t["materials"]
                ],
            }
            for t in transforms
        ],
        "encoded": encode_chain(transforms).hex(),
        "id": chain_id(transforms).hex(),
    }


def envelope(ids, payload):
    """RFC 5 §2.4's envelope of version 1 in front of payload."""
    return bytes([1, len(ids)]) + b"".join(struct.pack(">H", i) for i in ids) + payload


def chunk_vector(data_key, key_id, plain_hash, version, data):
    """RFC 5 Appendix B.1's derivations for one chunk, and the encryption
    transform's body: its header (version, key ID length, key ID), then the
    nonce, the ciphertext and the tag."""
    salt_key = hkdf(data_key, None, CHUNK_SALT)
    salt = hmac_sha256(salt_key, plain_hash)
    chunk_key = hkdf(data_key, salt, CHUNK_KEY)
    nonce_key = hkdf(data_key, salt, CHUNK_NONCE)
    aad = struct.pack(">HB", ENCRYPT_ID, version) + prefixed(key_id) + prefixed(plain_hash)
    nonce_input = prefixed(aad) + prefixed(data)
    nonce = keyed(nonce_key, nonce_input, 32)[:12]
    body = bytes([version, len(key_id)]) + key_id + nonce + AESGCM(chunk_key).encrypt(nonce, data, aad)
    return {
        "transform_id": ENCRYPT_ID,
        "version": version,
        "data_key": data_key.hex(),
        "data_key_id": key_id.hex(),
        "plaintext_hash": plain_hash.hex(),
        "input": data.hex(),
        "salt_key": salt_key.hex(),
        "salt": salt.hex(),
        "chunk_key": chunk_key.hex(),
        "nonce_key": nonce_key.hex(),
        "aad": aad.hex(),
        "nonce_input": nonce_input.hex(),
        "nonce": nonce.hex(),
        "body": body.hex(),
    }


def key_wrap_vector(master_key, master_key_id, nonce, namespace, kind, key_id, key):
    """A key-file wrap of key under master_key, in RFC 5 Appendix B.1's
    stored-wrap layout; the nonce is an input, since the provider draws it at
    random."""
    aad = prefixed(namespace) + prefixed(kind.encode("ascii")) + prefixed(key_id)
    wrap = nonce + AESGCM(master_key).encrypt(nonce, key, aad)
    stored = bytes([0x01]) + struct.pack(">H", len(master_key_id)) + master_key_id
    stored += struct.pack(">I", len(wrap)) + wrap
    return {
        "master_key": master_key.hex(),
        "master_key_id": master_key_id.hex(),
        "nonce": nonce.hex(),
        "namespace": namespace.hex(),
        "kind": kind,
        "key_id": key_id.hex(),
        "key": key.hex(),
        "aad": aad.hex(),
        "stored_wrap": stored.hex(),
    }


def keys_vector(export_key, export_key_id, namespace, sequence, records):
    """RFC 5 Appendix B.1's keys key and keys MAC; records is the key records'
    bytes, which the MAC covers through their SHA-256 alone."""
    keys_key = hkdf(export_key, namespace, KEYS_OBJECT)
    mac = hmac_sha256(keys_key, prefixed(namespace) + struct.pack(">Q", sequence)
                      + prefixed(export_key_id) + prefixed(sha256(records)))
    return {
        "export_key": export_key.hex(),
        "export_key_id": export_key_id.hex(),
        "namespace": namespace.hex(),
        "sequence": sequence,
        "records": records.hex(),
        "keys_key": keys_key.hex(),
        "mac": mac.hex(),
    }


def rfc5_vectors():
    d1 = material("data-key", b"d1", pattern(32, 0x00))
    d2 = material("data-key", b"d2", pattern(32, 0x20))
    # Its ID sorts after d2 while its kind sorts before, so only kind-then-ID
    # order encodes the two-material chain as the vector does.
    z1 = material("chunk-id-key", b"z1", pattern(32, 0x40))
    # The key records the keys MAC vector covers, laid out as the keys object
    # writes them: a count (8 bytes), then per record its kind, ID, state and
    # record, each length-prefixed. RFC 5 fixes no layout for them; the MAC
    # reads them only through their SHA-256.
    rows = [
        (b"chunk-id-key", b"c1", b"current", b"\x01" * 40),
        (b"data-key", b"d1", b"retired", b"\x02" * 60),
        (b"data-key", b"d2", b"current", b"\x03" * 60),
        (b"export-key", b"export-1", b"current", b"\x04" * 60),
    ]
    records = struct.pack(">Q", len(rows)) + b"".join(
        prefixed(k) + prefixed(i) + prefixed(s) + prefixed(r) for k, i, s, r in rows
    )
    payload = b"dittofs"

    return {
        "chains": {
            "empty": chain_vector([]),
            # The default encrypting chain: encryption alone, with one data key.
            "encrypt": chain_vector([
                {"id": ENCRYPT_ID, "version": 1, "length_key": b"", "materials": [d1]},
            ]),
            # zstd at level 3, then encryption with two materials, listed in
            # the order that kind-then-ID order reverses. No shipped transform
            # takes these two kinds together: the chain pins the encoding.
            "compress_then_encrypt": chain_vector([
                {"id": ZSTD_ID, "version": 1, "length_key": bytes([3]), "materials": []},
                {"id": ENCRYPT_ID, "version": 1, "length_key": b"", "materials": [d2, z1]},
            ]),
        },
        "envelopes": [
            {"ids": ids, "payload": payload.hex(), "body": envelope(ids, payload).hex()}
            for ids in ([], [0x8002], [0x8001, 0x8002, 0x8003])
        ],
        # Longer than one BLAKE3 chunk (1,024 bytes), so the nonce's hash
        # runs over a tree, and unlike any key of the vector.
        "chunk": chunk_vector(d1["material"], d1["id"], pattern(32, 0x20), 1,
                              bytes((7 * i + 3) % 251 for i in range(2500))),
        "fingerprint": {
            "material": pattern(32, 0x50).hex(),
            "fingerprint": hmac_sha256(pattern(32, 0x50), KEY_CHECK).hex(),
        },
        "key_wrap": key_wrap_vector(
            master_key=pattern(32, 0x00),
            master_key_id=pattern(16, 0x10),
            nonce=pattern(12, 0xA0),
            namespace=pattern(16, 0x30),
            kind="data-key",
            key_id=pattern(16, 0x40),
            key=pattern(32, 0x50),
        ),
        "keys": keys_vector(pattern(32, 0x20), b"export-1", pattern(16, 0x00), 7, records),
    }


def census_key(e):
    """The census order: transform ID, version, kind, ID, fingerprint."""
    return (e["transform"], e["version"], e["kind"], e["id"], e["fingerprint"])


def encode_header_v1(name, nonce, chain, index, census):
    """RFC 4 §3.2's header in format version 1: fixed-width, little-endian.

    index is a list of (chunk ID, body offset, body length); census a list of
    dicts with "transform", "version", "fingerprint" (32 bytes), "kind" and
    "id" (bytes, both empty for an entry with no material), written sorted
    by transform, version, kind, ID and fingerprint.
    """
    if not 1 <= len(index) <= 1024 or len(census) > 3:
        raise ValueError("1 to 1,024 index entries and at most one census entry per stage per block")
    census = sorted(census, key=census_key)
    if len({census_key(e) for e in census}) != len(census):
        raise ValueError("a census entry appears twice")
    entries = bytearray()
    for e in census:
        if len(e["kind"]) > 32 or len(e["id"]) > 255 or len(e["fingerprint"]) != 32:
            raise ValueError("a kind is at most 32 bytes, an ID 255, a fingerprint 32")
        if not e["kind"] and (e["id"] or any(e["fingerprint"])):
            raise ValueError("an entry with no kind has no material: no ID and a zero fingerprint")
        entries += struct.pack("<HB", e["transform"], e["version"]) + e["fingerprint"]
        entries += bytes([len(e["kind"])]) + e["kind"] + bytes([len(e["id"])]) + e["id"]
    rows = b"".join(cid + struct.pack("<II", off, n) for cid, off, n in index)
    length = 4 + 1 + 4 + 2 + 2 + 32 + 16 + 32 + len(rows) + len(entries)
    out = b"DFSB" + bytes([1]) + struct.pack("<IHH", length, len(index), len(census))
    return out + name + nonce + chain + rows + bytes(entries)


def block_v1():
    """A version 1 block of three chunks under the empty chain, whose
    transforms apply none, so each body is RFC 5 §2.4's envelope with no IDs
    in front of the chunk, and whose census is empty. Returns the block's
    bytes and its inputs."""
    chunk_id_key = pattern(32, 0x80)
    scope = pattern(16, 0x10)
    nonce = pattern(16, 0xA0)
    chain = chain_id([])
    # The second chunk is longer than one BLAKE3 chunk, so its ID's tree is
    # exercised.
    chunks = [pattern(5, 0x00), bytes((3 * i + 1) % 251 for i in range(1500)), pattern(300, 0x77)]
    ids = [keyed(chunk_id_key, c, 32) for c in chunks]
    name = block_name(scope, nonce, chain, ids)
    bodies = [envelope([], c) for c in chunks]
    off = len(encode_header_v1(name, nonce, chain, [(i, 0, 0) for i in ids], []))
    index = []
    for i, b in zip(ids, bodies):
        index.append((i, off, len(b)))
        off += len(b)
    block = encode_header_v1(name, nonce, chain, index, []) + b"".join(bodies)
    return block, {
        "version": 1,
        "chunk_id_key": chunk_id_key.hex(),
        "scope": scope.hex(),
        "nonce": nonce.hex(),
        "chain_id": chain.hex(),
        "chunks": [c.hex() for c in chunks],
        "ids": [i.hex() for i in ids],
        "name": name.hex(),
        "index": [{"offset": o, "length": n} for _, o, n in index],
    }


def dedup(entries, key):
    """entries sorted by key, each once."""
    return sorted({key(e): e for e in entries}.values(), key=key)


def check_census_pins_order(census):
    """Refuses a census whose sorted order some other ranking of the order's
    five fields also produces: such a census cannot tell the two apart."""
    fields = ("transform", "version", "kind", "id", "fingerprint")
    want = sorted(census, key=census_key)
    for ranking in itertools.permutations(fields):
        if ranking != fields and sorted(census, key=lambda e: tuple(e[f] for f in ranking)) == want:
            raise ValueError(f"the census sorts the same ranked by {ranking}")


def census_headers_v1():
    """Version 1 headers alone, concatenated, whose censuses hold entries with
    no material and with material, which the empty chain cannot produce. A
    census holds at most three entries, one per stage per block, so the
    entries that pin the order are split over headers of three, each sharing
    its first entry with the previous one's last: every pair adjacent in the
    order shares a header, which pins the whole order. Each header has one
    index entry, never read against a body: the headers stand alone."""
    name, nonce, chain = pattern(32, 0x01), pattern(16, 0x21), pattern(32, 0x31)
    def entry(transform, version, fingerprint=bytes(32), kind=b"", mid=b""):
        return {"transform": transform, "version": version, "fingerprint": fingerprint, "kind": kind, "id": mid}

    fp_a, fp_b = pattern(32, 0x61), pattern(32, 0x62)
    # Pairs where a higher-ranked field ascends while a lower one descends,
    # so ranking the five fields any other way writes another order, which
    # check_census_pins_order proves; with entries with no material (none
    # sorts before any kind) and the IDs "ab" and "b" (bytewise), given in
    # reverse of the order.
    census = list(reversed(dedup([
        entry(ZSTD_ID, 1),
        entry(ZSTD_ID, 2),
        entry(ENCRYPT_ID, 1),
        entry(ZSTD_ID, 2, fp_a, b"data-key", b"b"),
        entry(ZSTD_ID, 1, fp_a, b"data-key", b"b"),
        entry(ZSTD_ID, 1, fp_b, b"data-key", b"b"),
        entry(ENCRYPT_ID, 1, fp_a, b"chunk-id-key", b"b"),
        entry(ENCRYPT_ID, 1, fp_b, b"chunk-id-key", b"b"),
        entry(ENCRYPT_ID, 1, fp_a, b"chunk-id-key", b"z"),
        entry(ENCRYPT_ID, 1, fp_a, b"data-key", b"ab"),
        entry(ENCRYPT_ID, 1, fp_b, b"data-key", b"ab"),
        entry(ENCRYPT_ID, 1, fp_a, b"data-key", b"b"),
        entry(ENCRYPT_ID, 1, fp_b, b"data-key", b"b"),
        entry(ENCRYPT_ID, 2, fp_a, b"chunk-id-key", b"b"),
        entry(ENCRYPT_ID, 2, fp_a, b"data-key", b"ab"),
        entry(ENCRYPT_ID, 2, fp_a, b"data-key", b"b"),
    ], key=census_key)))
    check_census_pins_order(census)
    ordered = sorted(census, key=census_key)
    out, fields = b"", []
    for k in range(0, len(ordered) - 1, 2):
        group = ordered[k:k + 3]
        cid = pattern(32, 0x41 + 0x20 * (k // 2))
        length = len(encode_header_v1(name, nonce, chain, [(cid, 0, 0)], group))
        index = [(cid, length, 10)]
        out += encode_header_v1(name, nonce, chain, index, list(reversed(group)))
        fields.append({
            "version": 1,
            "name": name.hex(),
            "nonce": nonce.hex(),
            "chain_id": chain.hex(),
            "index": [{"id": i.hex(), "offset": o, "length": n} for i, o, n in index],
            "census": [
                {"transform": e["transform"], "version": e["version"], "fingerprint": e["fingerprint"].hex(),
                 "kind": e["kind"].decode("ascii"), "id": e["id"].hex()}
                for e in group
            ],
        })
    return out, fields


def write(path, value):
    path.write_text(json.dumps(value, indent=2) + "\n")


if __name__ == "__main__":
    check_encode_chain()
    here = pathlib.Path(__file__).parent
    write(here / "testdata" / "vectors.json", vectors())
    write(here.parents[2] / "transform" / "transformtest" / "testdata" / "vectors.json", rfc5_vectors())
    # A released format version's fixtures stay as stored: v1 is written only
    # when missing or with --rewrite-v1, and a layout change adds a v2 writer
    # beside it rather than editing this one.
    v1 = here.parents[2] / "remote" / "codec" / "testdata" / "v1"
    if not v1.exists() or "--rewrite-v1" in sys.argv[1:]:
        v1.mkdir(parents=True, exist_ok=True)
        block, inputs = block_v1()
        (v1 / "block.bin").write_bytes(block)
        write(v1 / "block.json", inputs)
        header, fields = census_headers_v1()
        (v1 / "header.bin").write_bytes(header)
        write(v1 / "header.json", fields)
