package wire

import (
	"context"
	"crypto/rand"
	"slices"
	"unicode/utf16"

	"github.com/cubbit/dittofs/internal/adapter/adaptertest/smbclient"
	"github.com/cubbit/dittofs/internal/adapter/gss/gsstest"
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

// contextAlign is what the start of each context is a multiple of.
const contextAlign = 8

// An extension is a negotiate context: its type and its data.
type extension struct {
	kind uint16
	data []byte
}

// thisRun is in the ClientGuid of every client. What a script that fails leaves on a server, such as
// a durable open with its lease, is then another client's to the runs after it.
var thisRun = func() []byte {
	id := make([]byte, 15)
	_, _ = rand.Read(id) // it never fails

	return id
}()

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
		ClientGUID:    [16]byte(append([]byte{o.client}, thisRun...)),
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

	return smbclient.Encode(smbclient.Request{
		Command: cmdNegotiate, Credits: 1, ID: id, Body: slices.Concat(encode(head, o.dialects), contexts),
	})
}

// The algorithms of the contexts (MS-SMB2 2.2.3.1.1, 2.2.3.1.2, 2.2.3.1.7).
const sha512, ccm128, gcm128, ccm256, gcm256, hmacSHA256, cmac, gmac uint16 = 1, 1, 2, 3, 4, 0, 1, 2

// The contexts of a client that can do everything the servers do.
var (
	hash    = hashes(sha512)
	ciphers = algorithms(contextEncryption, gcm256, gcm128, ccm256, ccm128)
	signs   = algorithms(contextSigning, gmac, cmac, hmacSHA256)
)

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
	const noHash = "STATUS_SMB_NO_PREAUTH_INTEGRITY_HASH_OVERLAP (0xc05d0000)"

	clients := byte(0)
	offers := func(name, answer string, o offer) send {
		clients++
		o.client = clients

		return send{step{name: name}, raw(o.message), answer}
	}
	old := func(name, answer string, dialects ...uint16) send {
		return offers(name, answer, offer{dialects: dialects, capabilities: everyCapability})
	}
	with := func(name, answer string, contexts ...extension) send {
		return offers(name, answer, offer{dialects: []uint16{dialect311}, capabilities: everyCapability, contexts: contexts})
	}

	steps := apart(
		old("2.0.2", notSupported, dialect202),
		old("2.1", success, dialect210),
		old("3.0", success, dialect300),
		old("3.0.2", success, dialect302),
		with("3.1.1", success, hash, ciphers, signs),
		offers("every dialect", success, offer{
			dialects:     []uint16{dialect202, dialect210, dialect300, dialect302, dialect311},
			capabilities: everyCapability,
			contexts:     []extension{hash, ciphers, signs},
		}),
		old("no dialect", invalid),
		old("an unknown dialect", notSupported, dialectNone),
		old("an unknown dialect and 3.0", success, dialectNone, dialect300),
		offers("3.0 with no capability", success, offer{dialects: []uint16{dialect300}}),
		offers("3.1.1 with no capability", success, offer{dialects: []uint16{dialect311}, contexts: []extension{hash, ciphers, signs}}),

		with("no context", invalid),
		with("no hash", invalid, ciphers),
		with("an unknown hash", noHash, hashes(unknownAlgorithm)),
		// MS-SMB2 3.3.5.4 has two refused, and Samba reads the first.
		with("two contexts of hashes", success, hash, hash),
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

		send{step{name: "SMB1 alone"}, raw(smb1("NT LM 0.12")), inSMB1},
		send{step{name: "SMB1 and SMB 2.002"}, raw(smb1("NT LM 0.12", "SMB 2.002")), inSMB1},
		send{step{name: "SMB1 and SMB 2.???"}, raw(smb1("NT LM 0.12", "SMB 2.???")), success},
	)

	again := with("SMB2 after SMB1", success, hash, ciphers, signs)
	again.conn = len(steps) - 1

	first := with("a first NEGOTIATE", success, hash, ciphers, signs)
	first.conn = len(steps)
	second := with("a second NEGOTIATE", closed, hash, ciphers, signs)
	second.conn = first.conn

	return script{"negotiate", nil, append(steps, again, first, second)}
}

// The shares of the servers: one to write to, one to read, one that bob can't enter, and the pipes'.
const (
	files    = "wire"
	readOnly = "wire-read"
	notBobs  = "wire-alice"
	pipes    = "IPC$"
)

