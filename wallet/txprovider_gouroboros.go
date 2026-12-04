package wallet

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"time"

	gouroboros "github.com/blinklabs-io/gouroboros"
	gcbor "github.com/blinklabs-io/gouroboros/cbor"
	"github.com/blinklabs-io/gouroboros/ledger"
	lcommon "github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/protocol/localstatequery"
	"github.com/blinklabs-io/gouroboros/protocol/localtxsubmission"
	"github.com/fxamacker/cbor/v2"
	"github.com/hashicorp/go-hclog"
)

const connectionCloseTimeout = 30 * time.Second

type txProviderGoUroBorosConfig struct {
	networkMagic    uint32
	socketPath      string
	keepAlive       bool
	txSubmitTimeout time.Duration
	acquireTimeout  time.Duration
	logger          hclog.Logger
}

type TxProviderGoUroBorosOption func(*txProviderGoUroBorosConfig)

func WithTxProviderGoUroBorosKeepAlive(keepAlive bool) TxProviderGoUroBorosOption {
	return func(c *txProviderGoUroBorosConfig) {
		c.keepAlive = keepAlive
	}
}

func WithTxProviderGoUroBorosTxSubmitTimeout(txSubmitTimeout time.Duration) TxProviderGoUroBorosOption {
	return func(c *txProviderGoUroBorosConfig) {
		c.txSubmitTimeout = txSubmitTimeout
	}
}

func WithTxProviderGoUroBorosAcquireTimeout(acquireTimeout time.Duration) TxProviderGoUroBorosOption {
	return func(c *txProviderGoUroBorosConfig) {
		c.acquireTimeout = acquireTimeout
	}
}

func WithTxProviderGoUroBorosLogger(logger hclog.Logger) TxProviderGoUroBorosOption {
	return func(c *txProviderGoUroBorosConfig) {
		c.logger = logger
	}
}

type TxProviderGoUroBoros struct {
	config txProviderGoUroBorosConfig

	connection *gouroboros.Connection
	closeCh    chan struct{}
	errChan    chan error
	lock       sync.Mutex

	lastAcquiredTime time.Time
}

var _ ITxProvider = (*TxProviderGoUroBoros)(nil)

func NewTxProviderGoUroBoros(
	networkMagic uint32, socketPath string, options ...TxProviderGoUroBorosOption,
) *TxProviderGoUroBoros {
	config := txProviderGoUroBorosConfig{
		networkMagic:    networkMagic,
		socketPath:      socketPath,
		keepAlive:       true,
		txSubmitTimeout: 5 * time.Second,
		acquireTimeout:  2 * time.Second,
		logger:          hclog.NewNullLogger(),
	}

	for _, op := range options {
		op(&config)
	}

	txProvider := &TxProviderGoUroBoros{
		closeCh: make(chan struct{}),
		config:  config,
	}

	go txProvider.loop()

	return txProvider
}

func (b *TxProviderGoUroBoros) Dispose() {
	close(b.closeCh)

	b.lock.Lock()
	defer b.lock.Unlock()

	if b.connection != nil {
		ctx, cancel := context.WithTimeout(context.Background(), connectionCloseTimeout)
		defer cancel()

		if err := b.connection.Close(ctx); err != nil {
			b.config.logger.Warn("Error while closing connection", "err", err)
		}
	}
}

func (b *TxProviderGoUroBoros) GetProtocolParameters(ctx context.Context) ([]byte, error) {
	conn, err := b.getConnection()
	if err != nil {
		return nil, err
	}

	if err := b.acquire(); err != nil {
		return nil, err
	}

	protParams, err := conn.LocalStateQuery().Client.GetCurrentProtocolParams()
	if err != nil {
		return nil, err
	}

	return convertUroBorosProtocolParameters(protParams)
}

func (b *TxProviderGoUroBoros) GetUtxos(ctx context.Context, addr string) ([]Utxo, error) {
	conn, err := b.getConnection()
	if err != nil {
		return nil, err
	}

	if err := b.acquire(); err != nil {
		return nil, err
	}

	address, err := getLedgerAddress(addr)
	if err != nil {
		return nil, err
	}

	result, err := conn.LocalStateQuery().Client.GetUTxOByAddress([]ledger.Address{address})
	if err != nil {
		return nil, err
	}

	res := make([]Utxo, 0, len(result.Results))

	for key, val := range result.Results {
		var tokens []TokenAmount

		if assets := val.Assets(); assets != nil {
			policies := assets.Policies()
			tokens = make([]TokenAmount, 0, len(policies))

			for _, policyIDRaw := range policies {
				policyID := policyIDRaw.String()

				for _, asset := range assets.Assets(policyIDRaw) {
					amount, err := bigIntToUint64(assets.Asset(policyIDRaw, asset))
					if err != nil {
						return nil, fmt.Errorf("utxo %s#%d asset %s.%x: %w", key.Hash, key.Idx, policyID, asset, err)
					}

					tokens = append(tokens, TokenAmount{
						Token:  NewToken(policyID, string(asset)),
						Amount: amount,
					})
				}
			}
		}

		amount, err := bigIntToUint64(val.Amount())
		if err != nil {
			return nil, fmt.Errorf("utxo %s#%d amount: %w", key.Hash, key.Idx, err)
		}

		res = append(res, Utxo{
			Hash:   key.Hash.String(),
			Index:  uint32(key.Idx),
			Amount: amount,
			Tokens: tokens,
		})
	}

	return res, nil
}

