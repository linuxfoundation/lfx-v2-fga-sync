// Copyright The Linux Foundation and each contributor to LFX.
// SPDX-License-Identifier: MIT

// Package main provides the fga-sync service entry point and supporting types.
package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/linuxfoundation/lfx-v2-fga-sync/pkg/constants"
	"github.com/nats-io/nats.go/jetstream"
	openfga "github.com/openfga/go-sdk"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"

	. "github.com/openfga/go-sdk/client"
)

// Note: fga.go uses a dot-import for the OpenFGA SDK client package so that
// SDK types are available unqualified within this file. Handlers in other
// files use the qualified client.ClientTupleKey{} form instead.

const (
	// trueString is used for cache values representing allowed access.
	trueString = "true"

	// fgaHTTPMaxIdleConns and fgaHTTPMaxIdleConnsPerHost raise how many idle
	// connections the OpenFGA HTTP client keeps ready, well above Go's
	// http.DefaultTransport default (MaxIdleConnsPerHost: 2). Every request
	// goes to the same OpenFGA host, so under this service's concurrent
	// access-check load the default pool churned through TCP/TLS handshakes
	// instead of reusing connections. fgaHTTPMaxConnsPerHost additionally
	// caps the number of simultaneously active connections to that host,
	// which http.DefaultTransport otherwise leaves unbounded.
	fgaHTTPMaxIdleConns        = 100
	fgaHTTPMaxIdleConnsPerHost = 64
	fgaHTTPMaxConnsPerHost     = 64

	// fgaHTTPTimeout bounds every outbound OpenFGA HTTP request. The OpenFGA
	// SDK applies no request timeout of its own when a custom HTTPClient
	// isn't supplied (its fallback is http.DefaultClient, which has none);
	// this service supplies its own client (see connectFga) to configure the
	// connection pool above, and fgaHTTPTimeout must set the deadline
	// explicitly or the request is completely unbounded. Kept below
	// accessCheckHandlerTimeout so a hung OpenFGA call cannot itself be the
	// sole reason the handler deadline trips uninformatively.
	fgaHTTPTimeout = 8 * time.Second

	// batchCheckMaxParallelRequests caps how many outbound HTTP requests a
	// single BatchCheck call can fan out (the SDK chunks large batches into
	// ClientMaxBatchSize-sized requests and defaults to 10-way parallelism
	// per call). subscriptionConcurrency (main.go) is derived from this
	// constant and fgaHTTPMaxConnsPerHost as
	// fgaHTTPMaxConnsPerHost / batchCheckMaxParallelRequests, so that the
	// worst case of every concurrent handler fanning out
	// batchCheckMaxParallelRequests requests at once
	// (subscriptionConcurrency * batchCheckMaxParallelRequests) fits within
	// the connection pool; changing this constant changes that derived
	// handler concurrency too, so keep the two aligned rather than treating
	// either as independently tunable. A value of 1 would fully serialize
	// each BatchCheck call's outbound requests, one at a time, rather than
	// fanning them out; query-service's MaxPageSize (1000) means a single
	// batch can chunk into ~20 requests, and fully serializing those all
	// but guarantees hitting accessCheckHandlerTimeout on the largest
	// pages. 4 keeps the burst multiplier well under the SDK default (10)
	// while cutting a fully-serialized 20-chunk batch from 20 rounds to 5;
	// that's 2.5x more rounds than the SDK default's 2, so a max-size batch
	// needs to average ~2s or less per chunk to stay inside
	// accessCheckHandlerTimeout. It does not itself guarantee staying within
	// the timeout budget for a 1000-item batch — that budget is still
	// enforced by fgaHTTPTimeout/accessCheckHandlerTimeout, and a batch that
	// large will legitimately time out rather than hang indefinitely.
	// Revisit once production tracing gives real batch-size and latency
	// data.
	batchCheckMaxParallelRequests int32 = 4
)

// fgaHTTPClient returns the *http.Client connectFga hands to the OpenFGA SDK:
// fgaHTTPTransport's pool wrapped in OpenTelemetry instrumentation, bounded
// by fgaHTTPTimeout. Split out from connectFga so a test can assert on the
// constructed client directly instead of only on the transport.
func fgaHTTPClient() *http.Client {
	return &http.Client{
		Transport: otelhttp.NewTransport(fgaHTTPTransport()),
		Timeout:   fgaHTTPTimeout,
	}
}

// fgaHTTPTransport returns an *http.Transport matching http.DefaultTransport
// except for a connection pool sized for this service's OpenFGA call volume.
func fgaHTTPTransport() *http.Transport {
	defaultTransport, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		defaultTransport = &http.Transport{}
	}
	transport := defaultTransport.Clone()
	transport.MaxIdleConns = fgaHTTPMaxIdleConns
	transport.MaxIdleConnsPerHost = fgaHTTPMaxIdleConnsPerHost
	transport.MaxConnsPerHost = fgaHTTPMaxConnsPerHost
	return transport
}

