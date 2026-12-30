package directory_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cubbit/dittofs/internal/identity/directory"
	"github.com/cubbit/dittofs/pkg/identity/identitytest"
	"github.com/cubbit/dittofs/pkg/sim"
	"github.com/cubbit/dittofs/pkg/vfs/vfserr"
)

const base = "DC=corp,DC=example"

// env is a client over an in-memory directory.
type env struct {
	d     *identitytest.Directory
	clock *sim.TestClock
	rec   directory.Record
	pw    []byte
	logs  *bytes.Buffer
}

func newEnv(t *testing.T) *env {
	t.Helper()
	d := identitytest.NewDirectory(base)
	name, pw := d.Account()
	return &env{
		d:     d,
		clock: sim.NewTestClock(time.Date(2026, 11, 19, 12, 0, 0, 0, time.UTC)),
		rec:   directory.Record{Address: "ldaps://dc.corp.example", Base: base, BindName: name, Realm: "CORP.EXAMPLE"},
		pw:    pw,
		logs:  &bytes.Buffer{},
	}
}

// client is a client of e.rec through dial, logged into e.logs.
func (e *env) client(dial directory.Dialer) *directory.Client {
	pw := e.pw
	log := slog.New(slog.NewTextHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	return directory.NewClient(e.rec, dial, func(context.Context) ([]byte, error) { return pw, nil }, e.clock, log)
}

// faulty wraps e's directory in a fault wrapper running rules.
func (e *env) faulty(t *testing.T, rules ...sim.Rule) *identitytest.FaultyDirectory {
	t.Helper()
	sched, err := sim.NewSchedule(1, e.clock, rules...)
	if err != nil {
		t.Fatal(err)
	}
	return identitytest.NewFaultyDirectory(e.d.Dial, sched)
}

// Every value placed in a filter is escaped: a name holding a filter's
// special characters finds its own entry only, beside the entries it would
// match unescaped, and a SID or GUID holding them finds its own.
func TestLookupIsExact(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	guid := []byte("*()\\\x00guid-bytes-x")
	dns := map[string]string{}
	for _, name := range []string{"*", "ab*", "abc", `p(q)`, "pq", `x)(y`, `back\slash`, `back\5cslash`} {
		var attrs map[string][][]byte
		if name == "ab*" {
			attrs = map[string][][]byte{"objectGUID": {guid}}
		}
		dns[name] = e.d.AddUser(t, name, attrs)
	}
	c := e.client(e.d.Dial)
	for name, dn := range dns {
		a, ok, err := c.Lookup(ctx, directory.ByUserName, []byte(name))
		if err != nil || !ok || a.DN != dn || a.Name != name {
			t.Errorf("Lookup(%q) = %q %q, %v, %v; want only %q", name, a.DN, a.Name, ok, err, dn)
		}
	}
	a, ok, err := c.Lookup(ctx, directory.ByEntryID, guid)
	if err != nil || !ok || a.DN != dns["ab*"] {
		t.Errorf("Lookup by a GUID holding *()\\ and NUL = %q, %v, %v; want %q", a.DN, ok, err, dns["ab*"])
	}
	sidOf, _, err := c.Lookup(ctx, directory.ByUserName, []byte("abc"))
	if err != nil {
		t.Fatal(err)
	}
	a, ok, err = c.Lookup(ctx, directory.BySID, sidOf.SID)
	if err != nil || !ok || a.DN != dns["abc"] {
		t.Errorf("Lookup by abc's SID = %q, %v, %v; want %q", a.DN, ok, err, dns["abc"])
	}
	if a, ok, err := c.Lookup(ctx, directory.ByUserName, []byte("nobody")); err != nil || ok {
		t.Errorf("Lookup(nobody) = %q, %v, %v; want no entry and no error", a.DN, ok, err)
	}
}

// A SID or an entry ID is looked up under the naming context, as LookupSIDs
// looks a SID up, so an entry outside the record's base answers it, while a
// name is looked up under the base alone.
func TestLookupBySIDOrEntryIDUnderTheNamingContext(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	dn := e.d.AddUser(t, "alice", nil)
	a, ok, err := e.client(e.d.Dial).Lookup(ctx, directory.ByUserName, []byte("alice"))
	if err != nil || !ok {
		t.Fatalf("Lookup(alice) under the naming context = %v, %v", ok, err)
	}
	// A base that holds no entry but its own, as the in-memory directory
	// holds no organizational unit.
	e.rec.Base = e.d.AddGroup(t, "people", nil)
	c := e.client(e.d.Dial)
	if _, ok, err := c.Lookup(ctx, directory.ByUserName, []byte("alice")); err != nil || ok {
		t.Errorf("Lookup(alice) under base %s = %v, %v; want no entry: alice is outside it", e.rec.Base, ok, err)
	}
	if b, ok, err := c.Lookup(ctx, directory.BySID, a.SID); err != nil || !ok || b.DN != dn {
		t.Errorf("Lookup by alice's SID under base %s = %q, %v, %v; want %q", e.rec.Base, b.DN, ok, err, dn)
	}
	if b, ok, err := c.Lookup(ctx, directory.ByEntryID, a.EntryID); err != nil || !ok || b.DN != dn {
		t.Errorf("Lookup by alice's entry ID under base %s = %q, %v, %v; want %q", e.rec.Base, b.DN, ok, err, dn)
	}
	if got, err := c.LookupSIDs(ctx, [][]byte{a.SID}); err != nil || len(got) != 1 || got[0].DN != dn {
		t.Errorf("LookupSIDs(alice's SID) under base %s = %v, %v; want %q", e.rec.Base, dnsOf(got), err, dn)
	}
}

// Two entries answering one name refuse it ErrUnavailable, logged, rather
// than answer either.
func TestLookupAmbiguousIsUnavailable(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	for _, cn := range []string{"dup1", "dup2"} {
		e.d.AddUser(t, cn, map[string][][]byte{"sAMAccountName": {[]byte("dup")}})
	}
	a, ok, err := e.client(e.d.Dial).Lookup(ctx, directory.ByUserName, []byte("dup"))
	if !errors.Is(err, vfserr.ErrUnavailable) || ok {
		t.Errorf("Lookup(dup) held by two entries = %q, %v, %v; want ErrUnavailable", a.DN, ok, err)
	}
	if !strings.Contains(e.logs.String(), "more than one entry") {
		t.Errorf("logs %q, want the ambiguous answer logged", e.logs.String())
	}
}

// A question based outside the naming context, which the directory refuses
// with no such object, is ErrUnavailable, never "no such entry".
func TestLookupOutsideNamingContextIsUnavailable(t *testing.T) {
	e := newEnv(t)
	e.d.AddUser(t, "alice", nil)
	e.rec.Base = "DC=other,DC=example"
	a, ok, err := e.client(e.d.Dial).Lookup(context.Background(), directory.ByUserName, []byte("alice"))
	if !errors.Is(err, vfserr.ErrUnavailable) || ok {
		t.Errorf("Lookup based outside the naming context = %q, %v, %v; want ErrUnavailable", a.DN, ok, err)
	}
}

// A referral, the answer turned into an LDAPResult of code 10 naming
// another host, is ErrUnavailable and dials nothing but the record's address.
func TestLookupReferralIsUnavailableAndNotFollowed(t *testing.T) {
	e := newEnv(t)
	e.d.AddUser(t, "alice", nil)
	referral := fmt.Errorf("%w: ldap://elsewhere.example/DC=corp,DC=example", directory.ErrReferral)
	f := e.faulty(t, sim.Rule{Op: "search", Key: "(&(objectClass=user)(sAMAccountName=alice))", Action: sim.FaultAction{Err: referral}})
	a, ok, err := e.client(f.Dial).Lookup(context.Background(), directory.ByUserName, []byte("alice"))
	if !errors.Is(err, vfserr.ErrUnavailable) || ok {
		t.Errorf("Lookup answered by a referral = %q, %v, %v; want ErrUnavailable", a.DN, ok, err)
	}
	if got := f.Dials(); !slices.Equal(got, []string{e.rec.Address}) {
		t.Errorf("dials %v, want only the record's %s", got, e.rec.Address)
	}
}

// A subtree question over the naming context, which the directory answers
// with the entry and the partitions' continuation references, answers the
// entry: the references are ignored, not refused.
func TestLookupIgnoresContinuationReferences(t *testing.T) {
	e := newEnv(t)
	dn := e.d.AddUser(t, "alice", nil)
	a, ok, err := e.client(e.d.Dial).Lookup(context.Background(), directory.ByUserName, []byte("alice"))
	if err != nil || !ok || a.DN != dn {
		t.Errorf("Lookup(alice) over the naming context = %q, %v, %v; want %q", a.DN, ok, err, dn)
	}
}

// Every search the client sends asks for the domain-scope control.
func TestEverySearchSendsDomainScope(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.d.AddUser(t, "alice", nil)
	f := e.faulty(t)
	c := e.client(f.Dial)
	if _, _, err := c.Lookup(ctx, directory.ByUserName, []byte("alice")); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Test(ctx); err != nil {
		t.Fatal(err)
	}
	qs := f.Queries()
	if len(qs) < 4 {
		t.Fatalf("%d queries recorded, want the domain SID's two, the lookup and the test call's", len(qs))
	}
	for _, q := range qs {
		if !q.DomainScope {
			t.Errorf("query %q on %q sent without the domain-scope control", q.Filter, q.Base)
		}
	}
}

// filetime is t as an accountExpires value.
func filetime(t time.Time) []byte {
	return []byte(strconv.FormatInt(t.Unix()*1e7+116444736000000000, 10))
}

// A user's answer carries its enabled state from userAccountControl and
// accountExpires, its mail, SID and objectGUID; a group's its gid.
func TestLookupAnswer(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	now := e.clock.Now()
	guid := []byte("0123456789abcdef")
	for name, attrs := range map[string]map[string][][]byte{
		"off":     {"userAccountControl": {[]byte("514")}},
		"expired": {"accountExpires": {filetime(now.Add(-time.Hour))}},
		"later": {"accountExpires": {filetime(now.Add(time.Hour))}, "mail": {[]byte("later@corp.example")},
			"objectGUID": {guid}, "uidNumber": {[]byte("10001")}, "userAccountControl": {[]byte("512")}},
		"never": {"accountExpires": {[]byte("9223372036854775807")}},
		"zero":  {"accountExpires": {[]byte("0")}},
		"staff": {"objectClass": {[]byte("top"), []byte("group")}, "gidNumber": {[]byte("20000")}},
	} {
		e.d.AddUser(t, name, attrs)
	}
	c := e.client(e.d.Dial)
	for name, want := range map[string]bool{"off": false, "expired": false, "later": true, "never": true, "zero": true} {
		a, ok, err := c.Lookup(ctx, directory.ByUserName, []byte(name))
		if err != nil || !ok || a.Enabled != want || a.Group {
			t.Errorf("Lookup(%s): enabled %v, group %v, %v, %v; want enabled %v, a user", name, a.Enabled, a.Group, ok, err, want)
		}
	}
	a, _, err := c.Lookup(ctx, directory.ByUserName, []byte("later"))
	if err != nil || a.Mail != "later@corp.example" || !bytes.Equal(a.EntryID, guid) || a.UID == nil || *a.UID != 10001 || len(a.SID) != 28 {
		t.Errorf("Lookup(later) = mail %q, entry ID %x, uid %v, SID %x, %v; want later@corp.example, %x, 10001, a domain SID",
			a.Mail, a.EntryID, a.UID, a.SID, err, guid)
	}
	g, ok, err := c.Lookup(ctx, directory.ByGroupName, []byte("staff"))
	if err != nil || !ok || !g.Group || g.GID == nil || *g.GID != 20000 || len(g.SID) == 0 {
		t.Errorf("Lookup(group staff) = group %v, gid %v, SID %x, %v, %v; want a group, gid 20000, a SID", g.Group, g.GID, g.SID, ok, err)
	}
}

// An entry holds a name only when a value of the attribute searched equals it
// as RFC 18 §4.6 compares names, whichever attribute the record names; an
// entry answered without that attribute, and a question by another key, are
// left as the directory matched them.
func TestMisnamed(t *testing.T) {
	ad, posix := directory.Record{}, directory.Record{Schema: directory.SchemaRFC2307}
	upn := directory.Record{UserNameAttr: "userPrincipalName"}
	oid := directory.Record{UserNameAttr: "1.2.840.113556.1.4.221"}
	type attrs = map[string][]string
	for _, tc := range []struct {
		name  string
		rec   directory.Record
		by    directory.Key
		value string
		attrs attrs
		want  bool
	}{
		{"the same name", ad, directory.ByUserName, "alice", attrs{"sAMAccountName": {"alice"}}, false},
		{"another case, attribute included", ad, directory.ByUserName, "ALICE", attrs{"samaccountname": {"alice"}}, false},
		{"the Kelvin sign for k", ad, directory.ByUserName, "\u212Aim", attrs{"sAMAccountName": {"kim"}}, false},
		{"the long s for s", ad, directory.ByUserName, "alice\u017F", attrs{"sAMAccountName": {"alices"}}, false},
		{"an accented name, the same", ad, directory.ByUserName, "JOS\u00C9", attrs{"sAMAccountName": {"jos\u00E9"}}, false},
		{"an accent apart", ad, directory.ByUserName, "jose", attrs{"sAMAccountName": {"jos\u00E9"}}, true},
		{"composed and decomposed", ad, directory.ByUserName, "jose\u0301", attrs{"sAMAccountName": {"jos\u00E9"}}, true},
		{"a full-width letter", ad, directory.ByUserName, "\uFF41lice", attrs{"sAMAccountName": {"alice"}}, true},
		{"a machine's name, a full-width $", ad, directory.ByUserName, "build01\uFF04", attrs{"sAMAccountName": {"build01$"}}, true},
		{"a machine's name", ad, directory.ByUserName, "BUILD01$", attrs{"sAMAccountName": {"build01$"}}, false},
		{"a group", ad, directory.ByGroupName, "finance", attrs{"sAMAccountName": {"Finance"}}, false},
		{"a group, an accent apart", posix, directory.ByGroupName, "equipe", attrs{"cn": {"\u00E9quipe"}, "uid": {"equipe"}}, true},
		{"a UPN whose prefix is not the account name", upn, directory.ByUserName, "alice.smith@corp.example",
			attrs{"userPrincipalName": {"Alice.Smith@corp.example"}, "sAMAccountName": {"asmith"}}, false},
		{"a UPN, an accent apart", upn, directory.ByUserName, "jose@corp.example",
			attrs{"userPrincipalName": {"jos\u00E9@corp.example"}, "sAMAccountName": {"jose@corp.example"}}, true},
		{"a second uid", posix, directory.ByUserName, "asmith", attrs{"uid": {"alice", "asmith"}}, false},
		{"neither uid", posix, directory.ByUserName, "jose", attrs{"uid": {"jos\u00E9", "joseph"}, "cn": {"jose"}}, true},
		{"a cn under a language option", posix, directory.ByGroupName, "personnel",
			attrs{"cn": {"staff"}, "cn;lang-fr": {"personnel"}}, false},
		{"an attribute answered under another name", oid, directory.ByUserName, "alice", attrs{"sAMAccountName": {"alice"}}, false},
		{"a uidNumber", posix, directory.ByUID, "1000", attrs{"uid": {"alice"}, "uidNumber": {"1000"}}, false},
	} {
		e := directory.Entry{Attrs: map[string][][]byte{}}
		for k, vs := range tc.attrs {
			for _, v := range vs {
				e.Attrs[k] = append(e.Attrs[k], []byte(v))
			}
		}
		if got := tc.rec.Misnamed(tc.by, []byte(tc.value), e); got != tc.want {
			t.Errorf("%s: Misnamed(%q) over %v = %v, want %v", tc.name, tc.value, tc.attrs, got, tc.want)
		}
	}
}

// Of two entries a directory matches to one name, the one whose own name is
// not equal to it is left out, so the other answers and the question is not
// ambiguous.
func TestLookupLeavesOutAnEntryOfAnotherName(t *testing.T) {
	e := newEnv(t)
	e.rec.UserNameAttr = "uid"
	// The answer's first entry comes back named by its mail: matched as jose,
	// its own name spelled with an accent.
	e.d.AddUser(t, "a1", map[string][][]byte{"uid": {[]byte("jose")}, "mail": {[]byte("jos\u00E9")}})
	want := e.d.AddUser(t, "a2", map[string][][]byte{"uid": {[]byte("jose")}})
	f := e.faulty(t, sim.Rule{Op: "search", Key: "*(uid=jose)*", Action: sim.FaultAction{TearAfter: 1}})
	f.TearAttr("mail", "uid")
	a, ok, err := e.client(f.Dial).Lookup(context.Background(), directory.ByUserName, []byte("jose"))
	if err != nil || !ok || a.DN != want {
		t.Errorf("Lookup(jose) = %q, %v, %v; want %q alone", a.DN, ok, err, want)
	}
}

// A group whose own name is not equal to the name asked is no such entry.
func TestLookupLeavesOutAGroupOfAnotherName(t *testing.T) {
	e := newEnv(t)
	e.rec.GroupNameAttr = "cn"
	e.d.AddGroup(t, "g1", map[string][][]byte{"cn": {[]byte("equipe")}, "mail": {[]byte("\u00E9quipe")}})
	f := e.faulty(t, sim.Rule{Op: "search", Key: "*(cn=equipe)*", Action: sim.FaultAction{TearAfter: 1}})
	f.TearAttr("mail", "cn")
	if a, ok, err := e.client(f.Dial).Lookup(context.Background(), directory.ByGroupName, []byte("equipe")); err != nil || ok {
		t.Errorf("Lookup(equipe) = %q, %v, %v; want no such entry", a.DN, ok, err)
	}
}

// An rfc2307 directory's user is found by uid, and its entry ID is its
// entryUUID.
func TestLookupRFC2307(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.rec.Schema = directory.SchemaRFC2307
	uuid := "4f6e3a2c-9b1d-4c1e-8f00-1234567890ab"
	dn := e.d.AddUser(t, "bob", map[string][][]byte{
		"objectClass": {[]byte("top"), []byte("posixAccount")}, "uid": {[]byte("bob")}, "entryUUID": {[]byte(uuid)}})
	c := e.client(e.d.Dial)
	a, ok, err := c.Lookup(ctx, directory.ByUserName, []byte("bob"))
	if err != nil || !ok || a.DN != dn || string(a.EntryID) != uuid {
		t.Fatalf("Lookup(bob) = %q, entry ID %q, %v, %v; want %q, %q", a.DN, a.EntryID, ok, err, dn, uuid)
	}
	if a, ok, err := c.Lookup(ctx, directory.ByEntryID, []byte(uuid)); err != nil || !ok || a.DN != dn {
		t.Errorf("Lookup by entryUUID = %q, %v, %v; want %q", a.DN, ok, err, dn)
	}
}

// An ad client reads its domain SID before its first answer, and answers
// ErrUnavailable while it cannot; an rfc2307 one reads none and answers.
func TestDomainSID(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	e.d.AddUser(t, "alice", nil)
	e.d.AddUser(t, "bob", map[string][][]byte{"objectClass": {[]byte("posixAccount")}, "uid": {[]byte("bob")}})

	conn, _ := e.d.Dial(ctx, e.rec)
	if err := conn.Bind(ctx, e.rec.BindName, e.pw); err != nil {
		t.Fatal(err)
	}
	res, err := conn.Search(ctx, directory.Request{Base: base, Scope: directory.ScopeBase, Filter: "(objectClass=*)", Attrs: []string{"objectSid"}})
	if err != nil || len(res.Entries) != 1 {
		t.Fatalf("reading the domain object: %v, %v", res, err)
	}
	want := res.Entries[0].Attrs["objectSid"][0]
	if got, err := e.client(e.d.Dial).DomainSID(ctx); err != nil || !bytes.Equal(got, want) {
		t.Errorf("DomainSID = %x, %v; want the domain object's %x", got, err, want)
	}

	// The domain object's read refused, or answered with its objectSid
	// torn away, as a bind without the right to read it is.
	refused := e.faulty(t, sim.Rule{Op: "search", Key: "(objectSid=*)", Action: sim.FaultAction{Err: errors.New("insufficient access")}})
	torn := e.faulty(t, sim.Rule{Op: "search", Key: "(objectSid=*)", Action: sim.FaultAction{TearAfter: 1}})
	torn.TearAttr("objectSid", "objectSid-unreadable")
	for name, f := range map[string]*identitytest.FaultyDirectory{"refused": refused, "torn": torn} {
		e.rec.Schema = directory.SchemaAD
		c := e.client(f.Dial)
		for range 2 {
			if a, ok, err := c.Lookup(ctx, directory.ByUserName, []byte("alice")); !errors.Is(err, vfserr.ErrUnavailable) {
				t.Errorf("%s: ad Lookup with no readable domain object = %q, %v, %v; want ErrUnavailable", name, a.DN, ok, err)
			}
		}
		e.rec.Schema = directory.SchemaRFC2307
		if a, ok, err := e.client(f.Dial).Lookup(ctx, directory.ByUserName, []byte("bob")); err != nil || !ok {
			t.Errorf("%s: rfc2307 Lookup with no readable domain object = %q, %v, %v; want bob", name, a.DN, ok, err)
		}
	}
}

// A bind credential that resolves empty, or not at all, is refused before
// any dial.
func TestEmptyCredentialRefusedBeforeDial(t *testing.T) {
	for name, resolve := range map[string]directory.Password{
		"empty":      func(context.Context) ([]byte, error) { return []byte{}, nil },
		"unresolved": func(context.Context) ([]byte, error) { return nil, errors.New("sealed under a key not loaded") },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.d.AddUser(t, "alice", nil)
			f := e.faulty(t)
			c := directory.NewClient(e.rec, f.Dial, resolve, e.clock, nil)
			if _, _, err := c.Lookup(context.Background(), directory.ByUserName, []byte("alice")); !errors.Is(err, vfserr.ErrUnavailable) {
				t.Errorf("Lookup = %v, want ErrUnavailable", err)
			}
			if _, err := c.Test(context.Background()); !errors.Is(err, vfserr.ErrUnavailable) {
				t.Errorf("Test = %v, want ErrUnavailable", err)
			}
			if got := f.Dials(); len(got) != 0 {
				t.Errorf("dials %v, want none", got)
			}
		})
	}
}

