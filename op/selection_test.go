package op

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"github.com/EspressoSystems/espresso-streamers/op/derivation"
	"github.com/ethereum-optimism/optimism/op-node/rollup"
	"github.com/ethereum-optimism/optimism/op-node/rollup/derive"
	"github.com/ethereum-optimism/optimism/op-service/eth"
	"github.com/ethereum-optimism/optimism/op-service/testutils"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/stretchr/testify/require"
)

type selectionTest struct {
	*MockStreamerSource
	streamer     *Streamer
	cfg          *rollup.Config
	parent       eth.L2BlockRef
	origin, next *types.Header
	reads        []uint64
}

func newSelectionTest(t *testing.T) *selectionTest {
	t.Helper()
	state, streamer := newTestStreamer(t, 42, common.Address{1}, 100)
	origin := &types.Header{Number: big.NewInt(30), Time: 100, BaseFee: big.NewInt(1)}
	next := &types.Header{Number: big.NewInt(31), Time: 106, ParentHash: origin.Hash(), BaseFee: big.NewInt(1)}
	f := &selectionTest{
		MockStreamerSource: state, streamer: streamer,
		cfg:    &rollup.Config{BlockTime: 2, L2ChainID: big.NewInt(42), SeqWindowSize: 10, MaxSequencerDrift: 10},
		origin: origin, next: next,
		parent: eth.L2BlockRef{Hash: common.Hash{1}, Number: 100, Time: 104, L1Origin: eth.BlockRefFromHeader(origin).ID()},
	}
	streamer.finalizedL1 = *eth.BlockRefFromHeader(origin)
	streamer.rollupL1Client = f
	return f
}

func (f *selectionTest) HeaderByNumber(_ context.Context, number *big.Int) (*types.Header, error) {
	f.reads = append(f.reads, number.Uint64())
	if f.HeaderByNumberErr != nil {
		return nil, f.HeaderByNumberErr
	}
	switch number.Uint64() {
	case 30:
		return f.origin, nil
	case 31:
		return f.next, nil
	default:
		return nil, errors.New("unexpected L1 lookup")
	}
}

func (f *selectionTest) batch(t *testing.T, origin *types.Header, id byte) *derivation.EspressoBatch {
	t.Helper()
	ts := f.parent.Time + f.cfg.BlockTime
	info, err := derive.L1InfoDeposit(f.cfg, params.MergedTestChainConfig, eth.SystemConfig{}, 0, eth.HeaderBlockInfo(origin), ts)
	require.NoError(t, err)
	b := chainedBatch(f.parent.Number+1, f.parent.Hash, f.TeeBatcherAddr, origin.Number.Uint64())
	b.BatchHeader.Extra = []byte{id}
	b.BatchHeader.Time, b.Batch.Timestamp = ts, ts
	b.Batch.EpochHash = origin.Hash()
	b.L1InfoDeposit = testutils.TxFromDeposit(info)
	b.L1Finalized = 29
	return b
}

func (f *selectionTest) pick(t *testing.T, candidates ...*derivation.EspressoBatch) *Child {
	t.Helper()
	child, err := f.streamer.selectChild(t.Context(), f.cfg, f.parent, candidates)
	require.NoError(t, err)
	return child
}

func TestSelectChildOrderAndRetry(t *testing.T) {
	f := newSelectionTest(t)
	first, second := f.batch(t, f.origin, 1), f.batch(t, f.origin, 2)
	require.Nil(t, f.pick(t))
	for range 2 {
		child := f.pick(t, first, second)
		require.NotNil(t, child)
		require.Equal(t, first.BatchHeader.Hash(), child.Ref.Hash)
		require.Equal(t, child.Block.Hash(), child.Ref.Hash)
		require.Equal(t, f.parent.L1Origin, child.Ref.L1Origin)
	}
	// Replaying well past the posting deadline cannot change the winner.
	f.streamer.finalizedL1 = createL1BlockRef(1000)
	require.Equal(t, first.BatchHeader.Hash(), f.pick(t, first, second).Ref.Hash)
	require.Equal(t, []uint64{30}, f.reads, "retries share the origin and do not fetch its successor")
}

func TestSelectChildSharesCachedOrigins(t *testing.T) {
	f := newSelectionTest(t)
	f.streamer.finalizedL1 = createL1BlockRef(100)
	f.cfg.MaxSequencerDrift = 300
	for i := range 100 {
		b := f.batch(t, f.origin, byte(i))
		require.Equal(t, BatchAccept, f.streamer.checkBatch(t.Context(), b))
		child := f.pick(t, b)
		require.NotNil(t, child)
		f.parent = child.Ref
	}
	require.Equal(t, []uint64{30}, f.reads, "arrival and selection share one lookup across 100 L2 blocks")
}

func TestFinalityPollWarmsOriginCache(t *testing.T) {
	state, streamer := newTestStreamer(t, 42, common.Address{1}, 100)
	streamer.pollForFinality(t.Context())
	state.HeaderByNumberErr = errors.New("unexpected second header lookup")
	ref, err := streamer.l1StateAt(t.Context(), state.FinalizedL1.Number)
	require.NoError(t, err)
	require.Equal(t, state.FinalizedL1, ref)
}

