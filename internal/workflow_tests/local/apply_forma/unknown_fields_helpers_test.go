// © 2026 Platform Engineering Labs Inc.
//
// SPDX-License-Identifier: FSL-1.1-ALv2

//go:build unit

package workflow_tests_local

// Harness for the unknown-field tests: a simulated provider that keeps one
// live document per resource, and an agent environment that can sync, apply,
// discover, extract, restart and switch the plugin schema between steps.

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/sjson"

	dssqlite "github.com/platform-engineering-labs/formae/internal/datastore/sqlite"
	"github.com/platform-engineering-labs/formae/internal/metastructure"
	"github.com/platform-engineering-labs/formae/internal/metastructure/config"
	"github.com/platform-engineering-labs/formae/internal/metastructure/forma_command"
	"github.com/platform-engineering-labs/formae/internal/metastructure/testutil"
	"github.com/platform-engineering-labs/formae/internal/testplugin/fakeaws"
	"github.com/platform-engineering-labs/formae/internal/workflow_tests/test_helpers"
	apimodel "github.com/platform-engineering-labs/formae/pkg/api/model"
	pkgmodel "github.com/platform-engineering-labs/formae/pkg/model"
	"github.com/platform-engineering-labs/formae/pkg/plugin"
	"github.com/platform-engineering-labs/formae/pkg/plugin/resource"
)

const (
	evoLabel      = "evo"
	evoControlID  = "evo-control"
	evoTarget     = "evo-target"
	unmanagedName = "$unmanaged"
)

// evoDeclared is the forma's declaration: every v1 field, one value each.
const evoDeclared = `{
  "Name":"evo",
  "Mode":"a",
  "Config":{"Mode":"m","Size":1},
  "Rules":[{"Id":"r1","Action":"allow"}],
  "Steps":[{"Name":"s1"}],
  "Members":[{"Key":"k1","Value":"v1"}],
  "Spec":{"A":"x"},
  "Tags":{"env":"dev"},
  "Policy":{"Statement":"s"},
  "Node":{"Name":"n1","Child":{"Name":"c1"}},
  "Routes":{"r1":{"Target":"t1"}}
}`

// evoCloud is the simulated provider: one live document for the evolving
// resource, mutable out of band, plus plain documents for other resources.
type evoCloud struct {
	t       *testing.T
	mu      sync.Mutex
	doc     string
	others  map[string]string       // other resources by native ID (= label)
	onWrite func(doc string) string // provider-side additions at create only
	reads   int
	lists   int
	updates []resource.UpdateRequest
	// fullBodyContract is a full-body plugin keeping the plugin contract: its
	// body is the prior properties with formae's patch applied.
	fullBodyContract bool
	// holdStatus keeps an asynchronous update in progress until released.
	holdStatus bool
	// statusFail makes the next released Status answer a failure with this
	// message; the pending write is dropped.
	statusFail string
	// beforeNextRead runs once, under the lock, right before the next read of
	// the evolving resource: a change landing between submit and formae's read.
	beforeNextRead func(doc string) string
	// async makes updates return InProgress; the write lands when Status is
	// polled. Used to stop the agent in the middle of an update.
	async      bool
	pendingDoc string
	statusSeen int
	// creates counts creates of the evolving resource (a replace creates again).
	creates int
	// deletes counts deletes of the evolving resource (a replace or a destroy).
	deletes int
	// deleted marks the evolving resource as gone from the cloud (List no
	// longer returns it) until the next create.
	deleted bool
	// restoreDefaults are provider defaults: after an update the provider puts
	// each path back with its value when the update left it unset.
	restoreDefaults map[string]any
	// restoreOnRead delays restoreDefaults: the update result still lacks the
	// default, the next read shows it (a provider that fills it asynchronously).
	restoreOnRead  bool
	restorePending bool
	// requiredOnWrite are paths the provider cannot write the resource without:
	// an update leaving one unset fails with the provider's error, nothing written.
	requiredOnWrite []string
	// partialFailPath makes an update apply formae's patch except at this path
	// (left as it was), store the result and answer Failure with the resulting
	// properties: a provider that half-applied the update.
	partialFailPath string
	// hideReserved makes the plugin keep cloud-reserved tags (keys starting with
	// "aws:") out of what it returns, as a plugin must: the user can never set
	// them, so they are not state. The cloud document keeps them. This is the
	// plugin's own code; there is no schema hint for reserved entries.
	hideReserved bool
	// controlDoc, when set, makes List also return a second resource of the
	// evolving type (native ID evoControlID) that Read answers with this
	// document. Discovery tests use it as a positive control: once it is stored,
	// the discovery run that also read the evolving resource has finished.
	controlDoc string
	// errs are failures inside the plugin overrides. Those run on agent
	// goroutines, where require/t.Fatal would hang the command instead of
	// failing the test; they record the error, answer with a failed result,
	// and the test fails at cleanup.
	errs []error
}

// failUpdate records err and answers the update as failed. Caller holds mu.
func (c *evoCloud) failUpdate(nativeID string, err error) (*resource.UpdateResult, error) {
	c.errs = append(c.errs, err)
	return &resource.UpdateResult{ProgressResult: &resource.ProgressResult{
		Operation: resource.OperationUpdate, OperationStatus: resource.OperationStatusFailure,
		NativeID: nativeID, StatusMessage: "test plugin: " + err.Error(),
		ErrorCode: resource.OperationErrorCodeInternalFailure,
	}}, nil
}

// readFired reports whether the read armed with armRead has happened.
func (c *evoCloud) readFired() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.beforeNextRead == nil
}

