package netsync

import (
	"context"
	"encoding/binary"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bsv-blockchain/go-bt/v2"
	"github.com/bsv-blockchain/go-bt/v2/bscript"
	"github.com/bsv-blockchain/go-bt/v2/chainhash"
	txmap "github.com/bsv-blockchain/go-tx-map"
	"github.com/bsv-blockchain/teranode/services/validator"
	"github.com/bsv-blockchain/teranode/stores/utxo"
	"github.com/bsv-blockchain/teranode/stores/utxo/meta"
	"github.com/bsv-blockchain/teranode/test/utils/transactions"
	"github.com/bsv-blockchain/teranode/util/expiringmap"
	"github.com/bsv-blockchain/teranode/util/test"
	"github.com/bsv-blockchain/teranode/util/tracing"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
)

func TestOrphanTxs_PoolCapRespected(t *testing.T) {
	tSettings := test.CreateBaseTestSettings(t)
	tSettings.Legacy.OrphanEvictionDuration = time.Hour
	tSettings.Legacy.MaxOrphanTxs = 5

	pool := expiringmap.New[chainhash.Hash, *orphanTxAndParents](tSettings.Legacy.OrphanEvictionDuration).
		WithMaxSize(tSettings.Legacy.MaxOrphanTxs)
	defer pool.Stop()

	for i := uint32(0); i < 10; i++ {
		var hash chainhash.Hash
		binary.LittleEndian.PutUint32(hash[:], i)

		pool.Set(hash, &orphanTxAndParents{
			tx:      &bt.Tx{},
			parents: nil,
			addedAt: time.Now(),
		})

		time.Sleep(time.Millisecond)
	}

	require.LessOrEqual(t, pool.Len(), 5, "orphan pool must respect MaxOrphanTxs cap")
	require.Equal(t, 5, pool.Len(), "after 10 inserts with cap 5, exactly 5 entries should remain")
}

func TestOrphanTxs_DefaultSettingsAppliesCap(t *testing.T) {
	tSettings := test.CreateBaseTestSettings(t)

	require.Greater(t, tSettings.Legacy.MaxOrphanTxs, 0,
		"default MaxOrphanTxs must be > 0 to enforce a cap on the orphan pool")
	require.LessOrEqual(t, tSettings.Legacy.MaxOrphanTxs, 1000,
		"default MaxOrphanTxs should be a sensible bound (Bitcoin Core uses 100)")
}

// newOrphanEvictionManager returns a sync manager whose orphan pool holds one
// entry and is wired the way New wires it, with validate as its validator. No
// worker runs until the test starts one.
func newOrphanEvictionManager(t *testing.T, validate func(context.Context, *bt.Tx) (*meta.Data, error)) *SyncManager {
	t.Helper()
	initPrometheusMetrics()

	sm, _ := newUnlockSyncManager(t, &validator.MockValidator{ValidateFunc: validate})
	sm.ctx = t.Context()
	sm.evictedOrphans = make(chan evictedOrphan, 1)
	sm.orphanRetryTimeout = time.Minute
	sm.orphanRetryBytesBudget = 1 << 30

	sm.orphanTxs.Stop()
	sm.orphanTxs = expiringmap.New[chainhash.Hash, *orphanTxAndParents](time.Hour).WithMaxSize(1)
	sm.orphanTxs.WithEvictionFunction(sm.evictOrphan)
	t.Cleanup(sm.orphanTxs.Stop)

	return sm
}

func setOrphan(sm *SyncManager, id uint32) chainhash.Hash {
	var hash chainhash.Hash
	binary.LittleEndian.PutUint32(hash[:], id)

	sm.orphanTxs.Set(hash, &orphanTxAndParents{tx: &bt.Tx{}, addedAt: time.Now()})

	return hash
}