// INatsKeyValue is a NATS KV interface needed for the FgaService cache layer.
type INatsKeyValue interface {
	Get(ctx context.Context, key string) (jetstream.KeyValueEntry, error)
	Put(context.Context, string, []byte) (uint64, error)
	PutString(context.Context, string, string) (uint64, error)
	Delete(ctx context.Context, key string, opts ...jetstream.KVDeleteOpt) error
	// Create and Update are the revision-checked writes. They return
	// jetstream.ErrKeyExists when the key exists or has moved on from revision.
	Create(ctx context.Context, key string, value []byte, opts ...jetstream.KVCreateOpt) (uint64, error)
	Update(ctx context.Context, key string, value []byte, revision uint64) (uint64, error)
}

// FgaService coordinates FGA authorization checks and tuple synchronization.
// It composes TupleStore (raw FGA I/O) and CacheLayer (JetStream KV caching)
// and exposes delegate methods for all I/O concerns so callers need only one
// type. The SyncObjectTuples and CheckRelationships methods are implemented
// here because they orchestrate both subsystems.
//
// Construct with newFgaService; do not use struct literals in new code.
type FgaService struct {
	store        TupleStore
	cache        CacheLayer
	useCache     bool
	invalidation invalidationConfig
	// checkCacheWindow is how long after an invalidation marker a check that
	// has to go to OpenFGA asks it to skip its own check cache. Zero disables
	// it. See withCheckCacheWindow.
	checkCacheWindow time.Duration
}

const (
	// checkCacheWindowEnv names the environment variable that sets the window
	// withCheckCacheWindow takes. It is a Go duration such as "15s"; "0"
	// disables the behavior.
	checkCacheWindowEnv = "OPENFGA_CHECK_CACHE_WINDOW"

	// defaultCheckCacheWindow covers OpenFGA's check-query cache TTL (10s in the
	// platform chart) plus margin for clock skew between this service and the
	// KV server and for slow requests.
	defaultCheckCacheWindow = 15 * time.Second
)

// checkCacheWindowFromEnv reads checkCacheWindowEnv. An unset value uses
// defaultCheckCacheWindow; so does a value that is not a non-negative
// duration, because the window only ever narrows a staleness the service
// otherwise accepts, so failing open to the default is the safer outcome.
func checkCacheWindowFromEnv() time.Duration {
	raw := os.Getenv(checkCacheWindowEnv)
	if raw == "" {
		return defaultCheckCacheWindow
	}
	window, err := time.ParseDuration(raw)
	if err != nil || window < 0 {
		logger.With("value", raw).Warn("invalid " + checkCacheWindowEnv + "; using " + defaultCheckCacheWindow.String())
		return defaultCheckCacheWindow
	}
	return window
}

// withCheckCacheWindow returns a copy of the service that, for a check whose
// applicable invalidation marker is younger than window, asks OpenFGA for
// HIGHER_CONSISTENCY so the answer does not come from OpenFGA's own check
// cache. A tuple write invalidates this service's cache but not OpenFGA's, so
// for as long as OpenFGA's check cache TTL, OpenFGA can still return the
// answer from before the write, and the cache would then store it as current.
// Pick a window that covers OpenFGA's check cache TTL with some margin; zero
// disables the behavior.
func (s FgaService) withCheckCacheWindow(window time.Duration) FgaService {
	s.checkCacheWindow = window
	return s
}

// needsHigherConsistency reports whether a check whose applicable
// invalidation marker has the given time must skip OpenFGA's check cache. A
// marker with no time (never invalidated) does not. A marker in the future is
// the stale-everything cutoff used for unreadable markers, which also does.
func (s FgaService) needsHigherConsistency(cutoff time.Time) bool {
	return s.checkCacheWindow > 0 && !cutoff.IsZero() && time.Since(cutoff) < s.checkCacheWindow
}

// withInvalidation returns a copy of the service that scopes cache
// invalidation per mode. graph may be nil, in which case writes stay global
// whatever the mode.
func (s FgaService) withInvalidation(mode invalidationMode, graph *modelGraph) FgaService {
	s.invalidation = invalidationConfig{mode: mode, graph: graph}
	return s
}

// invalidationPlan decides which cache markers a write must bump. It is the
// global plan unless scoped writes are enabled and the model graph can vouch
// for a narrower one.
func (s FgaService) invalidationPlan(
	writes []ClientTupleKey,
	deletes []ClientTupleKeyWithoutCondition,
) invalidationPlan {
	if !s.invalidation.writesScoped() {
		if s.invalidation.mode == invalidationScoped {
			return globalPlanFor(globalReasonNoGraph)
		}
		return globalPlanFor(globalReasonModeGlobal)
	}
	plan := s.invalidation.graph.planInvalidation(tupleRefs(writes, deletes))
	if !plan.global {
		plan.modelID = s.invalidation.modelID
	}
	return plan
}

// withModelGuard returns a copy of the service whose scoped writes check the
// announced authorization model against modelID, and whose cache entries are
// keyed by it.
func (s FgaService) withModelGuard(modelID string) FgaService {
	s.invalidation.modelID = modelID
	s.cache.modelID = modelID
	return s
}

