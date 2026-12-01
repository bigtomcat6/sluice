# Model-compatible provider selection

User-authorized scope: remove the route provider allow-list, expose every saved
provider supporting the current public model, retain independent target-group
and explicit failover policies, and update validation and continuation together.

## Configuration and compatibility

Private router document version 4 removes `links[].providers`. Readers accept
versions 1–3; their old lists no longer restrict routing. Every accepted config
mutation writes version 4, with an explicit `target_groups` array. Older binaries
reject version 4 rather than silently applying older selection semantics. No DB
migration is needed. V4 documents with no groups preserve an omitted groups
array; grouped documents and legacy v2/v3 retain the old omission guard.
Do not migrate or restart the user's live instance here.

The v3 control config accepts the deprecated optional link `providers` field for
older clients, but ignores it when saving. Config GET omits that field; new GUI
PUTs omit it too.
Strict types, unknown-field rejection, revision guards and credential boundaries
remain intact. Providers and models remain explicit saved declarations.

## Routing

Compile each route's current upstreams from every saved provider supporting its
current public model, in saved-provider order. Preserve a still-compatible
current selection; use the existing alignment/no-account behavior otherwise.
Manual selection requires a saved provider supporting the current model.

Groups still own their member/rule/default decisions. Each referenced member
must exist and support the route's current model, without a second membership
test against a route list. Group changes do not change failover policy.

Failover stays explicit, ordered, at most three configured candidates and at most
two attempts under the existing status/commit/cancel/deadline rules. Enabled
candidates must be saved providers supporting the current model (not all route
models); keep the existing two-candidate minimum. Disabled policies may retain
saved candidates without requiring current-model compatibility. A model switch
that invalidates an enabled policy is rejected atomically until the user edits
or disables that policy.

## Continuation

Keep existing TTL, failed-continuation and credential-revocation behavior. A
durable provider/model pair remains routable while the route still declares that
model and the saved provider still supports it, irrespective of old route-list
or current group membership. Provider deletion or loss of that model forces the
existing switch path. In-flight routes and attempt plans remain frozen.
For a retained older model, filter configured backups against that actual model
before any credential resolution or dispatch. Do not switch public models during
failover. Preserve completion ownership/CAS and inflight accounting.

## GUI and verification

Remove route target-list editing, addition/removal summaries and group-member
insertion into route lists. Preserve model-list editing and target-group member
editing. Failover choices use saved providers supporting the current model.
Old local drafts' removeProviders intent is discarded.

Regression coverage: missing/empty legacy lists cannot hide compatible providers;
manual and atomic selections; group members outside old lists; current-model-only
backup validation; retained old-model backup filtering; TTL boundaries, removal,
credential revocation and concurrent completion; GET/PUT upgrade and strict wire
validation; GUI choices, drafts and group/failover independence. Use isolated,
offline fixtures, then the repository Core and GUI gates. No live provider calls,
installation, release, push or commit is authorized by this task.