// visible is what the plugin returns for doc: with hideReserved, Tags keys
// starting with "aws:" are left out. Caller holds mu.
func (c *evoCloud) visible(doc string) string {
	if !c.hideReserved {
		return doc
	}
	var m map[string]any
	if json.Unmarshal([]byte(doc), &m) != nil {
		return doc
	}
	tags, ok := m["Tags"].(map[string]any)
	if !ok {
		return doc
	}
	hid := false
	for k := range tags {
		if strings.HasPrefix(k, "aws:") {
			delete(tags, k)
			hid = true
		}
	}
	if hid && len(tags) == 0 {
		delete(m, "Tags") // only reserved entries: the plugin returns no Tags at all
	}
	out, err := json.Marshal(m)
	if err != nil {
		return doc
	}
	return string(out)
}

// patchTouches reports whether the JSON patch has an op on field (dotted path)
// or below it.
func patchTouches(patchDoc *string, field string) bool {
	if patchDoc == nil {
		return false
	}
	var ops []struct {
		Path string `json:"path"`
	}
	if json.Unmarshal([]byte(*patchDoc), &ops) != nil {
		return false
	}
	ptr := "/" + strings.ReplaceAll(field, ".", "/")
	for _, op := range ops {
		if op.Path == ptr || strings.HasPrefix(op.Path, ptr+"/") {
			return true
		}
	}
	return false
}

// carryReserved puts the cloud's hidden reserved tags back into a body the
// plugin is about to write. Caller holds mu.
func (c *evoCloud) carryReserved(body string) string {
	if !c.hideReserved {
		return body
	}
	var cur map[string]any
	if json.Unmarshal([]byte(c.doc), &cur) != nil {
		return body
	}
	tags, _ := cur["Tags"].(map[string]any)
	for k, v := range tags {
		if strings.HasPrefix(k, "aws:") {
			body, _ = sjson.Set(body, "Tags."+strings.ReplaceAll(k, ".", `\.`), v)
		}
	}
	return body
}

func (c *evoCloud) get() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.doc
}

func (c *evoCloud) setDoc(doc string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.doc = doc
}

func (c *evoCloud) set(path string, value any) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out, err := sjson.Set(c.doc, path, value)
	require.NoError(c.t, err)
	c.doc = out
}

func (c *evoCloud) setRaw(path, raw string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out, err := sjson.SetRaw(c.doc, path, raw)
	require.NoError(c.t, err)
	c.doc = out
}

func (c *evoCloud) del(path string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out, err := sjson.Delete(c.doc, path)
	require.NoError(c.t, err)
	c.doc = out
}

// armRead makes the next read see doc changed by f.
func (c *evoCloud) armRead(f func(string) string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.beforeNextRead = f
}

func (c *evoCloud) readCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reads
}

func (c *evoCloud) listCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.lists
}

func (c *evoCloud) updateRequests() []resource.UpdateRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]resource.UpdateRequest(nil), c.updates...)
}

func (c *evoCloud) other(nativeID string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.others[nativeID]
}

// applyPatch applies an RFC 6902 document strictly, the way a JSON-patch
// provider does: "add" needs an existing parent and inserts into arrays (or
// appends with "-"); "replace" and "remove" need an existing target; the path
// "" addresses the whole document. Any other op, or a path that does not
// resolve, is an error. Keys are JSON-pointer unescaped and may contain dots.
func applyPatch(doc string, patchDoc *string) (string, error) {
	if patchDoc == nil || *patchDoc == "" {
		return doc, nil
	}
	var ops []map[string]any
	if err := json.Unmarshal([]byte(*patchDoc), &ops); err != nil {
		return "", fmt.Errorf("patch document: %w", err)
	}
	var root any
	if err := json.Unmarshal([]byte(doc), &root); err != nil {
		return "", fmt.Errorf("document: %w", err)
	}
	for _, op := range ops {
		opType, _ := op["op"].(string)
		path, _ := op["path"].(string)
		switch opType {
		case "add", "replace", "remove":
		default:
			return "", fmt.Errorf("unsupported patch op %q at %q", opType, path)
		}
		if path == "" {
			if opType == "remove" {
				return "", fmt.Errorf("remove of the whole document")
			}
			root = op["value"]
			continue
		}
		if !strings.HasPrefix(path, "/") {
			return "", fmt.Errorf("patch path %q does not start with /", path)
		}
		var parts []string
		for _, p := range strings.Split(path[1:], "/") {
			parts = append(parts, strings.ReplaceAll(strings.ReplaceAll(p, "~1", "/"), "~0", "~"))
		}
		var err error
		if root, err = patchAt(root, parts, opType, op["value"]); err != nil {
			return "", fmt.Errorf("%s %s: %w", opType, path, err)
		}
	}
	out, err := json.Marshal(root)
	return string(out), err
}

func patchAt(node any, parts []string, opType string, value any) (any, error) {
	key := parts[0]
	last := len(parts) == 1
	switch n := node.(type) {
	case map[string]any:
		if last {
			_, exists := n[key]
			switch opType {
			case "add":
				n[key] = value
			case "replace":
				if !exists {
					return nil, fmt.Errorf("target %q does not exist", key)
				}
				n[key] = value
			case "remove":
				if !exists {
					return nil, fmt.Errorf("target %q does not exist", key)
				}
				delete(n, key)
			}
			return n, nil
		}
		child, ok := n[key]
		if !ok {
			return nil, fmt.Errorf("parent %q does not exist", key)
		}
		next, err := patchAt(child, parts[1:], opType, value)
		if err != nil {
			return nil, err
		}
		n[key] = next
		return n, nil
	case []any:
		i := len(n)
		if key == "-" {
			if !last || opType != "add" {
				return nil, fmt.Errorf("\"-\" only appends")
			}
		} else {
			var err error
			if i, err = strconv.Atoi(key); err != nil {
				return nil, fmt.Errorf("array index %q", key)
			}
			limit := len(n)
			if !last || opType != "add" {
				limit = len(n) - 1
			}
			if i < 0 || i > limit {
				return nil, fmt.Errorf("array index %d out of range (len %d)", i, len(n))
			}
		}
		if last {
			switch opType {
			case "add":
				n = append(n, nil)
				copy(n[i+1:], n[i:])
				n[i] = value
			case "replace":
				n[i] = value
			case "remove":
				n = append(n[:i], n[i+1:]...)
			}
			return n, nil
		}
		next, err := patchAt(n[i], parts[1:], opType, value)
		if err != nil {
			return nil, err
		}
		n[i] = next
		return n, nil
	default:
		return nil, fmt.Errorf("path %v below a scalar", parts)
	}
}