// announceModel announces the service's authorization model to the shared
// cache and, when that flushed it, schedules one more flush shortly after. It
// does nothing unless the service runs in scoped mode with a model ID, whether
// or not the graph loaded: a replica without a graph writes globally itself,
// but older replicas still need to learn a new model exists. A failed attempt
// is retried; errOutdatedModel is not.
func (s FgaService) announceModel(ctx context.Context) error {
	if s.invalidation.mode != invalidationScoped || s.invalidation.modelID == "" {
		return nil
	}
	var err error
	for attempt := 0; attempt < modelAnnounceAttempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(modelAnnounceRetryDelay):
			}
		}
		var flushed bool
		flushed, err = s.cache.announceModel(ctx, s.invalidation.modelID)
		if err == nil {
			if flushed {
				s.cache.followUpFlush(ctx, modelFollowUpDelay)
			}
			return nil
		}
		if errors.Is(err, errOutdatedModel) {
			return err
		}
		logger.With(errKey, err, "model_id", s.invalidation.modelID, "attempt", attempt+1).
			WarnContext(ctx, "could not announce authorization model")
	}
	return err
}

// withModelFence returns a copy of the service that stops writing to the shared
// cache while the announced authorization model differs from its own, and keeps
// checking. It does nothing unless the service runs in scoped mode with a model
// ID and a cache bucket.
func (s FgaService) withModelFence(ctx context.Context) FgaService {
	if s.invalidation.mode != invalidationScoped || s.invalidation.modelID == "" || s.cache.bucket == nil {
		return s
	}
	cache, modelID := s.cache, s.invalidation.modelID
	fence := &modelFence{announceAgain: func(announceCtx, runCtx context.Context) error {
		flushed, err := cache.announceModel(announceCtx, modelID)
		if err == nil && flushed {
			cache.followUpFlush(runCtx, modelFollowUpDelay)
		}
		return err
	}}
	fence.refresh(ctx, s.cache.bucket, s.invalidation.modelID)
	go fence.watch(ctx, s.cache.bucket, s.invalidation.modelID, modelFenceInterval, modelMarkerKeepAliveInterval)
	s.cache.fence = fence
	return s
}

// announceModelOrDegrade announces the model and returns the service to use
// from then on. If a newer model is already announced, this replica is the
// outdated one: it writes globally, keeps reading from the cache, and stops
// writing to it (see modelFence). If the announcement could not be recorded
// after retries, older replicas may keep scoping with an outdated graph, so this
// replica stops reading from and writing to the shared cache entirely and
// writes globally. Access checks keep working in both cases, answered by
// OpenFGA directly when not by the cache.
func (s FgaService) announceModelOrDegrade(ctx context.Context) FgaService {
	err := s.announceModel(ctx)
	switch {
	case err == nil:
		return s.withModelFence(ctx)
	case errors.Is(err, errOutdatedModel):
		logger.WarnContext(ctx, "a newer authorization model has been announced; invalidating globally")
		return s.withModelFence(ctx).withInvalidation(s.invalidation.mode, nil)
	default:
		logger.With(errKey, err).Error(
			"could not announce authorization model; shared cache disabled for this replica, invalidating globally")
		s = s.withInvalidation(s.invalidation.mode, nil)
		s.useCache = false
		s.cache = s.cache.withoutCacheUse()
		return s
	}
}

// recordLookupOutcomes sets the hit, stale-hit, miss and higher-consistency counts on a
// fga_sync.cache.lookup span. Stale hits are also broken down by the marker
// that caused them, so a burst can be told apart as a scoped write (type or
// user marker) or a global one. higherConsistency is the number of checks
// routed to the higher-consistency path at lookup time; the
// cache_higher_consistency counter only counts those actually sent.
func recordLookupOutcomes(
	span trace.Span, hits, staleHits, misses, higherConsistency int, staleByKind map[markerKind]int,
) {
	span.SetAttributes(
		attribute.Int("fga_sync.cache.lookup.hits", hits),
		attribute.Int("fga_sync.cache.lookup.stale_hits", staleHits),
		attribute.Int("fga_sync.cache.lookup.misses", misses),
	)
	if higherConsistency > 0 {
		span.SetAttributes(attribute.Int("fga_sync.cache.lookup.higher_consistency", higherConsistency))
	}
	for _, kind := range staleMarkerKinds {
		if n := staleByKind[kind]; n > 0 {
			span.SetAttributes(attribute.Int("fga_sync.cache.lookup.stale_hits."+string(kind), n))
		}
	}
}

// newFgaService creates a FgaService with the given FGA client, JetStream KV
// cache bucket, and cache-enabled flag.
func newFgaService(client IFgaClient, cacheBucket INatsKeyValue, useCache bool) FgaService {
	return FgaService{
		store:    TupleStore{client: client},
		cache:    CacheLayer{bucket: cacheBucket},
		useCache: useCache,
	}
}

