package op

import (
	"context"
	"sync"

	"github.com/ethereum-optimism/optimism/op-service/eth"
	"github.com/ethereum/go-ethereum/common"
)

// streamLifecycle separates the lifetime of the polling loops from the
// lifetime of a checked anchor. A reset ends only the latter.
type streamLifecycle struct {
	resolver    recoveryResolver
	poll        func(context.Context) // returns when both polling loops exit
	selectChild func(context.Context, recoveryPoint, eth.L2BlockRef) (*Child, error)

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
	child, err := l.selectChild(callCtx, s.point, parent)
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
