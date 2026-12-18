// SPDX-License-Identifier: Apache-2.0

// Package folderapply is GitOps Reverser's own applier (docs/future/folder-apply-plan.md): it applies one
// folder at one commit when asked, in the order and stages of fluxcd/pkg/ssa, and answers how that went and
// what it wrote. It imports the render and the protocol, and nothing of the operator.
package folderapply

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fluxcd/cli-utils/pkg/kstatus/polling"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/openapi"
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
	// OverrideManagers are field managers whose fields the applier takes over, matched by prefix, beside
	// those it always does (takenManagers).
	OverrideManagers []string
	// Decryption opens the folder's encrypted files; nil opens none, and one that holds any is refused.
	Decryption *Decryption
	// Prune deletes the objects that left the folder.
	Prune bool
	// TargetNamespace is where every namespaced object of the folder is put; empty for where its file says.
	TargetNamespace string
	// Ignore is what describe answers the operator leaves out of a request.
	Ignore string
	// Target is the cluster applied to; nil for the applier's own.
	Target *Target
	// OpenAPI reads the schema of the applier's own cluster. Without it every list is merged as one value.
	OpenAPI openapi.Client
	// Timeout bounds one run. Defaults to five minutes.
	Timeout time.Duration
	// WaitTimeout bounds the wait for CRDs and Namespaces between stages. Defaults to a minute.
	WaitTimeout time.Duration
	// Concurrency is how many writes of a stage are sent at once. Defaults to DefaultConcurrentSSA.
	Concurrency int
}

var (
	// ErrRefused is a request this applier does not take: another repository, branch or folder, a
	// protocol it does not speak, or one that does not say what it is for.
	ErrRefused = errors.New("request refused")
	// ErrBusy is a request while another run of the same FolderApplier is in progress.
	ErrBusy = errors.New("another run is in progress")
	// errKilled ends a run as if its process died: nothing more is stored or answered.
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

	// opened is what the runs since the last one that succeeded agreed on of the objects that can hold a decrypted
	// value: no answer says it, so no request does. A run's alone.
	opened map[objectKey]protocol.Agreed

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

	// record is the last run, for GET {url}/runs/{id}.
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
// describe answers and what the run's answer says are then the same end either way.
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
		Prune: cfg.Prune, TargetNamespace: cfg.TargetNamespace, Ignore: cfg.Ignore, Operation: st.Operation,
	}, nil
}

// Reserve takes the FolderApplier's turn for one run, until release, or returns ErrBusy.
func (a *Applier) Reserve() (func(), error) {
	if !a.running.TryLock() {
		return nil, ErrBusy
	}
	return a.running.Unlock, nil
}

// Run serves one request, and answers once it ended. It errs when it starts no run: ErrRefused, ErrBusy, or a
// stored state it cannot read. started, when set, is called once it does start. A run killed by a fault
// returns errKilled.
func (a *Applier) Run(ctx context.Context, req protocol.Request, started func()) (protocol.Run, error) {
	release, err := a.Reserve()
	if err != nil {
		return protocol.Run{}, err
	}
	defer release()
	return a.RunReserved(ctx, req, started)
}

