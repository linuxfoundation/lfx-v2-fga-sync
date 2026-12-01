// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	openfga "github.com/openfga/go-sdk"
	"github.com/openfga/go-sdk/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

type cacheWriteRecorder struct {
	writes chan string
}

func (r *cacheWriteRecorder) Get(context.Context, string) (jetstream.KeyValueEntry, error) {
	return nil, jetstream.ErrKeyNotFound
}

func (r *cacheWriteRecorder) Put(context.Context, string, []byte) (uint64, error) {
	return 1, nil
}

func (r *cacheWriteRecorder) Create(context.Context, string, []byte, ...jetstream.KVCreateOpt) (uint64, error) {
	return 1, nil
}

func (r *cacheWriteRecorder) Update(context.Context, string, []byte, uint64) (uint64, error) {
	return 1, nil
}

func (r *cacheWriteRecorder) PutString(_ context.Context, key, _ string) (uint64, error) {
	r.writes <- key
	return 1, nil
}

func (r *cacheWriteRecorder) Delete(context.Context, string, ...jetstream.KVDeleteOpt) error {
	return nil
}

func TestSyncObjectTuplesSeedsPositiveCacheOnlyAfterSuccessfulWrite(t *testing.T) {
	tests := []struct {
		name          string
		writeErr      error
		wantCacheSeed bool
	}{
		{name: "successful OpenFGA write", wantCacheSeed: true},
		{name: "failed OpenFGA write", writeErr: assert.AnError},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fgaClient := new(MockFgaClient)
			fgaClient.
				On("Read", mock.Anything, mock.Anything, client.ClientReadOptions{}).
				Return(&client.ClientReadResponse{}, nil)
			fgaClient.
				On("Write", mock.Anything, mock.Anything, mock.Anything).
				Return(&client.ClientWriteResponse{}, tt.writeErr)
			cache := &cacheWriteRecorder{writes: make(chan string, 1)}
			service := newFgaService(fgaClient, cache, false).withModelGuard(testModelA)
			tuple := client.ClientTupleKey{User: "user:alice", Relation: "writer", Object: "project:resource-1"}

			_, _, err := service.SyncObjectTuples(
				context.Background(),
				"project:resource-1",
				[]client.ClientTupleKey{tuple},
			)

			if tt.writeErr != nil {
				require.ErrorIs(t, err, tt.writeErr)
			} else {
				require.NoError(t, err)
			}

			// seedPositiveCacheEntries blocks until all cache writes complete, so by
			// the time SyncObjectTuples returns the write has either already
			// happened or will never happen; no wait is needed either way.
			select {
			case <-cache.writes:
				assert.True(t, tt.wantCacheSeed, "cache was seeded after failed OpenFGA write")
			default:
				assert.False(t, tt.wantCacheSeed, "cache was not seeded after successful OpenFGA write")
			}
		})
	}
}

// TestSyncObjectTuplesDoesNotSeedCacheForTupleSkippedDuringInvalidTupleRetry
// covers the case where writeAndDeleteTuplesBatch removes one OpenFGA-rejected
// tuple and retries successfully with the rest. The overall write succeeds,
// but the removed tuple was never stored, so its cache key must not be seeded
// alongside the tuple that did survive.
func TestSyncObjectTuplesDoesNotSeedCacheForTupleSkippedDuringInvalidTupleRetry(t *testing.T) {
	fgaClient := new(MockFgaClient)
	fgaClient.
		On("Read", mock.Anything, mock.Anything, client.ClientReadOptions{}).
		Return(&client.ClientReadResponse{}, nil)
	// First attempt includes both tuples; OpenFGA rejects alice's writer grant.
	fgaClient.
		On("Write", mock.Anything, mock.MatchedBy(func(req client.ClientWriteRequest) bool {
			return len(req.Writes) == 2
		}), mock.Anything).
		Return((*client.ClientWriteResponse)(nil), makeValidationError(
			"Invalid tuple 'project:resource-1#writer@user:alice'. Reason: relation 'project#writer' not found",
		)).
		Once()
	// Retry with only bob's viewer grant succeeds.
	fgaClient.
		On("Write", mock.Anything, mock.MatchedBy(func(req client.ClientWriteRequest) bool {
			return len(req.Writes) == 1 && req.Writes[0].User == "user:bob"
		}), mock.Anything).
		Return(&client.ClientWriteResponse{}, nil).
		Once()

	cache := &cacheWriteRecorder{writes: make(chan string, 2)}
	service := newFgaService(fgaClient, cache, false).withModelGuard(testModelA)

	writes := []client.ClientTupleKey{
		{User: "user:alice", Relation: "writer", Object: "project:resource-1"},
		{User: "user:bob", Relation: "viewer", Object: "project:resource-1"},
	}

	_, _, err := service.SyncObjectTuples(context.Background(), "project:resource-1", writes)
	require.NoError(t, err)

	survivingCacheKey := cacheKey(testModelA, "project:resource-1#viewer@user:bob")

	// seedPositiveCacheEntries blocks until all cache writes complete, so both
	// checks below are deterministic by the time SyncObjectTuples has returned.
	select {
	case key := <-cache.writes:
		assert.Equal(t, survivingCacheKey, key, "seeded cache key should be for the tuple OpenFGA actually stored")
	default:
		t.Fatal("expected the surviving tuple's cache entry to be seeded")
	}

	select {
	case key := <-cache.writes:
		t.Fatalf("unexpected second cache write for %q; the skipped invalid tuple must not be seeded", key)
	default:
		// No further writes: the skipped tuple's cache key was correctly excluded.
	}
}