// A validator that is slow to answer must not hold the pool's lock: handleTxMsg
// takes that lock for every transaction, so doing so queues them all behind it.
func TestOrphanEviction_SlowValidateDoesNotHoldPoolLock(t *testing.T) {
	entered := make(chan struct{}, 1)
	release := make(chan struct{})

	sm := newOrphanEvictionManager(t, func(context.Context, *bt.Tx) (*meta.Data, error) {
		entered <- struct{}{}
		<-release

		return &meta.Data{}, nil
	})
	defer close(release)

	sm.startOrphanEvictionWorker(t.Context())

	setOrphan(sm, 1)

	done := make(chan struct{})

	go func() {
		defer close(done)

		setOrphan(sm, 2) // evicts 1

		<-entered // the validator is now parked on the evicted orphan

		setOrphan(sm, 3)
		sm.orphanTxs.Delete(chainhash.Hash{})
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the orphan pool stayed locked while an evicted orphan was being validated")
	}

	require.Equal(t, 1, sm.orphanTxs.Len())
}

func TestOrphanEviction_WorkerValidatesEvictedOrphan(t *testing.T) {
	validated := make(chan struct{}, 1)

	sm := newOrphanEvictionManager(t, func(context.Context, *bt.Tx) (*meta.Data, error) {
		validated <- struct{}{}
		return &meta.Data{}, nil
	})

	sm.startOrphanEvictionWorker(t.Context())

	setOrphan(sm, 1)
	setOrphan(sm, 2)

	select {
	case <-validated:
	case <-time.After(10 * time.Second):
		t.Fatal("the evicted orphan never got its last validation attempt")
	}
}

// With the retry queue full an evicted orphan is dropped, not waited for.
func TestOrphanEviction_FullQueueDropsInsteadOfBlocking(t *testing.T) {
	var validations atomic.Int32

	sm := newOrphanEvictionManager(t, func(context.Context, *bt.Tx) (*meta.Data, error) {
		validations.Add(1)
		return &meta.Data{}, nil
	})

	abandonedBefore := orphansLost()
	queueFullBefore := retriesDropped(orphanRetryDropQueueFull)

	done := make(chan struct{})

	go func() {
		defer close(done)

		// No worker runs: the second eviction finds the queue already full.
		for id := uint32(0); id < 4; id++ {
			setOrphan(sm, id)
		}
	}()

	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("eviction blocked on a full retry queue")
	}

	require.Len(t, sm.evictedOrphans, 1)
	require.Equal(t, 1, sm.orphanTxs.Len())
	require.Zero(t, validations.Load())

	// Four inserts make three evictions: one queued, two dropped.
	require.InDelta(t, 2, orphansLost()-abandonedBefore, 0)
	require.InDelta(t, 2, retriesDropped(orphanRetryDropQueueFull)-queueFullBefore, 0, "both are queue drops, not failed validations")
}

// The TTL path runs the eviction function under the same lock as the cap path.
func TestOrphanEviction_ExpiredOrphanIsRetried(t *testing.T) {
	validated := make(chan struct{}, 1)

	sm := newOrphanEvictionManager(t, func(context.Context, *bt.Tx) (*meta.Data, error) {
		validated <- struct{}{}
		return &meta.Data{}, nil
	})

	sm.orphanTxs.Stop()
	sm.orphanTxs = expiringmap.New[chainhash.Hash, *orphanTxAndParents](10 * time.Millisecond)
	sm.orphanTxs.WithEvictionFunction(sm.evictOrphan)
	t.Cleanup(sm.orphanTxs.Stop)

	sm.startOrphanEvictionWorker(t.Context())

	setOrphan(sm, 1)

	select {
	case <-validated:
	case <-time.After(10 * time.Second):
		t.Fatal("the expired orphan never got its last validation attempt")
	}

	require.Zero(t, sm.orphanTxs.Len())
}

// ctxValidator hands Validate's context to its function, which MockValidator does
// not, so a test can see a deadline or a cancellation arrive.
type ctxValidator struct {
	*validator.MockValidator
	validate func(context.Context) error
}

func (v *ctxValidator) Validate(ctx context.Context, _ *bt.Tx, _ uint32, _ ...validator.Option) (*meta.Data, error) {
	return &meta.Data{}, v.validate(ctx)
}

