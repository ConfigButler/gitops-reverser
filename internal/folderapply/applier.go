// SPDX-License-Identifier: Apache-2.0

// Package folderapply is GitOps Reverser's own applier (docs/future/folder-apply-plan.md): it applies one
// folder at one commit when asked, in the order and stages of fluxcd/pkg/ssa, and reports what it will do
// and what each write made. It imports the render and the protocol, and nothing of the operator.
package folderapply

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fluxcd/cli-utils/pkg/kstatus/polling"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// Config is what a FolderApplier's spec says: what it applies, and how.
type Config struct {
	Repository string
	Branch     string
	// Path is the folder applied, slash-relative to the repository root.
	Path string
	// Owner is the FolderApplier, as <namespace>/<name>: what its objects carry as
	// protocol.OwnerAnnotation, and what its field manager is named after.
	Owner string
	// TakeOverFrom are other FolderAppliers whose objects this one may take, as <namespace>/<name>.
	TakeOverFrom []string
	// OverrideManagers are field managers whose fields the applier takes over, matched by prefix, beside
	// those it always does (takenManagers).
	OverrideManagers []string
	// Prune deletes the objects that left the folder.
	Prune bool
	// Timeout bounds one run. Defaults to five minutes.
	Timeout time.Duration
	// WaitTimeout bounds the wait for CRDs and Namespaces between stages. Defaults to a minute.
	WaitTimeout time.Duration
	// Concurrency is how many writes of a stage are sent at once. Defaults to DefaultConcurrentSSA.
	Concurrency int
}

var (
	// ErrRefused is a request this applier does not take: another repository or branch, or a
	// protocol it does not speak.
	ErrRefused = errors.New("request refused")
	// ErrBusy is a request while another run of the same FolderApplier is in progress.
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
	// if the process died. The tests inject crashes with it.
	fault func(stage string) error

	// running is held by a run. It belongs to the FolderApplier's name (Host.lockOf): one created again
	// under it does not write beside a run of the one before.
	running *sync.Mutex
	// metrics counts the runs; nil counts none.
	metrics *applierMetrics

	// unsaved is the state of a run whose end could not be stored. It stands in for the stored state,
	// which still calls the run Running, and every load tries to store it again. Without it one failed
	// write would leave the operator waiting for a run that ended. Should the process die first, the next
	// one finds the run Running and calls it Interrupted, as it does any run nobody saw end.
	//
	// stateMu serializes every access to the store, so storing it never overwrites a later run's state.
	stateMu sync.Mutex
	unsaved *State

	// record is the last run that applied anything, as it was reported, for GET {url}/runs/{id}. A plan's
	// is not kept: nobody asks for it, and it holds every value the folder sets.
	recordMu sync.Mutex
	record   *protocol.Run
}

const (
	defaultTimeout     = 5 * time.Minute
	defaultWaitTimeout = time.Minute
	// DefaultConcurrentSSA is how many writes a run sends at once, as kustomize-controller's
	// --concurrent-ssa.
	DefaultConcurrentSSA = 4
	// endSaveTimeout bounds storing a run's end, which the run's own timeout does not.
	endSaveTimeout = 30 * time.Second
	// waitInterval is how often an apply polls for its CRDs and Namespaces to be ready.
	waitInterval = 500 * time.Millisecond
)

// New makes an applier that applies as c.
func New(cfg Config, c client.Client, mapper meta.RESTMapper, store StateStore) *Applier {
	a := &Applier{store: store, running: &sync.Mutex{}}
	a.Update(cfg, c, mapper)
	return a
}

// Update replaces what the applier applies, and as whom, for every run that starts from now on. A
// run in progress keeps what it started with.
func (a *Applier) Update(cfg Config, c client.Client, mapper meta.RESTMapper) {
	if cfg.Timeout == 0 {
		cfg.Timeout = defaultTimeout
	}
	if cfg.WaitTimeout == 0 {
		cfg.WaitTimeout = defaultWaitTimeout
	}
	if cfg.Concurrency == 0 {
		cfg.Concurrency = DefaultConcurrentSSA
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
	st.Operation.Phase, st.Operation.Cause = protocol.PhaseInterrupted, protocol.CauseInterrupted
	st.Operation.Reason = "the applier restarted before the run ended"
	a.metrics.interrupted(*st.Operation)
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
		Prune: cfg.Prune, Reports: true, Operation: st.Operation,
	}, nil
}

