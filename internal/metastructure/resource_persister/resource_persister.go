// © 2025 Platform Engineering Labs Inc.
//
// SPDX-License-Identifier: FSL-1.1-ALv2

package resource_persister

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"

	"ergo.services/ergo/act"
	"ergo.services/ergo/gen"

	"github.com/platform-engineering-labs/formae/internal/constants"
	"github.com/platform-engineering-labs/formae/internal/datastore"
	"github.com/platform-engineering-labs/formae/internal/metastructure/actornames"
	"github.com/platform-engineering-labs/formae/internal/metastructure/discovery"
	"github.com/platform-engineering-labs/formae/internal/metastructure/forma_command"
	"github.com/platform-engineering-labs/formae/internal/metastructure/generator_update"
	"github.com/platform-engineering-labs/formae/internal/metastructure/messages"
	"github.com/platform-engineering-labs/formae/internal/metastructure/patch"
	"github.com/platform-engineering-labs/formae/internal/metastructure/policy_update"
	"github.com/platform-engineering-labs/formae/internal/metastructure/resource_update"
	"github.com/platform-engineering-labs/formae/internal/metastructure/stack_update"
	"github.com/platform-engineering-labs/formae/internal/metastructure/target_update"
	"github.com/platform-engineering-labs/formae/internal/metastructure/transformations"
	"github.com/platform-engineering-labs/formae/internal/metastructure/util"
	pkgmodel "github.com/platform-engineering-labs/formae/pkg/model"
	"github.com/platform-engineering-labs/formae/pkg/plugin"
	pkgresource "github.com/platform-engineering-labs/formae/pkg/plugin/resource"
)

// ResourcePersister is an actor responsible for persisting resource updates to the datastore.
// It handles storing resources, targets, and stacks based on successful resource operations.
type ResourcePersister struct {
	act.Actor

	datastore               datastore.Datastore
	persistValueTransformer transformations.ResourceTransformer
	discoveryEnabled        bool
}

func NewResourcePersister() gen.ProcessBehavior {
	return &ResourcePersister{
		persistValueTransformer: transformations.NewPersistValueTransformer(),
	}
}

func (rp *ResourcePersister) Init(args ...any) error {
	ds, ok := rp.Env("Datastore")
	if !ok {
		rp.Log().Error("ResourcePersister: missing 'Datastore' environment variable")
		return fmt.Errorf("resource persister: missing 'Datastore' environment variable")
	}
	rp.datastore = ds.(datastore.Datastore)

	// Read discovery config to check if discovery is enabled
	dcfg, ok := rp.Env("DiscoveryConfig")
	if !ok {
		rp.Log().Error("ResourcePersister: missing 'DiscoveryConfig' environment variable")
		return fmt.Errorf("resource persister: missing 'DiscoveryConfig' environment variable")
	}
	discoveryConfig := dcfg.(pkgmodel.DiscoveryConfig)
	rp.discoveryEnabled = discoveryConfig.Enabled

	rp.persistValueTransformer = transformations.NewPersistValueTransformer()

	return nil
}

// HandleCall answers every request with a typed result carrying its own
// success/failure status. Returning an error here would terminate the actor
// without a reply: the caller times out, every request queued in the mailbox
// dies with it, and the supervisor respawns the actor only for the next bad
// request to repeat the cycle. The error return keeps the meaning ergo
// assigns to it — terminate — and is reserved for genuine faults: an unknown
// request type is a protocol bug, and the persister crashes on it.
func (rp *ResourcePersister) HandleCall(from gen.PID, ref gen.Ref, request any) (any, error) {
	switch req := request.(type) {
	case resource_update.PersistResourceUpdate:
		hash, err := rp.storeResourceUpdate(req.CommandID, req.ResourceOperation, req.PluginOperation, &req.ResourceUpdate)
		if err != nil {
			rp.Log().Error("ResourcePersister: persist of %s failed: %s", req.ResourceUpdate.DesiredState.Label, err)
			return resource_update.PersistResourceUpdateResult{Error: err.Error()}, nil
		}
		return resource_update.PersistResourceUpdateResult{Version: hash}, nil
	case target_update.PersistTargetUpdates:
		versions, err := rp.persistTargetUpdates(req.TargetUpdates, req.CommandID)
		result := target_update.PersistTargetUpdatesResult{Versions: versions, Incarnations: map[string]string{}}
		if err != nil {
			result.Error = err.Error()
		} else {
			for _, update := range req.TargetUpdates {
				if update.Target.ExecutionIncarnation != "" {
					result.Incarnations[update.Target.Label] = update.Target.ExecutionIncarnation
				}
			}
		}
		return result, nil
	case stack_update.PersistStackUpdates:
		versions, err := rp.persistStackUpdates(req.StackUpdates, req.CommandID)
		return persistVersionsResult(rp, "stack updates", versions, err), nil
	case policy_update.PersistPolicyUpdates:
		versions, err := rp.persistPolicyUpdates(req.PolicyUpdates, req.CommandID, req.StackIDMap)
		return persistVersionsResult(rp, "policy updates", versions, err), nil
	case generator_update.PersistGeneratorUpdates:
		versions, err := rp.persistGeneratorUpdates(req.GeneratorUpdates, req.CommandID, req.StackIDMap)
		return persistVersionsResult(rp, "generator updates", versions, err), nil
	case messages.LoadResource:
		result, err := rp.loadResource(req.ResourceURI)
		if err != nil {
			rp.Log().Error("ResourcePersister: load of %s failed: %s", req.ResourceURI, err)
			return messages.LoadResourceResult{Error: err.Error()}, nil
		}
		return result, nil
	case messages.PersistTargetReap:
		// Capture incarnation before the reap. A delayed cleanup must never
		// resolve a reused label to its replacement incarnation.
		summaries, err := rp.datastore.ListResourceSummaries(&datastore.ResourceQuery{Target: &datastore.QueryItem[string]{Item: req.Label, Constraint: datastore.Required}})
		if err != nil {
			return messages.PersistTargetReapResult{Error: err.Error()}, nil
		}
		labels := make([]string, 0, len(summaries))
		seen := map[string]bool{}
		for _, r := range summaries {
			if !seen[r.Stack] {
				labels = append(labels, r.Stack)
				seen[r.Stack] = true
			}
		}
		stacks, err := rp.datastore.LoadStacksByLabels(labels)
		if err != nil {
			return messages.PersistTargetReapResult{Error: err.Error()}, nil
		}
		incarnations := map[string]string{}
		for _, st := range stacks {
			incarnations[st.Label] = st.ID
		}
		reaped, reapedStacks, err := rp.datastore.PersistTargetReap(datastore.PersistTargetReapRequest{
			Label:            req.Label,
			IncarnationID:    req.IncarnationID,
			LastSeenBefore:   req.LastSeenBefore,
			LastSampleBefore: req.LastSampleBefore,
			ReapedAt:         req.ReapedAt,
		})
		if err != nil {
			rp.Log().Error("ResourcePersister: target reap of %s failed: %s", req.Label, err)
			return messages.PersistTargetReapResult{Error: err.Error()}, nil
		}
		if reaped {
			if retirer, ok := rp.datastore.(datastore.EmptyStackRetirer); ok {
				for _, label := range reapedStacks {
					if _, err := retirer.TryRetireEmptyStack(incarnations[label], label, ""); err != nil {
						rp.Log().Error("Failed to retire reaped stack %s: %v", label, err)
					}
				}
			} else {
				rp.Log().Error("Datastore does not support atomic stack retirement")
			}
		}
		return messages.PersistTargetReapResult{Reaped: reaped, ReapedStackLabels: reapedStacks}, nil
	default:
		rp.Log().Error("ResourcePersister: unknown request type=%s", fmt.Sprintf("%T", request))
		return nil, fmt.Errorf("resource persister: unknown request type %T", request)
	}
}

