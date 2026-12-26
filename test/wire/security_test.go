package wire

import (
	"slices"
	"unicode/utf16"
)

// The dialects of SMB2 and SMB3 (MS-SMB2 2.2.3), and one there is not.
const (
	dialect202  uint16 = 0x0202
	dialect210  uint16 = 0x0210
	dialect300  uint16 = 0x0300
	dialect302  uint16 = 0x0302
	dialect311  uint16 = 0x0311
	dialectNone uint16 = 0x0400
)

// everyCapability is all a client can say it does (MS-SMB2 2.2.3).
const everyCapability = 0xff

// The types of the negotiate contexts (MS-SMB2 2.2.3.1), and one there is not.
const (
	contextPreauth     = 1
	contextEncryption  = 2
	contextCompression = 3
	contextNetname     = 5
	contextTransport   = 6
	contextRDMA        = 7
	contextSigning     = 8
	contextUnknown     = 0x7ff0
)

// unknownAlgorithm is no hash, no cipher and no signing algorithm.
const unknownAlgorithm uint16 = 0x00ff

const (
	smb2HeaderLen = 64
	contextAlign  = 8
)

// An extension is a negotiate context: its type and its data.
type extension struct {
	kind uint16
	data []byte
}

// An offer is what a NEGOTIATE says its client can do.
type offer struct {
	dialects     []uint16
	capabilities uint32
	contexts     []extension
	client       byte // tells the client from the others, by its ClientGuid
}

// message is o as a NEGOTIATE (MS-SMB2 2.2.3).
func (o offer) message(id uint64) []byte {
	head := struct {
		StructureSize, DialectCount, SecurityMode, _ uint16
		Capabilities                                 uint32
		ClientGUID                                   [16]byte
		ContextOffset                                uint32
		ContextCount, _                              uint16
	}{
		StructureSize: 36,
		DialectCount:  uint16(len(o.dialects)), //nolint:gosec // a handful
		SecurityMode:  1,                       // signing enabled
		Capabilities:  o.capabilities,
		ClientGUID:    [16]byte{o.client},
		ContextCount:  uint16(len(o.contexts)), //nolint:gosec // a handful
	}
	size := len(encode(head, o.dialects))

	var contexts []byte

	for _, c := range o.contexts {
		contexts = append(contexts, make([]byte, -(size+len(contexts))&(contextAlign-1))...)
		if head.ContextOffset == 0 {
			head.ContextOffset = uint32(smb2HeaderLen + size + len(contexts)) //nolint:gosec // a hundred bytes
		}

		contexts = append(contexts, encode(struct {
			Type, DataLength uint16
			_                uint32
		}{Type: c.kind, DataLength: uint16(len(c.data))}, c.data)...) //nolint:gosec // a few bytes
	}

	return request(id, 0, slices.Concat(encode(head, o.dialects), contexts))
}

// hashes is the context that names what guards the negotiation, which 3.1.1 can't do without.
func hashes(algorithm uint16) extension {
	return extension{contextPreauth, encode(struct {
		HashCount, SaltLength, Hash uint16
		Salt                        [32]byte
	}{1, 32, algorithm, [32]byte([]byte("a salt that is the same each run"))})}
}

// algorithms is a context whose data is a count and as many algorithms.
func algorithms(kind uint16, ids ...uint16) extension {
	return extension{kind, encode(uint16(len(ids)), ids)} //nolint:gosec // a handful
}

// smb1 is an SMB1 NEGOTIATE that names dialects (MS-CIFS 2.2.4.52.1).
func smb1(dialects ...string) func(uint64) []byte {
	var names []byte
	for _, d := range dialects {
		names = append(append(append(names, 2), d...), 0)
	}

	return func(uint64) []byte {
		return encode(struct {
			Protocol        [4]byte
			Command         uint8
			Status          uint32
			Flags           uint8
			Flags2, PIDHigh uint16
			Signature       [8]byte
			_, TID, PID     uint16
			UID, MID        uint16
			WordCount       uint8
			ByteCount       uint16
		}{
			Protocol:  [4]byte{0xff, 'S', 'M', 'B'},
			Command:   0x72,
			Flags:     0x18,               // paths without case, and in their one form
			Flags2:    0xc843,             // Unicode, NT statuses, extended security, long names
			ByteCount: uint16(len(names)), //nolint:gosec // a few names
		}, names)
	}
}