func (c *evoCloud) overrides() *plugin.ResourcePluginOverrides {
	return &plugin.ResourcePluginOverrides{
		Create: func(r *resource.CreateRequest) (*resource.CreateResult, error) {
			c.mu.Lock()
			defer c.mu.Unlock()
			if r.ResourceType != fakeaws.EvolvingResourceType {
				if c.others == nil {
					c.others = map[string]string{}
				}
				c.others[r.Label] = string(r.Properties)
				return &resource.CreateResult{ProgressResult: &resource.ProgressResult{
					Operation: resource.OperationCreate, OperationStatus: resource.OperationStatusSuccess,
					NativeID: r.Label, ResourceProperties: r.Properties,
				}}, nil
			}
			c.creates++
			c.deleted = false
			c.doc = string(r.Properties)
			if c.onWrite != nil {
				c.doc = c.onWrite(c.doc)
			}
			if c.restoreOnRead && len(c.restoreDefaults) > 0 {
				c.restorePending = true // the default shows on the first read after the create
			}
			return &resource.CreateResult{ProgressResult: &resource.ProgressResult{
				Operation:          resource.OperationCreate,
				OperationStatus:    resource.OperationStatusSuccess,
				NativeID:           evoLabel,
				ResourceProperties: json.RawMessage(c.visible(c.doc)),
			}}, nil
		},
		Read: func(r *resource.ReadRequest) (*resource.ReadResult, error) {
			c.mu.Lock()
			defer c.mu.Unlock()
			if r.ResourceType != fakeaws.EvolvingResourceType {
				return &resource.ReadResult{ResourceType: r.ResourceType, Properties: c.others[r.NativeID]}, nil
			}
			if c.controlDoc != "" && r.NativeID == evoControlID {
				return &resource.ReadResult{ResourceType: r.ResourceType, Properties: c.controlDoc}, nil
			}
			c.reads++
			if c.beforeNextRead != nil {
				c.doc = c.beforeNextRead(c.doc)
				c.beforeNextRead = nil
			}
			if c.restorePending {
				c.restorePending = false
				for p, v := range c.restoreDefaults {
					if gjsonGet(c.doc, p) == nil {
						c.doc, _ = sjson.Set(c.doc, p, v)
					}
				}
			}
			return &resource.ReadResult{ResourceType: r.ResourceType, Properties: c.visible(c.doc)}, nil
		},
		Update: func(r *resource.UpdateRequest) (*resource.UpdateResult, error) {
			c.mu.Lock()
			defer c.mu.Unlock()
			if r.ResourceType != fakeaws.EvolvingResourceType {
				next, err := applyPatch(c.others[r.NativeID], r.PatchDocument)
				if err != nil {
					return c.failUpdate(r.NativeID, err)
				}
				c.others[r.NativeID] = next
				return &resource.UpdateResult{ProgressResult: &resource.ProgressResult{
					Operation: resource.OperationUpdate, OperationStatus: resource.OperationStatusSuccess,
					NativeID: r.NativeID, ResourceProperties: json.RawMessage(c.others[r.NativeID]),
				}}, nil
			}
			c.updates = append(c.updates, *r)
			next := c.doc
			if c.fullBodyContract {
				// Plugin contract: the body is the prior properties (formae's
				// fresh read) with formae's patch applied, removals included.
				var err error
				if next, err = applyPatch(string(r.PriorProperties), r.PatchDocument); err != nil {
					return c.failUpdate(r.NativeID, err)
				}
				// A plugin writing whole bodies carries over the reserved
				// entries it hides.
				next = c.carryReserved(next)
				// Prior values of secret fields reach the plugin masked; a
				// plugin keeping the contract never writes them back: a secret
				// formae's patch does not touch keeps its cloud value.
				schema := fakeaws.EvolvingSchema(fakeaws.CurrentEvolvingSchemaVersion())
				for f, h := range schema.Hints {
					if !h.Opaque || patchTouches(r.PatchDocument, f) {
						continue
					}
					if cur := gjsonGet(c.doc, f); cur != nil {
						next, _ = sjson.Set(next, f, cur)
					} else {
						next, _ = sjson.Delete(next, f)
					}
				}
			} else {
				var err error
				// The plugin translates formae's patch against what it showed
				// formae (reserved entries hidden), then keeps those entries.
				if next, err = applyPatch(c.visible(next), r.PatchDocument); err != nil {
					return c.failUpdate(r.NativeID, err)
				}
				// A JSON-patch plugin translating formae's patch also keeps the
				// reserved entries it hides when formae (re)creates their map.
				next = c.carryReserved(next)
			}
			if c.partialFailPath != "" {
				if old := gjsonGet(c.doc, c.partialFailPath); old != nil {
					next, _ = sjson.Set(next, c.partialFailPath, old)
				} else {
					next, _ = sjson.Delete(next, c.partialFailPath) // a failed addition leaves it absent
				}
				for p, v := range c.restoreDefaults {
					if gjsonGet(next, p) == nil {
						next, _ = sjson.Set(next, p, v)
					}
				}
				c.doc = next
				return &resource.UpdateResult{ProgressResult: &resource.ProgressResult{
					Operation: resource.OperationUpdate, OperationStatus: resource.OperationStatusFailure,
					NativeID: r.NativeID, StatusMessage: "provider: " + c.partialFailPath + " could not be changed",
					ErrorCode: resource.OperationErrorCodeInvalidRequest, ResourceProperties: json.RawMessage(c.visible(c.doc)),
				}}, nil
			}
			for _, p := range c.requiredOnWrite {
				if gjsonGet(next, p) == nil {
					return &resource.UpdateResult{ProgressResult: &resource.ProgressResult{
						Operation: resource.OperationUpdate, OperationStatus: resource.OperationStatusFailure,
						NativeID: r.NativeID, StatusMessage: "provider: " + p + " is required",
						ErrorCode: resource.OperationErrorCodeInvalidRequest,
					}}, nil
				}
			}
			if c.restoreOnRead {
				c.restorePending = len(c.restoreDefaults) > 0
			} else {
				for p, v := range c.restoreDefaults {
					if gjsonGet(next, p) == nil {
						next, _ = sjson.Set(next, p, v)
					}
				}
			}
			if c.async {
				c.pendingDoc = next
				return &resource.UpdateResult{ProgressResult: &resource.ProgressResult{
					Operation: resource.OperationUpdate, OperationStatus: resource.OperationStatusInProgress,
					RequestID: "evo-update", NativeID: r.NativeID,
				}}, nil
			}
			c.doc = next
			return &resource.UpdateResult{ProgressResult: &resource.ProgressResult{
				Operation:          resource.OperationUpdate,
				OperationStatus:    resource.OperationStatusSuccess,
				NativeID:           r.NativeID,
				ResourceProperties: json.RawMessage(c.visible(c.doc)),
			}}, nil
		},
		Status: func(r *resource.StatusRequest) (*resource.StatusResult, error) {
			c.mu.Lock()
			defer c.mu.Unlock()
			c.statusSeen++
			if c.holdStatus {
				return &resource.StatusResult{ProgressResult: &resource.ProgressResult{
					Operation: resource.OperationUpdate, OperationStatus: resource.OperationStatusInProgress,
					RequestID: r.RequestID, NativeID: evoLabel,
				}}, nil
			}
			if c.statusFail != "" {
				msg := c.statusFail
				c.statusFail = ""
				c.pendingDoc = ""
				return &resource.StatusResult{ProgressResult: &resource.ProgressResult{
					Operation: resource.OperationUpdate, OperationStatus: resource.OperationStatusFailure,
					RequestID: r.RequestID, NativeID: evoLabel, StatusMessage: msg,
					ErrorCode: resource.OperationErrorCodeInvalidRequest,
				}}, nil
			}
			if c.pendingDoc != "" {
				c.doc = c.pendingDoc
				c.pendingDoc = ""
			}
			return &resource.StatusResult{ProgressResult: &resource.ProgressResult{
				Operation: resource.OperationUpdate, OperationStatus: resource.OperationStatusSuccess,
				RequestID: r.RequestID, NativeID: evoLabel, ResourceProperties: json.RawMessage(c.visible(c.doc)),
			}}, nil
		},
		Delete: func(r *resource.DeleteRequest) (*resource.DeleteResult, error) {
			c.mu.Lock()
			if r.ResourceType == fakeaws.EvolvingResourceType {
				c.deletes++
				c.deleted = true
			}
			c.mu.Unlock()
			return &resource.DeleteResult{ProgressResult: &resource.ProgressResult{
				Operation:       resource.OperationDelete,
				OperationStatus: resource.OperationStatusSuccess,
				NativeID:        r.NativeID,
			}}, nil
		},
		List: func(r *resource.ListRequest) (*resource.ListResult, error) {
			c.mu.Lock()
			defer c.mu.Unlock()
			if r.ResourceType != fakeaws.EvolvingResourceType {
				return &resource.ListResult{}, nil
			}
			c.lists++
			ids := []string{}
			if !c.deleted {
				ids = append(ids, evoLabel)
			}
			if c.controlDoc != "" {
				ids = append(ids, evoControlID)
			}
			return &resource.ListResult{NativeIDs: ids}, nil
		},
	}
}

