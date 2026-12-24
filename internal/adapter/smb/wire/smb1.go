package wire

import (
	"bytes"
	"encoding/binary"
)

// protocolSMB1 is the protocol ID that opens an SMB1 message, 0xFF 'S' 'M' 'B'
// read as a little-endian field (MS-CIFS 2.2.3.1).
const protocolSMB1 = 0x424D53FF

// IsMultiProtocolNegotiate reports whether msg is an SMB1 NEGOTIATE
// (MS-CIFS 2.2.4.52.1) whose dialects name "SMB 2.???", by which a client that
// speaks SMB1 too asks for SMB 2.1 or later (MS-SMB2 3.3.5.3.1).
//
// decision: the whole message is read before it counts: no parameter words,
// every dialect opened by its buffer format and ended by its zero, and the
// data inside the message. A malformed one is refused as any other SMB1
// message is, by closing the connection, so nothing is answered on bytes read
// in part.
func IsMultiProtocolNegotiate(msg []byte) bool {
	const (
		headerLen    = 32               // the SMB1 header
		offCommand   = 4                // in it, after the protocol ID
		offWordCount = headerLen        // one byte
		offByteCount = offWordCount + 1 // two bytes, with no parameter words
		offDialects  = offByteCount + 2
		negotiate    = 0x72 // SMB_COM_NEGOTIATE
		bufferFormat = 0x02 // before each dialect string
	)
	if len(msg) < offDialects || binary.LittleEndian.Uint32(msg) != protocolSMB1 || msg[offCommand] != negotiate {
		return false
	}
	words, n, data := msg[offWordCount], int(binary.LittleEndian.Uint16(msg[offByteCount:])), msg[offDialects:]
	if words != 0 || n > len(data) {
		return false
	}
	named := false
	for data = data[:n]; len(data) > 0; {
		dialect, rest, ended := bytes.Cut(data[1:], []byte{0})
		if data[0] != bufferFormat || !ended {
			return false
		}
		named = named || string(dialect) == "SMB 2.???"
		data = rest
	}
	return named
}