// The bind password is in no log line and no error, whether it binds or
// not.
func TestBindPasswordNeverLogged(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	for _, cn := range []string{"dup1", "dup2"} {
		e.d.AddUser(t, cn, map[string][][]byte{"sAMAccountName": {[]byte("dup")}})
	}
	right := string(e.pw)
	_, _, err1 := e.client(e.d.Dial).Lookup(ctx, directory.ByUserName, []byte("dup"))
	e.pw = []byte("a-wrong-password-7f3a")
	_, _, err2 := e.client(e.d.Dial).Lookup(ctx, directory.ByUserName, []byte("dup"))
	if err1 == nil || err2 == nil {
		t.Fatalf("Lookups = %v, %v; want both refused", err1, err2)
	}
	for _, pw := range []string{right, string(e.pw)} {
		if strings.Contains(e.logs.String(), pw) || strings.Contains(err1.Error()+err2.Error(), pw) {
			t.Errorf("the password %q is in a log line or an error: %q, %v, %v", pw, e.logs.String(), err1, err2)
		}
	}
	if e.logs.Len() == 0 {
		t.Error("nothing logged, want the ambiguous answer and the failed bind")
	}
}

// Each call is capped at 5 s on the client's clock, over a caller's context
// that has no deadline.
func TestQueryTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t)
		e.d.AddUser(t, "alice", nil)
		f := e.faulty(t, sim.Rule{Op: "search", Key: "(&(objectClass=user)(sAMAccountName=alice))", Action: sim.FaultAction{Err: identitytest.ErrHold}})
		c := e.client(f.Dial)
		done := make(chan error, 1)
		go func() {
			_, _, err := c.Lookup(context.Background(), directory.ByUserName, []byte("alice"))
			done <- err
		}()
		synctest.Wait()
		e.clock.Advance(5*time.Second - time.Nanosecond)
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("Lookup answered %v before 5 s, want it held", err)
		default:
		}
		e.clock.Advance(time.Nanosecond)
		synctest.Wait()
		select {
		case err := <-done:
			if !errors.Is(err, vfserr.ErrUnavailable) || !strings.Contains(err.Error(), "query timeout") {
				t.Errorf("Lookup at 5 s = %v, want ErrUnavailable for the query timeout", err)
			}
		default:
			t.Fatal("Lookup still held at 5 s, want it ended by the query timeout")
		}
	})
}

