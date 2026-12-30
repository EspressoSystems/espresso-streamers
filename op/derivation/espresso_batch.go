package derivation

import (
	"bytes"
	"context"
	"fmt"

	espressoCommon "github.com/EspressoSystems/espresso-network/sdks/go/types"
	"github.com/ethereum-optimism/optimism/op-node/rollup"
	"github.com/ethereum-optimism/optimism/op-node/rollup/derive"
	opCrypto "github.com/ethereum-optimism/optimism/op-service/crypto"
	"github.com/ethereum-optimism/optimism/op-service/eth"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/rlp"
)

// A SingularBatch with block number attached to restore ordering
// when fetching from Espresso
type EspressoBatch struct {
	BatchHeader   *types.Header
	Batch         derive.SingularBatch
	L1InfoDeposit *types.Transaction
	SignerAddress common.Address
	// L1Finalized is the espresso network view of the finalized L1 block at
	// the time that it confirmed this batch. It is used solely to anchor the
	// active batcher lookup for this batch, so that batcher verification is
	// deterministic across all streamer instances. Previously the blocks' L1
	// origin was used, but this could be chosen by an attacker to be any
	// arbitrary block in the past, allowing compromised espresso batcher keys
	// to be re-used regardless of age.
	//
	// It is attached locally after decoding rather than carried in the payload,
	// hence excluded from the RLP encoding.
	L1Finalized uint64 `rlp:"-"`
}

func (b EspressoBatch) Number() uint64 {
	return b.BatchHeader.Number.Uint64()
}

func (b EspressoBatch) L1Origin() eth.BlockID {
	return b.Batch.Epoch()
}

func (b EspressoBatch) Hash() common.Hash {
	hash := crypto.Keccak256Hash(b.BatchHeader.Hash().Bytes(), b.L1InfoDeposit.Hash().Bytes())
	return hash
}

func (b *EspressoBatch) ToEspressoTransaction(ctx context.Context, namespace uint64, signer opCrypto.ChainSigner) (*espressoCommon.Transaction, error) {
	buf := new(bytes.Buffer)
	err := rlp.Encode(buf, *b)
	if err != nil {
		return nil, fmt.Errorf("failed to encode batch: %w", err)
	}

	batcherSignature, err := signer.Sign(ctx, crypto.Keccak256(buf.Bytes()))

	if err != nil {
		return nil, fmt.Errorf("failed to create batcher signature: %w", err)
	}

	payload := append(batcherSignature, buf.Bytes()...)

	return &espressoCommon.Transaction{Namespace: namespace, Payload: payload}, nil

}

func BlockToEspressoBatch(rollupCfg *rollup.Config, block *types.Block) (*EspressoBatch, error) {
	if len(block.Transactions()) == 0 {
		return nil, fmt.Errorf("block doesn't contain any transactions")
	}

	l1InfoDeposit := block.Transactions()[0]
	if !l1InfoDeposit.IsDepositTx() {
		return nil, fmt.Errorf("first transaction is not L1 info deposit")
	}

	batch, _, err := derive.BlockToSingularBatch(rollupCfg, block)
	if err != nil {
		return nil, err
	}

	return &EspressoBatch{
		BatchHeader:   block.Header(),
		Batch:         *batch,
		L1InfoDeposit: l1InfoDeposit,
	}, nil
}

// CreateEspressoBatchUnmarshaler validates each entry before the streamer stores
// it, using the chain's upgrade schedule to decode the L1-info deposit.
// A missing configuration returns a nil decoder so startup fails.
func CreateEspressoBatchUnmarshaler(rollupCfg *rollup.Config) func(data []byte, l1Finalized uint64) (*EspressoBatch, error) {
	if rollupCfg == nil {
		return nil
	}
	return func(data []byte, l1Finalized uint64) (*EspressoBatch, error) {
		batch, err := UnmarshalEspressoTransaction(data, l1Finalized)
		if err != nil {
			return nil, err
		}
		if err := batch.validateStructure(rollupCfg, nil); err != nil {
			return nil, err
		}
		return batch, nil
	}
}

