package op

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/EspressoSystems/espresso-streamers/op/derivation"
	"github.com/ethereum-optimism/optimism/op-service/eth"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

type resolveFunc func(context.Context, common.Hash) (recoveryPoint, error)

func (f resolveFunc) Resolve(ctx context.Context, hash common.Hash) (recoveryPoint, error) {
	return f(ctx, hash)
}

func testLifecycle(t *testing.T, resolve resolveFunc) *streamLifecycle {
	t.Helper()
	l := &streamLifecycle{
		resolver: resolve,
		poll:     func(ctx context.Context) { <-ctx.Done() },
		selectChild: func(context.Context, recoveryPoint, eth.L2BlockRef) (*Child, error) {
			t.Fatal("inactive session reached selection")
			return nil, nil
		},
	}
	t.Cleanup(l.Stop)
	return l
}

func TestSessionLifecycle(t *testing.T) {
	f := newSelectionTest(t)
	point := recoveryPoint{Anchor: f.parent, HotShotStart: 500}
	l := testLifecycle(t, func(_ context.Context, hash common.Hash) (recoveryPoint, error) {
		require.Equal(t, point.Anchor.Hash, hash)
		return point, nil
	})
	polls := make(chan context.Context, 2)
	l.poll = func(ctx context.Context) {
		polls <- ctx
		<-ctx.Done()
	}
	b := f.batch(t, f.origin, 1)
	l.selectChild = func(ctx context.Context, got recoveryPoint, parent eth.L2BlockRef) (*Child, error) {
		require.Equal(t, point, got)
		return f.streamer.selectChild(ctx, f.cfg, parent, []*derivation.EspressoBatch{b})
	}

	l.Stop()
	_, err := l.SetBatchPosition(t.Context(), f.parent.Hash)
	require.ErrorIs(t, err, ErrNotStarted)
	_, err = l.NextChild(t.Context(), 0, f.parent)
	require.ErrorIs(t, err, ErrNotStarted)

	startCtx, cancel := context.WithCancel(t.Context())
	session, err := l.Start(startCtx, f.parent.Hash)
	cancel()
	require.NoError(t, err)
	require.Equal(t, f.parent, session.Anchor)
	pollCtx := <-polls
	require.NoError(t, pollCtx.Err(), "Start's deadline must not cancel polling")
	_, err = l.Start(t.Context(), f.parent.Hash)
	require.ErrorIs(t, err, ErrAlreadyStarted)

	// Failed buffering leaves the parent unchanged. Acceptance advances it.
	first, err := l.NextChild(t.Context(), session.ID, session.Anchor)
	require.NoError(t, err)
	require.NotNil(t, first)
	require.Equal(t, b.BatchHeader.Hash(), first.Ref.Hash)
	retry, err := l.NextChild(t.Context(), session.ID, session.Anchor)
	require.NoError(t, err)
	require.NotNil(t, retry)
	require.Equal(t, first.Ref, retry.Ref)
	next, err := l.NextChild(t.Context(), session.ID, retry.Ref)
	require.NoError(t, err)
	require.Nil(t, next)

	point.HotShotStart = 501
	resetCtx, cancel := context.WithCancel(t.Context())
	reset, err := l.SetBatchPosition(resetCtx, f.parent.Hash)
	cancel()
	require.NoError(t, err)
	require.NotEqual(t, session.ID, reset.ID)
	require.NoError(t, pollCtx.Err(), "reset must keep the same poller running")
	_, err = l.NextChild(t.Context(), session.ID, f.parent)
	require.ErrorIs(t, err, ErrStaleSession)
	child, err := l.NextChild(t.Context(), reset.ID, reset.Anchor)
	require.NoError(t, err)
	require.NotNil(t, child)

	l.Stop()
	l.Stop()
	require.ErrorIs(t, pollCtx.Err(), context.Canceled)
	require.Empty(t, polls, "reset must not start a second poller")
	_, err = l.NextChild(t.Context(), reset.ID, reset.Anchor)
	require.ErrorIs(t, err, ErrNotStarted)
	restart, err := l.Start(t.Context(), f.parent.Hash)
	require.NoError(t, err)
	require.NotEqual(t, reset.ID, restart.ID)
	_, err = l.NextChild(t.Context(), reset.ID, reset.Anchor)
	require.ErrorIs(t, err, ErrStaleSession)
}