// Reserve takes the FolderApplier's turn for one run, until release, or returns ErrBusy.
func (a *Applier) Reserve() (func(), error) {
	if !a.running.TryLock() {
		return nil, ErrBusy
	}
	return a.running.Unlock, nil
}

// Run serves one request, sending each event to emit as it happens, and returns the end event.
// It returns an error before sending anything when it starts no run: ErrRefused, ErrBusy, or a stored
// state it cannot read. A run killed by a fault returns errKilled with no end event sent.
func (a *Applier) Run(ctx context.Context, req protocol.Request, emit func(protocol.Event)) (protocol.Event, error) {
	release, err := a.Reserve()
	if err != nil {
		return protocol.Event{}, err
	}
	defer release()
	return a.RunReserved(ctx, req, emit)
}

// RunReserved is Run for a caller that holds the FolderApplier's turn.
func (a *Applier) RunReserved(ctx context.Context, req protocol.Request, emit func(protocol.Event)) (protocol.Event,
	error) {
	cfg, c, poller := a.settings()
	if err := check(cfg, req); err != nil {
		return protocol.Event{}, err
	}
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
	rec := &protocol.Run{Operation: protocol.Operation{
		ID: req.ID, Commit: req.Commit, Mode: r.mode, Phase: protocol.PhaseRunning,
	}}
	if r.mode != protocol.ModePlan {
		a.recordMu.Lock()
		a.record = rec
		a.recordMu.Unlock()
	}
	r.send = func(ev protocol.Event) {
		if r.dead.Load() {
			return
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		a.recordMu.Lock()
		rec.Events = append(rec.Events, ev)
		if ev.Event == protocol.EventEnd {
			rec.Operation = ended(rec.Operation, ev)
		}
		a.recordMu.Unlock()
		r.plans.add(ev)
		emit(ev)
	}
	started := time.Now()
	end, err := r.do(ctx)
	if err == nil {
		a.metrics.ended(r.mode, end, time.Since(started))
	}
	return end, err
}

// ended is op with what its end event says.
func ended(op protocol.Operation, end protocol.Event) protocol.Operation {
	op.Phase, op.Reason, op.Cause, op.OwnedByAnother = end.Phase, end.Reason, end.Cause, end.OwnedByAnother
	return op
}

// Record returns the run with this id as it was reported: the last one that applied anything. A run from
// before a restart is the stored operation and the plan stored before its writes: what the operator
// needs to decide writes whose answers it never got.
func (a *Applier) Record(ctx context.Context, id string) (protocol.Run, bool, error) {
	a.recordMu.Lock()
	if rec := a.record; rec != nil && rec.Operation.ID == id {
		out := protocol.Run{Operation: rec.Operation, Events: append([]protocol.Event(nil), rec.Events...)}
		a.recordMu.Unlock()
		return out, true, nil
	}
	a.recordMu.Unlock()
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

	dead atomic.Bool
	mu   sync.Mutex
	// plans is the plan to store; stored is how many of its changes the state holds. storeMu serializes
	// storing it: writes sent again side by side each store it first.
	plans   planLog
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
	if r.plans.changes == r.stored {
		r.mu.Unlock()
		return nil
	}
	r.st.Plan = r.plans.events()
	n := r.plans.changes
	r.mu.Unlock()
	if err := r.save(ctx); err != nil {
		return failed(protocol.CauseStateNotStored, fmt.Errorf("store the plan before writing: %w", err))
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
			return r.finish(ctx, failed(protocol.CauseStateNotStored, fmt.Errorf("record operation: %w", err)))
		}
	}

	objects, err := r.build()
	if err != nil {
		return r.finish(ctx, err)
	}
	recovering := r.mode == protocol.ModeRecover ||
		(r.mode == protocol.ModePlan && r.req.PlanOf == protocol.ModeRecover)
	rec := newRecorder(r.client, fieldManagerOf(r.cfg.Owner), r.send, !recovering, r.req.ExpectKey)
	rec.owner, rec.takeOverFrom, rec.handed = r.cfg.Owner, r.cfg.TakeOverFrom, handedOver(r.req.TakeOver)
	rec.beforeWrite = func() error { return r.storePlan(ctx) }
	rec.afterAnswer = func(what string, obj *unstructured.Unstructured) error {
		if err := r.stage(what); err != nil {
			return err
		}
		return r.stage(what + " " + obj.GetKind() + "/" + obj.GetName())
	}
	if r.mode == protocol.ModePlan {
		return r.finish(ctx, r.plan(ctx, rec, objects))
	}
	return r.finish(ctx, r.apply(ctx, rec, objects))
}

