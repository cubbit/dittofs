package metadata

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"net/netip"
	"reflect"
	"strings"
	"testing"
	"time"

	authsid "github.com/cubbit/dittofs/pkg/auth/sid"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/codec"
)

var (
	jid  = [16]byte{0: 0xDD, 15: 0x0E}
	jrec = journalRecord{
		Node:   entity.NodeID{0: 0xEE, 15: 0x0F},
		Device: "/j1",
	}
	pid   = entity.PrincipalID{0: 0xAA, 15: 0x01}
	gid   = entity.PrincipalID{0: 0xBB, 15: 0x02}
	sid   = entity.ShareID{0: 0xCC, 15: 0x03}
	group = entity.Principal{Kind: entity.PrincipalGroup, ID: gid}
	// mark is a provisioning mark, and markHex its encoding after a
	// record's other fields: present, source "s", declaring name "staff",
	// revision 3 and the hash.
	mark    = entity.Managed{Source: "s", Name: "staff", Revision: 3, Hash: [32]byte{31: 7}}
	markHex = "01" + "0173" + "057374616666" + "0000000000000003" + strings.Repeat("00", 31) + "07"
)

// sidBytes is the binary form of the SID s spells.
func sidBytes(s string) string {
	var b bytes.Buffer
	authsid.EncodeSID(&b, authsid.ParseSIDMust(s))
	return b.String()
}

// krbRow is a decoded protocol-ID row: its principal and the SID it is
// linked for.
type krbRow struct {
	P      entity.Principal
	Linked string
}

// codecCase is one entity, its encoding pinned, and a decoder of it.
type codecCase struct {
	name   string
	value  any
	enc    []byte
	golden string
	dec    func([]byte) (any, error)
}