// NewClient dials nothing: the first question does.
func TestNewClientDialsNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t)
		f := e.faulty(t, sim.Rule{Op: "dial", Key: "*", Action: sim.FaultAction{Err: identitytest.ErrHold}})
		c := e.client(f.Dial)
		synctest.Wait()
		if got := f.Dials(); len(got) != 0 {
			t.Errorf("dials %v after NewClient, want none", got)
		}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, _, err := c.Lookup(ctx, directory.ByUserName, []byte("alice")); !errors.Is(err, vfserr.ErrUnavailable) {
			t.Errorf("Lookup with its context ended = %v, want ErrUnavailable", err)
		}
	})
}

// A closed client lets the question running on it finish, then closes its
// connection: the next question dials again.
func TestCloseWaitsForQuestionsInFlight(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		e := newEnv(t)
		dn := e.d.AddUser(t, "alice", nil)
		// The root DSE's read, after the bind and before the domain
		// object's, is held a second.
		f := e.faulty(t, sim.Rule{Op: "search", Key: "(objectClass=*)", Count: 1, Action: sim.FaultAction{Delay: time.Second}})
		c := e.client(f.Dial)
		type result struct {
			a   directory.Answer
			err error
		}
		done := make(chan result, 1)
		go func() { a, _, err := c.Lookup(ctx, directory.ByUserName, []byte("alice")); done <- result{a, err} }()
		synctest.Wait()
		c.Close()
		e.clock.Advance(time.Second)
		if r := <-done; r.err != nil || r.a.DN != dn {
			t.Errorf("Lookup in flight across Close = %q, %v; want %q", r.a.DN, r.err, dn)
		}
		if _, _, err := c.Lookup(ctx, directory.ByUserName, []byte("alice")); err != nil {
			t.Errorf("Lookup after Close = %v, want it answered", err)
		}
		if got := f.Dials(); len(got) != 2 {
			t.Errorf("%d dials, want 2: the connection closed once the first question returned", len(got))
		}
	})
}

