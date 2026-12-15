// SPDX-License-Identifier: Apache-2.0

// Package folderapply is the spike of GitOps Reverser's own applier
// (docs/future/folder-apply-plan.md, step 2): it applies one folder at one commit when asked,
// with fluxcd/pkg/ssa through a recording client, and reports what it will do and what each write
// made. It imports the render and the protocol, and nothing of the operator.
package folderapply

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fluxcd/cli-utils/pkg/kstatus/polling"
	"github.com/fluxcd/pkg/ssa"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// DefaultFieldManager is the field manager every write of the applier carries.
const DefaultFieldManager = "folder-apply"

// Config is what a FolderApplier's spec will say: what it applies, and how.
type Config struct {
	Repository string
	Branch     string
	// Path is the folder applied, slash-relative to the repository root.
	Path string
	// Owner is the FolderApplier, as <namespace>/<name>: what its objects carry as
	// protocol.OwnerAnnotation.
	Owner string
	// FieldManager defaults to DefaultFieldManager.
	FieldManager string
	// Prune deletes the objects that left the folder.
	Prune bool
	// Timeout bounds one run. Defaults to five minutes.
	Timeout time.Duration
	// WaitTimeout bounds the wait for CRDs and Namespaces between stages. Defaults to a minute.
	WaitTimeout time.Duration
	// Concurrency is how many requests of a stage run at once: dry runs when staged (whose writes
	// are sent one at a time), writes when lean. Defaults to 4, kustomize-controller's
	// --concurrent-ssa.
	Concurrency int
	// Strategy is how a folder is sent. Defaults to StrategyStaged.
	Strategy Strategy
}

var (
	// ErrRefused is a request this applier does not take: another repository or branch, or a
	// protocol it does not speak.
	ErrRefused = errors.New("request refused")
	// ErrBusy is a request while another run is in progress.
	ErrBusy = errors.New("another run is in progress")
	// errKilled ends a run as if its process died: nothing more is stored, and no end is sent.
	errKilled = errors.New("killed")
)

// Applier applies its folder when asked. One run at a time.
type Applier struct {
	// settingsMu guards cfg, client and poller, which Update replaces: a run reads them once, when
	// it starts, and keeps them to its end.
	settingsMu sync.RWMutex
	cfg        Config
	client     client.Client
	poller     *polling.StatusPoller
	store      StateStore

	// fault, when set, is called at each stage of a run. Returning errKilled ends the run there as
	// if the process died. The spike injects crashes with it.
	fault func(stage string) error

	running sync.Mutex

	// unsaved is the state of a run whose end could not be stored. It stands in for the stored state,
	// which still calls the run Running, and every load tries to store it again. Without it one failed
	// write would leave the operator waiting for a run that ended. Should the process die first, the next
	// one finds the run Running and calls it Interrupted, as it does any run nobody saw end.
	//
	// stateMu serializes every access to the store, so storing it never overwrites a later run's state.
	stateMu sync.Mutex
	unsaved *State

	// records holds the last runs as they were reported, for GET {url}/runs/{id}.
	recordsMu sync.Mutex
	records   []*protocol.Run
}

const (
	// keptRecords is how many runs the applier keeps in memory.
	keptRecords        = 16
	defaultTimeout     = 5 * time.Minute
	defaultWaitTimeout = time.Minute
	defaultConcurrency = 4
	// endSaveTimeout bounds storing a run's end, which the run's own timeout does not.
	endSaveTimeout = 30 * time.Second
	// waitInterval is how often a staged apply polls for its CRDs and Namespaces to be ready.
	waitInterval = 500 * time.Millisecond
)

// New makes an applier that applies as c.
func New(cfg Config, c client.Client, mapper meta.RESTMapper, store StateStore) *Applier {
	a := &Applier{store: store}
	a.Update(cfg, c, mapper)
	return a
}

