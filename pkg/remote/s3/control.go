package s3

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"time"

	"github.com/cubbit/dittofs/pkg/remote"
)

// PutControl stores body as role's control object at <prefix>control/<role>,
// replacing the whole object, in one PutObject verified in transit like a
// block's put (RFC 4 §4.13), and one more when the store compares ETags and the
// first one's is not the body's MD5. A body over remote.MaxControl, or a role
// outside the closed set, is remote.ErrInvalid with no request.
func (s *store) PutControl(ctx context.Context, role remote.Role, body []byte) error {
	start := time.Now()
	n, err := s.putControl(ctx, opPutControl, role, body)
	s.record(opPutControl, err, time.Since(start), n)

	if errors.Is(err, remote.ErrCorrupt) {
		s.c.log.Warn("remote control put corrupt in transit", "role", role.String(), "err", err)
	}

	return err
}

// putControl is a control put of op, opPutControl or a put probe, which names
// its errors.
func (s *store) putControl(ctx context.Context, op opKind, role remote.Role, body []byte) (int64, error) {
	key, ok := s.controlKey(role)
	if !ok {
		return 0, fmt.Errorf("remote/s3: %s of %v: %w", op, role, remote.ErrInvalid)
	}

	if len(body) > remote.MaxControl {
		return 0, fmt.Errorf("remote/s3: %s of %v, %d bytes over %d: %w", op, role, len(body), remote.MaxControl, remote.ErrInvalid)
	}

	// The sum the check's mechanism sends, which put refuses on a closed
	// store; none when the store compares the ETag, taken while streaming.
	var sum []byte

	switch s.choice.sum {
	case remote.ChecksumCRC32C:
		sum = binary.BigEndian.AppendUint32(nil, crc32.Checksum(body, crc32.MakeTable(crc32.Castagnoli)))
	case remote.ChecksumMD5:
		m := md5.Sum(body)
		sum = m[:]
	}

	n, err := s.put(ctx, op, key, bytes.NewReader(body), int64(len(body)), sum)
	if op != opPutControl || s.choice.sum != remote.ChecksumNone || !errors.Is(err, remote.ErrCorrupt) {
		return n, err
	}

	// decision: in ETag mode the body is put once more when the first put's
	// ETag is not its MD5, the one retry inside the store, against its one
	// attempt per call (RFC 4 §4.13). The service has already stored the
	// corrupted bytes over the control object, which no commit step guards
	// as one guards a block, so returning would leave them there for the next
	// get to match. The put overwrites itself, so the retry only replaces
	// bytes the service corrupted. A second mismatch is ErrCorrupt, with the
	// corrupt object left in place; put a third time if a path is ever seen
	// corrupting two puts in a row.
	s.c.log.Warn("remote control put corrupt in transit, putting it again", "role", role.String(), "err", err)

	m, err := s.put(ctx, op, key, bytes.NewReader(body), int64(len(body)), sum)

	return n + m, err
}

// GetControl returns role's whole control object, read into memory, and the
// empty Version, since the store is mutable (RFC 4 §4.13). An absent object is
// remote.ErrNotFound; a role outside the closed set is remote.ErrInvalid with
// no request, and an object the service declares longer than
// remote.MaxControl is remote.ErrInvalid before any byte is read. The reply is
// checked by the CRC32C the service returns or else by its ETag's MD5; one
// neither covers is remote.ErrTransient before any byte is read.
func (s *store) GetControl(ctx context.Context, role remote.Role) ([]byte, remote.Version, error) {
	body, err := s.getControl(ctx, opGetControl, role)

	return body, "", err
}

// getControl reads role's object through the whole-block get's reader, which
// records the call as op, opGetControl or a get probe, at its end; a call that
// fails before the reader exists is recorded here. op names every error, and
// the reply is judged as a control get's either way.
func (s *store) getControl(ctx context.Context, op opKind, role remote.Role) ([]byte, error) {
	start := time.Now()
	fail := func(err error) ([]byte, error) {
		s.record(op, err, time.Since(start), 0)
		return nil, err
	}

	key, ok := s.controlKey(role)
	if !ok {
		return fail(fmt.Errorf("remote/s3: %s of %v: %w", op, role, remote.ErrInvalid))
	}

	b, sum, err := s.getRequest(ctx, op, key, remote.Range{})
	if err != nil {
		return fail(err)
	}

	// decision: the cap is judged from the declared length, before any byte
	// is read, so the refusal is recorded as one rather than as a read cut
	// short. A body longer than it declares fails one byte past it, and a
	// reply that declares no length is refused, both ErrTransient as the
	// whole-block get has them, never ErrInvalid. Read such replies through a
	// limit of the cap and one byte if a service is ever seen sending control
	// objects without a length.
	if b.left > remote.MaxControl {
		_ = b.rc.Close()
		return fail(fmt.Errorf("remote/s3: %s of %v, %d bytes over %d: %w", op, role, b.left, remote.MaxControl, remote.ErrInvalid))
	}

	if sum.Kind == remote.ChecksumNone {
		// decision: a control object reaches no codec hash check, so a reply
		// no check covers, neither a returned CRC32C nor an ETag that is an
		// MD5, is refused as ErrTransient rather than returned unchecked (RFC
		// 4 §4.13). A service that never returns either fails every control
		// get; make it ErrInvalid if one is ever seen.
		_ = b.rc.Close()
		return fail(fmt.Errorf("remote/s3: %s of %v: no checksum covers the reply: %w", op, role, remote.ErrTransient))
	}

	b.start = start

	body, err := io.ReadAll(b)
	_ = b.Close() // ReadAll read to the reader's end, so its error is err

	if op == opGetControl && errors.Is(err, remote.ErrTransient) {
		// The body failed in transit or failed its check, which reads the same.
		// A probe's failure is its caller's to report, not a control get's.
		s.c.log.Warn("remote control get failed reading or checking the body", "role", role.String(), "err", err)
	}

	if err != nil {
		return nil, err
	}

	return body, nil
}
