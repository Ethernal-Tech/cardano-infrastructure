package gouroboros

import (
	"fmt"
	"math/big"

	"github.com/Ethernal-Tech/cardano-infrastructure/indexer"
	"github.com/blinklabs-io/gouroboros/ledger"
	"github.com/blinklabs-io/gouroboros/ledger/common"
)

func createTx(blockHeader *indexer.BlockHeader, ledgerTx ledger.Transaction, indx uint32) (*indexer.Tx, error) {
	fee, err := bigIntToUint64(ledgerTx.Fee())
	if err != nil {
		return nil, fmt.Errorf("tx fee: %w", err)
	}

	tx := &indexer.Tx{
		Indx:      indx,
		Hash:      indexer.Hash(ledgerTx.Hash()),
		Fee:       fee,
		BlockSlot: blockHeader.Slot,
		BlockHash: blockHeader.Hash,
		Valid:     ledgerTx.IsValid(),
	}

	if metadata := ledgerTx.Metadata(); metadata != nil {
		tx.Metadata = metadata.Cbor()
	}

	if inputs := ledgerTx.Inputs(); len(inputs) > 0 {
		tx.Inputs = make([]*indexer.TxInputOutput, len(inputs))

		for j, inp := range inputs {
			// output field will be set later by indexer
			tx.Inputs[j] = &indexer.TxInputOutput{
				Input: indexer.TxInput{
					Hash:  indexer.Hash(inp.Id()),
					Index: inp.Index(),
				},
			}
		}
	}

	if outputs := ledgerTx.Outputs(); len(outputs) > 0 {
		tx.Outputs = make([]*indexer.TxOutput, len(outputs))
		for j, out := range outputs {
			tx.Outputs[j], err = createTxOutput(blockHeader.Slot, out)
			if err != nil {
				return nil, fmt.Errorf("tx output %d: %w", j, err)
			}
		}
	}

	return tx, nil
}

func createTxOutput(slot uint64, txOut common.TransactionOutput) (*indexer.TxOutput, error) {
	var tokens []indexer.TokenAmount

	if assets := txOut.Assets(); assets != nil {
		policies := assets.Policies()
		tokens = make([]indexer.TokenAmount, 0, len(policies))

		for _, policyIDRaw := range policies {
			policyID := policyIDRaw.String()

			for _, asset := range assets.Assets(policyIDRaw) {
				amount, err := bigIntToUint64(assets.Asset(policyIDRaw, asset))
				if err != nil {
					return nil, fmt.Errorf("asset %s.%x amount: %w", policyID, asset, err)
				}

				tokens = append(tokens, indexer.TokenAmount{
					PolicyID: policyID,
					Name:     string(asset),
					Amount:   amount,
				})
			}
		}
	}

	amount, err := bigIntToUint64(txOut.Amount())
	if err != nil {
		return nil, fmt.Errorf("output amount: %w", err)
	}

	var (
		datum     []byte
		datumHash indexer.Hash
	)

	if tmp := txOut.Datum(); tmp != nil {
		datum = tmp.Cbor()
	}

	if tmp := txOut.DatumHash(); tmp != nil {
		datumHash = indexer.Hash(tmp.Bytes())
	}

	return &indexer.TxOutput{
		Slot:      slot,
		Address:   ledgerAddressToString(txOut.Address()),
		Amount:    amount,
		Tokens:    tokens,
		Datum:     datum,
		DatumHash: datumHash,
	}, nil
}

// bigIntToUint64 converts a ledger amount to uint64. Cardano coin and output
// asset quantities are uint64 on the wire, so nil, negative or oversized
// values indicate malformed data and are rejected instead of truncated.
func bigIntToUint64(v *big.Int) (uint64, error) {
	if v == nil {
		return 0, fmt.Errorf("missing amount")
	}

	if !v.IsUint64() {
		return 0, fmt.Errorf("amount %s out of uint64 range", v)
	}

	return v.Uint64(), nil
}

// ledgerAddressToString translates string representation of address to our wallet representation
func ledgerAddressToString(addr ledger.Address) string {
	return addr.String()
}