// A validator that never answers must cost one orphan its retry, not the worker.
func TestOrphanEviction_HungValidateTimesOutAndWorkerMovesOn(t *testing.T) {
	var calls atomic.Int32

	next := make(chan struct{})

	sm := newOrphanEvictionManager(t, nil)
	sm.orphanRetryTimeout = 10 * time.Millisecond
	sm.evictedOrphans = make(chan evictedOrphan, 2)
	sm.validationClient = &ctxValidator{validate: func(ctx context.Context) error {
		if calls.Add(1) == 1 {
			<-ctx.Done()
			return ctx.Err()
		}

		close(next)

		return nil
	}}

	require.True(t, sm.evictOrphan(chainhash.Hash{1}, &orphanTxAndParents{tx: &bt.Tx{}}))
	require.True(t, sm.evictOrphan(chainhash.Hash{2}, &orphanTxAndParents{tx: &bt.Tx{}}))

	sm.startOrphanEvictionWorker(t.Context())

	select {
	case <-next:
	case <-time.After(10 * time.Second):
		t.Fatal("the worker never reached the next orphan after a hung validation")
	}
}

// Stopping cancels the retry in progress, attempts nothing further, accounts for
// what was still queued, and returns only once the worker has exited.
func TestOrphanEviction_StopCancelsRetryAndAbandonsQueued(t *testing.T) {
	var calls atomic.Int32

	started := make(chan struct{})

	sm := newOrphanEvictionManager(t, nil)
	sm.evictedOrphans = make(chan evictedOrphan, 3)
	sm.validationClient = &ctxValidator{validate: func(ctx context.Context) error {
		calls.Add(1)
		close(started)
		<-ctx.Done()

		return ctx.Err()
	}}

	for id := byte(1); id <= 3; id++ {
		require.True(t, sm.evictOrphan(chainhash.Hash{id}, &orphanTxAndParents{tx: &bt.Tx{}}))
	}

	abandonedBefore := orphansLost()

	sm.startOrphanEvictionWorker(t.Context())

	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the first retry never started")
	}

	stopped := make(chan struct{})

	go func() {
		defer close(stopped)
		sm.stopOrphanEvictionWorker()
	}()

	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("stopping did not cancel the retry in progress")
	}

	require.Equal(t, int32(1), calls.Load(), "no retry may start after stopping")
	require.Empty(t, sm.evictedOrphans)
	require.Zero(t, sm.orphanRetryBytes.Load(), "every queued orphan's bytes are given back")

	// The cancelled retry plus the two still queued.
	require.InDelta(t, 3, orphansLost()-abandonedBefore, 0)
}

// The validator client documents an 8 minute floor for a validation's downstream
// wait. A retry deadline inside it would let the next retry overtake a parent
// whose batched validation is still running.
func TestOrphanEviction_RetryDeadlineOutlastsValidation(t *testing.T) {
	require.GreaterOrEqual(t, orphanEvictionRetryTimeout, 8*time.Minute)
}

func TestOrphanEviction_StopIsSafeWhenTheWorkerNeverStarted(t *testing.T) {
	sm := &SyncManager{}

	sm.stopOrphanEvictionWorker()
}

// A child's retry must not start until its parent's has finished: the child
// spends the parent, so overtaking it would abandon a valid transaction.
func TestOrphanEviction_WorkerRetriesInEvictionOrderOneAtATime(t *testing.T) {
	started := make(chan struct{}, 2)
	release := make(chan struct{})

	sm := newOrphanEvictionManager(t, func(context.Context, *bt.Tx) (*meta.Data, error) {
		started <- struct{}{}
		<-release

		return &meta.Data{}, nil
	})
	sm.evictedOrphans = make(chan evictedOrphan, 2)

	parent := &orphanTxAndParents{tx: &bt.Tx{}}
	child := &orphanTxAndParents{tx: &bt.Tx{}}

	require.True(t, sm.evictOrphan(chainhash.Hash{1}, parent))
	require.True(t, sm.evictOrphan(chainhash.Hash{2}, child))

	sm.startOrphanEvictionWorker(t.Context())

	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the parent's retry never started")
	}

	select {
	case <-started:
		t.Fatal("the child's retry started while the parent's was still running")
	case <-time.After(50 * time.Millisecond):
	}

	require.Len(t, sm.evictedOrphans, 1, "the child must still be waiting its turn")

	close(release)

	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("the child's retry never started")
	}
}

