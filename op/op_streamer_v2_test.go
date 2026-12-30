package op

import (
	"context"
	"errors"
	"math"
	"math/big"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EspressoSystems/espresso-streamers/op/derivation"
	"github.com/ethereum-optimism/optimism/op-node/rollup"
	"github.com/ethereum-optimism/optimism/op-node/rollup/derive"
	"github.com/ethereum-optimism/optimism/op-service/crypto"
	"github.com/ethereum-optimism/optimism/op-service/eth"
	opsigner "github.com/ethereum-optimism/optimism/op-service/signer"
	"github.com/ethereum-optimism/optimism/op-service/testutils"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	geth_types "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/stretchr/testify/require"
)

// testPrivateKey is the batcher key the ported tests sign with, carried over from
// the pre-v2 suite so signer addresses stay comparable across the two.
const testPrivateKey = "59c6995e998f97a5a0044966f0945389dc9e86dae88c7a8412f4603b6b78690d"

// Use a post-Ecotone L1-info deposit to exercise the configured fork schedule.
var testRollupConfig = &rollup.Config{BlockTime: 1, EcotoneTime: new(uint64)}

// newTestStreamer builds a Streamer over a MockStreamerSource, anchored at
// originBatchPos. The mock resolves that position's hash to
// createHashFromHeight(originBatchPos), which is therefore the store's initial tip.
func newTestStreamer(t *testing.T, namespace uint64, batcher common.Address, originBatchPos uint64) (*MockStreamerSource, *Streamer) {
	t.Helper()

	state := NewMockStreamerSource()
	state.TeeBatcherAddr = batcher

	streamer, err := NewStreamer(
		context.Background(),
		state,
		state,
		state,
		state,
		batchAuthenticatorAddr,
		namespace,
		derivation.CreateEspressoBatchUnmarshaler(testRollupConfig),
		func(context.Context) (*eth.SyncStatus, error) { return state.SyncStatus(), nil },
		time.Second,
		50*time.Millisecond,
		new(NoOpLogger),
		0,
		originBatchPos,
	)
	require.NoError(t, err)
	return state, streamer
}

// chainedBatch builds a batch at l2Number that declares parentHash, so callers can
// link a sequence the way the store requires: batch N+1's parent must be batch N's
// header hash. The mock's own CreateEspressoTxnData helpers cannot do this - they
// derive a batch's parent from its own height - so chaining is done here.
//
// Mirror the L1 origin in the info deposit so distinct origins also produce
// distinct batch hashes.
func chainedBatch(l2Number uint64, parentHash common.Hash, signer common.Address, originNumber uint64) *derivation.EspressoBatch {
	return &derivation.EspressoBatch{
		BatchHeader: &geth_types.Header{
			ParentHash: parentHash,
			Number:     new(big.Int).SetUint64(l2Number),
		},
		Batch: derive.SingularBatch{
			ParentHash: parentHash,
			EpochNum:   rollup.Epoch(originNumber),
			EpochHash:  createHashFromHeight(originNumber),
			Timestamp:  l2Number,
		},
		L1InfoDeposit: geth_types.NewTx(&geth_types.DepositTx{
			Data: createHashFromHeight(originNumber).Bytes(),
		}),
		SignerAddress: signer,
	}
}

// -----------------------------------------------------------------------------
// Construction
// -----------------------------------------------------------------------------

func TestNewStreamerValidation(t *testing.T) {
	state := NewMockStreamerSource()
	poller := func(context.Context) (*eth.SyncStatus, error) { return state.SyncStatus(), nil }

	newWith := func(authAddr common.Address, l2 L2Client, lc LightClientCallerInterface,
		p func(context.Context) (*eth.SyncStatus, error), interval time.Duration) error {
		_, err := NewStreamer(
			context.Background(), state, state, l2, lc, authAddr, 1,
			derivation.CreateEspressoBatchUnmarshaler(testRollupConfig), p, interval, time.Second, new(NoOpLogger), 0, 1,
		)
		return err
	}

	t.Run("valid", func(t *testing.T) {
		require.NoError(t, newWith(batchAuthenticatorAddr, state, state, poller, time.Second))
	})
	t.Run("missing rollup configuration", func(t *testing.T) {
		_, err := NewStreamer(
			context.Background(), state, state, state, state, batchAuthenticatorAddr, 1,
			derivation.CreateEspressoBatchUnmarshaler(nil), poller, time.Second, time.Second, new(NoOpLogger), 0, 1,
		)
		require.ErrorContains(t, err, "batch decoder")
	})
	t.Run("zero BatchAuthenticator address", func(t *testing.T) {
		require.ErrorContains(t, newWith(common.Address{}, state, state, poller, time.Second), "BatchAuthenticator address must be set")
	})
	t.Run("nil pollerFunc", func(t *testing.T) {
		require.ErrorContains(t, newWith(batchAuthenticatorAddr, state, state, nil, time.Second), "pollerFunc must be set")
	})
	t.Run("nil l2Client", func(t *testing.T) {
		require.ErrorContains(t, newWith(batchAuthenticatorAddr, nil, state, poller, time.Second), "l2Client must be set")
	})
	t.Run("nil lightClient", func(t *testing.T) {
		// It is read every poll iteration, so a nil would panic in the poll goroutine.
		require.ErrorContains(t, newWith(batchAuthenticatorAddr, state, nil, poller, time.Second), "lightClient must be set")
	})
	t.Run("non-positive retryTime", func(t *testing.T) {
		// Otherwise a failing endpoint would be retried with no delay at all.
		require.ErrorContains(t, newWith(batchAuthenticatorAddr, state, state, poller, 0), "retryTime must be positive")
	})
}

func TestNewStreamerSeedsTipFromL2Client(t *testing.T) {
	const originBatchPos = uint64(7)
	_, streamer := newTestStreamer(t, 1, common.Address{}, originBatchPos)

	require.Equal(t, createHashFromHeight(originBatchPos), streamer.store.tip(),
		"tip should be the L2 hash at the anchor position")
	require.Equal(t, originBatchPos+1, streamer.store.nextBatchPos,
		"next position should be one past the anchor")
}

// -----------------------------------------------------------------------------
// checkBatch authorization (ported from the pre-v2 suite)
// -----------------------------------------------------------------------------

// TestCheckBatchAuthorizesL1FinalizedBatcher is the security core: the signer must
// be the batcher authorized at the batch's l1Finalized, which the HotShot header
// fixes by consensus.
func TestCheckBatchAuthorizesL1FinalizedBatcher(t *testing.T) {
	oldBatcher := common.HexToAddress("0x1111111111111111111111111111111111111111")
	newBatcher := common.HexToAddress("0x2222222222222222222222222222222222222222")
	otherAddr := common.HexToAddress("0x3333333333333333333333333333333333333333")

	const originNumber = uint64(50)
	const l1FinalizedNumber = uint64(80)

	cases := []struct {
		name               string
		l1FinalizedBatcher common.Address
		signer             common.Address
		want               BatchValidity
	}{
		{"signer matches l1-finalized batcher: accepted", oldBatcher, oldBatcher, BatchAccept},
		{"signer matches post-rotation batcher: accepted", newBatcher, newBatcher, BatchAccept},
		{"rotated-out batcher: dropped", newBatcher, oldBatcher, BatchDrop},
		{"unknown signer: dropped", oldBatcher, otherAddr, BatchDrop},
		{"no batcher authorized at that block: dropped", common.Address{}, oldBatcher, BatchDrop},
		{"zero signer: dropped", oldBatcher, common.Address{}, BatchDrop},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, streamer := newTestStreamer(t, 1, oldBatcher, 1)
			streamer.finalizedL1 = createL1BlockRef(100)
			// Seed both caches so the check resolves without touching the mock L1 client
			// or the BatchAuthenticator binding.
			streamer.batcherAtL1FinalizedCache.Add(l1FinalizedNumber, tc.l1FinalizedBatcher)
			streamer.finalizedL1StateCache.Add(originNumber, l1State{hash: createHashFromHeight(originNumber)})

			batch := chainedBatch(10, common.Hash{}, tc.signer, originNumber)
			batch.L1Finalized = l1FinalizedNumber

			require.Equal(t, tc.want, streamer.checkBatch(context.Background(), batch))
		})
	}
}

