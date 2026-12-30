package op

import (
	"context"
	"errors"
	"math"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/EspressoSystems/espresso-streamers/op/derivation"
	"github.com/ethereum-optimism/optimism/op-service/eth"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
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
		selectChild: func(context.Context, *streamSession, eth.L2BlockRef) (*Child, error) {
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
	l.selectChild = func(ctx context.Context, got *streamSession, parent eth.L2BlockRef) (*Child, error) {
		require.Equal(t, point, got.point)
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
				l.selectChild = func(ctx context.Context, _ *streamSession, _ eth.L2BlockRef) (*Child, error) {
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

type runtimeSource struct {
	fetchFn func(context.Context, *streamSession) (bool, error)
	entries map[uint64][]*derivation.EspressoBatch
	readErr error
}

func (s *runtimeSource) fetch(ctx context.Context, session *streamSession) (bool, error) {
	return s.fetchFn(ctx, session)
}

func (s *runtimeSource) candidates(_ context.Context, _ *streamSession, height uint64) ([]*derivation.EspressoBatch, error) {
	return s.entries[height], s.readErr
}

func TestRuntimeSelectionDuringFetch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSelectionTest(t)
		f.streamer.finalityInterval = time.Second
		f.streamer.finalizedL1 = eth.L1BlockRef{}
		polls := 0
		f.streamer.pollerFunc = func(context.Context) (*eth.SyncStatus, error) {
			polls++
			finalized := createL1BlockRef(29)
			if polls > 1 {
				finalized = *eth.BlockRefFromHeader(f.origin)
			}
			return &eth.SyncStatus{FinalizedL1: finalized, FinalizedL2: createL2BlockRef(90, createL1BlockRef(20))}, nil
		}

		var checkpointReads int
		f.FinalizedStateFunc = func(*bind.CallOpts) (FinalizedState, error) {
			checkpointReads++
			return FinalizedState{}, nil
		}
		wrong, first, second := f.batch(t, f.origin, 1), f.batch(t, f.origin, 2), f.batch(t, f.origin, 3)
		wrong.Batch.ParentHash = common.Hash{2}
		var starts []uint64
		source := &runtimeSource{
			entries: map[uint64][]*derivation.EspressoBatch{101: {wrong, first, second}},
			fetchFn: func(ctx context.Context, session *streamSession) (bool, error) {
				starts = append(starts, session.point.HotShotStart)
				<-ctx.Done()
				return false, ctx.Err()
			},
		}
		point := recoveryPoint{Anchor: f.parent, HotShotStart: 500}
		l := f.streamer.newLifecycle(f.cfg, resolveFunc(func(context.Context, common.Hash) (recoveryPoint, error) {
			return point, nil
		}), source)
		defer l.Stop()
		ctx := t.Context()
		session, err := l.Start(ctx, f.parent.Hash)
		require.NoError(t, err)
		synctest.Wait()
		require.Equal(t, []uint64{500}, starts)
		child, err := l.NextChild(ctx, session.ID, f.parent)
		require.NoError(t, err)
		require.Nil(t, child, "origin 30 is still unfinalized")

		// The HotShot fetch is still blocked. Finality and reads must progress.
		time.Sleep(time.Second)
		synctest.Wait()
		for range 2 {
			child, err = l.NextChild(ctx, session.ID, f.parent)
			require.NoError(t, err)
			require.NotNil(t, child)
			require.Equal(t, first.BatchHeader.Hash(), child.Ref.Hash)
		}
		next, err := l.NextChild(ctx, session.ID, child.Ref)
		require.NoError(t, err)
		require.Nil(t, next)

		point.HotShotStart = 480
		reset, err := l.SetBatchPosition(ctx, f.parent.Hash)
		require.NoError(t, err)
		synctest.Wait()
		require.Equal(t, []uint64{500, 480}, starts, "reset cancels the old fetch and uses the new checkpoint")
		require.Zero(t, checkpointReads, "routine finality polls cannot override the recovery checkpoint")
		_, err = l.NextChild(ctx, session.ID, f.parent)
		require.ErrorIs(t, err, ErrStaleSession)

		source.readErr = errors.New("history unavailable")
		_, err = l.NextChild(ctx, reset.ID, f.parent)
		require.ErrorIs(t, err, ErrSourceUnavailable)
		require.ErrorIs(t, err, source.readErr)
		for _, invalid := range []eth.L2BlockRef{
			{}, {Hash: f.parent.Hash, Number: math.MaxUint64}, {Hash: f.parent.Hash, Time: math.MaxUint64},
		} {
			_, err = l.NextChild(ctx, reset.ID, invalid)
			require.ErrorIs(t, err, ErrInconsistentInput, "invalid parent must fail before the history lookup")
		}
		source.readErr = nil
		child, err = l.NextChild(ctx, reset.ID, f.parent)
		require.NoError(t, err)
		require.NotNil(t, child)
		require.Equal(t, first.BatchHeader.Hash(), child.Ref.Hash)
	})
}

func TestRuntimeFetchPacingAndFailedReset(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSelectionTest(t)
		s, anchor := f.streamer, f.parent
		var fetches atomic.Int32
		source := &runtimeSource{fetchFn: func(context.Context, *streamSession) (bool, error) {
			switch fetches.Add(1) {
			case 1:
				return false, errors.New("fetch failed")
			case 2:
				return false, nil // more history available
			default:
				return true, nil
			}
		}}
		l := s.newLifecycle(f.cfg, resolveFunc(func(_ context.Context, hash common.Hash) (recoveryPoint, error) {
			if hash != anchor.Hash {
				return recoveryPoint{}, ErrSourceUnavailable
			}
			return recoveryPoint{Anchor: anchor, HotShotStart: 500}, nil
		}), source)
		defer l.Stop()
		ctx := t.Context()
		_, err := l.Start(ctx, anchor.Hash)
		require.NoError(t, err)
		synctest.Wait()
		require.EqualValues(t, 1, fetches.Load())
		time.Sleep(s.retryTime)
		synctest.Wait()
		require.EqualValues(t, 3, fetches.Load(), "retry after backoff, then catch up without delay")

		_, err = l.SetBatchPosition(ctx, common.Hash{})
		require.ErrorIs(t, err, ErrSourceUnavailable)
		time.Sleep(2 * s.idlePollInterval)
		synctest.Wait()
		require.EqualValues(t, 3, fetches.Load(), "no reads while recovery is unresolved")
		_, err = l.SetBatchPosition(ctx, anchor.Hash)
		require.NoError(t, err)
		time.Sleep(s.idlePollInterval)
		synctest.Wait()
		require.EqualValues(t, 4, fetches.Load())
		l.Stop()
		time.Sleep(s.idlePollInterval)
		require.EqualValues(t, 4, fetches.Load())
	})
}