// persistVersionsResult folds one bulk-persist outcome into its reply.
func persistVersionsResult(rp *ResourcePersister, what string, versions []string, err error) messages.PersistVersionsResult {
	if err != nil {
		rp.Log().Error("ResourcePersister: persist of %s failed: %s", what, err)
		return messages.PersistVersionsResult{Error: err.Error()}
	}
	return messages.PersistVersionsResult{Versions: versions}
}

// HandleMessage handles asynchronous messages (sent via proc.Send).
// CleanupEmptyStacks is handled here because using Call in state enter callbacks
// can timeout due to Ergo framework limitations, even when the work completes quickly.
func (rp *ResourcePersister) HandleMessage(from gen.PID, message any) error {
	switch msg := message.(type) {
	case messages.CleanupEmptyStacks:
		rp.cleanupEmptyStacks(msg.StackLabels, msg.CommandID)
		return nil
	case messages.UpdateTargetHealth:
		_, err := rp.datastore.UpdateTargetHealth(msg.Observation)
		if err != nil {
			rp.Log().Error("ResourcePersister: failed to update target health",
				"target", msg.Observation.TargetLabel, "error", err)
		}
		return nil
	case messages.AdvanceTargetAccrual:
		_, err := rp.datastore.AdvanceTargetAccrual(msg.TargetLabel, msg.IncarnationID, msg.LastSampleAt, msg.DeltaSeconds)
		if err != nil {
			rp.Log().Error("ResourcePersister: failed to advance target accrual",
				"target", msg.TargetLabel, "error", err)
		}
		return nil
	default:
		rp.Log().Error("ResourcePersister: unknown message type=%s", fmt.Sprintf("%T", message))
		return nil
	}
}

func (rp *ResourcePersister) storeResourceUpdate(commandID string, resourceOperation resource_update.OperationType, pluginOperation pkgresource.Operation, resourceUpdate *resource_update.ResourceUpdate) (string, error) {
	ok, relevantProgress := resourceUpdate.FindProgress(pluginOperation)
	if !ok {
		panic(fmt.Sprintf("Progress for operation %s not found in resource update %s", pluginOperation, resourceUpdate.DesiredState.Label))
	}

	resourceUpdate.Operation = resourceOperationFromPluginOperation(resourceOperation, pluginOperation, relevantProgress)

	// A successful sync read can also carry properties from its planning
	// snapshot (including declared inputs the provider cannot read). Do not let
	// it overwrite a newer apply; the next cycle reads from the current model.
	if pluginOperation == pkgresource.OperationRead &&
		resourceUpdate.Source == resource_update.FormaCommandSourceSynchronize &&
		resourceUpdate.Operation == resource_update.OperationRead &&
		rp.recordMovedSinceGenerated(resourceUpdate) {
		slog.Debug("Skipping stale successful sync read; the record moved since planning",
			"resourceLabel", resourceUpdate.DesiredState.Label)
		return "", nil
	}

	// A NotFound Read is converted into a delete above so out-of-band deletions
	// get absorbed. That conversion is only sound while the record still
	// describes the object the Read probed. A sync cycle plans against a
	// snapshot and can execute its reads minutes later, by which time an apply
	// may have replaced the resource and moved the record onto a new identity;
	// the Read then probes the old one, truthfully reports NotFound, and acting
	// on it would tombstone a live resource's record. Dropping the update is the
	// safe direction: the next sync cycle plans afresh, so a genuine deletion is
	// still absorbed one cycle later.
	if pluginOperation == pkgresource.OperationRead &&
		resourceUpdate.Operation == resource_update.OperationDelete &&
		rp.recordMovedSinceGenerated(resourceUpdate) {
		slog.Debug("Skipping delete from a stale NotFound read; the record moved since the read was planned",
			"resourceLabel", resourceUpdate.DesiredState.Label,
			"stackLabel", resourceUpdate.StackLabel,
			"probedNativeID", resourceUpdate.PriorState.NativeID)
		return "", nil
	}

	// This can cause a validation error when the delete op is in fact valid.
	// Subsequently no delete is persisted and the system doesn't work as expected.
	// To avoid this, we skip the validation when the operation is a delete.
	if resourceUpdate.Operation != resource_update.OperationDelete {
		if err := validateRequiredFields(resourceUpdate.DesiredState); err != nil {
			slog.Error("Validation of required fields failed",
				"error", err,
				"resourceLabel", resourceUpdate.DesiredState.Label,
				"resourceType", resourceUpdate.DesiredState.Type,
				"stackLabel", resourceUpdate.DesiredState.Stack)
			return "", fmt.Errorf("required-field validation failed for resource %s of type %s: %w",
				resourceUpdate.DesiredState.Label, resourceUpdate.DesiredState.Type, err)
		}
	}

	forma := &forma_command.FormaCommand{
		ID:      commandID,
		Command: formaCommandFromOperation(pluginOperation),
		ResourceUpdates: []resource_update.ResourceUpdate{
			{
				DesiredState:             resourceUpdate.DesiredState,
				ResourceTarget:           resourceUpdate.ResourceTarget,
				Operation:                resourceOperationFromPluginOperation(resourceOperation, pluginOperation, relevantProgress),
				State:                    resource_update.ResourceUpdateStateSuccess,
				StartTs:                  relevantProgress.StartTs,
				ModifiedTs:               relevantProgress.ModifiedTs,
				MostRecentProgressResult: *relevantProgress,
				GroupID:                  resourceUpdate.GroupID,
				StackLabel:               resourceUpdate.StackLabel,
				MatchFilters:             resourceUpdate.MatchFilters,
			},
		},
	}
	if pluginOperation == pkgresource.OperationRead && resourceOperation == resource_update.OperationUpdate {
		// We need to overwrite
		forma.ResourceUpdates[0].DesiredState = resourceUpdate.PriorState
	}

	err := rp.persistResourceUpdates(forma)
	if err != nil {
		slog.Error("Failed to persist resource updates",
			"error", err,
			"resourceLabel", resourceUpdate.DesiredState.Label,
			"stackLabel", resourceUpdate.DesiredState.Stack,
			"resourceType", resourceUpdate.DesiredState.Type,
			"resourceProperties", pkgmodel.RedactOpaqueJSONForLog(resourceUpdate.DesiredState.Properties),
			"operation", pluginOperation)
		return "", fmt.Errorf("failed to store stacks for resource update %s in stack %s: %w",
			resourceUpdate.DesiredState.Label, resourceUpdate.DesiredState.Stack, err)
	}
	hash := forma.ResourceUpdates[0].Version
	prior := resourceUpdate.PriorState
	// A fresh synchronizer Read can update provider-observed properties in
	// place, returning the physical version it started from. That observation
	// is durable, but it is not a new history event. Hide only that exact
	// receipt. The identity and ownership checks matter even when the receipt
	// matches: prior attribution is preserved only when KSUID, physical target,
	// and managed state all match. Retaining a receipt for any mismatch avoids
	// pruning a command that may own an action-bearing row.
	if resourceUpdate.Source == resource_update.FormaCommandSourceSynchronize &&
		resourceOperation == resource_update.OperationRead &&
		pluginOperation == pkgresource.OperationRead &&
		resourceUpdate.Operation == resource_update.OperationRead &&
		relevantProgress.OperationStatus == pkgresource.OperationStatusSuccess &&
		prior.Version != "" &&
		prior.Ksuid == resourceUpdate.DesiredState.Ksuid &&
		prior.Target == resourceUpdate.DesiredState.Target &&
		prior.Managed == resourceUpdate.DesiredState.Managed &&
		hash == fmt.Sprintf("%s_%s", prior.Ksuid, prior.Version) {
		return "", nil
	}

	return hash, nil
}

