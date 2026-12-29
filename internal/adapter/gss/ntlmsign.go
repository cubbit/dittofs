package gss

import (
	"crypto/hmac"
	"crypto/md5"
	"crypto/rc4"
	"errors"
	"slices"
)

// The two directions a session's signing and sealing keys are derived for
// (MS-NLMP 3.4.5.2, 3.4.5.3).
const (
	ntlmFromClient = "client-to-server"
	ntlmFromServer = "server-to-client"
)

// The widths of an NTLMSSP signature's checksum and of its sequence number
// (MS-NLMP 2.2.2.9.2).
const (
	ntlmChecksumLen = 8
	ntlmSequenceLen = 4
)

// ntlmSignatureVersion opens every signature: 1, in the four bytes it has on the
// wire (MS-NLMP 2.2.2.9.1, 2.2.2.9.2).
var ntlmSignatureVersion = []byte{1, 0, 0, 0}

// ntlmMICs are the per-message operations of an NTLM context, the server's side,
// whose exported session key is session and whose AUTHENTICATE carries flags.
// There are none without extended session security and 128-bit keys, which every
// client of SMB 2 asks for: the signatures older ones make are not built.
//
// decision: every token is the first of its direction, sequence number 0 under a
// key state no other token moved, since the mechanism list's MIC is all they are
// for: MS-SPNG 3.2.5.1 puts the state back after it, and SMB signs with keys of
// its own. Overturned if a protocol signs its messages through NTLM.
func ntlmMICs(session []byte, flags uint32) (mic func(...[]byte) ([]byte, error), verify func(msg, tok []byte) error) {
	const strong = ntlmExtendedSecurity | ntlm128
	if flags&strong != strong || len(session) == 0 {
		return nil, nil
	}
	mic = func(msg ...[]byte) ([]byte, error) { return ntlmMIC(session, flags, ntlmFromServer, msg...) }
	verify = func(msg, tok []byte) error {
		want, err := ntlmMIC(session, flags, ntlmFromClient, msg)
		if err == nil && !hmac.Equal(tok, want) {
			err = errors.New("gss: an NTLM signature that does not verify")
		}
		return err
	}
	return mic, verify
}

// ntlmMIC is the first NTLMSSP signature the side way names makes, over msg's
// parts joined in order (MS-NLMP 3.4.4.2): the version, 1, eight bytes of the
// message's HMAC, sealed when a key was exchanged, and the sequence number, 0.
func ntlmMIC(session []byte, flags uint32, way string, msg ...[]byte) ([]byte, error) {
	key := func(use string) []byte {
		k := md5.Sum(slices.Concat(session, []byte("session key to "+way+" "+use+" key magic constant\x00")))
		return k[:]
	}
	var seq [ntlmSequenceLen]byte
	sum := hmacMD5(key("signing"), slices.Insert(slices.Clone(msg), 0, seq[:])...)[:ntlmChecksumLen]
	if flags&ntlmKeyExchange != 0 {
		c, err := rc4.NewCipher(key("sealing"))
		if err != nil {
			return nil, err
		}
		c.XORKeyStream(sum, sum)
	}
	return slices.Concat(ntlmSignatureVersion, sum, seq[:]), nil
}