// TestCheckBatchAuthorizesAgainstL1FinalizedNotOrigin pins the property the PR is
// for: the batcher is resolved at the HotShot header's finalized L1 block, never at
// the batch's self-declared L1 origin. A rotated-out key cannot pass by pointing at
// an old-but-real origin from when it was still authorized.
func TestCheckBatchAuthorizesAgainstL1FinalizedNotOrigin(t *testing.T) {
	oldBatcher := common.HexToAddress("0x1111111111111111111111111111111111111111")
	newBatcher := common.HexToAddress("0x2222222222222222222222222222222222222222")

	const originNumber = uint64(50)      // where oldBatcher was still authorized
	const l1FinalizedNumber = uint64(80) // where newBatcher is authorized

	_, streamer := newTestStreamer(t, 1, newBatcher, 1)
	streamer.finalizedL1 = createL1BlockRef(100)
	streamer.finalizedL1StateCache.Add(originNumber, l1State{hash: createHashFromHeight(originNumber)})

	// Distinct batchers at the two blocks: if the origin were consulted, oldBatcher
	// would be accepted.
	streamer.batcherAtL1FinalizedCache.Add(originNumber, oldBatcher)
	streamer.batcherAtL1FinalizedCache.Add(l1FinalizedNumber, newBatcher)

	rotatedOut := chainedBatch(10, common.Hash{}, oldBatcher, originNumber)
	rotatedOut.L1Finalized = l1FinalizedNumber
	require.Equal(t, BatchDrop, streamer.checkBatch(context.Background(), rotatedOut),
		"a batcher authorized only at the declared origin must not be accepted")

	current := chainedBatch(10, common.Hash{}, newBatcher, originNumber)
	current.L1Finalized = l1FinalizedNumber
	require.Equal(t, BatchAccept, streamer.checkBatch(context.Background(), current))
}

func TestCheckBatchUndecidedUntilOriginFinalized(t *testing.T) {
	batcher := common.HexToAddress("0x1111111111111111111111111111111111111111")
	const originNumber = uint64(50)
	// Below both finality points exercised below, so the anchor is never what
	// leaves this batch undecided — the origin is.
	const l1FinalizedNumber = uint64(40)

	_, streamer := newTestStreamer(t, 1, batcher, 1)
	streamer.batcherAtL1FinalizedCache.Add(l1FinalizedNumber, batcher)

	batch := chainedBatch(10, common.Hash{}, batcher, originNumber)
	batch.L1Finalized = l1FinalizedNumber

	// Origin ahead of finalized L1: the origin hash cannot be verified yet.
	streamer.finalizedL1 = createL1BlockRef(originNumber - 1)
	require.Equal(t, BatchUndecided, streamer.checkBatch(context.Background(), batch))

	// Once finality reaches the origin the same batch resolves.
	streamer.finalizedL1 = createL1BlockRef(originNumber + 1)
	require.Equal(t, BatchAccept, streamer.checkBatch(context.Background(), batch))
}

func TestCheckBatchDropsMismatchedOriginHash(t *testing.T) {
	batcher := common.HexToAddress("0x1111111111111111111111111111111111111111")
	const originNumber = uint64(50)
	const l1FinalizedNumber = uint64(80)

	_, streamer := newTestStreamer(t, 1, batcher, 1)
	streamer.finalizedL1 = createL1BlockRef(100)
	streamer.batcherAtL1FinalizedCache.Add(l1FinalizedNumber, batcher)

	batch := chainedBatch(10, common.Hash{}, batcher, originNumber)
	batch.L1Finalized = l1FinalizedNumber
	// Real L1 reports a different hash at that height than the batch declares.
	streamer.finalizedL1StateCache.Add(originNumber, l1State{hash: common.HexToHash("0xdeadbeef")})

	require.Equal(t, BatchDrop, streamer.checkBatch(context.Background(), batch))
}

func TestCheckBatchUndecidedBeforeAnyFinalizedL1(t *testing.T) {
	batcher := common.HexToAddress("0x1111111111111111111111111111111111111111")
	_, streamer := newTestStreamer(t, 1, batcher, 1)
	streamer.finalizedL1 = eth.L1BlockRef{}

	batch := chainedBatch(10, common.Hash{}, batcher, 50)
	batch.L1Finalized = 80
	require.Equal(t, BatchUndecided, streamer.checkBatch(context.Background(), batch))
}

// TestCheckBatchWaitsForLocalL1Finality covers the two L1 finality requirements in
// checkBatch and the order they are applied in. Batcher authorization is resolved at
// the HotShot header's finalized L1 block, so our local view must have finalized that
// height before the answer can be trusted — including when the batcher for that height
// is already cached. The batch's own declared origin is checked only after the signer,
// so a batch from an unauthorized key naming a far-future origin is dropped rather
// than parked in the store as undecided.
func TestCheckBatchWaitsForLocalL1Finality(t *testing.T) {
	ctx := context.Background()

	batcher := common.HexToAddress("0x1111111111111111111111111111111111111111")
	imposter := common.HexToAddress("0x4444444444444444444444444444444444444444")

	const originNumber = uint64(50)
	const l1Finalized = uint64(80)

	// The anchor's batcher is pre-cached in every case, so nothing here depends on
	// the finality guard happening to sit in front of the contract call.
	newStreamer := func(finalizedL1 uint64) *Streamer {
		_, streamer := newTestStreamer(t, 1, batcher, 1)
		streamer.finalizedL1 = createL1BlockRef(finalizedL1)
		streamer.batcherAtL1FinalizedCache.Add(l1Finalized, batcher)
		return streamer
	}

	makeBatch := func(signer common.Address, origin uint64) *derivation.EspressoBatch {
		b := chainedBatch(10, common.Hash{}, signer, origin)
		b.L1Finalized = l1Finalized
		return b
	}

	t.Run("espresso finalized L1 ahead of local view: undecided", func(t *testing.T) {
		streamer := newStreamer(l1Finalized - 1)
		require.Equal(t, BatchUndecided, streamer.checkBatch(ctx, makeBatch(batcher, originNumber)),
			"must wait for our L1 view to finalize the height the batcher is authorized at")
	})

	t.Run("local view caught up: accepted", func(t *testing.T) {
		streamer := newStreamer(l1Finalized)
		require.Equal(t, BatchAccept, streamer.checkBatch(ctx, makeBatch(batcher, originNumber)))
	})

	t.Run("unfinalized origin from authorized batcher: undecided", func(t *testing.T) {
		streamer := newStreamer(l1Finalized)
		require.Equal(t, BatchUndecided, streamer.checkBatch(ctx, makeBatch(batcher, l1Finalized+1)),
			"an authorized batcher's batch waits for its origin to finalize")
	})

	t.Run("far-future origin from unauthorized signer: dropped", func(t *testing.T) {
		streamer := newStreamer(l1Finalized)
		require.Equal(t, BatchDrop, streamer.checkBatch(ctx, makeBatch(imposter, l1Finalized+1_000_000)),
			"an unauthorized signer must be dropped on the spot; an origin it declares "+
				"itself must not be able to park it in the store as undecided")
	})
}