func validateRequiredFields(resource pkgmodel.Resource) error {
	if resource.Properties == nil {
		return nil
	}
	var props map[string]any
	if err := json.Unmarshal(resource.Properties, &props); err != nil {
		return nil
	}

	var missingFields []string
	for field, hint := range resource.Schema.Hints {
		if !hint.Required {
			continue
		}
		parts := strings.Split(field, ".")
		if !validateRequiredFieldPath(props, parts) {
			missingFields = append(missingFields, field)
		}
	}
	if len(missingFields) > 0 {
		return fmt.Errorf("resource %s of type %s is missing required fields: %v", resource.Label, resource.Type, missingFields)
	}
	return nil
}

// validateRequiredFieldPath checks if a required field exists at the given path.
// Handles arrays by validating that every element contains the required field.
// Returns true if the field is present (or the parent is absent/empty, meaning
// the field is not applicable).
func validateRequiredFieldPath(current any, parts []string) bool {
	if len(parts) == 0 {
		// Reached the leaf — check the value exists and is non-empty
		return current != nil && current != ""
	}

	switch v := current.(type) {
	case map[string]any:
		child, exists := v[parts[0]]
		if !exists || child == nil {
			// Parent doesn't have this field — if we're not at the leaf,
			// the parent structure is absent so the required field is N/A
			return len(parts) > 1
		}
		return validateRequiredFieldPath(child, parts[1:])

	case []any:
		if len(v) == 0 {
			// Empty array — no elements to validate, field is N/A
			return true
		}
		// Validate that every element has the required field
		for _, elem := range v {
			if !validateRequiredFieldPath(elem, parts) {
				return false
			}
		}
		return true

	default:
		// Primitive value at a non-leaf position — can't traverse further
		return false
	}
}

func (rp *ResourcePersister) persistResourceUpdates(formaCommand *forma_command.FormaCommand) error {
	// Iterate ResourceUpdates directly - no need to use Forma.Resources/SplitByStack()
	// since all information needed is in the ResourceUpdate itself
	for i := range formaCommand.ResourceUpdates {
		rc := &formaCommand.ResourceUpdates[i]
		// Only process if the resource's stack matches the expected stack label.
		// This is important for Update operations where the ExistingResource (with old stack)
		// may be substituted - we should skip persisting if the stacks don't match,
		// as this indicates a stack change is in progress and we shouldn't persist the
		// old stack's resource state.
		if rc.DesiredState.Stack != rc.StackLabel {
			slog.Debug("Skipping resource persist - stack mismatch (stack change in progress)",
				"resourceStack", rc.DesiredState.Stack,
				"stackLabel", rc.StackLabel,
				"resourceLabel", rc.DesiredState.Label)
			continue
		}
		if rc.State == resource_update.ResourceUpdateStateSuccess && rc.Version == "" {
			slog.Debug("Resource command successful, persisting...",
				"stackLabel", rc.DesiredState.Stack,
				"resourceLabel", rc.DesiredState.Label,
				"command", rc.Operation)

			hash, err := rp.processResourceUpdate(formaCommand.ID, *rc)
			if err != nil {
				slog.Error("Failed to persist resource command",
					"error", err,
					"resourceLabel", rc.DesiredState.Label,
					"stackLabel", rc.DesiredState.Stack)
				return fmt.Errorf("failed to persist resource %s in stack %s: %w", rc.DesiredState.Label, rc.DesiredState.Stack, err)
			}
			if hash != "" {
				rc.Version = hash
				slog.Debug("Resource command persisted",
					"resourceLabel", rc.DesiredState.Label,
					"stackLabel", rc.DesiredState.Stack,
					"hash", hash)
			} else {
				slog.Debug("No persist needed for resource command",
					"resourceLabel", rc.DesiredState.Label,
					"stackLabel", rc.DesiredState.Stack,
					"command", rc.Operation)
			}
		}
	}
	return nil
}

func (rp *ResourcePersister) loadResource(resourceURI pkgmodel.FormaeURI) (messages.LoadResourceResult, error) {
	res, err := rp.datastore.LoadResourceById(resourceURI.KSUID())
	if err != nil {
		return messages.LoadResourceResult{}, fmt.Errorf("failed to load resource %s: %w", resourceURI, err)
	}

	if res == nil {
		return messages.LoadResourceResult{}, fmt.Errorf("resource %s not found", resourceURI.KSUID())
	}

	currentTarget, err := rp.datastore.LoadTarget(res.Target)
	if err != nil || currentTarget == nil {
		slog.Error("Error loading target",
			"targetLabel", res.Target,
			"error", err)
		return messages.LoadResourceResult{}, fmt.Errorf("failed to load target %s: %w", res.Target, err)
	}

	return messages.LoadResourceResult{
		Resource: *res,
		Target:   *currentTarget,
	}, nil
}

// Moving forward, every read operation that has a diff will be persisted to the datastore. To not change the existing code,
// we force this behavior by making every read operation a sync command.
func formaCommandFromOperation(operation pkgresource.Operation) pkgmodel.Command {
	switch operation {
	case pkgresource.OperationRead:
		return pkgmodel.CommandSync
	default:
		return pkgmodel.CommandApply
	}
}

// recordMovedSinceGenerated reports whether the stored record has been written
// by another command since this update was generated. PriorState is the
// snapshot the generator captured (see NewResourceUpdateForSyncWithFilter) and
// carries the row version it was loaded from, which is monotonic per URI, so an
// inequality against the current row is exact: it catches a replace that keeps
// the native id and the properties byte-identical just as readily as one that
// changes them.
//
// Everything indeterminate reports moved, so the delete is dropped rather than
// risked. That covers a lookup that failed and a snapshot with no version — the
// latter is what a command resumed after a restart rebuilds, since the version
// describes a row and is not serialized with the resource. The cost is bounded:
// the resource keeps its record until a later cycle plans afresh against a
// versioned snapshot, and a genuine deletion is absorbed then.
func (rp *ResourcePersister) recordMovedSinceGenerated(resourceUpdate *resource_update.ResourceUpdate) bool {
	generated := resourceUpdate.PriorState
	if generated.Version == "" {
		// Only a synchronize snapshot is planned off a loaded row and so is
		// expected to carry a version; a missing one there means the command
		// was rebuilt after a restart, which is indeterminate. Discovery builds
		// its updates from the forma instead (see generateResourceUpdatesForSync),
		// so its reads never carry a version and their NotFound is a real
		// signal — including the sentinel-target path that cleans up rows whose
		// target has been deleted. Reading that as staleness would strand those
		// rows forever.
		if resourceUpdate.Source != resource_update.FormaCommandSourceSynchronize {
			return false
		}
		slog.Debug("Treating a read as stale: the snapshot carries no row version",
			"resourceLabel", generated.Label)
		return true
	}

	current, err := rp.datastore.LoadResource(generated.URI())
	if err != nil {
		// Fail closed. Reporting "not moved" here would hand the delete to a
		// caller that performs its own load; if that one succeeds it finds the
		// replacement row and tombstones it, which is the data loss this guard
		// exists to prevent. A lookup we could not complete is no evidence that
		// the record still matches, so treat it as moved and let the next sync
		// cycle decide on fresh state.
		slog.Warn("Treating a read as stale: the staleness lookup failed",
			"resourceLabel", generated.Label,
			"error", err)
		return true
	}
	if current == nil {
		// No live row to compare against, which is also what a row hidden by
		// reaping looks like. The delete branch performs its own lookup, so
		// reporting "not moved" here would let a row that reappears between the
		// two calls be tombstoned, shadowing one that target recovery could
		// otherwise restore. Nothing is lost by declining: with no live row the
		// delete had nothing to remove anyway.
		return true
	}

	if current.Version != generated.Version {
		return true
	}

	// The version alone is not a complete witness: storeResource reuses it when
	// only ReadOnlyProperties changed, rewriting that row in place. Compare
	// those too, so a refresh confined to read-only state still counts as a
	// rewrite. (Both sides are the stored representation, so they differ only
	// if something actually wrote.)
	return !util.JsonEqualRaw(current.ReadOnlyProperties, generated.ReadOnlyProperties)
}