// A local validator can ignore cancellation. Stop still waits for the retry, so
// it cannot run against closed stores, but abandons what is queued at once.
func TestOrphanEviction_StopWaitsForARetryThatIgnoresCancellation(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})

	sm := newOrphanEvictionManager(t, func(context.Context, *bt.Tx) (*meta.Data, error) {
		close(entered)
		<-release // deaf to ctx, like a detached store write

		return &meta.Data{}, nil
	})
	sm.evictedOrphans = make(chan evictedOrphan, 2)
	sm.orphanRetryStopWarn = 10 * time.Millisecond

	sm.startOrphanEvictionWorker(t.Context())

	require.True(t, sm.evictOrphan(chainhash.Hash{1}, &orphanTxAndParents{tx: &bt.Tx{}}))

	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the first retry never started")
	}

	require.True(t, sm.evictOrphan(chainhash.Hash{2}, &orphanTxAndParents{tx: &bt.Tx{}}))

	abandonedBefore := orphansLost()

	stopped := make(chan struct{})

	go func() {
		defer close(stopped)
		sm.stopOrphanEvictionWorker()
	}()

	require.Eventually(t, func() bool {
		return len(sm.evictedOrphans) == 0 &&
			orphansLost()-abandonedBefore == 1
	}, 10*time.Second, time.Millisecond, "the queued orphan is abandoned without waiting for the retry")

	select {
	case <-stopped:
		t.Fatal("Stop returned while a retry was still running")
	case <-time.After(100 * time.Millisecond):
	}

	close(release)

	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("Stop did not return once the retry finished")
	}

	require.Zero(t, sm.orphanRetryBytes.Load())
}

// A retry whose context ended while the gate read the FSM state must not reach
// the validator: a batched validation is queued before it waits.
func TestOrphanEviction_CancelledRetryNeverReachesTheValidator(t *testing.T) {
	var calls atomic.Int32

	sm := newOrphanEvictionManager(t, func(context.Context, *bt.Tx) (*meta.Data, error) {
		calls.Add(1)
		return &meta.Data{}, nil
	})

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	abandonedBefore := orphansLost()

	sm.retryEvictedOrphan(ctx, chainhash.Hash{1}, &bt.Tx{})

	require.Zero(t, calls.Load())
	require.InDelta(t, 1, orphansLost()-abandonedBefore, 0)
}

// Queued and retrying orphans are charged to the relay byte budget, so the queue
// cannot hold transactions beyond it. A finished retry gives its bytes back.
func TestOrphanEviction_QueuedOrphansAreChargedToTheRelayBudget(t *testing.T) {
	validated := make(chan struct{}, 1)

	sm := newOrphanEvictionManager(t, func(context.Context, *bt.Tx) (*meta.Data, error) {
		validated <- struct{}{}
		return &meta.Data{}, nil
	})

	size := int64((&bt.Tx{}).Size())
	sm.evictedOrphans = make(chan evictedOrphan, 2)
	sm.orphanRetryBytesBudget = size

	abandonedBefore := orphansLost()

	require.True(t, sm.evictOrphan(chainhash.Hash{1}, &orphanTxAndParents{tx: &bt.Tx{}}))
	require.True(t, sm.evictOrphan(chainhash.Hash{2}, &orphanTxAndParents{tx: &bt.Tx{}}))

	require.Len(t, sm.evictedOrphans, 1, "the second orphan is over budget although the queue has room")
	require.Equal(t, size, sm.orphanRetryBytes.Load())
	require.Zero(t, sm.relayTxBytes.Load(), "retries must not use the budget live relay is admitted against")
	require.InDelta(t, 1, orphansLost()-abandonedBefore, 0)

	sm.startOrphanEvictionWorker(t.Context())
	t.Cleanup(sm.stopOrphanEvictionWorker)

	select {
	case <-validated:
	case <-time.After(10 * time.Second):
		t.Fatal("the queued orphan never got its last validation attempt")
	}

	require.Eventually(t, func() bool { return sm.orphanRetryBytes.Load() == 0 }, 10*time.Second, time.Millisecond)
}