// TestCheckBatchPastAtOrBelowFinalizedL2 covers batches that finalization has already
// passed: they have been derived, so they are skipped rather than stored, and without
// spending the batcher and L1 origin lookups to find that out.
func TestCheckBatchPastAtOrBelowFinalizedL2(t *testing.T) {
	batcher := common.HexToAddress("0x1111111111111111111111111111111111111111")
	const finalizedL2 = uint64(10)

	for _, l2Number := range []uint64{finalizedL2 - 1, finalizedL2} {
		_, streamer := newTestStreamer(t, 42, batcher, 1)
		// The consumer has processed up to the finalized head; the watermark never
		// passes the cursor so it must be anchored there first.
		streamer.SetBatchPosition(eth.L2BlockRef{Number: finalizedL2, Hash: createHashFromHeight(finalizedL2)})
		streamer.store.advanceOnFinalization(finalizedL2)

		batch := chainedBatch(l2Number, common.Hash{}, batcher, 50)
		batch.L1Finalized = 80
		require.Equal(t, BatchPast, streamer.checkBatch(context.Background(), batch),
			"batch %d is at or below the finalized L2 head %d", l2Number, finalizedL2)
	}
}

// -----------------------------------------------------------------------------
// Store: tip tracking, competing candidates, pruning
// -----------------------------------------------------------------------------

// acceptedBatch stores a batch already marked BatchAccept, so Peek serves it
// without re-deriving validity. Lets the store's behaviour be tested on its own.
func acceptedBatch(t *testing.T, s *Streamer, l2Number uint64, parentHash common.Hash) *derivation.EspressoBatch {
	t.Helper()
	b := chainedBatch(l2Number, parentHash, common.Address{}, 1)
	s.store.insert(candidatePosition{hotShotHeight: l2Number}, b, BatchAccept)
	return b
}

func TestPeekEmptyStore(t *testing.T) {
	_, streamer := newTestStreamer(t, 42, common.Address{}, 1)
	require.Nil(t, streamer.Peek(context.Background()))
}

func TestStoreServesBatchesInOrderAndAdvancesTip(t *testing.T) {
	const origin = uint64(1)
	_, streamer := newTestStreamer(t, 42, common.Address{}, origin)
	ctx := context.Background()

	first := acceptedBatch(t, streamer, origin+1, createHashFromHeight(origin))
	second := acceptedBatch(t, streamer, origin+2, first.BatchHeader.Hash())

	require.Equal(t, first.Hash(), streamer.Peek(ctx).Hash())
	streamer.AdvancePosition()
	require.Equal(t, first.BatchHeader.Hash(), streamer.store.tip(), "consumed batch becomes the tip")

	require.Equal(t, second.Hash(), streamer.Peek(ctx).Hash())
	streamer.AdvancePosition()

	require.Nil(t, streamer.Peek(ctx), "nothing left to serve")
}

// TestStoreKeepsCompetingCandidatesWithSameParent is the regression test for a batch
// being lost: a bad batch (an L1 origin that gets reorged out) arrives first and sits
// Undecided, then the valid batch for the same slot arrives with the same parent hash.
// Deduplicating on parent hash discarded the valid one, leaving the position dead once
// the bad batch was finally dropped.
func TestStoreKeepsCompetingCandidatesWithSameParent(t *testing.T) {
	batcher := common.HexToAddress("0x1111111111111111111111111111111111111111")
	const origin = uint64(1)
	const l1Finalized = uint64(80)
	const badOrigin = uint64(50)
	const goodOrigin = uint64(60)

	_, streamer := newTestStreamer(t, 42, batcher, origin)
	ctx := context.Background()
	parent := createHashFromHeight(origin)

	streamer.batcherAtL1FinalizedCache.Add(l1Finalized, batcher)
	// Both origins are finalized, but the bad one's hash does not match L1.
	streamer.finalizedL1 = createL1BlockRef(100)
	streamer.finalizedL1StateCache.Add(badOrigin, l1State{hash: common.HexToHash("0xreorged")})
	streamer.finalizedL1StateCache.Add(goodOrigin, l1State{hash: createHashFromHeight(goodOrigin)})

	bad := chainedBatch(origin+1, parent, batcher, badOrigin)
	bad.L1Finalized = l1Finalized
	streamer.store.insert(candidatePosition{hotShotHeight: 10}, bad, BatchUndecided)

	good := chainedBatch(origin+1, parent, batcher, goodOrigin)
	good.L1Finalized = l1Finalized
	streamer.store.insert(candidatePosition{hotShotHeight: 11}, good, BatchUndecided)

	require.Equal(t, 2, storeTotal(streamer), "both candidates must be retained")

	// Peek drops the bad candidate and falls through to the good one in one call.
	got := streamer.Peek(ctx)
	require.NotNil(t, got, "the valid batch must still be reachable")
	require.Equal(t, good.Hash(), got.Hash())
}

func TestStoreWaitsThenRejectsOnlyTheFirstSameHashCandidate(t *testing.T) {
	ctx := context.Background()
	batcher := common.HexToAddress("0x1111")
	_, streamer := newTestStreamer(t, 42, batcher, 1)
	parent := createHashFromHeight(1)

	// A different signer claims the same header and L1-info deposit but
	// supplies different transactions. The batch hash covers neither difference.
	first := chainedBatch(2, parent, common.HexToAddress("0x2222"), 1)
	tx, err := geth_types.NewTx(&geth_types.LegacyTx{Nonce: 1}).MarshalBinary()
	require.NoError(t, err)
	first.Batch.Transactions = append(first.Batch.Transactions, tx)
	second := chainedBatch(2, parent, batcher, 1)
	first.L1Finalized, second.L1Finalized = 1, 1
	require.Equal(t, first.Hash(), second.Hash())

	streamer.store.insert(candidatePosition{hotShotHeight: 10, txIndex: 2}, first, BatchUndecided)
	streamer.store.insert(candidatePosition{hotShotHeight: 10, txIndex: 5}, second, BatchAccept)
	require.Nil(t, streamer.Peek(ctx), "the first entry is still waiting for finality")

	streamer.pollForFinality(ctx)
	require.Same(t, second, streamer.Peek(ctx), "rejecting the first signer must leave the second entry available")
}