// A connect its question stopped waiting for is ended by Close, which
// returns only once it has: nothing reads the bind password after Close.
func TestCloseEndsAbandonedConnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t)
		var resolving, returned atomic.Bool
		password := func(ctx context.Context) ([]byte, error) {
			resolving.Store(true)
			<-ctx.Done() // held until Close, or the query timeout, ends it
			returned.Store(true)
			return nil, ctx.Err()
		}
		c := directory.NewClient(e.rec, e.d.Dial, password, e.clock, nil)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { _, _, err := c.Lookup(ctx, directory.ByUserName, []byte("alice")); done <- err }()
		synctest.Wait()
		if !resolving.Load() {
			t.Fatal("the lookup is not resolving the bind password")
		}
		cancel()
		if err := <-done; !errors.Is(err, vfserr.ErrUnavailable) {
			t.Errorf("Lookup its caller left = %v, want ErrUnavailable", err)
		}
		c.Close()
		if !returned.Load() {
			t.Error("Close returned while the abandoned connect still resolved the bind password")
		}
		e.clock.Advance(time.Minute) // lets a connect Close left running end, so the bubble does
	})
}

// A connect whose question stops waiting only after Close ran is ended at
// once: Close has already returned and will not end it.
func TestAbandonedAfterCloseEndsAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t)
		var resolving, returned atomic.Bool
		password := func(ctx context.Context) ([]byte, error) {
			resolving.Store(true)
			<-ctx.Done() // held until it is ended, or the query timeout ends it
			returned.Store(true)
			return nil, ctx.Err()
		}
		c := directory.NewClient(e.rec, e.d.Dial, password, e.clock, nil)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { _, _, err := c.Lookup(ctx, directory.ByUserName, []byte("alice")); done <- err }()
		synctest.Wait()
		if !resolving.Load() {
			t.Fatal("the lookup is not resolving the bind password")
		}
		c.Close() // the question still waits, so Close leaves its connect running
		cancel()
		if err := <-done; !errors.Is(err, vfserr.ErrUnavailable) {
			t.Errorf("Lookup its caller left = %v, want ErrUnavailable", err)
		}
		synctest.Wait()
		if !returned.Load() {
			t.Error("a connect abandoned after Close still resolves the bind password")
		}
		e.clock.Advance(time.Minute) // lets a connect left running end, so the bubble does
	})
}

