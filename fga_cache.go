// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package main provides the fga-sync service entry point and supporting types.
package main

import (
	"context"
	"encoding/base32"
	"errors"
	"expvar"
	"fmt"
	"regexp"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nats-io/nats.go/jetstream"
	openfga "github.com/openfga/go-sdk"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"

	. "github.com/openfga/go-sdk/client"
)

const (
	// cacheLookupConcurrency bounds how many NATS KV Get/Put calls run in
	// parallel when resolving a batch of tuples against the cache. A batch of
	// several hundred tuples run serially (one JetStream round-trip each, ~20ms
	// apiece) was directly responsible for double-digit-second access-check
	// latency; this trades a bounded amount of extra NATS load for wall-clock.
	cacheLookupConcurrency = 64

	// cacheOpConcurrency caps total in-flight JetStream KV operations for this
	// process, except the inv write in invalidate, which skips the budget
	// (see cacheOpSem).
	// cacheLookupConcurrency bounds one request's fan-out, but the
	// subscription layer admits subscriptionConcurrency (main.go; currently
	// 16) handlers at once, so per-request limits alone permit
	// cacheLookupConcurrency * subscriptionConcurrency (currently ~1,024)
	// simultaneous KV round-trips per pod. The cache bucket is single-replica
	// (see the chart's
	// nats-kv-bucket.yaml, which sets no replicas field), so every pod's cache
	// traffic funnels into one JetStream node; cluster-wide pressure is this
	// value times application.replicas (3 in prod). Sized at 2x
	// cacheLookupConcurrency so a couple of large batches still overlap fully
	// while that product stays reasonable for a single-node bucket.
	cacheOpConcurrency = 2 * cacheLookupConcurrency

	// maxRelationKeyBytes caps an `object#relation@user` relation key. The cache
	// key is "rel.", the model ID and ".", then the relation key's base32
	// encoding (at most 1,670 bytes), and a KV
	// direct get or put carries the key in the NATS subject, which the server
	// limits to its max_control_line (4,096 bytes by default); exceeding it
	// closes the connection. OpenFGA's per-field limits count characters, so
	// they alone do not bound the key's byte length.
	maxRelationKeyBytes = 1024
)

var (
	cacheHits      *expvar.Int
	cacheStaleHits *expvar.Int
	cacheMisses    *expvar.Int
	// cacheHigherConsistency counts checks sent to OpenFGA with
	// HIGHER_CONSISTENCY (bypassing its check cache) because a recent
	// invalidation marker applied to them. See withCheckCacheWindow.
	cacheHigherConsistency *expvar.Int
	// The key format (see cacheKey; it carries the authorization model ID) and the
	// last-invalidation marker semantics in this file are duplicated in
	// lfx-v2-indexer-service/internal/infrastructure/fgacache/keys.go and natskv.go.
	// Change them in both repos. The marker semantics must stay identical while
	// both services use the same cache. The key format may differ for a while:
	// each service then misses the other's entries and asks OpenFGA, so no answer
	// is wrong, and hits are shared again once both run the same format.
	// fga-sync seeds without a guard only because its tuple writes never overlap
	// (one consumer, MaxAckPending 1; see accessMutationConsumerConfig). Any other
	// writer seeding this bucket concurrently must skip its seed when another
	// invalidation lands during its write, as lfx-v2-indexer-service does.
	cacheKeyEncoder = base32.StdEncoding.WithPadding(base32.NoPadding)

	// modelIDPattern is the ULID form the OpenFGA SDK accepts for an
	// authorization model ID. A model ID is placed in the cache key, so it must
	// also hold no "." or other character a NATS subject token cannot carry.
	modelIDPattern = regexp.MustCompile(`^[0-7][0-9A-HJKMNP-TV-Z]{25}$`)

	// cacheWriteTimeout bounds one write-back or seed write to the shared cache.
	// modelFollowUpDelay is derived from it.
	cacheWriteTimeout = 5 * time.Second

	// cacheOpSem is the service-wide budget for JetStream KV operations. Every
	// KV Get/Put in this file acquires a slot before the round-trip and
	// releases it after, except the inv write in invalidate, which must never
	// wait behind a saturated cache. Held only around the KV call itself,
	// never across an OpenFGA call, so a slow BatchCheck cannot hold cache
	// capacity hostage.
	cacheOpSem = make(chan struct{}, cacheOpConcurrency)

	// writeBackCleanupTimeout bounds each step of removing an overtaken
	// write-back: the deletes, then the fallback marker write. Both steps
	// together, after the 10s handler deadline, must stay under the
	// caller's 15s request timeout.
	writeBackCleanupTimeout = 2 * time.Second
)