func TestStoreDeduplicatesOnlySamePosition(t *testing.T) {
	const origin = uint64(1)
	_, streamer := newTestStreamer(t, 42, common.Address{}, origin)
	parent := createHashFromHeight(origin)

	first := chainedBatch(origin+1, parent, common.Address{}, 1)
	again := chainedBatch(origin+1, parent, common.Address{}, 1)
	require.Equal(t, first.Hash(), again.Hash(), "same contents must hash the same")

	pos := candidatePosition{hotShotHeight: 10}
	streamer.store.insert(pos, first, BatchUndecided)
	streamer.store.insert(pos, again, BatchAccept)
	require.Equal(t, 1, storeTotal(streamer))
	got, validity := streamer.store.peek()
	require.Same(t, first, got.batch)
	require.Equal(t, BatchUndecided, validity, "re-fetching must preserve the cached verdict")

	// The same bytes submitted again get their own verdict.
	streamer.store.insert(candidatePosition{hotShotHeight: 11}, again, BatchUndecided)
	require.Equal(t, 2, storeTotal(streamer))
	streamer.store.setValidity(got, BatchAccept)
	require.Same(t, first, streamer.Peek(context.Background()))
	streamer.store.remove(got)
	next, validity := streamer.store.peek()
	require.Same(t, again, next.batch)
	require.Equal(t, BatchUndecided, validity)
}

func TestStoreIgnoresStaleChecksAfterRefetch(t *testing.T) {
	_, streamer := newTestStreamer(t, 42, common.Address{}, 1)
	store := streamer.store
	pos := candidatePosition{hotShotHeight: 10}
	first := chainedBatch(2, store.tip(), common.Address{}, 1)
	store.insert(pos, first, BatchUndecided)
	pending, _ := store.peek()
	store.remove(pending)

	refetched := chainedBatch(2, store.tip(), common.Address{}, 1)
	store.insert(pos, refetched, BatchUndecided)
	store.setValidity(pending, BatchAccept)
	store.remove(pending)

	got, validity := store.peek()
	require.Same(t, refetched, got.batch)
	require.Equal(t, BatchUndecided, validity)
}

// storeTotal reads the store's batch count under its lock.
func storeTotal(s *Streamer) int {
	s.store.mu.RLock()
	defer s.store.mu.RUnlock()
	total := 0
	for _, candidates := range s.store.batches {
		total += len(candidates)
	}
	return total
}

// storeHasStale reports whether the store still holds a batch at or below the height it
// believes is finalized.
func storeHasStale(s *Streamer) bool {
	s.store.mu.RLock()
	defer s.store.mu.RUnlock()
	for height := range s.store.batches {
		if height <= s.store.lastFinalizedL2 {
			return true
		}
	}
	return false
}

func TestStoreOutOfOrderInsertsServedInOrder(t *testing.T) {
	const origin = uint64(1)
	_, streamer := newTestStreamer(t, 42, common.Address{}, origin)
	ctx := context.Background()

	// Build the chain, then insert the child before the parent.
	first := chainedBatch(origin+1, createHashFromHeight(origin), common.Address{}, 1)
	second := chainedBatch(origin+2, first.BatchHeader.Hash(), common.Address{}, 1)

	streamer.store.insert(candidatePosition{hotShotHeight: 10}, second, BatchAccept)
	require.Nil(t, streamer.Peek(ctx), "the later batch must not be served early")

	streamer.store.insert(candidatePosition{hotShotHeight: 11}, first, BatchAccept)
	require.Equal(t, first.Hash(), streamer.Peek(ctx).Hash())
	streamer.AdvancePosition()
	require.Equal(t, second.Hash(), streamer.Peek(ctx).Hash())
}

func TestStorePeekFailsClosedOnUnsetTip(t *testing.T) {
	const origin = uint64(1)
	_, streamer := newTestStreamer(t, 42, common.Address{}, origin)

	acceptedBatch(t, streamer, origin+1, createHashFromHeight(origin))

	// Forcing the invariant violation: an unset tip must serve nothing rather than
	// pick a fork by map iteration order.
	streamer.store.mu.Lock()
	streamer.store.tipHash = common.Hash{}
	streamer.store.mu.Unlock()

	require.Nil(t, streamer.Peek(context.Background()))
}

// TestSetBatchPositionRepositionsAndRetargetsTip covers both heads a caller can anchor
// to: the streamer takes whichever L2 block it is handed, rather than reaching into a
// sync status for one of them itself.
func TestSetBatchPositionRepositionsAndRetargetsTip(t *testing.T) {
	const origin = uint64(1)
	state, streamer := newTestStreamer(t, 42, common.Address{}, origin)

	state.AdvanceL2ByNBlocks(5)
	state.FinalizedL2 = createL2BlockRef(2, state.FinalizedL1)
	syncStatus := state.SyncStatus()

	for _, tc := range []struct {
		name string
		head eth.L2BlockRef
	}{
		{"safe L2 head", syncStatus.SafeL2},
		{"finalized L2 head", syncStatus.FinalizedL2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			streamer.SetBatchPosition(tc.head)

			require.Equal(t, tc.head.Hash, streamer.store.tip())
			require.Equal(t, tc.head.Number+1, streamer.store.nextBatchPos)
		})
	}
}

func TestSetBatchPositionIgnoresEmptyHead(t *testing.T) {
	const origin = uint64(3)
	_, streamer := newTestStreamer(t, 42, common.Address{}, origin)
	before := streamer.store.tip()

	streamer.SetBatchPosition(eth.L2BlockRef{})
	require.Equal(t, before, streamer.store.tip(), "an empty L2 head must not zero the tip")
	require.Equal(t, origin+1, streamer.store.nextBatchPos, "nor move the position to 1")
}

func TestStorePrunesFinalizedAndLeavesNoStale(t *testing.T) {
	const origin = uint64(1)
	_, streamer := newTestStreamer(t, 42, common.Address{}, origin)

	first := acceptedBatch(t, streamer, origin+1, createHashFromHeight(origin))
	acceptedBatch(t, streamer, origin+2, first.BatchHeader.Hash())

	require.NotNil(t, streamer.Peek(context.Background()))
	streamer.AdvancePosition()

	streamer.store.advanceOnFinalization(origin + 1)

	require.Equal(t, 1, storeTotal(streamer), "the finalized slot should be gone")
	require.False(t, storeHasStale(streamer), "nothing may survive at or below the finalized height")
}

// Finalization pruning must not delete the slot the cursor points at or anything above it, and the
// watermark must cap at cursor-1, so parked candidates stay reachable and re-checkable
// after finality overtakes a stalled consumer.
func TestPruneNeverPassesTheCursor(t *testing.T) {
	const origin = uint64(4)
	_, streamer := newTestStreamer(t, 42, common.Address{}, origin)

	parked := chainedBatch(origin+1, createHashFromHeight(origin), common.Address{}, 1)
	streamer.store.insert(candidatePosition{}, parked, BatchUndecided)

	streamer.store.advanceOnFinalization(origin + 3) // finality overtakes the stalled cursor

	require.Equal(t, 1, storeTotal(streamer), "the cursor's slot must survive pruning")
	require.Equal(t, origin, streamer.store.finalizedL2(),
		"the watermark must cap at cursor-1 so the parked batch is not verdicted Past")
	got, _ := streamer.store.peek()
	require.Same(t, parked, got.batch, "peek must still see the parked candidate")
}