// The test call binds and reads the record's base entry, and refuses a
// bind that fails.
func TestTestCall(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	if got, err := e.client(e.d.Dial).Test(ctx); err != nil || !strings.EqualFold(got.DN, base) {
		t.Errorf("Test = %q, %v; want the base %q", got.DN, err, base)
	}
	e.pw = []byte("wrong")
	if got, err := e.client(e.d.Dial).Test(ctx); !errors.Is(err, vfserr.ErrUnavailable) {
		t.Errorf("Test with a wrong password = %q, %v; want ErrUnavailable", got.DN, err)
	}
}

// No question asks for an attribute holding an NT or LM hash.
func TestAttrsReadNoHash(t *testing.T) {
	for _, schema := range []string{directory.SchemaAD, directory.SchemaRFC2307} {
		for _, a := range directory.Attrs(directory.Record{Schema: schema}) {
			for _, hash := range []string{"unicodePwd", "ntPwdHistory", "sambaNTPassword", "dBCSPwd", "lmPwdHistory", "supplementalCredentials", "sambaLMPassword"} {
				if strings.EqualFold(a, hash) {
					t.Errorf("schema %s: the attribute list names %s", schema, a)
				}
			}
		}
	}
}

// A caller that gives up stops waiting at once, with its context's error,
// and leaves the shared connection to the other questions: one cancelled
// while its search is held, or while its dial holds the connection being
// opened, costs no other question an answer or a dial.
func TestCancelledCallerLeavesConnection(t *testing.T) {
	// returned reports whether done holds an answer yet, without waiting.
	returned := func(done <-chan error) (error, bool) {
		select {
		case err := <-done:
			return err, true
		default:
			return nil, false
		}
	}
	for name, rule := range map[string]sim.Rule{
		"search": {Op: "search", Key: "(&(objectClass=user)(sAMAccountName=alice))", Action: sim.FaultAction{Err: identitytest.ErrHold}},
		"dial":   {Op: "dial", Key: "*", Count: 1, Action: sim.FaultAction{Delay: time.Second}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newEnv(t)
				e.d.AddUser(t, "alice", nil)
				bob := e.d.AddUser(t, "bob", nil)
				f := e.faulty(t, rule)
				c := e.client(f.Dial)
				if name == "search" { // the connection is open before alice's search
					if _, _, err := c.Lookup(context.Background(), directory.ByUserName, []byte("bob")); err != nil {
						t.Fatal(err)
					}
				}
				ctx, cancel := context.WithCancel(context.Background())
				gaveUp := make(chan error, 1)
				go func() { _, _, err := c.Lookup(ctx, directory.ByUserName, []byte("alice")); gaveUp <- err }()
				synctest.Wait()
				cancel()
				synctest.Wait()
				if err, ok := returned(gaveUp); !ok {
					t.Error("the cancelled Lookup still waits, want it returned at once")
				} else if !errors.Is(err, context.Canceled) || !errors.Is(err, vfserr.ErrUnavailable) {
					t.Errorf("the cancelled Lookup = %v, want ErrUnavailable wrapping context.Canceled", err)
				}
				type result struct {
					dn  string
					err error
				}
				other := make(chan result, 1)
				go func() {
					a, _, err := c.Lookup(context.Background(), directory.ByUserName, []byte("bob"))
					other <- result{a.DN, err}
				}()
				synctest.Wait()
				e.clock.Advance(time.Second) // the held dial, if any, answers
				r := <-other
				if r.err != nil || r.dn != bob {
					t.Errorf("the other Lookup = %q, %v; want %q", r.dn, r.err, bob)
				}
				if got := f.Dials(); len(got) != 1 {
					t.Errorf("%d dials, want 1: the cancelled caller dropped the shared connection", len(got))
				}
				e.clock.Advance(5 * time.Second) // the held search ends
				synctest.Wait()
			})
		})
	}
}