// connectFga initializes the global shared fgaClient connection. This demo
// does not use or support authentication.
func connectFga() (IFgaClient, error) {
	fgaURL := os.Getenv("OPENFGA_API_URL")
	fgaStoreID := os.Getenv("OPENFGA_STORE_ID")
	fgaAuthModelID := os.Getenv("OPENFGA_AUTH_MODEL_ID")
	if fgaURL == "" {
		return nil, fmt.Errorf("OPENFGA_API_URL must be set")
	}
	if fgaStoreID == "" {
		return nil, fmt.Errorf("OPENFGA_STORE_ID must be set")
	}
	if fgaAuthModelID == "" {
		return nil, fmt.Errorf("OPENFGA_AUTH_MODEL_ID must be set")
	}
	fgaClient, err := NewSdkClient(&ClientConfiguration{
		ApiUrl:               fgaURL,
		StoreId:              fgaStoreID,
		AuthorizationModelId: fgaAuthModelID,
		HTTPClient:           fgaHTTPClient(),
	})
	if err != nil {
		return nil, err
	}
	return FgaAdapter{OpenFgaClient: *fgaClient}, nil
}

// ── Delegate methods ──────────────────────────────────────────────────────────
//
// These methods forward to TupleStore for callers (handlers, tests) that hold
// only a FgaService. Write-path delegates also invalidate the cache after a
// successful OpenFGA write.

// ReadObjectTuples fetches all direct relationships for a given object.
func (s FgaService) ReadObjectTuples(ctx context.Context, object string) ([]openfga.Tuple, error) {
	return s.store.ReadObjectTuples(ctx, object)
}

// ReadUserTuples fetches all direct relationships for a given user across all
// objects of the specified type.
func (s FgaService) ReadUserTuples(ctx context.Context, user, objectType string) ([]openfga.Tuple, error) {
	return s.store.ReadUserTuples(ctx, user, objectType)
}

// ListObjectsByUserAndRelation finds all objects of a specific type that have
// a given relation to a user.
func (s FgaService) ListObjectsByUserAndRelation(
	ctx context.Context,
	objectType, relation, user string,
) ([]string, error) {
	return s.store.ListObjectsByUserAndRelation(ctx, objectType, relation, user)
}

// WriteAndDeleteTuples writes and/or deletes the given tuples to/from OpenFGA,
// batching at 100 ops/request, then invalidates the cache. It returns the
// tuple strings of any write tuples OpenFGA rejected as invalid.
//
// Cache invalidation happens even when the store returns an error: a
// multi-batch run may have committed earlier batches to OpenFGA before the
// failure, so skipping invalidation on a partial success would leave cache
// entries fresh for tuples that now exist in the store. The inv bump is cheap
// and a spurious invalidation is far safer than serving stale auth results.
//
// Invalidation uses an independent short-lived context derived with
// context.WithoutCancel so that a canceled or deadline-exceeded parent context
// (e.g. from a batch-2 timeout after batch-1 committed) cannot prevent the
// inv key from being written. Without this, a canceled ctx would cause
// bucket.Put to return immediately, leaving cached entries from committed
// writes fresh until some later successful mutation bumps inv.
func (s FgaService) WriteAndDeleteTuples(
	ctx context.Context,
	writes []ClientTupleKey,
	deletes []ClientTupleKeyWithoutCondition,
) ([]string, error) {
	skipped, storeErr := s.store.WriteAndDeleteTuples(ctx, writes, deletes)
	// Invalidate whenever there was anything to write/delete — even on error —
	// to cover partial multi-batch commits (see doc comment above).
	if len(writes) > 0 || len(deletes) > 0 {
		// Use a detached context with a short deadline so a canceled parent
		// (e.g. expired deadline after batch 1 committed) cannot block the Put.
		invCtx, invCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer invCancel()
		if err := s.cache.applyInvalidation(invCtx, s.invalidationPlan(writes, deletes)); err != nil {
			// Log but don't fail; the write result is already determined.
			logger.With(errKey, err).WarnContext(ctx, "cache invalidation failed")
		}
	}
	return skipped, storeErr
}

// WriteTuples writes the given tuples to OpenFGA and invalidates the cache.
func (s FgaService) WriteTuples(ctx context.Context, tuples []ClientTupleKey) error {
	_, err := s.WriteAndDeleteTuples(ctx, tuples, nil)
	return err
}

// DeleteTuples deletes the given tuples from OpenFGA and invalidates the cache.
func (s FgaService) DeleteTuples(ctx context.Context, tuples []ClientTupleKeyWithoutCondition) error {
	_, err := s.WriteAndDeleteTuples(ctx, nil, tuples)
	return err
}

// WriteTuple writes a single tuple to OpenFGA using simple string parameters.
func (s FgaService) WriteTuple(ctx context.Context, user, relation, object string) error {
	tuple := ClientTupleKey{User: user, Relation: relation, Object: object}
	return s.WriteTuples(ctx, []ClientTupleKey{tuple})
}

// DeleteTuple deletes a single tuple from OpenFGA using simple string parameters.
func (s FgaService) DeleteTuple(ctx context.Context, user, relation, object string) error {
	tuple := ClientTupleKeyWithoutCondition{User: user, Relation: relation, Object: object}
	return s.DeleteTuples(ctx, []ClientTupleKeyWithoutCondition{tuple})
}