// TestSyncObjectTuplesDoesNotSeedOverlongRelationKey covers a tuple OpenFGA
// accepts (its fields are within the character limits) whose relation key is
// longer than maxRelationKeyBytes. The tuple is still written, but its cache
// key is not seeded, so no KV key exceeds the bound.
func TestSyncObjectTuplesDoesNotSeedOverlongRelationKey(t *testing.T) {
	longUser := "user:" + strings.Repeat("é", 507) // 512 characters, 1,019 bytes
	fgaClient := new(MockFgaClient)
	fgaClient.
		On("Read", mock.Anything, mock.Anything, client.ClientReadOptions{}).
		Return(&client.ClientReadResponse{}, nil)
	fgaClient.
		On("Write", mock.Anything, mock.MatchedBy(func(req client.ClientWriteRequest) bool {
			return len(req.Writes) == 2
		}), mock.Anything).
		Return(&client.ClientWriteResponse{}, nil).
		Once()

	cache := &cacheWriteRecorder{writes: make(chan string, 2)}
	service := newFgaService(fgaClient, cache, false).withModelGuard(testModelA)

	writes := []client.ClientTupleKey{
		{User: longUser, Relation: "viewer", Object: "project:resource-1"},
		{User: "user:bob", Relation: "viewer", Object: "project:resource-1"},
	}

	_, _, err := service.SyncObjectTuples(context.Background(), "project:resource-1", writes)
	require.NoError(t, err)
	fgaClient.AssertExpectations(t)

	select {
	case key := <-cache.writes:
		assert.Equal(t, cacheKey(testModelA, "project:resource-1#viewer@user:bob"), key)
	default:
		t.Fatal("expected the normal tuple's cache entry to be seeded")
	}
	select {
	case key := <-cache.writes:
		t.Fatalf("unexpected cache write of %d bytes; the over-long relation key must not be seeded", len(key))
	default:
	}
}

// TestGetLastInvalidationReturnsContextErrorWhenCacheBudgetFull proves a read
// of the inv key waiting on a saturated cacheOpSem gives up when its context
// is canceled: it returns the context error, never reaches the bucket, and
// leaves the occupied slot count untouched.
func TestGetLastInvalidationReturnsContextErrorWhenCacheBudgetFull(t *testing.T) {
	for range cacheOpConcurrency {
		cacheOpSem <- struct{}{}
	}
	t.Cleanup(func() {
		for range cacheOpConcurrency {
			<-cacheOpSem
		}
	})

	kv := &concurrencyTrackingKV{}
	cache := CacheLayer{bucket: kv}
	ctx, cancel := context.WithCancel(context.Background())

	type result struct {
		lastInvalidation time.Time
		err              error
	}
	done := make(chan result, 1)
	go func() {
		lastInvalidation, err := cache.getLastInvalidation(ctx)
		done <- result{lastInvalidation, err}
	}()

	select {
	case res := <-done:
		t.Fatalf("getLastInvalidation returned before cancellation: %v", res.err)
	case <-time.After(20 * time.Millisecond):
	}
	cancel()

	select {
	case res := <-done:
		require.ErrorIs(t, res.err, context.Canceled)
		assert.True(t, res.lastInvalidation.IsZero())
	case <-time.After(time.Second):
		t.Fatal("getLastInvalidation did not return after its context was canceled")
	}

	assert.Zero(t, kv.peak, "bucket Get must not run without a cache slot")
	assert.Equal(t, cacheOpConcurrency, len(cacheOpSem), "occupied slot count must be unchanged")
}