// Resolving the bind password is capped at 5 s too: a secret provider that
// never answers fails the question then, and the one queued behind it, which
// waits for the connection being opened, goes on to answer.
func TestPasswordUnderQueryTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newEnv(t)
		dn := e.d.AddUser(t, "alice", nil)
		var calls sync.Mutex
		n := 0
		password := func(ctx context.Context) ([]byte, error) {
			calls.Lock()
			n++
			first := n == 1
			calls.Unlock()
			if first {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return e.pw, nil
		}
		c := directory.NewClient(e.rec, e.d.Dial, password, e.clock, nil)
		held := make(chan error, 1)
		go func() {
			_, _, err := c.Lookup(context.Background(), directory.ByUserName, []byte("alice"))
			held <- err
		}()
		synctest.Wait()
		type result struct {
			dn  string
			err error
		}
		queued := make(chan result, 1)
		go func() {
			a, _, err := c.Lookup(context.Background(), directory.ByUserName, []byte("alice"))
			queued <- result{a.DN, err}
		}()
		synctest.Wait()
		e.clock.Advance(5*time.Second - time.Nanosecond)
		synctest.Wait()
		select {
		case err := <-held:
			t.Fatalf("Lookup answered %v before 5 s, want it held on the password", err)
		default:
		}
		e.clock.Advance(time.Nanosecond)
		synctest.Wait()
		select {
		case err := <-held:
			if !errors.Is(err, vfserr.ErrUnavailable) || !strings.Contains(err.Error(), "query timeout") {
				t.Errorf("Lookup at 5 s = %v, want ErrUnavailable for the query timeout", err)
			}
		default:
			t.Fatal("Lookup still held on the password at 5 s, want it ended by the query timeout")
		}
		if r := <-queued; r.err != nil || r.dn != dn {
			t.Errorf("the queued Lookup = %q, %v; want %q", r.dn, r.err, dn)
		}
	})
}

