package program

import (
	"context"
	"fmt"
	"time"

	"api.audius.co/config"
	"api.audius.co/database"
	"api.audius.co/solana/indexer/common"
	"api.audius.co/solana/spl/programs/claimable_tokens"
	"api.audius.co/solana/spl/programs/payment_router"
	"api.audius.co/solana/spl/programs/reward_manager"
	"github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/rpc"
	"github.com/maypok86/otter"
	pb "github.com/rpcpool/yellowstone-grpc/examples/golang/proto"
	"go.uber.org/zap"
)

const NAME = "ProgramIndexer"

type Indexer struct {
	pool             database.DbPool
	grpcConfig       common.GrpcConfig
	rpcClient        common.RpcClient
	config           config.Config
	transactionCache *otter.Cache[solana.Signature, *rpc.GetTransactionResult]
	revalidator      *Revalidator
	logger           *zap.Logger
}

func New(
	grpcConfig common.GrpcConfig,
	rpcClient common.RpcClient,
	pool database.DbPool,
	config config.Config,
	transactionCache *otter.Cache[solana.Signature, *rpc.GetTransactionResult],
	logger *zap.Logger,
) *Indexer {
	namedLogger := logger.Named(NAME)
	return &Indexer{
		pool:             pool,
		grpcConfig:       grpcConfig,
		rpcClient:        rpcClient,
		config:           config,
		transactionCache: transactionCache,
		revalidator:      NewRevalidator(pool, config, namedLogger),
		logger:           namedLogger,
	}
}

