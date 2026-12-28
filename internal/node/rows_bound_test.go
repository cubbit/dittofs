package node_test

import (
	"bytes"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	iidentity "github.com/cubbit/dittofs/internal/identity"
	"github.com/cubbit/dittofs/internal/node"
	"github.com/cubbit/dittofs/internal/node/nodetest"
	"github.com/cubbit/dittofs/pkg/metadata"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/metadata/kv/keys"
	"github.com/cubbit/dittofs/pkg/settings"
)

// rowTarget is the settings shape of a section with one bound key, standing
// in for a namespace's or a share's Target, which no component declares yet.
type rowTarget struct {
	Target int `json:"target" class:"bound"`
}

func (r rowTarget) Validate() error {
	if r.Target < 0 || r.Target > 100 {
		return fmt.Errorf("target must be between 0 and 100, got %d", r.Target)
	}

	return nil
}

// deleteSetting removes the record at the setting path through the API as
// the account by, matching its current ETag.
func (w *wired) deleteSetting(t *testing.T, by account, path string) authReply {
	t.Helper()
	etag := w.send(t, http.MethodGet, path, by.token, nil).header.Get("ETag")

	return w.send(
		t,
		http.MethodDelete,
		path,
		by.token,
		nil,
		append([]string{"If-Match", etag}, idemKey()...)...)
}

// boundCase is one bound key at one scope instance: the name of its subtest,
// the path its setting is written at, and the answer a put and a delete of
// its override get.
type boundCase struct {
	label  string
	path   string
	status int
	code   string
}