func (b *TxProviderGoUroBoros) GetTip(ctx context.Context) (QueryTipData, error) {
	conn, err := b.getConnection()
	if err != nil {
		return QueryTipData{}, err
	}

	if err := b.acquire(); err != nil {
		return QueryTipData{}, err
	}

	blockNum, err := conn.LocalStateQuery().Client.GetChainBlockNo()
	if err != nil {
		return QueryTipData{}, err
	}

	chainPoint, err := conn.LocalStateQuery().Client.GetChainPoint()
	if err != nil {
		return QueryTipData{}, err
	}

	epochNo, err := conn.LocalStateQuery().Client.GetEpochNo()
	if err != nil {
		return QueryTipData{}, err
	}

	return QueryTipData{
		Slot:  chainPoint.Slot,
		Hash:  hex.EncodeToString(chainPoint.Hash),
		Block: uint64(blockNum),
		Epoch: uint64(epochNo),
	}, nil
}

func (b *TxProviderGoUroBoros) SubmitTx(ctx context.Context, txSigned []byte) error {
	txType, err := ledger.DetermineTransactionType(txSigned)
	if err != nil {
		return fmt.Errorf("could not parse transaction to determine type: %w", err)
	}

	conn, err := b.getConnection()
	if err != nil {
		return err
	}

	return conn.LocalTxSubmission().Client.SubmitTx(uint16(txType), txSigned) //nolint:gosec
}

func (b *TxProviderGoUroBoros) EvaluateTx(ctx context.Context, rawTx []byte) (QueryEvaluateTxData, error) {
	panic("unimplemented") //nolint:gocritic
}

func (b *TxProviderGoUroBoros) GetStakePools(ctx context.Context) ([]string, error) {
	panic("unimplemented") //nolint:gocritic
}

func (b *TxProviderGoUroBoros) GetStakeAddressInfo(
	ctx context.Context,
	stakeAddress string,
) (QueryStakeAddressInfo, error) {
	panic("unimplemented") //nolint:gocritic
}

func (b *TxProviderGoUroBoros) GetTxByHash(ctx context.Context, hash string) (map[string]interface{}, error) {
	panic("not implemented") //nolint:gocritic
}

func (b *TxProviderGoUroBoros) getConnection() (*gouroboros.Connection, error) {
	b.lock.Lock()
	defer b.lock.Unlock()

	if b.connection == nil {
		b.config.logger.Debug("new connection created")

		b.errChan = make(chan error) // create new channel because old one is closed

		conn, err := createGoUroBorosConnection(
			b.config.networkMagic, b.config.socketPath,
			b.config.keepAlive, b.config.txSubmitTimeout, b.errChan)
		if err != nil {
			return nil, fmt.Errorf("failed to retrieve connection: %w", err)
		}

		b.connection = conn
	}

	return b.connection, nil
}

func (b *TxProviderGoUroBoros) acquire() error {
	b.lock.Lock()
	currentTime := time.Now().UTC()
	isTimeOut := b.config.acquireTimeout == 0 || currentTime.Sub(b.lastAcquiredTime) > b.config.acquireTimeout

	if isTimeOut {
		b.lastAcquiredTime = currentTime
	}

	b.lock.Unlock()

	if isTimeOut {
		b.config.logger.Debug("new point acquired")

		return b.connection.LocalStateQuery().Client.Acquire(nil)
	}

	return nil
}

func (b *TxProviderGoUroBoros) loop() {
	for {
		select {
		case <-b.closeCh:
			return // close routine
		case <-b.errChan:
			b.lock.Lock()
			b.connection = nil
			b.lock.Unlock()
		}
	}
}