// TestInvalidateWritesWithoutCacheBudgetSlot proves the inv write in
// invalidate never waits for a cacheOpSem slot: with the budget full, the
// Put still runs and returns, and the occupied slot count is unchanged.
func TestInvalidateWritesWithoutCacheBudgetSlot(t *testing.T) {
	for range cacheOpConcurrency {
		cacheOpSem <- struct{}{}
	}
	t.Cleanup(func() {
		for range cacheOpConcurrency {
			<-cacheOpSem
		}
	})

	kv := &concurrencyTrackingKV{}
	cache := CacheLayer{bucket: kv}

	done := make(chan error, 1)
	go func() {
		done <- cache.invalidate(context.Background(), globalReasonModeGlobal)
	}()

	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("invalidate blocked on a full cache budget")
	}

	assert.Equal(t, 1, kv.putPeak, "inv Put must run while the cache budget is full")
	assert.Equal(t, cacheOpConcurrency, len(cacheOpSem), "occupied slot count must be unchanged")
}

// TestCacheLayerNilBucket proves every CacheLayer method is safe when the
// cache bucket could not be bound at startup.
func TestCacheLayerNilBucket(t *testing.T) {
	cache := CacheLayer{}
	ctx := context.Background()
	tuple := client.ClientBatchCheckItem{Object: "project:example", Relation: "viewer", User: "user:example-user"}

	assert.NotPanics(t, func() {
		cache.seedPositiveEntries(ctx, []string{"rel.KEY1", "rel.KEY2"})
	})
	require.NoError(t, cache.invalidate(ctx, globalReasonModeGlobal))

	lastInvalidation, err := cache.getLastInvalidation(ctx)
	require.NoError(t, err)
	assert.True(t, lastInvalidation.IsZero())

	outcome := cache.lookupEntry(ctx, tuple, invalidationCutoff{})
	assert.True(t, outcome.needsCheck)
	assert.Equal(t, cacheOutcomeMiss, outcome.kind)

	var message []byte
	assert.NotPanics(t, func() {
		message = cache.buildResponseAndWriteBack(ctx, nil,
			map[string]openfga.BatchCheckSingleResult{"1": {Allowed: openfga.PtrBool(true)}},
			map[string]client.ClientBatchCheckItem{"1": tuple}, invalidationCutoffs{}, false)
	})
	assert.Equal(t, "project:example#viewer@user:example-user\ttrue\n", string(message))
}

func TestCacheLayerRecoversBucketForInvalidation(t *testing.T) {
	ctx := context.Background()
	kv := &keyRecordingKV{}
	binds := 0
	var bound INatsKeyValue
	cache := CacheLayer{recovery: &bucketRecovery{bind: func(context.Context) (INatsKeyValue, error) {
		binds++
		if bound == nil {
			return nil, jetstream.ErrBucketNotFound
		}
		return bound, nil
	}}}

	require.NoError(t, cache.invalidate(ctx, globalReasonModeGlobal), "a still-missing bucket is not an error")
	assert.Empty(t, kv.puts)

	bound = kv
	require.NoError(t, cache.invalidate(ctx, globalReasonModeGlobal))
	require.NoError(t, cache.invalidate(ctx, globalReasonModeGlobal))
	assert.Equal(t, []string{"inv", "inv"}, kv.puts)
	assert.Equal(t, 2, binds, "the bucket is bound once and then reused")

	tuple := client.ClientBatchCheckItem{Object: "project:example", Relation: "viewer", User: "user:example-user"}
	outcome := cache.lookupEntry(ctx, tuple, invalidationCutoff{})
	assert.Equal(t, cacheOutcomeMiss, outcome.kind, "reads stay disabled after recovery")
	cache.seedPositiveEntries(ctx, []string{"rel.KEY1"})
	assert.Equal(t, []string{"inv", "inv"}, kv.puts, "seeding stays disabled after recovery")
	assert.Empty(t, kv.gets)
}

func TestCacheLayerRecoveryConcurrentCopies(t *testing.T) {
	kv := &keyRecordingKV{}
	shared := CacheLayer{recovery: &bucketRecovery{bind: func(context.Context) (INatsKeyValue, error) {
		return kv, nil
	}}}

	const writers = 20
	var wg sync.WaitGroup
	for range writers {
		wg.Add(1)
		go func(cache CacheLayer) {
			defer wg.Done()
			assert.NoError(t, cache.invalidate(context.Background(), globalReasonModeGlobal))
		}(shared)
	}
	wg.Wait()

	assert.Len(t, kv.puts, writers, "every write invalidates")
	assert.NotNil(t, shared.recovery.bucket)
}

// clockKV is an in-memory bucket whose creation times come from a counter, so
// the order of writes is exact. onRelPut, when set, runs before each write of a
// relation key. Reads of inv fail once more than invGetsOK have succeeded.
// With deleteBlocks, Delete waits until its context is done. The first read
// of failOnce fails. Writes of inv fail with invPutErr when it is set.
type clockKV struct {
	mu           sync.Mutex
	tick         int
	entries      map[string]fixedEntry
	onRelPut     func()
	deleteErr    error
	deleteBlocks bool
	invGets      int
	invGetsOK    int
	invPutErr    error
	failOnce     string
}