// syncReadChanged reports whether a sync read differs from the stored row
// under the schema's collection semantics, applied at every depth (see
// patch.ReadEquivalent): an unkeyed collection is a set, so a provider
// returning it in a different order does not produce a new version on every
// sync, while a field hinted as an ordered array still does. A document that
// fails to parse counts as changed and is re-stored as it was before.
func syncReadChanged(current, read *pkgmodel.Resource) bool {
	propsEqual, err := patch.ReadEquivalent(current.Properties, read.Properties, read.Schema)
	if err != nil {
		return true
	}
	readOnlyEqual, err := patch.ReadEquivalent(current.ReadOnlyProperties, read.ReadOnlyProperties, read.Schema)
	if err != nil {
		return true
	}
	return !propsEqual || !readOnlyEqual
}

func resourceOperationFromPluginOperation(resourceOperation resource_update.OperationType, pluginOperation pkgresource.Operation, progress *plugin.TrackedProgress) resource_update.OperationType {
	switch pluginOperation {
	case pkgresource.OperationCreate:
		return resource_update.OperationCreate
	case pkgresource.OperationUpdate:
		return resource_update.OperationUpdate
	case pkgresource.OperationDelete:
		return resource_update.OperationDelete
	case pkgresource.OperationRead:
		if progress.ErrorCode == pkgresource.OperationErrorCodeNotFound {
			return resource_update.OperationDelete
		}
		return resource_update.OperationRead
	default:
		panic(fmt.Sprintf("Unknown resource operation: %s", pluginOperation))
	}
}

func (rp *ResourcePersister) processResourceUpdate(commandID string, rc resource_update.ResourceUpdate) (string, error) {
	stackLabel := rc.DesiredState.Stack

	// Expected target incarnation for the incarnation-carrying resource-write
	// guard. The ResourcePersister holds the resource's target in memory, so it
	// can pass the incarnation it believes is current. An empty incarnation
	// (target health not populated) means "no incarnation check" at the
	// datastore; the reaped-tombstone check still applies.
	expectedIncarnation := rc.ResourceTarget.ExecutionIncarnation
	if rc.ResourceTarget.Health != nil {
		expectedIncarnation = rc.ResourceTarget.Health.IncarnationID
	}

	var resourceVersion string
	var storeResourceErr error

	// Create secret-safe version of the resource for storage
	secretSafeResource, diagnostics, err := rp.persistValueTransformer.ApplyToResource(&rc.DesiredState)
	if err != nil {
		slog.Error("Failed to transform resource to secret-safe format",
			"stackLabel", stackLabel,
			"resourceLabel", rc.DesiredState.Label,
			"error", err)
		return "", fmt.Errorf("failed to transform resource %s for secret-safe storage: %w", rc.DesiredState.Label, err)
	}
	for _, d := range diagnostics {
		slog.Warn("Ambiguous opaque field hint while storing resource",
			"stackLabel", stackLabel,
			"resourceLabel", rc.DesiredState.Label,
			"resourceType", rc.DesiredState.Type,
			"diagnostic", d.String())
	}

	switch rc.Operation {
	case resource_update.OperationCreate:
		secretSafeResource.PatchDocument = nil
		resourceVersion, storeResourceErr = rp.datastore.StoreResource(secretSafeResource, commandID, expectedIncarnation)
	case resource_update.OperationUpdate:
		secretSafeResource.PatchDocument = nil
		resourceVersion, storeResourceErr = rp.datastore.StoreResource(secretSafeResource, commandID, expectedIncarnation)
	case resource_update.OperationDelete:
		r, err := rp.datastore.LoadResource(rc.DesiredState.URI())
		if err == nil && r != nil {
			slog.Debug("Resource exists, deleting",
				"stackLabel", stackLabel,
				"resourceLabel", rc.DesiredState.Label)
		} else {
			slog.Debug("Resource does not exist, no removal needed",
				"stackLabel", stackLabel,
				"resourceLabel", rc.DesiredState.Label)
			return "", nil
		}

		resourceVersion, storeResourceErr = rp.datastore.DeleteResource(&rc.DesiredState, commandID)
	case resource_update.OperationRead:
		if rc.Operation == resource_update.OperationRead {
			currentResource, err := rp.datastore.LoadResource(rc.DesiredState.URI())
			if err != nil {
				slog.Error("Failed to load current resource for comparison",
					"resourceLabel", rc.DesiredState.Label,
					"error", err)
				return "", fmt.Errorf("failed to load current resource %s for comparison: %w", rc.DesiredState.Label, err)
			}

			if currentResource == nil {
				// A successful Read with no current row would (re)create the resource.
				// Guard against resurrecting a resource whose target has since been
				// deleted: a target delete tombstones the target's unmanaged resources
				// (see forgetUnmanagedResourcesOnTarget), but a sync/discovery Read
				// snapshotted before that delete can land here afterwards with live
				// properties. Storing it would orphan an $unmanaged row pointing at a
				// target that no longer exists. If the target is gone, the absent row is
				// the intended end state — leave it tombstoned. When the target still
				// exists this is a legitimate newly-discovered resource, so store it.
				// (LoadTarget and any DeleteTarget are serialized through this actor's
				// mailbox, so there is no check-then-act race here.)
				target, targetErr := rp.datastore.LoadTarget(rc.DesiredState.Target)
				if targetErr != nil {
					slog.Error("Failed to load target while persisting read resource",
						"resourceLabel", rc.DesiredState.Label,
						"target", rc.DesiredState.Target,
						"error", targetErr)
					return "", fmt.Errorf("failed to load target %s for resource %s: %w", rc.DesiredState.Target, rc.DesiredState.Label, targetErr)
				}
				if target == nil {
					slog.Debug("Skipping read persist for resource whose target no longer exists",
						"resourceLabel", rc.DesiredState.Label,
						"target", rc.DesiredState.Target,
						"stackLabel", stackLabel)
					return "", nil
				}

				slog.Debug("Resource not found, creating new one",
					"resourceLabel", rc.DesiredState.Label,
					"stackLabel", stackLabel)

				resourceVersion, storeResourceErr = rp.datastore.StoreResource(secretSafeResource, commandID, expectedIncarnation)

				return resourceVersion, storeResourceErr
			}

			// Evict unmanaged rows whose freshly-read cloud state matches a discovery
			// filter. Discovery filters are forward-only: they prevent newly-found
			// resources from entering inventory, but a resource discovered before a
			// filter was added stays in inventory until a sync Read checks it here.
			// This check must run before the JsonEqualRaw early-return below so that
			// a wedged unmanaged row with unchanged properties is still removed when
			// it begins to match a filter.
			if !currentResource.Managed && len(rc.MatchFilters) > 0 {
				// Merge Properties and ReadOnlyProperties to get the complete cloud
				// state to evaluate against — mirrors the merge Discovery uses.
				completeProperties, mergeErr := util.MergeJSON(
					rc.DesiredState.Properties,
					rc.DesiredState.ReadOnlyProperties,
				)
				if mergeErr != nil {
					completeProperties = rc.DesiredState.Properties
				}

				for i := range rc.MatchFilters {
					if resource_update.ShouldFilterByMatchFilter(&rc.MatchFilters[i], completeProperties) {
						slog.Info("Evicting unmanaged inventory row that matches a discovery filter",
							"namespace", rc.ResourceTarget.Namespace,
							"resourceType", rc.DesiredState.Type,
							"nativeID", rc.DesiredState.NativeID,
							"filterResourceTypes", rc.MatchFilters[i].ResourceTypes,
						)
						return rp.datastore.DeleteResource(&rc.DesiredState, commandID)
					}
				}
			}

			// Only persist if Properties or ReadOnlyProperties have changed.
			// Compare against the hashed copy (secretSafeResource) — the same
			// representation we store — so read-back secrets converge hash-vs-hash
			// instead of showing perpetual drift against the stored hash.
			if syncReadChanged(currentResource, secretSafeResource) {

				// Preserve the current stack and managed state during sync READ operations
				// to prevent stale sync data from overwriting recent stack changes
				secretSafeResource.Stack = currentResource.Stack
				secretSafeResource.Managed = currentResource.Managed
				secretSafeResource.Schema.Discoverable = currentResource.Schema.Discoverable
				secretSafeResource.Schema.Extractable = currentResource.Schema.Extractable

				// Sync must never rename. The label is part of formae's
				// internal identity, not the cloud's; sync reads cloud state and
				// must not mutate the managed row's label. If a sync-origin update
				// ever arrives with a label diff against the current row, it
				// indicates a generator bug — log loudly and force the current
				// label so the rename does not slip through.
				if secretSafeResource.Label != currentResource.Label {
					slog.Warn("Sync produced a label diff; preserving current label (sync must never rename)",
						"resourceKsuid", currentResource.Ksuid,
						"currentLabel", currentResource.Label,
						"syncLabel", secretSafeResource.Label)
					secretSafeResource.Label = currentResource.Label
				}

				currentResource.Properties = secretSafeResource.Properties
				currentResource.ReadOnlyProperties = secretSafeResource.ReadOnlyProperties

				slog.Debug("Resource properties changed, persisting update",
					"resourceLabel", rc.DesiredState.Label,
					"stackLabel", stackLabel)

				resourceVersion, storeResourceErr = rp.datastore.StoreResource(secretSafeResource, commandID, expectedIncarnation)
				if storeResourceErr != nil {
					return "", fmt.Errorf("failed to persist updated resource %s: %w", rc.DesiredState.Label, storeResourceErr)
				}

				return resourceVersion, storeResourceErr
			} else {
				slog.Debug("No changes in Properties or ReadOnlyProperties, skipping persist",
					"resourceLabel", rc.DesiredState.Label,
					"stackLabel", stackLabel)
				return "", nil
			}
		} else {
			slog.Debug("Read command, no persist required", "stackLabel", stackLabel, "resourceLabel", rc.DesiredState.Label)
			return "", nil
		}

	default:
		slog.Error("Unknown resource command type", "command", rc.Operation, "stackLabel", stackLabel, "resourceLabel", rc.DesiredState.Label)
		return "", fmt.Errorf("unknown resource command type '%s' for resource %s", rc.Operation, rc.DesiredState.Label)
	}

	if storeResourceErr != nil {
		slog.Error("Failed to persist/remove stack for resource command",
			"error", storeResourceErr,
			"stackLabel", stackLabel,
			"resourceLabel", rc.DesiredState.Label,
			"command", rc.Operation,
		)
		return "", fmt.Errorf("persist operation failed for resource %s: %w", rc.DesiredState.Label, storeResourceErr)
	}

	slog.Debug("Successfully persisted resource operation",
		"stackLabel", stackLabel,
		"resourceLabel", rc.DesiredState.Label,
		"command", rc.Operation,
		"hash", resourceVersion,
	)

	return resourceVersion, nil
}