// Update replaces what the applier applies, and as whom, for every run that starts from now on. A
// run in progress keeps what it started with.
func (a *Applier) Update(cfg Config, c client.Client, mapper meta.RESTMapper) {
	if cfg.FieldManager == "" {
		cfg.FieldManager = DefaultFieldManager
	}
	if cfg.Timeout == 0 {
		cfg.Timeout = defaultTimeout
	}
	if cfg.WaitTimeout == 0 {
		cfg.WaitTimeout = defaultWaitTimeout
	}
	if cfg.Concurrency == 0 {
		cfg.Concurrency = defaultConcurrency
	}
	poller := polling.NewStatusPoller(c, mapper, polling.Options{})
	a.settingsMu.Lock()
	defer a.settingsMu.Unlock()
	a.cfg, a.client, a.poller = cfg, c, poller
}

// settings is what a run starts with.
func (a *Applier) settings() (Config, client.Client, *polling.StatusPoller) {
	a.settingsMu.RLock()
	defer a.settingsMu.RUnlock()
	return a.cfg, a.client, a.poller
}

// Timeout is how long one run may take.
func (a *Applier) Timeout() time.Duration {
	cfg, _, _ := a.settings()
	return cfg.Timeout
}

// Start marks a run the stored state still calls Running as Interrupted: the process that ran it
// is gone. Call it once, before serving.
func (a *Applier) Start(ctx context.Context) error {
	st, err := a.store.Load(ctx)
	if err != nil {
		return err
	}
	if st.Operation == nil || st.Operation.Phase != protocol.PhaseRunning {
		return nil
	}
	st.Operation.Phase = protocol.PhaseInterrupted
	st.Operation.Reason = "the applier restarted before the run ended"
	return a.store.Save(ctx, st)
}

// load is the stored state, or that of a run whose end is not stored yet, which it tries to store.
func (a *Applier) load(ctx context.Context) (State, error) {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	if a.unsaved == nil {
		return a.store.Load(ctx)
	}
	st := copyState(*a.unsaved)
	if err := a.store.Save(ctx, st); err == nil {
		a.unsaved = nil
	}
	return st, nil
}

// save stores the state of a run in progress.
func (a *Applier) save(ctx context.Context, st State) error {
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	if err := a.store.Save(ctx, st); err != nil {
		return err
	}
	a.unsaved = nil
	return nil
}

// saveEnd stores the state of a run that ended, whatever ended it, and keeps it when that fails: what
// describe answers and what the report says are then the same end either way.
func (a *Applier) saveEnd(ctx context.Context, st State) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), endSaveTimeout)
	defer cancel()
	a.stateMu.Lock()
	defer a.stateMu.Unlock()
	a.unsaved = nil
	if err := a.store.Save(ctx, st); err != nil {
		ctrl.Log.WithName("folder-apply").Error(err, "could not store the end of a run; trying again when next asked",
			"operation", st.Operation.ID, "phase", st.Operation.Phase)
		kept := copyState(st)
		a.unsaved = &kept
	}
}

// Describe answers what the applier applies and where it stands.
func (a *Applier) Describe(ctx context.Context) (protocol.Describe, error) {
	st, err := a.load(ctx)
	if err != nil {
		return protocol.Describe{}, err
	}
	cfg, _, _ := a.settings()
	return protocol.Describe{
		Protocol: protocol.Version, Repository: cfg.Repository, Branch: cfg.Branch, Path: cfg.Path,
		Reports: true, Operation: st.Operation,
	}, nil
}

