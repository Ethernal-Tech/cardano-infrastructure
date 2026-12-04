package gouroboros

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/Ethernal-Tech/cardano-infrastructure/indexer"
	ouroboros "github.com/blinklabs-io/gouroboros"
	"github.com/blinklabs-io/gouroboros/ledger"
	"github.com/blinklabs-io/gouroboros/protocol/chainsync"
	"github.com/blinklabs-io/gouroboros/protocol/common"
	"github.com/hashicorp/go-hclog"
)

const (
	ProtocolTCP  = "tcp"
	ProtocolUnix = "unix"

	connectionCloseTimeout = 30 * time.Second

	syncStartTriesDefault = 4
)

type BlockSyncerConfig struct {
	NetworkMagic   uint32        `json:"networkMagic"`
	NodeAddress    string        `json:"nodeAddress"`
	RestartOnError bool          `json:"restartOnError"`
	RestartDelay   time.Duration `json:"restartDelay"`
	SyncStartTries int           `json:"syncStartTries"`
	KeepAlive      bool          `json:"keepAlive"`
	TLS            *TLSConfig    `json:"tls,omitempty"`
}

func (bsc BlockSyncerConfig) Protocol() string {
	if strings.HasPrefix(bsc.NodeAddress, "/") {
		return ProtocolUnix
	}

	return ProtocolTCP
}

type BlockSyncerImpl struct {
	connection   *ouroboros.Connection
	blockHandler indexer.BlockSyncerHandler
	config       *BlockSyncerConfig
	logger       hclog.Logger

	errorCh  chan error
	closeCh  chan struct{}
	lock     sync.Mutex
	isClosed bool
}

var _ indexer.BlockSyncer = (*BlockSyncerImpl)(nil)

func NewBlockSyncer(
	config *BlockSyncerConfig, blockHandler indexer.BlockSyncerHandler, logger hclog.Logger,
) *BlockSyncerImpl {
	return &BlockSyncerImpl{
		blockHandler: blockHandler,
		config:       config,
		errorCh:      make(chan error, 1),
		closeCh:      make(chan struct{}),
		logger:       logger,
	}
}

func (bs *BlockSyncerImpl) Sync() (err error) {
	cntTries := bs.config.SyncStartTries
	if cntTries <= 0 {
		cntTries = syncStartTriesDefault
	}

	for i := 1; i <= cntTries; i++ {
		if err = bs.syncExecute(); err == nil {
			break
		} else if i < cntTries {
			bs.logger.Warn("Error while starting syncer", "err", err, "attempt", i, "of", cntTries)
		} else if i == cntTries {
			break
		}

		select {
		case <-bs.closeCh:
			return
		case <-time.After(bs.config.RestartDelay):
		}
	}

	return err
}

func (bs *BlockSyncerImpl) Close() error {
	bs.lock.Lock()
	defer bs.lock.Unlock()

	if !bs.isClosed {
		bs.isClosed = true

		close(bs.closeCh)
		bs.closeConnectionNoLock()
	}

	return nil
}

func (bs *BlockSyncerImpl) ErrorCh() <-chan error {
	return bs.errorCh
}

func (bs *BlockSyncerImpl) syncExecute() error {
	// if the syncer is closed in the meantime -> quit
	select {
	case <-bs.closeCh:
		return nil
	default:
	}

	// close the old connection and create a new one within the lock.
	// two syncExecute calls should not run in parallel
	bs.lock.Lock()
	defer bs.lock.Unlock()

	bs.closeConnectionNoLock()

	bs.logger.Debug("Start syncing requested", "addr", bs.config.NodeAddress, "magic", bs.config.NetworkMagic)

	// dial node -> connect to node (plain or TLS)
	conn, err := DialNode(bs.config, ouroboros.DefaultConnectTimeout)
	if err != nil {
		return err
	}

	// create connection on top of the established one.
	// The roll forward callback gets its connection from this closure rather than from bs.connection:
	// Connection.Close waits for running callbacks, and Close is called with bs.lock held,
	// so a callback that took bs.lock would deadlock the reconnect.
	// The callback runs only after Sync below, by which time connection is assigned.
	var connection *ouroboros.Connection

	connection, err = ouroboros.NewConnection(
		ouroboros.WithConnection(conn),
		ouroboros.WithNetworkMagic(bs.config.NetworkMagic),
		ouroboros.WithNodeToNode(true),
		ouroboros.WithKeepAlive(bs.config.KeepAlive),
		ouroboros.WithChainSyncConfig(chainsync.NewConfig(
			chainsync.WithRollBackwardFunc(bs.rollBackwardCallback),
			chainsync.WithRollForwardFunc(func(
				ctx chainsync.CallbackContext, blockType uint, blockInfo any, tip chainsync.Tip,
			) error {
				return bs.rollForward(connection, blockInfo, tip)
			}),
		)),
	)
	if err != nil {
		// gouroboros closes the socket on most setup errors, but not on all of them
		if closeErr := conn.Close(); closeErr != nil && !errors.Is(closeErr, net.ErrClosed) {
			bs.logger.Debug("Error while closing connection after setup error", "err", closeErr)
		}

		if bs.config.TLS != nil && errors.Is(err, io.EOF) {
			err = fmt.Errorf("node closed the TLS connection during the ouroboros handshake "+
				"(is the client certificate accepted by the node?): %w", err)
		}

		return err
	}

	bs.connection = connection

	bs.logger.Debug("Connection established", "addr", bs.config.NodeAddress, "magic", bs.config.NetworkMagic)

	blockPoint, err := bs.blockHandler.Reset()
	if err != nil {
		return err
	}

	// start syncing
	var blockPointLedger common.Point
	if blockPoint.BlockSlot != 0 {
		blockPointLedger = common.NewPoint(blockPoint.BlockSlot, blockPoint.BlockHash[:])
	}

	if err := connection.ChainSync().Client.Sync([]common.Point{blockPointLedger}); err != nil {
		// only an explicit rejection by the node is reported, other errors retry the same point
		if errors.Is(err, chainsync.ErrIntersectNotFound) {
			if handler, ok := bs.blockHandler.(indexer.IntersectNotFoundHandler); ok {
				handler.IntersectNotFound(blockPoint)
			}
		}

		return err
	}

	bs.logger.Debug("Syncing started", "addr", bs.config.NodeAddress,
		"magic", bs.config.NetworkMagic, "point", blockPoint)

	// in separated routine wait for async errors
	go bs.errorHandler(connection.ErrorChan())

	return nil
}