func codecCases() []codecCase {
	user := entity.User{
		Principal:  entity.Principal{Kind: entity.PrincipalUser, ID: pid},
		Name:       "alice",
		IDs:        entity.ProtocolIDs{{Scheme: entity.SchemeUID, Value: "1000"}},
		Primary:    group,
		Disabled:   true,
		Password:   entity.SecretRef{15: 9},
		NTHash:     entity.SecretRef{15: 8},
		Email:      "a@x",
		Role:       entity.RoleAdmin,
		NotBefore:  time.Unix(1_800_000_000, 0).UTC(),
		MustChange: true,
		Generation: 5,
		Position:   11,
		Deleted:    true,
	}
	userHex := "01" + "05616c696365" + "01" + "0104" + "31303030" + "02" + "bb000000000000000000000000000002" + "01" +
		"00000000000000000000000000000009" + "00000000000000000000000000000008" +
		"03614078" + "03" + "000000006b49d200" + "01" + "0000000000000005" + "000000000000000b" + "01"
	managedUser := user
	managedUser.Managed = mark
	gidID := entity.ProtocolID{Scheme: entity.SchemeGID, Value: "100"}
	linkedKrb := entity.ProtocolID{Scheme: entity.SchemeKerberos, Value: "a@R", Linked: sidBytes("S-1-5-21-1-2-3-1104")}
	unlinkedKrb := entity.ProtocolID{Scheme: entity.SchemeKerberos, Value: "a@R"}
	linkedUser := entity.User{Principal: entity.Principal{Kind: entity.PrincipalUser, ID: pid}, Name: "b", IDs: entity.ProtocolIDs{linkedKrb}}
	grp := entity.Group{Principal: group, Name: "staff", Generation: 2, Position: 12, Deleted: true}
	groupHex := "057374616666" + "00" + "0000000000000002" + "000000000000000c" + "01"
	managedGrp := grp
	managedGrp.Managed = mark
	share := entity.Share{ID: sid, Name: "Photos", Path: "/photos", Root: entity.FileID{15: 7}, Tag: 9,
		Fold: entity.FoldUpcase, Names: entity.NamesWindows, DigestKey: [32]byte{31: 0x5A}, Generation: 4, Position: 13}
	shareHex := "0650686f746f73" + "072f70686f746f73" + "00000000000000000000000000000007" +
		"00000002" + "02" + "000000000000000000000000000000000000000000000000000000000000005a" + "00000009" + "0000000000000004" + "000000000000000d"
	managedShare := share
	managedShare.Managed = mark
	grant := entity.ShareGrant{Share: sid, Principal: group, Access: entity.AccessReadWrite, Version: 3}
	grantHex := "02" + "02" + "0000000000000003"
	managedGrant := grant
	managedGrant.Managed = mark
	policy := entity.ExportPolicy{
		Share:         sid,
		Flavors:       []entity.AuthFlavor{entity.FlavorKerberos, entity.FlavorSys},
		MinProof:      entity.ProofTicket,
		MinProtection: entity.ProtectionIntegrity,
		ReadOnly:      true,
		Clients: []entity.ClientRule{
			{Match: entity.ClientMatch{CIDR: netip.MustParsePrefix("10.0.0.0/8")}, Access: entity.AccessRead},
			{Match: entity.ClientMatch{Netgroup: "lab"}, Access: entity.AccessReadWrite},
		},
		Squash:     entity.SquashRoot,
		Anonymous:  entity.Everyone,
		SMB:        entity.SMBEncrypt | entity.SMBHidden,
		Version:    4,
		ManageGIDs: true,
	}
	ng := entity.Netgroup{Name: "lab", Members: []string{"a.example", "10.1.0.0/16"}, Version: 2}
	in := entity.Installation{ID: [16]byte{15: 1}, Instance: [16]byte{15: 2}, Generation: []byte{5}, MachinePassword: entity.SecretRef{15: 9}, SigningKey: entity.SecretRef{15: 8}}
	in.NTLMOff.Off, in.NTLMOff.Deleted = 6, entity.OperationID{15: 7}
	in.Join = entity.MachineJoin{Joined: true, Account: "H$", Owner: []byte{1}, Delegation: []byte{2}, Names: []string{"a"}}
	in.Join.LastRotation.At, in.Join.LastRotation.Failed = time.Unix(2, 3).UTC(), true
	in.Join.LastRotation.Tag, in.Join.LastRotation.Read, in.Join.LastRotation.Version = 4, 5, 6
	in.Join.LastRotation.Confirmed = time.Unix(7, 0).UTC()
	in.Active = map[entity.Format]uint32{
		entity.FormatStore:    1,
		entity.FormatJournal:  3,
		entity.FormatBlock:    6,
		entity.FormatSettings: 8,
		200:                   7,
	}
	before := in // a version 1 record, written before the IDMap, decodes with an empty one
	in.IDMap = entity.IDMap{DomainSID: "S-1-5-21-1-2-3", PastTable: map[uint32]uint32{11: 2_200_000, 12: 2_400_000}}
	audit := entity.AuditRecord{ID: [16]byte{7: 0xAD}, Time: time.Unix(0, 1_000).UTC(), Actor: group, ActorName: "n", Credential: "k",
		Node: entity.NodeID{15: 1}, Source: "s", Request: []byte("r"),
		Target: entity.ResourceRef{Kind: entity.ResourceShare, ID: []byte{9}}, Before: 1, After: 2, Change: []byte("c"), Outcome: []byte("o")}
	apos := auditPos(audit.Time, audit.ID)
	idem := entity.IdempotencyRecord{Account: group, Key: "k", Digest: [32]byte{31: 1}, Answer: []byte("a"), Expires: time.Unix(8, 9).UTC()}
	nsr := entity.Namespace{ID: entity.NamespaceID{15: 4}, Store: [16]byte{0: 0x5E}, Bound: []byte("b"), Generation: 3}
	alice := entity.Principal{Kind: entity.PrincipalUser, ID: pid}
	sess := entity.Session{ID: [16]byte{15: 0x51}, Account: alice, Refresh: [32]byte{31: 2},
		Created: time.Unix(3, 4).UTC(), Expires: time.Unix(5, 0).UTC(), Revoked: true}
	tok := entity.APIToken{ID: [16]byte{15: 0x52}, Account: alice, Hash: [32]byte{31: 3},
		Created: time.Unix(6, 0).UTC(), Expires: time.Unix(7, 0).UTC()}
	fails := entity.SignInFailures{Count: 3, Last: time.Unix(8, 0).UTC(), Failed: time.Unix(9, 1).UTC(), Nonce: 10}
	op := entity.Operation{ID: entity.OperationID{15: 4}, Kind: "k", Target: entity.ResourceRef{Kind: entity.ResourceUser, ID: []byte{9}},
		Account: group, State: entity.OpFailed, Claim: entity.OpClaim{Node: entity.NodeID{15: 1}, Epoch: 2, Expires: time.Unix(3, 0).UTC()},
		Step: []byte("s"), Params: []byte("p"), Started: time.Unix(4, 0).UTC(), Updated: time.Unix(5, 6).UTC(),
		Error: []byte("e"), Result: []byte("r"), Generation: 7}
	node := entity.Node{ID: entity.NodeID{15: 5}, Address: "a", Roles: entity.NodeRoleProtocol | entity.NodeRoleStorage, Binary: "b",
		Domain: "d", Epoch: 2, Formats: map[entity.Format]entity.VersionRange{2: {Min: 3, Max: 4}, 1: {Min: 1, Max: 1}}, Lapsed: true}
	status := entity.NodeStatus{Node: node.ID, Settings: 1, ShareList: 2, Principals: 3, Claims: 4,
		Refused:        []entity.RefusedRecord{{Record: entity.ResourceRef{Kind: entity.ResourceShare, ID: []byte{9}}, Generation: 5, Error: []byte("e")}},
		RestartPending: []entity.ResourceRef{{Kind: entity.ResourceSetting, ID: []byte{8}}},
		Secrets:        []entity.SecretVersion{{Secret: entity.SecretRef{15: 7}, Version: 6}}, Conditions: []byte("c"),
		Adapters: []entity.AdapterStatus{{Protocol: "smb", State: entity.AdapterServing, Generation: 8, Port: 12445}}}
	unprovisioned := status
	status.Provisioned = entity.ProvisionSource{Name: "s", Revision: 3, Hash: [32]byte{31: 7}}
	portless := unprovisioned
	portless.Adapters = []entity.AdapterStatus{{Protocol: "smb", State: entity.AdapterServing, Generation: 8}}
	oldStatus := unprovisioned
	oldStatus.Adapters = nil
	oldStatusHex := "01" + "0000000000000001" + "0000000000000002" + "0000000000000003" + "0000000000000004" +
		"01" + "05" + "0109" + "0000000000000005" + "0165" + "01" + "0c" + "0108" +
		"01" + "00000000000000000000000000000007" + "0000000000000006" + "0163"
	set := entity.Setting{Scope: entity.SettingScope{Kind: entity.ScopeInstallation}, Key: "k", Value: []byte("v"), Generation: 6, Schema: 1, Position: 14}
	setHex := "0176" + "0000000000000006" + "00000001" + "000000000000000e"
	managedSet := set
	managedSet.Managed = mark
	nsrHex := "5e000000000000000000000000000000" + "0162" + "0000000000000003"
	managedNsr := nsr
	managedNsr.Managed = mark
	src := entity.ProvisionSource{Name: "s", Revision: 3, Hash: [32]byte{31: 7}}
	row := [2][]byte{{9}, []byte("key")}
	return []codecCase{
		{"user", user, encodeUser(user), "02" + userHex + "00",
			func(b []byte) (any, error) { return decodeUser(pid, b) }},
		{"user managed", managedUser, encodeUser(managedUser), "02" + userHex + markHex,
			func(b []byte) (any, error) { return decodeUser(pid, b) }},
		{"user before marks", user, mustHex("01" + userHex), "01" + userHex,
			func(b []byte) (any, error) { return decodeUser(pid, b) }},
		{"group", grp, encodeGroup(grp), "02" + groupHex + "00",
			func(b []byte) (any, error) { return decodeGroup(gid, b) }},
		{"group managed", managedGrp, encodeGroup(managedGrp), "02" + groupHex + markHex,
			func(b []byte) (any, error) { return decodeGroup(gid, b) }},
		{"group before marks", grp, mustHex("01" + groupHex), "01" + groupHex,
			func(b []byte) (any, error) { return decodeGroup(gid, b) }},
		{"kind", entity.PrincipalGroup, encodeKind(entity.PrincipalGroup), "0102",
			func(b []byte) (any, error) { return decodeKind(b) }},
		{"id", [16]byte(sid), encodeID(sid), "01" + "cc000000000000000000000000000003",
			func(b []byte) (any, error) { return decodeID(b) }},
		{"principal", group, encodeProtocolRow(group, gidID), "01" + "02" + "bb000000000000000000000000000002",
			func(b []byte) (any, error) { p, _, err := decodeProtocolRow(gidID.Scheme, b); return p, err }},
		{"user linked", linkedUser, encodeUser(linkedUser),
			"02" + "01" + "0162" + "01" + "04" + "03614052" + "1c" + "0105000000000005" + "15000000" + "01000000" + "02000000" + "03000000" + "50040000" +
				"00" + "00000000000000000000000000000000" + "00" + "00000000000000000000000000000000" +
				"00000000000000000000000000000000" + "00" + "00" +
				"0000000000000000" + "00" + "0000000000000000" + "0000000000000000" + "00" + "00",
			func(b []byte) (any, error) { return decodeUser(pid, b) }},
		{"krb row", krbRow{alice, linkedKrb.Linked}, encodeProtocolRow(alice, linkedKrb),
			"01" + "01" + "aa000000000000000000000000000001" + "1c" + "0105000000000005" + "15000000" + "01000000" + "02000000" + "03000000" + "50040000",
			func(b []byte) (any, error) {
				p, linked, err := decodeProtocolRow(entity.SchemeKerberos, b)
				return krbRow{p, linked}, err
			}},
		{"krb row unlinked", krbRow{alice, ""}, encodeProtocolRow(alice, unlinkedKrb),
			"01" + "01" + "aa000000000000000000000000000001" + "00",
			func(b []byte) (any, error) {
				p, linked, err := decodeProtocolRow(unlinkedKrb.Scheme, b)
				return krbRow{p, linked}, err
			}},
		{"share", share, encodeShareInfo(share), "02" + shareHex + "00",
			func(b []byte) (any, error) { return decodeShareInfo(sid, b) }},
		{"share managed", managedShare, encodeShareInfo(managedShare), "02" + shareHex + markHex,
			func(b []byte) (any, error) { return decodeShareInfo(sid, b) }},
		{"share before marks", share, mustHex("01" + shareHex), "01" + shareHex,
			func(b []byte) (any, error) { return decodeShareInfo(sid, b) }},
		{"state", shareState{State: entity.ShareRemoving, Step: 1, Snapshots: entity.SnapshotsDetach},
			encodeState(shareState{State: entity.ShareRemoving, Step: 1, Snapshots: entity.SnapshotsDetach}), "01" + "03" + "01" + "02" + "00",
			func(b []byte) (any, error) { return decodeState(b) }},
		{"state with a cursor", shareState{State: entity.ShareRemoving, Step: 5, Snapshots: entity.SnapshotsDelete, Cursor: []byte{0x24, 7}},
			encodeState(shareState{State: entity.ShareRemoving, Step: 5, Snapshots: entity.SnapshotsDelete, Cursor: []byte{0x24, 7}}),
			"01" + "03" + "05" + "01" + "02" + "2407",
			func(b []byte) (any, error) { return decodeState(b) }},
		{"rm row", stepForgotten, encodeRemovalStep(stepForgotten), "01" + "03",
			func(b []byte) (any, error) { return decodeRemovalStep(b) }},
		{"grant", grant, encodeGrant(grant), "02" + grantHex + "00",
			func(b []byte) (any, error) { return decodeGrant(sid, gid, b) }},
		{"grant managed", managedGrant, encodeGrant(managedGrant), "02" + grantHex + markHex,
			func(b []byte) (any, error) { return decodeGrant(sid, gid, b) }},
		{"grant before marks", grant, mustHex("01" + grantHex), "01" + grantHex,
			func(b []byte) (any, error) { return decodeGrant(sid, gid, b) }},
		{"policy", policy, encodePolicy(policy),
			"01" + "02" + "0302" + "03" + "01" + "01" + "02" +
				"01" + "05" + "0a00000008" + "01" +
				"02" + "036c6162" + "02" +
				"01" + "03" + "00000000000000000000000000000003" + "03" + "0000000000000004" + "01",
			func(b []byte) (any, error) { return decodePolicy(sid, b) }},
		{"netgroup", ng, encodeNetgroup(ng),
			"01" + "02" + "09612e6578616d706c65" + "0b31302e312e302e302f3136" + "0000000000000002",
			func(b []byte) (any, error) { return decodeNetgroup("lab", b) }},
		{"installation", in, encodeInstallation(in),
			"02" + "00000000000000000000000000000001" + "00000000000000000000000000000002" + "0105" +
				"0000000000000006" + "00000000000000000000000000000007" + "00000000000000000000000000000009" +
				"00000000000000000000000000000008" +
				"01" + "024824" + "0101" + "0102" + "01" + "0161" +
				"0000000000000002" + "00000003" + "01" + "00000004" + "00000005" + "0000000000000006" +
				"0000000000000007" + "00000000" +
				"0e532d312d352d32312d312d322d33" + "02" + "0000000b002191c0" + "0000000c00249f00" +
				"05" + "0100000001" + "0200000003" + "0300000006" + "0400000008" + "c800000007",
			func(b []byte) (any, error) { return decodeInstallation(b) }},
		{"installation before its IDMap", before, mustHex("01" + "00000000000000000000000000000001" + "00000000000000000000000000000002" + "0105" +
			"0000000000000006" + "00000000000000000000000000000007" + "00000000000000000000000000000009" +
			"00000000000000000000000000000008" +
			"01" + "024824" + "0101" + "0102" + "01" + "0161" +
			"0000000000000002" + "00000003" + "01" + "00000004" + "00000005" + "0000000000000006" +
			"0000000000000007" + "00000000" +
			"05" + "0100000001" + "0200000003" + "0300000006" + "0400000008" + "c800000007"),
			"01" + "00000000000000000000000000000001" + "00000000000000000000000000000002" + "0105" +
				"0000000000000006" + "00000000000000000000000000000007" + "00000000000000000000000000000009" +
				"00000000000000000000000000000008" +
				"01" + "024824" + "0101" + "0102" + "01" + "0161" +
				"0000000000000002" + "00000003" + "01" + "00000004" + "00000005" + "0000000000000006" +
				"0000000000000007" + "00000000" +
				"05" + "0100000001" + "0200000003" + "0300000006" + "0400000008" + "c800000007",
			func(b []byte) (any, error) { return decodeInstallation(b) }},
		{"audit", audit, encodeAudit(audit),
			"01" + "02" + "bb000000000000000000000000000002" + "016e" + "016b" + "00000000000000000000000000000001" + "0173" + "0172" +
				"05" + "0109" + "0000000000000001" + "0000000000000002" + "0163" + "016f",
			func(b []byte) (any, error) { return decodeAudit(apos, b) }},
		{"idempotency", idem, encodeIdempotency(idem),
			"01" + "0000000000000000000000000000000000000000000000000000000000000001" + "0161" +
				"0000000000000008" + "00000009",
			func(b []byte) (any, error) { return decodeIdempotency(group, "k", b) }},
		{"operation", op, encodeOperation(op),
			"01" + "016b" + "08" + "0109" + "02" + "bb000000000000000000000000000002" + "04" +
				"00000000000000000000000000000001" + "0000000000000002" + "0000000000000003" + "00000000" +
				"0173" + "0170" + "0000000000000004" + "00000000" + "0000000000000005" + "00000006" +
				"0165" + "0172" + "0000000000000007",
			func(b []byte) (any, error) { return decodeOperation(op.ID, b) }},
		{"node", node, encodeNode(node),
			"01" + "0161" + "03" + "0162" + "0164" + "0000000000000002" + "02" +
				"01" + "00000001" + "00000001" + "02" + "00000003" + "00000004" + "01",
			func(b []byte) (any, error) { return decodeNode(node.ID, b) }},
		{"node status", status, encodeNodeStatus(status),
			"04" + oldStatusHex[2:] + "01" + "03736d62" + "02" + "0000000000000008" + "0000309d" +
				"0173" + "0000000000000003" + strings.Repeat("00", 31) + "07",
			func(b []byte) (any, error) { return decodeNodeStatus(node.ID, b) }},
		{"node status before provisioning", unprovisioned, mustHex("03" + oldStatusHex[2:] + "01" + "03736d62" + "02" + "0000000000000008" + "0000309d"),
			"03" + oldStatusHex[2:] + "01" + "03736d62" + "02" + "0000000000000008" + "0000309d",
			func(b []byte) (any, error) { return decodeNodeStatus(node.ID, b) }},
		{"node status before ports", portless, mustHex("02" + oldStatusHex[2:] + "01" + "03736d62" + "02" + "0000000000000008"),
			"02" + oldStatusHex[2:] + "01" + "03736d62" + "02" + "0000000000000008",
			func(b []byte) (any, error) { return decodeNodeStatus(node.ID, b) }},
		{"node status before adapters", oldStatus, mustHex(oldStatusHex), oldStatusHex,
			func(b []byte) (any, error) { return decodeNodeStatus(node.ID, b) }},
		{"counter", uint64(7), encodeCounter(7), "01" + "0000000000000007",
			func(b []byte) (any, error) { return decodeCounter(b) }},
		{"setting", set, encodeSetting(set), "02" + setHex + "00",
			func(b []byte) (any, error) { return decodeSetting(set.Scope, "k", b) }},
		{"setting managed", managedSet, encodeSetting(managedSet), "02" + setHex + markHex,
			func(b []byte) (any, error) { return decodeSetting(set.Scope, "k", b) }},
		{"setting before marks", set, mustHex("01" + setHex), "01" + setHex,
			func(b []byte) (any, error) { return decodeSetting(set.Scope, "k", b) }},
		{"provision source", src, encodeProvisionSource(src), "01" + "0000000000000003" + strings.Repeat("00", 31) + "07",
			func(b []byte) (any, error) { return decodeProvisionSource("s", b) }},
		{"managed row", row, encodeManagedRow(row[0], row[1]), "01" + "0109" + "036b6579",
			func(b []byte) (any, error) { id, key, err := decodeManagedRow(b); return [2][]byte{id, key}, err }},
		{"journal index", jid, encodeJournalIndex(jid), "01" + "dd00000000000000000000000000000e",
			func(b []byte) (any, error) {
				return decodeJournalIndex(b)
			}},
		{"journal", jrec, encodeJournal(jrec), "01" + "ee00000000000000000000000000000f" + "03" + "2f6a31",
			func(b []byte) (any, error) {
				return decodeJournal(b)
			}},
		{"namespace", nsr, encodeNamespace(nsr), "02" + nsrHex + "00",
			func(b []byte) (any, error) { return decodeNamespace(nsr.ID, b) }},
		{"namespace managed", managedNsr, encodeNamespace(managedNsr), "02" + nsrHex + markHex,
			func(b []byte) (any, error) { return decodeNamespace(nsr.ID, b) }},
		{"namespace before marks", nsr, mustHex("01" + nsrHex), "01" + nsrHex,
			func(b []byte) (any, error) { return decodeNamespace(nsr.ID, b) }},
		{"session", sess, encodeSession(sess),
			"01" + "01" + "aa000000000000000000000000000001" +
				"0000000000000000000000000000000000000000000000000000000000000002" +
				"0000000000000003" + "00000004" + "0000000000000005" + "00000000" + "01",
			func(b []byte) (any, error) { return decodeSession(sess.ID, b) }},
		{"api token", tok, encodeToken(tok),
			"01" + "01" + "aa000000000000000000000000000001" +
				"0000000000000000000000000000000000000000000000000000000000000003" +
				"0000000000000006" + "00000000" + "0000000000000007" + "00000000",
			func(b []byte) (any, error) { return decodeToken(tok.ID, b) }},
		{"sign-in failures", fails, encodeSignIn(fails),
			"01" + "00000003" + "0000000000000008" + "00000000" + "0000000000000009" + "00000001" + "000000000000000a",
			func(b []byte) (any, error) { return decodeSignIn(b) }},
	}
}

