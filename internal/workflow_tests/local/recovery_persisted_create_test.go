// © 2026 Platform Engineering Labs Inc.
//
// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build unit

package workflow_tests_local

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/platform-engineering-labs/formae/internal/datastore"
	dssqlite "github.com/platform-engineering-labs/formae/internal/datastore/sqlite"
	"github.com/platform-engineering-labs/formae/internal/metastructure/forma_command"
	"github.com/platform-engineering-labs/formae/internal/metastructure/resource_update"
	"github.com/platform-engineering-labs/formae/internal/metastructure/testutil"
	"github.com/platform-engineering-labs/formae/internal/metastructure/util"
	"github.com/platform-engineering-labs/formae/internal/workflow_tests/test_helpers"
	pkgmodel "github.com/platform-engineering-labs/formae/pkg/model"
	pkgplugin "github.com/platform-engineering-labs/formae/pkg/plugin"
	"github.com/platform-engineering-labs/formae/pkg/plugin/resource"
)

// A successful create persists the resource row first and its progress
// second. These tests start the agent on a command left between those two
// writes: the create shows no progress while its managed row exists.

type createRecorder struct {
	mu     sync.Mutex
	labels []string
}

func (r *createRecorder) record(label string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.labels = append(r.labels, label)
}

func (r *createRecorder) created() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.labels...)
}

func recoveryTarget() pkgmodel.Target {
	return pkgmodel.Target{Label: "test-target", Namespace: "FakeAWS", Config: json.RawMessage(`{}`)}
}

func recoveryCreate(label, ksuid string) resource_update.ResourceUpdate {
	return resource_update.ResourceUpdate{
		DesiredState: pkgmodel.Resource{
			Label:      label,
			Type:       "FakeAWS::S3::Bucket",
			Stack:      "test-stack",
			Target:     "test-target",
			Ksuid:      ksuid,
			Properties: json.RawMessage(`{"name":"` + label + `"}`),
		},
		ResourceTarget: recoveryTarget(),
		Operation:      resource_update.OperationCreate,
		State:          resource_update.ResourceUpdateStateNotStarted,
	}
}

// startRecovery stores the command and the pre-crash resource row, then starts
// an agent on that database, which re-runs the incomplete command.
func startRecovery(t *testing.T, cmd *forma_command.FormaCommand, row *pkgmodel.Resource, overrides *pkgplugin.ResourcePluginOverrides) datastore.Datastore {
	t.Helper()
	cfg := test_helpers.NewTestMetastructureConfig()
	cfg.Agent.Datastore.DatastoreType = pkgmodel.SqliteDatastore
	cfg.Agent.Datastore.Sqlite = pkgmodel.SqliteConfig{FilePath: t.TempDir() + "/recovery.db"}

	db, err := dssqlite.NewDatastoreSQLite(context.Background(), &cfg.Agent.Datastore, "test")
	require.NoError(t, err)
	target := recoveryTarget()
	_, err = db.CreateTarget(&target)
	require.NoError(t, err)
	_, err = db.StoreResource(row, cmd.ID)
	require.NoError(t, err)
	require.NoError(t, db.StoreFormaCommand(cmd, cmd.ID))

	_, stop, err := test_helpers.NewTestMetastructureWithEverything(t, overrides, db, cfg)
	require.NoError(t, err)
	t.Cleanup(stop)
	return db
}

func finishedCommand(db datastore.Datastore) *forma_command.FormaCommand {
	incomplete, err := db.LoadIncompleteFormaCommands()
	if err != nil || len(incomplete) != 0 {
		return nil
	}
	commands, err := db.LoadFormaCommands()
	if err != nil || len(commands) != 1 {
		return nil
	}
	return commands[0]
}

