package op

import (
	"sync"

	"github.com/EspressoSystems/espresso-streamers/op/derivation"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/log"
)

// candidatePosition identifies an entry in this streamer's Espresso namespace.
// Re-fetching an entry preserves its position. Resubmitting it creates a new one.
type candidatePosition struct {
	hotShotHeight uint64
	txIndex       uint64
}

func (p candidatePosition) before(other candidatePosition) bool {
	if p.hotShotHeight != other.hotShotHeight {
		return p.hotShotHeight < other.hotShotHeight
	}
	return p.txIndex < other.txIndex
}

type storedBatch struct {
	batch    *derivation.EspressoBatch
	validity BatchValidity
}

// peekedBatch keeps the position and the exact batch being checked outside the lock.
type peekedBatch struct {
	position candidatePosition
	batch    *derivation.EspressoBatch
}

type batchStore struct {
	// Competing entries at an L2 height can claim the same block hash.
	batches map[uint64]map[candidatePosition]storedBatch

	mu           sync.RWMutex
	nextBatchPos uint64

	// tipHash is the block hash of the last batch handed to the consumer
	tipHash common.Hash
	// lastPeeked is the batch most recently returned by peek, remembered so advance
	// can promote exactly that batch to the tip rather than re-selecting it.
	lastPeeked peekedBatch

	// lastFinalizedL2 is the store's prune-and-reject watermark. It tracks the
	// finalized L2 height but never passes the cursor so it may lag actual
	// finality; lagging only keeps batches longer, it gates nothing.
	lastFinalizedL2 uint64
	log             log.Logger
}

func newBatchStore(nextBatchPos uint64, tipHash common.Hash, logger log.Logger) *batchStore {
	return &batchStore{
		batches:      make(map[uint64]map[candidatePosition]storedBatch),
		nextBatchPos: nextBatchPos,
		tipHash:      tipHash,
		log:          logger,
	}
}

func (s *batchStore) insert(pos candidatePosition, batch *derivation.EspressoBatch, validity BatchValidity) {
	num := batch.Number()
	parentHash := batch.BatchHeader.ParentHash

	// Every log below is emitted after unlocking, deliberately: this runs once per batch
	// off the HotShot loop, and peek takes the same write lock, so a log write held under
	// it would stall the derivation caller.
	s.mu.Lock()

	// Already finalized, no need to insert
	if num <= s.lastFinalizedL2 {
		s.mu.Unlock()
		return
	}

	candidates := s.batches[num]
	if candidates == nil {
		candidates = make(map[candidatePosition]storedBatch)
		s.batches[num] = candidates
	}
	// A repeated read must not overwrite the verdict already stored for this entry.
	if _, exists := candidates[pos]; exists {
		s.mu.Unlock()
		return
	}
	candidates[pos] = storedBatch{batch: batch, validity: validity}
	count := len(candidates)
	s.mu.Unlock()

	s.log.Info(
		"stored batch",
		"batchNr", num,
		"hotShotHeight", pos.hotShotHeight,
		"txIndex", pos.txIndex,
		"parentHash", parentHash,
		"validity", validity,
		"candidates", count,
	)
}

// peek remembers the earliest entry extending the tip for a later advance.
// When no entry matches, the batch is nil and the verdict is unused.
func (s *batchStore) peek() (peekedBatch, BatchValidity) {
	// As in insert, logs are emitted after unlocking so they do not hold off the inserts
	// coming from the HotShot loop.
	s.mu.Lock()

	s.lastPeeked = peekedBatch{}

	candidates := s.batches[s.nextBatchPos]
	if len(candidates) == 0 {
		s.mu.Unlock()
		return peekedBatch{}, BatchDrop
	}
	// Unreachable by construction, so fail closed rather than picking a fork by map
	// iteration order: serving an arbitrary fork is far worse than serving nothing.
	if s.tipHash == (common.Hash{}) {
		blockNr, count := s.nextBatchPos, len(candidates)
		s.mu.Unlock()
		s.log.Error(
			"tip hash unset, refusing to select a fork",
			"blockNr", blockNr,
			"candidates", count,
		)
		return peekedBatch{}, BatchDrop
	}
	// Earliest in Espresso order among the candidates extending the tip wins.
	var next peekedBatch
	var validity BatchValidity
	for pos, candidate := range candidates {
		if candidate.batch.BatchHeader.ParentHash != s.tipHash {
			continue
		}
		if next.batch == nil || pos.before(next.position) {
			next = peekedBatch{position: pos, batch: candidate.batch}
			validity = candidate.validity
		}
	}
	if next.batch == nil {
		blockNr, tip, count := s.nextBatchPos, s.tipHash, len(candidates)
		s.mu.Unlock()
		s.log.Info(
			"no fork matches tip",
			"blockNr", blockNr,
			"tip", tip,
			"candidates", count,
		)
		return peekedBatch{}, BatchDrop
	}
	s.lastPeeked = next
	s.mu.Unlock()
	return next, validity
}