func TestCodecs(t *testing.T) {
	for _, c := range codecCases() {
		t.Run(c.name, func(t *testing.T) {
			if got := hex.EncodeToString(c.enc); got != c.golden {
				t.Errorf("encoding\n got %s\nwant %s", got, c.golden)
			}
			got, err := c.dec(c.enc)
			if err != nil || !reflect.DeepEqual(got, c.value) {
				t.Fatalf("round trip: %+v, %v", got, err)
			}
			if _, err := c.dec(append([]byte{0xff}, c.enc[1:]...)); !errors.Is(err, codec.ErrVersion) {
				t.Errorf("unknown version: %v", err)
			}
			if _, err := c.dec(append(c.enc, 0)); !errors.Is(err, codec.ErrTrailing) {
				t.Errorf("trailing byte: %v", err)
			}
			for n := range len(c.enc) {
				if _, err := c.dec(c.enc[:n]); err == nil {
					t.Errorf("truncated to %d bytes: decoded", n)
				}
			}
		})
	}
}

// Each SMB flag keeps the bit a stored policy holds it in, so a record
// written with the first three alone reads with guest access and access-based
// enumeration off.
func TestPolicySMBFlagBits(t *testing.T) {
	for _, c := range []struct {
		stored uint8
		want   entity.SMBShareFlags
	}{
		{0x00, 0},
		{0x01, entity.SMBEncrypt},
		{0x02, entity.SMBHidden},
		{0x04, entity.SMBContinuouslyAvailable},
		{0x07, entity.SMBEncrypt | entity.SMBHidden | entity.SMBContinuouslyAvailable},
		{0x08, entity.SMBGuest},
		{0x10, entity.SMBAccessBasedEnumeration},
	} {
		got, err := decodePolicy(sid, encodePolicy(entity.ExportPolicy{SMB: entity.SMBShareFlags(c.stored)}))
		if err != nil || got.SMB != c.want {
			t.Errorf("a policy stored with SMB flags %#02x reads flags %#02x, %v; want %#02x", c.stored, got.SMB, err, c.want)
		}
	}
}

