package watch

import (
	"errors"
	"time"

	"github.com/yaklabco/chainmail/internal/mailstore"
)

// errSync marks an error from the source of a pass: the server, or the way
// to it, and not state.db.
var errSync = errors.New("syncing folder")

// maxUnswept is how long STATUS may stand in for a sweep (unchangedSince)
// before one runs anyway, in case a server that says it raises HIGHESTMODSEQ
// for an expunge does not.
const maxUnswept = 24 * time.Hour

// pollShare is the part of sync.poll one polled folder's pass may take
// before the account's other folders get their turn. The cache counts a
// polled folder stale after twice sync.poll.
const pollShare = 4

// folderPasses is what one folder's passes learned from the ones before, for
// its next to ask for. A pass that failed is not asked for again as it was:
// the next takes half the new mail, and goes without the sweep, which is
// tried again later. So a server too slow for a full batch, or for the sweep,
// still gives the new mail, and a pass that cannot succeed costs it less and
// less. The zero value is a folder with no pass yet, whose sweep is due.
type folderPasses struct {
	// lastSweep is when the folder was last known whole: by a sweep, a
	// baseline, or a STATUS that stood in for one. lastListed leaves out
	// the last kind.
	lastSweep, lastListed time.Time
	// retrySweep is when a sweep that failed is due again, zero when the
	// last one did not fail, and sweepFailures how many failed in a row.
	retrySweep    time.Time
	sweepFailures int
	// skipSweep is set by a failed sweep until a pass has run without one.
	// The wait between two passes can be longer than the one before the
	// sweep is due again, and new mail must get its turn even so.
	skipSweep bool
	// batch caps the new mail of the next pass's first batch. 0 is the
	// engine's cap.
	batch int
	// failures counts the passes that failed in a row, since the last one
	// that succeeded or committed a batch first.
	failures int
}

// swept records that the folder was whole at at.
func (p *folderPasses) swept(at time.Time) {
	p.lastSweep, p.retrySweep, p.sweepFailures = at, time.Time{}, 0
}

// current records that the folder is up to date without a pass.
func (p *folderPasses) current() { p.skipSweep, p.batch, p.failures = false, 0, 0 }

// sweepAt is when the folder's next sweep is due: expunge_sweep after the
// last one, or when a failed one is tried again.
func (s *Supervisor) sweepAt(p *folderPasses) time.Time {
	if !p.retrySweep.IsZero() {
		return p.retrySweep
	}
	return p.lastSweep.Add(s.settings.ExpungeSweep)
}

// sweepDue reports whether a pass at now is to sweep.
func (s *Supervisor) sweepDue(p *folderPasses, now time.Time) bool {
	return !p.skipSweep && !now.Before(s.sweepAt(p))
}

// notePass records in p how a pass with opts, at at, went, and reports
// whether it saw the whole folder. asked is the batch it asked for last
// (Engine.pass). A sweep counts once its batch, the first, is committed,
// whatever came after it. One that failed is due again after sync.poll, then
// after twice as long each time up to expunge_sweep.
func (s *Supervisor) notePass(p *folderPasses, opts PassOptions, res PassResult, asked int, err error, at time.Time) (swept bool) {
	p.skipSweep = false
	failed := errors.Is(err, errSync)
	switch {
	case failed:
		p.batch = max(1, asked/2)
		if res.Batches > 0 {
			p.failures = 0
		}
		p.failures++
	case err == nil && res.More:
		p.batch, p.failures = 2*asked, 0 // as within a pass
	case err == nil:
		p.batch, p.failures = 0, 0
	}
	swept = (opts.Sweep || res.Baselined) && res.Batches > 0
	switch {
	case swept:
		p.swept(at)
		p.lastListed = at
	case opts.Sweep && failed:
		p.retrySweep = at.Add(doubled(s.syncPoll, p.sweepFailures, s.settings.ExpungeSweep))
		p.sweepFailures++
		p.skipSweep = true
	}
	return swept
}

// unchangedSince reports whether now, a STATUS, proves that nothing in the
// folder changed since before, an earlier one, expunges included.
func unchangedSince(before, now mailstore.FolderState) bool {
	return now.ExpungeModSeq && now == before
}