type evoEnv struct {
	t        *testing.T
	m        *metastructure.Metastructure
	cloud    *evoCloud
	stack    string
	declared string
	cfg      *pkgmodel.Config
	stop     func()
	// policies attached to the stack in every forma (e.g. auto-reconcile)
	policies []json.RawMessage
	// discoverable marks the target discoverable in every forma
	discoverable bool
	// extra resources added to every forma (e.g. a dependent)
	extra []pkgmodel.Resource
}

type evoOpts struct {
	onWrite      func(string) string
	declared     string // defaults to evoDeclared
	policies     []json.RawMessage
	discoverable bool // type and target discoverable
	extra        []pkgmodel.Resource
	plugin       int32 // schema version the plugin serves from the start (default V1)
	pkg          int32 // schema version of the package the create is applied with (default V1)
}

func newEvoEnv(t *testing.T, onWrite func(string) string) *evoEnv {
	return newEvoEnvWith(t, evoOpts{onWrite: onWrite})
}

// startEvoAgent starts an agent on a sqlite file that survives restarts.
func startEvoAgent(t *testing.T, o evoOpts) *evoEnv {
	t.Helper()
	plugin := o.plugin
	if plugin == 0 {
		plugin = fakeaws.EvolvingSchemaV1
	}
	fakeaws.SetEvolvingSchemaVersion(plugin)
	fakeaws.SetEvolvingDiscoverable(o.discoverable)
	t.Cleanup(func() {
		fakeaws.SetEvolvingSchemaVersion(fakeaws.EvolvingSchemaV1)
		fakeaws.SetEvolvingDiscoverable(false)
	})
	declared := o.declared
	if declared == "" {
		declared = evoDeclared
	}
	cfg := test_helpers.NewTestMetastructureConfig()
	cfg.Agent.Datastore.Sqlite.FilePath = t.TempDir() + "/no-reset-evo.db"
	e := &evoEnv{
		t: t, cloud: &evoCloud{t: t, onWrite: o.onWrite}, stack: "evo-stack", declared: declared,
		cfg: cfg, policies: o.policies, discoverable: o.discoverable, extra: o.extra,
	}
	e.start()
	t.Cleanup(func() {
		if e.stop != nil {
			e.stop()
		}
		e.cloud.mu.Lock()
		defer e.cloud.mu.Unlock()
		for _, err := range e.cloud.errs {
			t.Errorf("test plugin: %v", err)
		}
	})
	return e
}