func TestStoreRemovePreservesHotShotOrder(t *testing.T) {
	const origin = uint64(1)
	_, streamer := newTestStreamer(t, 42, common.Address{}, origin)
	parent := createHashFromHeight(origin)

	// Reconstruct older entries after newer ones have already been cached.
	positions := []candidatePosition{
		{hotShotHeight: 500, txIndex: 2},
		{hotShotHeight: 500, txIndex: 5},
		{hotShotHeight: 501, txIndex: 0},
	}
	for i := len(positions) - 1; i >= 0; i-- {
		b := chainedBatch(origin+1, parent, common.Address{}, uint64(i+1))
		streamer.store.insert(positions[i], b, BatchAccept)
	}

	for i, pos := range positions {
		got, _ := streamer.store.peek()
		require.Equal(t, pos, got.position)
		require.Equal(t, uint64(i+1), got.batch.L1Origin().Number)
		streamer.store.remove(got)
	}
	require.Zero(t, storeTotal(streamer))
}

func TestStoreAdvanceWithoutPeekIsANoOp(t *testing.T) {
	const origin = uint64(3)
	_, streamer := newTestStreamer(t, 42, common.Address{}, origin)
	before := streamer.store.tip()

	streamer.AdvancePosition()

	require.Equal(t, before, streamer.store.tip(), "tip only moves for a batch that was handed out")
	require.Equal(t, origin+1, streamer.store.nextBatchPos,
		"position must not move either: advancing it without the tip wedges peek permanently")
}

// TestAdvanceAfterWithheldPeekDoesNotMoveTip pins the Peek/AdvancePosition handoff: a
// batch Peek withheld as undecided must not become the tip if the consumer advances
// anyway, which would adopt a block nobody derived.
func TestAdvanceAfterWithheldPeekDoesNotMoveTip(t *testing.T) {
	batcher := common.HexToAddress("0x1111111111111111111111111111111111111111")
	const origin = uint64(1)
	_, streamer := newTestStreamer(t, 42, batcher, origin)
	// No finalized L1 yet, so the re-check inside Peek returns BatchUndecided.
	streamer.finalizedL1 = eth.L1BlockRef{}

	batch := chainedBatch(origin+1, createHashFromHeight(origin), batcher, 50)
	batch.L1Finalized = 80
	streamer.store.insert(candidatePosition{}, batch, BatchUndecided)

	before := streamer.store.tip()
	require.Nil(t, streamer.Peek(context.Background()), "an undecided batch must not be served")

	streamer.AdvancePosition()

	require.Equal(t, before, streamer.store.tip(), "a withheld batch must not become the tip")
	require.Equal(t, origin+1, streamer.store.nextBatchPos, "the position must not move for a withheld batch")
}

// TestAdvanceWithoutPeekLeavesStoreRecoverable pins the no-op: a spurious
// AdvancePosition must not wedge the store (#485).
func TestAdvanceWithoutPeekLeavesStoreRecoverable(t *testing.T) {
	const origin = uint64(1)
	_, streamer := newTestStreamer(t, 42, common.Address{}, origin)

	streamer.AdvancePosition() // nothing was peeked

	batch := chainedBatch(origin+1, createHashFromHeight(origin), common.Address{}, 1)
	streamer.store.insert(candidatePosition{}, batch, BatchAccept)

	got := streamer.Peek(context.Background())
	require.NotNil(t, got, "a stale advance must leave the store recoverable")
	require.Equal(t, origin+1, got.Number())
}

// -----------------------------------------------------------------------------
// Fetch path
// -----------------------------------------------------------------------------

func fetchSigner(t *testing.T, namespace uint64) (common.Address, crypto.ChainSigner) {
	t.Helper()
	factory, signer, err := crypto.ChainSignerFactoryFromConfig(&NoOpLogger{}, testPrivateKey, "", "", opsigner.CLIConfig{})
	require.NoError(t, err)
	return signer, factory(new(big.Int).SetUint64(namespace), common.Address{})
}

// Fetch tests use a real L1-info deposit so they exercise the OP decoder.
func fetchBatch(t *testing.T, parent uint64, signer common.Address) *derivation.EspressoBatch {
	t.Helper()
	batch := chainedBatch(parent+1, createHashFromHeight(parent), signer, 1)
	batch.BatchHeader.Time = batch.Batch.Timestamp
	l1 := &testutils.MockBlockInfo{InfoNum: 1, InfoHash: batch.Batch.EpochHash, InfoBaseFee: big.NewInt(1)}
	deposit, err := derive.L1InfoDeposit(testRollupConfig, params.MergedTestChainConfig, eth.SystemConfig{}, 0, l1, batch.Batch.Timestamp)
	require.NoError(t, err)
	batch.L1InfoDeposit = geth_types.NewTx(deposit)
	return batch
}

// TestFetchStoresAndServesSignedBatch drives the real path: a signed Espresso
// transaction in a HotShot block is fetched, unmarshalled, authorized, stored, and
// served by Peek.
func TestFetchStoresAndServesSignedBatch(t *testing.T) {
	ctx := context.Background()
	const namespace = uint64(42)
	const origin = uint64(1)

	signerAddress, chainSigner := fetchSigner(t, namespace)
	state, streamer := newTestStreamer(t, namespace, signerAddress, origin)

	// The batch's L1 origin must be finalized and hash-match what the mock L1 reports.
	batch := fetchBatch(t, origin, signerAddress)
	txn := createEspressoTransaction(ctx, batch, namespace, chainSigner)
	// A malformed transaction between two submissions must not shift their indices.
	block := createTransactionsInBlock(txn)
	block.Transactions = append(block.Transactions, nil, txn.Payload)
	state.AddEspressoTransactionData(1, namespace, block)

	// One poll iteration, driven directly so the test does not race a ticker.
	streamer.pollForFinality(ctx)
	_, err := streamer.fetchEspressoTransactions(ctx)
	require.NoError(t, err)

	got := streamer.Peek(ctx)
	require.NotNil(t, got, "the signed batch should have been stored and accepted")
	require.Equal(t, batch.Number(), got.Number())
	require.Equal(t, signerAddress, got.SignerAddress, "signer is recovered from the signature")
	first, validity := streamer.store.peek()
	require.Same(t, got, first.batch)
	require.Equal(t, BatchAccept, validity, "Peek must only serve accepted batches")
	require.Equal(t, candidatePosition{hotShotHeight: 1, txIndex: 0}, first.position)
	streamer.store.remove(first)
	second, _ := streamer.store.peek()
	require.Equal(t, candidatePosition{hotShotHeight: 1, txIndex: 2}, second.position)
}

