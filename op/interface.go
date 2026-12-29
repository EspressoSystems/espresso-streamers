package op

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	espressoCommon "github.com/EspressoSystems/espresso-network/sdks/go/types"
	"github.com/ethereum-optimism/optimism/op-node/rollup"
	"github.com/ethereum-optimism/optimism/op-service/eth"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/log"
)

// BlockStream is the [Part I Streamer API] for requesting the next eligible L2
// block. Consumers must coordinate acceptance with resets so results from
// cancelled requests or superseded sessions cannot change their state.
//
// Contexts apply only to individual calls. Before retrying Start or
// SetBatchPosition, re-read the node's local safe head and use its hash.
//
// [Part I Streamer API]: https://github.com/EspressoSystems/celo-integration-spec/blob/main/op-stack-integration/README.md#consumer-interface
type BlockStream interface {
	// Start verifies the local safe block and looks up its historical Espresso
	// checkpoint, then starts a session and polls in the background until Stop.
	// If initialization fails, retry Start. Calling Start while running
	// returns ErrAlreadyStarted, even if a reset is pending.
	Start(ctx context.Context, safeHash common.Hash) (Session, error)

	// SetBatchPosition resets the session without restarting polling. It
	// invalidates the old session before checking the safe block and looking
	// up its checkpoint, even if the hash is unchanged. On failure, retry
	// SetBatchPosition. Selection stays paused until the reset succeeds.
	SetBatchPosition(ctx context.Context, safeHash common.Hash) (Session, error)

	// NextChild returns the first eligible child in Espresso order, or
	// (nil, nil) immediately when none is ready. Rejections stay internal.
	// Retry with the same parent after a wait, a transient source failure or
	// failed acceptance, provided the session is still current.
	NextChild(ctx context.Context, sessionID uint64, parent eth.L2BlockRef) (*Child, error)

	// Stop ends the session and cancels polling and outstanding requests.
	// It is safe to call repeatedly. Call Start again to begin a new session.
	Stop()
}

// Session carries a fresh ID on every successful start or reset, even at
// the same anchor. Use Anchor as the first parent.
type Session struct {
	ID     uint64
	Anchor eth.L2BlockRef
}

// Child pairs the selected block with its L2 block reference.
// Use Ref as the next parent only after accepting the child.
type Child struct {
	Ref eth.L2BlockRef
	// Block preserves the original header, so Block.Hash() equals Ref.Hash.
	// Its body includes the L1-info deposit but omits user deposits, which
	// L1 derivation rebuilds. Do not recompute the header from this body.
	Block *types.Block
}

// Callers can use errors.Is to distinguish these errors from context cancellation.
var (
	// ErrNotStarted is returned by SetBatchPosition and NextChild before a
	// successful Start or after Stop.
	ErrNotStarted = errors.New("streamer not started")
	// ErrSourceUnavailable means required data could not be fetched.
	ErrSourceUnavailable = errors.New("streamer source unavailable")
	// ErrInconsistentInput means the safe block or parent failed a consistency
	// check. Refresh the inputs and reconcile the safe head before retrying.
	ErrInconsistentInput = errors.New("inconsistent streamer input")
	// ErrStaleSession means the request belongs to an invalidated session,
	// including while a reset is pending.
	ErrStaleSession = errors.New("stale streamer session")
)

// Config supplies the chain rules and polling settings for BlockStream.
type Config struct {
	Rollup                    *rollup.Config // L2ChainID also selects the Espresso namespace.
	BatchAuthenticatorAddress common.Address
	RetryInterval             time.Duration
	IdlePollInterval          time.Duration
}

// Dependencies groups one consumer's inputs. L2 and L2Payloads must refer
// to the same L2 chain. Only recovery needs the full payload by hash.
type Dependencies struct {
	Espresso    EspressoClient
	L1          L1Client
	L2          L2Client
	L2Payloads  L2PayloadSource
	LightClient LightClientCallerInterface
	SyncStatus  func(context.Context) (*eth.SyncStatus, error)
	Logger      log.Logger
}

// BatchValidity is the verdict checkBatch reaches about a batch.
type BatchValidity uint8