func TestSessionRecoveryFailures(t *testing.T) {
	old, fresh := common.Hash{1}, common.Hash{2}
	l := testLifecycle(t, func(_ context.Context, hash common.Hash) (recoveryPoint, error) {
		if hash == old {
			return recoveryPoint{}, ErrSourceUnavailable
		}
		return recoveryPoint{Anchor: eth.L2BlockRef{Number: 100, Hash: hash}, HotShotStart: 500}, nil
	})
	_, err := l.Start(t.Context(), old)
	require.ErrorIs(t, err, ErrSourceUnavailable)
	_, err = l.SetBatchPosition(t.Context(), fresh)
	require.ErrorIs(t, err, ErrNotStarted)
	first, err := l.Start(t.Context(), fresh)
	require.NoError(t, err)

	_, err = l.SetBatchPosition(t.Context(), old)
	require.ErrorIs(t, err, ErrSourceUnavailable)
	_, err = l.NextChild(t.Context(), first.ID, first.Anchor)
	require.ErrorIs(t, err, ErrStaleSession)
	_, err = l.Start(t.Context(), fresh)
	require.ErrorIs(t, err, ErrAlreadyStarted)

	replacement := common.Hash{3}
	second, err := l.SetBatchPosition(t.Context(), replacement)
	require.NoError(t, err)
	require.Equal(t, first.Anchor.Number, second.Anchor.Number)
	require.Equal(t, replacement, second.Anchor.Hash)
	require.NotEqual(t, first.ID, second.ID)
}

func TestSessionDiscardsLateChild(t *testing.T) {
	for _, action := range []string{"reset", "stop", "cancel request"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				anchor := eth.L2BlockRef{Hash: common.Hash{1}, Number: 100}
				l := testLifecycle(t, func(context.Context, common.Hash) (recoveryPoint, error) {
					return recoveryPoint{Anchor: anchor}, nil
				})
				release := make(chan struct{})
				var lookupCtx context.Context
				l.selectChild = func(ctx context.Context, _ recoveryPoint, _ eth.L2BlockRef) (*Child, error) {
					lookupCtx = ctx
					<-release // The source ignores cancellation.
					return &Child{}, nil
				}

				session, err := l.Start(t.Context(), anchor.Hash)
				require.NoError(t, err)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var child *Child
				var childErr error
				go func() { child, childErr = l.NextChild(ctx, session.ID, anchor) }()
				synctest.Wait()

				want := context.Canceled
				switch action {
				case "reset":
					_, err = l.SetBatchPosition(t.Context(), anchor.Hash)
					require.NoError(t, err)
					want = ErrStaleSession
				case "stop":
					l.Stop()
				case "cancel request":
					cancel()
					active, err := l.activeSession()
					require.NoError(t, err)
					require.Equal(t, session.ID, active.id)
				}
				synctest.Wait()
				require.ErrorIs(t, lookupCtx.Err(), context.Canceled)
				close(release)
				synctest.Wait()
				require.Nil(t, child)
				require.ErrorIs(t, childErr, want)
			})
		})
	}
}

func TestSessionSupersededRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		initial, slow, replacement := common.Hash{1}, common.Hash{2}, common.Hash{3}
		release := make(chan struct{})
		l := testLifecycle(t, func(ctx context.Context, hash common.Hash) (recoveryPoint, error) {
			if hash == slow {
				<-release
			}
			return recoveryPoint{Anchor: eth.L2BlockRef{Hash: hash}}, nil
		})
		first, err := l.Start(t.Context(), initial)
		require.NoError(t, err)
		var lateErr error
		go func() { _, lateErr = l.SetBatchPosition(t.Context(), slow) }()
		synctest.Wait()
		_, err = l.NextChild(t.Context(), first.ID, first.Anchor)
		require.ErrorIs(t, err, ErrStaleSession, "invalidate before the resolver returns")
		_, err = l.NextChild(t.Context(), 0, first.Anchor)
		require.ErrorIs(t, err, ErrStaleSession)
		latest, err := l.SetBatchPosition(t.Context(), replacement)
		require.NoError(t, err)
		close(release)
		synctest.Wait()
		require.ErrorIs(t, lateErr, ErrStaleSession)
		active, err := l.activeSession()
		require.NoError(t, err)
		require.Equal(t, latest.ID, active.id)
		require.Equal(t, replacement, active.point.Anchor.Hash)
	})
}

func TestSessionStopDuringStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := testLifecycle(t, func(ctx context.Context, hash common.Hash) (recoveryPoint, error) {
			<-ctx.Done()
			return recoveryPoint{Anchor: eth.L2BlockRef{Hash: hash}}, nil
		})
		var startErr error
		go func() { _, startErr = l.Start(t.Context(), common.Hash{1}) }()
		synctest.Wait()
		l.Stop()
		synctest.Wait()
		require.ErrorIs(t, startErr, context.Canceled)
		_, err := l.activeSession()
		require.ErrorIs(t, err, ErrNotStarted)
	})
}