func TestFetchDropsMalformedCandidatesBeforeFinality(t *testing.T) {
	ctx := context.Background()
	const namespace, origin = 42, 1
	signer, chainSigner := fetchSigner(t, namespace)
	good := fetchBatch(t, origin, signer)
	goodTx := createEspressoTransaction(ctx, good, namespace, chainSigner)
	deposit, err := good.L1InfoDeposit.MarshalBinary()
	require.NoError(t, err)

	for _, tc := range []struct {
		name       string
		breakBatch func(*derivation.EspressoBatch)
	}{
		{"header and batch disagree on parent", func(b *derivation.EspressoBatch) { b.Batch.ParentHash[0] ^= 1 }},
		{"header and batch disagree on time", func(b *derivation.EspressoBatch) { b.Batch.Timestamp++ }},
		{"wrong origin number", func(b *derivation.EspressoBatch) { b.Batch.EpochNum++ }},
		{"wrong origin hash", func(b *derivation.EspressoBatch) { b.Batch.EpochHash[0] ^= 1 }},
		{"invalid L1 info", func(b *derivation.EspressoBatch) {
			b.L1InfoDeposit = geth_types.NewTx(&geth_types.DepositTx{Data: []byte{1}})
		}},
		{"empty transaction", func(b *derivation.EspressoBatch) { b.Batch.Transactions = append(b.Batch.Transactions, nil) }},
		{"malformed transaction", func(b *derivation.EspressoBatch) { b.Batch.Transactions = append(b.Batch.Transactions, []byte{0xff}) }},
		{"embedded deposit", func(b *derivation.EspressoBatch) { b.Batch.Transactions = append(b.Batch.Transactions, deposit) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state, streamer := newTestStreamer(t, namespace, signer, origin)
			bad := fetchBatch(t, origin, signer)
			tc.breakBatch(bad)
			block := createTransactionsInBlock(createEspressoTransaction(ctx, bad, namespace, chainSigner))
			block.Transactions = append(block.Transactions, goodTx.Payload)
			state.AddEspressoTransactionData(1, namespace, block)

			// Both entries are signed and claim the same header. Only the
			// well-formed one may wait in the store for the first L1 poll.
			_, err := streamer.fetchEspressoTransactions(ctx)
			require.NoError(t, err)
			require.Equal(t, 1, storeTotal(streamer))
			got, verdict := streamer.store.peek()
			require.Equal(t, candidatePosition{hotShotHeight: 1, txIndex: 1}, got.position)
			require.Equal(t, BatchUndecided, verdict)

			streamer.pollForFinality(ctx)
			require.Same(t, got.batch, streamer.Peek(ctx))
			selected, err := got.batch.ToBlock(testRollupConfig)
			require.NoError(t, err)
			require.Equal(t, good.BatchHeader.Hash(), selected.Hash())
		})
	}
}

func TestFetchKeepsCandidateForAnotherParent(t *testing.T) {
	ctx := context.Background()
	const namespace, origin = 42, 1
	signer, chainSigner := fetchSigner(t, namespace)
	state, streamer := newTestStreamer(t, namespace, signer, origin)

	// The header and batch agree, but the parent is on another fork.
	parent := createL2BlockRef(origin, state.FinalizedL1)
	parent.Hash[0] ^= 1
	batch := fetchBatch(t, origin, signer)
	batch.BatchHeader.ParentHash, batch.Batch.ParentHash = parent.Hash, parent.Hash
	txn := createEspressoTransaction(ctx, batch, namespace, chainSigner)
	state.AddEspressoTransactionData(1, namespace, createTransactionsInBlock(txn))

	streamer.pollForFinality(ctx)
	_, err := streamer.fetchEspressoTransactions(ctx)
	require.NoError(t, err)
	require.Nil(t, streamer.Peek(ctx))

	streamer.SetBatchPosition(parent)
	got := streamer.Peek(ctx)
	require.NotNil(t, got)
	require.Equal(t, batch.BatchHeader.Hash(), got.BatchHeader.Hash())
}

// TestFetchDropsForeignSignedBatch is the same path with a batch signed by a key that
// is not the authorized batcher: it must never reach the store.
func TestFetchDropsForeignSignedBatch(t *testing.T) {
	ctx := context.Background()
	const namespace = uint64(42)
	const origin = uint64(1)

	signerAddress, chainSigner := fetchSigner(t, namespace)

	// Authorize a different address than the one signing.
	authorized := common.HexToAddress("0x9999999999999999999999999999999999999999")
	require.NotEqual(t, authorized, signerAddress)
	state, streamer := newTestStreamer(t, namespace, authorized, origin)

	batch := fetchBatch(t, origin, signerAddress)
	txn := createEspressoTransaction(ctx, batch, namespace, chainSigner)
	state.AddEspressoTransactionData(0, namespace, createTransactionsInBlock(txn))

	streamer.pollForFinality(ctx)
	_, err := streamer.fetchEspressoTransactions(ctx)
	require.NoError(t, err)

	require.Nil(t, streamer.Peek(ctx), "a batch signed by an unauthorized key must be dropped")
	require.Zero(t, storeTotal(streamer), "it must not even be stored")
}

// TestFetchRejectsOverflowingEspressoHeight covers the guard on the reported HotShot
// height: at the maximum, the range's exclusive end would wrap to zero.
func TestFetchRejectsOverflowingEspressoHeight(t *testing.T) {
	state, streamer := newTestStreamer(t, 42, common.Address{}, 1)
	state.LatestEspHeight = math.MaxUint64

	_, err := streamer.fetchEspressoTransactions(context.Background())
	require.ErrorContains(t, err, "overflows uint64")
	require.Zero(t, streamer.hotShotPos, "the position must not move on a rejected height")
}

func TestFetchNoOpWhenCaughtUp(t *testing.T) {
	ctx := context.Background()
	_, streamer := newTestStreamer(t, 42, common.Address{}, 1)

	latest, err := streamer.espressoClient.FetchLatestBlockHeight(ctx)
	require.NoError(t, err)

	streamer.hotShotPos = latest
	caughtUp, err := streamer.fetchEspressoTransactions(ctx)
	require.NoError(t, err)
	require.True(t, caughtUp, "the caught-up path must report itself so the poll loop can pace")
	require.Equal(t, latest, streamer.hotShotPos, "position must not move when already caught up")
}

// TestPollHotShotIdlesWhenCaughtUp pins the fix for #39: once caught up, pollHotShot
// must pace its height polls instead of retrying in a tight loop.
func TestPollHotShotIdlesWhenCaughtUp(t *testing.T) {
	state, streamer := newTestStreamer(t, 42, common.Address{}, 1)

	latest, err := streamer.espressoClient.FetchLatestBlockHeight(context.Background())
	require.NoError(t, err)
	streamer.hotShotPos = latest // caught up: nothing to fetch for the whole window

	before := state.LatestHeightCalls.Load()
	require.NoError(t, streamer.Start(context.Background()))
	time.Sleep(200 * time.Millisecond)
	streamer.Stop()

	calls := state.LatestHeightCalls.Load() - before
	// Loose bounds: the upper pins "no spin", the lower proves the loop stayed
	// alive (a dead loop or error backoff would sit at 0-1 calls).
	require.LessOrEqual(t, calls, int64(10),
		"pollHotShot spun on FetchLatestBlockHeight while caught up: %d calls in 200ms", calls)
	require.GreaterOrEqual(t, calls, int64(2),
		"the poll loop went quiet instead of pacing: %d calls in 200ms", calls)
}