func (bs *BlockSyncerImpl) rollBackwardCallback(
	ctx chainsync.CallbackContext, point common.Point, tip chainsync.Tip,
) error {
	bs.logger.Debug("Roll backward",
		"hash", hex.EncodeToString(point.Hash), "slot", point.Slot,
		"tip_slot", tip.Point.Slot, "tip_hash", hex.EncodeToString(tip.Point.Hash))

	blockPoint := indexer.BlockPoint{BlockSlot: point.Slot}
	if len(point.Hash) == indexer.HashSize {
		blockPoint.BlockHash = indexer.Hash(point.Hash)
	}

	return bs.blockHandler.RollBackward(blockPoint)
}

func (bs *BlockSyncerImpl) rollForward(
	conn *ouroboros.Connection, blockInfo any, tip chainsync.Tip,
) error {
	blockHeader, ok := blockInfo.(ledger.BlockHeader)
	if !ok {
		return errors.New("failed to get block header with gouroboros")
	}

	if conn == nil {
		return errors.New("failed to get block transactions: no connection")
	}

	bs.logger.Debug("Roll forward",
		"hash", blockHeader.Hash(), "slot", blockHeader.SlotNumber(), "number", blockHeader.BlockNumber(),
		"tip_slot", tip.Point.Slot, "tip_hash", hex.EncodeToString(tip.Point.Hash))

	return bs.blockHandler.RollForward(indexer.BlockHeader{
		Slot:   blockHeader.SlotNumber(),
		Hash:   indexer.Hash(blockHeader.Hash()),
		Number: blockHeader.BlockNumber(),
		EraID:  blockHeader.Era().Id,
	}, newBlockTxsRetrieverImpl(conn, bs.logger))
}

func (bs *BlockSyncerImpl) errorHandler(errorCh <-chan error) {
	var (
		err error
		ok  bool
	)

	select {
	case <-bs.closeCh:
		return // close routine
	case err, ok = <-errorCh:
		if !ok {
			return
		}
	}

	// retry syncing again if not fatal error and if RestartOnError is true (errors.Is does not work in this case)
	if !strings.Contains(err.Error(), indexer.ErrBlockIndexerFatal.Error()) && bs.config.RestartOnError {
		bs.logger.Warn("Error happened during synchronization", "err", err)

		select {
		case <-bs.closeCh:
			return
		case <-time.After(bs.config.RestartDelay):
		}

		if err := bs.Sync(); err != nil {
			bs.logger.Error("Error happened while trying to restart the synchronization", "err", err)
			bs.errorCh <- err // propagate error
		}
	} else {
		bs.logger.Error("Error happened during synchronization. Restart the syncer manually.", "err", err)
		bs.errorCh <- err // propagate error
	}
}

func (bs *BlockSyncerImpl) closeConnectionNoLock() {
	if oldConn := bs.connection; oldConn != nil {
		bs.logger.Debug("Closing old connection")

		// Close waits for the connection's goroutines and callbacks to finish (its error channel is closed by then).
		// The timeout bounds how long bs.lock is held if a callback hangs; shutdown still proceeds after it.
		ctx, cancel := context.WithTimeout(context.Background(), connectionCloseTimeout)
		defer cancel()

		if err := oldConn.Close(ctx); err != nil { // close previous connection
			bs.logger.Warn("Error while closing previous connection", "err", err)
		} else {
			bs.logger.Debug("Old connection has been closed")
		}
	}
}