func (e *evoEnv) start() {
	e.t.Helper()
	db, err := dssqlite.NewDatastoreSQLite(context.Background(), &e.cfg.Agent.Datastore, "test")
	require.NoError(e.t, err)
	m, stop, err := test_helpers.NewTestMetastructureWithEverything(e.t, e.cloud.overrides(), db, e.cfg)
	require.NoError(e.t, err)
	e.m, e.stop = m, stop
}

// restart stops the agent and starts a new one on the same datastore file.
func (e *evoEnv) restart() {
	e.t.Helper()
	e.stop()
	e.stop = nil
	e.start()
}

// newEvoEnvWith starts an agent, applies the declaration with schema V1 and
// waits for the create to finish.
func newEvoEnvWith(t *testing.T, o evoOpts) *evoEnv {
	t.Helper()
	e := startEvoAgent(t, o)
	pkg := o.pkg
	if pkg == 0 {
		pkg = fakeaws.EvolvingSchemaV1
	}
	resp, err := e.m.ApplyForma(e.forma(e.declared, pkg),
		&config.FormaCommandConfig{Mode: pkgmodel.FormaApplyModeReconcile}, "test-client-id", "", "")
	require.NoError(t, err)
	e.waitIdle("initial create")
	require.True(t, e.commandSucceeded(resp), "the initial create (extra resources included) succeeds")
	require.Equal(t, 1, e.versions(), "create stores exactly one version")
	return e
}

func (e *evoEnv) forma(props string, schemaVersion int32) *pkgmodel.Forma {
	resources := []pkgmodel.Resource{{
		Label:      evoLabel,
		Type:       fakeaws.EvolvingResourceType,
		Stack:      e.stack,
		Target:     evoTarget,
		Schema:     fakeaws.EvolvingSchema(schemaVersion),
		Properties: json.RawMessage(props),
	}}
	resources = append(resources, e.extra...)
	return &pkgmodel.Forma{
		Stacks:    []pkgmodel.Stack{{Label: e.stack, Policies: e.policies}},
		Resources: resources,
		Targets: []pkgmodel.Target{{Label: evoTarget, Namespace: "FakeAWS", Config: json.RawMessage(`{}`),
			Discoverable: e.discoverable}},
	}
}

func (e *evoEnv) waitIdle(what string) {
	e.t.Helper()
	require.Eventually(e.t, func() bool {
		incomplete, err := e.m.Datastore.LoadIncompleteFormaCommands()
		return err == nil && len(incomplete) == 0
	}, 20*time.Second, 50*time.Millisecond, "%s did not finish", what)
}

// sync forces one sync cycle and waits until it read the resource and the
// agent is idle again. With a second resource in the forma the namespace rate
// limiter holds one of the two reads for about a second, so the wait then
// covers that window too; otherwise the next ForceSync would land on a cycle
// still running and be dropped.
func (e *evoEnv) sync() {
	e.t.Helper()
	e.waitIdle("before sync")
	before := e.cloud.readCount()
	require.NoError(e.t, e.m.ForceSync())
	require.Eventually(e.t, func() bool { return e.cloud.readCount() > before },
		20*time.Second, 50*time.Millisecond, "sync read did not run")
	e.waitIdle("sync")
	settle := 300 * time.Millisecond
	if len(e.extra) > 0 {
		settle = 1500 * time.Millisecond
	}
	time.Sleep(settle)
	e.waitIdle("sync persist")
}

// discover forces one discovery run and waits until it listed and settled.
func (e *evoEnv) discover() {
	e.t.Helper()
	before := e.cloud.listCount()
	require.NoError(e.t, e.m.ForceDiscovery())
	require.Eventually(e.t, func() bool { return e.cloud.listCount() > before },
		15*time.Second, 50*time.Millisecond, "discovery did not list")
	e.waitIdle("discovery")
	time.Sleep(500 * time.Millisecond)
	e.waitIdle("discovery persist")
}

// discoverAndWait runs one discovery and waits until the run is decided: a
// discovery command that did not exist before and still holds nativeID is
// final, and it succeeded. Discovery puts every resource one List returned into
// one sync command, applies the filters inside it and drops the updates of
// filtered resources, so pass a resource the filters keep: once that command
// is final, every resource of the same List is decided. A failed command fails
// the test, so an error can never pass for an excluded resource. waitIdle does
// not see sync commands.
func (e *evoEnv) discoverAndWait(nativeID string) {
	e.t.Helper()
	discoveryCmds := func() ([]*forma_command.FormaCommand, error) {
		cmds, err := e.m.Datastore.LoadFormaCommands()
		if err != nil {
			return nil, err
		}
		var out []*forma_command.FormaCommand
		for _, c := range cmds {
			if c.Source == forma_command.SourceDiscovery {
				out = append(out, c)
			}
		}
		return out, nil
	}
	before, err := discoveryCmds()
	require.NoError(e.t, err)
	seen := map[string]bool{}
	for _, c := range before {
		seen[c.ID] = true
	}
	e.discover()
	var done *forma_command.FormaCommand
	require.Eventually(e.t, func() bool {
		cmds, err := discoveryCmds()
		if err != nil {
			return false
		}
		for _, c := range cmds {
			if seen[c.ID] || !c.IsInFinalState() {
				continue
			}
			for _, ru := range c.ResourceUpdates {
				if ru.DesiredState.NativeID == nativeID {
					done = c
					return true
				}
			}
		}
		return false
	}, 20*time.Second, 50*time.Millisecond, "no new discovery command holding %s finished", nativeID)
	require.Equal(e.t, forma_command.CommandStateSuccess, done.State, "the discovery command succeeded")
}