// Run serves one request, sending each event to emit as it happens, and returns the end event.
// It returns an error before sending anything when it starts no run: ErrRefused, ErrBusy, or a stored
// state it cannot read. A run killed by a fault returns errKilled with no end event sent.
func (a *Applier) Run(ctx context.Context, req protocol.Request, emit func(protocol.Event)) (protocol.Event, error) {
	cfg, c, poller := a.settings()
	if err := check(cfg, req); err != nil {
		return protocol.Event{}, err
	}
	if !a.running.TryLock() {
		return protocol.Event{}, ErrBusy
	}
	defer a.running.Unlock()
	ctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	st, err := a.load(ctx)
	if err != nil {
		return protocol.Event{}, fmt.Errorf("load state: %w", err)
	}

	r := &run{Applier: a, cfg: cfg, client: c, poller: poller, req: req, mode: req.Mode, st: st}
	if r.mode == "" {
		r.mode = protocol.ModeApply
	}
	r.record = &protocol.Run{Operation: protocol.Operation{
		ID: req.ID, Commit: req.Commit, Mode: r.mode, Phase: protocol.PhaseRunning,
	}}
	a.keepRecord(r.record)
	r.send = func(ev protocol.Event) {
		if r.dead.Load() {
			return
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		a.recordsMu.Lock()
		r.record.Events = append(r.record.Events, ev)
		if ev.Event == protocol.EventEnd {
			r.record.Operation.Phase, r.record.Operation.Reason = ev.Phase, ev.Reason
		}
		a.recordsMu.Unlock()
		if ev.Event == protocol.EventPlan {
			r.planLog = append(r.planLog, ev)
		}
		emit(ev)
	}
	return r.do(ctx)
}

func (a *Applier) keepRecord(rec *protocol.Run) {
	a.recordsMu.Lock()
	defer a.recordsMu.Unlock()
	a.records = append(a.records, rec)
	if len(a.records) > keptRecords {
		a.records = a.records[len(a.records)-keptRecords:]
	}
}

// Record returns the run with this id as it was reported. A run from before a restart is the
// stored operation and the plan stored before its writes: what the operator needs to decide
// writes whose answers it never got.
func (a *Applier) Record(ctx context.Context, id string) (protocol.Run, bool, error) {
	a.recordsMu.Lock()
	for _, rec := range a.records {
		if rec.Operation.ID == id {
			out := protocol.Run{Operation: rec.Operation, Events: append([]protocol.Event(nil), rec.Events...)}
			a.recordsMu.Unlock()
			return out, true, nil
		}
	}
	a.recordsMu.Unlock()
	st, err := a.load(ctx)
	if err != nil {
		return protocol.Run{}, false, err
	}
	if st.Operation == nil || st.Operation.ID != id {
		return protocol.Run{}, false, nil
	}
	return protocol.Run{Operation: *st.Operation, Events: st.Plan}, true, nil
}

func check(cfg Config, req protocol.Request) error {
	switch {
	case req.Protocol != protocol.Version:
		return fmt.Errorf("%w: protocol %d, this applier speaks %d", ErrRefused, req.Protocol, protocol.Version)
	case req.Repository != cfg.Repository || req.Branch != cfg.Branch:
		return fmt.Errorf("%w: this applier applies %s at %s", ErrRefused, cfg.Repository, cfg.Branch)
	case req.ID == "" || req.Commit == "":
		return fmt.Errorf("%w: a request needs an id and a commit", ErrRefused)
	case len(req.ExpectKey) < protocol.KeyBytes:
		return fmt.Errorf("%w: a request needs an expectKey of %d bytes", ErrRefused, protocol.KeyBytes)
	}
	switch req.PlanOf {
	case "", protocol.ModeApply, protocol.ModeRecover:
	case protocol.ModePlan:
		return fmt.Errorf("%w: planOf %q", ErrRefused, req.PlanOf)
	default:
		return fmt.Errorf("%w: planOf %q", ErrRefused, req.PlanOf)
	}
	switch req.Mode {
	case "", protocol.ModeApply, protocol.ModePlan, protocol.ModeRecover:
		return nil
	default:
		return fmt.Errorf("%w: mode %q", ErrRefused, req.Mode)
	}
}

// run is one request in progress.
type run struct {
	*Applier

	// cfg, client and poller are the applier's settings when the run started: they shadow the
	// applier's, which Update may replace meanwhile.
	cfg    Config
	client client.Client
	poller *polling.StatusPoller

	req  protocol.Request
	mode protocol.Mode
	send func(protocol.Event)
	st   State
	op   protocol.Operation

	dead   atomic.Bool
	mu     sync.Mutex
	record *protocol.Run
	// planLog is every plan event sent; stored is how many of them the state holds. storeMu
	// serializes storing the plan: writes sent side by side each store it first.
	planLog []protocol.Event
	stored  int
	storeMu sync.Mutex
	// faultMu serializes calls to the fault hook.
	faultMu sync.Mutex
}

// storePlan stores the plan events sent so far, if any are new. It runs before every write.
func (r *run) storePlan(ctx context.Context) error {
	r.storeMu.Lock()
	defer r.storeMu.Unlock()
	r.mu.Lock()
	if len(r.planLog) == r.stored {
		r.mu.Unlock()
		return nil
	}
	r.st.Plan = append([]protocol.Event(nil), r.planLog...)
	n := len(r.planLog)
	r.mu.Unlock()
	if err := r.save(ctx); err != nil {
		return fmt.Errorf("store the plan before writing: %w", err)
	}
	r.stored = n
	return r.stage("plan-stored")
}

// stage calls the fault hook. Once it kills the run, the run is dead: nothing more is stored,
// written or sent, as after a real crash.
func (r *run) stage(name string) error {
	if r.dead.Load() {
		return errKilled
	}
	if r.fault == nil {
		return nil
	}
	r.faultMu.Lock()
	defer r.faultMu.Unlock()
	if err := r.fault(name); err != nil {
		r.dead.Store(true)
		return errKilled
	}
	return nil
}

// save stores the run's state, unless the run is dead.
func (r *run) save(ctx context.Context) error {
	if r.dead.Load() {
		return errKilled
	}
	return r.Applier.save(ctx, r.st)
}

func (r *run) do(ctx context.Context) (protocol.Event, error) {
	r.op = protocol.Operation{ID: r.req.ID, Commit: r.req.Commit, Mode: r.mode, Phase: protocol.PhaseRunning}
	if r.mode != protocol.ModePlan {
		r.st.Operation = &r.op
		r.st.Plan = nil
		if err := r.save(ctx); err != nil {
			return r.finish(ctx, protocol.PhaseFailed, fmt.Sprintf("record operation: %v", err))
		}
	}

	objects, err := buildFolder(r.req.Files, r.cfg.Path)
	if err != nil {
		return r.finish(ctx, protocol.PhaseFailed, err.Error())
	}
	for _, obj := range objects {
		annotations := obj.GetAnnotations()
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[protocol.OwnerAnnotation] = r.cfg.Owner
		obj.SetAnnotations(annotations)
	}
	recovering := r.mode == protocol.ModeRecover ||
		(r.mode == protocol.ModePlan && r.req.PlanOf == protocol.ModeRecover)
	rec := newRecorder(r.client, r.send, !recovering, r.req.ExpectKey)
	rec.owner, rec.takeOver = r.cfg.Owner, r.req.TakeOver
	rec.beforeWrite = func() error { return r.storePlan(ctx) }
	rec.afterAnswer = func(obj *unstructured.Unstructured) error {
		if err := r.stage("answered"); err != nil {
			return err
		}
		return r.stage("answered " + obj.GetKind() + "/" + obj.GetName())
	}
	if r.mode == protocol.ModePlan {
		return r.plan(ctx, rec, objects)
	}
	return r.apply(ctx, rec, objects)
}

// plan dry-runs every object and every prune, and writes nothing.
func (r *run) plan(ctx context.Context, rec *recorder, objects []*unstructured.Unstructured) (protocol.Event, error) {
	for _, obj := range objects {
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(obj.GroupVersionKind())
		_ = rec.Get(ctx, client.ObjectKeyFromObject(obj), live)
		dry := obj.DeepCopy()
		//nolint:staticcheck // ssa applies through Patch with client.Apply; the recorder reads answers there
		if err := rec.Patch(ctx, dry, client.Apply, client.DryRunAll, client.ForceOwnership,
			client.FieldOwner(r.cfg.FieldManager)); err != nil {
			return r.finish(ctx, protocol.PhaseFailed, fmt.Sprintf("%s: dry run: %v", refOf(obj), err))
		}
	}
	if r.cfg.Prune {
		if _, err := r.prune(ctx, r.st.Inventory, objects, true); err != nil {
			return r.finish(ctx, protocol.PhaseFailed, err.Error())
		}
	}
	return r.finish(ctx, protocol.PhaseSucceeded, "")
}

func (r *run) apply(ctx context.Context, rec *recorder, objects []*unstructured.Unstructured) (protocol.Event, error) {
	old := r.st.Inventory
	// The superset first: a crash from here on leaves every object the folder dropped in the
	// inventory, so the next apply still prunes it.
	r.st.Inventory = superset(old, objects)
	if err := r.save(ctx); err != nil {
		return r.finish(ctx, protocol.PhaseFailed, fmt.Sprintf("record inventory: %v", err))
	}
	if err := r.stage("superset-stored"); err != nil {
		return protocol.Event{}, err
	}

	var applyErr error
	if r.cfg.Strategy == StrategyLean {
		applyErr = r.applyLean(ctx, rec, objects)
	} else {
		rm := ssa.NewResourceManager(rec, r.poller, ssa.Owner{Field: r.cfg.FieldManager, Group: "configbutler.ai"})
		rm.SetConcurrency(r.cfg.Concurrency)
		_, applyErr = rm.ApplyAllStaged(ctx, objects, ssa.ApplyOptions{
			WaitInterval: waitInterval, WaitTimeout: r.cfg.WaitTimeout,
		})
	}
	if err := r.stage("applied"); err != nil {
		return protocol.Event{}, err
	}
	r.st.Inventory = withUIDs(r.st.Inventory, objects, rec)
	if applyErr != nil {
		// Nothing is pruned after a failed write. The superset, with the uids learned, stays.
		if err := r.save(ctx); err != nil {
			applyErr = errors.Join(applyErr, err)
		}
		return r.finish(ctx, protocol.PhaseFailed, applyErr.Error())
	}
	if err := r.save(ctx); err != nil {
		return r.finish(ctx, protocol.PhaseFailed, fmt.Sprintf("record inventory: %v", err))
	}

	inventory := built(objects, rec)
	if r.cfg.Prune {
		kept, err := r.prune(ctx, old, objects, false)
		inventory = append(inventory, kept...)
		if err != nil {
			if errors.Is(err, errKilled) {
				return protocol.Event{}, err
			}
			r.st.Inventory = inventory
			_ = r.save(ctx)
			return r.finish(ctx, protocol.PhaseFailed, err.Error())
		}
	}
	r.st.Inventory = inventory
	if err := r.save(ctx); err != nil {
		return r.finish(ctx, protocol.PhaseFailed, fmt.Sprintf("record inventory: %v", err))
	}
	return r.finish(ctx, protocol.PhaseSucceeded, "")
}

func (r *run) finish(ctx context.Context, phase protocol.Phase, reason string) (protocol.Event, error) {
	if r.dead.Load() {
		return protocol.Event{}, errKilled
	}
	if r.mode != protocol.ModePlan {
		r.op.Phase, r.op.Reason = phase, reason
		r.st.Operation = &r.op
		r.saveEnd(ctx, r.st)
	}
	end := protocol.Event{Event: protocol.EventEnd, Phase: phase, Reason: reason}
	r.send(end)
	return end, nil
}

// superset is the old inventory and the build together. An object of the build keeps the uid the
// old inventory has for it until the apply answers with one.
func superset(old []InventoryEntry, objects []*unstructured.Unstructured) []InventoryEntry {
	out := append([]InventoryEntry(nil), old...)
	seen := map[objectKey]bool{}
	for _, e := range old {
		seen[e.id()] = true
	}
	for _, obj := range objects {
		e := entryOf(obj, "")
		if !seen[e.id()] {
			seen[e.id()] = true
			out = append(out, e)
		}
	}
	return out
}

// withUIDs fills in the uid of every entry the recorder saw an answer for.
func withUIDs(entries []InventoryEntry, objects []*unstructured.Unstructured, rec *recorder) []InventoryEntry {
	uids := map[objectKey]string{}
	for _, obj := range objects {
		if uid := rec.uidOf(obj); uid != "" {
			uids[keyOf(obj)] = uid
		}
	}
	out := append([]InventoryEntry(nil), entries...)
	for i := range out {
		if uid, ok := uids[out[i].id()]; ok {
			out[i].UID = uid
		}
	}
	return out
}

// built is the inventory of the build alone, with the uids the apply answered.
func built(objects []*unstructured.Unstructured, rec *recorder) []InventoryEntry {
	out := make([]InventoryEntry, 0, len(objects))
	for _, obj := range objects {
		out = append(out, entryOf(obj, rec.uidOf(obj)))
	}
	return out
}