// setValidity updates only the instance that was checked. The same position
// may have been removed and re-fetched while the check ran.
func (s *batchStore) setValidity(candidate peekedBatch, validity BatchValidity) {
	num := candidate.batch.Number()

	s.mu.Lock()
	defer s.mu.Unlock()

	if validity != BatchAccept && s.lastPeeked == candidate {
		s.lastPeeked = peekedBatch{}
	}

	candidates := s.batches[num]
	entry := candidates[candidate.position]
	if entry.batch != candidate.batch {
		return
	}
	entry.validity = validity
	candidates[candidate.position] = entry
}

// finalizedL2 returns the highest L2 block number known to be finalized. Batches at
// or below it have already been derived.
func (s *batchStore) finalizedL2() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastFinalizedL2
}

// tip returns the parent hash the next batch must declare, or the zero hash if no
// batch has been consumed yet.
func (s *batchStore) tip() common.Hash {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.tipHash
}

// remove evicts a single batch that has been decided invalid, so Peek does not
// re-check it on every call. The other candidates at this height are left in place -
// evicting the one Peek just picked is what lets it fall through to the next.
func (s *batchStore) remove(candidate peekedBatch) {
	num := candidate.batch.Number()

	s.mu.Lock()
	defer s.mu.Unlock()

	candidates := s.batches[num]
	if candidates[candidate.position].batch != candidate.batch {
		return
	}
	delete(candidates, candidate.position)
	if len(candidates) == 0 {
		delete(s.batches, num)
	}
	// Dropped, so it must never become the tip.
	if s.lastPeeked == candidate {
		s.lastPeeked = peekedBatch{}
	}
}

// advance records that the batch last returned by peek has been consumed: it
// becomes the tip, so the next peek looks for its child. Without a peeked batch it
// is a no-op: advancing only the position would wedge peek permanently (#485).
func (s *batchStore) advance() {
	s.mu.Lock()

	if s.lastPeeked.batch == nil {
		blockNr, tip := s.nextBatchPos, s.tipHash
		s.mu.Unlock()
		s.log.Warn(
			"advance without a peeked batch, refusing to move the position",
			"blockNr", blockNr,
			"tip", tip,
		)
		return
	}
	s.tipHash = s.lastPeeked.batch.BatchHeader.Hash()
	s.lastPeeked = peekedBatch{}
	s.nextBatchPos++
	s.mu.Unlock()
}

// setBatchPosition repositions the store onto the tip the caller knows to be
// canonical, dropping whatever it was tracking.
func (s *batchStore) setBatchPosition(nextBatchPos uint64, tipHash common.Hash) {
	s.mu.Lock()
	s.nextBatchPos = nextBatchPos
	s.tipHash = tipHash
	s.lastPeeked = peekedBatch{}
	// A re-anchor is the consumer asserting the canonical position; a watermark at or
	// above it is definitionally stale and would reject inserts the consumer now needs.
	watermarkWas, lowered := s.lastFinalizedL2, false
	if nextBatchPos > 0 && s.lastFinalizedL2 >= nextBatchPos {
		s.lastFinalizedL2 = nextBatchPos - 1
		lowered = true
	}
	s.mu.Unlock()

	if lowered {
		s.log.Info(
			"re-anchor moved the position below the watermark, lowering it",
			"nextBatchPos", nextBatchPos,
			"watermarkWas", watermarkWas,
			"watermarkNow", nextBatchPos-1,
		)
	}
}

func (s *batchStore) advanceOnFinalization(finalizedL2 uint64) {
	s.mu.Lock()
	// Never prune the cursor's slot or anything above it: peek only ever reads the
	// cursor's slot, so deleting it strands every held candidate for good.
	pruneUpTo := finalizedL2
	if s.nextBatchPos > 0 && pruneUpTo >= s.nextBatchPos {
		pruneUpTo = s.nextBatchPos - 1
	}
	if pruneUpTo <= s.lastFinalizedL2 {
		s.mu.Unlock()
		return
	}

	// Ranging over the heights held, not every number up to finalizedL2: the first call
	// after startup would otherwise iterate the whole chain under the write lock. The
	// same pass counts what survives, which is every batch the store still holds.
	remaining := 0
	for height, candidates := range s.batches {
		if height <= pruneUpTo {
			delete(s.batches, height)
			continue
		}
		remaining += len(candidates)
	}
	s.lastFinalizedL2 = pruneUpTo
	nextBatchPos := s.nextBatchPos
	s.mu.Unlock()

	s.log.Info(
		"pruned finalized slots",
		"finalizedL2", finalizedL2,
		"prunedUpTo", pruneUpTo,
		"nextBatchPos", nextBatchPos,
		"batches", remaining,
	)
}