// A held connection the directory has since closed, as Active Directory
// closes one idle past its MaxConnIdleTime, costs the next question one
// redial, not its answer.
func TestLookupRedialsOnceAfterIdleClose(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	dn := e.d.AddUser(t, "alice", nil)
	f := e.faulty(t)
	c := e.client(f.Dial)
	if _, _, err := c.Lookup(ctx, directory.ByUserName, []byte("alice")); err != nil {
		t.Fatal(err)
	}
	f.DropConns()
	if a, ok, err := c.Lookup(ctx, directory.ByUserName, []byte("alice")); err != nil || !ok || a.DN != dn {
		t.Errorf("Lookup on a connection the directory closed = %q, %v, %v; want %q", a.DN, ok, err, dn)
	}
	if got := f.Dials(); len(got) != 2 {
		t.Errorf("%d dials, want 2: the first, and one redial", len(got))
	}
}

// A connection that fails as closed the moment it is dialled is not dialled
// again: only a held one is retried, so a directory that drops every
// connection costs each question one dial.
func TestLookupFreshConnectionClosedIsNotRetried(t *testing.T) {
	e := newEnv(t)
	e.d.AddUser(t, "alice", nil)
	f := e.faulty(t, sim.Rule{Op: "search", Key: "(&(objectClass=user)(sAMAccountName=alice))",
		Action: sim.FaultAction{Err: directory.ErrClosed}})
	a, ok, err := e.client(f.Dial).Lookup(context.Background(), directory.ByUserName, []byte("alice"))
	if !errors.Is(err, vfserr.ErrUnavailable) || ok {
		t.Errorf("Lookup on a fresh connection closed under it = %q, %v, %v; want ErrUnavailable", a.DN, ok, err)
	}
	if got := f.Dials(); len(got) != 1 {
		t.Errorf("%d dials, want 1: a fresh connection's failure is not retried", len(got))
	}
}