func init() {
	cacheHits = expvar.NewInt("cache_hits")
	cacheStaleHits = expvar.NewInt("cache_stale_hits")
	cacheMisses = expvar.NewInt("cache_misses")
	cacheHigherConsistency = expvar.NewInt("cache_higher_consistency")
}

// withCacheOpSlot runs fn while holding a slot in the service-wide KV budget
// (cacheOpSem). If ctx is canceled before a slot frees, fn is not run and
// ctx.Err() is returned; callers treat that the same as any other cache
// failure (fall through to OpenFGA, or skip a best-effort write), except
// getLastInvalidation, which returns it so CheckRelationships fails the
// request.
func withCacheOpSlot(ctx context.Context, fn func()) error {
	select {
	case cacheOpSem <- struct{}{}:
		defer func() { <-cacheOpSem }()
		fn()
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// cacheOutcomeKind classifies how a cacheLookupOutcome was resolved, so
// callers can tally hits/stale-hits/misses for tracing without re-deriving
// the classification from needsCheck and hitLine.
type cacheOutcomeKind int

const (
	cacheOutcomeMiss cacheOutcomeKind = iota
	cacheOutcomeHit
	cacheOutcomeStaleHit
)

// cacheLookupOutcome is the result of resolving a single tuple against the
// cache: either a ready-to-append response line, or a signal that the tuple
// still needs to be resolved via OpenFGA.
type cacheLookupOutcome struct {
	kind       cacheOutcomeKind
	needsCheck bool
	hitLine    []byte
	// staleBy names the marker that made a stale hit stale; empty otherwise.
	staleBy markerKind
	// recent is set by the caller when the check's invalidation marker is
	// young enough that OpenFGA's own check cache may still hold the pre-write
	// answer. It only matters when needsCheck is set. See
	// FgaService.withCheckCacheWindow.
	recent bool
}

// CacheLayer wraps the JetStream KV bucket and owns all cache operations:
// invalidation key management, staleness checks, per-tuple lookup, positive-
// entry seeding, and write-back after a BatchCheck. It has no knowledge of
// OpenFGA tuple semantics or the FGA client; callers supply pre-computed
// relation-key strings and BatchCheck results.
type CacheLayer struct {
	bucket INatsKeyValue
	// recovery is set when the bucket was missing at startup. Only invalidate
	// uses it: once the bucket exists, other replicas may cache results in it,
	// so this replica's writes must invalidate them. Reads stay disabled until
	// restart.
	recovery *bucketRecovery
	// fence stops write-backs and seeding while another authorization model is
	// announced. It is shared by every copy of the CacheLayer; nil means no
	// fencing.
	fence *modelFence
	// modelID is the authorization model this replica checks against. Entries
	// are keyed by it, because an answer under one model may be wrong under
	// another; without a well-formed one no entry is read or written.
	modelID string
}

// cacheKey returns the cache key of a relation key's answer under an
// authorization model.
func cacheKey(modelID, relationKey string) string {
	return "rel." + modelID + "." + cacheKeyEncoder.EncodeToString([]byte(relationKey))
}

// wellFormedModelID reports whether modelID has the form of an OpenFGA
// authorization model ID.
func wellFormedModelID(modelID string) bool {
	return modelIDPattern.MatchString(modelID)
}

// usesEntries reports whether this copy reads, writes back and seeds entries.
func (c CacheLayer) usesEntries() bool {
	return c.bucket != nil && wellFormedModelID(c.modelID)
}

// bucketRecovery binds the cache bucket on demand after it was missing at
// startup. It is shared by every copy of the CacheLayer that holds it.
type bucketRecovery struct {
	bind   func(context.Context) (INatsKeyValue, error)
	mu     sync.Mutex
	bucket INatsKeyValue
}

// get returns the bucket, binding it if needed. It returns a nil bucket and no
// error while the bucket does not exist. The bind runs outside the lock so a
// slow JetStream call does not queue concurrent writers; a duplicate bind is
// harmless. A "not found" result is never remembered, because the bucket can
// be created at any time.
func (r *bucketRecovery) get(ctx context.Context) (INatsKeyValue, error) {
	r.mu.Lock()
	bucket := r.bucket
	r.mu.Unlock()
	if bucket != nil {
		return bucket, nil
	}

	bucket, err := r.bind(ctx)
	switch {
	case errors.Is(err, jetstream.ErrBucketNotFound), err == nil && bucket == nil:
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("error binding to cache bucket: %w", err)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.bucket == nil {
		r.bucket = bucket
		logger.InfoContext(ctx, "cache bucket found; writes now invalidate the cache, reads stay disabled until restart")
	}
	return r.bucket, nil
}

// withoutCacheUse returns a copy that no longer reads from, writes back to or
// seeds the cache, but still writes invalidation markers to the same bucket. It
// reuses the missing-bucket mode: no bucket for lookups, a recovery handle that
// is already bound for invalidation.
func (c CacheLayer) withoutCacheUse() CacheLayer {
	if c.bucket == nil {
		return c
	}
	return CacheLayer{recovery: &bucketRecovery{bucket: c.bucket}, modelID: c.modelID}
}

// invalidationBucket returns the bucket invalidate writes to, or nil when no
// bucket exists.
func (c CacheLayer) invalidationBucket(ctx context.Context) (INatsKeyValue, error) {
	if c.bucket != nil || c.recovery == nil {
		return c.bucket, nil
	}
	return c.recovery.get(ctx)
}

// The key format and the last-invalidation marker semantics in this file are
// duplicated in lfx-v2-indexer-service/internal/infrastructure/fgacache/keys.go
// and natskv.go. While both services read or write the same cache they must
// stay identical. Change them in both repos and upgrade both services together.
// Seeding is safe here only because fga-sync's tuple writes never overlap; see
// the note on cacheKeyEncoder.
//
// invalidate writes the inv timestamp key. Any cached entry whose KV creation
// time predates this write is treated as stale on the next lookup. It is a
// no-op while no bucket exists.
// reason says why the write is global rather than scoped (one of the
// globalReason constants); it is recorded on the span, and logged unless the
// service is simply running in global mode.
func (c CacheLayer) invalidate(ctx context.Context, reason string) error {
	bucket, err := c.invalidationBucket(ctx)
	if err != nil || bucket == nil {
		return err
	}

	ctx, span := tracer.Start(ctx, "fga_sync.cache.invalidate",
		trace.WithAttributes(
			attribute.String("fga_sync.cache.invalidate.scope", invalidateScopeGlobal),
			attribute.Int("fga_sync.cache.invalidate.markers", 1),
			attribute.String("fga_sync.cache.invalidate.reason", reason),
		),
	)
	defer span.End()

	_, err = bucket.Put(ctx, "inv", []byte("1"))
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
		logger.With(errKey, err, "reason", reason).ErrorContext(ctx, "failed to write cache invalidation marker")
		return err
	}
	if reason != globalReasonModeGlobal {
		// Scoping was expected but a write fell back to the global marker:
		// worth an info line, since it widens what gets invalidated.
		logger.With("reason", reason).InfoContext(ctx, "wrote global cache invalidation marker")
	}
	return nil
}

// getLastInvalidation reads the inv key and returns its creation time, or the
// zero time when no invalidation has been recorded within the TTL window.
// The read holds a cacheOpSem slot; if ctx is done before one frees, it
// returns ctx.Err() without reaching the bucket. A nil bucket returns the zero
// time.
func (c CacheLayer) getLastInvalidation(ctx context.Context) (time.Time, error) {
	var lastInvalidation time.Time
	if c.bucket == nil {
		return lastInvalidation, nil
	}
	var entry jetstream.KeyValueEntry
	var err error
	if slotErr := withCacheOpSlot(ctx, func() { entry, err = c.bucket.Get(ctx, "inv") }); slotErr != nil {
		return time.Time{}, slotErr
	}
	switch {
	case err == jetstream.ErrKeyNotFound:
		// No invalidation in the TTL of the cache; all found cache entries are
		// valid. Keep the zero-value of lastInvalidation.
	case err != nil:
		return time.Time{}, err
	default:
		lastInvalidation = entry.Created()
	}
	return lastInvalidation, nil
}

// lookupEntry checks the KV cache for a single tuple check item. It never
// returns a Go error: a miss, a stale hit, or an unexpected KV error all
// set needsCheck so the tuple is forwarded to OpenFGA instead of dropped.
// A nil bucket or a missing or malformed model ID is treated as a miss.
func (c CacheLayer) lookupEntry(
	ctx context.Context,
	tuple ClientBatchCheckItem,
	cutoff invalidationCutoff,
) cacheLookupOutcome {
	if !c.usesEntries() {
		cacheMisses.Add(1)
		return cacheLookupOutcome{kind: cacheOutcomeMiss, needsCheck: true}
	}
	relationKey := tuple.Object + "#" + tuple.Relation + "@" + tuple.User
	key := cacheKey(c.modelID, relationKey)
	var entry jetstream.KeyValueEntry
	var errCache error
	if slotErr := withCacheOpSlot(ctx, func() {
		entry, errCache = c.bucket.Get(ctx, key)
	}); slotErr != nil {
		// The service-wide KV budget didn't free up before ctx was canceled;
		// treat this the same as any other cache miss so the tuple falls
		// through to OpenFGA.
		cacheMisses.Add(1)
		return cacheLookupOutcome{kind: cacheOutcomeMiss, needsCheck: true}
	}
	switch {
	case errCache == jetstream.ErrKeyNotFound:
		cacheMisses.Add(1)
		return cacheLookupOutcome{kind: cacheOutcomeMiss, needsCheck: true}
	case errCache != nil:
		// This is not expected (we would have exited early already on cache
		// errors when grabbing the invalidation timestamp), but log and treat
		// this single tuple as a miss rather than failing the whole request.
		logger.With(errKey, errCache).ErrorContext(ctx, "cache error; treating as miss")
		cacheMisses.Add(1)
		return cacheLookupOutcome{kind: cacheOutcomeMiss, needsCheck: true}
	}

	// Cache entry was found. If the cache entry is older than the invalidation
	// timestamp, skip it.
	if cutoff.at.After(entry.Created()) {
		logger.With(
			"relation_key", relationKey,
			"last_invalidation", cutoff.at,
			"marker_kind", string(cutoff.kind),
			"entry_created", entry.Created(),
			"entry_value", string(entry.Value()),
		).DebugContext(ctx, "cache stale hit")
		cacheStaleHits.Add(1)
		return cacheLookupOutcome{kind: cacheOutcomeStaleHit, needsCheck: true, staleBy: cutoff.kind}
	}

	logger.With(
		"relation_key", relationKey,
		"last_invalidation", cutoff.at,
		"entry_created", entry.Created(),
		"entry_value", string(entry.Value()),
	).DebugContext(ctx, "cache hit")
	cacheHits.Add(1)
	return cacheLookupOutcome{
		kind:    cacheOutcomeHit,
		hitLine: []byte(fmt.Sprintf("%s\t%s\n", relationKey, string(entry.Value()))),
	}
}

// seedPositiveEntries writes a trueString cache entry for each key, blocking
// until all writes complete (or time out). Callers must only pass keys for
// tuples that were successfully written to OpenFGA.
//
// seedPositiveEntries blocks until all cache writes complete, so by the time
// it returns the writes have either already happened or will never happen; no
// additional wait is needed by callers. It is called after cache invalidation
// so a stale seed cannot resurrect access a prior message had just revoked.
//
// Each write additionally waits on cacheOpSem, the service-wide JetStream KV
// budget shared with CheckRelationships. That only ever shortens how many
// writes run at once; it does not affect the wg.Wait() ordering guarantee
// above, since every goroutine below is still awaited regardless of whether
// it ran immediately or queued for a slot.
//
// It is a no-op when the bucket is nil or the model ID is missing or
// malformed; unlike invalidate, it never uses the recovered bucket.
func (c CacheLayer) seedPositiveEntries(ctx context.Context, cacheKeys []string) {
	if !c.usesEntries() || len(cacheKeys) == 0 {
		return
	}
	if c.fence.isBlocked() {
		cacheWriteBacksFenced.Add(int64(len(cacheKeys)))
		return
	}
	ctx, span := tracer.Start(ctx, "fga_sync.cache.seed",
		trace.WithAttributes(attribute.Int("fga_sync.cache.seed.keys", len(cacheKeys))),
	)
	defer span.End()

	var wg sync.WaitGroup
	for _, key := range cacheKeys {
		wg.Add(1)
		go func(key string) {
			defer wg.Done()
			timeoutCtx, cancel := context.WithTimeout(ctx, cacheWriteTimeout)
			defer cancel()

			//nolint:errcheck // Cache seeding is best-effort after a successful OpenFGA write.
			_ = withCacheOpSlot(timeoutCtx, func() {
				// Re-check: this write may have waited for a slot past a model
				// announcement and the follow-up flush.
				if c.fence.isBlocked() {
					cacheWriteBacksFenced.Add(1)
					return
				}
				_, _ = c.bucket.PutString(timeoutCtx, key, trueString)
			})
		}(key)
	}
	wg.Wait()
}

// buildResponseAndWriteBack assembles result lines from a BatchCheck response
// and fans out bounded-concurrency cache Puts for every non-error result. It
// appends to message (which may already contain cache-hit lines from a prior
// parallel lookup pass) and returns the extended slice.
//
// Cache write-backs are fanned out with bounded concurrency once the message
// is assembled. writeBack waits for them before this function returns, so they
// complete within the request's lifetime; the fan-out only bounds how many
// run at once, not whether the reply waits for them. With a nil bucket the
// result lines are still assembled and no write-backs are queued.
//
// before holds the invalidation cutoffs the cache lookup used, and scoped
// whether they include scoped markers; writeBack uses them to drop answers
// that an invalidation has overtaken.
func (c CacheLayer) buildResponseAndWriteBack(
	ctx context.Context,
	message []byte,
	result map[string]openfga.BatchCheckSingleResult,
	mapCorrelationIDToTuple map[string]ClientBatchCheckItem,
	before invalidationCutoffs,
	scoped bool,
) []byte {
	cachePuts := make([]func(context.Context), 0, len(result))
	cacheKeys := make([]string, 0, len(result))
	cachedItems := make([]ClientBatchCheckItem, 0, len(result))

	for correlationID, resp := range result {
		// This is the specific request tuple that the response corresponds to.
		req, ok := mapCorrelationIDToTuple[correlationID]
		if !ok {
			continue
		}
		relationKey := req.Object + "#" + req.Relation + "@" + req.User

		// Need a bool to handle whether or not a response should be cached.
		// This is needed since it may be an error and not a valid response, but
		// we still need to return not allowed and not cache it.
		shouldCache := true
		// Check if the response contains an error (e.g., timeout, deadline
		// exceeded) and skip caching/responding with error results.
		if resp.HasError() {
			checkErr := resp.GetError()
			logger.With(
				"correlation_id", correlationID,
				"relation_key", relationKey,
				"error_code", checkErr.GetInternalError(),
				"error_message", checkErr.GetMessage(),
			).WarnContext(ctx, "batch check returned error for tuple, skipping cache")
			shouldCache = false
		}

		allowed := strconv.FormatBool(resp.GetAllowed())

		// Append the result to our response message.
		message = append(message, []byte(relationKey+"\t"+allowed+"\n")...)

		// Queue the cache write, unless this replica's authorization model is
		// not the announced one: see modelFence.
		if shouldCache && c.usesEntries() && c.fence.isBlocked() {
			cacheWriteBacksFenced.Add(1)
		} else if shouldCache && c.usesEntries() {
			key := cacheKey(c.modelID, relationKey)
			allowedValue := allowed
			cacheKeys = append(cacheKeys, key)
			cachedItems = append(cachedItems, req)
			cachePuts = append(cachePuts, func(putParent context.Context) {
				if c.fence.isBlocked() {
					cacheWriteBacksFenced.Add(1)
					return
				}
				putCtx, cancel := context.WithTimeout(putParent, cacheWriteTimeout)
				defer cancel()
				if slotErr := withCacheOpSlot(putCtx, func() {
					if _, err := c.bucket.Put(putCtx, key, []byte(allowedValue)); err != nil {
						logger.With(errKey, err).ErrorContext(putCtx, "failed to cache relation")
					}
				}); slotErr != nil {
					logger.With(errKey, slotErr).ErrorContext(putCtx, "failed to cache relation")
				}
			})
		}
	}

	if len(cachePuts) > 0 {
		putCtx, putSpan := tracer.Start(ctx, "fga_sync.cache.write_back",
			trace.WithAttributes(attribute.Int("fga_sync.cache.write_back.puts", len(cachePuts))),
		)
		discarded, err := c.writeBack(putCtx, before, scoped, cachedItems, cachePuts, cacheKeys)
		putSpan.SetAttributes(attribute.Bool("fga_sync.cache.write_back.discarded", discarded))
		if err != nil {
			putSpan.RecordError(err)
		}
		putSpan.End()
	}

	return message
}

// writeBack runs the queued cache writes unless the cutoff of any written item
// has moved past before, and removes them if one moves while they run. An
// entry written after an invalidation looks fresh, so an answer from before a
// revocation would otherwise outlive it. It reports whether the answers were
// discarded, and the error of the marker write when removing them failed.
func (c CacheLayer) writeBack(
	ctx context.Context, before invalidationCutoffs, scoped bool,
	items []ClientBatchCheckItem, puts []func(context.Context), keys []string,
) (bool, error) {
	if c.invalidatedSince(ctx, before, scoped, items) {
		return true, nil
	}
	runBounded(ctx, len(puts), func(putCtx context.Context, i int) { puts[i](putCtx) })
	if !c.invalidatedSince(ctx, before, scoped, items) {
		return false, nil
	}
	return true, c.removeWriteBack(ctx, keys)
}

// invalidatedSince re-reads the markers before was built from and reports
// whether any item's cutoff has moved. A marker that cannot be read, now or
// when before was built, counts as moved: with no baseline, a revocation
// since the check started cannot be ruled out.
func (c CacheLayer) invalidatedSince(
	ctx context.Context, before invalidationCutoffs, scoped bool, items []ClientBatchCheckItem,
) bool {
	global, err := c.getLastInvalidation(ctx)
	if err != nil {
		return true
	}
	current := invalidationCutoffs{global: global}
	if scoped {
		current = c.loadInvalidationCutoffs(ctx, global, items)
	}
	for _, item := range items {
		was, now := before.cutoffFor(item), current.cutoffFor(item)
		if was.kind == markerKindUnreadable || now.kind == markerKindUnreadable || now.at.After(was.at) {
			return true
		}
	}
	return false
}

// removeWriteBack deletes written answers, and writes the marker only if a
// delete fails. Deleting comes first: a marker write here would make every
// other in-flight write-back discard its answers and could make it write the
// marker in turn. A delete skipped at the deadline counts as failed, and the
// marker write gets its own deadline so slow deletes cannot use it up.
func (c CacheLayer) removeWriteBack(ctx context.Context, keys []string) error {
	deleteCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), writeBackCleanupTimeout)
	defer cancel()
	var deleted atomic.Int64
	runBounded(deleteCtx, len(keys), func(_ context.Context, i int) {
		var err error
		slotErr := withCacheOpSlot(deleteCtx, func() { err = c.bucket.Delete(deleteCtx, keys[i]) })
		if slotErr == nil && err == nil {
			deleted.Add(1)
		}
	})
	if deleted.Load() == int64(len(keys)) {
		return nil
	}
	logger.WarnContext(ctx, "could not remove cache write-back overtaken by an invalidation; invalidating the cache")
	invCtx, invCancel := context.WithTimeout(context.WithoutCancel(ctx), writeBackCleanupTimeout)
	defer invCancel()
	return c.invalidate(invCtx, globalReasonWriteBackCleanup)
}

// runBounded calls fn for each index in [0, n), at most cacheLookupConcurrency
// at a time, and returns when all calls are done. Calls not yet started when
// ctx is done are skipped.
func runBounded(ctx context.Context, n int, fn func(context.Context, int)) {
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(cacheLookupConcurrency)
	for i := range n {
		g.Go(func() error {
			select {
			case <-gctx.Done():
			default:
				fn(gctx, i)
			}
			return nil
		})
	}
	//nolint:errcheck // every call returns nil; Wait only blocks until they finish.
	_ = g.Wait()
}