func createGoUroBorosConnection(
	networkMagic uint32, socketPath string, keepAlive bool, txSubmitTimeout time.Duration, errChan chan error,
) (*gouroboros.Connection, error) {
	connection, err := gouroboros.NewConnection(
		gouroboros.WithNetworkMagic(networkMagic),
		gouroboros.WithNodeToNode(false),
		gouroboros.WithKeepAlive(keepAlive),
		gouroboros.WithErrorChan(errChan),
		gouroboros.WithLocalTxSubmissionConfig(
			localtxsubmission.NewConfig(
				localtxsubmission.WithTimeout(txSubmitTimeout),
			)),
	)
	if err != nil {
		return nil, err
	}

	// dial node -> connect to node
	if err := connection.Dial("unix", socketPath); err != nil {
		return nil, err
	}

	return connection, nil
}

func getLedgerAddress(raw string) (addr ledger.Address, err error) {
	addrBase, err := NewCardanoAddressFromString(raw)
	if err != nil {
		return addr, err
	}

	cborBytes, err := cbor.Marshal(addrBase.GetBytes())
	if err != nil {
		return addr, err
	}

	err = addr.UnmarshalCBOR(cborBytes)

	return addr, err
}

func convertUroBorosProtocolParameters(ps localstatequery.CurrentProtocolParamsResult) ([]byte, error) {
	toFloat64 := func(t gcbor.Rat) float64 {
		v, _ := t.Float64()

		return v
	}

	switch gupp := ps.(type) {
	case ledger.ConwayProtocolParameters:
		priceMem, _ := gupp.ExecutionCosts.MemPrice.Float64()
		priceSteps, _ := gupp.ExecutionCosts.StepPrice.Float64()
		a0, _ := gupp.A0.Float64()
		rho, _ := gupp.Rho.Float64()
		tau, _ := gupp.Tau.Float64()
		minCommitteeSize := uint64(gupp.MinCommitteeSize)
		minFeeRefScriptCostPerByte, _ := gupp.MinFeeRefScriptCostPerByte.Float64()

		pp := ProtocolParameters{
			ProtocolVersion: NewProtocolParametersVersion(
				uint64(gupp.ProtocolVersion.Major), uint64(gupp.ProtocolVersion.Minor)),
			MaxBlockHeaderSize:     uint64(gupp.MaxBlockHeaderSize),
			MaxBlockBodySize:       uint64(gupp.MaxBlockBodySize),
			MaxTxSize:              uint64(gupp.MaxTxSize),
			TxFeeFixed:             uint64(gupp.MinFeeB),
			TxFeePerByte:           uint64(gupp.MinFeeA),
			StakeAddressDeposit:    uint64(gupp.KeyDeposit),
			StakePoolDeposit:       uint64(gupp.PoolDeposit),
			MinPoolCost:            gupp.MinPoolCost,
			PoolRetireMaxEpoch:     uint64(gupp.MaxEpoch),
			StakePoolTargetNum:     uint64(gupp.NOpt),
			PoolPledgeInfluence:    a0,
			MonetaryExpansion:      rho,
			TreasuryCut:            tau,
			CollateralPercentage:   uint64(gupp.CollateralPercentage),
			ExecutionUnitPrices:    NewProtocolParametersPriceMemorySteps(priceMem, priceSteps),
			UtxoCostPerByte:        gupp.AdaPerUtxoByte,
			MaxTxExecutionUnits:    newMemoryStepsFromExUnits(gupp.MaxTxExUnits),
			MaxBlockExecutionUnits: newMemoryStepsFromExUnits(gupp.MaxBlockExUnits),
			MaxCollateralInputs:    uint64(gupp.MaxCollateralInputs),
			MaxValueSize:           uint64(gupp.MaxValueSize),
			CostModels:             map[string][]int64{},
			PoolVotingThresholds: &PoolVotingThresholds{
				CommitteeNoConfidence: toFloat64(gupp.PoolVotingThresholds.CommitteeNoConfidence),
				CommitteeNormal:       toFloat64(gupp.PoolVotingThresholds.CommitteeNormal),
				HardForkInitiation:    toFloat64(gupp.PoolVotingThresholds.HardForkInitiation),
				MotionNoConfidence:    toFloat64(gupp.PoolVotingThresholds.MotionNoConfidence),
				PPSecurityGroup:       toFloat64(gupp.PoolVotingThresholds.PpSecurityGroup),
			},
			DRepVotingThresholds: &VotingThresholds{
				CommitteeNoConfidence: toFloat64(gupp.DRepVotingThresholds.CommitteeNoConfidence),
				CommitteeNormal:       toFloat64(gupp.DRepVotingThresholds.CommitteeNormal),
				HardForkInitiation:    toFloat64(gupp.DRepVotingThresholds.HardForkInitiation),
				MotionNoConfidence:    toFloat64(gupp.DRepVotingThresholds.MotionNoConfidence),
				PPEconomicGroup:       toFloat64(gupp.DRepVotingThresholds.PpEconomicGroup),
				PPGovGroup:            toFloat64(gupp.DRepVotingThresholds.PpGovGroup),
				PPNetworkGroup:        toFloat64(gupp.DRepVotingThresholds.PpNetworkGroup),
				PPTechnicalGroup:      toFloat64(gupp.DRepVotingThresholds.PpTechnicalGroup),
				TreasuryWithdrawal:    toFloat64(gupp.DRepVotingThresholds.TreasuryWithdrawal),
				UpdateToConstitution:  toFloat64(gupp.DRepVotingThresholds.UpdateToConstitution),
			},
			DRepActivity:               &gupp.DRepInactivityPeriod,
			DRepDeposit:                &gupp.DRepDeposit,
			GovActionDeposit:           &gupp.GovActionDeposit,
			GovActionLifetime:          &gupp.GovActionValidityPeriod,
			MinFeeRefScriptCostPerByte: &minFeeRefScriptCostPerByte,
			CommitteeMaxTermLength:     &gupp.CommitteeTermLimit,
			CommitteeMinSize:           &minCommitteeSize,
		}

		for scriptIndx, values := range gupp.CostModels {
			if len(values) > 0 {
				pp.CostModels[fmt.Sprintf("PlutusV%d", scriptIndx+1)] = values
			}
		}

		return json.Marshal(pp)
	case ledger.BabbageProtocolParameters:
		priceMem, _ := gupp.ExecutionCosts.MemPrice.Float64()
		priceSteps, _ := gupp.ExecutionCosts.StepPrice.Float64()
		a0, _ := gupp.A0.Float64()
		rho, _ := gupp.Rho.Float64()
		tau, _ := gupp.Tau.Float64()

		pp := ProtocolParameters{
			ProtocolVersion:        NewProtocolParametersVersion(uint64(gupp.ProtocolMajor), uint64(gupp.ProtocolMinor)),
			MaxBlockHeaderSize:     uint64(gupp.MaxBlockHeaderSize),
			MaxBlockBodySize:       uint64(gupp.MaxBlockBodySize),
			MaxTxSize:              uint64(gupp.MaxTxSize),
			TxFeeFixed:             uint64(gupp.MinFeeB),
			TxFeePerByte:           uint64(gupp.MinFeeA),
			StakeAddressDeposit:    uint64(gupp.KeyDeposit),
			StakePoolDeposit:       uint64(gupp.PoolDeposit),
			MinPoolCost:            gupp.MinPoolCost,
			PoolRetireMaxEpoch:     uint64(gupp.MaxEpoch),
			StakePoolTargetNum:     uint64(gupp.NOpt),
			PoolPledgeInfluence:    a0,
			MonetaryExpansion:      rho,
			TreasuryCut:            tau,
			CollateralPercentage:   uint64(gupp.CollateralPercentage),
			ExecutionUnitPrices:    NewProtocolParametersPriceMemorySteps(priceMem, priceSteps),
			UtxoCostPerByte:        gupp.AdaPerUtxoByte,
			MaxTxExecutionUnits:    newMemoryStepsFromExUnits(gupp.MaxTxExUnits),
			MaxBlockExecutionUnits: newMemoryStepsFromExUnits(gupp.MaxBlockExUnits),
			MaxCollateralInputs:    uint64(gupp.MaxCollateralInputs),
			MaxValueSize:           uint64(gupp.MaxValueSize),
			CostModels:             map[string][]int64{},
		}

		for scriptIndx, values := range gupp.CostModels {
			pp.CostModels[fmt.Sprintf("PlutusV%d", scriptIndx+1)] = values
		}

		return json.Marshal(pp)
	default:
		return nil, errors.New("invalid current protocol parameters")
	}
}

// newMemoryStepsFromExUnits converts gouroboros execution units, which are int64 for
// overflow-checked accumulation but rejected when negative by the ledger decoder.
func newMemoryStepsFromExUnits(u lcommon.ExUnits) ProtocolParametersMemorySteps {
	var memory, steps uint64

	if u.Memory > 0 {
		memory = uint64(u.Memory)
	}

	if u.Steps > 0 {
		steps = uint64(u.Steps)
	}

	return NewProtocolParametersMemorySteps(memory, steps)
}

// bigIntToUint64 converts a ledger amount to uint64. Cardano coin and output
// asset quantities are uint64 on the wire, so nil, negative or oversized
// values indicate malformed data and are rejected instead of truncated.
func bigIntToUint64(v *big.Int) (uint64, error) {
	if v == nil {
		return 0, errors.New("missing amount")
	}

	if !v.IsUint64() {
		return 0, fmt.Errorf("amount %s out of uint64 range", v)
	}

	return v.Uint64(), nil
}
