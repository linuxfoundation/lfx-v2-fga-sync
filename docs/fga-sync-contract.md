<!-- Copyright The Linux Foundation and each contributor to LFX. -->
<!-- SPDX-License-Identifier: MIT -->

# OpenFGA Access Control Contract (Authoritative)

This is the **owner document** for the platform's FGA access sync envelope, generic
FGA NATS subjects, tuple format, cache behavior, and access-check semantics. Other
services link here rather than copy.

The platform uses ReBAC (Relationship-Based Access Control) via OpenFGA. Permissions
are stored as OpenFGA tuples and checked at query time by `lfx-v2-query-service` via
this service (`lfx-v2-fga-sync`).

## Generic Subjects (publishers should use these)

| Subject | Purpose | Reply |
| --- | --- | --- |
| `lfx.fga-sync.update_access` | Create/update access tuples for a resource | none; asynchronous |
| `lfx.fga-sync.delete_access` | Delete publisher-managed tuples for a resource | none; asynchronous |
| `lfx.fga-sync.member_put` | Add a user to a resource with one or more relations | none; asynchronous |
| `lfx.fga-sync.member_remove` | Remove specific or all relations for a user | none; asynchronous |
| `lfx.access_check.request` | Batch authorization check (used by query-service) | text body |
| `lfx.access_check.read_tuples` | Read all direct tuples for a user + object_type | JSON body |

Handlers are generic: **publishers do not need fga-sync code changes when adding a
new resource type that is defined in the OpenFGA model**. Use the generic
envelope below.

`update_access`, `delete_access`, `member_put`, and `member_remove` are
persisted together in the `fga-sync-events` JetStream stream and consumed in
one global order by a single shared durable consumer. Delivery is at least
once: successful processing is ACKed, proven local validation failures are
terminated, and every other error remains unacknowledged for bounded
server-managed redelivery. Publishers must not use request/reply for any of
these four subjects and an HTTP `X-Sync` option does not wait for OpenFGA
convergence. Access checks and tuple reads remain on core NATS.

Membership delivery carries the same guarantees as access mutations: durable,
at-least-once, ordered with the rest of the stream, and bounded to the retry
ladder below before max-delivery exhaustion. A `member_put` or `member_remove`
with a proven-invalid payload (missing `username`, missing `uid`, malformed
JSON, or wrong operation) is terminated immediately rather than retried.
`member_put` additionally terminates on an empty relation entry within the
array; `member_remove` does not — it silently drops empty relation entries
and, if none remain, removes all relations for that user (see the
`relations` row below). A terminated `member_remove` leaves the tuple(s) in
place — fga-sync does not repair or retry on the publisher's behalf, and
correcting the underlying data is the owning publisher's responsibility.

The durable consumer permits one globally pending message, attempts each
message at most seven times, and uses `2m`, `2m`, `5m`, `10m`, `15m`, and `30m`
backoff intervals. The final interval repeats, so authoritative max-delivery
exhaustion occurs after approximately 94 minutes. During that window one
transient failure blocks later access mutations across all resources by design.

The consumer is first created with `DeliverNewPolicy`. The production cutover
creates it only after the stream is verified empty, so no cutover message is
skipped. Ordinary service or NATS outages preserve the durable and resume its
stored cursor. If the durable state itself is lost, automatic recreation starts
at the current stream tail: retained pre-recreation history is not replayed or
purged, new messages process immediately without manual intervention, and the
skipped history expires under the 24-hour stream retention. This explicit
availability-over-completeness boundary prevents an older retained update from
recreating authorization after a later deletion. If deletion occurs while
replicas are running, `ErrConsumerDeleted` closes the affected `Consume()` loop;
fga-sync keeps unrelated handlers available and retries creation/binding every
two seconds until local consumption restarts.

lfx-v2-indexer-service can attach to the same durable consumer with identical
settings, so the one-pending-message order holds across both services while
they are attached. fga-sync stops creating and consuming the durable, and stops
subscribing to its max-delivery advisory, when `ACCESS_MUTATION_ENABLED=false`
(Helm: `application.accessMutation.enabled`). Turn it off only after the
indexer consumes the durable in that environment, and turn it back on before
turning the indexer's consumer off. The stream and the `fga-sync-cache` bucket
stay in this chart until fga-sync is retired.

