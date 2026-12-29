package api

import (
	"context"
	"encoding/json"
	"iter"
	"strings"
	"time"

	"github.com/cubbit/dittofs/pkg/metadata/entity"
	"github.com/cubbit/dittofs/pkg/node/apiv1"
)

// auditRecordOf is a on the wire.
func auditRecordOf(a entity.AuditRecord) apiv1.AuditRecord {
	return apiv1.AuditRecord{ID: idString(a.ID), Time: a.Time, Actor: actorOf(a), ActorName: a.ActorName,
		Credential: a.Credential, Node: idString(a.Node), Source: a.Source, Request: json.RawMessage(a.Request),
		Target: refOf(a.Target), Before: a.Before, After: a.After, Change: json.RawMessage(a.Change), Outcome: string(a.Outcome)}
}

// actorOf is a's actor on the wire: the break-glass reset's, whose actor is
// no account and whose credential names a host, as the host kind with the
// host's name; any other as principalOf spells it.
func actorOf(a entity.AuditRecord) apiv1.Principal {
	if host, ok := strings.CutPrefix(a.Credential, entity.HostCredential); ok && a.Actor == (entity.Principal{}) {
		return apiv1.Principal{Kind: apiv1.HostKind, ID: host}
	}
	return principalOf(a.Actor)
}

// auditRow is an audit record and its position, which a cursor resuming
// after it names.
type auditRow struct {
	entity.AuditRecord
	pos []byte
}

// audit is GET /audit, in store-time order: from and to bound the records'
// store time, RFC 3339, to excluded; actor names an account as kind:id, or
// schedule; target names a resource as kind:id.
var audit = listing[auditRow, apiv1.AuditRecord]{
	filters: []string{"from", "to", "actor", "target"},
	records: func(ctx context.Context, d Deps, after []byte, q map[string]string) iter.Seq2[auditRow, error] {
		return func(yield func(auditRow, error) bool) {
			f, err := auditFilter(q)
			if err != nil {
				yield(auditRow{}, err)
				return
			}
			for a, err := range d.Store.AuditRecords(ctx, f, after) {
				if !yield(auditRow{a, d.Store.AuditPosition(a)}, err) || err != nil {
					return
				}
			}
		}
	},
	key:  func(a auditRow) []byte { return a.pos },
	item: func(a auditRow, _ perPage) apiv1.AuditRecord { return auditRecordOf(a.AuditRecord) },
}

// targetDesc states every form refText prints.
const targetDesc = "Records of one resource, as kind:id, the text a record's target reads as. " +
	"The id is a UUID in lower case for most kinds; <share ID>/<principal ID> for a grant or a " +
	"principal's quota and <group ID>/<member ID> for a membership; nfs or smb for an " +
	"adapter; the name for a netgroup; and installation/<key> or <scope>/<ID>/<key> for a " +
	"setting, the scope node, namespace, store or share. In a name or a key, %XX in upper " +
	"case is a byte of a percent sign, of a character that does not print, of invalid " +
	"UTF-8, or of a space that is first, last or after another space. An ID of any other " +
	"form, never a netgroup's, is a UUID when it is 16 bytes and 0x and lower case hex " +
	"otherwise. No id, as in share:, is the requests refused before they named one."

// auditFilters describe GET /audit's filters.
var auditFilters = []param{
	{name: "from", format: "date-time", desc: "Records stored at or after this time."},
	{name: "to", format: "date-time", desc: "Records stored before this time."},
	{name: "actor", example: apiv1.ScheduleKind, desc: "Records of one account, as kind:id, or of the schedule, as schedule."},
	{name: "target", example: "share:0b5c1a7e-2f4d-4c8e-9a1b-3c5d7e9f1a2b", desc: targetDesc},
}

// auditFilter is the filter q's parameters name, refusing one that does not
// parse, naming it.
func auditFilter(q map[string]string) (f entity.AuditFilter, err error) {
	for _, k := range []string{"from", "to"} {
		v, ok := q[k]
		if !ok {
			continue
		}
		t, err := time.Parse(time.RFC3339Nano, v)
		if err != nil {
			return f, &fieldError{field: k, detail: "not an RFC 3339 time"}
		}
		if k == "from" {
			f.From = t
		} else {
			f.To = t
		}
	}
	if v, ok := q["actor"]; ok {
		p := entity.Principal{}
		if v != apiv1.ScheduleKind {
			if p, err = entity.ParsePrincipal(v); err != nil {
				return f, &fieldError{field: "actor", detail: "not kind:id or schedule"}
			}
		}
		f.Actor = &p
	}
	if v, ok := q["target"]; ok {
		ref, err := parseRef(v)
		if err != nil {
			return f, err
		}

		f.Target = &ref
	}
	return f, nil
}