func newClockKV() *clockKV { return &clockKV{entries: map[string]fixedEntry{}} }

func (k *clockKV) Get(_ context.Context, key string) (jetstream.KeyValueEntry, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if key == "inv" {
		k.invGets++
		if k.invGetsOK > 0 && k.invGets > k.invGetsOK {
			return nil, assert.AnError
		}
	}
	if key == k.failOnce {
		k.failOnce = ""
		return nil, assert.AnError
	}
	entry, ok := k.entries[key]
	if !ok {
		return nil, jetstream.ErrKeyNotFound
	}
	return entry, nil
}

func (k *clockKV) Put(ctx context.Context, key string, value []byte) (uint64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	k.mu.Lock()
	hook := k.onRelPut
	k.mu.Unlock()
	if hook != nil && strings.HasPrefix(key, "rel.") {
		hook()
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if key == "inv" && k.invPutErr != nil {
		return 0, k.invPutErr
	}
	k.tick++
	k.entries[key] = fixedEntry{value: value, created: time.Unix(0, 0).Add(time.Duration(k.tick) * time.Millisecond)}
	return uint64(k.tick), nil
}

func (k *clockKV) PutString(ctx context.Context, key, value string) (uint64, error) {
	return k.Put(ctx, key, []byte(value))
}

func (k *clockKV) Create(ctx context.Context, key string, value []byte, _ ...jetstream.KVCreateOpt) (uint64, error) {
	k.mu.Lock()
	_, exists := k.entries[key]
	k.mu.Unlock()
	if exists {
		return 0, jetstream.ErrKeyExists
	}
	return k.Put(ctx, key, value)
}

func (k *clockKV) Update(ctx context.Context, key string, value []byte, revision uint64) (uint64, error) {
	k.mu.Lock()
	entry, exists := k.entries[key]
	k.mu.Unlock()
	if !exists || entry.Revision() != revision {
		return 0, jetstream.ErrKeyExists
	}
	return k.Put(ctx, key, value)
}

func (k *clockKV) Delete(ctx context.Context, key string, _ ...jetstream.KVDeleteOpt) error {
	if k.deleteBlocks {
		<-ctx.Done()
		return ctx.Err()
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.deleteErr != nil {
		return k.deleteErr
	}
	delete(k.entries, key)
	return nil
}

func (k *clockKV) relEntries() int {
	k.mu.Lock()
	defer k.mu.Unlock()
	n := 0
	for key := range k.entries {
		if strings.HasPrefix(key, "rel.") {
			n++
		}
	}
	return n
}

// TestCheckWriteBackRacingInvalidation covers a check whose "allowed" answer
// is revoked, and the cache invalidated, before or while fga-sync writes the
// answer back. The next check must not be answered "allowed" from the cache.
func TestCheckWriteBackRacingInvalidation(t *testing.T) {
	tuple := client.ClientCheckRequest{User: "user:example-user", Relation: "viewer", Object: "project:example"}
	revoke := func(kv *clockKV, marker string) func() {
		if marker == "" {
			marker = "inv"
		}
		var once sync.Once
		return func() {
			once.Do(func() { _, _ = kv.Put(context.Background(), marker, []byte("1")) })
		}
	}

	tests := []struct {
		name             string
		mode             invalidationMode
		marker           string
		existingMarker   bool
		revokeInCheck    bool
		revokeInWrite    bool
		deleteErr        error
		deleteBlocks     bool
		invGetsOK        int
		invPutErr        error
		failOnce         string
		wantCached       bool
		wantNoRelWrites  bool
		wantWriteBackErr bool
	}{
		{name: "no invalidation, no marker yet", wantCached: true},
		{name: "no invalidation, existing marker", existingMarker: true, wantCached: true},
		{name: "invalidation while OpenFGA answers", revokeInCheck: true},
		{name: "invalidation while OpenFGA answers, existing marker", existingMarker: true, revokeInCheck: true},
		{name: "invalidation during the write-back", revokeInWrite: true},
		{name: "invalidation during the write-back, delete fails", revokeInWrite: true, deleteErr: assert.AnError},
		{name: "invalidation during the write-back, delete times out", revokeInWrite: true, deleteBlocks: true},
		{name: "marker re-read fails before the write-back", invGetsOK: 1, wantNoRelWrites: true},
		{name: "marker re-read fails after the write-back", invGetsOK: 2, wantNoRelWrites: true},
		{
			name: "scoped mode, type marker moves while OpenFGA answers", mode: invalidationScoped,
			marker: typeMarkerKey("project"), revokeInCheck: true,
		},
		{
			name: "scoped mode, user marker moves while OpenFGA answers", mode: invalidationScoped,
			marker: userMarkerKey("project", tuple.User), revokeInCheck: true,
		},
		{
			name: "scoped mode, user marker moves during the write-back", mode: invalidationScoped,
			marker: userMarkerKey("project", tuple.User), revokeInWrite: true,
		},
		{
			// The known limit: with both cleanup steps failing the overtaken
			// answer stays readable until its TTL or a later invalidation.
			name: "scoped mode, user marker moves during the write-back, delete and inv write fail", mode: invalidationScoped,
			marker: userMarkerKey("project", tuple.User), revokeInWrite: true,
			deleteErr: assert.AnError, invPutErr: assert.AnError, wantCached: true, wantWriteBackErr: true,
		},
		{
			name: "scoped mode, another user's marker moves", mode: invalidationScoped,
			marker: userMarkerKey("project", "user:other-user"), revokeInCheck: true, wantCached: true,
		},
		{
			name: "scoped mode, type marker unreadable at lookup", mode: invalidationScoped,
			failOnce: typeMarkerKey("project"), wantNoRelWrites: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			spans := useRecordingTracer(t)
			kv := newClockKV()
			kv.deleteErr = tt.deleteErr
			kv.deleteBlocks = tt.deleteBlocks
			kv.invGetsOK = tt.invGetsOK
			kv.invPutErr = tt.invPutErr
			kv.failOnce = tt.failOnce
			if tt.deleteBlocks {
				timeout := writeBackCleanupTimeout
				writeBackCleanupTimeout = 50 * time.Millisecond
				t.Cleanup(func() { writeBackCleanupTimeout = timeout })
			}
			if tt.existingMarker {
				_, _ = kv.Put(ctx, "inv", []byte("1"))
			}
			if tt.revokeInWrite {
				kv.onRelPut = revoke(kv, tt.marker)
			}

			fgaClient := new(MockFgaClient)
			call := fgaClient.On("BatchCheck", mock.Anything, mock.Anything).
				Return(&openfga.BatchCheckResponse{Result: &map[string]openfga.BatchCheckSingleResult{
					"1": {Allowed: openfga.PtrBool(true)},
				}}, nil)
			if tt.revokeInCheck {
				call.Run(func(mock.Arguments) { revoke(kv, tt.marker)() })
			}
			service := newFgaService(fgaClient, kv, true).withInvalidation(tt.mode, nil).withModelGuard(testModelA)

			result, err := service.CheckRelationships(ctx, []client.ClientCheckRequest{tuple})
			require.NoError(t, err, "the guard must never fail the check")
			assert.Equal(t, "project:example#viewer@user:example-user\ttrue", string(result))
			assert.Equal(t, tt.wantWriteBackErr, hasException(spansNamed(spans, "fga_sync.cache.write_back")),
				"write-back span records the error")

			if tt.wantNoRelWrites {
				assert.Zero(t, kv.relEntries(), "no write-back is left when the marker cannot be re-read")
				return
			}
			lastInvalidation, err := service.cache.getLastInvalidation(ctx)
			require.NoError(t, err)
			item := client.ClientBatchCheckItem{User: tuple.User, Relation: tuple.Relation, Object: tuple.Object}
			cutoffs := service.cache.loadInvalidationCutoffs(ctx, lastInvalidation, []client.ClientBatchCheckItem{item})
			outcome := service.cache.lookupEntry(ctx, item, cutoffs.cutoffFor(item))
			cachedAllowed := outcome.kind == cacheOutcomeHit && strings.HasSuffix(string(outcome.hitLine), "\ttrue\n")
			assert.Equal(t, tt.wantCached, cachedAllowed, "cached allowed")
		})
	}
}

func TestCacheLayerRecoveryBindErrorIsReturned(t *testing.T) {
	cache := CacheLayer{recovery: &bucketRecovery{bind: func(context.Context) (INatsKeyValue, error) {
		return nil, context.DeadlineExceeded
	}}}

	err := cache.invalidate(context.Background(), globalReasonModeGlobal)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

// TestCacheLayerFenceStopsWriteBacksAndSeeding covers a replica whose model is
// not the announced one: it still builds replies but writes nothing to the
// shared cache, and writes again once the fence lifts.
func TestCacheLayerFenceStopsWriteBacksAndSeeding(t *testing.T) {
	ctx := context.Background()
	tuple := client.ClientBatchCheckItem{Object: "project:example", Relation: "viewer", User: "user:example-user"}
	result := map[string]openfga.BatchCheckSingleResult{"1": {Allowed: openfga.PtrBool(true)}}
	byID := map[string]client.ClientBatchCheckItem{"1": tuple}
	wantKey := cacheKey(testModelA, "project:example#viewer@user:example-user")

	t.Run("a blocked fence skips both and still replies", func(t *testing.T) {
		kv := &keyRecordingKV{}
		fence := &modelFence{}
		fence.blocked.Store(true)
		cache := CacheLayer{bucket: kv, fence: fence, modelID: testModelA}
		before := cacheWriteBacksFenced.Value()

		out := cache.buildResponseAndWriteBack(ctx, nil, result, byID, invalidationCutoffs{}, false)
		cache.seedPositiveEntries(ctx, []string{"rel.KEY1", "rel.KEY2"})

		assert.Contains(t, string(out), "project:example#viewer@user:example-user\ttrue")
		assert.Empty(t, kv.puts)
		assert.Equal(t, int64(3), cacheWriteBacksFenced.Value()-before)
	})

	t.Run("an unblocked or missing fence writes", func(t *testing.T) {
		for name, fence := range map[string]*modelFence{"unblocked": {}, "none": nil} {
			t.Run(name, func(t *testing.T) {
				kv := &keyRecordingKV{}
				cache := CacheLayer{bucket: kv, fence: fence, modelID: testModelA}
				cache.buildResponseAndWriteBack(ctx, nil, result, byID, invalidationCutoffs{}, false)
				assert.Equal(t, []string{wantKey}, kv.puts)
			})
		}
	})
}

// TestSeedPositiveEntriesRechecksFenceBeforeWriting covers a seed write that
// waited for a cache slot while a different model was announced: it must not
// write an old-model entry after the announcement's flush.
func TestSeedPositiveEntriesRechecksFenceBeforeWriting(t *testing.T) {
	for i := 0; i < cap(cacheOpSem); i++ {
		cacheOpSem <- struct{}{}
	}
	released := false
	release := func() {
		if released {
			return
		}
		released = true
		for i := 0; i < cap(cacheOpSem); i++ {
			<-cacheOpSem
		}
	}
	t.Cleanup(release)

	kv := &keyRecordingKV{}
	fence := &modelFence{}
	cache := CacheLayer{bucket: kv, fence: fence, modelID: testModelA}
	before := cacheWriteBacksFenced.Value()

	done := make(chan struct{})
	go func() {
		defer close(done)
		cache.seedPositiveEntries(context.Background(), []string{"rel.KEY1", "rel.KEY2"})
	}()
	time.Sleep(50 * time.Millisecond) // both writes are admitted and waiting for a slot

	fence.blocked.Store(true)
	release()
	<-done

	kv.mu.Lock()
	defer kv.mu.Unlock()
	assert.Empty(t, kv.puts, "a seed write that waited past the announcement must not be written")
	assert.Equal(t, int64(2), cacheWriteBacksFenced.Value()-before)
}

const (
	testModelA = "01ARZ3NDEKTSV4RRFFQ69G5FAV"
	testModelB = "01BX5ZZKBKACTAV9WEVGEMMVRZ"
)

// checkLines runs CheckRelationships and returns its reply as relation key to
// answer.
func checkLines(t *testing.T, service FgaService, tuples ...client.ClientCheckRequest) map[string]string {
	t.Helper()
	result, err := service.CheckRelationships(context.Background(), tuples)
	require.NoError(t, err)
	got := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(result)), "\n") {
		parts := strings.SplitN(line, "\t", 2)
		require.Len(t, parts, 2, "malformed response line: %q", line)
		got[parts[0]] = parts[1]
	}
	return got
}