// hello is the NEGOTIATE of a connection to sign in on, by the client that who tells apart.
func hello(name string, who byte) send {
	o := offer{
		dialects:     []uint16{dialect311},
		capabilities: everyCapability,
		contexts:     []extension{hash, ciphers, signs},
		client:       who,
	}

	return send{step{name: name}, func(ctx context.Context, r *client, c *smbclient.Client) (uint64, error) {
		id := c.NextID

		m, err := c.Negotiate(ctx, o.message(id))
		if err == nil {
			r.keep(c, m)
		}

		return id, err
	}, success}
}

// A signing is a sign-in on its way, or over: the session it is for and its client's side.
type signing struct {
	session *smbclient.Session
	init    *gsstest.NTLMInitiator
}

// An identity begins a sign-in on connection c.
type identity func(r *client, c *smbclient.Client) (signing, error)

// user signs in with the password all users have.
func user(name string) identity {
	return func(r *client, c *smbclient.Client) (signing, error) {
		return signing{c.NewSession(), gsstest.NTLM(name, r.password, r.domain)}, nil
	}
}

// stranger is a user with another password than theirs.
func stranger(name string) identity {
	return func(r *client, c *smbclient.Client) (signing, error) {
		return signing{c.NewSession(), gsstest.NTLM(name, "not "+r.password, r.domain)}, nil
	}
}

// nobody asks for a null session (MS-NLMP 3.2.5.1.2).
func nobody(_ *client, c *smbclient.Client) (signing, error) {
	const anonymous = 0x00000800

	init := gsstest.NTLM("", "", "")
	init.NoMIC = true
	init.Edit = func(a *gsstest.NTLMAuthenticate) {
		a.LM, a.NT = []byte{0}, nil
		a.Flags |= anonymous
	}

	return signing{c.NewSession(), init}, nil
}

// again renews the proof of the session called name, as the user it is of.
func again(name string) identity {
	return func(r *client, _ *smbclient.Client) (signing, error) {
		s := r.sessions[name]
		if s == nil {
			return signing{}, errUnmet
		}

		return signing{s, gsstest.NTLM(name, r.password, r.domain)}, nil
	}
}

// instead signs user in with a session that takes the place of theirs on another connection.
func instead(name string) identity {
	return func(r *client, c *smbclient.Client) (signing, error) {
		old := r.sessions[name]
		if old == nil {
			return signing{}, errUnmet
		}

		s := c.NewSession()
		s.Previous = old.ID

		return signing{s, gsstest.NTLM(name, r.password, r.domain)}, nil
	}
}

// signsIn is the two legs of the sign-in called what, whose session is kept as name.
func signsIn(what, name, answer string, as identity) []send {
	return []send{
		{step{name: what + ", first leg"}, func(ctx context.Context, r *client, c *smbclient.Client) (uint64, error) {
			g, err := as(r, c)
			if err != nil {
				return 0, err
			}

			r.signing[name] = g

			return r.leg(ctx, c, name)
		}, more},
		{step{name: what + ", second leg"}, func(ctx context.Context, r *client, c *smbclient.Client) (uint64, error) {
			if s := r.signing[name].session; s == nil || s.Token == nil {
				return 0, errUnmet
			}

			return r.leg(ctx, c, name)
		}, answer},
	}
}

// leg sends the next message of the sign-in called name. The session is there for later steps once
// the server grants it.
func (r *client) leg(ctx context.Context, c *smbclient.Client, name string) (uint64, error) {
	g, id := r.signing[name], c.NextID

	ms, err := g.session.Step(ctx, g.init)
	r.keep(c, ms...)

	if err != nil || ms[0].Status != 0 {
		return id, err
	}

	r.sessions[name] = g.session

	return id, nil
}

// opening is how connection conn begins in a script that is about something else: user signs in,
// and the session is kept under their name.
//
// decision: every script opens in one way, so the replies are compared in the scripts that test it
// and only have to succeed in the others. Withdraw it if a script opens in another way.
func opening(conn int, name string) []send {
	sends := append([]send{hello(name+"'s connection", byte(conn+1))}, //nolint:gosec // a handful
		signsIn(name+"'s sign-in", name, success, user(name))...)
	for i := range sends {
		sends[i] = opened(sends[i])
	}

	return on(conn, sends...)
}

// opened is s, compared by its status alone.
func opened(s send) send {
	s.opening = true
	return s
}

// ask is a step of one request.
func ask(name, answer string, k call) send {
	return send{step{name: name, waits: k.waits}, k.send, answer}
}

// asItIs is q neither signed nor encrypted.
func asItIs(_ *smbclient.Session, q smbclient.Request) []byte { return smbclient.Encode(q) }

