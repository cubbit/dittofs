package durability

import "github.com/cubbit/dittofs/pkg/journal/internal/segment"

// SetProbeLaunchHook installs a hook startProbe runs after it wins the
// one-probe CAS and before it starts the goroutine. The hook must not block.
func (d *Durability) SetProbeLaunchHook(f func()) { d.probeLaunchHook = f }

// SetAfterFiredPass installs a hook the worker runs at the end of each pass
// its timer fired. The hook must not block.
func (d *Durability) SetAfterFiredPass(f func()) { d.afterFiredPass = f }

// SetAfterAppend installs a hook Lose runs once its append step is over, that
// is once the record is appended and synced or the append was refused or
// failed, before anything else of the loss takes effect.
func (d *Durability) SetAfterAppend(f func()) { d.afterAppend = f }

// SetReadOnly installs the read-only check Lose consults before it appends.
func (d *Durability) SetReadOnly(f func() error) { d.refuse = f }

// SetBeforeSync installs a hook Lose runs between appending its record and
// syncing the stream.
func (d *Durability) SetBeforeSync(f func()) { d.beforeSync = f }

// SetBeforeTake installs a hook Lose and Withhold run after their placement
// check and before they take the piece, so a test can land another call in
// that window.
func (d *Durability) SetBeforeTake(f func()) { d.beforeTake = f }

// BindStreams makes the streams the ones Lose appends through, as Start does,
// for a layer that is not started over them.
func (d *Durability) BindStreams(s *segment.Streams) { d.streams.Store(s) }