// batchCheckAnswering returns an OpenFGA mock whose BatchCheck answers every
// request with allowed.
func batchCheckAnswering(allowed bool) *MockFgaClient {
	fgaClient := new(MockFgaClient)
	fgaClient.
		On("BatchCheck", mock.Anything, mock.Anything).
		Return(&openfga.BatchCheckResponse{
			Result: &map[string]openfga.BatchCheckSingleResult{"1": {Allowed: openfga.PtrBool(allowed)}},
		}, nil)
	return fgaClient
}

// TestCacheEntriesAreScopedToTheModel covers ops#2096: an answer cached by a
// replica on one authorization model is never served by a replica on another,
// whichever path wrote it, and still is by a replica on the same model.
func TestCacheEntriesAreScopedToTheModel(t *testing.T) {
	ctx := context.Background()
	tuple := client.ClientBatchCheckItem{Object: "project:example", Relation: "viewer", User: "user:example-user"}
	relationKey := "project:example#viewer@user:example-user"

	t.Run("write-back", func(t *testing.T) {
		kv := NewMockKeyValue()
		cacheA := CacheLayer{bucket: kv, modelID: testModelA}
		cacheA.buildResponseAndWriteBack(ctx, nil,
			map[string]openfga.BatchCheckSingleResult{"1": {Allowed: openfga.PtrBool(true)}},
			map[string]client.ClientBatchCheckItem{"1": tuple}, invalidationCutoffs{}, false)

		assert.Equal(t, cacheOutcomeHit, cacheA.lookupEntry(ctx, tuple, invalidationCutoff{}).kind)
		cacheB := CacheLayer{bucket: kv, modelID: testModelB}
		assert.Equal(t, cacheOutcomeMiss, cacheB.lookupEntry(ctx, tuple, invalidationCutoff{}).kind)
	})

	t.Run("seed after a tuple write", func(t *testing.T) {
		kv := NewMockKeyValue()
		fgaClient := new(MockFgaClient)
		fgaClient.
			On("Read", mock.Anything, mock.Anything, client.ClientReadOptions{}).
			Return(&client.ClientReadResponse{}, nil)
		fgaClient.
			On("Write", mock.Anything, mock.Anything, mock.Anything).
			Return(&client.ClientWriteResponse{}, nil)
		service := newFgaService(fgaClient, kv, true).withModelGuard(testModelA)
		written := client.ClientTupleKey{User: "user:example-user", Relation: "viewer", Object: "project:example"}

		_, _, err := service.SyncObjectTuples(ctx, "project:example", []client.ClientTupleKey{written})
		require.NoError(t, err)

		_, err = kv.Get(ctx, cacheKey(testModelA, relationKey))
		require.NoError(t, err, "the seed is written under the replica's model")
		cacheB := CacheLayer{bucket: kv, modelID: testModelB}
		assert.Equal(t, cacheOutcomeMiss, cacheB.lookupEntry(ctx, tuple, invalidationCutoff{}).kind)
	})

	t.Run("access check", func(t *testing.T) {
		kv := &perKeyErrorKV{entries: map[string]jetstream.KeyValueEntry{
			cacheKey(testModelA, relationKey): fixedEntry{value: []byte("true"), created: time.Now()},
		}}
		request := client.ClientCheckRequest{Object: tuple.Object, Relation: tuple.Relation, User: tuple.User}

		fromCache := newFgaService(new(MockFgaClient), kv, true).withModelGuard(testModelA)
		assert.Equal(t, map[string]string{relationKey: "true"}, checkLines(t, fromCache, request))

		fgaClient := batchCheckAnswering(false)
		otherModel := newFgaService(fgaClient, kv, true).withModelGuard(testModelB)
		assert.Equal(t, map[string]string{relationKey: "false"}, checkLines(t, otherModel, request))
		fgaClient.AssertExpectations(t)
	})
}

