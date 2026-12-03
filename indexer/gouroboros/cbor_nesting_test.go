package gouroboros

import (
	"bytes"
	"math"
	"math/big"
	"testing"

	"github.com/blinklabs-io/gouroboros/protocol/blockfetch"
	"github.com/fxamacker/cbor/v2"
	"github.com/stretchr/testify/require"
)

// The Cardano ledger puts no depth limit on metadata or Plutus data, so a value
// is bounded only by max_tx_size (16384 bytes, one byte per level at least).
// gouroboros used to cap every decode at 256 levels, which made one such
// transaction fail its whole block and halted block-fetch on it for good.
// These depths cover the old 256 cap, the 1024 cap gouroboros applies to
// peer message envelopes, and the deepest value a max-size tx can hold.
var nestingDepths = []int{300, 5_000, 16_000}

// deeplyNestedArray returns a CBOR array nested depth levels deep: [[[...[0]...]]].
func deeplyNestedArray(depth int) []byte {
	return append(bytes.Repeat([]byte{0x81}, depth), 0x00)
}

// conwayTxWithMetadata builds a minimal Conway transaction whose auxiliary data
// holds metadatum label 1 with the given raw CBOR value.
func conwayTxWithMetadata(t *testing.T, metadatum []byte) []byte {
	t.Helper()

	addr := append([]byte{0x61}, bytes.Repeat([]byte{0x01}, 28)...) // enterprise address, testnet
	body := map[uint64]any{
		0: cbor.Tag{Number: 258, Content: []any{[]any{bytes.Repeat([]byte{0x02}, 32), uint64(0)}}},
		1: []any{[]any{addr, uint64(1_000_000)}},
		2: uint64(170_000),
	}
	auxData := map[uint64]cbor.RawMessage{1: metadatum}

	raw, err := cbor.Marshal([]any{body, map[uint64]any{}, true, auxData})
	require.NoError(t, err)

	return raw
}

func TestParseTxInfo_DeeplyNestedMetadata(t *testing.T) {
	t.Parallel()

	for _, depth := range nestingDepths {
		metadatum := deeplyNestedArray(depth)

		txInfo, err := ParseTxInfo(conwayTxWithMetadata(t, metadatum), true)
		require.NoError(t, err, "depth %d", depth)

		// the indexer stores the raw metadata map, which must be passed through untouched
		expectedMetadata, err := cbor.Marshal(map[uint64]cbor.RawMessage{1: metadatum})
		require.NoError(t, err)
		require.Equal(t, expectedMetadata, txInfo.MetaData, "depth %d", depth)
		require.Equal(t, uint64(170_000), txInfo.Fee)
		require.Len(t, txInfo.Outputs, 1)
		require.Equal(t, uint64(1_000_000), txInfo.Outputs[0].Amount)
	}
}

// Block-fetch decodes MsgBlock under the stricter peer-message nesting cap.
// That is safe only because the block travels as an opaque byte string, so the
// cap must not reach into it.
func TestBlockFetchMsgBlock_DeeplyNestedWrappedBlock(t *testing.T) {
	t.Parallel()

	for _, depth := range nestingDepths {
		block := deeplyNestedArray(depth)

		// MsgBlock on the wire: [4, #6.24(bytes .cbor block)]
		msgRaw, err := cbor.Marshal([]any{
			uint64(blockfetch.MessageTypeBlock), cbor.Tag{Number: 24, Content: block},
		})
		require.NoError(t, err)

		msg, err := blockfetch.NewMsgFromCbor(blockfetch.MessageTypeBlock, msgRaw)
		require.NoError(t, err, "depth %d", depth)

		msgBlock, ok := msg.(*blockfetch.MsgBlock)
		require.True(t, ok)
		require.Equal(t, block, msgBlock.WrappedBlock, "depth %d", depth)
	}
}

func TestBigIntToUint64(t *testing.T) {
	t.Parallel()

	v, err := bigIntToUint64(new(big.Int).SetUint64(math.MaxUint64))
	require.NoError(t, err)
	require.Equal(t, uint64(math.MaxUint64), v)

	v, err = bigIntToUint64(big.NewInt(0))
	require.NoError(t, err)
	require.Equal(t, uint64(0), v)

	_, err = bigIntToUint64(nil)
	require.Error(t, err)

	_, err = bigIntToUint64(big.NewInt(-1))
	require.Error(t, err)

	_, err = bigIntToUint64(new(big.Int).Lsh(big.NewInt(1), 64))
	require.Error(t, err)
}
