package engine

import (
	"context"
	"errors"
	"fmt"

	"github.com/cubbit/dittofs/pkg/journal"
	"github.com/cubbit/dittofs/pkg/metadata/entity"
)

var (
	// errUnplaced refuses a share whose shards name no journal of this node's
	// devices: a foreign identity, or none on a node with several devices.
	errUnplaced = errors.New("the share's shards name no journal of this node's devices")
	// errSplit refuses a share whose shards name more than one journal.
	errSplit = errors.New("the share's shards name more than one journal")
	// errMoved refuses a share whose shards came to name another device's
	// journal while its own device's open was retried.
	errMoved = errors.New("the share's shards moved to another device's journal")
)

// placement is where the store places each share: the journal recorded for
// each device, every share record's tag, and the device each record's shards
// name, read at a start or a retried open.
type placement struct {
	ids  map[string]journal.JournalID
	tags map[entity.ShareID]entity.TagRecord
	of   map[entity.ShareID]string // the device of each share record placed on one
	// unplaced is each share record placed on no device, with the refusal
	// naming it.
	unplaced map[entity.ShareID]error
}

// place reads the journal identity recorded for each device and every share
// record's tag, and places each share record on the device whose journal its
// shards name (RFC 8 §2.5 step 1).
func (e *Engine) place(ctx context.Context) (placement, error) {
	p := placement{
		of:       map[entity.ShareID]string{},
		unplaced: map[entity.ShareID]error{},
	}

	ids, err := e.journalIDs(ctx)
	if err != nil {
		return placement{}, fmt.Errorf("engine: start: %w", err)
	}

	p.ids = ids

	var tags map[entity.ShareID]entity.TagRecord
	if e.d.JournalPerDevice {
		tags, err = e.d.Lifecycle.TagsWithJournals(ctx)
	} else {
		tags, err = e.d.Lifecycle.Tags(ctx)
	}

	if err != nil {
		return placement{}, fmt.Errorf("engine: start: read the shares' tags: %w", err)
	}

	p.tags = tags

	for id, r := range tags {
		dir, err := deviceOf(e.d.Devices, p.ids, r.Journals)
		if err != nil {
			p.unplaced[id] = fmt.Errorf("share %v: %w", id, err)

			continue
		}

		p.of[id] = dir
	}

	return p, nil
}

// journalIDs is the journal identity the store records for each device.
func (e *Engine) journalIDs(ctx context.Context) (map[string]journal.JournalID, error) {
	ids := make(map[string]journal.JournalID, len(e.d.Devices))

	for _, dir := range e.d.Devices {
		id, err := e.d.Lifecycle.JournalID(ctx, e.d.Node, entity.JournalDir(dir))
		if err != nil {
			return nil, fmt.Errorf("read the journal identity of %s: %w", dir, err)
		}

		ids[dir] = id
	}

	return ids, nil
}

// on is what of the placement lives on device dir: the handed shares placed
// there, a share with no record counting as placed on the one device of a
// node that has one, and every share record placed there with its tag.
func (p placement) on(devices []string, dir string, shares []Share) ([]Share, map[entity.ShareID]entity.TagRecord) {
	var mine []Share

	for _, s := range shares {
		d, placed := p.of[s.ID]
		_, recorded := p.tags[s.ID]

		if d == dir || (!placed && !recorded && len(devices) == 1) {
			mine = append(mine, s)
		}
	}

	tags := map[entity.ShareID]entity.TagRecord{}

	for id, r := range p.tags {
		if p.of[id] == dir {
			tags[id] = r
		}
	}

	return mine, tags
}

// heldShare is a handed share the placement holds back, with the refusal
// naming it.
type heldShare struct {
	Share
	err error
}

// held is each of shares the placement holds back: each the match refuses
// and, when from names the device a retried open is for, each now placed on
// another device, as Start holds one the match refuses, since its records in
// from's journal are not replayed anywhere else. A start passes from empty:
// a share placed on another device is that device's to serve.
//
// ponytail: a start does not hold back a share it finds placed on a device
// other than the one an unfinished clone's partner lives on, so a clone whose
// source a start finds moved fails that start with its source unserved. No
// code moves a share between devices yet. Hold a share whose unfinished
// clones name another device's share once a share can be moved.
func (p placement) held(devices []string, from string, shares []Share) []heldShare {
	refused := p.refusals(devices, shares)

	var out []heldShare

	for _, s := range shares {
		if err, ok := refused[s.ID]; ok {
			out = append(out, heldShare{s, err})
		} else if d := p.of[s.ID]; from != "" && d != "" && d != from {
			out = append(out, heldShare{s, fmt.Errorf("share %v: device %s's, not %s's: %w", s.ID, d, from, errMoved)})
		}
	}

	return out
}