A redelivered message that succeeds or is rejected also writes the global
invalidation marker, even when it had nothing to write: the indexer consumes the same
durable and may have applied it on an earlier delivery without invalidating.
If that marker write fails, the message is left for redelivery. First
deliveries are not flushed.

Max-delivery advisories received by a connected replica increment
`sync_max_deliver_exhausted` and are enriched from the retained stream message.
Phase 1 uses a best-effort core advisory subscription; external platform
monitoring must capture the same advisory subject when all replicas are
disconnected. Recovery is manual: the owning service must re-read current
database state and publish a fresh update or deletion. Never blindly replay an
exhausted full-state payload.

If OpenFGA remains unavailable or persistently misconfigured, each message can
occupy the one global slot until max-delivery exhaustion before the next
sequence advances. Continued publication may therefore outpace processing, and
messages can expire after 24 hours without being applied. Monitor max-delivery
advisories, consumer lag, and oldest-message age; recovery publishes fresh
authoritative state rather than replaying expired snapshots.

## Tuple Format

```text
{object_type}:{object_id}#{relation}@{user_type}:{user_id}
```

Examples:

- `project:proj-123#writer@user:alice`: alice is a writer on this project
- `project:proj-123#viewer@user:*`: anyone (public) can view this project
- `project:child-456#parent@project:parent-123`: parent-child hierarchy link
- `committee:abc#member@user:bob`: bob is a member of this committee

### Tuple-format rejection conditions

fga-sync rejects malformed envelopes before writing to OpenFGA, and the
subscription loop logs the returned error. None of the four generic sync
subjects send application replies; JetStream ACK/terminate/redeliver is the
only delivery signal. Agents debugging missing access should inspect service
logs and `/debug/vars`.

| Condition | Behavior |
| --- | --- |
| `username` missing/empty on `member_put` or `member_remove` | Terminated (proven invalid, not retried) |
| `uid` missing/empty on any sync operation | Terminated (proven invalid, not retried) |
| `relations` empty (`[]`) on `member_put` | Terminated (proven invalid, not retried) |
| `relations` contains an empty string entry on `member_put` | Terminated (proven invalid, not retried) |
| `relations` empty (`[]`) on `member_remove` | Removes ALL relations for that user (intentional) |
| `relations` contains an empty string entry on `member_remove` | Entry is silently dropped; remaining non-empty relations are removed, or ALL relations if none remain |
| `object_type` empty in envelope | Terminated (proven invalid, not retried) |
| Unknown `operation` value | Terminated (proven invalid, not retried) |
| `references` value with an empty `type` or empty `id` in `type:id` format | Message rejected |
| Tuple rejected by OpenFGA with `validation_error` | Invalid tuple is logged, removed from the batch, and the remaining batch is retried |
| Non-validation OpenFGA write/read error | Transient: message is left unacknowledged for redelivery, not terminated |

## Access Message Envelope: `GenericFGAMessage`

All generic sync subjects use this envelope:

```go
type GenericFGAMessage struct {
    ObjectType string      `json:"object_type"` // e.g. "committee"
    Operation  string      `json:"operation"`   // matches subject suffix
    Data       interface{} `json:"data"`
}
```

### `update_access` (create/update)

```json
{
  "object_type": "committee",
  "operation": "update_access",
  "data": {
    "uid": "resource-uuid",
    "public": false,
    "relations": {
      "writer": ["alice"],
      "auditor": ["bob"]
    },
    "references": {
      "project": ["parent-project-uuid"]
    },
    "exclude_relations": ["participant"]
  }
}
```

- `relations` is a full sync: any relation key not included is removed.
- `references` values can be bare UIDs (handler prepends the map key as the type
  prefix, e.g. `"project": ["abc"]` → `project:abc`) or full `type:uid` strings.
  Both are accepted.
- `references.project` produces tuple `committee:{committee_uid}#project@project:{project_uid}`,
  enabling permission inheritance from the parent project.