func TestPolicyUnknownMatchTag(t *testing.T) {
	b := codec.NewWriter(v1).Len(0).Uint8(0).Uint8(0).Bool(false).Len(1).Uint8(9).Encode()
	if _, err := decodePolicy(sid, b); !errors.Is(err, errMalformed) {
		t.Errorf("unknown tag: %v", err)
	}
}

func TestUserUnknownRole(t *testing.T) {
	b := encodeUser(entity.User{Principal: entity.Principal{Kind: entity.PrincipalUser}, Name: "u", Role: entity.APIRole(200)})
	if _, err := decodeUser(entity.PrincipalID{}, b); !errors.Is(err, errMalformed) {
		t.Errorf("user with role byte 200: %v, want %v", err, errMalformed)
	}
	b = encodeUser(entity.User{Principal: entity.Principal{Kind: entity.PrincipalGroup}, Name: "u"})
	if _, err := decodeUser(entity.PrincipalID{}, b); !errors.Is(err, errMalformed) {
		t.Errorf("user record of kind group: %v, want %v", err, errMalformed)
	}
}

// A krb spelling stored with a SID that is not a domain account's, malformed
// or well formed, is refused in the record and in the row, never read as
// some other link.
func TestKrbLinkedRefused(t *testing.T) {
	good := sidBytes("S-1-5-21-1-2-3-1104")
	var sixteen bytes.Buffer // S-1-5-21-1-2-3-1104 and eleven more sub-authorities, past the fifteen a SID holds
	s := authsid.ParseSIDMust("S-1-5-21-1-2-3-1104-1-2-3-4-5-6-7-8-9-10")
	s.SubAuthorities = append(s.SubAuthorities, 11)
	s.SubAuthorityCount++
	authsid.EncodeSID(&sixteen, s)
	for name, linked := range map[string]string{
		"cut short":               good[:len(good)-1],
		"a byte past it":          good + "\x00",
		"revision 0":              "\x00" + good[1:],
		"16 sub-authorities":      sixteen.String(),
		"4 sub-authorities":       sidBytes("S-1-5-21-1-2-3"),
		"6 sub-authorities":       sidBytes("S-1-5-21-1-2-3-4-1104"),
		"authority 1":             sidBytes("S-1-1-21-1-2-3-1104"),
		"not 21":                  sidBytes("S-1-5-22-1-2-3-1104"),
		"Everyone":                sidBytes("S-1-1-0"),
		"BUILTIN\\Administrators": sidBytes("S-1-5-32-544"),
	} {
		id := entity.ProtocolID{Scheme: entity.SchemeKerberos, Value: "a@R", Linked: linked}
		if _, err := decodeUser(pid, encodeUser(entity.User{Name: "b", IDs: entity.ProtocolIDs{id}})); !errors.Is(err, errMalformed) {
			t.Errorf("%s: user record decode = %v, want %v", name, err, errMalformed)
		}
		if _, _, err := decodeProtocolRow(id.Scheme, encodeProtocolRow(group, id)); !errors.Is(err, errMalformed) {
			t.Errorf("%s: krb row decode = %v, want %v", name, err, errMalformed)
		}
	}
}