func (d *Indexer) Start(ctx context.Context) {
	d.revalidator.Start(ctx)

	// A stream can terminate after its reconnect attempts are exhausted. Retry
	// the subscription from the persisted checkpoint instead of leaving the
	// indexer running without a stream.
	for {
		streamErrors := make(chan error, 1)
		client, err := d.subscribe(ctx, streamErrors)
		if err == nil {
			select {
			case <-ctx.Done():
				client.Close()
				d.logger.Info("shutting down")
				return
			case err = <-streamErrors:
				client.Close()
				d.logger.Warn("restarting subscription from checkpoint", zap.Error(err))
			}
		} else {
			d.logger.Error("failed to start subscription", zap.Error(err))
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

// Backfill replays transactions for this indexer's subscribed programs across
// the given inclusive slot range, routing each through ProcessTransaction.
// Used by the gap-detection job to recover slots the live subscription missed.
func (d *Indexer) Backfill(ctx context.Context, fromSlot, toSlot uint64) error {
	bf := &Backfiller{
		rpcClient:        d.rpcClient,
		pool:             d.pool,
		processor:        d,
		transactionCache: d.transactionCache,
		logger:           d.logger,
	}
	return bf.Start(ctx, fromSlot, toSlot)
}

func (d *Indexer) HandleUpdate(ctx context.Context, msg *pb.SubscribeUpdate) error {
	// Handle slot updates
	slotUpdate := msg.GetSlot()
	if slotUpdate != nil {
		// only update every 10 slots to reduce db load and write latency
		if slotUpdate.Slot%10 == 0 {
			// Use the filter as the checkpoint ID
			checkpointId := msg.Filters[0]

			err := common.UpdateCheckpoint(ctx, d.pool, checkpointId, slotUpdate.Slot)
			if err != nil {
				d.logger.Error("failed to update slot checkpoint", zap.Error(err))
			}
		}
	}

	// Handle transaction updates
	txUpdate := msg.GetTransaction()
	if txUpdate != nil {
		txSig := solana.SignatureFromBytes(txUpdate.Transaction.Signature)

		// Fetch the transaction details
		// Note: Could also convert the subscription transaction to a solana.Transaction,
		// but that could be error prone and the transaction is probably already in the cache anyway.
		// Also, we need the blocktime which the subscription doesn't seem to provide.
		txRes, err := common.FetchTransactionWithCache(ctx, d.transactionCache, d.rpcClient, txSig)
		if err != nil {
			return fmt.Errorf("failed to fetch transaction: %w", err)
		}

		// Decode the transaction
		tx, err := txRes.Transaction.GetTransaction()
		if err != nil {
			return fmt.Errorf("failed to decode transaction: %w", err)
		}

		// Add the lookup table accounts to the message accounts
		tx = common.ResolveLookupTables(ctx, d.rpcClient, tx, txRes.Meta)

		// Process the transaction. Surface any error so HandleUpdate's caller
		// can route the message onto the retry queue (see subscribe()).
		if err := d.ProcessTransaction(ctx, txRes.Slot, txRes.Meta, tx, txRes.BlockTime.Time()); err != nil {
			return fmt.Errorf("failed to process transaction %s: %w", txSig.String(), err)
		}

		return nil
	}

	return nil
}

func (d *Indexer) subscribe(ctx context.Context, streamErrors chan<- error) (common.GrpcClient, error) {
	programIds := []string{
		reward_manager.ProgramID.String(),
		payment_router.ProgramID.String(),
		claimable_tokens.ProgramID.String(),
	}

	d.logger.Info("subscribing to programs...", zap.Int("count", len(programIds)))
	subscription, err := d.makeSubscriptionRequest(ctx, programIds)
	if err != nil {
		return nil, fmt.Errorf("failed to prepare subscription: %w", err)
	}
	handleMessage := func(ctx context.Context, update *pb.SubscribeUpdate) {
		err := d.HandleUpdate(ctx, update)
		if err != nil {
			d.logger.Error("failed to handle update", zap.Error(err))
			// Add messages that failed to process to the retry queue
			if err := common.AddToRetryQueue(ctx, d.pool, NAME, update, err.Error()); err != nil {
				d.logger.Error("failed to add to retry queue", zap.Error(err))
			}
		}
	}

	client := common.NewGrpcClient(d.grpcConfig)
	err = client.Subscribe(ctx, subscription, handleMessage, func(err error) {
		d.logger.Error("subscription error", zap.Error(err))
		select {
		case streamErrors <- err:
		default:
		}
	})
	if err != nil {
		return nil, fmt.Errorf("failed to start subscription: %w", err)
	}

	d.logger.Info("subscribed to programs", zap.Int("count", len(programIds)))
	return client, nil
}

// Makes a subscription to the relevant program IDs and adds slot checkpointing
func (d *Indexer) makeSubscriptionRequest(ctx context.Context, programIds []string) (*pb.SubscribeRequest, error) {
	commitment := pb.CommitmentLevel_CONFIRMED
	subscription := &pb.SubscribeRequest{
		Commitment: &commitment,
	}

	// Filter to only the relevant program IDs
	subscription.Transactions = make(map[string]*pb.SubscribeRequestFilterTransactions)
	subscription.Transactions[NAME] = &pb.SubscribeRequestFilterTransactions{
		AccountInclude: programIds,
	}

	// Ensure this subscription has a checkpoint
	checkpointId, fromSlot, err := common.EnsureCheckpoint(ctx, NAME, d.pool, d.rpcClient, subscription, d.logger)
	if err != nil {
		return nil, err
	}

	// Set the from slot for the subscription
	subscription.FromSlot = &fromSlot

	// Listen for slots for making checkpoints
	subscription.Slots = make(map[string]*pb.SubscribeRequestFilterSlots)
	subscription.Slots[checkpointId] = &pb.SubscribeRequestFilterSlots{}

	return subscription, nil
}

func (d *Indexer) ProcessTransaction(ctx context.Context, slot uint64, meta *rpc.TransactionMeta, tx *solana.Transaction, blockTime time.Time) error {
	signature := tx.Signatures[0].String()
	logger := d.logger.With(
		zap.String("signature", signature),
		zap.Uint64("slot", slot),
	)

	// Process balance changes for USDC (other tokens will be tracked by TokenIndexer)
	if err := common.ProcessBalanceChanges(ctx, d.pool, slot, meta, tx, blockTime, []string{d.config.SolanaConfig.MintUSDC.String()}, logger); err != nil {
		return fmt.Errorf("failed to process balance changes: %w", err)
	}

	// Process individual instructions
	for instructionIndex, instruction := range tx.Message.Instructions {
		programId := tx.Message.AccountKeys[instruction.ProgramIDIndex]
		instLogger := logger.With(
			zap.String("programId", programId.String()),
			zap.Int("instructionIndex", instructionIndex),
		)
		switch programId {
		case claimable_tokens.ProgramID:
			{
				err := processClaimableTokensInstruction(ctx, d.pool, slot, tx, instructionIndex, instruction, signature, instLogger)
				if err != nil {
					return fmt.Errorf("error processing claimable_tokens instruction %d: %w", instructionIndex, err)
				}
			}
		case reward_manager.ProgramID:
			{
				err := processRewardManagerInstruction(ctx, d.pool, slot, tx, instructionIndex, instruction, signature, instLogger)
				if err != nil {
					return fmt.Errorf("error processing reward_manager instruction %d: %w", instructionIndex, err)
				}
			}
		case payment_router.ProgramID:
			{
				err := processPaymentRouterInstruction(ctx, d.pool, slot, tx, instructionIndex, instruction, signature, blockTime, d.config, instLogger)
				if err != nil {
					return fmt.Errorf("error processing payment_router instruction %d: %w", instructionIndex, err)
				}
			}
		}
	}

	return nil
}
