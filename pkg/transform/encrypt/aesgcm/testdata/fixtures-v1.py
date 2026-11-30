# /// script
# requires-python = ">=3.10"
# dependencies = ["blake3==1.0.8", "cryptography==44.0.2"]
# ///
"""Writes testdata/fixtures/v1, the encryption transform's fixture of format
version 1: an independent implementation of RFC 5 Appendix B.1's chunk part,
working from its tables alone, so the Go transform must agree with code it
does not share. Run by hand, from this package's directory, only when a new
case is added; a v1 body never changes (RFC 5 §4 item 7, §5.4):

    uv run testdata/fixtures-v1.py

Without uv, `pip install blake3==1.0.8 cryptography==44.0.2` and run the file
with python3 -I. blake3 is the BLAKE3 team's binding of their Rust
implementation, and cryptography's HKDF, HMAC and AES-GCM are OpenSSL's.
"""

import hashlib
import json
import pathlib
import random
import struct

from blake3 import blake3
from cryptography.hazmat.primitives import hashes, hmac
from cryptography.hazmat.primitives.ciphers.aead import AESGCM
from cryptography.hazmat.primitives.kdf.hkdf import HKDF

TRANSFORM_ID = 0x0010
VERSION = 1
NAMESPACE = bytes(range(0xA0, 0xB0))


def hkdf(key, salt, label):
    # RFC 5869 HKDF-SHA256, L = 32; salt none is 32 zero bytes.
    return HKDF(hashes.SHA256(), 32, salt if salt is not None else bytes(32), label.encode()).derive(key)


def hmac_sha256(key, data):
    h = hmac.HMAC(key, hashes.SHA256())
    h.update(data)
    return h.finalize()


def prefixed(b):
    return struct.pack(">I", len(b)) + b


def body(data_key, key_id, plain_hash, data):
    salt = hmac_sha256(hkdf(data_key, None, "dittofs chunk salt v2"), plain_hash)
    chunk_key = hkdf(data_key, salt, "dittofs chunk key v2")
    nonce_key = hkdf(data_key, salt, "dittofs chunk nonce v2")
    aad = struct.pack(">HB", TRANSFORM_ID, VERSION) + prefixed(key_id) + prefixed(plain_hash)
    nonce = blake3(prefixed(aad) + prefixed(data), key=nonce_key).digest(12)
    return bytes([VERSION, len(key_id)]) + key_id + nonce + AESGCM(chunk_key).encrypt(nonce, data, aad)


# Two data keys: one with a 1-byte ID, one with the longest ID a header holds.
SHORT = (b"k", bytes(range(0x40, 0x60)))
LONG = (b"".join(bytes([0x61 + i % 26]) for i in range(255)), bytes(range(0x80, 0xA0)))

# The inputs: 1 byte, a text, 64 KiB of seeded random bytes, and one that
# begins with this transform's own header.
TEXT = b"Encryption keeps chunk contents secret from anyone who can read the bucket but not the key."
RANDOM = random.Random(5).randbytes(64 << 10)
OWN_HEADER = bytes([VERSION, 1]) + b"k" + bytes(12) + b"not a body of this transform"

CASES = [
    ("one-byte", SHORT, b"\x00"),
    ("one-byte-long-id", LONG, b"\xff"),
    ("text", SHORT, TEXT),
    ("text-long-id", LONG, TEXT),
    ("random-64k", SHORT, RANDOM),
    ("own-header", LONG, OWN_HEADER),
]

out = pathlib.Path(__file__).parent / "fixtures" / "v1"
out.mkdir(parents=True, exist_ok=True)
for name, (key_id, data_key), data in CASES:
    # Any 32 bytes serve as the chunk's hash, which the transform binds to and
    # never checks against the input: the case's name hashed.
    plain_hash = hashlib.sha256(name.encode()).digest()
    case = {
        "version": VERSION,
        "namespace": NAMESPACE.hex(),
        "hash": plain_hash.hex(),
        "settings": {},
        "material": [{"kind": "data-key", "id": key_id.decode(), "bytes": data_key.hex()}],
        "input": data.hex(),
        "body": body(data_key, key_id, plain_hash, data).hex(),
    }
    (out / f"{name}.json").write_text(json.dumps(case, indent=1) + "\n")