- `exclude_relations` lets a publisher manage some relations separately (e.g. members
  managed by a different subject). Those relations are left untouched.
- `"public": true` writes a `user:*` tuple on `viewer`. Object types that also define a
  `public` relation separate from `viewer` (e.g. `groupsio_mailing_list`, so a caller can
  check "is this list public" without matching existing writers/auditors/members of
  non-public lists) get that tuple the same way any other relation is written: the
  publisher includes `"public": ["*"]` in `relations` for public objects and omits it for
  private ones. There is no object-type-specific handling in this service — if the
  OpenFGA model for an object type doesn't define a `public` relation, OpenFGA rejects
  that tuple write. `writeAndDeleteTuplesBatch` logs "skipping invalid tuple and
  retrying batch write", drops the `public` tuple from the batch, and commits the rest
  — the request still succeeds overall, but the `public` tuple is silently dropped and
  **not retried later**. Any object synced during that window stays without `public`
  until its access message is published again.
  **Rollout note:** a publisher must not include `"public"` in `relations` for an object
  type until the OpenFGA model that type uses has had the `public` relation added and
  deployed (see `linuxfoundation/lfx-v2-helm#189` for the `groupsio_mailing_list` case) —
  deploy the model change first, then the publisher change. Objects synced before the
  model deploy will need their access message republished afterward to pick up `public`.
- Team-subject tuples are preserved when their relation name does not begin
  with `global_`. A `global_*` team relation is part of the publisher-managed
  full sync and is removed when omitted unless it appears in `exclude_relations`.

### `delete_access` (on resource delete)

```json
{
  "object_type": "committee",
  "operation": "delete_access",
  "data": {"uid": "abc-123-uuid"}
}
```

Removes publisher-managed OpenFGA tuples for that object while preserving
externally managed `team:*` grants on relations whose names do not begin with
`global_`. Team grants on `global_*` relations are publisher-managed and are
removed by `delete_access`.

### `member_put` / `member_remove`

```go
// Add member
GenericFGAMessage{ObjectType: "committee", Operation: "member_put",
    Data: map[string]interface{}{
        "uid": committeeUID, "username": "alice", "relations": []string{"member"},
        // optional: "mutually_exclusive_with": []string{"viewer"}
    }}

// Remove member (empty relations = remove all)
GenericFGAMessage{ObjectType: "committee", Operation: "member_remove",
    Data: map[string]interface{}{
        "uid": committeeUID, "username": "alice", "relations": []string{},
    }}
```

`member_put` is idempotent and supports `mutually_exclusive_with` for role transitions.
See `docs/client-guide.md` for the full reference and additional examples.

## Access Check Subjects (consumed by query-service)

### `lfx.access_check.request`

Multiple relationship checks, one per line; each formatted `object#relation@user`:

```text
project:7cad5a8d-19d0-41a4-81a6-043453daf9ee#writer@user:456
project:7cad5a8d-19d0-41a4-81a6-043453daf9ee#viewer@user:456
```

Reply is plain text, one line per check, tab-delimited `{request}\t{true|false}`.

**Order is not guaranteed** (cached results may be returned first); callers must
match on the request token, not by index.

Each line must meet OpenFGA's check-request limits, counted in characters:
`object` 2-256 with no whitespace, `relation` 1-50 with no `:`, `#`, `@` or
whitespace, and `user` 2-512 with no whitespace, where whitespace is space, tab,
newline, form feed or carriage return. A whole line may be at most 1,024 bytes,
which keeps the cache key inside the NATS subject length limit. A request with
any line that breaks these rules, or that has no `@` or `#`, gets the reply
`failed to extract check requests`. The reply does not repeat the line. OpenFGA
already rejects lines that break the field limits, and it fails the whole batch
when one item is invalid. The only lines newly rejected are those within the
field limits but over 1,024 bytes, which needs multi-byte characters: the
longest line of ASCII characters is 820 bytes.

### `lfx.access_check.read_tuples`

Returns all direct OpenFGA tuples for a given user and object type. Paginates internally.