// GetTuplesByUserAndObject returns all tuples for a specific user on a given object.
func (s FgaService) GetTuplesByUserAndObject(ctx context.Context, user, object string) ([]ClientTupleKey, error) {
	return s.store.GetTuplesByUserAndObject(ctx, user, object)
}

// GetTuplesByRelation returns tuples for a specific object filtered by relation.
func (s FgaService) GetTuplesByRelation(ctx context.Context, object, relation string) ([]openfga.Tuple, error) {
	return s.store.GetTuplesByRelation(ctx, object, relation)
}

// DeleteTuplesByUserAndObject deletes all tuples for a specific user and
// object, reading first to discover which relations exist.
func (s FgaService) DeleteTuplesByUserAndObject(ctx context.Context, user, object string) error {
	tuples, err := s.store.GetTuplesByUserAndObject(ctx, user, object)
	if err != nil {
		return err
	}
	tuplesWithoutConditions := make([]ClientTupleKeyWithoutCondition, 0, len(tuples))
	for _, tuple := range tuples {
		tuplesWithoutConditions = append(
			tuplesWithoutConditions,
			ClientTupleKeyWithoutCondition{User: tuple.User, Relation: tuple.Relation, Object: tuple.Object},
		)
	}
	return s.DeleteTuples(ctx, tuplesWithoutConditions)
}

// ── Coordinator methods ───────────────────────────────────────────────────────
//
// These methods orchestrate both TupleStore and CacheLayer to implement
// higher-level behaviors.

// getRelationsMap converts the desired relations slice into a key→tuple map,
// filling in any empty Object fields and skipping relations for other objects.
func (s FgaService) getRelationsMap(object string, relations []ClientTupleKey) (map[string]ClientTupleKey, error) {
	relationsMap := make(map[string]ClientTupleKey)
	for _, relation := range relations {
		switch {
		case relation.Object == "":
			relation.Object = object
		case relation.Object != object:
			// Not expected to happen, but ensure this function only syncs
			// relationships for a single object at a time.
			continue
		}
		// OpenFGA uses a composite key for tuples of the form
		// "project:acme#writer@user:alice", so our "relation@user" map key
		// should be similarly safe (no need for content escaping).
		key := relation.Relation + "@" + relation.User
		relationsMap[key] = relation
	}
	return relationsMap, nil
}