// A uidNumber or gidNumber finds the one entry of its kind holding exactly
// that number, in either schema: a user's uidNumber answers no group
// question and a user's gidNumber, its primary group's, none either; a
// number that is a prefix of another's matches only its own; a number no
// entry holds is no entry; and two holders are ambiguous.
func TestLookupByNumberIsExact(t *testing.T) {
	for _, schema := range []string{directory.SchemaAD, directory.SchemaRFC2307} {
		t.Run(schema, func(t *testing.T) {
			ctx := context.Background()
			e := newEnv(t)
			e.rec.Schema = schema
			user := func(name string, uid, gid string) string {
				attrs := map[string][][]byte{"uidNumber": {[]byte(uid)}, "gidNumber": {[]byte(gid)}}
				if schema == directory.SchemaRFC2307 {
					attrs["objectClass"] = [][]byte{[]byte("top"), []byte("posixAccount")}
					attrs["uid"] = [][]byte{[]byte(name)}
				}
				return e.d.AddUser(t, name, attrs)
			}
			group := func(name, gid string) string {
				attrs := map[string][][]byte{"gidNumber": {[]byte(gid)}}
				if schema == directory.SchemaRFC2307 {
					attrs["objectClass"] = [][]byte{[]byte("top"), []byte("posixGroup")}
				}
				return e.d.AddGroup(t, name, attrs)
			}
			alice := user("alice", "1500", "3000")
			user("al", "15001", "3000")
			eng := group("eng", "1500")
			staff := group("staff", "3000")
			user("dup1", "2000", "3000")
			user("dup2", "2000", "3000")
			c := e.client(e.d.Dial)
			for _, row := range []struct {
				by    directory.Key
				value string
				want  string // the DN found; "" for none
			}{
				{directory.ByUID, "1500", alice},
				{directory.ByGID, "1500", eng},
				{directory.ByGID, "3000", staff},
				{directory.ByUID, "3000", ""},
				{directory.ByUID, "150", ""},
				{directory.ByUID, "4242", ""},
				{directory.ByGID, "15001", ""},
			} {
				a, ok, err := c.Lookup(ctx, row.by, []byte(row.value))
				if err != nil || ok != (row.want != "") || a.DN != row.want {
					t.Errorf("Lookup(%v, %s) = %q, %v, %v; want %q", row.by, row.value, a.DN, ok, err, row.want)
				}
			}
			if _, _, err := c.Lookup(ctx, directory.ByUID, []byte("2000")); !errors.Is(err, directory.ErrAmbiguous) {
				t.Errorf("Lookup of a uidNumber two users hold: %v, want ErrAmbiguous", err)
			}
		})
	}
}

// Lookup asks the directory nothing for an empty value, since LDAP holds no
// empty one, and refuses an unknown key without dialling or searching.
func TestLookupEmptyValueOrUnknownKeyAsksNothing(t *testing.T) {
	e := newEnv(t)
	f := e.faulty(t)
	c := e.client(f.Dial)
	queries, dials := len(f.Queries()), len(f.Dials())
	a, ok, err := c.Lookup(context.Background(), directory.ByUserName, nil)
	if err != nil || ok || a.DN != "" {
		t.Errorf("Lookup with an empty value = %q, %v, %v; want zero answer, false, nil", a.DN, ok, err)
	}
	if len(f.Queries()) != queries || len(f.Dials()) != dials {
		t.Errorf("Lookup with an empty value made %d queries and %d dials, want none", len(f.Queries())-queries, len(f.Dials())-dials)
	}
	queries, dials = len(f.Queries()), len(f.Dials())
	a, ok, err = c.Lookup(context.Background(), directory.Key(99), []byte("x"))
	if err == nil || ok || a.DN != "" {
		t.Errorf("Lookup with an unknown key = %q, %v, %v; want zero answer, false, an error", a.DN, ok, err)
	}
	if len(f.Queries()) != queries || len(f.Dials()) != dials {
		t.Errorf("Lookup with an unknown key made %d queries and %d dials, want none", len(f.Queries())-queries, len(f.Dials())-dials)
	}
}