const (
	// BatchDrop indicates that the batch is invalid and will stay invalid, absent a reorg
	BatchDrop BatchValidity = iota
	// BatchAccept indicates that the batch is valid and should be processed
	BatchAccept
	// BatchUndecided indicates we are lacking L1 information until we can proceed batch filtering
	BatchUndecided
	// BatchPast indicates that the batch is at or below the finalized L2 head, so it has
	// already been derived and there is nothing left to do with it.
	BatchPast
)

func (v BatchValidity) String() string {
	switch v {
	case BatchDrop:
		return "drop"
	case BatchAccept:
		return "accept"
	case BatchUndecided:
		return "undecided"
	case BatchPast:
		return "past"
	default:
		return fmt.Sprintf("unknown(%d)", uint8(v))
	}
}

// DroppingBatchLogPrefix is the log message prefix used when dropping a batch.
//
// NOTE: It is referenced by the DroppingBatch constant in logmodule/log_keys.go of the
// optimism-espresso-integration repo for log investigation. Any change here must be reflected
// there too.
const DroppingBatchLogPrefix = "Dropping batch"

// HOTSHOT_BLOCK_FETCH_LIMIT is the maximum number of blocks to attempt to
// load from Espresso in a single process using fetch API.
// This helps to limit our block polling to a limited number of blocks within
// a single batched attempt.
const HOTSHOT_BLOCK_FETCH_LIMIT = 100

// Espresso light client bindings don't have an explicit name for this struct,
// so we define it here to avoid spelling it out every time
type FinalizedState = struct {
	ViewNum       uint64
	BlockHeight   uint64
	BlockCommRoot *big.Int
}

// LightClientCallerInterface is an interface that documents the methods we utilize
// for the espresso light client
//
// We define this here locally in order to effectively document the methods
// we utilize.  This approach allows us to avoid importing the entire package
// and allows us to easily swap implementations for testing.
type LightClientCallerInterface interface {
	FinalizedState(opts *bind.CallOpts) (FinalizedState, error)
}

// EspressoClient is an interface that documents the methods we utilize for
// the espressoClient.Client.
//
// As a result we are able to easily swap implementations for testing, or
// for modification / wrapping.
type EspressoClient interface {
	FetchLatestBlockHeight(ctx context.Context) (uint64, error)
	FetchNamespaceTransactionsInRange(ctx context.Context, fromHeight uint64, toHeight uint64, namespace uint64) ([]espressoCommon.NamespaceTransactionsRangeData, error)
	FetchHeadersByRange(ctx context.Context, fromHeight uint64, toHeight uint64) ([]espressoCommon.HeaderImpl, error)
}

// L1Client is an interface that documents the methods we utilize for
// the L1 client.
type L1Client interface {
	HeaderHashByNumber(ctx context.Context, number *big.Int) (common.Hash, error)
	HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error)
	bind.ContractCaller
}

// L2Client provides the height-based lookups used by the streamer.
type L2Client interface {
	HeaderHashByNumber(ctx context.Context, number *big.Int) (common.Hash, error)
}

// L2PayloadSource fetches the block identified by the supplied hash,
// even if the local safe head has since changed.
type L2PayloadSource interface {
	PayloadByHash(ctx context.Context, hash common.Hash) (*eth.ExecutionPayloadEnvelope, error)
}

// RecoveryPoint pairs the checked L2 parent with the first HotShot height
// to scan, inclusive. Both values come from the same recovery attempt.
type RecoveryPoint struct {
	Anchor       eth.L2BlockRef
	HotShotStart uint64
}

// RecoveryResolver checks the supplied local safe block and finds the first
// HotShot height to scan at startup or on reset.
type RecoveryResolver interface {
	// Resolve verifies the header hash and transaction root before reading the
	// Espresso Light Client checkpoint at the block's L1 origin. It returns
	// ErrSourceUnavailable for missing data or ErrInconsistentInput for
	// conflicting inputs. The caller starts a new session only on success.
	Resolve(ctx context.Context, safeHash common.Hash) (RecoveryPoint, error)
}

// Subset of L1 state we're interested in for a particular L1 origin block:
// the block hash, used to validate a batch's declared L1 origin.
type l1State struct {
	// Block hash
	hash common.Hash
}