// refusals is every share the placement leaves on no device that a start
// would serve: each handed share, and each share record not being removed,
// with the refusal naming it.
func (p placement) refusals(devices []string, shares []Share) map[entity.ShareID]error {
	out := map[entity.ShareID]error{}

	for id, err := range p.unplaced {
		if p.tags[id].State == entity.TagServing {
			out[id] = err
		}
	}

	for _, s := range shares {
		if err, ok := p.unplaced[s.ID]; ok {
			out[s.ID] = err
		} else if _, recorded := p.tags[s.ID]; !recorded && len(devices) > 1 {
			out[s.ID] = fmt.Errorf("share %v: no share record names its journal: %w", s.ID, errUnplaced)
		}
	}

	return out
}

// conditionShareJournalUnmatched is RFC 25 §3.9's condition for a share the
// journal match refused (RFC 8 §2.5 step 1): unhealthy, until a start finds
// the match passing or the share is removed.
const conditionShareJournalUnmatched = "share_journal_unmatched"

// unmatchedCondition is share_journal_unmatched for share id, which the
// journal match refused with cause: the refusal it met and the identities
// its shards name are in cause's text.
func unmatchedCondition(id entity.ShareID, cause error) Condition {
	return Condition{
		Name:    conditionShareJournalUnmatched,
		Subject: Subject{Scope: ScopeShare, ID: id.String()},
		Cause:   cause,
		Detail:  "the share is not attached until the next start matches its shards to one of this node's journals",
	}
}

// unmatched reports whether err is a refusal of the journal match: a
// share whose shards name no journal of this node's devices, or two, or
// moved off the device a retried open attaches.
func unmatched(err error) bool {
	return errors.Is(err, errUnplaced) || errors.Is(err, errSplit) || errors.Is(err, errMoved)
}

// deviceOf is the device of devices whose recorded journal, in ids, is the
// one identity journals lists: the identities a share's shards name. The zero
// identity, or none listed, places the share on a node's one device.
//
// decision: a share whose shards name two journals is refused, whatever the
// device count, since a share's handle, floor and forget have one journal.
// Withdraw it when a share's shards can be placed on several devices.
func deviceOf(devices []string, ids map[string]journal.JournalID, journals [][16]byte) (string, error) {
	if len(journals) > 1 {
		return "", fmt.Errorf("%w: %x", errSplit, journals)
	}

	var id [16]byte
	if len(journals) == 1 {
		id = journals[0]
	}

	if id == ([16]byte{}) {
		if len(devices) == 1 {
			return devices[0], nil
		}

		return "", fmt.Errorf("%w: they name none, and the node has %d devices", errUnplaced, len(devices))
	}

	for _, dir := range devices {
		if ids[dir] == id {
			return dir, nil
		}
	}

	return "", fmt.Errorf("%w: they name %x", errUnplaced, id)
}

// deviceFor is the device share id lives on: the one the last placement put
// it on, or else the one its shards' journals name now, matched as Start
// matches them, which it remembers. A share placed on no device is refused by
// name.
func (e *Engine) deviceFor(ctx context.Context, id entity.ShareID) (string, error) {
	e.mu.Lock()
	dir, ok := e.placed[id]
	e.mu.Unlock()

	if ok {
		return dir, nil
	}

	if !e.d.JournalPerDevice {
		return e.d.Devices[0], nil // the one device Start allows, with no read
	}

	journals, err := e.d.Lifecycle.ShareJournals(ctx, id)
	if err != nil {
		return "", fmt.Errorf("engine: read the journals of share %v: %w", id, err)
	}

	ids, err := e.journalIDs(ctx)
	if err != nil {
		return "", fmt.Errorf("engine: %w", err)
	}

	if dir, err = deviceOf(e.d.Devices, ids, journals); err != nil {
		return "", fmt.Errorf("share %v: %w", id, err)
	}

	e.mu.Lock()
	e.placed[id] = dir
	e.mu.Unlock()

	return dir, nil
}

// placedOn is the device share id lives on as the engine knows it without a
// read: its binding's, else the last placement's, else a node's one device;
// empty when none says. The caller holds mu.
func (e *Engine) placedOn(id entity.ShareID) string {
	if b := e.table()[id]; b != nil && b.dev != "" {
		return b.dev
	}

	if dir, ok := e.placed[id]; ok || len(e.d.Devices) > 1 {
		return dir
	}

	return e.d.Devices[0]
}