// The pool's pointer can still be inside a validation that writes previous
// outputs into its inputs. The retry gets its own copy, without them, and the
// queue holds and is charged only the standard serialization.
func TestOrphanEviction_RetryValidatesItsOwnCopy(t *testing.T) {
	got := make(chan *bt.Tx, 1)

	sm := newOrphanEvictionManager(t, func(_ context.Context, tx *bt.Tx) (*meta.Data, error) {
		got <- tx
		return &meta.Data{}, nil
	})

	orphan := transactions.CreateTestTransactionChainWithCount(t, 3)[1]
	orphan.Inputs[0].PreviousTxScript = bscript.NewFromBytes(make([]byte, 4096))
	orphan.Inputs[0].PreviousTxSatoshis = 1

	stop := make(chan struct{})
	writes := make(chan struct{})

	go func() { // keeps writing as a local validation would, for the race detector
		defer close(writes)

		for {
			select {
			case <-stop:
				return
			default:
				orphan.Inputs[0].PreviousTxSatoshis++
			}
		}
	}()

	require.True(t, sm.evictOrphan(*orphan.TxIDChainHash(), &orphanTxAndParents{tx: orphan}))
	require.Equal(t, int64(orphan.Size()), sm.orphanRetryBytes.Load())

	sm.startOrphanEvictionWorker(t.Context())
	t.Cleanup(sm.stopOrphanEvictionWorker)

	var retried *bt.Tx

	select {
	case retried = <-got:
	case <-time.After(10 * time.Second):
		t.Fatal("the evicted orphan never got its last validation attempt")
	}

	close(stop)
	<-writes

	require.NotSame(t, orphan, retried)
	require.Equal(t, orphan.TxID(), retried.TxID())
	require.Nil(t, retried.Inputs[0].PreviousTxScript)
}

// Once the worker has gone, whether through Stop or because its parent context
// ended, an eviction is abandoned at once instead of queued with no consumer.
func TestOrphanEviction_NoOrphanIsQueuedOnceTheWorkerHasStopped(t *testing.T) {
	tests := []struct {
		name string
		stop func(sm *SyncManager, cancel context.CancelFunc)
	}{
		{"stopped", func(sm *SyncManager, _ context.CancelFunc) { sm.stopOrphanEvictionWorker() }},
		{"parent context ended", func(sm *SyncManager, cancel context.CancelFunc) {
			cancel()
			<-sm.orphanRetriesDone
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sm := newOrphanEvictionManager(t, func(context.Context, *bt.Tx) (*meta.Data, error) {
				return &meta.Data{}, nil
			})

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			sm.startOrphanEvictionWorker(ctx)
			tt.stop(sm, cancel)

			stoppedBefore := retriesDropped(orphanRetryDropStopped)

			require.True(t, sm.evictOrphan(chainhash.Hash{1}, &orphanTxAndParents{tx: &bt.Tx{}}))

			require.Empty(t, sm.evictedOrphans)
			require.Zero(t, sm.orphanRetryBytes.Load())
			require.InDelta(t, 1, retriesDropped(orphanRetryDropStopped)-stoppedBefore, 0)
		})
	}
}

