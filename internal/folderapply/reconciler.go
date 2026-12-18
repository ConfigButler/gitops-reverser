// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"context"
	"fmt"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// Reconciler serves each FolderApplier's protocol on the Host while the FolderApplier exists, with the
// settings its spec says. It is the applier process's only controller; the operator never reconciles
// a FolderApplier.
type Reconciler struct {
	// Client reads FolderAppliers, through the manager's cache, and writes their Ready condition, as
	// the applier's own ServiceAccount. Their stored state is read and written uncached.
	Client client.Client
	// REST is the configuration the applies are made with: as the applier's own ServiceAccount, or
	// impersonating the one spec.serviceAccountName names.
	REST *rest.Config
	// Scheme and Mapper make the clients the applies are made with.
	Scheme *runtime.Scheme
	Mapper meta.RESTMapper
	Host   *Host
	// Concurrency and OverrideManagers are every applier's, as Config has them.
	Concurrency      int
	OverrideManagers []string
	// Metrics counts the runs; nil counts none.
	Metrics *Metrics

	mu      sync.Mutex
	clients map[clientKey]client.Client
}

// clientKey is a client applies are made with: the ServiceAccount it impersonates, empty for the applier's own,
// and whether it leaves the API server's warnings out of the log.
type clientKey struct {
	as    types.NamespacedName
	quiet bool
}

// ConditionReady is a FolderApplier's Ready condition.
const ConditionReady = "Ready"

// Reasons of a FolderApplier's Ready condition.
const (
	ReasonServing          = "Serving"
	ReasonClientNotCreated = "ClientNotCreated"
	ReasonStateNotReadable = "StateNotReadable"
)

