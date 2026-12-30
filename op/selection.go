package op

import (
	"context"
	"fmt"
	"math"

	"github.com/EspressoSystems/espresso-streamers/op/derivation"
	"github.com/ethereum-optimism/optimism/op-node/rollup"
	"github.com/ethereum-optimism/optimism/op-node/rollup/derive"
	"github.com/ethereum-optimism/optimism/op-service/eth"
	oplog "github.com/ethereum-optimism/optimism/op-service/log"
	"github.com/ethereum/go-ethereum/common"
)

// selectChild evaluates a complete, Espresso-ordered set of structurally valid candidates.
// It never advances a cursor or persists a decision about this parent.
func (s *Streamer) selectChild(ctx context.Context, cfg *rollup.Config, parent eth.L2BlockRef, candidates []*derivation.EspressoBatch) (*Child, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if parent.Hash == (common.Hash{}) || parent.Number == math.MaxUint64 || parent.Time > math.MaxUint64-cfg.BlockTime {
		return nil, fmt.Errorf("%w: invalid L2 parent %s", ErrInconsistentInput, parent)
	}
	if len(candidates) == 0 {
		return nil, nil
	}

	s.mu.RLock()
	finalized := s.finalizedL1
	s.mu.RUnlock()
	if finalized == (eth.L1BlockRef{}) || parent.L1Origin.Number > finalized.Number {
		return nil, nil
	}
	origin, err := s.l1StateAt(ctx, parent.L1Origin.Number)
	if err != nil {
		return nil, err
	}
	if origin.Hash != parent.L1Origin.Hash {
		return nil, fmt.Errorf("%w: parent origin %s disagrees with finalized L1 %s", ErrInconsistentInput, parent.L1Origin, origin)
	}

	logger := oplog.NewLogger(s.logger.Handler())
	blocks := []eth.L1BlockRef{origin}
	check := func(batch *derive.SingularBatch) derive.BatchValidity {
		// The candidate's origin is the inclusion context even when OP needs
		// the next header to decide an empty batch on the old origin.
		index := uint64(batch.EpochNum) - origin.Number
		if index >= uint64(len(blocks)) {
			return derive.BatchUndecided
		}
		input := derive.BatchWithL1InclusionBlock{Batch: batch, L1InclusionBlock: blocks[index]}
		return derive.CheckBatch(ctx, cfg, logger, blocks, parent, &input, nil)
	}

	for _, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// A clear failure must not block a later candidate on missing L1 data.
		if candidate.Number() != parent.Number+1 || candidate.Batch.ParentHash != parent.Hash ||
			candidate.Batch.Timestamp != parent.Time+cfg.BlockTime {
			continue
		}
		epoch := candidate.L1Origin()
		if epoch.Number < origin.Number || epoch.Number-origin.Number > 1 ||
			(epoch.Number == origin.Number && epoch.Hash != origin.Hash) {
			continue
		}

		auth, err := s.checkAuthorization(ctx, candidate, finalized)
		if err != nil {
			return nil, err
		}
		if auth == BatchDrop {
			continue
		}

		verdict := check(&candidate.Batch)
		if verdict == derive.BatchUndecided && len(blocks) == 1 {
			if origin.Number == finalized.Number {
				return nil, nil
			}
			next, err := s.l1StateAt(ctx, origin.Number+1)
			if err != nil {
				return nil, err
			}
			if next.ParentHash != origin.Hash {
				// Re-fetch both sides on retry: either response could be stale.
				s.finalizedL1StateCache.Remove(origin.Number)
				s.finalizedL1StateCache.Remove(next.Number)
				return nil, fmt.Errorf("%w: L1 block %s does not extend %s", ErrSourceUnavailable, next, origin)
			}
			blocks = append(blocks, next)
			verdict = check(&candidate.Batch)
		}
		switch verdict {
		case derive.BatchDrop, derive.BatchPast, derive.BatchFuture:
			continue
		case derive.BatchAccept:
			if auth != BatchAccept {
				return nil, nil
			}
			block, err := candidate.ToBlock(cfg)
			if err != nil {
				continue
			}
			ref, err := derive.L2BlockToBlockRef(cfg, block)
			if err != nil {
				continue
			}
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return &Child{Ref: ref, Block: block}, nil
		default:
			// An undecided earlier entry keeps its place.
			return nil, nil
		}
	}
	return nil, ctx.Err()
}
