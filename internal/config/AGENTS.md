# internal/config — change guide

`internal/config` loads and composes `pack.toml` / `city.toml`: pack
imports, patches, rig overrides, provider resolution, and validation. It is
the machinery beneath the **Pack** primitive and the universal activation
mechanism (capabilities activate from section presence — no capability
flags). Architecture: `engdocs/architecture/config.md`.

## Workflow topology is not fresh worker demand

Pool demand counts, controller demand, and hook claims must all exclude
expanded workflow roots, scopes, and specs even when they retain a route.
Keep never-expanded root-only workflows executable for compatibility, and
keep already-owned workflow anchors available for continuation. Update the
shell count and Go predicates together; otherwise an unclaimable latch can
continually wake replacement workers.

## Generated prompt queries stay compact

Prompt renderers emit `gc hook query <tier>` for generated work queries; routing
policy stays in the shared query builders behind that command. Custom
`work_query` commands remain caller-owned. Query discovery is read-only;
`gc hook --claim --json` owns atomic acquisition. Keep prime, startup and lint
rendering aligned.

## Dispatch holds use the reserved `hold:` namespace

`hold:mayor` and `hold:external` are the only supported values, but
route-scoped demand, hook serving, and route recovery must treat any
`hold:<reason>` label as parked, except the released labels
(`beadmeta.DispatchHoldReleasedLabels`: `hold:cleared`, which `bd set-state
<id> hold=cleared` leaves behind and cannot remove). A hold added beside a
released label still parks the bead. Keep the native predicates
(`beadmeta.HasDispatchHold`), the generated jq filters and the serve rules'
`ExcludeLabelPrefixExceptions` aligned;
`TestGoPredicateAndGeneratedQueryAgreeRowByRow` pins the rendered program.
Assigned ownership accounting remains hold-transparent.

## Adding agent config fields

When adding a field to `config.Agent`, also add it to `AgentPatch` and
`AgentOverride`, wire it into the shared merge body `applyAgentMutation` (in
`internal/config/patch.go`) — and, for the rig-override path, copy it in
`AgentOverride.toAgentPatch` — and, if the field is a slice/map/pointer,
deep-copy it in `Agent.Clone` (`internal/config/config.go`). All four are
test-guarded, so a missed field fails the build: `TestAgentFieldSync` (struct
field sets), `TestApplyAgentPatchCoversAllFields` /
`TestApplyAgentOverrideCoversAllFields` (merge + `toAgentPatch`
completeness), and `TestAgentCloneIsDeep` (clone deepness). Both patch and
rig override share `applyAgentMutation`, and the pack-load cache
(`deepCopyAgents`) shares `Agent.Clone`.

Pool expansion does **not** share `Agent.Clone`: `deepCopyAgent` in
`cmd/gc/pool.go` hand-copies each field into a fresh `config.Agent`. Add the
new field there too; `TestDeepCopyAgentCoversAllFields` (`cmd/gc/pool_test.go`)
fails if you miss it.

## Adding rig config fields

When adding a field to `config.Rig`, also add the corresponding optional
field to `RigPatch` and wire the merge into `applyRigPatch` so layered
configs (fragments, patches) can override it. No field-sync test exists for
Rig today; the patch path must be checked manually.

Exception: `federation` and `namespace` (`internal/config/rig_federation.go`)
are deliberately absent from `RigPatch`. They decide which rows of a shared
bead store the city may act on, so only the rig's own `[[rigs]]` entry may set
them; a pack-level patch must not be able to drop the guard. Their checks run
in `ValidateRigFederation` on every load and in `ValidateRigFederationLayout`
beside each `ValidateRigs` call. Unlike `ValidateRigs`, a layout failure on
reload is a refusal (`tryReloadConfig`), not a warning: a running city must
not adopt a config that start would refuse.

## Adding `.gc/site.toml` fields

`.gc/site.toml` holds machine-local bindings and may carry tables this binary
does not model, so writers never re-encode `SiteBinding` wholesale. Each
writer passes `persistSiteBinding` a patch that touches only the keys it owns
(`setSiteWorkspaceIdentity`, `setSiteRigBindings`); everything else
round-trips. When adding a field to `SiteBinding` or `RigSiteBinding`, register
its TOML key in `siteBindingKeyOwners` / `rigSiteBindingKeyOwners` and patch it
only in that owning writer. `TestSiteBindingFieldsHaveWriterOwner` fails on an
unregistered field.

## Explicit pack configuration validation

Only `gc config show --validate` runs pack doctors with `config_validate = true`.
Both doctor manifest forms validate `config_validate_formulas` as unique,
nonempty pack-supplied names, requiring the opt-in when names are supplied.
Ordinary config loading/show and startup do not execute this extension.

Supply the invocation's already-resolved config, including overlays and explicit
empty overrides, plus compiled declarations for every configured rig/requested
name. Capture contributing formula bytes through the compiler's actual Source
reads; never claim complete provenance from search paths or later rereads.
Compilation errors remain per-entry input for pack applicability decisions.

The versioned stdin contract and `GC_CONFIG_VALIDATION=1` belong only to explicit
validation. Ordinary pack doctor checks, warm-up checks and fixes strip that
reserved marker. Scripts retain policy and the 0/1/2+ diagnostic protocol;
errors fail explicit validation, warnings remain advisory, and fixes/gates are
never dispatched by validation. Bound each diagnostic subprocess.

## Implicit agents carry no prompt_template

`InjectImplicitAgents` leaves `PromptTemplate` empty. The startup prompt of an
implicit agent's session is chosen in `cmd/gc` by `startupPromptTemplate`
through `primeBuiltinPromptFile`; do not stamp a core-pack asset path in config.

## Default lifecycle recovery

`on_death` reopens assigned in-progress work. Existing `gc.run_target` and
`gc.routed_to` values survive unchanged, and routed work is unassigned for
reclaim. When both route fields are absent, only an expanded pool member
(`Agent.PoolName != ""`) may backfill `gc.run_target` with its pool name and
release ownership. A singleton keeps its assignee on reopened work so its
stable identity can reclaim it through the assigned-ready query. Never
invent a pool route from a singleton's qualified name. This applies to both
durable and ephemeral work.

## Provider skill sinks

`ProviderSpec.SkillVendors` inherits as a presence-aware list: nil falls back
to the provider family; an explicit empty list disables sinks. Preserve that
distinction through chain folding, provider patches and pack-cache copies.
Sink names and vendor validation belong to `materialize.ProviderSinks` (config
cannot import materialize); startup/reload validates declarations alongside
skill collisions. Every materialization and doctor path uses that resolver,
including live sessions whose persisted provider is a wrapper name.