func TestMetastructure_RecoveryCompletesCreateWhoseResourceWasPersisted(t *testing.T) {
	testutil.RunTestFromProjectRoot(t, func(t *testing.T) {
		recorder := &createRecorder{}
		overrides := &pkgplugin.ResourcePluginOverrides{
			Create: func(request *resource.CreateRequest) (*resource.CreateResult, error) {
				recorder.record(request.Label)
				return &resource.CreateResult{ProgressResult: &resource.ProgressResult{
					Operation:          resource.OperationCreate,
					OperationStatus:    resource.OperationStatusSuccess,
					NativeID:           "native-" + request.Label,
					ResourceProperties: json.RawMessage(`{"name":"` + request.Label + `"}`),
				}}, nil
			},
		}

		commandID := util.NewID()
		persisted := recoveryCreate("persisted-a", util.NewID())
		pending := recoveryCreate("pending-b", util.NewID())
		cmd := &forma_command.FormaCommand{Setup: &forma_command.SetupBoundary{Version: 1},
			ID: commandID, Command: pkgmodel.CommandApply, State: forma_command.CommandStateInProgress,
			ResourceUpdates: []resource_update.ResourceUpdate{persisted, pending},
		}
		row := persisted.DesiredState
		row.NativeID = "native-persisted-a"
		row.Managed = true
		row.ReadOnlyProperties = json.RawMessage(`{"Arn":"arn:persisted-a"}`)

		db := startRecovery(t, cmd, &row, overrides)

		var done *forma_command.FormaCommand
		assert.Eventually(t, func() bool {
			done = finishedCommand(db)
			return done != nil
		}, 8*time.Second, 50*time.Millisecond, "the recovered command finishes")
		require.NotNil(t, done)

		assert.Equal(t, forma_command.CommandStateSuccess, done.State)
		for _, ru := range done.ResourceUpdates {
			assert.Equal(t, resource_update.ResourceUpdateStateSuccess, ru.State, ru.DesiredState.Label)
			if ru.DesiredState.Label == "persisted-a" {
				found, progress := ru.FindProgress(resource.OperationCreate)
				require.True(t, found, "the persisted create records create progress")
				assert.Equal(t, "native-persisted-a", progress.NativeID)
				assert.Contains(t, string(ru.DesiredState.ReadOnlyProperties), "arn:persisted-a", "the result carries the persisted row's read-only properties")
				assert.NotEmpty(t, ru.Version, "the result carries the persisted row's version")
			}
		}
		assert.Equal(t, []string{"pending-b"}, recorder.created(), "only the create without a persisted resource reaches the provider")

		stored, err := db.LoadLatestResourceByKsuid(persisted.DesiredState.Ksuid)
		require.NoError(t, err)
		require.NotNil(t, stored)
		assert.Equal(t, "native-persisted-a", stored.NativeID, "the persisted resource keeps its identity")
	})
}

// A replace reuses the resource's KSUID for its create. While the replace's
// delete has not run, the stored row is the old resource, so the create must
// still reach the provider.
func TestMetastructure_RecoveryStillRunsCreateOfPendingReplace(t *testing.T) {
	testutil.RunTestFromProjectRoot(t, func(t *testing.T) {
		recorder := &createRecorder{}
		overrides := &pkgplugin.ResourcePluginOverrides{
			Create: func(request *resource.CreateRequest) (*resource.CreateResult, error) {
				recorder.record(request.Label)
				return &resource.CreateResult{ProgressResult: &resource.ProgressResult{
					Operation:          resource.OperationCreate,
					OperationStatus:    resource.OperationStatusSuccess,
					NativeID:           "native-new",
					ResourceProperties: json.RawMessage(`{"name":"replaced"}`),
				}}, nil
			},
			Read: func(request *resource.ReadRequest) (*resource.ReadResult, error) {
				return &resource.ReadResult{ResourceType: request.ResourceType, Properties: `{"name":"replaced"}`}, nil
			},
			Delete: func(request *resource.DeleteRequest) (*resource.DeleteResult, error) {
				return &resource.DeleteResult{ProgressResult: &resource.ProgressResult{
					Operation:       resource.OperationDelete,
					OperationStatus: resource.OperationStatusSuccess,
					NativeID:        request.NativeID,
				}}, nil
			},
		}

		commandID := util.NewID()
		ksuid := util.NewID()
		create := recoveryCreate("replaced", ksuid)
		create.GroupID = "replace-group"
		del := recoveryCreate("replaced", ksuid)
		del.Operation = resource_update.OperationDelete
		del.GroupID = "replace-group"
		del.DesiredState.NativeID = "native-old"
		del.PriorState = del.DesiredState
		cmd := &forma_command.FormaCommand{Setup: &forma_command.SetupBoundary{Version: 1},
			ID: commandID, Command: pkgmodel.CommandApply, State: forma_command.CommandStateInProgress,
			ResourceUpdates: []resource_update.ResourceUpdate{del, create},
		}
		row := del.DesiredState
		row.Managed = true

		db := startRecovery(t, cmd, &row, overrides)

		var done *forma_command.FormaCommand
		assert.Eventually(t, func() bool {
			done = finishedCommand(db)
			return done != nil
		}, 8*time.Second, 50*time.Millisecond, "the recovered command finishes")
		require.NotNil(t, done)

		assert.Equal(t, []string{"replaced"}, recorder.created(), "the replace's create reaches the provider")
		assert.Equal(t, forma_command.CommandStateSuccess, done.State)
		for _, ru := range done.ResourceUpdates {
			assert.Equal(t, resource_update.ResourceUpdateStateSuccess, ru.State, string(ru.Operation))
		}
		stored, err := db.LoadLatestResourceByKsuid(ksuid)
		require.NoError(t, err)
		require.NotNil(t, stored)
		assert.Equal(t, "native-new", stored.NativeID, "the replace stored the new resource")
	})
}