// UnmarshalEspressoTransaction decodes the signed envelope and recovers its
// signer. Use CreateEspressoBatchUnmarshaler for chain-aware validation.
func UnmarshalEspressoTransaction(data []byte, l1Finalized uint64) (*EspressoBatch, error) {
	if len(data) < crypto.SignatureLength {
		return nil, fmt.Errorf("transaction data too short: %d bytes, need at least %d", len(data), crypto.SignatureLength)
	}
	signatureData, batchData := data[:crypto.SignatureLength], data[crypto.SignatureLength:]
	batchHash := crypto.Keccak256(batchData)

	signerKey, err := crypto.SigToPub(batchHash, signatureData)
	if err != nil {
		return nil, err
	}
	signer := crypto.PubkeyToAddress(*signerKey)

	var batch EspressoBatch
	if err := rlp.DecodeBytes(batchData, &batch); err != nil {
		return nil, err
	}
	batch.SignerAddress = signer

	// Anyone can post to the namespace, and consumers call Number() and Hash()
	// on the decoded batch before the signer is checked against the registered
	// batcher, so anything those methods assume must be validated here.
	if batch.BatchHeader == nil || batch.BatchHeader.Number == nil {
		return nil, fmt.Errorf("batch header is missing a block number")
	}
	if !batch.BatchHeader.Number.IsUint64() {
		return nil, fmt.Errorf("batch header number %s does not fit in uint64", batch.BatchHeader.Number)
	}
	if batch.L1InfoDeposit == nil {
		return nil, fmt.Errorf("batch is missing the L1 info deposit transaction")
	}
	batch.L1Finalized = l1Finalized

	return &batch, nil
}

// validateStructure checks the batch independently of its parent and L1 finality.
// At intake dst is nil, so each decoded transaction can be discarded immediately.
// ToBlock supplies one slot per sequencer transaction to keep the decoded body.
func (b *EspressoBatch) validateStructure(rollupCfg *rollup.Config, dst types.Transactions) error {
	if b.BatchHeader == nil {
		return fmt.Errorf("batch has no header")
	}
	if b.L1InfoDeposit == nil || !b.L1InfoDeposit.IsDepositTx() {
		return fmt.Errorf("first transaction is not an L1 info deposit")
	}
	if b.Batch.ParentHash != b.BatchHeader.ParentHash {
		return fmt.Errorf("batch parent hash %s does not match header parent hash %s", b.Batch.ParentHash, b.BatchHeader.ParentHash)
	}
	if b.Batch.Timestamp != b.BatchHeader.Time {
		return fmt.Errorf("batch timestamp %d does not match header timestamp %d", b.Batch.Timestamp, b.BatchHeader.Time)
	}
	l1Info, err := derive.L1BlockInfoFromBytes(rollupCfg, b.BatchHeader.Time, b.L1InfoDeposit.Data())
	if err != nil {
		return fmt.Errorf("could not parse the L1 info deposit: %w", err)
	}
	if uint64(b.Batch.EpochNum) != l1Info.Number || b.Batch.EpochHash != l1Info.BlockHash {
		return fmt.Errorf("batch epoch %d (%s) does not match L1 info deposit epoch %d (%s)",
			b.Batch.EpochNum, b.Batch.EpochHash, l1Info.Number, l1Info.BlockHash)
	}

	for i, opaqueTx := range b.Batch.Transactions {
		var tx types.Transaction
		if err := tx.UnmarshalBinary(opaqueTx); err != nil {
			return fmt.Errorf("could not decode tx %d: %w", i, err)
		}
		if tx.IsDepositTx() {
			return fmt.Errorf("unexpected embedded deposit at tx %d", i)
		}
		if dst != nil {
			dst[i] = &tx
		}
	}
	return nil
}

// ToBlock reconstructs the selected batch with its original header. It performs
// no I/O and must only fail for malformed data or a misconfigured rollup.
func (b *EspressoBatch) ToBlock(rollupCfg *rollup.Config) (*types.Block, error) {
	txs := make(types.Transactions, 1+len(b.Batch.Transactions))
	if err := b.validateStructure(rollupCfg, txs[1:]); err != nil {
		return nil, err
	}
	txs[0] = b.L1InfoDeposit
	return types.NewBlockWithHeader(b.BatchHeader).WithBody(types.Body{
		Transactions: txs,
	}), nil
}