func TestAuditUnknownKind(t *testing.T) {
	a := entity.AuditRecord{Target: entity.ResourceRef{Kind: entity.ResourceSession + 1}}
	if _, err := decodeAudit(auditPos(a.Time, a.ID), encodeAudit(a)); !errors.Is(err, errMalformed) {
		t.Errorf("audit record targeting kind %d: %v, want %v", a.Target.Kind, err, errMalformed)
	}
}

// Each control-plane decoder, on any bytes, either decodes a value that is
// written again to bytes decoding to the same value, or fails with a named
// error.
func FuzzControlPlaneValues(f *testing.F) {
	decoders := map[string]func([]byte) (any, error){}
	for _, c := range append(codecCases(), fileCodecCases()...) {
		switch c.name {
		case "user", "user linked", "group", "share", "setting", "quota", "installation", "audit", "idempotency", "namespace",
			"session", "api token", "sign-in failures", "operation", "node", "node status", "node status before adapters", "node status before ports", "state",
			"user managed", "group managed", "share managed", "grant", "grant managed", "setting managed", "quota managed",
			"namespace managed", "provision source", "managed row", "node status before provisioning":
			decoders[c.name] = c.dec
			f.Add(c.enc)
			f.Add(c.enc[:len(c.enc)/2])
			f.Add(append(bytes.Clone(c.enc), 0))
		}
	}
	encoders := map[string]func(any) []byte{
		"user":                            func(v any) []byte { return encodeUser(v.(entity.User)) },
		"user linked":                     func(v any) []byte { return encodeUser(v.(entity.User)) },
		"user managed":                    func(v any) []byte { return encodeUser(v.(entity.User)) },
		"group managed":                   func(v any) []byte { return encodeGroup(v.(entity.Group)) },
		"share managed":                   func(v any) []byte { return encodeShareInfo(v.(entity.Share)) },
		"grant":                           func(v any) []byte { return encodeGrant(v.(entity.ShareGrant)) },
		"grant managed":                   func(v any) []byte { return encodeGrant(v.(entity.ShareGrant)) },
		"setting managed":                 func(v any) []byte { return encodeSetting(v.(entity.Setting)) },
		"quota managed":                   func(v any) []byte { return encodeQuota(v.(entity.Quota)) },
		"namespace managed":               func(v any) []byte { return encodeNamespace(v.(entity.Namespace)) },
		"provision source":                func(v any) []byte { return encodeProvisionSource(v.(entity.ProvisionSource)) },
		"managed row":                     func(v any) []byte { r := v.([2][]byte); return encodeManagedRow(r[0], r[1]) },
		"group":                           func(v any) []byte { return encodeGroup(v.(entity.Group)) },
		"share":                           func(v any) []byte { return encodeShareInfo(v.(entity.Share)) },
		"setting":                         func(v any) []byte { return encodeSetting(v.(entity.Setting)) },
		"operation":                       func(v any) []byte { return encodeOperation(v.(entity.Operation)) },
		"node":                            func(v any) []byte { return encodeNode(v.(entity.Node)) },
		"node status":                     func(v any) []byte { return encodeNodeStatus(v.(entity.NodeStatus)) },
		"node status before adapters":     func(v any) []byte { return encodeNodeStatus(v.(entity.NodeStatus)) },
		"node status before ports":        func(v any) []byte { return encodeNodeStatus(v.(entity.NodeStatus)) },
		"node status before provisioning": func(v any) []byte { return encodeNodeStatus(v.(entity.NodeStatus)) },
		"quota":                           func(v any) []byte { return encodeQuota(v.(entity.Quota)) },
		"installation":                    func(v any) []byte { return encodeInstallation(v.(entity.Installation)) },
		"audit":                           func(v any) []byte { return encodeAudit(v.(entity.AuditRecord)) },
		"idempotency":                     func(v any) []byte { return encodeIdempotency(v.(entity.IdempotencyRecord)) },
		"namespace":                       func(v any) []byte { return encodeNamespace(v.(entity.Namespace)) },
		"session":                         func(v any) []byte { return encodeSession(v.(entity.Session)) },
		"api token":                       func(v any) []byte { return encodeToken(v.(entity.APIToken)) },
		"sign-in failures":                func(v any) []byte { return encodeSignIn(v.(entity.SignInFailures)) },
		"state":                           func(v any) []byte { return encodeState(v.(shareState)) },
	}
	f.Fuzz(func(t *testing.T, b []byte) {
		for name, dec := range decoders {
			v, err := dec(b)
			if err != nil {
				if !errors.Is(err, codec.ErrVersion) && !errors.Is(err, codec.ErrTruncated) &&
					!errors.Is(err, codec.ErrTrailing) && !errors.Is(err, errMalformed) {
					t.Errorf("%s %x: unnamed error %v", name, b, err)
				}
				continue
			}
			if again, err := dec(encoders[name](v)); err != nil || !reflect.DeepEqual(again, v) {
				t.Errorf("%s %x: decoded %+v, written again %+v, %v", name, b, v, again, err)
			}
		}
	})
}