func (rp *ResourcePersister) persistTargetUpdates(updates []target_update.TargetUpdate, commandID string) ([]string, error) {
	rp.Log().Debug("Starting to persist target updates count=%d commandID=%s", len(updates), commandID)

	versions := make([]string, 0, len(updates))
	for i := range updates {
		rp.Log().Debug("Persisting target update index=%d label=%s", i, updates[i].Target.Label)
		if err := rp.persistTargetUpdate(&updates[i], commandID); err != nil {
			rp.Log().Error("Failed to persist target update index=%d label=%s: %v", i, updates[i].Target.Label, err)
			return nil, fmt.Errorf("failed to persist target update for %s: %w", updates[i].Target.Label, err)
		}
		rp.Log().Debug("Successfully persisted target update index=%d label=%s", i, updates[i].Target.Label)
		versions = append(versions, updates[i].Version)
	}

	rp.Log().Debug("Finished persisting all target updates commandID=%s", commandID)
	return versions, nil
}

func (rp *ResourcePersister) persistTargetUpdate(update *target_update.TargetUpdate, commandID string) error {
	var version string
	var err error

	switch update.Operation {
	case target_update.TargetOperationCreate:
		version, err = rp.datastore.CreateTarget(&update.Target)
		if err != nil {
			// Target already exists (e.g., from a previous execution before crash recovery).
			// Fall through to update instead of failing. This is DB-agnostic — we don't
			// rely on parsing specific constraint violation messages.
			existing, loadErr := rp.datastore.LoadTarget(update.Target.Label)
			if loadErr == nil && existing != nil {
				update.Target.Version = existing.Version
				version, err = rp.datastore.UpdateTarget(&update.Target)
				if err == nil {
					slog.Info("Target already exists, updated instead (idempotent create)", "label", update.Target.Label)
				}
			}
		}
	case target_update.TargetOperationUpdate:
		version, err = rp.datastore.UpdateTarget(&update.Target)
	case target_update.TargetOperationDelete:
		// Managed resources on this target are removed through the changeset
		// cascade (ordered resource deletes that call the plugin). Unmanaged
		// (discovered) resources are never part of a changeset, so deleting the
		// target row would orphan them in the DB until a later sync tick tombstones
		// them — and permanently if synchronization is disabled. Forget them here,
		// before the target row is gone, so cleanup is immediate and independent of
		// sync.
		//
		// Cleanup is not atomic with the target delete: a failure partway through
		// leaves some unmanaged rows already tombstoned and the target still present
		// (DeleteTarget only runs once cleanup returns nil). The error propagates so
		// the target update is marked failed and retried, and the retry is safe —
		// tombstoning is idempotent and the re-query only returns rows not yet
		// tombstoned — so a retry converges rather than double-deleting.
		//
		// A reaped target's managed resources were tombstoned as 'reaped' by
		// PersistTargetReap and never entered the changeset cascade (they're
		// invisible to every live-resource query, so the destroy generator never
		// saw them). Convert them to a definitive delete tombstone here — DB-only,
		// same reasoning as forgetUnmanagedResourcesOnTarget: the target is
		// confirmed gone, so there is nothing for a plugin to delete.
		if err = rp.forgetUnmanagedResourcesOnTarget(update.Target.Label, commandID); err == nil {
			if err = rp.purgeReapedResourcesOnTarget(update.Target.Label, commandID); err == nil {
				version, err = rp.datastore.DeleteTarget(update.Target.Label)
			}
		}
	default:
		err = fmt.Errorf("unknown target operation: %s", update.Operation)
	}

	if err != nil {
		update.State = target_update.TargetUpdateStateFailed
		update.ErrorMessage = err.Error()
		update.ModifiedTs = util.TimeNow()
		slog.Error("Failed to persist target",
			"label", update.Target.Label,
			"operation", update.Operation,
			"error", err)
		return err
	}

	update.Version = version
	update.State = target_update.TargetUpdateStateSuccess
	update.ModifiedTs = util.TimeNow()
	slog.Debug("Successfully persisted target",
		"label", update.Target.Label,
		"operation", update.Operation,
		"version", version)

	// Trigger discovery for freshly added discoverable targets (if discovery is enabled)
	if rp.discoveryEnabled && target_update.ShouldTriggerDiscovery(update) {
		discoveryPID := gen.ProcessID{
			Name: actornames.Discovery,
			Node: rp.Node().Name(),
		}
		if err := rp.Send(discoveryPID, discovery.Discover{}); err != nil {
			rp.Log().Error("Failed to trigger discovery for newly discoverable target label=%s: %v",
				update.Target.Label, err)
		} else {
			rp.Log().Debug("Triggered discovery for newly discoverable target label=%s",
				update.Target.Label)
		}
	}

	return nil
}