// Reconcile serves one FolderApplier, or stops serving one that is gone.
func (r *Reconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var da v1alpha3.FolderApplier
	if err := r.Client.Get(ctx, req.NamespacedName, &da); err != nil {
		if apierrors.IsNotFound(err) {
			r.Host.Remove(req.NamespacedName)
			r.Metrics.forget(req.NamespacedName)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}
	if !da.DeletionTimestamp.IsZero() {
		r.Host.Remove(req.NamespacedName)
		return ctrl.Result{}, nil
	}

	cfg := ConfigOf(&da)
	cfg.Concurrency, cfg.OverrideManagers = r.Concurrency, r.OverrideManagers
	// The store reads uncached, as the applier's own ServiceAccount: a run's Load must see the last Save,
	// and an impersonated identity need not reach the status.
	own, err := r.clientFor(req.Namespace, "", false)
	if err != nil {
		return ctrl.Result{}, err
	}
	c := own
	if k := da.Spec.KubeConfig; k != nil {
		cfg.Target = &Target{
			Secret: types.NamespacedName{Namespace: req.Namespace, Name: k.SecretRef.Name}, Key: k.SecretRef.Key,
			Reader: own, Scheme: r.Scheme,
			Settings: r.settingsFor(req.Namespace, da.Spec.ServiceAccountName, da.Spec.Decryption != nil),
		}
	} else {
		settings := r.settingsFor(req.Namespace, da.Spec.ServiceAccountName, da.Spec.Decryption != nil)
		c, err = r.clientFor(req.Namespace, da.Spec.ServiceAccountName, da.Spec.Decryption != nil)
		if err == nil {
			cfg.OpenAPI, err = openAPIOf(settings)
		}
		if err != nil {
			return ctrl.Result{}, r.setReady(ctx, req.NamespacedName, da.Generation, metav1.ConditionFalse,
				ReasonClientNotCreated, err.Error())
		}
	}
	if d := da.Spec.Decryption; d != nil {
		cfg.Decryption = &Decryption{
			Secret: types.NamespacedName{Namespace: req.Namespace, Name: d.SecretRef.Name}, Reader: own,
		}
	}
	store := StatusStore{Client: own, Key: req.NamespacedName, UID: da.UID}
	// An applier with another store is that of a FolderApplier deleted since, and starts anew.
	if a := r.Host.Applier(req.NamespacedName); a != nil && a.store == store {
		a.Update(cfg, c, r.Mapper)
	} else {
		a = New(cfg, c, r.Mapper, store)
		a.running, a.metrics = r.Host.turnOf(req.NamespacedName), r.Metrics.of(req.NamespacedName)
		// A run the stored state calls Running died with the process before this one.
		if err := a.Start(ctx); err != nil {
			_ = r.setReady(ctx, req.NamespacedName, da.Generation, metav1.ConditionFalse, ReasonStateNotReadable,
				err.Error())
			return ctrl.Result{}, err
		}
		r.Host.Serve(req.NamespacedName, a)
	}
	return ctrl.Result{}, r.setReady(ctx, req.NamespacedName, da.Generation, metav1.ConditionTrue, ReasonServing,
		fmt.Sprintf("serving %s%s/%s", protocol.PathPrefix, req.Namespace, req.Name))
}

// ConfigOf is the Config a FolderApplier's spec says.
func ConfigOf(da *v1alpha3.FolderApplier) Config {
	cfg := Config{
		Owner:      da.Namespace + "/" + da.Name,
		Repository: da.Spec.Repository, Branch: da.Spec.Branch, Path: da.Spec.Path, Prune: da.Prunes(),
		TargetNamespace: da.Spec.TargetNamespace, Ignore: da.Spec.Ignore,
	}
	if da.Spec.Timeout != nil {
		cfg.Timeout = da.Spec.Timeout.Duration
	}
	return cfg
}

// clientFor is the client applies are made with: uncached, since a write is sent at the version just
// read, and as the ServiceAccount name of namespace when name is set. A quiet one does not log the warnings of
// the API server, which an admission policy can word with a value of the object.
func (r *Reconciler) clientFor(namespace, name string, quiet bool) (client.Client, error) {
	key := clientKey{as: types.NamespacedName{Namespace: namespace, Name: name}, quiet: quiet}
	if name == "" {
		key.as = types.NamespacedName{}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.clients[key]; ok {
		return c, nil
	}
	c, err := client.New(r.settingsFor(namespace, name, quiet), client.Options{Scheme: r.Scheme, Mapper: r.Mapper})
	if err != nil {
		return nil, fmt.Errorf("create the client to apply with: %w", err)
	}
	if r.clients == nil {
		r.clients = map[clientKey]client.Client{}
	}
	r.clients[key] = c
	return c, nil
}

// settingsFor is REST as the ServiceAccount name of namespace, when name is set, and quiet or not.
func (r *Reconciler) settingsFor(namespace, name string, quiet bool) *rest.Config {
	cfg := rest.CopyConfig(r.REST)
	if name != "" {
		cfg.Impersonate = rest.ImpersonationConfig{UserName: "system:serviceaccount:" + namespace + ":" + name}
	}
	if quiet {
		cfg.WarningHandlerWithContext = rest.NoWarnings{}
	}
	return cfg
}

// setReady writes the Ready condition, leaving the rest of the status, which runs write, as it is.
func (r *Reconciler) setReady(ctx context.Context, key types.NamespacedName, generation int64,
	status metav1.ConditionStatus, reason, message string) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var da v1alpha3.FolderApplier
		if err := r.Client.Get(ctx, key, &da); err != nil {
			return client.IgnoreNotFound(err)
		}
		changed := meta.SetStatusCondition(&da.Status.Conditions, metav1.Condition{
			Type: ConditionReady, Status: status, Reason: reason, Message: message, ObservedGeneration: generation,
			LastTransitionTime: metav1.NewTime(time.Now()),
		})
		if !changed && da.Status.ObservedGeneration == generation {
			return nil
		}
		da.Status.ObservedGeneration = generation
		return r.Client.Status().Update(ctx, &da)
	})
}

// SetupWithManager reconciles FolderAppliers in mgr.
func (r *Reconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).For(&v1alpha3.FolderApplier{}).Named("folderapplier").Complete(r)
}