```json
// Request
{"user": "user:auth0|alice", "object_type": "project"}

// Response success
{"results": ["project:uuid1#writer@user:auth0|alice"]}

// Response error
{"error": "failed to read tuples"}
```

## OpenFGA Model Boundaries

The authorization model lives in
`lfx-v2-helm/charts/lfx-platform/templates/openfga/model.yaml`. fga-sync does not
own model definitions; it only writes tuples that the model allows.

| Concern | Owner |
| --- | --- |
| Object types, relations, computed relations, hierarchical relations | `lfx-v2-helm` (model.yaml) |
| Generic sync handlers and tuple I/O | `lfx-v2-fga-sync` (this repo) |
| Per-resource emission rules (what relations a service sends) | Each resource service's `docs/fga-contract.md` |
| Heimdall `openfga_check` rules per HTTP verb/path | Each service's Helm chart `ruleset.yaml` |
| Runtime access checks (`lfx.access_check.request`) | `lfx-v2-fga-sync` answers them unless `ACCESS_CHECK_ENABLED=false`; `lfx-v2-indexer-service` also answers them, in the same queue group, when its `ACCESS_CHECK_ENABLED=true`; `lfx-v2-access-check` exposes an HTTP wrapper |

### Permission inheritance pattern in the model

```text
type project
  relations
    define parent: [project]
    define writer: [user] or writer from parent
    define auditor: [user] or writer or auditor from parent
    define viewer: [user:*] or auditor or auditor from parent

type committee
  relations
    define project: [project]
    define writer: writer from project
    define auditor: auditor from project
    define viewer: [user:*] or auditor from project
```

- A `writer` on a parent project is automatically a `writer` on all child projects.
- A `writer` on a project is automatically a `writer` on all its committees.
- Public resources use `user:*` (wildcard): the query-service bypasses the FGA check
  entirely and filters OpenSearch by `public: true` instead.

### Model evolution policy

- **Adding a new object type or relation**: edit `model.yaml` in `lfx-v2-helm` AND
  bump the model version (Argo redeploys the new model). Existing tuples remain valid
  for relations that still exist.
- **Renaming a relation**: breaking. All existing tuples for that relation become
  unreachable; coordinate a migration.
- **Removing an object type**: breaking. Tuples become orphaned. Delete via a
  `delete_access` pass before removing the type from the model.
- **Heimdall rules** must be updated in the same PR cycle as a new model object type.
  Without an `openfga_check` rule on the routes, the gateway will not enforce.

## Cache Behavior

fga-sync caches access check results in a NATS JetStream KV bucket (`fga-sync-cache`).