// forgetUnmanagedResourcesOnTarget tombstones the unmanaged (discovered)
// resources that belong to targetLabel. It is a DB-only forget: unmanaged
// resources were only ever discovered, never managed by formae, so removing the
// record never touches the cloud (mirroring the sync "NotFound" path). The query
// is scoped strictly to the $unmanaged stack AND managed=false so a managed
// resource is never DB-deleted here (managed resources go through the proper
// cloud-delete cascade). DeleteResource appends a tombstone version, so a double
// tombstone (e.g. if sync already ran) is a harmless no-op at the visible level.
func (rp *ResourcePersister) forgetUnmanagedResourcesOnTarget(targetLabel, commandID string) error {
	unmanaged, err := rp.datastore.QueryResources(&datastore.ResourceQuery{
		Stack:   &datastore.QueryItem[string]{Item: constants.UnmanagedStack, Constraint: datastore.Required},
		Managed: &datastore.QueryItem[bool]{Item: false, Constraint: datastore.Required},
		Target:  &datastore.QueryItem[string]{Item: targetLabel, Constraint: datastore.Required},
	})
	if err != nil {
		return fmt.Errorf("failed to query unmanaged resources for deleted target %s: %w", targetLabel, err)
	}

	for _, res := range unmanaged {
		if _, err := rp.datastore.DeleteResource(res, commandID); err != nil {
			return fmt.Errorf("failed to forget unmanaged resource %s on deleted target %s: %w", res.Ksuid, targetLabel, err)
		}
	}
	return nil
}

// purgeReapedResourcesOnTarget converts every reaped-tombstoned resource on
// targetLabel into a definitive delete tombstone. DeleteResource is exempt
// from the reaped-write guard (see storeResource) precisely so this
// conversion can happen; it is a DB-only forget — reaped resources were
// already presumed gone when the target was reaped, so this never calls the
// plugin, mirroring forgetUnmanagedResourcesOnTarget.
func (rp *ResourcePersister) purgeReapedResourcesOnTarget(targetLabel, commandID string) error {
	reaped, err := rp.datastore.LoadReapedResources()
	if err != nil {
		return fmt.Errorf("failed to load reaped resources for deleted target %s: %w", targetLabel, err)
	}

	for _, res := range reaped {
		if res.Target != targetLabel {
			continue
		}
		if _, err := rp.datastore.DeleteResource(res, commandID); err != nil {
			return fmt.Errorf("failed to clean up reaped resource %s on deleted target %s: %w", res.Ksuid, targetLabel, err)
		}
	}
	return nil
}

func (rp *ResourcePersister) persistStackUpdates(updates []stack_update.StackUpdate, commandID string) ([]string, error) {
	rp.Log().Debug("Starting to persist stack updates count=%d commandID=%s", len(updates), commandID)

	versions := make([]string, 0, len(updates))
	for i := range updates {
		rp.Log().Debug("Persisting stack update index=%d label=%s", i, updates[i].Stack.Label)
		if err := rp.persistStackUpdate(&updates[i], commandID); err != nil {
			rp.Log().Error("Failed to persist stack update index=%d label=%s: %v", i, updates[i].Stack.Label, err)
			return nil, fmt.Errorf("failed to persist stack update for %s: %w", updates[i].Stack.Label, err)
		}
		rp.Log().Debug("Successfully persisted stack update index=%d label=%s", i, updates[i].Stack.Label)
		versions = append(versions, updates[i].Version)
	}

	rp.Log().Debug("Finished persisting all stack updates commandID=%s", commandID)
	return versions, nil
}

func (rp *ResourcePersister) persistStackUpdate(update *stack_update.StackUpdate, commandID string) error {
	var version string
	var err error

	switch update.Operation {
	case stack_update.StackOperationCreate:
		version, err = rp.datastore.CreateStack(&update.Stack, commandID)
	case stack_update.StackOperationUpdate:
		version, err = rp.datastore.UpdateStack(&update.Stack, commandID)
	case stack_update.StackOperationDelete:
		version, err = rp.datastore.DeleteStack(update.Stack.Label, commandID)
	default:
		err = fmt.Errorf("unknown stack operation: %s", update.Operation)
	}

	if err != nil {
		update.State = stack_update.StackUpdateStateFailed
		update.ErrorMessage = err.Error()
		update.ModifiedTs = util.TimeNow()
		slog.Error("Failed to persist stack",
			"label", update.Stack.Label,
			"operation", update.Operation,
			"error", err)
		return err
	}

	update.Version = version
	update.State = stack_update.StackUpdateStateSuccess
	update.ModifiedTs = util.TimeNow()
	slog.Debug("Successfully persisted stack",
		"label", update.Stack.Label,
		"operation", update.Operation,
		"version", version)

	return nil
}

func (rp *ResourcePersister) persistPolicyUpdates(updates []policy_update.PolicyUpdate, commandID string, stackIDMap map[string]string) ([]string, error) {
	rp.Log().Debug("Starting to persist policy updates count=%d commandID=%s", len(updates), commandID)

	versions := make([]string, 0, len(updates))
	for i := range updates {
		// Get label safely - Policy can be nil for attach operations
		label := updates[i].PolicyRef // Use PolicyRef for attach operations
		if updates[i].Policy != nil {
			label = updates[i].Policy.GetLabel()
		}

		rp.Log().Debug("Persisting policy update index=%d label=%s operation=%s", i, label, updates[i].Operation)
		if err := rp.persistPolicyUpdate(&updates[i], commandID, stackIDMap); err != nil {
			rp.Log().Error("Failed to persist policy update index=%d label=%s: %v", i, label, err)
			return nil, fmt.Errorf("failed to persist policy update for %s: %w", label, err)
		}
		rp.Log().Debug("Successfully persisted policy update index=%d label=%s", i, label)
		versions = append(versions, updates[i].Version)
	}

	rp.Log().Debug("Finished persisting all policy updates commandID=%s", commandID)
	return versions, nil
}