func mustHex(h string) []byte {
	b, err := hex.DecodeString(h)
	if err != nil {
		panic(err)
	}
	return b
}

// A node status naming an adapter state no AdapterState names is refused,
// never read as some other state.
func TestNodeStatusUnknownAdapterState(t *testing.T) {
	for _, st := range []entity.AdapterState{0, entity.AdapterStopped + 1} {
		b := encodeNodeStatus(entity.NodeStatus{Adapters: []entity.AdapterStatus{{Protocol: "nfs", State: st}}})
		if _, err := decodeNodeStatus(entity.NodeID{}, b); !errors.Is(err, errMalformed) {
			t.Errorf("adapter state %d: %v, want %v", st, err, errMalformed)
		}
	}
}

// A node status naming an adapter's port above 65535 is refused, never read
// as the port its low 16 bits name.
func TestNodeStatusPortOutOfRange(t *testing.T) {
	b := encodeNodeStatus(entity.NodeStatus{Adapters: []entity.AdapterStatus{{Protocol: "nfs", State: entity.AdapterServing, Port: 1}}})
	// The port's four bytes are the last that read 1: the zero provisioning
	// source after them is all zeros.
	binary.BigEndian.PutUint32(b[bytes.LastIndex(b, binary.BigEndian.AppendUint32(nil, 1)):], 1<<16+1)
	if _, err := decodeNodeStatus(entity.NodeID{}, b); !errors.Is(err, errMalformed) {
		t.Errorf("adapter port %d: %v, want %v", 1<<16+1, err, errMalformed)
	}
}