// TestCacheWithoutWellFormedModelIsNotUsed covers a replica whose model ID is
// missing or not a ULID: it cannot say which model an answer belongs to, so it
// reads and writes no entries but still writes invalidation markers.
func TestCacheWithoutWellFormedModelIsNotUsed(t *testing.T) {
	ctx := context.Background()
	tuple := client.ClientBatchCheckItem{Object: "project:example", Relation: "viewer", User: "user:example-user"}

	for name, modelID := range map[string]string{"empty": "", "not a ULID": "fixture-model"} {
		t.Run(name, func(t *testing.T) {
			kv := &keyRecordingKV{}
			cache := CacheLayer{bucket: kv, modelID: modelID}

			outcome := cache.lookupEntry(ctx, tuple, invalidationCutoff{})
			out := cache.buildResponseAndWriteBack(ctx, nil,
				map[string]openfga.BatchCheckSingleResult{"1": {Allowed: openfga.PtrBool(true)}},
				map[string]client.ClientBatchCheckItem{"1": tuple}, invalidationCutoffs{}, false)

			assert.Equal(t, cacheOutcomeMiss, outcome.kind)
			assert.True(t, outcome.needsCheck)
			assert.Contains(t, string(out), "project:example#viewer@user:example-user\ttrue")

			fgaClient := new(MockFgaClient)
			fgaClient.
				On("Read", mock.Anything, mock.Anything, client.ClientReadOptions{}).
				Return(&client.ClientReadResponse{}, nil)
			fgaClient.
				On("Write", mock.Anything, mock.Anything, mock.Anything).
				Return(&client.ClientWriteResponse{}, nil)
			service := newFgaService(fgaClient, kv, true).withModelGuard(modelID)
			written := client.ClientTupleKey{User: "user:example-user", Relation: "viewer", Object: "project:example"}
			_, _, err := service.SyncObjectTuples(ctx, "project:example", []client.ClientTupleKey{written})
			require.NoError(t, err)

			kv.mu.Lock()
			defer kv.mu.Unlock()
			assert.Empty(t, kv.gets, "no entry is read")
			assert.Equal(t, []string{"inv"}, kv.puts, "only the invalidation marker is written")
		})
	}
}