func TestSelectChildClearFailureBeforeWait(t *testing.T) {
	f := newSelectionTest(t)
	other := f.batch(t, f.next, 1)
	other.BatchHeader.ParentHash = common.Hash{2}
	other.Batch.ParentHash = other.BatchHeader.ParentHash
	other.L1Finalized = 31
	later := f.batch(t, f.origin, 2)
	later.BatchHeader.Number = big.NewInt(102)
	badTime := f.batch(t, f.next, 3)
	badTime.Batch.Timestamp++
	badTime.BatchHeader.Time++
	foreign := types.CopyHeader(f.origin)
	foreign.Extra = []byte{3}
	invalidOrigin := f.batch(t, foreign, 4)
	unauthorized := f.batch(t, f.next, 5)
	unauthorized.SignerAddress = common.Address{2}
	winner := f.batch(t, f.origin, 6)
	candidates := []*derivation.EspressoBatch{other, later, badTime, invalidOrigin, unauthorized, winner}

	require.Equal(t, winner.BatchHeader.Hash(), f.pick(t, candidates...).Ref.Hash)
	// A rejection for the old parent must not survive a change of parent.
	f.parent.Hash = other.Batch.ParentHash
	require.Nil(t, f.pick(t, candidates...))
	f.streamer.finalizedL1 = *eth.BlockRefFromHeader(f.next)
	require.Equal(t, other.BatchHeader.Hash(), f.pick(t, candidates...).Ref.Hash)
}

func TestSelectChildUsesHotShotFinalityForAuthorization(t *testing.T) {
	f := newSelectionTest(t)
	f.EspressoBatcherByBlock = func(height uint64) common.Address {
		if height >= 31 {
			return common.Address{2}
		}
		return f.TeeBatcherAddr
	}
	first, second := f.batch(t, f.origin, 1), f.batch(t, f.origin, 2)
	first.L1Finalized = 31
	first.SignerAddress = common.Address{2}
	require.Nil(t, f.pick(t, first, second))
	f.streamer.finalizedL1 = *eth.BlockRefFromHeader(f.next)
	require.Equal(t, first.BatchHeader.Hash(), f.pick(t, first, second).Ref.Hash)
}

func TestSelectChildWaitForNextOrigin(t *testing.T) {
	f := newSelectionTest(t)
	first, second := f.batch(t, f.next, 1), f.batch(t, f.origin, 2)
	require.Nil(t, f.pick(t, first, second))
	require.Equal(t, []uint64{30}, f.reads, "the unfinalized successor must not be fetched")
	f.streamer.finalizedL1 = *eth.BlockRefFromHeader(f.next)
	child := f.pick(t, first, second)
	require.NotNil(t, child)
	require.Equal(t, first.BatchHeader.Hash(), child.Ref.Hash)
	f.parent = child.Ref
	require.NotNil(t, f.pick(t, f.batch(t, f.next, 3)))
	require.Equal(t, []uint64{30, 31}, f.reads, "the successor is reused as the next parent origin")
}

func TestSelectChildInconsistentSuccessor(t *testing.T) {
	f := newSelectionTest(t)
	first, second := f.batch(t, f.next, 1), f.batch(t, f.origin, 2)
	f.streamer.finalizedL1 = createL1BlockRef(100)
	f.next.ParentHash = common.Hash{3}
	child, err := f.streamer.selectChild(t.Context(), f.cfg, f.parent, []*derivation.EspressoBatch{first, second})
	require.ErrorIs(t, err, ErrSourceUnavailable)
	require.Nil(t, child)
	f.next.ParentHash = f.origin.Hash()
	require.Equal(t, first.BatchHeader.Hash(), f.pick(t, first, second).Ref.Hash)
}

func TestSelectChildEmptyBatchPastDrift(t *testing.T) {
	for _, nextTime := range []uint64{112, 114} {
		f := newSelectionTest(t)
		f.parent.Time = 110 // Child at 112 exceeds the origin's drift limit of 110.
		f.next.Time = nextTime
		old, advanced := f.batch(t, f.origin, 1), f.batch(t, f.next, 2)
		require.Nil(t, f.pick(t, old, advanced), "the successor is not finalized")
		f.streamer.finalizedL1 = *eth.BlockRefFromHeader(f.next)
		want := old
		if nextTime == 112 {
			want = advanced // The child could already have adopted the new origin.
		}
		require.Equal(t, want.BatchHeader.Hash(), f.pick(t, old, advanced).Ref.Hash)
	}
}

func TestSelectChildAppliesOPUpgradeRules(t *testing.T) {
	f := newSelectionTest(t)
	first, empty := f.batch(t, f.origin, 1), f.batch(t, f.origin, 2)
	tx, err := types.NewTx(&types.LegacyTx{}).MarshalBinary()
	require.NoError(t, err)
	first.Batch.Transactions = []hexutil.Bytes{tx}
	require.Equal(t, first.BatchHeader.Hash(), f.pick(t, first, empty).Ref.Hash)
	activation := f.parent.Time + f.cfg.BlockTime
	f.cfg.JovianTime = &activation
	first.L1Finalized = 31 // A known fork violation wins over missing signer finality.
	require.Equal(t, empty.BatchHeader.Hash(), f.pick(t, first, empty).Ref.Hash)
}

func TestSelectChildErrors(t *testing.T) {
	f := newSelectionTest(t)
	b := f.batch(t, f.origin, 1)
	selectOne := func(ctx context.Context) error {
		child, err := f.streamer.selectChild(ctx, f.cfg, f.parent, []*derivation.EspressoBatch{b})
		require.Nil(t, child)
		return err
	}
	f.streamer.finalizedL1 = createL1BlockRef(100)
	f.HeaderByNumberErr = errors.New("temporary RPC failure")
	err := selectOne(t.Context())
	require.ErrorIs(t, err, ErrSourceUnavailable)
	require.ErrorIs(t, err, f.HeaderByNumberErr)
	f.HeaderByNumberErr = nil
	require.NotNil(t, f.pick(t, b))

	f.parent.L1Origin.Hash = common.Hash{4}
	require.ErrorIs(t, selectOne(t.Context()), ErrInconsistentInput)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, selectOne(ctx), context.Canceled)
}
