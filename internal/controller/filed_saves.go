// SPDX-License-Identifier: Apache-2.0

package controller

import (
	"context"
	"sync"
	"time"

	"github.com/fluxcd/pkg/apis/meta"
	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"

	configbutleraiv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/git"
)

// A write that carries a commit message is a save (docs/design/change-carriers.md). The branch worker
// decides which window it saves and hands it over (git.SaveFiler); the SaveFiler here creates the
// CommitRequest on the control cluster, and FiledSaves remembers it, so the core can tell a request
// the operator filed for a write from one a person created.

const (
	// FiledForWriteAnnotation is the audit ID of the write whose message a CommitRequest saves. It is
	// a pointer for a reader; the core never trusts it (FiledSaves).
	FiledForWriteAnnotation = "configbutler.ai/filed-for-write"
	// MessageFromAnnotation is where the message of a request the operator filed came from:
	// commit-message or change-cause. It is a record for a reader; nothing frames the message by it.
	MessageFromAnnotation = "configbutler.ai/message-from"
	// filedSaveQueue bounds the saves waiting to be created. A full queue drops a save: its window
	// closes on its own after its hold, under the write's message with no Commit-Request trailer, and
	// the drop is logged.
	filedSaveQueue = 256
	// filedSaveCreateTimeout bounds one create.
	filedSaveCreateTimeout = 10 * time.Second
	// filedSavePendingRecheck is how soon a step looks again at a request whose create is still in
	// flight: the watch may deliver the object before the create returns its UID.
	filedSavePendingRecheck = 100 * time.Millisecond
)

// FiledSaves remembers the CommitRequests the operator filed for writes that carried their message:
// by name while the create is in flight, then by UID. It is the trust: the core serves a request as
// filed for a write only when it is here with the same UID, so a person who creates a CommitRequest
// with the same annotations, or with the name the operator was about to use, gets an ordinary
// request. It lives in memory, as the worker's windows do: nothing here is assumed to survive a
// restart.
type FiledSaves struct {
	mu     sync.Mutex
	byName map[types.NamespacedName]*filedSave
}

type filedSave struct {
	// uid is empty while the create is in flight.
	uid         types.UID
	author      git.UserInfo
	messageFrom git.MessageSource
}

// filedState is what FiledSaves knows about a request.
type filedState int

const (
	// notFiled is a request the operator did not file.
	notFiled filedState = iota
	// filingInFlight is a request of a name the operator is creating right now: it may be the one.
	filingInFlight
	// filed is a request the operator filed for a write.
	filed
)

// lookup says whether cr is a request the operator filed, and if so whose save it is.
func (f *FiledSaves) lookup(cr *configbutleraiv1alpha3.CommitRequest) (filedState, filedSave) {
	if f == nil {
		return notFiled, filedSave{}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	entry := f.byName[client.ObjectKeyFromObject(cr)]
	switch {
	case entry == nil:
		return notFiled, filedSave{}
	case entry.uid == "":
		return filingInFlight, filedSave{}
	case entry.uid == cr.UID:
		return filed, *entry
	default:
		return notFiled, filedSave{}
	}
}

// window is the window a request the operator filed was filed for, which it is named after; empty for
// any other request.
func (f *FiledSaves) window(cr *configbutleraiv1alpha3.CommitRequest) string {
	if state, _ := f.lookup(cr); state != filed {
		return ""
	}
	return cr.Name
}

func (f *FiledSaves) begin(key types.NamespacedName, entry *filedSave) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, taken := f.byName[key]; taken {
		return false
	}
	if f.byName == nil {
		f.byName = map[types.NamespacedName]*filedSave{}
	}
	f.byName[key] = entry
	return true
}

func (f *FiledSaves) created(key types.NamespacedName, uid types.UID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if entry := f.byName[key]; entry != nil {
		entry.uid = uid
	}
}

func (f *FiledSaves) forget(key types.NamespacedName) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.byName, key)
}