// A positive retry budget has no exception for an orphan larger than all of it.
// A relay budget that leaves no positive retry budget admits one at a time,
// rather than none, so its orphans still get their last attempt.
func TestOrphanEviction_RetryBudgetAdmission(t *testing.T) {
	size := int64((&bt.Tx{}).Size())

	tests := []struct {
		name       string
		budget     int64
		wantQueued int
	}{
		{name: "an orphan larger than a positive budget", budget: size - 1, wantQueued: 0},
		{name: "a zero relay budget", budget: orphanRetryBudget(0), wantQueued: 1},
		{name: "a negative relay budget", budget: orphanRetryBudget(-1), wantQueued: 1},
		{name: "a relay budget too small to divide", budget: orphanRetryBudget(orphanRetryBudgetDivisor - 1), wantQueued: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sm := newOrphanEvictionManager(t, nil)
			sm.evictedOrphans = make(chan evictedOrphan, 2)
			sm.orphanRetryBytesBudget = tt.budget

			overBudget := retriesDropped(orphanRetryDropOverBudget)
			failed := testutil.ToFloat64(prometheusLegacyNetsyncOrphansAbandoned)

			require.True(t, sm.evictOrphan(chainhash.Hash{1}, &orphanTxAndParents{tx: &bt.Tx{}}))
			require.True(t, sm.evictOrphan(chainhash.Hash{2}, &orphanTxAndParents{tx: &bt.Tx{}}))

			require.Len(t, sm.evictedOrphans, tt.wantQueued)
			require.InDelta(t, float64(2-tt.wantQueued), retriesDropped(orphanRetryDropOverBudget)-overBudget, 0)
			require.InDelta(t, failed, testutil.ToFloat64(prometheusLegacyNetsyncOrphansAbandoned), 0,
				"a drop is not a failed validation")
			require.Equal(t, int64(tt.wantQueued)*size, sm.orphanRetryBytes.Load())
		})
	}
}

// Evictions run under the pool's write lock, so one that finds the queue full
// is dropped before it is serialized, at no allocation.
func TestOrphanEviction_AFullQueueDropsWithoutSerializing(t *testing.T) {
	sm := newOrphanEvictionManager(t, nil)

	large := transactions.CreateTestTransactionChainWithCount(t, 3)[1]
	require.True(t, sm.evictOrphan(chainhash.Hash{1}, &orphanTxAndParents{tx: large}))
	require.Len(t, sm.evictedOrphans, 1)

	orphan := &orphanTxAndParents{tx: large}

	allocs := testing.AllocsPerRun(100, func() {
		sm.evictOrphan(chainhash.Hash{2}, orphan)
	})

	require.Zero(t, allocs)
	require.Equal(t, int64(large.Size()), sm.orphanRetryBytes.Load())
}

