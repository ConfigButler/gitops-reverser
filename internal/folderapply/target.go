// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"context"
	"errors"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/openapi"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"

	"github.com/ConfigButler/gitops-reverser/internal/kubeconfig"
)

// Target is a cluster other than the applier's own, reached through a kubeconfig in a Secret.
type Target struct {
	// Secret and Key say where the kubeconfig is; an empty Key is "value", and then "value.yaml", as in Flux.
	Secret types.NamespacedName
	Key    string
	// Reader reads the Secret, as the applier's own ServiceAccount.
	Reader client.Reader
	// Settings are what a client has that the kubeconfig does not decide: the request rate, what is done with
	// warnings, and the ServiceAccount of spec.serviceAccountName, when that names one. Left out, the rate is
	// client-go's of 5 a second.
	Settings *rest.Config
	// Scheme makes the client.
	Scheme *runtime.Scheme
}

// connect reads the kubeconfig and makes the client to apply with. It is done for each run, so a renewed
// credential is used at once, and with a REST mapper of its own: each cluster serves its own types, and two kcp
// workspaces serve different ones.
func (t *Target) connect(ctx context.Context) (client.Client, meta.RESTMapper, openapi.Client, error) {
	cfg, err := t.restConfig(ctx)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("the kubeconfig in Secret %s: %w", t.Secret, err)
	}
	httpClient, err := rest.HTTPClientFor(cfg)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("the kubeconfig in Secret %s: %w", t.Secret, err)
	}
	mapper, err := apiutil.NewDynamicRESTMapper(cfg, httpClient)
	if err != nil {
		return nil, nil, nil, err
	}
	openAPI, err := openAPIOf(cfg)
	if err != nil {
		return nil, nil, nil, err
	}
	c, err := client.New(cfg, client.Options{HTTPClient: httpClient, Scheme: t.Scheme, Mapper: mapper})
	return c, mapper, openAPI, err
}

func (t *Target) restConfig(ctx context.Context) (*rest.Config, error) {
	var secret corev1.Secret
	if err := t.Reader.Get(ctx, t.Secret, &secret); err != nil {
		return nil, err
	}
	raw, _, ok := kubeconfig.ResolveKey(secret.Data, t.Key)
	if !ok {
		if t.Key != "" {
			return nil, fmt.Errorf("it has no entry %q", t.Key)
		}
		return nil, errors.New(`it has no entry "value" or "value.yaml"`)
	}
	// The zero policy allows nothing that runs or reads something in this process's pod.
	cfg, err := kubeconfig.BuildRESTConfig(raw, kubeconfig.SafetyPolicy{})
	if err != nil {
		return nil, refusedKubeConfig(err)
	}
	cfg.QPS, cfg.Burst = t.Settings.QPS, t.Settings.Burst
	// As in Flux, a kubeconfig that impersonates a user keeps doing so, unless spec.serviceAccountName names who to
	// apply as. Dropping it would apply with the rights of the credential behind that user.
	if t.Settings.Impersonate.UserName != "" {
		cfg.Impersonate = t.Settings.Impersonate
	}
	cfg.WarningHandlerWithContext = t.Settings.WarningHandlerWithContext
	return cfg, nil
}

// refusedKubeConfig says why a kubeconfig is not used, without the parser's words: they can quote what it holds.
func refusedKubeConfig(err error) error {
	reason := ""
	if rejected, ok := kubeconfig.AsRejection(err); ok {
		reason = rejected.Reason
	}
	switch reason {
	case kubeconfig.ReasonExecNotAllowed:
		return errors.New("it runs a command to get its credential, which must be in the kubeconfig itself")
	case kubeconfig.ReasonFileReferenceNotAllowed:
		return errors.New("it names a file, and what that holds must be in the kubeconfig itself")
	case kubeconfig.ReasonInsecureTLSNotAllowed:
		return errors.New("it skips TLS verification: put the cluster's CA in it")
	}
	return errors.New("it is no kubeconfig")
}