// §5.1 bound and §5.1 share binding. Every bound key the node's table and
// the sections declared here hold, at every scope instance the node's
// snapshot lists, is written through the API as a put and a delete of its
// override. Where the scope holds content, a store a namespace names or a
// namespace, both are refused 409 bound_setting naming the key, and neither
// leaves a settings row or a namespace or share record changed, nor changes
// the bytes a committed file reads back as; on a store no namespace names
// both are written. A share's put and delete are refused the same way and commit nothing.
// Catches a bound change committed under content, a check wired to puts
// only, and a check that reads every scope as holding content.
//
// decision: the loop skips the bound keys other rows run, a store's
// location keys, remote.bucket and remote.prefix, which the settings gate
// refuses with or without content, and encrypts, a boolean the loop's put of
// 5 cannot reach the gate with, whose later change the API's own test refuses.
// A store's credential reference is no bound key in the table today, which
// the exact set of keys the loop asserts shows.
// Diff lists a section with one value per namespace, store or share only
// where a row of it exists, so the row first checks that the snapshot lists
// every section of the node's table, each such section seeded here; a
// namespace, store or share section the table gains fails that check until
// it has a seed (an installation's or a node's is listed without one), and
// the loop then asserts the exact set of bound keys it runs, so a new bound
// key fails it until the key has a case here, and a skipped key the table
// no longer lists fails it too. Skip none once a store's location change is
// proven rather than refused.
func TestRowBoundSettingRefusedWhileContentExists(t *testing.T) {
	skipped := []string{"remote.bucket", "remote.prefix", "encrypts"}

	onBackends(t, func(t *testing.T, memory bool) {
		folds := make(chan []metadata.Folded, 1024)
		w := newWiredThen(t, memory, nil, func(h *nodetest.Harness) {
			standIns(h)
			h.Node().OnFold(func(calls []metadata.Folded) { folds <- calls })
			h.Node().DeclareSections(
				node.Declared{
					Prefix: "rowns",
					Section: settings.Of(
						"rowns",
						settings.At(entity.ScopeNamespace),
						rowTarget{Target: 1},
					),
					AtUse: true,
				},
				node.Declared{
					Prefix: "rowshare",
					Section: settings.Of(
						"rowshare",
						settings.At(entity.ScopeShare),
						rowTarget{Target: 1},
					),
					AtUse: true,
				},
			)
		})

		cp := w.h.Store().ControlPlane()
		seed := func(kind entity.ScopeKind, id [16]byte, key, value string) {
			t.Helper()

			s := entity.Setting{
				Scope: entity.SettingScope{Kind: kind, ID: id},
				Key:   key,
				Value: []byte(value),
			}
			if _, err := cp.PutSetting(t.Context(), s, 0); err != nil {
				t.Fatalf("seed %s at %v: %v", key, s.Scope, err)
			}
		}
		// A store is found by its endpoint, and each is seeded whole through
		// the store, its required keys and its credential's secret, with the
		// namespace's two remote keys and encrypts, so the snapshot lists the
		// remote tier's four sections.
		// Every override seeded differs from the default, 1, and from the
		// value put, so a put and a delete each change the effective value,
		// the one change a bound key's gate judges. Store B's live level puts
		// it among the snapshot's instances, and the share's gamma level puts
		// gamma, a live section, in the snapshot.
		sh := addShare(t, w.h)
		ns := entity.NamespaceID(sh.Namespaces[0].Namespace)

		configure(t, w.h, storeB)

		for _, st := range [][16]byte{storeA, storeB} {
			for _, row := range wholeStore(t, w.h, st) {
				seed(row.Scope.Kind, row.Scope.ID, row.Key, string(row.Value))
			}
		}

		seed(entity.ScopeNamespace, ns, "remote.prefix", `"p/"`)
		seed(entity.ScopeNamespace, ns, "remote.block_format_version", "1")
		seed(entity.ScopeNamespace, ns, "encrypts", "false")

		seed(entity.ScopeRemote, storeA, "tune.floor", "7")
		seed(entity.ScopeRemote, storeB, "tune.level", "3")
		seed(entity.ScopeNamespace, ns, "rowns.target", "7")
		seed(entity.ScopeShare, sh.ID, "rowshare.target", "7")
		seed(entity.ScopeShare, sh.ID, "gamma.level", "3")
		// decision: written through the store with the rest of this row's
		// seeding, which needs IDs it fixes and keys the stand-in sections
		// declare, so one write path seeds them all.
		seed(entity.ScopeShare, sh.ID, "journal_limit", `"1GiB"`)
		seed(entity.ScopeShare, sh.ID, "atime", `"off"`)
		file := createFiles(t, w.h, sh, 1)[0]
		caughtUp(t, w.h)

		payload := pattern("bound", 4096)
		if err := writeSpared(t, w.h, sh.ID, file.ID, 0, payload); err != nil {
			t.Fatal(err)
		}

		if err := jcommit(t, w.h, sh.ID, file.ID); err != nil {
			t.Fatal(err)
		}

		// Without this the content's size and usage deltas reach the store with a
		// later group commit, which may land between the two reads of the rows
		// around a refused write.
		if err := w.h.Node().Engine().CommitExistence(t.Context(), sh.ID, file.ID); err != nil {
			t.Fatal(err)
		}

		caughtUp(t, w.h)
		// The commit left usage deltas. A fold turn finding any rewrites the
		// share's usage rows, and every advance of the clock releases a turn,
		// which may come late, between those two reads. One finding none
		// rewrites nothing. The turns that ended before this loop are dropped, so
		// that it counts its own.
		for len(folds) != 0 {
			<-folds
		}

		const maxTurns = 20

		deltas := append(keys.ID([]byte{keys.KindS}, sh.ID[:]), keys.SUd)
		for turn := 0; len(rawRows(t, w.fault, deltas)) != 0; turn++ {
			if turn == maxTurns {
				t.Fatalf("the share still has usage deltas after %d fold turns", maxTurns)
			}
			w.h.Clock().Advance(node.FoldInterval)
			awaitFold(t, folds)
		}

		at := func(kind, id string, key string) string {
			return "/api/v1/" + kind + "/" + id + "/settings/" + key
		}
		// A share's answer is the store's and the namespace's 409: the API's
		// content check reads no share's content, so it answers that the share
		// holds some, under the decision on contentIn in the API's settings
		// resource.
		cases := map[string]boundCase{
			boundName("tune.floor", entity.ScopeRemote, storeA): {
				label:  "store-a",
				path:   at("stores", uuid.UUID(storeA).String(), "tune.floor"),
				status: http.StatusConflict,
				code:   "bound_setting",
			},
			boundName("tune.floor", entity.ScopeRemote, storeB): {
				label:  "store-b",
				path:   at("stores", uuid.UUID(storeB).String(), "tune.floor"),
				status: http.StatusOK,
			},
			boundName("rowns.target", entity.ScopeNamespace, ns): {
				label:  "namespace",
				path:   at("namespaces", uuid.UUID(ns).String(), "rowns.target"),
				status: http.StatusConflict,
				code:   "bound_setting",
			},
			boundName("rowshare.target", entity.ScopeShare, sh.ID): {
				label:  "share",
				path:   at("shares", sh.ID.String(), "rowshare.target"),
				status: http.StatusConflict,
				code:   "bound_setting",
			},
		}

		changes := settings.Diff(nil, w.h.Node().Settings())
		// The directory's section has a required key with no default, so the
		// walk refuses it with no row and Diff lists none of its keys. It is
		// an installation's section and holds no bound key.
		listed := []string{iidentity.DirectorySectionName}
		for _, c := range changes {
			if !slices.Contains(listed, c.Section) {
				listed = append(listed, c.Section)
			}
		}

		table := w.h.Node().Table()
		// Every name listed is a section of the table, the directory's too:
		// with the count below, the listed names are then the table's.
		for _, name := range listed {
			if table.PrefixOf(name) != name {
				t.Fatalf("the snapshot lists section %q, the node table declares none of that name", name)
			}
		}

		if len(listed) != len(table) {
			t.Fatalf(
				"the snapshot lists keys of %d sections %v, the directory's counted, "+
					"of the node table's %d; seed a row of each section with one value "+
					"per namespace, store or share",
				len(listed),
				listed,
				len(table),
			)
		}

		var bound []settings.Change

		for _, c := range changes {
			if c.Class == settings.Bound && !slices.Contains(skipped, c.Key) {
				bound = append(bound, c)
			}
		}

		// A skipped key the table no longer lists as a bound one is a skip
		// that hides nothing, and goes.
		for _, key := range skipped {
			if !slices.ContainsFunc(changes, func(c settings.Change) bool { return c.Key == key && c.Class == settings.Bound }) {
				t.Errorf("the skipped key %s is no bound key the snapshot lists; drop it from the skips", key)
			}
		}

		var got, want []string
		for _, c := range bound {
			got = append(got, boundName(c.Key, c.Scope.Kind, c.Scope.ID))
		}

		for k := range cases {
			want = append(want, k)
		}

		slices.Sort(got)
		slices.Sort(want)

		if !slices.Equal(got, want) {
			t.Fatalf("bound keys at the snapshot's instances: %v, want %v", got, want)
		}

		rows := func() map[string]string {
			out := map[string]string{}
			for _, kind := range []byte{keys.KindCFG, keys.KindCFGGEN, keys.KindNS, keys.KindS} {
				maps.Copy(out, rawRows(t, w.fault, []byte{kind}))
			}

			return out
		}

		for _, c := range bound {
			bc := cases[boundName(c.Key, c.Scope.Kind, c.Scope.ID)]
			t.Run(bc.label+"/"+c.Key, func(t *testing.T) {
				if bc.status == http.StatusOK {
					acceptedHalf(t, w, bc.path, c.Key)

					return
				}

				// rule is the bound gate's text for each write: a put's value
				// printed beside it, a delete's none.
				const gate = "bound setting changed while its scope holds content"
				for _, write := range []struct {
					what string
					do   func() authReply
					rule string
				}{
					{"PUT 5", func() authReply {
						return w.putSetting(t, w.admin, bc.path, "5")
					}, gate + ", got 5 (RFC 13 §5.1)"},
					{"DELETE", func() authReply {
						return w.deleteSetting(t, w.admin, bc.path)
					}, gate + " (RFC 13 §5.1)"},
				} {
					what := write.what + " " + bc.path
					before := rows()

					r := write.do()
					if r.status != bc.status {
						t.Errorf("%s: answered %d %s, want %d", what, r.status, r.body, bc.status)
					} else if p := r.problem(t); string(p.Code) != bc.code ||
						(bc.code != "" && p.Field != c.Key) {
						t.Errorf(
							"%s: code %q field %q, want code %q field %q",
							what,
							p.Code,
							p.Field,
							bc.code,
							c.Key,
						)
					} else if bc.code != "" && (p.Rule != write.rule || !strings.Contains(p.Detail, write.rule)) {
						t.Errorf(
							"%s: rule %q detail %q, want rule %q, named in the detail",
							what,
							p.Rule,
							p.Detail,
							write.rule,
						)
					}

					if diff := changedKeys(before, rows()); len(diff) != 0 {
						t.Errorf(
							"%s: rows the refused write added, removed or rewrote: %v, want none",
							what,
							diff,
						)
					}

					// The read guards a real bound key once a component declares
					// one, as a namespace's Target or chunking: no component reads
					// tune.floor, rowns.target or rowshare.target today. The pass
					// is waited for so a committed change would have reached it.
					caughtUp(t, w.h)

					back := make([]byte, len(payload))

					n, err := w.h.Node().Engine().Read(t.Context(), sh.ID, file.ID, 0, back)
					if err != nil || !bytes.Equal(back[:n], payload) {
						t.Errorf(
							"%s: the committed file reads back %d bytes, %v, equal %v; "+
								"want its %d bytes",
							what,
							n,
							err,
							bytes.Equal(back[:n], payload),
							len(payload),
						)
					}
				}
			})
		}
	})
}