func (rp *ResourcePersister) persistPolicyUpdate(update *policy_update.PolicyUpdate, commandID string, stackIDMap map[string]string) error {
	// Debug: Log the update details
	policyLabel := ""
	policyIsNil := update.Policy == nil
	if !policyIsNil {
		policyLabel = update.Policy.GetLabel()
	}
	slog.Debug("persistPolicyUpdate called",
		"operation", update.Operation,
		"stackLabel", update.StackLabel,
		"policyRef", update.PolicyRef,
		"policyIsNil", policyIsNil,
		"policyLabel", policyLabel)

	// PolicyOperationAttach is for attaching a standalone policy to a stack.
	// The standalone policy already exists, so we persist the attachment in the stack_policies table.
	if update.Operation == policy_update.PolicyOperationAttach {
		// Get stack ID from the map
		stackID, ok := stackIDMap[update.StackLabel]
		if !ok {
			update.State = policy_update.PolicyUpdateStateFailed
			update.ErrorMessage = fmt.Sprintf("stack ID not found for stack label %s", update.StackLabel)
			update.ModifiedTs = util.TimeNow()
			slog.Error("Failed to attach policy: stack ID not found",
				"stackLabel", update.StackLabel,
				"policyRef", update.PolicyRef)
			return fmt.Errorf("stack ID not found for stack label %s", update.StackLabel)
		}

		// Persist the attachment in the stack_policies junction table
		err := rp.datastore.AttachPolicyToStack(stackID, update.PolicyRef)
		if err != nil {
			update.State = policy_update.PolicyUpdateStateFailed
			update.ErrorMessage = err.Error()
			update.ModifiedTs = util.TimeNow()
			slog.Error("Failed to attach policy to stack",
				"stackLabel", update.StackLabel,
				"stackID", stackID,
				"policyRef", update.PolicyRef,
				"error", err)
			return err
		}

		update.State = policy_update.PolicyUpdateStateSuccess
		update.ModifiedTs = util.TimeNow()
		slog.Debug("Policy attachment persisted",
			"stackLabel", update.StackLabel,
			"stackID", stackID,
			"policyRef", update.PolicyRef)

		// If this is an auto-reconcile policy, notify the AutoReconciler
		policy, err := rp.datastore.GetStandalonePolicy(update.PolicyRef)
		if err != nil {
			slog.Warn("Failed to look up standalone policy for AutoReconciler notification",
				"policyRef", update.PolicyRef,
				"error", err)
		} else if policy != nil && policy.GetType() == "auto-reconcile" {
			if autoReconcilePolicy, ok := policy.(*pkgmodel.AutoReconcilePolicy); ok {
				if err := rp.Send(
					gen.ProcessID{Name: actornames.AutoReconciler, Node: rp.Node().Name()},
					messages.PolicyAttached{
						StackLabel:      update.StackLabel,
						IntervalSeconds: autoReconcilePolicy.IntervalSeconds,
					},
				); err != nil {
					slog.Error("Failed to notify AutoReconciler of standalone policy attachment",
						"stackLabel", update.StackLabel,
						"policyRef", update.PolicyRef,
						"error", err)
					// Don't fail the operation - just log the error
				}
			}
		}

		return nil
	}

	// PolicyOperationDetach removes a standalone policy attachment from a stack.
	if update.Operation == policy_update.PolicyOperationDetach {
		err := rp.datastore.DetachPolicyFromStack(update.StackLabel, update.PolicyRef)
		if err != nil {
			update.State = policy_update.PolicyUpdateStateFailed
			update.ErrorMessage = err.Error()
			update.ModifiedTs = util.TimeNow()
			slog.Error("Failed to detach policy from stack",
				"stackLabel", update.StackLabel,
				"policyRef", update.PolicyRef,
				"error", err)
			return err
		}

		// If this was an auto-reconcile policy, notify the AutoReconciler
		// For standalone policy detach, update.Policy is nil, so look it up by label
		var policyType string
		if update.Policy != nil {
			policyType = update.Policy.GetType()
		} else {
			// Look up standalone policy to get its type
			policy, lookupErr := rp.datastore.GetStandalonePolicy(update.PolicyRef)
			if lookupErr != nil {
				slog.Warn("Failed to look up standalone policy for AutoReconciler notification",
					"policyRef", update.PolicyRef,
					"error", lookupErr)
			} else if policy != nil {
				policyType = policy.GetType()
			}
		}
		if policyType == "auto-reconcile" {
			stack, lookupErr := rp.datastore.GetStackByLabel(update.StackLabel)
			if lookupErr != nil {
				slog.Error("Failed to look up stack for AutoReconciler notification",
					"stackLabel", update.StackLabel,
					"error", lookupErr)
			} else if stack == nil {
				slog.Warn("Stack not found for AutoReconciler notification",
					"stackLabel", update.StackLabel)
			} else {
				rp.notifyAutoReconcilerOfPolicyRemoval(update.StackLabel, stack.ID)
			}
		}

		update.State = policy_update.PolicyUpdateStateSuccess
		update.ModifiedTs = util.TimeNow()
		slog.Debug("Policy detachment persisted",
			"stackLabel", update.StackLabel,
			"policyRef", update.PolicyRef)
		return nil
	}

	// PolicyOperationSkip doesn't require persistence - it's informational only
	if update.Operation == policy_update.PolicyOperationSkip {
		update.State = policy_update.PolicyUpdateStateSuccess
		update.ModifiedTs = util.TimeNow()
		return nil
	}

	// Sanity check: Policy should not be nil for create/update operations
	if update.Policy == nil {
		slog.Error("Policy is nil for non-attach operation",
			"operation", update.Operation)
		return fmt.Errorf("policy is nil for operation %s", update.Operation)
	}

	// For inline policies, set the stack ID from the map
	if update.StackLabel != "" && update.Policy != nil {
		stackID, ok := stackIDMap[update.StackLabel]
		if !ok {
			return fmt.Errorf("stack ID not found for stack label %s", update.StackLabel)
		}
		update.Policy.SetStackID(stackID)
	}

	var version string
	var err error

	switch update.Operation {
	case policy_update.PolicyOperationCreate:
		version, err = rp.datastore.CreatePolicy(update.Policy, commandID)
	case policy_update.PolicyOperationUpdate:
		version, err = rp.datastore.UpdatePolicy(update.Policy, commandID)
	case policy_update.PolicyOperationDelete:
		// A stack label marks the policy as inline on that stack; the stack ID was
		// resolved onto the policy above. Without one the policy is standalone, and
		// DeletePolicy is scoped to standalone rows.
		if update.StackLabel != "" {
			version, err = rp.datastore.DeleteInlinePolicy(update.Policy.GetStackID(), update.Policy.GetLabel(), commandID)
		} else {
			version, err = rp.datastore.DeletePolicy(update.Policy.GetLabel())
		}
	case policy_update.PolicyOperationAttach:
		// Attach standalone policy to stack via junction table
		// We need to get the stack ID from the stack label
		stackID, ok := stackIDMap[update.StackLabel]
		if !ok {
			err = fmt.Errorf("stack ID not found for stack label %s during attach", update.StackLabel)
		} else {
			err = rp.datastore.AttachPolicyToStack(stackID, update.PolicyRef)
		}
	case policy_update.PolicyOperationDetach:
		// Detach standalone policy from stack
		err = rp.datastore.DetachPolicyFromStack(update.StackLabel, update.PolicyRef)
	case policy_update.PolicyOperationSkip:
		// Skip operations are already marked as Success, nothing to persist
		// The policy is retained because it's still referenced by other stacks
	default:
		err = fmt.Errorf("unknown policy operation: %s", update.Operation)
	}

	if err != nil {
		update.State = policy_update.PolicyUpdateStateFailed
		update.ErrorMessage = err.Error()
		update.ModifiedTs = util.TimeNow()
		label := ""
		if update.Policy != nil {
			label = update.Policy.GetLabel()
		}
		slog.Error("Failed to persist policy",
			"label", label,
			"operation", update.Operation,
			"error", err)
		return err
	}

	update.Version = version
	update.State = policy_update.PolicyUpdateStateSuccess
	update.ModifiedTs = util.TimeNow()
	label := ""
	if update.Policy != nil {
		label = update.Policy.GetLabel()
	}
	slog.Debug("Successfully persisted policy",
		"label", label,
		"operation", update.Operation,
		"version", version)

	// Notify AutoReconciler if an auto-reconcile policy was created or attached
	if update.Policy != nil && update.Policy.GetType() == "auto-reconcile" &&
		(update.Operation == policy_update.PolicyOperationCreate || update.Operation == policy_update.PolicyOperationAttach) {
		if autoReconcilePolicy, ok := update.Policy.(*pkgmodel.AutoReconcilePolicy); ok {
			if err := rp.Send(
				gen.ProcessID{Name: actornames.AutoReconciler, Node: rp.Node().Name()},
				messages.PolicyAttached{
					StackLabel:      update.StackLabel,
					IntervalSeconds: autoReconcilePolicy.IntervalSeconds,
				},
			); err != nil {
				slog.Error("Failed to notify AutoReconciler of policy attachment",
					"stackLabel", update.StackLabel,
					"error", err)
				// Don't fail the operation - just log the error
			}
		}
	}

	// Notify the AutoReconciler if an inline auto-reconcile policy was deleted. The
	// deletion is already persisted at this point, so the remaining-policy check does
	// not see the policy that just went away.
	if update.Operation == policy_update.PolicyOperationDelete && update.StackLabel != "" &&
		update.Policy != nil && update.Policy.GetType() == "auto-reconcile" {
		rp.notifyAutoReconcilerOfPolicyRemoval(update.StackLabel, update.Policy.GetStackID())
	}

	return nil
}