// SyncObjectTuples synchronizes the OpenFGA tuples for an object to match the
// desired relations. It reads current tuples, diffs them against the desired
// state, writes new ones, deletes stale ones, invalidates the cache, then
// seeds positive cache entries for the newly written user-relation tuples.
func (s FgaService) SyncObjectTuples(
	ctx context.Context,
	object string,
	relations []ClientTupleKey,
	excludeRelations ...string,
) (
	writes []ClientTupleKey,
	deletes []ClientTupleKeyWithoutCondition,
	err error,
) {
	relationsMap, err := s.getRelationsMap(object, relations)
	if err != nil {
		return nil, nil, err
	}

	// Create a map of relations to exclude from deletion
	excludeMap := make(map[string]bool)
	for _, rel := range excludeRelations {
		excludeMap[rel] = true
	}

	tuples, err := s.store.ReadObjectTuples(ctx, object)
	if err != nil {
		return nil, nil, err
	}

	// Iterate over the effective OpenFGA tuples and compare them against the
	// desired state of relationships passed as a function argument. Any matches
	// seen are removed from "map" version of the desired relationships. Any live
	// tuples not requested are added to the "deletes" list for the batch-write
	// request, assuming they are not in the excluded relations list.
	// Any tuples for "user:<principal>" are added to a NATS message for
	// a subsequent notify-after-invalidation.
	for _, tuple := range tuples {
		// See comment on our map key format earlier in this function.
		key := tuple.Key.Relation + "@" + tuple.Key.User
		_, match := relationsMap[key]
		switch match {
		case true:
			// Desired state matches current state. Remove the match from "desired
			// state" since we won't need to write/insert it.
			delete(relationsMap, key)
			if isUser := strings.HasPrefix(tuple.Key.User, "user:") && tuple.Key.User != constants.UserWildcard; isUser {
				// Save this for a later user-access notification.
				msg := fmt.Sprintf("%s#%s@%s\ttrue\n", tuple.Key.Object, tuple.Key.Relation, tuple.Key.User)
				logger.With("message", msg).DebugContext(ctx, "will send user access notification")
			}
		case false:
			// Check if this relation should be excluded from deletion
			if excludeMap[tuple.Key.Relation] {
				logger.With(
					"user", tuple.Key.User,
					"relation", tuple.Key.Relation,
					"object", object,
				).DebugContext(ctx, "skipping deletion of excluded relation")
				continue
			}
			// Preserve externally managed team grants. Relations prefixed with
			// global_ are publisher-managed and must remain removable by sync.
			if strings.HasPrefix(tuple.Key.User, constants.ObjectTypeTeam) &&
				!strings.HasPrefix(tuple.Key.Relation, "global_") {
				logger.With(
					"user", tuple.Key.User,
					"relation", tuple.Key.Relation,
					"object", object,
				).DebugContext(ctx, "skipping deletion of team member grant tuple")
				continue
			}
			logger.With(
				"user", tuple.Key.User,
				"relation", tuple.Key.Relation,
				"object", object,
			).DebugContext(ctx, "will delete relation in batch write")
			deletes = append(deletes, ClientTupleKeyWithoutCondition{
				User: tuple.Key.User, Relation: tuple.Key.Relation, Object: object,
			})
		}
	}

	// Any remaining relationships in the "map" version of the desired state are
	// new (not found in live OpenFGA) and therefore will be added to the "write"
	// list for the batch-write request. cacheKeysByTuple is keyed by the same
	// tuple-string format OpenFGA reports for a rejected write, so a tuple
	// skipped during invalid-tuple recovery can be excluded from seeding below.
	cacheKeysByTuple := make(map[string]string, len(relationsMap))
	for _, relation := range relationsMap {
		logger.With(
			"user", relation.User,
			"relation", relation.Relation,
			"object", object,
		).DebugContext(ctx, "will add relation in batch write")
		writes = append(writes, relation)
		if isUser := strings.HasPrefix(relation.User, "user:"); isUser {
			// Seed any (direct) user relationships to the cache after this
			// function returns (after the invalidation cache write, if there is
			// one). Only user relationships are written, because we don't support
			// explicit querying of resource-parent relationships (or similar)
			// which don't resolve back to a user.
			relationKey := relation.Object + "#" + relation.Relation + "@" + relation.User
			// A longer key would put the NATS subject over the server's
			// control-line limit. Access checks reject such lines, so the entry
			// could never be read anyway.
			if len(relationKey) <= maxRelationKeyBytes {
				cacheKeysByTuple[relationKey] = cacheKey(s.cache.modelID, relationKey)
			}
		}
	}

	// Escape early if there is nothing to write or delete.
	if len(writes) == 0 && len(deletes) == 0 {
		return writes, deletes, nil
	}

	// Use the shared write-and-cache-invalidate delegate.
	skippedWrites, err := s.WriteAndDeleteTuples(ctx, writes, deletes)
	if err != nil {
		return writes, deletes, err
	}

	// A tuple OpenFGA rejected as invalid and skipped was never stored, even
	// though the overall batch succeeded; do not seed a false-positive cache
	// entry for it.
	for _, tupleStr := range skippedWrites {
		delete(cacheKeysByTuple, tupleStr)
	}

	cacheKeys := make([]string, 0, len(cacheKeysByTuple))
	for _, cacheKey := range cacheKeysByTuple {
		cacheKeys = append(cacheKeys, cacheKey)
	}
	s.cache.seedPositiveEntries(ctx, cacheKeys)
	return writes, deletes, nil
}

func (s FgaService) readsCacheEntries() bool {
	return s.useCache && s.cache.usesEntries()
}