// TestCheckWithoutWellFormedModelSkipsMarkerReads covers a replica whose cache
// reads no entries: an unreadable invalidation marker must not fail its checks,
// which go to OpenFGA as with the cache off.
func TestCheckWithoutWellFormedModelSkipsMarkerReads(t *testing.T) {
	for name, modelID := range map[string]string{"empty": "", "not a ULID": "fixture-model"} {
		t.Run(name, func(t *testing.T) {
			kv := newFlakyKV()
			kv.failGet = func(string) error { return errors.New("marker read failed") }
			fgaClient := batchCheckAnswering(true)
			service := newFgaService(fgaClient, kv, true).withModelGuard(modelID)

			got := checkLines(t, service, client.ClientCheckRequest{Object: "project:example", Relation: "viewer", User: "user:example-user"})

			assert.Equal(t, map[string]string{"project:example#viewer@user:example-user": "true"}, got)
			assert.Zero(t, kv.gets.Load(), "no key is read")
			fgaClient.AssertExpectations(t)
		})
	}
}

// TestOldFormatEntryIsIgnored covers a rollout where replicas on the previous
// release still write keys without a model ID: the new key never matches
// them, so the check goes to OpenFGA.
func TestOldFormatEntryIsIgnored(t *testing.T) {
	relationKey := "project:example#viewer@user:example-user"
	kv := &perKeyErrorKV{entries: map[string]jetstream.KeyValueEntry{
		"rel." + cacheKeyEncoder.EncodeToString([]byte(relationKey)): fixedEntry{value: []byte("true"), created: time.Now()},
	}}
	fgaClient := batchCheckAnswering(false)
	service := newFgaService(fgaClient, kv, true).withModelGuard(testModelA)

	got := checkLines(t, service, client.ClientCheckRequest{Object: "project:example", Relation: "viewer", User: "user:example-user"})

	assert.Equal(t, map[string]string{relationKey: "false"}, got)
	fgaClient.AssertExpectations(t)
}