func (e *evoEnv) versionsIn(stack, label string) int {
	e.t.Helper()
	all, err := e.m.Datastore.LoadAllResourceVersions()
	require.NoError(e.t, err)
	n := 0
	for _, v := range all {
		if v.Resource != nil && v.Resource.Label == label && v.Resource.Stack == stack {
			n++
		}
	}
	return n
}

func (e *evoEnv) versions() int { return e.versionsIn(e.stack, evoLabel) }

func (e *evoEnv) driftCount() int {
	e.t.Helper()
	d, err := e.m.ListDrift(e.stack)
	require.NoError(e.t, err)
	return len(d.ModifiedResources)
}

func (e *evoEnv) storedIn(stack, label string) *pkgmodel.Resource {
	e.t.Helper()
	r, err := e.findStored(stack, label)
	require.NoError(e.t, err)
	return r
}

// pollStored is storedIn for require.Eventually conditions, which run on
// another goroutine and must not fail the test: a load error reads as not yet
// stored.
func (e *evoEnv) pollStored(stack, label string) *pkgmodel.Resource {
	r, _ := e.findStored(stack, label)
	return r
}

func (e *evoEnv) findStored(stack, label string) (*pkgmodel.Resource, error) {
	byStack, err := e.m.Datastore.LoadAllResourcesByStack()
	if err != nil {
		return nil, err
	}
	for _, r := range byStack[stack] {
		if r.Label == label {
			return r, nil
		}
	}
	return nil, nil
}

func (e *evoEnv) stored() *pkgmodel.Resource {
	e.t.Helper()
	r := e.storedIn(e.stack, evoLabel)
	require.NotNil(e.t, r, "resource %s not stored", evoLabel)
	return r
}

func isReconcileRejected(err error) bool {
	if err == nil {
		return false
	}
	if _, ok := err.(apimodel.FormaReconcileRejectedError); ok {
		return true
	}
	_, ok := err.(*apimodel.ErrorResponse[apimodel.FormaReconcileRejectedError])
	return ok
}

// outcome classifies how formae answered a submitted forma.
type outcome string

const (
	accepted       outcome = "accepted"
	driftRejected  outcome = "rejected: drift"
	schemaRejected outcome = "rejected: schema changed in the cloud"
	pluginTooOld   outcome = "rejected: field not known to the agent's plugin"
	// packageBehind: an outside change to a field the plugin knows but the
	// code's package cannot express. Not drift; its own error.
	packageBehind outcome = "rejected: the package cannot express a field the cloud has"
	otherError    outcome = "other error"
)

// Markers of the two errors the fix introduces. They do not exist yet; the
// build replaces these string matches with the typed errors.
const (
	schemaChangedMarker = "schema changed in the cloud"
	pluginTooOldMarker  = "not known to the agent's plugin"
	// The advice the errors must give: soft reconcile fails on fields the code
	// does not have, and the user must be told the step they can take.
	packageBehindMarker  = "not in the package's schema"
	upgradePackageMarker = "upgrade the package"
)

func classify(t *testing.T, err error) outcome {
	t.Helper()
	switch {
	case err == nil:
		return accepted
	// Order: plugin too old, then a reconcile rejection that
	// carries drift (it has an ObservationID; drift wins even when it also lists
	// package-behind or schema-change findings), then package-behind and schema
	// change (an A-only rejection in the reconcile-rejected envelope has no
	// ObservationID).
	case strings.Contains(err.Error(), pluginTooOldMarker):
		return pluginTooOld
	case driftObservationID(err) != "":
		return driftRejected
	case strings.Contains(errText(err), schemaChangedMarker):
		return schemaRejected
	case strings.Contains(errText(err), packageBehindMarker):
		return packageBehind
	case isReconcileRejected(err):
		return driftRejected
	default:
		t.Logf("submit error: %v", err)
		return otherError
	}
}

// driftObservationID returns the ObservationID of a reconcile rejection, if any.
func driftObservationID(err error) string {
	switch e := err.(type) {
	case apimodel.FormaReconcileRejectedError:
		return e.ObservationID
	case *apimodel.ErrorResponse[apimodel.FormaReconcileRejectedError]:
		return e.Data.ObservationID
	}
	return ""
}

// errText is the error message plus its JSON, where typed errors carry their
// findings.
func errText(err error) string {
	raw, _ := json.Marshal(err)
	return err.Error() + string(raw)
}

// check simulates a reconcile of props (soft, or hard with force) and reports
// the outcome and whether it plans any change.
func (e *evoEnv) check(props string, schemaVersion int32, force bool) (outcome, bool) {
	e.t.Helper()
	resp, err := e.m.ApplyForma(e.forma(props, schemaVersion),
		&config.FormaCommandConfig{Mode: pkgmodel.FormaApplyModeReconcile, Simulate: true, Force: force}, "test-client-id", "", "")
	o := classify(e.t, err)
	if o != accepted {
		return o, false
	}
	require.NotNil(e.t, resp, "an accepted simulation returns a response")
	return o, resp.Simulation.ChangesRequired
}

// simulate is the soft-reconcile check of props.
func (e *evoEnv) simulate(props string, schemaVersion int32) (outcome, bool) {
	e.t.Helper()
	return e.check(props, schemaVersion, false)
}