// A finalized L2 reading that does not match a block on the local L2 chain must
// neither prune the store nor raise the watermark. A later verifiable reading must
// still work.
func TestFinalityTickIgnoresUnverifiableL2Height(t *testing.T) {
	const origin = uint64(1)
	state := NewMockStreamerSource()
	boundedL2 := &boundedL2Client{MockStreamerSource: state, head: 50}
	streamer, err := NewStreamer(
		context.Background(), state, state, boundedL2, state, batchAuthenticatorAddr, 42,
		derivation.CreateEspressoBatchUnmarshaler(testRollupConfig),
		func(context.Context) (*eth.SyncStatus, error) { return state.SyncStatus(), nil },
		time.Second, time.Second, new(NoOpLogger), 0, origin,
	)
	require.NoError(t, err)
	state.AdvanceFinalizedL1ByNBlocks(10)
	acceptedBatch(t, streamer, origin+1, createHashFromHeight(origin))

	state.FinalizedL2 = createL2BlockRef(1_000_000, state.FinalizedL1) // beyond the local chain

	streamer.finalityTick(context.Background())

	require.Equal(t, uint64(0), streamer.store.finalizedL2(),
		"a reading naming a block the chain does not have must not raise the watermark")
	require.Equal(t, 1, storeTotal(streamer), "the store must not be pruned on a garbage reading")

	// A verifiable reading afterwards still raises the watermark.
	state.FinalizedL2 = createL2BlockRef(origin, state.FinalizedL1)
	streamer.finalityTick(context.Background())
	require.Equal(t, origin, streamer.store.finalizedL2(),
		"a verifiable reading must still be adopted")
}

// TestPollForFinalityTakesTheFurtherAheadL1View covers reading L1 finality straight from
// the chain alongside the sync status: op-node polls the finalized tag only every
// l1.epoch-poll-interval, so its view can trail the chain and every batch waiting on its
// origin to finalize pays for the lag.
func TestPollForFinalityTakesTheFurtherAheadL1View(t *testing.T) {
	ctx := context.Background()
	state, streamer := newTestStreamer(t, 42, common.Address{}, 1)

	// Sync status stuck at 11 while the chain has finalized 40.
	state.AdvanceFinalizedL1ByNBlocks(10)
	ahead := uint64(40)
	state.L1FinalizedTagHeight = &ahead

	streamer.pollForFinality(ctx)
	require.Equal(t, ahead, streamer.finalizedL1.Number,
		"the chain's own finalized tag is further ahead, so it should win")

	// The reported view wins when it is the further ahead of the two.
	behind := uint64(20)
	state.L1FinalizedTagHeight = &behind
	state.FinalizedL1 = createL1BlockRef(60)
	streamer.pollForFinality(ctx)
	require.Equal(t, uint64(60), streamer.finalizedL1.Number)

	// A failing L1 read is not fatal: the reported view stands.
	state.HeaderByNumberErr = errors.New("l1 unreachable")
	state.FinalizedL1 = createL1BlockRef(80)
	streamer.pollForFinality(ctx)
	require.Equal(t, uint64(80), streamer.finalizedL1.Number)
}

func TestPollForFinalityIgnoresRegressedFinalizedL1(t *testing.T) {
	ctx := context.Background()
	state, streamer := newTestStreamer(t, 42, common.Address{}, 1)

	state.AdvanceFinalizedL1ByNBlocks(10)
	streamer.pollForFinality(ctx)
	advanced := streamer.finalizedL1
	require.Equal(t, uint64(11), advanced.Number)

	// A sync source that falls behind must not drag finality backwards.
	state.FinalizedL1 = createL1BlockRef(5)
	streamer.pollForFinality(ctx)
	require.Equal(t, advanced, streamer.finalizedL1)
}

// TestPollForFinalityClampsAgainstL1Head pins the fix for celo-org/optimism#483: a
// finality reading above the L1 head is a bad response and must not latch the view.
func TestPollForFinalityClampsAgainstL1Head(t *testing.T) {
	ctx := context.Background()
	state, streamer := newTestStreamer(t, 42, common.Address{}, 1)

	head := uint64(100)
	state.L1HeadHeight = &head
	state.AdvanceFinalizedL1ByNBlocks(10) // honest sync-status view at 11
	state.FinalizedL2 = createL2BlockRef(5, state.FinalizedL1)

	// One poisoned finalized-tag reading, far above the head.
	poisoned := uint64(4_000_000)
	state.L1FinalizedTagHeight = &poisoned
	streamer.pollForFinality(ctx)
	require.Equal(t, uint64(11), streamer.finalizedL1.Number,
		"a reading above the head must be discarded, not adopted")

	// The next honest reading must be adopted and the poll must run to completion.
	honest := uint64(40)
	state.L1FinalizedTagHeight = &honest
	finalizedL2 := streamer.pollForFinality(ctx)
	require.Equal(t, honest, streamer.finalizedL1.Number)
	require.NotZero(t, finalizedL2,
		"the poll must reach the FinalizedL2 return instead of exiting at the regression guard")
}

// TestFastForwardToFallback covers the fallback position: the cursor jumps from the
// origin to the fallback only when origin < fallback <= HotShot head; otherwise it
// stays put, trading speed for safety.
func TestFastForwardToFallback(t *testing.T) {
	cases := []struct {
		name     string
		fallback uint64
		headErr  error
		want     uint64
	}{
		{"jumps to a valid fallback", 500, nil, 500},
		{"fallback above the head: stays at origin", 5000, nil, 0},
		{"head unavailable: stays at origin", 500, errors.New("query service down"), 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			state, streamer := newTestStreamer(t, 42, common.Address{}, 1) // cursor starts at 0
			state.LatestEspHeight = 998                                    // the HotShot head answers 1000
			state.FinalizedL2 = createL2BlockRef(20, createL1BlockRef(7))
			state.FinalizedStateFunc = func(*bind.CallOpts) (FinalizedState, error) {
				return FinalizedState{BlockHeight: tc.fallback}, nil
			}

			streamer.pollForFinality(context.Background())
			state.LatestHeightErr = tc.headErr
			streamer.fastForwardToFallback(context.Background())

			require.Equal(t, tc.want, streamer.hotShotPos)
		})
	}
}

func TestFallbackHotshotPosFromLightClient(t *testing.T) {
	ctx := context.Background()
	const originHotShotPos = uint64(0)

	state, streamer := newTestStreamer(t, 42, common.Address{}, 1)
	require.Equal(t, originHotShotPos, streamer.GetFallbackHotshotPos(),
		"before any poll the fallback is the streamer's HotShot origin")

	// Finality at L2 block 20, whose L1 origin is block 7; the light client reports
	// HotShot height 500 as of that L1 block.
	state.FinalizedL2 = createL2BlockRef(20, createL1BlockRef(7))
	var queriedAt uint64
	state.FinalizedStateFunc = func(opts *bind.CallOpts) (FinalizedState, error) {
		queriedAt = opts.BlockNumber.Uint64()
		return FinalizedState{BlockHeight: 500}, nil
	}

	streamer.pollForFinality(ctx)

	require.Equal(t, uint64(7), queriedAt, "the light client is queried at the finalized L2 block's L1 origin")
	require.Equal(t, uint64(500), streamer.GetFallbackHotshotPos())
}

// TestFallbackHotshotPosStartsAtStreamerOrigin covers the pre-poll value: until the
// light client has been read, the position to fall back to is where the streamer was
// told to start.
func TestFallbackHotshotPosStartsAtStreamerOrigin(t *testing.T) {
	const originHotShotPos = uint64(100)

	state := NewMockStreamerSource()
	streamer, err := NewStreamer(
		context.Background(), state, state, state, state, batchAuthenticatorAddr, 42,
		derivation.CreateEspressoBatchUnmarshaler(testRollupConfig),
		func(context.Context) (*eth.SyncStatus, error) { return state.SyncStatus(), nil },
		time.Second, time.Second, new(NoOpLogger), originHotShotPos, 1,
	)
	require.NoError(t, err)

	require.Equal(t, originHotShotPos, streamer.GetFallbackHotshotPos())
}