// build makes the folder's objects, as this FolderApplier's, and refuses a folder whose inventory and plan
// would not fit the status: nothing is written yet.
func (r *run) build() ([]*unstructured.Unstructured, error) {
	objects, err := buildFolder(r.req.Files, r.cfg.Path)
	r.req.Files = nil // a run holds its objects from here on, not their files too
	if err != nil {
		return nil, failed(protocol.CauseBuildFailed, err)
	}
	for _, obj := range objects {
		annotations := obj.GetAnnotations()
		if annotations == nil {
			annotations = map[string]string{}
		}
		annotations[protocol.OwnerAnnotation] = r.cfg.Owner
		obj.SetAnnotations(annotations)
	}
	if err := fitsStatus(superset(r.st.Inventory, objects)); err != nil {
		return nil, failed(protocol.CauseTooLarge, err)
	}
	return objects, nil
}

// handedOver is who each object a request hands over is taken from.
func handedOver(handovers []protocol.Handover) map[objectKey]string {
	out := make(map[objectKey]string, len(handovers))
	for _, h := range handovers {
		e := InventoryEntry{
			APIVersion: h.Object.APIVersion, Kind: h.Object.Kind, Namespace: h.Object.Namespace, Name: h.Object.Name,
		}
		out[e.id()] = h.From
	}
	return out
}

// plan dry-runs every object and every prune, and writes nothing.
func (r *run) plan(ctx context.Context, rec *recorder, objects []*unstructured.Unstructured) error {
	for _, obj := range objects {
		if err := rec.plan(ctx, obj); err != nil {
			return fmt.Errorf("%s: dry run: %w", refOf(obj), err)
		}
	}
	if !r.cfg.Prune {
		return nil
	}
	_, err := r.prune(ctx, r.st.Inventory, objects, true)
	return failed(protocol.CausePruneFailed, err)
}

func (r *run) apply(ctx context.Context, rec *recorder, objects []*unstructured.Unstructured) error {
	old := r.st.Inventory
	// The superset first: a crash from here on leaves every object the folder dropped in the
	// inventory, so the next apply still prunes it.
	if err := r.saveInventory(ctx, superset(old, objects)); err != nil {
		return err
	}
	if err := r.stage("superset-stored"); err != nil {
		return err
	}

	applyErr := r.applyStaged(ctx, rec, objects)
	if err := r.stage("applied"); err != nil {
		return err
	}
	// Nothing is pruned after a failed write. The superset, with the uids learned, stays.
	saveErr := r.saveInventory(ctx, withUIDs(r.st.Inventory, objects, rec))
	if applyErr != nil || saveErr != nil {
		return errors.Join(applyErr, saveErr)
	}

	inventory := built(objects, rec)
	if !r.cfg.Prune {
		return r.saveInventory(ctx, inventory)
	}
	kept, pruneErr := r.prune(ctx, old, objects, false)
	if errors.Is(pruneErr, errKilled) {
		return pruneErr
	}
	saveErr = r.saveInventory(ctx, append(inventory, kept...))
	return errors.Join(failed(protocol.CausePruneFailed, pruneErr), saveErr)
}

// saveInventory stores the inventory.
func (r *run) saveInventory(ctx context.Context, inventory []InventoryEntry) error {
	r.st.Inventory = inventory
	if err := r.save(ctx); err != nil {
		return failed(protocol.CauseStateNotStored, fmt.Errorf("record inventory: %w", err))
	}
	return nil
}

// finish ends the run, a success when err is nil, and sends its end.
func (r *run) finish(ctx context.Context, err error) (protocol.Event, error) {
	if r.dead.Load() {
		return protocol.Event{}, errKilled
	}
	end := endOfRun(ctx, err)
	if r.mode != protocol.ModePlan {
		r.op = ended(r.op, end)
		r.st.Operation = &r.op
		r.saveEnd(ctx, r.st)
	}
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
		if uid := rec.appliedUID(obj); uid != "" {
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
		out = append(out, entryOf(obj, rec.appliedUID(obj)))
	}
	return out
}