// apply submits props in reconcile mode and waits; it returns the error (nil
// if accepted) and whether the command succeeded.
func (e *evoEnv) apply(props string, schemaVersion int32, force bool) (error, bool) {
	return e.applyMode(props, schemaVersion, pkgmodel.FormaApplyModeReconcile, force)
}

func (e *evoEnv) applyMode(props string, schemaVersion int32, mode pkgmodel.FormaApplyMode, force bool) (error, bool) {
	e.t.Helper()
	resp, err := e.m.ApplyForma(e.forma(props, schemaVersion),
		&config.FormaCommandConfig{Mode: mode, Force: force}, "test-client-id", "", "")
	if err != nil {
		return err, false
	}
	e.waitIdle("apply")
	return nil, e.commandSucceeded(resp)
}

func (e *evoEnv) commandSucceeded(resp *apimodel.SubmitCommandResponse) bool {
	e.t.Helper()
	if resp == nil {
		return false
	}
	if resp.CommandID == "" {
		if resp.Simulation.ChangesRequired {
			e.t.Logf("changes required but no command was created")
		}
		return !resp.Simulation.ChangesRequired
	}
	cmds, err := e.m.Datastore.LoadFormaCommands()
	require.NoError(e.t, err)
	for _, c := range cmds {
		if c.ID == resp.CommandID {
			if string(c.State) != "Success" {
				for _, ru := range c.ResourceUpdates {
					e.t.Logf("command %s: %s %s state=%s failure=%q", c.State, ru.DesiredState.Label,
						ru.Operation, ru.State, ru.MostRecentFailureMessage())
				}
			}
			return string(c.State) == "Success"
		}
	}
	if !resp.Simulation.ChangesRequired {
		return true // a no-op: nothing to do, nothing stored
	}
	e.t.Logf("command %s not stored", resp.CommandID)
	return false
}

// assertTagsWrittenPerKey checks that no update wrote the whole Tags value or a
// reserved entry: free-form maps are written key by key and reserved entries never.
func (e *evoEnv) assertTagsWrittenPerKey() {
	e.t.Helper()
	for _, r := range e.cloud.updateRequests() {
		if r.PatchDocument == nil {
			continue
		}
		var ops []struct {
			Path string `json:"path"`
		}
		require.NoError(e.t, json.Unmarshal([]byte(*r.PatchDocument), &ops))
		for _, op := range ops {
			assert.NotEqual(e.t, "/Tags", op.Path, "Tags is written key by key")
			assert.NotContains(e.t, op.Path, "aws:", "a reserved entry is never written")
		}
	}
}

// anyFailureContains reports whether a failed resource update of any stored
// command carries s in its most recent failure message.
func (e *evoEnv) anyFailureContains(s string) bool {
	e.t.Helper()
	cmds, err := e.m.Datastore.LoadFormaCommands()
	require.NoError(e.t, err)
	for _, c := range cmds {
		for _, ru := range c.ResourceUpdates {
			if strings.Contains(ru.MostRecentFailureMessage(), s) {
				return true
			}
		}
	}
	return false
}

// assertNoStateChange checks the rule after a sync: unknown fields are not
// state. No new version, no drift, and a hard reconcile of the unchanged forma
// is accepted and plans a change only to unset the unknown fields the cloud
// returns inside known fields. A soft reconcile is rejected as a schema change
// (never as drift) while the cloud returns such nested unknown fields
// (unknownPresent), and accepted with nothing to do once it no longer does.
// Top-level unknown fields count as absent here: they are ignored entirely.
func (e *evoEnv) assertNoStateChange(versionsBefore int, unknownPresent bool) {
	e.t.Helper()
	assert.Equal(e.t, versionsBefore, e.versions(), "an unknown field must not create a new version")
	assert.Equal(e.t, 0, e.driftCount(), "an unknown field must not be drift")
	soft, changes := e.simulate(e.declared, fakeaws.EvolvingSchemaV1)
	if unknownPresent {
		assert.Equal(e.t, schemaRejected, soft, "soft reconcile while the cloud returns unknown fields")
	} else {
		assert.Equal(e.t, accepted, soft, "soft reconcile once the cloud returns no unknown fields")
		assert.False(e.t, changes, "an unknown field must not plan any change")
	}
	hard, changes := e.check(e.declared, fakeaws.EvolvingSchemaV1, true)
	assert.Equal(e.t, accepted, hard, "a hard reconcile is never rejected for unknown fields")
	assert.Equal(e.t, unknownPresent, changes,
		"a hard reconcile changes something only to unset the unknown fields the cloud returns")
}

// requireReadFired fails unless the read armed with armRead happened.
func (e *evoEnv) requireReadFired() {
	e.t.Helper()
	require.True(e.t, e.cloud.readFired(), "the read before the update did not happen")
}

// assertNotStored checks that no stored version of the resource holds any of
// the values (unknown fields are never absorbed; secrets never in clear text).
func (e *evoEnv) assertNotStored(values ...string) {
	e.t.Helper()
	all, err := e.m.Datastore.LoadAllResourceVersions()
	require.NoError(e.t, err)
	for _, rv := range all {
		if rv.Resource == nil || rv.Resource.Label != evoLabel {
			continue
		}
		for _, v := range values {
			assert.False(e.t, storedContains(rv.Resource, v), "version %s of %s/%s holds %q",
				rv.Version, rv.Resource.Stack, rv.Resource.Label, v)
		}
	}
}

