package op

import (
	"context"
	"fmt"
	"math"
	"sync"

	"github.com/EspressoSystems/espresso-streamers/op/derivation"
	"github.com/ethereum-optimism/optimism/op-node/rollup"
	"github.com/ethereum-optimism/optimism/op-service/eth"
	"github.com/ethereum/go-ethereum/common"
)

// streamLifecycle separates the lifetime of the polling loops from the
// lifetime of a checked anchor. A reset ends only the latter.
type streamLifecycle struct {
	resolver    recoveryResolver
	poll        func(context.Context) // returns when both polling loops exit
	selectChild func(context.Context, *streamSession, eth.L2BlockRef) (*Child, error)

	// Never hold mu across a source lookup, selection or polling shutdown.
	mu          sync.Mutex
	lastID      uint64
	current     *streamSession
	stopPolling context.CancelFunc
	pollDone    chan struct{}
}

var _ BlockStream = (*streamLifecycle)(nil)

type streamSession struct {
	id     uint64 // zero while resolving the anchor
	point  recoveryPoint
	ctx    context.Context
	cancel context.CancelCauseFunc
}

// candidateSource owns the session's read position and candidate history.
// Fetches run in the background. A lookup returns an Espresso-ordered snapshot
// at one height, no candidates yet, or an error if required history is missing.
// It must never expose entries beyond a gap or from a superseded session.
type candidateSource interface {
	fetch(ctx context.Context, session *streamSession) (caughtUp bool, err error)
	candidates(ctx context.Context, session *streamSession, height uint64) ([]*derivation.EspressoBatch, error)
}

// newLifecycle connects the session API to the OP rules and the two pollers.
// The resolver supplies the checked anchor and the only scan boundary.
func (s *Streamer) newLifecycle(cfg *rollup.Config, resolver recoveryResolver, source candidateSource) *streamLifecycle {
	l := &streamLifecycle{resolver: resolver}
	l.poll = func(ctx context.Context) {
		var wg sync.WaitGroup
		wg.Go(func() {
			tick := func(ctx context.Context) { s.refreshFinality(ctx) }
			tick(ctx)
			s.pollFinality(ctx, tick)
		})
		s.pollHotShot(ctx, func(ctx context.Context) (bool, error) {
			session, err := l.activeSession()
			if err != nil {
				// Recovery is pending. Keep finality polling independently.
				return true, nil
			}
			fetchCtx, release := session.requestContext(ctx)
			defer release()
			caughtUp, err := source.fetch(fetchCtx, session)
			if session.ctx.Err() != nil {
				// Don't carry the old session's retry delay into the new one.
				return false, nil
			}
			return caughtUp, err
		})
		wg.Wait()
	}
	l.selectChild = func(ctx context.Context, session *streamSession, parent eth.L2BlockRef) (*Child, error) {
		if parent.Hash == (common.Hash{}) || parent.Number == math.MaxUint64 || parent.Time > math.MaxUint64-cfg.BlockTime {
			return nil, fmt.Errorf("%w: invalid L2 parent %s", ErrInconsistentInput, parent)
		}
		height := parent.Number + 1
		candidates, err := source.candidates(ctx, session, height)
		if err != nil {
			return nil, fmt.Errorf("%w: candidates for L2 block %d: %w", ErrSourceUnavailable, height, err)
		}
		return s.selectChild(ctx, cfg, parent, candidates)
	}
	return l
}

func (l *streamLifecycle) Start(ctx context.Context, safeHash common.Hash) (Session, error) {
	l.mu.Lock()
	if l.current != nil || l.pollDone != nil {
		l.mu.Unlock()
		return Session{}, ErrAlreadyStarted
	}
	s := l.beginRecoveryLocked()
	l.mu.Unlock()
	return l.resolve(ctx, s, safeHash)
}

func (l *streamLifecycle) SetBatchPosition(ctx context.Context, safeHash common.Hash) (Session, error) {
	l.mu.Lock()
	if l.stopPolling == nil {
		l.mu.Unlock()
		return Session{}, ErrNotStarted
	}
	s := l.beginRecoveryLocked()
	l.mu.Unlock()
	return l.resolve(ctx, s, safeHash)
}

// Invalidate old work before the first RPC, even for the same safe hash.
func (l *streamLifecycle) beginRecoveryLocked() *streamSession {
	if l.current != nil {
		l.current.cancel(ErrStaleSession)
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	l.current = &streamSession{ctx: ctx, cancel: cancel}
	return l.current
}

func (l *streamLifecycle) resolve(ctx context.Context, s *streamSession, safeHash common.Hash) (Session, error) {
	callCtx, release := s.requestContext(ctx)
	defer release()
	var point recoveryPoint
	err := callCtx.Err()
	if err == nil {
		point, err = l.resolver.Resolve(callCtx, safeHash)
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	// A late resolution must never replace a newer reset or undo Stop.
	if l.current != s {
		return Session{}, context.Cause(s.ctx)
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		s.cancel(err)
		l.current = nil // A failed reset leaves polling alive and selection paused.
		return Session{}, err
	}

	l.lastID++
	s.id, s.point = l.lastID, point
	if l.stopPolling == nil {
		pollCtx, stop := context.WithCancel(context.Background())
		done := make(chan struct{})
		l.stopPolling, l.pollDone = stop, done
		go func() {
			defer close(done)
			l.poll(pollCtx)
		}()
	}
	return Session{ID: s.id, Anchor: point.Anchor}, nil
}

func (l *streamLifecycle) NextChild(ctx context.Context, sessionID uint64, parent eth.L2BlockRef) (*Child, error) {
	s, err := l.activeSession()
	if err != nil {
		return nil, err
	}
	if s.id != sessionID {
		return nil, ErrStaleSession
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	callCtx, release := s.requestContext(ctx)
	defer release()
	child, err := l.selectChild(callCtx, s, parent)
	// A source may finish successfully even after cancellation.
	if cause := context.Cause(s.ctx); cause != nil {
		return nil, cause
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return child, err
}

// Only a resolved session can supply a checkpoint to the reader or serve
// children. Its ID and recovery point are immutable once published.
func (l *streamLifecycle) activeSession() (*streamSession, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stopPolling == nil {
		return nil, ErrNotStarted
	}
	if l.current == nil || l.current.id == 0 {
		return nil, ErrStaleSession
	}
	return l.current, nil
}

// Cancel a request when either its caller or the session ends. The caller's
// deadline and values apply only to this operation.
func (s *streamSession) requestContext(ctx context.Context) (context.Context, context.CancelFunc) {
	request, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(s.ctx, cancel)
	return request, func() {
		stop()
		cancel()
	}
}

func (l *streamLifecycle) Stop() {
	l.mu.Lock()
	if l.current != nil {
		l.current.cancel(context.Canceled)
		l.current = nil
	}
	if l.stopPolling != nil {
		l.stopPolling()
		l.stopPolling = nil
	}
	done := l.pollDone
	l.mu.Unlock()

	if done != nil {
		<-done
		l.mu.Lock()
		if l.pollDone == done {
			l.pollDone = nil
		}
		l.mu.Unlock()
	}
}