// negotiate is the script of the first request on a connection: each dialect, capability and
// context, and SMB1's way to ask for SMB2.
func negotiate() script {
	const (
		invalid      = "STATUS_INVALID_PARAMETER (0xc000000d)"
		notSupported = "STATUS_NOT_SUPPORTED (0xc00000bb)"
		noHash       = "STATUS_SMB_NO_PREAUTH_INTEGRITY_HASH_OVERLAP (0xc05d0000)"
	)

	const sha512, ccm128, gcm128, ccm256, gcm256, hmacSHA256, cmac, gmac uint16 = 1, 1, 2, 3, 4, 0, 1, 2

	hash := hashes(sha512)
	ciphers := algorithms(contextEncryption, gcm256, gcm128, ccm256, ccm128)
	signing := algorithms(contextSigning, gmac, cmac, hmacSHA256)
	clients := byte(0)
	offers := func(name, answer string, o offer) send {
		clients++
		o.client = clients

		return send{step: step{name: name}, message: o.message, answer: answer}
	}
	old := func(name, answer string, dialects ...uint16) send {
		return offers(name, answer, offer{dialects: dialects, capabilities: everyCapability})
	}
	with := func(name, answer string, contexts ...extension) send {
		return offers(name, answer, offer{dialects: []uint16{dialect311}, capabilities: everyCapability, contexts: contexts})
	}

	steps := apart(0,
		old("2.0.2", notSupported, dialect202),
		old("2.1", success, dialect210),
		old("3.0", success, dialect300),
		old("3.0.2", success, dialect302),
		with("3.1.1", success, hash, ciphers, signing),
		offers("every dialect", success, offer{
			dialects:     []uint16{dialect202, dialect210, dialect300, dialect302, dialect311},
			capabilities: everyCapability,
			contexts:     []extension{hash, ciphers, signing},
		}),
		old("no dialect", invalid),
		old("an unknown dialect", notSupported, dialectNone),
		old("an unknown dialect and 3.0", success, dialectNone, dialect300),
		offers("3.0 with no capability", success, offer{dialects: []uint16{dialect300}}),
		offers("3.1.1 with no capability", success, offer{dialects: []uint16{dialect311}, contexts: []extension{hash, ciphers, signing}}),

		with("no context", invalid),
		with("no hash", invalid, ciphers),
		with("an unknown hash", noHash, hashes(unknownAlgorithm)),
		with("two contexts of hashes", invalid, hash, hash),
		with("a hash alone", success, hash),
		with("AES-128-CCM", success, hash, algorithms(contextEncryption, ccm128)),
		with("AES-128-GCM", success, hash, algorithms(contextEncryption, gcm128)),
		with("AES-256-CCM", success, hash, algorithms(contextEncryption, ccm256)),
		with("AES-256-GCM", success, hash, algorithms(contextEncryption, gcm256)),
		with("an unknown cipher", success, hash, algorithms(contextEncryption, unknownAlgorithm)),
		with("HMAC-SHA256", success, hash, algorithms(contextSigning, hmacSHA256)),
		with("AES-CMAC", success, hash, algorithms(contextSigning, cmac)),
		with("AES-GMAC", success, hash, algorithms(contextSigning, gmac)),
		with("an unknown signing algorithm", success, hash, algorithms(contextSigning, unknownAlgorithm)),
		with("compression", success, hash, extension{contextCompression, encode(struct {
			Count, _   uint16
			Flags      uint32
			Algorithms [4]uint16
		}{Count: 4, Algorithms: [4]uint16{1, 2, 3, 4}})}),
		with("a server's name", success, hash, extension{contextNetname, encode(utf16.Encode([]rune("ref.dittofs.ad")))}),
		with("security of the transport", success, hash, extension{contextTransport, encode(uint32(1))}),
		with("transforms over RDMA", success, hash, extension{contextRDMA, encode(struct {
			Count, _   uint16
			_          uint32
			Transforms [2]uint16
		}{Count: 2, Transforms: [2]uint16{1, 2}})}),
		with("an unknown context", success, hash, extension{contextUnknown, []byte("whatever")}),

		send{step{name: "SMB1 alone"}, smb1("NT LM 0.12"), inSMB1},
		send{step{name: "SMB1 and SMB 2.002"}, smb1("NT LM 0.12", "SMB 2.002"), inSMB1},
		send{step{name: "SMB1 and SMB 2.???"}, smb1("NT LM 0.12", "SMB 2.???"), success},
	)

	again := with("SMB2 after SMB1", success, hash, ciphers, signing)
	again.conn = len(steps) - 1

	first := with("a first NEGOTIATE", success, hash, ciphers, signing)
	first.conn = len(steps)
	second := with("a second NEGOTIATE", closed, hash, ciphers, signing)
	second.conn = first.conn

	return script{"negotiate", append(steps, again, first, second)}
}