// CheckRelationships uses OpenFGA to determine multiple relationships in
// bulk for any relationships not found in the cache.
func (s FgaService) CheckRelationships(ctx context.Context, tuples []ClientCheckRequest) ([]byte, error) {
	if len(tuples) == 0 {
		return nil, nil
	}

	// Preallocate our response slice based on an expected relation size of 80
	// bytes each.
	message := make([]byte, 0, 80*len(tuples))

	tuplesToCheck := make([]ClientBatchCheckItem, 0) // list of tuples to check in OpenFGA if not in cache
	// recentToCheck is the subset of those whose invalidation marker is young
	// enough that OpenFGA's own check cache may still hold the pre-write
	// answer; they are checked with HIGHER_CONSISTENCY. See withCheckCacheWindow.
	recentToCheck := make([]ClientBatchCheckItem, 0)
	tupleItems := make([]ClientBatchCheckItem, 0, len(tuples))
	for _, tuple := range tuples {
		tupleItems = append(tupleItems, ClientBatchCheckItem{
			User:     tuple.User,
			Relation: tuple.Relation,
			Object:   tuple.Object,
		})
	}

	// With the cache disabled the write-back has no invalidation read to guard
	// against, so answers are not written back.
	writeBack := CacheLayer{}
	var cutoffs invalidationCutoffs
	if !s.readsCacheEntries() {
		// Cache disabled, or it reads no entries without a well-formed model
		// ID; all tuples go straight to OpenFGA.
		tuplesToCheck = append(tuplesToCheck, tupleItems...)
	} else {
		writeBack = s.cache
		// Get the most recent cache invalidation. Only read when the cache is
		// enabled: the read holds a cacheOpSem slot, and its result is unused
		// otherwise.
		lastInvalidation, err := s.cache.getLastInvalidation(ctx)
		if err != nil {
			return nil, err
		}

		// Resolve every tuple against the cache concurrently rather than one
		// sequential NATS KV round-trip at a time — a batch of several hundred
		// tuples serially was the dominant cost in slow access checks. Each
		// lookup writes to its own index, so no synchronization is needed
		// beyond the errgroup itself. The pass below preserves input order
		// only for cache hits; lines for tuples that fall through to OpenFGA
		// are appended by buildResponseAndWriteBack in map-iteration order,
		// so overall response order is not guaranteed and callers must not
		// rely on it.
		lookupCtx, lookupSpan := tracer.Start(ctx, "fga_sync.cache.lookup",
			trace.WithAttributes(
				attribute.Int("fga_sync.cache.lookup.requested", len(tupleItems)),
				attribute.String("fga_sync.cache.invalidation_mode", s.invalidation.mode.String()),
			),
		)

		cutoffs = invalidationCutoffs{global: lastInvalidation}
		if s.invalidation.readsScoped() {
			cutoffs = s.cache.loadInvalidationCutoffs(lookupCtx, lastInvalidation, tupleItems)
		}
		outcomes := make([]cacheLookupOutcome, len(tupleItems))
		g, gctx := errgroup.WithContext(lookupCtx)
		g.SetLimit(cacheLookupConcurrency)
		for i, tuple := range tupleItems {
			g.Go(func() error {
				cutoff := cutoffs.cutoffFor(tuple)
				outcomes[i] = s.cache.lookupEntry(gctx, tuple, cutoff)
				outcomes[i].recent = s.needsHigherConsistency(cutoff.at)
				return nil
			})
		}
		// lookupEntry never returns an error itself, so this only ever
		// reflects context cancellation, which none of the goroutines trigger.
		if waitErr := g.Wait(); waitErr != nil {
			logger.With(errKey, waitErr).ErrorContext(ctx, "cache lookup fan-out returned an error")
		}

		var hits, staleHits, misses int
		staleByKind := make(map[markerKind]int)
		for i, outcome := range outcomes {
			switch outcome.kind {
			case cacheOutcomeHit:
				hits++
			case cacheOutcomeStaleHit:
				staleHits++
				staleByKind[outcome.staleBy]++
			default:
				misses++
			}
			if outcome.needsCheck {
				if outcome.recent {
					recentToCheck = append(recentToCheck, tupleItems[i])
				} else {
					tuplesToCheck = append(tuplesToCheck, tupleItems[i])
				}
				continue
			}
			message = append(message, outcome.hitLine...)
		}
		recordLookupOutcomes(lookupSpan, hits, staleHits, misses, len(recentToCheck), staleByKind)
		lookupSpan.End()
	}

	// If we have no tuples to check, return the cached message.
	if len(tuplesToCheck) == 0 && len(recentToCheck) == 0 {
		if len(message) < 1 {
			// This shouldn't happen (tuples was non-empty, so tuplesToCheck should
			// only be empty if we appended cache-hits to message), but it's a
			// sanity test before applying the len(message)-1 slice range.
			return nil, errors.New("batch check cached-built message empty")
		}
		// Trim the last newline and return.
		return message[:len(message)-1], nil
	}

	// Check everything that wasn't in the cache. The two groups are checked one
	// after the other so one logical call still stays within the connection
	// budget (see batchCheckMaxParallelRequests).
	scoped := s.invalidation.readsScoped()
	message, err := checkAndWriteBack(ctx, writeBack, cutoffs, scoped, message, tuplesToCheck, s.store.batchCheck)
	if err != nil {
		return nil, err
	}
	// Counted here, not at lookup, so a failure of the ordinary batch above
	// does not count checks that were never sent.
	cacheHigherConsistency.Add(int64(len(recentToCheck)))
	message, err = checkAndWriteBack(
		ctx, writeBack, cutoffs, scoped, message, recentToCheck, s.store.batchCheckHigherConsistency,
	)
	if err != nil {
		return nil, err
	}

	if len(message) < 1 {
		// This shouldn't happen (*batchResp was checked for ==0 above with an
		// early return, so there must have been at least one loop iteration), but
		// it's a sanity test before applying the len(message)-1 slice range.
		return nil, errors.New("batch check response message empty")
	}

	// Trim the last newline and return.
	return message[:len(message)-1], nil
}

// checkAndWriteBack runs one BatchCheck over items with the given check
// function, appends the result lines to message and queues the cache
// write-backs. It is a no-op for an empty items slice.
func checkAndWriteBack(
	ctx context.Context,
	writeBack CacheLayer,
	cutoffs invalidationCutoffs,
	scoped bool,
	message []byte,
	items []ClientBatchCheckItem,
	check func(context.Context, ClientBatchCheckRequest) (*openfga.BatchCheckResponse, error),
) ([]byte, error) {
	if len(items) == 0 {
		return message, nil
	}

	// Add correlation IDs to the tuples to check.
	// Increment each correlation ID by 1, starting from 1.
	mapCorrelationIDToTuple := make(map[string]ClientBatchCheckItem, len(items))
	for idx := range items {
		correlationID := fmt.Sprintf("%d", idx+1)
		items[idx].CorrelationId = correlationID
		mapCorrelationIDToTuple[correlationID] = items[idx]
	}

	batchResp, err := check(ctx, ClientBatchCheckRequest{Checks: items})
	if err != nil {
		return nil, err
	}

	if batchResp == nil || batchResp.Result == nil || len(*batchResp.Result) == 0 {
		return nil, errors.New("batch check response was nil or empty")
	}

	// Assemble result lines and fan out cache write-backs.
	return writeBack.buildResponseAndWriteBack(
		ctx, message, *batchResp.Result, mapCorrelationIDToTuple, cutoffs, scoped,
	), nil
}