func TestFallbackHotshotPosKeptWhenLightClientFails(t *testing.T) {
	ctx := context.Background()
	state, streamer := newTestStreamer(t, 42, common.Address{}, 1)

	state.FinalizedL2 = createL2BlockRef(20, createL1BlockRef(7))
	state.FinalizedStateFunc = func(opts *bind.CallOpts) (FinalizedState, error) {
		return FinalizedState{BlockHeight: 500}, nil
	}
	streamer.pollForFinality(ctx)
	require.Equal(t, uint64(500), streamer.GetFallbackHotshotPos())

	// An unreachable light client is not fatal: the streamer keeps the position it had.
	state.FinalizedStateFunc = func(opts *bind.CallOpts) (FinalizedState, error) {
		return FinalizedState{}, errors.New("light client unreachable")
	}
	streamer.pollForFinality(ctx)
	require.Equal(t, uint64(500), streamer.GetFallbackHotshotPos())
}

// TestFallbackHotshotPosSkippedBeforeAnyFinalizedL2 covers the pre-finality window: with
// nothing finalized there is no L1 origin to pin a HotShot height to, so the light client
// is left alone.
func TestFallbackHotshotPosSkippedBeforeAnyFinalizedL2(t *testing.T) {
	ctx := context.Background()
	state, streamer := newTestStreamer(t, 42, common.Address{}, 1)

	state.FinalizedL2 = eth.L2BlockRef{}
	called := false
	state.FinalizedStateFunc = func(opts *bind.CallOpts) (FinalizedState, error) {
		called = true
		return FinalizedState{BlockHeight: 500}, nil
	}

	streamer.pollForFinality(ctx)
	require.False(t, called, "the light client must not be queried without a finalized L2 block")
	require.Zero(t, streamer.GetFallbackHotshotPos())
}

// -----------------------------------------------------------------------------
// Lifecycle
// -----------------------------------------------------------------------------

// newPollCountingStreamer returns a streamer plus a counter of finality polls observed
// through pollerFunc. The finality interval is shortened so ticks accrue quickly; the
// HotShot loop runs hot on its own and is counted by state.LatestHeightCalls.
func newPollCountingStreamer(t *testing.T) (*MockStreamerSource, *Streamer, *atomic.Int64) {
	t.Helper()

	state := NewMockStreamerSource()
	var polls atomic.Int64
	poller := func(context.Context) (*eth.SyncStatus, error) {
		polls.Add(1)
		return state.SyncStatus(), nil
	}

	streamer, err := NewStreamer(
		context.Background(), state, state, state, state, batchAuthenticatorAddr, 1,
		derivation.CreateEspressoBatchUnmarshaler(testRollupConfig), poller, time.Millisecond, time.Millisecond, new(NoOpLogger), 0, 1,
	)
	require.NoError(t, err)

	// Set before Start, so the loop goroutine reads it without a race.
	streamer.finalityInterval = time.Millisecond

	return state, streamer, &polls
}

func waitForPolls(t *testing.T, polls *atomic.Int64, want int64) {
	t.Helper()
	require.Eventually(t, func() bool { return polls.Load() >= want },
		10*time.Second, time.Millisecond, "poll loop never reached %d iterations", want)
}

func TestStreamerStartStop(t *testing.T) {
	state, streamer, polls := newPollCountingStreamer(t)

	require.NoError(t, streamer.Start(context.Background()))
	waitForPolls(t, polls, 3)
	require.Eventually(t, func() bool { return state.LatestHeightCalls.Load() > 0 },
		10*time.Second, time.Millisecond, "the hotshot loop never ran")
	streamer.Stop()

	// Stop must join both loops, not merely signal them, so neither count can move after.
	settledPolls, settledFetches := polls.Load(), state.LatestHeightCalls.Load()
	time.Sleep(50 * time.Millisecond)
	require.Equal(t, settledPolls, polls.Load(), "finality loop kept running after Stop returned")
	require.Equal(t, settledFetches, state.LatestHeightCalls.Load(), "hotshot loop kept running after Stop returned")
}

// TestStreamerPrimesFinalityBeforeStart covers the priming poll: Start establishes a
// finality view up front, so the HotShot loop's first fetch is not checked against a
// zero finalized L1.
func TestStreamerPrimesFinalityBeforeStart(t *testing.T) {
	state := NewMockStreamerSource()
	state.AdvanceFinalizedL1ByNBlocks(10)

	streamer, err := NewStreamer(
		context.Background(), state, state, state, state, batchAuthenticatorAddr, 1,
		derivation.CreateEspressoBatchUnmarshaler(testRollupConfig),
		func(context.Context) (*eth.SyncStatus, error) { return state.SyncStatus(), nil },
		time.Millisecond, time.Millisecond, new(NoOpLogger), 0, 1,
	)
	require.NoError(t, err)
	require.Zero(t, streamer.finalizedL1.Number, "finality is unknown until a poll happens")

	// Long enough that a ticker-driven first poll could not have fired yet.
	streamer.finalityInterval = time.Hour
	require.NoError(t, streamer.Start(context.Background()))
	t.Cleanup(streamer.Stop)

	require.Equal(t, uint64(11), streamer.finalizedL1.Number,
		"Start must poll finality once before returning")
}

func TestStreamerDoubleStartRejected(t *testing.T) {
	_, streamer, _ := newPollCountingStreamer(t)
	t.Cleanup(streamer.Stop)

	require.NoError(t, streamer.Start(context.Background()))
	require.ErrorIs(t, streamer.Start(context.Background()), ErrAlreadyStarted)
}

func TestStreamerStopIsIdempotent(t *testing.T) {
	_, streamer, polls := newPollCountingStreamer(t)

	// Before any Start: must be a no-op, not a panic or a block on a nil channel.
	streamer.Stop()

	require.NoError(t, streamer.Start(context.Background()))
	waitForPolls(t, polls, 1)
	streamer.Stop()
	streamer.Stop()
}

func TestStreamerRestartsAfterStop(t *testing.T) {
	_, streamer, polls := newPollCountingStreamer(t)

	require.NoError(t, streamer.Start(context.Background()))
	waitForPolls(t, polls, 1)
	streamer.Stop()
	stopped := polls.Load()

	require.NoError(t, streamer.Start(context.Background()), "Stop should leave the streamer restartable")
	t.Cleanup(streamer.Stop)
	waitForPolls(t, polls, stopped+3)
}

func TestStreamerStopsOnContextCancel(t *testing.T) {
	_, streamer, polls := newPollCountingStreamer(t)

	ctx, cancel := context.WithCancel(context.Background())
	require.NoError(t, streamer.Start(ctx))
	waitForPolls(t, polls, 3)

	// Cancelling the caller's context winds the loop down without a Stop call.
	cancel()
	require.Eventually(t, func() bool {
		before := polls.Load()
		time.Sleep(20 * time.Millisecond)
		return polls.Load() == before
	}, 10*time.Second, 20*time.Millisecond, "poll loop still running after context cancel")

	// Stop after the loop already exited must still return promptly.
	done := make(chan struct{})
	go func() {
		defer close(done)
		streamer.Stop()
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Stop blocked after the poll loop exited via context cancel")
	}
}