// assertStateChange is the control: a change to a field the code's package
// knows is drift, whoever made it (a person, another tool, the cloud), and
// whether or not formae ever wrote that content (a new key inside a free-form
// value counts). It creates a version and rejects a soft reconcile. Drift
// rejection wins over a schema change.
func (e *evoEnv) assertStateChange(versionsBefore int) {
	e.t.Helper()
	assert.Greater(e.t, e.versions(), versionsBefore, "a known field's change creates a new version")
	assert.Equal(e.t, 1, e.driftCount(), "a known field's change is drift")
	soft, _ := e.simulate(e.declared, fakeaws.EvolvingSchemaV1)
	assert.Equal(e.t, driftRejected, soft, "soft reconcile of a known field's change")
}

func runEvo(t *testing.T, name string, f func(t *testing.T)) {
	t.Run(name, func(t *testing.T) {
		skipKnownGap(t)
		testutil.RunTestFromProjectRoot(t, f)
	})
}

func withSet(path string, value any) func(string) string {
	return func(doc string) string {
		out, _ := sjson.Set(doc, path, value)
		return out
	}
}

// gjsonRaw returns the JSON of the value at path ("null" if absent).
func gjsonRaw(doc, path string) string {
	out, err := json.Marshal(gjsonGet(doc, path))
	if err != nil {
		return "null"
	}
	return string(out)
}

func gjsonGet(doc, path string) any {
	var m map[string]any
	if err := json.Unmarshal([]byte(doc), &m); err != nil {
		return nil
	}
	var cur any = m
	for _, p := range strings.Split(path, ".") {
		switch node := cur.(type) {
		case map[string]any:
			cur = node[p]
		case []any:
			i, err := strconv.Atoi(p)
			if err != nil || i < 0 || i >= len(node) {
				return nil
			}
			cur = node[i]
		default:
			return nil
		}
	}
	return cur
}

// assertNotState checks that no stored version of the resource holds any of the
// values as state (its regular properties). For top-level unknown fields: the
// agent may keep them with the read-only properties, as it does for every
// top-level field the schema does not know, but never as state.
func (e *evoEnv) assertNotState(values ...string) {
	e.t.Helper()
	all, err := e.m.Datastore.LoadAllResourceVersions()
	require.NoError(e.t, err)
	for _, rv := range all {
		if rv.Resource == nil || rv.Resource.Label != evoLabel {
			continue
		}
		for _, v := range values {
			assert.False(e.t, strings.Contains(string(rv.Resource.Properties), v), "version %s of %s/%s holds %q as state",
				rv.Version, rv.Resource.Stack, rv.Resource.Label, v)
		}
	}
}

// storedContains reports whether any stored JSON of the resource row (regular
// or read-only properties) contains s.
func storedContains(r *pkgmodel.Resource, s string) bool {
	return strings.Contains(string(r.Properties), s) || strings.Contains(string(r.ReadOnlyProperties), s)
}

// assertSecretGone checks that no stored version of the resource and no stored
// command snapshot or progress record holds any of the values in clear text.
func (e *evoEnv) assertSecretGone(values ...string) {
	e.t.Helper()
	e.assertNotStored(values...)
	cmds, err := e.m.Datastore.LoadFormaCommands()
	require.NoError(e.t, err)
	progress := 0
	for _, c := range cmds {
		for _, ru := range c.ResourceUpdates {
			progress += len(ru.ProgressResult)
		}
	}
	require.NotZero(e.t, progress, "no progress records loaded: the check would be vacuous")
	for _, c := range cmds {
		raw, err := json.Marshal(c)
		require.NoError(e.t, err)
		for _, v := range values {
			assert.False(e.t, strings.Contains(string(raw), v), "command %s (%s) holds %q", c.ID, c.State, v)
		}
	}
}

// submitErr submits props as a soft-reconcile simulation and returns the error.
func (e *evoEnv) submitErr(props string, schemaVersion int32) error {
	e.t.Helper()
	_, err := e.m.ApplyForma(e.forma(props, schemaVersion),
		&config.FormaCommandConfig{Mode: pkgmodel.FormaApplyModeReconcile, Simulate: true}, "test-client-id", "", "")
	return err
}

// assertSchemaChange checks that a soft reconcile of the unchanged forma is
// rejected as a schema change naming exactly the given unknown paths.
func (e *evoEnv) assertSchemaChange(paths []string, absent []string) {
	e.t.Helper()
	err := e.submitErr(e.declared, fakeaws.EvolvingSchemaV1)
	require.Equal(e.t, schemaRejected, classify(e.t, err))
	// errText: a typed rejection may carry its findings in its JSON data.
	text := errText(err)
	for _, p := range paths {
		assert.Contains(e.t, text, p, "the error names the unknown path")
	}
	for _, p := range absent {
		assert.NotContains(e.t, text, p, "a path no longer returned is not named")
	}
	assert.Regexp(e.t, `(^|[^\w-])`+evoLabel+`([^\w-]|$)`, text,
		"the error names the resource (not just the evo-stack or evo-target labels)")
	// What the error offers the user (filing an issue on the plugin, or a newer
	// plugin that knows the field) is not designed yet, so it is not asserted.
}

// assertPackageBehind checks a soft reconcile of props (written against the
// package schema pkg) is rejected because the cloud has a value in a field the
// package cannot express. That is not drift: the error is its own, names the
// field and says to upgrade the package first instead of offering absorb
// commands the package cannot follow.
func (e *evoEnv) assertPackageBehind(props string, pkg int32, field string) {
	e.t.Helper()
	err := e.submitErr(props, pkg)
	// The rejection may travel in the reconcile-rejected envelope with its own
	// data, so check errText. Callers must not also have a
	// nested unknown in the cloud: classify reports that as a schema change.
	require.Equal(e.t, packageBehind, classify(e.t, err))
	text := errText(err)
	assert.Contains(e.t, text, field, "the error names the field")
	assert.Contains(e.t, text, packageBehindMarker, "the error says the package cannot express it")
	assert.Contains(e.t, text, upgradePackageMarker, "the error suggests upgrading the package, then absorbing")
}