// RunReserved is Run for a caller that holds the FolderApplier's turn.
func (a *Applier) RunReserved(ctx context.Context, req protocol.Request, started func()) (protocol.Run, error) {
	cfg, c, poller := a.settings()
	if err := check(cfg, req); err != nil {
		return protocol.Run{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()
	st, err := a.load(ctx)
	if err != nil {
		return protocol.Run{}, fmt.Errorf("load state: %w", err)
	}
	r := &run{Applier: a, cfg: cfg, client: c, poller: poller, req: req, st: st, steps: make(map[step]time.Duration)}
	r.out.Operation = protocol.Operation{ID: req.ID, Commit: req.Commit, Phase: protocol.PhaseRunning}
	a.recordMu.Lock()
	a.record = &r.out
	a.recordMu.Unlock()
	if started != nil {
		started()
	}
	at := time.Now()
	err = r.do(ctx)
	if r.dead.Load() {
		return protocol.Run{}, errKilled
	}
	a.recordMu.Lock()
	end(ctx, &r.out.Operation, err)
	op := r.out.Operation
	a.recordMu.Unlock()
	r.st.Operation = &op
	a.saveEnd(ctx, r.st)
	a.metrics.ended(op, time.Since(at), r.steps)
	for _, kept := range r.out.Kept {
		if err == nil && kept.Reason == protocol.KeptNotDeleted {
			a.metrics.left(notDeletedEdited)
		}
	}
	return r.out, nil
}

// Record returns the run with this id, as far as it is, when it is the last one. A run from before a restart is
// its stored operation alone: what it wrote was kept in memory.
func (a *Applier) Record(ctx context.Context, id string) (protocol.Run, bool, error) {
	a.recordMu.Lock()
	if rec := a.record; rec != nil && rec.ID == id {
		out := protocol.Run{
			Operation: rec.Operation, Written: slices.Clone(rec.Written), Deleted: slices.Clone(rec.Deleted),
			Kept: slices.Clone(rec.Kept), Agreed: slices.Clone(rec.Agreed),
		}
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
	return protocol.Run{Operation: *st.Operation}, true, nil
}

func check(cfg Config, req protocol.Request) error {
	switch {
	case req.Protocol != protocol.Version:
		return fmt.Errorf("%w: protocol %d, this applier speaks %d", ErrRefused, req.Protocol, protocol.Version)
	case req.Repository != cfg.Repository || req.Branch != cfg.Branch:
		return fmt.Errorf("%w: this applier applies %s at %s", ErrRefused, cfg.Repository, cfg.Branch)
	case req.Path != cfg.Path:
		return fmt.Errorf("%w: this applier applies %s", ErrRefused, displayDir(cfg.Path))
	case req.ID == "" || req.Commit == "":
		return fmt.Errorf("%w: a request needs an id and a commit", ErrRefused)
	case req.Files == nil:
		// Not an empty folder: that one is asked for with no file, and has everything it applied deleted.
		return fmt.Errorf("%w: a request needs its files", ErrRefused)
	}
	return nil
}

// run is one request in progress.
type run struct {
	*Applier

	// cfg, client and poller are the applier's settings when the run started: they shadow the
	// applier's, which Update may replace meanwhile. With a Config.Target, the last two are that cluster's.
	cfg    Config
	client client.Client
	poller *polling.StatusPoller

	req protocol.Request
	st  State
	// out is the run's answer so far. recordMu guards it, since Record reads it.
	out protocol.Run
	// steps is how long each step the run reached took so far.
	steps map[step]time.Duration

	dead atomic.Bool
	// faultMu serializes calls to the fault hook.
	faultMu sync.Mutex
}

// stage calls the fault hook. Once it kills the run, the run is dead: nothing more is stored
// or written, as after a real crash.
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

// timed does s, and adds how long that took to what the run spent on it.
func (r *run) timed(s step, do func() error) error {
	at := time.Now()
	defer func() { r.steps[s] += time.Since(at) }()
	return do()
}

// save stores the run's state, unless the run is dead.
func (r *run) save(ctx context.Context) error {
	if r.dead.Load() {
		return errKilled
	}
	return r.Applier.save(ctx, r.st)
}

func (r *run) do(ctx context.Context) error {
	op := r.out.Operation
	r.st.Operation = &op
	if err := r.save(ctx); err != nil {
		return failed(protocol.CauseStateNotStored, fmt.Errorf("record operation: %w", err))
	}
	if r.cfg.Target != nil {
		c, mapper, openAPI, err := r.cfg.Target.connect(ctx)
		if err != nil {
			return failed(protocol.CauseKubeConfigInvalid, err)
		}
		r.client, r.poller = c, polling.NewStatusPoller(c, mapper, polling.Options{})
		r.cfg.OpenAPI = openAPI
	}
	dec := newDecryptor(r.cfg.Decryption)
	before := r.filesBefore()
	var objects []*unstructured.Unstructured
	if err := r.timed(stepBuild, func() error {
		var err error
		objects, err = r.build(ctx, dec)
		return err
	}); err != nil {
		return err
	}
	rec := newRecorder(r.client, fieldManagerOf(r.cfg.Owner), func(w protocol.Write) {
		r.recordMu.Lock()
		defer r.recordMu.Unlock()
		r.out.Written = append(r.out.Written, w)
	})
	rec.owner, rec.did = r.cfg.Owner, r.metrics.object
	rec.confidential = func(obj client.Object) bool { return isSecret(obj) || dec.holds(obj) }
	rec.afterAnswer = func() error { return r.stage("answered") }
	var err error
	if rec.manifests, err = pack(objects); err != nil {
		return failed(protocol.CauseBuildFailed, err)
	}
	if err := r.timed(stepBuild, func() error {
		var err error
		rec.push, err = r.pushOf(ctx, dec, before, objects, rec.manifests)
		return err
	}); err != nil {
		return failed(protocol.CauseBuildFailed, err)
	}
	err = r.apply(ctx, rec, objects)
	if rec.push != nil {
		r.recordMu.Lock()
		defer r.recordMu.Unlock()
		r.out.Kept, r.out.Agreed = rec.push.kept, r.Applier.remember(rec, err == nil)
		slices.SortFunc(r.out.Kept, func(a, b protocol.Kept) int {
			return strings.Compare(a.Object.String(), b.Object.String())
		})
	}
	return err
}

// remember is what the run answers that Git and the cluster agree on: without the content of an object that can hold a
// decrypted value, which is kept here until a run succeeds.
func (a *Applier) remember(rec *recorder, succeeded bool) []protocol.Agreed {
	if succeeded || a.opened == nil {
		a.opened = map[objectKey]protocol.Agreed{}
	}
	agreed := rec.push.agreed
	for i := range agreed {
		object := &unstructured.Unstructured{Object: map[string]any{}}
		object.SetAPIVersion(agreed[i].Object.APIVersion)
		object.SetKind(agreed[i].Object.Kind)
		object.SetNamespace(agreed[i].Object.Namespace)
		object.SetName(agreed[i].Object.Name)
		if !rec.confidential(object) {
			continue
		}
		if !succeeded {
			a.opened[keyOf(object)] = agreed[i]
		}
		agreed[i].Content, agreed[i].Wanted = nil, nil
	}
	slices.SortFunc(agreed, func(a, b protocol.Agreed) int {
		return strings.Compare(a.Object.String(), b.Object.String())
	})
	return agreed
}

// filesBefore are the files the folder was built from before the push, nil for a request that does not say.
func (r *run) filesBefore() map[string][]byte {
	if r.req.Before == nil {
		return nil
	}
	files := maps.Clone(r.req.Files)
	for p, content := range r.req.Before {
		if content == nil {
			delete(files, p)
		} else {
			files[p] = content
		}
	}
	return files
}

// pushOf is what the push changed, from the files before it and the objects after it. It is nil for a request that does
// not say. When the files before it do not build, nobody can tell what the push changed, and the run fails before it
// writes anything: written whole, the folder would go over every edit that is not in Git yet
// (protocol.CauseBeforeNotBuilt).
func (r *run) pushOf(ctx context.Context, dec *decryptor, files map[string][]byte,
	objects []*unstructured.Unstructured, manifests map[*unstructured.Unstructured][]byte) (*push, error) {
	if files == nil {
		return nil, nil //nolint:nilnil // a nil push has every object written as the folder has it
	}
	known, err := readKnown(r.req.Known)
	if err != nil {
		return nil, err
	}
	unfinished, err := readUnfinished(r.req.Unfinished)
	if err != nil {
		return nil, err
	}
	before, err := buildFolder(ctx, files, r.cfg.Path, r.cfg.TargetNamespace, dec)
	r.req.Before, r.req.Known, r.req.Unfinished = nil, nil, nil
	if err != nil {
		return nil, failed(protocol.CauseBeforeNotBuilt, fmt.Errorf(
			"the folder builds, and not as it was before the push, so nothing tells what the push changed: %w", err))
	}
	for _, obj := range before {
		own(obj, r.cfg.Owner)
	}
	uids := make(map[objectKey]string, len(r.st.Inventory))
	for _, e := range r.st.Inventory {
		uids[e.id()] = e.UID
	}
	p, err := newPush(before, objects, manifests, lastKnown{objects: known, unfinished: unfinished, uids: uids,
		opened: r.opened, encrypted: dec.opened})
	if err != nil {
		return nil, err
	}
	if forgotten := p.forgotten(); len(forgotten) > 0 {
		ctrl.Log.WithName("folder-apply").
			Info("What a failed run wrote to an encrypted object cannot be taken out: folder-apply restarted since, and "+
				"takes it for an edit. Check the value in the cluster",
				"folderApplier", r.cfg.Owner, "commit", r.req.Commit, "objects", forgotten)
	}
	p.reapply(r.req.Reapply)
	p.declared = (&declarations{openAPI: r.cfg.OpenAPI}).of
	return p, nil
}

// build makes the folder's objects, as this FolderApplier's, and refuses a folder whose inventory would
// not fit the status: nothing is written yet.
func (r *run) build(ctx context.Context, dec *decryptor) ([]*unstructured.Unstructured, error) {
	objects, err := buildFolder(ctx, r.req.Files, r.cfg.Path, r.cfg.TargetNamespace, dec)
	r.req.Files = nil // a run holds its objects from here on, not their files too
	if err != nil {
		return nil, failed(protocol.CauseBuildFailed, err)
	}
	for _, obj := range objects {
		own(obj, r.cfg.Owner)
	}
	if err := fitsStatus(superset(r.st.Inventory, objects)); err != nil {
		return nil, failed(protocol.CauseTooLarge, err)
	}
	return objects, nil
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

	inventory := built(old, objects, rec)
	if !r.cfg.Prune {
		return r.saveInventory(ctx, inventory)
	}
	var kept []InventoryEntry
	pruneErr := r.timed(stepPrune, func() error {
		var err error
		kept, err = r.prune(ctx, rec, old, objects)
		return err
	})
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
		if uid := rec.state(keyOf(obj)).appliedUID; uid != "" {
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

// built is the inventory of the build alone, with the uids the apply answered. An object that was left as it is
// keeps the uid it had in old, also when old has it under another name (builtBy): without it, it would never be pruned.
// One that old does not have gets none, as it is not this FolderApplier's.
func built(old []InventoryEntry, objects []*unstructured.Unstructured, rec *recorder) []InventoryEntry {
	before, ours := map[objectKey]string{}, map[string]bool{}
	for _, e := range old {
		before[e.id()], ours[e.UID] = e.UID, true
	}
	out := make([]InventoryEntry, 0, len(objects))
	for _, obj := range objects {
		seen := rec.state(keyOf(obj))
		uid := seen.appliedUID
		if rec.leavesAlone(obj) {
			if uid = before[keyOf(obj)]; uid == "" && ours[seen.uid] {
				uid = seen.uid
			}
		}
		out = append(out, entryOf(obj, uid))
	}
	return out
}