| Aspect | Detail |
| --- | --- |
| Cache key | `rel.{model-id}.{encoded-relation}`: the replica's authorization model ID (`OPENFGA_AUTH_MODEL_ID`, a 26-character ULID), then the base32-encoded (no padding) relation tuple, at most 1,670 bytes. An answer cached under one model is never read under another. A replica without a well-formed model ID reads and writes no entries but still writes invalidation markers. Keys written before this format have no model ID and are never read; they expire with the bucket's max age |
| Cache value | Raw text boolean: `true` or `false`; freshness uses the NATS KV entry timestamp |
| Invalidation | Writes bump `inv` (global) or, in `scoped` mode, narrower markers; see [Invalidation scoping](#invalidation-scoping). A cached entry older than any marker that applies to it is stale. A check's answers are not cached if a marker that applies to them moves while the check runs; if they were already written and cannot all be deleted, `inv` is bumped instead |
| Stale handling | Stale hits are counted separately at `/debug/vars` and then rechecked against OpenFGA |
| Fallback | Cache miss falls through to a direct OpenFGA query |
| `USE_CACHE=false` | Checks go straight to OpenFGA and their answers are not written back. Tuple writes still bump the invalidation markers and seed granted entries, so replicas that read the cache stay correct |

### Invalidation scoping

A cached result answers "does user U have relation R on object O", which OpenFGA
computes through the model (computed relations, inheritance such as
`writer from committee`, team membership). One tuple write can therefore change
many cache entries, which is why the default is a global `inv` bump. In `scoped`
mode fga-sync reads the authorization model it is configured with
(`OPENFGA_AUTH_MODEL_ID`) at startup, builds a dependency graph of relations, and
uses it to bump only the markers that can matter.

| Marker key | Written when | Makes stale |
| --- | --- | --- |
| `inv` | Any write that cannot be scoped safely | Every entry |
| `inv.t.{type}` | The written tuple's subject is not a single concrete user (a `user:*` wildcard, a userset such as `team:t#member`, or an object such as a parent project) | Every entry on each object type the tuple can affect, for all users |
| `inv.u.{type}.{base32(user)}` | The written tuple's subject is one concrete user and the tuple is not on a relation that a `X from relation` rewrite traverses | Entries for that user on each object type the tuple can affect |

`inv.model` is not an invalidation marker. It holds the ID of the authorization
model announced by the newest replica in `scoped` mode, and no lookup reads it
(so other cache consumers can ignore it). See
[Changing the authorization model](#changing-the-authorization-model).

The object types a tuple can affect are the transitive closure over the model:
the tuple's own `type#relation`, relations on the same type derived from it, and
relations on other types that inherit it through `X from parent` style rewrites,
repeated until nothing new is added. Removing a user as a `meeting#participant`
therefore stales that user's `meeting` and `meeting_attachment` checks but not
their `vote` or `project` checks, and other users' `meeting` checks stay cached.

A tuple on a relation that a rewrite traverses (the `parent` in `viewer from parent`)
is scoped by type even when its subject is a user, because that subject is the
object being traversed, not the user gaining access. The platform model has no such
relation that accepts a concrete user today, so this only matters if the model changes.

Writes fall back to the global `inv` when scoping cannot be proven safe: no model
graph (model failed to load or parse), an object type or relation the model does
not define, a tuple with a condition, a malformed object, or a scoped marker that
fails to write. A batch touching more than 32 (type, user) pairs folds user
markers into type markers.

Scoping does not change the cache key or the `inv` key. Per-object scoping is not
done: a marker covers every object of its type.

#### `INVALIDATION_MODE`

| Value | Writes | Lookups |
| --- | --- | --- |
| `global` (default) | Bump `inv` | Honor `inv` only |
| `read-scoped` | Bump `inv` | Honor `inv` and scoped markers |
| `scoped` | Scoped markers where safe, else `inv` | Honor `inv` and scoped markers |

Roll out in two steps: deploy `read-scoped` to every replica, then switch to
`scoped`. A replica that does not read scoped markers will serve a revoked grant
from cache until the entry's TTL if another replica writes only scoped markers.

Every other consumer of the shared cache must honor scoped markers before any
replica runs `scoped`. The indexer does not read cached checks; it bumps `inv`
and seeds entries, and since
[lfx-v2-indexer-service#107](https://github.com/linuxfoundation/lfx-v2-indexer-service/pull/107)
its seeds honor the scoped markers and `inv.model`. An indexer older than that
must have its shared cache disabled before any replica runs `scoped`, and kept
disabled during rollback until every scoped writer has drained and the `inv`
flush below has succeeded.

Roll back in the reverse order, one step at a time. Do not go straight from
`scoped` to `global`: a replica still on `scoped` keeps writing scoped markers
that a replica already on `global` ignores, so a revocation (or a grant that
should replace a cached denial) can be missed.

1. Move every replica to `read-scoped`. Wait until no replica is still running
   `scoped`, including in-flight writes. From here every write bumps `inv`.
2. Write any value to the `inv` key. This covers every access-changing write
   (grants as well as revocations) that was handled with scoped markers.
3. Move every replica to `global`.

#### Changing the authorization model

Replicas that share the cache bucket must compute the same invalidation scopes.
During an `OPENFGA_AUTH_MODEL_ID` change, an old-model replica may write markers
that miss a dependency only the new model has (for example a new
`viewer from committee` rewrite), and the relation exists in both models so the
global fallback does not trigger. In `scoped` mode the service guards against
this itself, and access checks keep being answered throughout:

1. A replica in `scoped` mode announces its model ID in `inv.model` at startup,
   whether or not its model graph loaded.
   - No marker, or one for an older model: it bumps `inv`, then writes the
     marker. The flush covers anything an old-model replica scoped before this
     one started. About 15 seconds later it bumps `inv` once more, to cover a
     write made between the flush and the marker. The marker goes last so it only
     ever means the flush completed; if the flush fails nothing is announced and
     the whole announcement is retried.
   - The same model: another replica already flushed and announced, so it only
     refreshes the marker. An ordinary pod restart does not flush the cache.
   - A newer model: it leaves the marker alone and writes globally. Model IDs are
     ULIDs, which sort by creation time, so an old-model pod that restarts
     mid-rollout cannot take the marker back. After a rollback to an older model,
     replicas stay on global writes until the marker expires (at most the bucket
     TTL).
   Every marker write is conditional on the revision just read, so a newer
   announcement that lands in between is never overwritten: the write conflicts
   and the marker is read again.
2. Before writing scoped markers, every replica reads `inv.model`. If it holds a
   different model ID, the write bumps `inv` instead (reason `model_mismatch`);
   if the read fails or times out, the write also bumps `inv` (reason
   `model_check_failed`). The fallback write has its own deadline. An old-model
   replica therefore writes globally as soon as the first new-model replica
   starts, and keeps doing so until it is replaced.
3. If a replica cannot record its announcement after 3 attempts, it logs an error
   and stops reading from and writing to the shared cache, because older
   replicas may keep scoping with an outdated graph. It still starts, answers
   access checks from OpenFGA, and still writes `inv` on tuple writes.

`inv.model` expires with the bucket TTL unless a replica on that model is running
(replicas renew it hourly), so a missing key means nobody has announced recently
and counts as a match. The guard only protects replicas that run this check:
roll out `read-scoped` everywhere first, as above, so no replica without it is
writing scoped markers. The `global` and `read-scoped` modes need nothing here,
because every write already bumps `inv`.

A model bump costs one global cache flush. The cache key includes the model ID,
so new-model replicas never read entries computed under the old model; the flush
remains because scoped markers that old-model replicas computed from their graph
can miss entries cached under another model, such as those a model cached before
a rollback returns to it.

**Replicas on a different model stop writing to the cache.** The cache key
carries the model, so answers an old-model replica writes back during the
rollout are never read by new-model replicas; this fence predates model-scoped
keys and is kept as a second guard. Each replica in
`scoped` mode re-reads `inv.model` every 2 seconds. While the marker
holds a different model ID, or cannot be read, it skips cache write-backs and
seeding (counted in `cache_write_backs_fenced`), re-checking just before each
write. It keeps serving access checks, from the cache where an entry is fresh and
from OpenFGA otherwise.

- **Lifting the fence.** A replica that has seen a different model stays fenced
  until the marker holds its own model ID again, even if the marker expires in
  the meantime. A replica that has never seen another model treats a missing
  marker as "nobody has announced". Replicas renew their own marker hourly, on a
  separate goroutine so a slow renewal cannot delay the poll, so it does not
  expire while a replica on that model is running. If the marker expires while a
  replica is fenced (for example after a rollback, once the replicas on the newer
  model are gone and nothing renews their marker), that replica announces its own
  model again: it flushes, creates the marker and lifts the fence. If a newer
  model announced in the meantime, it stays fenced.
- **What clears the gap.** Scoped markers an outdated replica wrote before its
  next poll, computed from its outdated graph, are covered by the follow-up
  flush, 15 seconds after the announcement. It is retried up to 3 times and logs
  an error if it gives up.
- **Answers across models.** Cache keys carry the model ID, so a new-model
  replica never reads an answer an old-model replica cached, including one
  written in the seconds before it noticed the announcement.

No manual `inv` write is needed after a model change once every replica runs this
version, with two exceptions. A replica running an older version does not fence,
so the first rollout that introduces this version still needs one `inv` write
after it has drained. And the follow-up flush runs in the announcing replica, so
if that replica exits within 15 seconds of announcing, or the follow-up gives up,
write `inv` once the rollout has drained. Model-scoped keys do not remove that
need: an old replica can still write a scoped marker, computed from its outdated
graph, just before it notices the announcement, and that marker can miss entries
the new model's replicas cached.

### OpenFGA's own check cache

OpenFGA can keep its own check-query cache (`checkQueryCache` in the platform
chart, 10s TTL). A tuple write does not invalidate it, so for up to that TTL a
check can still return the answer from before the write. fga-sync would then
store that answer as current, and it would be served until the entry expires or
a later marker makes it stale.

To close that gap without giving up OpenFGA's cache in general, a check that has
to go to OpenFGA is sent with `HIGHER_CONSISTENCY`, which skips OpenFGA's check
cache, when the invalidation marker that applies to it is younger than
`OPENFGA_CHECK_CACHE_WINDOW` (default `15s`: the 10s TTL plus margin for clock
skew and slow requests). Every other check, including every check that misses
the cache once the marker is older than the window, uses OpenFGA's cache as
before. Cache hits are never affected. Set the variable to `0` to turn this off,
and raise it if OpenFGA's check cache TTL is raised. An unreadable marker counts
as recent.

### Debugging cache behavior

- A stale hit is the cache correctly rejecting an entry older than a marker. It is
  not a wrong value being served. A wrong value cached as fresh (for example an
  answer taken from OpenFGA's own check cache just before a write) does not show
  in `cache_stale_hits`; look for an OpenFGA check log line with
  `datastore_query_count: 0` right after the write, and see
  "OpenFGA's own check cache" above.
- Counters at `/debug/vars`: `cache_hits`, `cache_misses`, `cache_stale_hits`,
  `cache_higher_consistency` (checks that skipped OpenFGA's check cache; divide
  by `cache_misses` + `cache_stale_hits` for the share),
  `cache_invalidations_global`, `cache_invalidations_scoped`,
  `cache_write_backs_fenced`. A high global count in
  `scoped` mode means writes are not being scoped; check the logs for
  `could not build model graph` and for writes with conditions or unknown relations.
- OTel spans for cache operations: `fga_sync.cache.lookup` (requested and
  hit/stale/miss counts for a `CheckRelationships` batch),
  `fga_sync.cache.write_back` (number of cache puts, and
  `fga_sync.cache.write_back.discarded` when an invalidation during the check
  dropped its answers), `fga_sync.cache.invalidate`
  (the invalidation marker writes), and `fga_sync.cache.seed` (number of seeded keys),
  nested under the `nats.process` consumer span for the message being handled.
  Traces are sampled (`OTEL_TRACES_SAMPLER_ARG`), so use ratios, not absolute counts.
- Span attributes that say what the cache is doing:
  - `fga_sync.cache.lookup` carries `fga_sync.cache.invalidation_mode` (the mode
    this replica runs) and, when a batch has stale hits,
    `fga_sync.cache.lookup.stale_hits.<kind>` where kind is the marker that made
    entries stale: `global` (the `inv` key), `type` (`inv.t.<type>`), `user`
    (`inv.u.<type>.<user>`) or `unreadable` (a marker read failed). A burst of
    `user` or `type` stale hits after a write is scoped invalidation working; a
    burst of `global` after a single write means that write was not scoped.
  - `fga_sync.cache.invalidate` carries `fga_sync.cache.invalidate.scope`
    (`scoped` or `global`) and `fga_sync.cache.invalidate.markers` (keys written).
    A global span also carries `fga_sync.cache.invalidate.reason`: `mode_global`
    (scoped writes are off), `no_graph`, `conditioned_tuple`, `malformed_object`,
    `unknown_relation`, `no_tuples`, `scoped_write_failed` (a scoped marker
    write failed and the write fell back to `inv`), or `write_back_cleanup` (a
    check's cache write-back was overtaken by an invalidation and could not be
    deleted).
- Log lines (info level, so they appear with `DEBUG=false`): at startup
  `cache invalidation mode configured` (with `mode` and `model_id`) and, in
  `scoped` mode, `model graph loaded; scoped cache invalidation enabled`; per
  write, `wrote scoped cache invalidation markers` (types and user-marker count) or
  `wrote global cache invalidation marker` with a `reason` when a write that should
  have been scoped was not. In `global` mode the per-write line is not logged.
  With `DEBUG=true`, each `cache stale hit` line also carries `marker_kind` and the
  `last_invalidation` time of that marker.
- If access checks return wrong/old results, look for `"cache invalidation failed"`
  in fga-sync logs. The `inv` key may have failed to bump.
- Manually invalidate by writing any value to the `inv` key in the `fga-sync-cache`
  bucket; this forces every cached entry to be treated as stale on next read.
- In `global` mode a successful write of any type re-invalidates everything. In
  `scoped` mode only the entries the model says can change are invalidated; to
  force a full flush write any value to `inv`.

## Publishing Access Messages (Go Code Example)

```go
msg := GenericFGAMessage{
    ObjectType: "sponsorship",
    Operation:  "update_access",
    Data: map[string]interface{}{
        "uid":    resource.UID,
        "public": resource.Public,
        "relations": map[string][]string{
            "writer": {"alice"},
        },
        "references": map[string][]string{
            "project": {resource.ProjectUID},
        },
    },
}

payload, err := json.Marshal(msg)
if err != nil {
    return err
}
if err := nc.Publish("lfx.fga-sync.update_access", payload); err != nil {
    return err
}
```

## Debugging Access Issues

When a user can't see a resource they should have access to, there are two root
causes. Check them in this order:

### 1. Indexing problem: document missing or stale in OpenSearch

Query OpenSearch directly:

```bash
curl "$OPENSEARCH_URL/lfx-resources/_search" -H 'Content-Type: application/json' -d '{
  "query": {"bool": {"must": [
    {"term": {"object_type": "committee"}},
    {"term": {"object_id": "<uid>"}},
    {"term": {"latest": true}}
  ]}},
  "_source": ["access_check_object", "access_check_relation", "public"]
}'
```

- No results → index message was never published or indexer failed to process it.
- Results but `access_check_object` empty → `IndexingConfig` was missing or malformed.
  See `lfx-v2-indexer-service/docs/indexer-contract.md`.
- Fix: trigger a no-op update on the resource to republish both NATS messages.

### 2. Permissions problem: FGA tuple missing or wrong

Check existing tuples:

```bash
fga tuple read --object committee:<uid>
```

Common causes:

- `update_access` NATS message never published (check resource service logs for
  publish errors).
- Wrong `references` in the access message (wrong parent project UID).
- User's LFID in the JWT doesn't match the username stored in the tuple.
- Member payload was missing `username` or `uid`. fga-sync terminates
  `member_put` and `member_remove` immediately in this case rather than
  retrying; a terminated message never reaches OpenFGA, so no tuple is
  written or removed. Fixing the publisher and republishing corrected data is
  the only recovery path — see LFXV2-2907 for the publisher-side root cause
  and its ownership of the fix.
- Cache is stale. In `global` mode any successful OpenFGA write re-invalidates; in
  `scoped` mode only affected entries do, so manually write to the `inv` KV key to
  flush everything.

### Auditing recent tuple changes

For a quick view of recent OpenFGA writes/deletes across the store, run the
`list-tuple-changes` CLI from this repo:

```bash
go run ./scripts/audit/list-tuple-changes -since 1h -type committee
```

See `scripts/audit/list-tuple-changes/README.md` for flags (`-since`, `-type`,
`-all-pages`) and example output.

## FGA Contract: Per-Service Documentation

Services that follow the FGA contract pattern keep a `docs/fga-contract.md` at the
root of their repo. This is the authoritative reference for that service's object
types, message schemas, operations, relations, and trigger conditions, derived
directly from the source code.

**Read this before writing or modifying FGA message construction for an existing
service.** It tells you what subjects are used, what payload shape is expected, and
what conditions cause messages to be rejected or skipped by OpenFGA validation.

**Update it in the same PR as any FGA messaging change.** The doc must stay in sync
with the code.

The [committee-service](https://github.com/linuxfoundation/lfx-v2-committee-service/blob/main/docs/fga-contract.md)
is the reference implementation of this pattern. Use it as a template when adding a
contract to a new service.

For a full index of all services and their FGA object types, see
`docs/fga-protected-types.md`.