// A child parked while its evicted parent waited for its retry is woken when
// that retry accepts the parent, and both are announced with the parent's fee:
// read back from the store when the unlock failed, or none if that read stalls,
// even when the parent's validation used up the whole retry deadline.
func TestOrphanEviction_AcceptedRetryWakesItsParkedChildren(t *testing.T) {
	tracing.SetupMockTracer()

	tests := []struct {
		name         string
		unlockFailed bool
		metaStalls   bool // the fee read blocks until its context ends
		atDeadline   bool // the parent's validation answers after the retry deadline ends
	}{
		{name: "accepted"},
		{name: "accepted with its unlock pending", unlockFailed: true},
		{name: "accepted with its unlock pending and a stalled store", unlockFailed: true, metaStalls: true},
		{name: "accepted after the retry deadline ends, with a stalled store", unlockFailed: true, metaStalls: true, atDeadline: true},
	}

	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			txs := transactions.CreateTestTransactionChainWithCount(t, 4)
			parent, child := txs[1], txs[2]

			store := newUnlockFailureStore(t, "netsync_retry_accept_"+strconv.Itoa(i))
			_, err := store.Create(t.Context(), parent, 1)
			require.NoError(t, err)

			stored := &meta.Data{}
			require.NoError(t, store.GetMeta(t.Context(), parent.TxIDChainHash(), stored))
			require.NotZero(t, stored.SizeInBytes)

			var validated sync.Map

			sm := newOrphanEvictionManager(t, func(_ context.Context, tx *bt.Tx) (*meta.Data, error) {
				validated.Store(tx.TxID(), true)

				if tx.TxID() != parent.TxID() {
					return &meta.Data{}, nil
				}

				if tt.atDeadline {
					// MockValidator hands on no context, so outlast the retry deadline.
					time.Sleep(100 * time.Millisecond)
				}

				if tt.unlockFailed {
					return nil, unlockFailedErr()
				}

				return &meta.Data{Fee: stored.Fee, SizeInBytes: stored.SizeInBytes}, nil
			})
			sm.utxoStore = store

			if tt.metaStalls {
				// The retry's own deadline is a minute, past require.Eventually below.
				sm.utxoStore = &stallingMetaStore{Store: store}
				sm.unlockMetaTimeout = 50 * time.Millisecond
			}

			if tt.atDeadline {
				sm.orphanRetryTimeout = 50 * time.Millisecond
			}

			notifier := &recordingNotifier{MockPeerNotifier: &MockPeerNotifier{}}
			sm.peerNotifier = notifier

			require.True(t, sm.evictOrphan(*parent.TxIDChainHash(), &orphanTxAndParents{tx: parent}))

			parents := txmap.NewSyncedMap[chainhash.Hash, struct{}]()
			parents.Set(*parent.TxIDChainHash(), struct{}{})
			sm.orphanTxs.Set(*child.TxIDChainHash(), &orphanTxAndParents{tx: child, parents: parents, addedAt: time.Now()})

			sm.startOrphanEvictionWorker(t.Context())
			t.Cleanup(sm.stopOrphanEvictionWorker)

			require.Eventually(t, func() bool { return len(notifier.announced()) == 2 }, 10*time.Second, time.Millisecond)

			_, childValidated := validated.Load(child.TxID())
			require.True(t, childValidated)
			require.ElementsMatch(t, []chainhash.Hash{*parent.TxIDChainHash(), *child.TxIDChainHash()}, notifier.announced())

			announced, ok := notifier.announcedItem(*parent.TxIDChainHash())
			require.True(t, ok)

			if tt.metaStalls {
				require.Zero(t, announced.Size, "announced without a fee rather than held")

				return
			}

			require.Equal(t, stored.Fee, announced.Fee)
			require.Equal(t, stored.SizeInBytes, announced.Size, "a zero size would pass every peer fee filter")

			_, parked := sm.orphanTxs.Get(*child.TxIDChainHash())
			require.False(t, parked, "the accepted child leaves the pool")
		})
	}
}

// The walk of an accepted retry's parked children has a deadline of its own,
// so a child validator that stops answering cannot hold the one eviction
// worker for good; a child's stalled fee read is bounded well inside it.
func TestOrphanEviction_ChildWalkHasItsOwnDeadline(t *testing.T) {
	tracing.SetupMockTracer()

	tests := []struct {
		name            string
		childSlow       bool // the child's validation outlasts the walk's deadline
		childMetaStalls bool // the child is accepted with its unlock pending and its fee read stalls
		wantAnnounced   int
	}{
		{name: "a child validation outlasts the walk", childSlow: true, wantAnnounced: 2},
		{name: "a child's fee read stalls", childMetaStalls: true, wantAnnounced: 3},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			txs := transactions.CreateTestTransactionChainWithCount(t, 5)
			parent, child, grandchild := txs[1], txs[2], txs[3]

			var validated sync.Map

			sm := newOrphanEvictionManager(t, func(_ context.Context, tx *bt.Tx) (*meta.Data, error) {
				validated.Store(tx.TxID(), true)

				if tx.TxID() != child.TxID() {
					return &meta.Data{}, nil
				}

				if tt.childSlow {
					// MockValidator hands on no context, so outlast the walk's deadline.
					time.Sleep(100 * time.Millisecond)
				}

				if tt.childMetaStalls {
					return nil, unlockFailedErr()
				}

				return &meta.Data{}, nil
			})

			if tt.childSlow {
				sm.orphanRetryTimeout = 50 * time.Millisecond
			}

			if tt.childMetaStalls {
				// The walk's deadline is a minute, past require.Eventually below.
				sm.utxoStore = &stallingMetaStore{Store: sm.utxoStore}
				sm.unlockMetaTimeout = 50 * time.Millisecond
			}

			notifier := &recordingNotifier{MockPeerNotifier: &MockPeerNotifier{}}
			sm.peerNotifier = notifier

			require.True(t, sm.evictOrphan(*parent.TxIDChainHash(), &orphanTxAndParents{tx: parent}))

			sm.orphanTxs.Stop()
			sm.orphanTxs = expiringmap.New[chainhash.Hash, *orphanTxAndParents](time.Hour)
			t.Cleanup(sm.orphanTxs.Stop)

			for _, link := range []struct{ tx, parent *bt.Tx }{{child, parent}, {grandchild, child}} {
				parents := txmap.NewSyncedMap[chainhash.Hash, struct{}]()
				parents.Set(*link.parent.TxIDChainHash(), struct{}{})
				sm.orphanTxs.Set(*link.tx.TxIDChainHash(), &orphanTxAndParents{tx: link.tx, parents: parents, addedAt: time.Now()})
			}

			sm.startOrphanEvictionWorker(t.Context())
			t.Cleanup(sm.stopOrphanEvictionWorker)

			require.Eventually(t, func() bool { return len(notifier.announced()) == tt.wantAnnounced }, 10*time.Second, time.Millisecond)

			_, grandchildValidated := validated.Load(grandchild.TxID())
			_, parked := sm.orphanTxs.Get(*grandchild.TxIDChainHash())

			if tt.childSlow {
				require.False(t, grandchildValidated, "no validation starts once the walk's deadline has ended")
				require.True(t, parked, "the grandchild stays parked for its own eviction")

				return
			}

			require.True(t, grandchildValidated, "a stalled fee read must not spend the walk")
			require.False(t, parked)
		})
	}
}