// forgetGone drops the entry of a request that no longer exists, so the registry stays as small as the
// requests kept.
func (f *FiledSaves) forgetGone(key types.NamespacedName) {
	if f == nil {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if entry := f.byName[key]; entry != nil && entry.uid != "" {
		delete(f.byName, key)
	}
}

// SaveFiler creates the CommitRequest of each save a branch worker hands it, off the worker's loop.
// It is a controller-runtime Runnable.
type SaveFiler struct {
	client client.Client
	saves  *FiledSaves
	queue  chan git.SaveFiling
	log    logr.Logger
}

// NewSaveFiler is a SaveFiler that creates requests with c and remembers them in saves.
func NewSaveFiler(c client.Client, saves *FiledSaves, log logr.Logger) *SaveFiler {
	return &SaveFiler{client: c, saves: saves, queue: make(chan git.SaveFiling, filedSaveQueue), log: log}
}

// FileSave queues a save. It never blocks the worker.
func (s *SaveFiler) FileSave(filing git.SaveFiling) {
	select {
	case s.queue <- filing:
	default:
		s.log.Error(nil, "Save queue full; the write's message is not saved",
			"gitTarget", filing.GitTargetNamespace+"/"+filing.GitTargetName, "window", filing.Window,
			"auditID", filing.AuditID)
	}
}

// Start creates each queued save until ctx ends.
func (s *SaveFiler) Start(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case filing := <-s.queue:
			s.create(ctx, filing)
		}
	}
}

// NeedLeaderElection is false: a save is filed by the worker that holds the window, in this process.
func (s *SaveFiler) NeedLeaderElection() bool { return false }

func (s *SaveFiler) create(ctx context.Context, filing git.SaveFiling) {
	cr := filedCommitRequest(filing)
	key := client.ObjectKeyFromObject(cr)
	log := s.log.WithValues("commitRequest", key.String(), "author", filing.Author.Username,
		"changeKey", filing.ChangeKey, "auditID", filing.AuditID)
	if !s.saves.begin(key, &filedSave{author: filing.Author, messageFrom: filing.MessageFrom}) {
		log.Info("A save of this window is already filed")
		return
	}
	createCtx, cancel := context.WithTimeout(ctx, filedSaveCreateTimeout)
	defer cancel()
	if err := s.client.Create(createCtx, cr); err != nil {
		s.saves.forget(key)
		if apierrors.IsAlreadyExists(err) {
			log.Error(err, "A CommitRequest of the window's name exists already; the write's message is not saved")
			return
		}
		// A create that failed late may still have made the object. It is then served as a request the
		// operator made, and refused for want of a grant: the core never takes an object's annotations
		// for proof that it was filed. The window commits the write's message either way.
		log.Error(err, "Could not create the CommitRequest of a save a write carried; its window commits "+
			"the write's message without it")
		return
	}
	s.saves.created(key, cr.UID)
	log.Info("Filed the CommitRequest of a save a write carried", "messageFrom", string(filing.MessageFrom))
}

// filedCommitRequest is the CommitRequest of a save: in the GitTarget's namespace, named after the
// window it saves, owned by the GitTarget as the window's CommitWindow record is, with the request
// defaults (attach CurrentOrNext, attachTimeout 5s, maxDuration 2s).
func filedCommitRequest(filing git.SaveFiling) *configbutleraiv1alpha3.CommitRequest {
	cr := &configbutleraiv1alpha3.CommitRequest{
		ObjectMeta: metav1.ObjectMeta{
			Name:      filing.Window,
			Namespace: filing.GitTargetNamespace,
			Annotations: map[string]string{
				MessageFromAnnotation: string(filing.MessageFrom),
			},
		},
		Spec: configbutleraiv1alpha3.CommitRequestSpec{
			GitTargetRef: meta.NamespacedObjectReference{Name: filing.GitTargetName},
			Message:      filing.Message,
			ChangeKey:    filing.ChangeKey,
		},
	}
	if filing.AuditID != "" {
		cr.Annotations[FiledForWriteAnnotation] = filing.AuditID
	}
	if filing.ChangeKey != "" {
		cr.Labels = map[string]string{configbutleraiv1alpha3.CommitWindowChangeKeyLabel: filing.ChangeKey}
	}
	if filing.GitTargetUID != "" {
		cr.OwnerReferences = []metav1.OwnerReference{{
			APIVersion: configbutleraiv1alpha3.GroupVersion.String(),
			Kind:       "GitTarget",
			Name:       filing.GitTargetName,
			UID:        types.UID(filing.GitTargetUID),
			Controller: ptr.To(false),
		}}
	}
	return cr
}