// ExtractCheckRequests extracts the check requests from our binary message
// payload format, which is a newline-delineated list of the format
// `object#relation@user`. One invalid line fails the whole request (see
// parseCheckRequest), as OpenFGA fails a whole batch check on one invalid
// item.
func (s FgaService) ExtractCheckRequests(payload []byte) ([]ClientCheckRequest, error) {
	checkRequests := make([]ClientCheckRequest, 0)

	lines := bytes.Split(payload, []byte("\n"))
	for _, line := range lines {
		if len(line) == 0 {
			continue
		}

		checkRequest, err := s.parseCheckRequest(line)
		if err != nil {
			return nil, err
		}

		logger.With(
			"object", checkRequest.Object,
			"relation", checkRequest.Relation,
			"user", checkRequest.User,
		).Debug("parsed check request")

		checkRequests = append(checkRequests, *checkRequest)
	}

	return checkRequests, nil
}

// parseCheckRequest parses a single check request from the format
// `object#relation@user`. It rejects any line OpenFGA would reject (see
// validateCheckField) and any line over maxRelationKeyBytes, before the line
// can reach the cache or OpenFGA. Errors never include the line.
func (s FgaService) parseCheckRequest(line []byte) (*ClientCheckRequest, error) {
	if len(line) > maxRelationKeyBytes {
		return nil, fmt.Errorf("invalid check request: line is %d bytes, limit is %d", len(line), maxRelationKeyBytes)
	}

	// Split the user from the object and relation.
	var firstPart, userPart []byte
	var found bool
	if firstPart, userPart, found = bytes.Cut(line, []byte("@")); !found {
		return nil, errors.New("invalid check request: missing @")
	}

	// Split the object and relation.
	var objectPart, relationPart []byte
	if objectPart, relationPart, found = bytes.Cut(firstPart, []byte("#")); !found {
		return nil, errors.New("invalid check request: missing #")
	}

	// Create the check request.
	checkRequest := &ClientCheckRequest{
		User:     string(userPart),
		Relation: string(relationPart),
		Object:   string(objectPart),
	}

	if err := validateCheckField("object", checkRequest.Object, 2, 256, openfgaWhitespace); err != nil {
		return nil, err
	}
	if err := validateCheckField("relation", checkRequest.Relation, 1, 50, openfgaWhitespace+":#@"); err != nil {
		return nil, err
	}
	if err := validateCheckField("user", checkRequest.User, 2, 512, openfgaWhitespace); err != nil {
		return nil, err
	}

	return checkRequest, nil
}

// openfgaWhitespace is the set OpenFGA's `\s` matches (Go RE2): narrower than
// unicode.IsSpace, which would also reject vertical tab and Unicode spaces
// that OpenFGA accepts.
const openfgaWhitespace = "\t\n\f\r "

// validateCheckField applies one OpenFGA CheckRequestTupleKey field rule
// (openfga/api openfga_service.proto): a length in characters, as OpenFGA's
// regular expressions count, and characters the field may not contain. The
// limits must equal OpenFGA's; stricter ones would reject checks OpenFGA
// answers today.
func validateCheckField(name, value string, minChars, maxChars int, disallowed string) error {
	if n := utf8.RuneCountInString(value); n < minChars || n > maxChars {
		return fmt.Errorf("invalid check request: %s is %d characters, allowed %d-%d", name, n, minChars, maxChars)
	}
	if strings.ContainsAny(value, disallowed) {
		return fmt.Errorf("invalid check request: %s contains a disallowed character", name)
	}
	return nil
}

// ── Span helpers ──────────────────────────────────────────────────────────────

// fgaStatusCoder is implemented by all OpenFGA SDK API error types. It exposes
// the HTTP response status code so callers can distinguish client (4xx) from
// server (5xx) failures without importing concrete SDK error types.
type fgaStatusCoder interface {
	ResponseStatusCode() int
}

// fgaIs4xx returns true when err is an OpenFGA SDK API error with a 4xx HTTP
// status code. These represent expected client-side conditions (bad request,
// auth, not found) and must not be recorded as span errors.
func fgaIs4xx(err error) bool {
	var sc fgaStatusCoder
	return errors.As(err, &sc) && sc.ResponseStatusCode() >= 400 && sc.ResponseStatusCode() < 500
}

// recordSpanError records err on the active span and marks it errored,
// unless err represents an OpenFGA 4xx (expected client-side) condition.
func recordSpanError(ctx context.Context, err error) {
	if fgaIs4xx(err) {
		return
	}
	span := trace.SpanFromContext(ctx)
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
}