// stallingMetaStore is a UTXO store whose metadata read blocks until its
// context ends, as a degraded store's would.
type stallingMetaStore struct {
	utxo.Store
}

func (s *stallingMetaStore) GetMeta(ctx context.Context, _ *chainhash.Hash, _ *meta.Data) error {
	<-ctx.Done()

	return ctx.Err()
}

// Stop waits for every worker that walks parked children, so once it has begun
// no child is validated, whichever worker accepted the parent.
func TestProcessOrphanTransactions_StartsNoValidationOnceStopping(t *testing.T) {
	tracing.SetupMockTracer()

	tests := []struct {
		name string
		stop func(sm *SyncManager, cancel context.CancelFunc)
	}{
		{name: "Stop has begun", stop: func(sm *SyncManager, _ context.CancelFunc) { atomic.StoreInt32(&sm.shutdown, 1) }},
		{name: "the context has ended", stop: func(_ *SyncManager, cancel context.CancelFunc) { cancel() }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var validations atomic.Int32

			sm := newOrphanEvictionManager(t, func(context.Context, *bt.Tx) (*meta.Data, error) {
				validations.Add(1)
				return &meta.Data{}, nil
			})

			txs := transactions.CreateTestTransactionChainWithCount(t, 3)
			parent, child := txs[0], txs[1]

			parents := txmap.NewSyncedMap[chainhash.Hash, struct{}]()
			parents.Set(*parent.TxIDChainHash(), struct{}{})
			sm.orphanTxs.Set(*child.TxIDChainHash(), &orphanTxAndParents{tx: child, parents: parents, addedAt: time.Now()})

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			tt.stop(sm, cancel)

			var accepted []*TxHashAndFee
			sm.processOrphanTransactions(ctx, parent.TxIDChainHash(), &accepted)

			require.Zero(t, validations.Load())
			require.Empty(t, accepted)
		})
	}
}

// orphansLost counts evicted orphans gone for good: failed their final
// validation attempt, or dropped without one.
func orphansLost() float64 {
	return testutil.ToFloat64(prometheusLegacyNetsyncOrphansAbandoned) + retriesDropped(orphanRetryDropQueueFull) +
		retriesDropped(orphanRetryDropOverBudget) + retriesDropped(orphanRetryDropStopped)
}

func retriesDropped(reason string) float64 {
	return testutil.ToFloat64(prometheusLegacyNetsyncOrphanRetriesDropped.WithLabelValues(reason))
}
