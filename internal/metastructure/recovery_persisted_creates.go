// © 2026 Platform Engineering Labs Inc.
// SPDX-License-Identifier: FSL-1.1-ALv2
package metastructure

import (
	"errors"
	"fmt"
	"log/slog"
	"time"

	"ergo.services/ergo/gen"

	"github.com/platform-engineering-labs/formae/internal/metastructure/actornames"
	"github.com/platform-engineering-labs/formae/internal/metastructure/forma_command"
	"github.com/platform-engineering-labs/formae/internal/metastructure/forma_persister"
	"github.com/platform-engineering-labs/formae/internal/metastructure/messages"
	"github.com/platform-engineering-labs/formae/internal/metastructure/resource_update"
	pkgmodel "github.com/platform-engineering-labs/formae/pkg/model"
	"github.com/platform-engineering-labs/formae/pkg/plugin"
	"github.com/platform-engineering-labs/formae/pkg/plugin/resource"
)

// persistedCreateRow returns the row a create already wrote, when
// the agent stopped after persisting the resource and before recording the
// create's progress. A successful create persists the resource first and its
// progress second, so in that window the command still shows the create as
// not started while the managed row exists. Re-issuing the create would ask
// the provider for a second resource, and a failure of that second request
// would report a create as failed for a resource that exists and is managed.
//
// The row counts only when it is the live, managed resource this create
// declared. A replace reuses the resource's KSUID, so while the command still
// has an unfinished delete of that KSUID the row is the old resource and the
// create must run.
func (m *Metastructure) persistedCreateRow(command *forma_command.FormaCommand, u *resource_update.ResourceUpdate) (*pkgmodel.Resource, error) {
	if u.Operation != resource_update.OperationCreate || u.DesiredState.Ksuid == "" {
		return nil, nil
	}
	// An asynchronous create records in-progress progress before it finishes,
	// so unfinished progress does not rule out a persisted row: the row is
	// written only once the provider reports success.
	if found, progress := u.FindProgress(resource.OperationCreate); found && progress.HasFinished() {
		return nil, nil
	}
	for i := range command.ResourceUpdates {
		other := &command.ResourceUpdates[i]
		if other.Operation == resource_update.OperationDelete && other.DesiredState.Ksuid == u.DesiredState.Ksuid &&
			other.State != resource_update.ResourceUpdateStateSuccess {
			return nil, nil
		}
	}
	row, err := m.Datastore.LoadLatestResourceByKsuid(u.DesiredState.Ksuid)
	if err != nil {
		return nil, fmt.Errorf("load resource %s for create recovery: %w", u.DesiredState.Ksuid, err)
	}
	if row == nil || !row.Managed || row.NativeID == "" ||
		row.Stack != u.DesiredState.Stack || row.Label != u.DesiredState.Label || row.Type != u.DesiredState.Type {
		return nil, nil
	}
	return row, nil
}

type persistedCreate struct {
	update resource_update.ResourceUpdate
	row    *pkgmodel.Resource
}

func (m *Metastructure) completePersistedCreates(commandID string, creates []persistedCreate) error {
	for i := range creates {
		if err := m.completePersistedCreate(commandID, &creates[i].update, creates[i].row); err != nil {
			return err
		}
	}
	return nil
}

// completePersistedCreate records a create whose resource the agent already
// persisted as succeeded, through the same two persister messages a resource
// updater sends after a successful create, carrying the persisted row's
// identity, properties and version, without calling the provider again and
// without rewriting the row. Like the updater, a failed progress write does
// not stop the completion, which is what closes the resource update out.
func (m *Metastructure) completePersistedCreate(commandID string, u *resource_update.ResourceUpdate, row *pkgmodel.Resource) error {
	now := time.Now()
	persister := gen.ProcessID{Name: actornames.FormaCommandPersister, Node: m.Node.Name()}
	progress := plugin.TrackedProgress{
		ProgressResult: resource.ProgressResult{
			Operation:          resource.OperationCreate,
			OperationStatus:    resource.OperationStatusSuccess,
			NativeID:           row.NativeID,
			ResourceProperties: row.Properties,
		},
		ResourceType: u.DesiredState.Type,
		StartTs:      now,
		ModifiedTs:   now,
		Attempts:     1,
		MaxAttempts:  1,
	}
	if err := m.callPersister(persister, messages.UpdateResourceProgress{
		CommandID:          commandID,
		ResourceURI:        u.DesiredState.URI(),
		Operation:          u.Operation,
		ResourceStartTs:    now,
		ResourceModifiedTs: now,
		ResourceState:      resource_update.ResourceUpdateStateSuccess,
		Progress:           progress,
	}); err != nil {
		slog.Error("Recovery could not record progress of a persisted create", "commandID", commandID, "ksuid", u.DesiredState.Ksuid, "error", err)
	}
	version := ""
	if row.Version != "" {
		version = fmt.Sprintf("%s_%s", row.Ksuid, row.Version)
	}
	if err := m.callPersister(persister, messages.MarkResourceUpdateAsComplete{
		CommandID:                  commandID,
		ResourceURI:                u.DesiredState.URI(),
		Operation:                  u.Operation,
		FinalState:                 resource_update.ResourceUpdateStateSuccess,
		ResourceStartTs:            now,
		ResourceModifiedTs:         now,
		ResourceProperties:         row.Properties,
		ResourceReadOnlyProperties: row.ReadOnlyProperties,
		Version:                    version,
	}); err != nil {
		return fmt.Errorf("record persisted create %s: %w", u.DesiredState.Ksuid, err)
	}
	return nil
}

func (m *Metastructure) callPersister(persister gen.ProcessID, request any) error {
	reply, err := m.callActor(persister, request)
	if err != nil {
		return err
	}
	if result, ok := reply.(forma_persister.CommandPersistResult); ok && result.Error != "" {
		return errors.New(result.Error)
	}
	return nil
}