// session is the script of sign-ins and of what a request has to hold to be a session's. No step
// binds a second connection to a session, which the client can't do yet.
func session() script {
	const wrongPassword = "STATUS_LOGON_FAILURE (0xc000006d)"

	alice := connect("alice", pipes)

	unsigned := alice
	unsigned.write = asItIs

	// Nobody has a key that means anything, so a client signs nothing.
	nobodys := connect("nobody", pipes)
	nobodys.write = asItIs

	tampered := alice
	tampered.write = func(s *smbclient.Session, q smbclient.Request) []byte {
		const signatureAt = 48

		msg := s.Encode(q)
		msg[signatureAt] ^= 1

		return msg
	}

	unknown := alice
	unknown.write = func(_ *smbclient.Session, q smbclient.Request) []byte {
		q.Session = 0x0123456789abcdef
		return smbclient.Encode(q)
	}

	return script{"session", nil, slices.Concat(
		on(0, hello("NEGOTIATE", 1)),
		on(0, signsIn("a sign-in", "alice", success, user("alice"))...),
		on(0,
			ask("a signed request", success, alice),
			ask("an unsigned request", denied, unsigned),
			ask("a tampered request", denied, tampered),
			ask("a request of no session", noSession, unknown)),
		on(0, signsIn("the sign-in renewed", "alice", success, again("alice"))...),
		on(0,
			ask("a request after it", success, alice),
			ask("LOGOFF", success, call{session: "alice", cmd: cmdLogoff, body: empty}),
			ask("a request after the LOGOFF", noSession, alice)),

		on(1, opened(hello("a second connection", 2))),
		on(1, signsIn("a wrong password", "stranger", wrongPassword, stranger("alice"))...),

		on(2, opened(hello("a third connection", 3))),
		on(2, signsIn("no name", "nobody", success, nobody)...),
		on(2, ask("a request of a null session", success, nobodys)),

		opening(3, "bob"),
		on(4, opened(hello("a connection after bob's", 5))),
		on(4, signsIn("a sign-in in place of bob's", "bob again", success, instead("bob"))...),
		on(3, ask("a request of the session replaced", noSession, connect("bob", pipes))),
	)}
}

// sealed is the script of a session whose client encrypts all it sends once signed in: a request,
// a chain, a renewed sign-in, a request that waits, and its cancellation.
func sealed() script {
	steps := slices.Concat(on(0, hello("NEGOTIATE", 1)), on(0, signsIn("the sign-in", "alice", success, user("alice"))...))

	last := &steps[len(steps)-1]
	signed := last.do
	last.do = func(ctx context.Context, r *client, c *smbclient.Client) (uint64, error) {
		id, err := signed(ctx, r, c)
		if s := r.sessions["alice"]; s != nil {
			s.Seal = true
		}

		return id, err
	}

	plain := connect("alice", pipes)
	plain.write = func(s *smbclient.Session, q smbclient.Request) []byte {
		signs := *s
		signs.Seal = false

		return signs.Encode(q)
	}

	first := connect("alice", files)
	first.credits = 2 // the chain's

	return script{"sealed", nil, slices.Concat(
		steps,
		on(0,
			ask("a request", success, first),
			send{step{name: "a chain, first request"}, chain(openRoot("alice", files), shut("alice", previous)), success},
			send{step{name: "a chain, second request"}, nil, success}),
		on(0, signsIn("the sign-in renewed", "alice", success, again("alice"))...),
		on(0,
			ask("CREATE", success, openRoot("alice", files)),
			ask("a request that waits", cancelled, watch("alice", files)),
			send{step{name: "CANCEL"}, cancel("alice"), absent},
			ask("a request that is not encrypted", success, plain)),
	)}
}

// tree is the script of connecting to shares.
func tree() script {
	const (
		noShare = "STATUS_BAD_NETWORK_NAME (0xc00000cc)"
		noTree  = "STATUS_NETWORK_NAME_DELETED (0xc00000c9)"
	)

	return script{"tree", nil, slices.Concat(
		opening(0, "alice"),
		on(0,
			ask("a share", success, connect("alice", files)),
			ask("the share of pipes", success, connect("alice", pipes)),
			ask("a share there is not", noShare, connect("alice", "nothing")),
			ask("a share to read", success, connect("alice", readOnly)),
			ask("TREE_DISCONNECT", success, disconnect("alice", files)),
			ask("a request after it", noTree, disconnect("alice", files))),
		opening(1, "bob"),
		on(1, ask("a share of another's", denied, connect("bob", notBobs))),
	)}
}