// acceptedHalf puts key at path on a store no namespace names, then deletes
// it, each answered 200: the put adds the key's one settings row, and the
// delete leaves the settings rows as they were before the put.
func acceptedHalf(t *testing.T, w *wired, path, key string) {
	t.Helper()

	before := rawRows(t, w.fault, []byte{keys.KindCFG})
	if r := w.putSetting(t, w.admin, path, "5"); r.status != http.StatusOK {
		t.Errorf(
			"PUT 5 %s on a store no namespace names: answered %d %s, want 200",
			path,
			r.status,
			r.body,
		)
	}

	if diff := changedKeys(before, rawRows(t, w.fault, []byte{keys.KindCFG})); len(diff) != 1 {
		t.Errorf(
			"settings rows the accepted put of %s added, removed or rewrote: %v, want its one row",
			key,
			diff,
		)
	}

	if r := w.deleteSetting(t, w.admin, path); r.status != http.StatusOK {
		t.Errorf(
			"DELETE %s on a store no namespace names: answered %d %s, want 200",
			path,
			r.status,
			r.body,
		)
	}

	if diff := changedKeys(before, rawRows(t, w.fault, []byte{keys.KindCFG})); len(diff) != 0 {
		t.Errorf(
			"settings rows after the accepted delete of %s: %v differ from before its put, "+
				"want none",
			key,
			diff,
		)
	}
}

// boundName is a bound key at one scope instance, as the row's subtests and its
// set of cases name it.
func boundName(key string, kind entity.ScopeKind, id [16]byte) string {
	return fmt.Sprintf("%s@%s/%s", key, kind, uuid.UUID(id))
}