// TestMarkersApplyToEntriesOfEveryModel covers invalidation markers, which are
// not keyed by model: an invalidation makes entries of every model stale.
func TestMarkersApplyToEntriesOfEveryModel(t *testing.T) {
	now := time.Now()
	relationKey := "project:example#viewer@user:example-user"
	request := client.ClientCheckRequest{Object: "project:example", Relation: "viewer", User: "user:example-user"}

	for name, marker := range map[string]string{
		"global marker": globalInvalidationKey,
		"type marker":   typeMarkerKey("project"),
		"user marker":   userMarkerKey("project", "user:example-user"),
	} {
		t.Run(name, func(t *testing.T) {
			kv := &perKeyErrorKV{entries: map[string]jetstream.KeyValueEntry{
				marker:                            fixedEntry{value: []byte("1"), created: now},
				cacheKey(testModelA, relationKey): fixedEntry{value: []byte("true"), created: now.Add(-time.Minute)},
				cacheKey(testModelB, relationKey): fixedEntry{value: []byte("true"), created: now.Add(-time.Minute)},
			}}

			for _, modelID := range []string{testModelA, testModelB} {
				fgaClient := batchCheckAnswering(false)
				service := newFgaService(fgaClient, kv, true).
					withInvalidation(invalidationReadScoped, nil).withModelGuard(modelID)
				staleBefore := cacheStaleHits.Value()
				assert.Equal(t, map[string]string{relationKey: "false"}, checkLines(t, service, request), modelID)
				assert.Equal(t, staleBefore+1, cacheStaleHits.Value(), "the cached entry is read and found stale: %s", modelID)
				fgaClient.AssertExpectations(t)
			}
		})
	}
}

// TestRestartedReplicaKeepsAnswering covers access checks around a replica
// restart: a replica that comes back on the same model reads what the previous
// instance cached, and with a cold cache every check is answered by OpenFGA.
func TestRestartedReplicaKeepsAnswering(t *testing.T) {
	ctx := context.Background()
	tuple := client.ClientBatchCheckItem{Object: "project:example", Relation: "viewer", User: "user:example-user"}
	request := client.ClientCheckRequest{Object: tuple.Object, Relation: tuple.Relation, User: tuple.User}
	relationKey := "project:example#viewer@user:example-user"

	t.Run("same model after restart", func(t *testing.T) {
		kv := NewMockKeyValue()
		before := CacheLayer{bucket: kv, modelID: testModelA}
		before.buildResponseAndWriteBack(ctx, nil,
			map[string]openfga.BatchCheckSingleResult{"1": {Allowed: openfga.PtrBool(true)}},
			map[string]client.ClientBatchCheckItem{"1": tuple}, invalidationCutoffs{}, false)

		restarted := newFgaService(new(MockFgaClient), kv, true).withModelGuard(testModelA)
		assert.Equal(t, map[string]string{relationKey: "true"}, checkLines(t, restarted, request))
	})

	t.Run("cold cache", func(t *testing.T) {
		fgaClient := batchCheckAnswering(true)
		service := newFgaService(fgaClient, NewMockKeyValue(), true).withModelGuard(testModelA)
		assert.Equal(t, map[string]string{relationKey: "true"}, checkLines(t, service, request))
		fgaClient.AssertExpectations(t)
	})
}