func (rp *ResourcePersister) persistGeneratorUpdates(updates []generator_update.GeneratorUpdate, commandID string, stackIDMap map[string]string) ([]string, error) {
	versions := make([]string, 0, len(updates))
	for i := range updates {
		label := ""
		if updates[i].Generator != nil {
			label = updates[i].Generator.GetLabel()
		}
		if err := rp.persistGeneratorUpdate(&updates[i], commandID, stackIDMap); err != nil {
			return nil, fmt.Errorf("failed to persist generator update for %s: %w", label, err)
		}
		versions = append(versions, updates[i].Version)
	}

	return versions, nil
}

// persistGeneratorUpdate writes a single generator change to the datastore.
// A generator has no standalone form and no attach/detach, so — unlike a
// policy — every operation is stack-scoped: the stack label is resolved to
// its KSUID from stackIDMap and set on the generator with SetStackID before
// the write, exactly as the policy path does for an inline policy.
func (rp *ResourcePersister) persistGeneratorUpdate(update *generator_update.GeneratorUpdate, commandID string, stackIDMap map[string]string) error {
	if update.Operation == generator_update.GeneratorOperationDelete {
		label := ""
		if update.Generator != nil {
			label = update.Generator.GetLabel()
		}
		version, err := rp.datastore.DeleteGenerator(label, update.StackLabel)
		if err != nil {
			update.State = generator_update.GeneratorUpdateStateFailed
			update.ErrorMessage = err.Error()
			update.ModifiedTs = util.TimeNow()
			slog.Error("Failed to delete generator",
				"label", label, "stackLabel", update.StackLabel, "error", err)
			return err
		}
		update.Version = version
		update.State = generator_update.GeneratorUpdateStateSuccess
		update.ModifiedTs = util.TimeNow()
		return nil
	}

	if update.Generator == nil {
		return fmt.Errorf("generator is nil for operation %s", update.Operation)
	}

	stackID, ok := stackIDMap[update.StackLabel]
	if !ok {
		return fmt.Errorf("stack ID not found for stack label %s", update.StackLabel)
	}
	update.Generator.SetStackID(stackID)

	var version string
	var err error
	switch update.Operation {
	case generator_update.GeneratorOperationCreate:
		version, err = rp.datastore.CreateGenerator(update.Generator, commandID)
	case generator_update.GeneratorOperationUpdate:
		version, err = rp.datastore.UpdateGenerator(update.Generator, commandID)
	default:
		err = fmt.Errorf("unknown generator operation: %s", update.Operation)
	}

	if err != nil {
		update.State = generator_update.GeneratorUpdateStateFailed
		update.ErrorMessage = err.Error()
		update.ModifiedTs = util.TimeNow()
		slog.Error("Failed to persist generator",
			"label", update.Generator.GetLabel(), "operation", update.Operation, "error", err)
		return err
	}

	update.Version = version
	update.State = generator_update.GeneratorUpdateStateSuccess
	update.ModifiedTs = util.TimeNow()
	return nil
}

// notifyAutoReconcilerOfPolicyRemoval tells the AutoReconciler that a stack lost an
// auto-reconcile policy, but only once no auto-reconcile policy is left effective for
// the stack - neither inline nor attached standalone. A stack that still has one keeps
// its schedule, because the AutoReconciler drops a stack outright when it is notified.
// A failed check suppresses the notification: the AutoReconciler re-reads the datastore
// on every beat and drops a schedule whose policy is gone, so a missing message only
// delays that, while a wrong one stops the stack from being reconciled at all.
func (rp *ResourcePersister) notifyAutoReconcilerOfPolicyRemoval(stackLabel, stackID string) {
	policies, err := rp.datastore.GetPoliciesForStack(stackID)
	if err != nil {
		slog.Error("Failed to check remaining policies for AutoReconciler notification",
			"stackLabel", stackLabel,
			"stackID", stackID,
			"error", err)
		return
	}
	for _, policy := range policies {
		if policy.GetType() == "auto-reconcile" {
			slog.Debug("Auto-reconcile policy still effective for stack, keeping its schedule",
				"stackLabel", stackLabel,
				"policyLabel", policy.GetLabel())
			return
		}
	}

	if err := rp.Send(
		gen.ProcessID{Name: actornames.AutoReconciler, Node: rp.Node().Name()},
		messages.PolicyRemoved{StackLabel: stackLabel},
	); err != nil {
		slog.Error("Failed to notify AutoReconciler of policy removal",
			"stackLabel", stackLabel,
			"error", err)
		// Don't fail the operation - just log the error
	}
}

// cleanupEmptyStacks checks each stack and deletes it if it has no remaining resources.
// This is called after a changeset completes to clean up stacks that became empty
// due to resource deletions.
func (rp *ResourcePersister) cleanupEmptyStacks(stackLabels []string, commandID string) {
	for _, label := range stackLabels {
		retired, err := datastore.RetireCommandStack(rp.datastore, label, commandID)
		if err != nil {
			rp.Log().Error("Failed to retire empty stack stackLabel=%s: %v", label, err)
		} else if retired {
			rp.Log().Info("Deleted empty stack stackLabel=%s", label)
		}
	}
}