// recoverSingleCreate runs recovery on a command whose only update is one
// create with the given progress, left over a stored row, and reports the
// finished command and the creates that reached the provider.
func recoverSingleCreate(t *testing.T, progress []pkgplugin.TrackedProgress, managed bool) (*forma_command.FormaCommand, []string) {
	t.Helper()
	recorder := &createRecorder{}
	statusChecks := &createRecorder{}
	overrides := &pkgplugin.ResourcePluginOverrides{
		Create: func(request *resource.CreateRequest) (*resource.CreateResult, error) {
			recorder.record(request.Label)
			return &resource.CreateResult{ProgressResult: &resource.ProgressResult{
				Operation:          resource.OperationCreate,
				OperationStatus:    resource.OperationStatusSuccess,
				NativeID:           "native-recreated",
				ResourceProperties: json.RawMessage(`{"name":"only"}`),
			}}, nil
		},
		Status: func(request *resource.StatusRequest) (*resource.StatusResult, error) {
			statusChecks.record(request.NativeID)
			return &resource.StatusResult{ProgressResult: &resource.ProgressResult{
				Operation:       resource.OperationCreate,
				OperationStatus: resource.OperationStatusFailure,
				ErrorCode:       resource.OperationErrorCodeNotFound,
			}}, nil
		},
	}

	only := recoveryCreate("only", util.NewID())
	only.ProgressResult = progress
	cmd := &forma_command.FormaCommand{Setup: &forma_command.SetupBoundary{Version: 1},
		ID: util.NewID(), Command: pkgmodel.CommandApply, State: forma_command.CommandStateInProgress,
		ResourceUpdates: []resource_update.ResourceUpdate{only},
	}
	row := only.DesiredState
	row.NativeID = "native-only"
	row.Managed = managed

	db := startRecovery(t, cmd, &row, overrides)

	var done *forma_command.FormaCommand
	assert.Eventually(t, func() bool {
		done = finishedCommand(db)
		return done != nil
	}, 8*time.Second, 50*time.Millisecond, "the recovered command finishes")
	require.NotNil(t, done)
	if managed {
		assert.Empty(t, statusChecks.created(), "a persisted create is not polled again")
	}
	return done, recorder.created()
}

// When every unfinished update is a create that already persisted, recovery
// has nothing to dispatch and the command finishes from the recorded results.
func TestMetastructure_RecoveryFinishesCommandWhoseOnlyCreateWasPersisted(t *testing.T) {
	testutil.RunTestFromProjectRoot(t, func(t *testing.T) {
		done, created := recoverSingleCreate(t, nil, true)
		assert.Empty(t, created, "the persisted create does not reach the provider")
		assert.Equal(t, forma_command.CommandStateSuccess, done.State)
		require.Len(t, done.ResourceUpdates, 1)
		assert.Equal(t, resource_update.ResourceUpdateStateSuccess, done.ResourceUpdates[0].State)
	})
}

// An asynchronous create records in-progress progress before it finishes. A
// crash after its success persisted the row, but before the success progress,
// leaves that in-progress entry behind; the row still decides.
func TestMetastructure_RecoveryCompletesAsyncCreateWhoseResourceWasPersisted(t *testing.T) {
	testutil.RunTestFromProjectRoot(t, func(t *testing.T) {
		inProgress := []pkgplugin.TrackedProgress{{ProgressResult: resource.ProgressResult{
			Operation:       resource.OperationCreate,
			OperationStatus: resource.OperationStatusInProgress,
			RequestID:       "request-only",
		}}}
		done, created := recoverSingleCreate(t, inProgress, true)
		assert.Empty(t, created, "the persisted create does not reach the provider")
		assert.Equal(t, forma_command.CommandStateSuccess, done.State)
		require.Len(t, done.ResourceUpdates, 1)
		assert.Equal(t, resource_update.ResourceUpdateStateSuccess, done.ResourceUpdates[0].State)
		_, progress := done.ResourceUpdates[0].FindProgress(resource.OperationCreate)
		require.NotNil(t, progress)
		assert.Equal(t, "native-only", progress.NativeID)
	})
}

// A row that is not managed was not written by this create, so the create runs.
func TestMetastructure_RecoveryRunsCreateOverUnmanagedRow(t *testing.T) {
	testutil.RunTestFromProjectRoot(t, func(t *testing.T) {
		_, created := recoverSingleCreate(t, nil, false)
		assert.Equal(t, []string{"only"}, created, "the create reaches the provider")
	})
}
