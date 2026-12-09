// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/spf13/cobra"

	configv1alpha3 "github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/onboarding"
)

// clusterFactory connects to the cluster a kubeconfig and context name, for check and new-target.
type clusterFactory func(kubeconfig, contextName string) (*onboarding.Cluster, error)

// clusterArgs are the flags that name a cluster to read: a kubeconfig, or a discovery dump.
type clusterArgs struct {
	kubeconfig, contextName, apiResources string
}

// flags registers the cluster flags.
func (a *clusterArgs) flags(cmd *cobra.Command) {
	f := cmd.Flags()
	f.StringVar(&a.kubeconfig, "kubeconfig", "", "read this cluster, read-only, with your credential: the types "+
		"it serves, the KubeProvider and GitBranch, and the live objects the rules watch, for an estimate of the "+
		"first sync")
	f.StringVar(&a.contextName, "context", "", "the kubeconfig context to read (implies the standard kubeconfig "+
		"when --kubeconfig is not given)")
	f.StringVar(&a.apiResources, "api-resources", "", "a discovery dump from 'manifest-analyzer discovery': the "+
		"types its cluster served when it was taken, and no object")
}

// args are the flags as given, for a command that repeats them.
func (a *clusterArgs) args() []string {
	var out []string
	for _, f := range []struct{ name, value string }{
		{"--kubeconfig", a.kubeconfig}, {"--context", a.contextName}, {"--api-resources", a.apiResources},
	} {
		if f.value != "" {
			out = append(out, f.name, f.value)
		}
	}
	return out
}

// cluster is the cluster the flags name, nil when they name none.
func (a *clusterArgs) cluster(connect clusterFactory) (*onboarding.Cluster, error) {
	live := a.kubeconfig != "" || a.contextName != ""
	switch {
	case live && a.apiResources != "":
		return nil, usagef("--api-resources reads a dump; --kubeconfig and --context read a cluster: give one")
	case a.apiResources != "":
		return dumpCluster(a.apiResources)
	case live:
		return connect(a.kubeconfig, a.contextName)
	default:
		return nil, nil //nolint:nilnil // no cluster named: the check runs offline
	}
}

// newKubeCluster connects to the cluster of a kubeconfig, for discovery, gets and lists.
func newKubeCluster(kubeconfig, contextName string) (*onboarding.Cluster, error) {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	if kubeconfig != "" {
		rules.ExplicitPath = kubeconfig
	}
	config := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules,
		&clientcmd.ConfigOverrides{CurrentContext: contextName})
	raw, err := config.RawConfig()
	if err != nil {
		return nil, fmt.Errorf("load kubeconfig: %w", err)
	}
	if contextName == "" {
		contextName = raw.CurrentContext
	}
	restConfig, err := config.ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("load kubeconfig: %w", err)
	}
	disco, err := discovery.NewDiscoveryClientForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("create discovery client: %w", err)
	}
	dyn, err := dynamic.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("create client: %w", err)
	}
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	if err := configv1alpha3.AddToScheme(scheme); err != nil {
		return nil, err
	}
	reader, err := client.New(restConfig, client.Options{Scheme: scheme})
	if err != nil {
		return nil, fmt.Errorf("create client: %w", err)
	}
	return &onboarding.Cluster{
		Name: fmt.Sprintf("the cluster of kubeconfig context %q", contextName), Discovery: disco, Dynamic: dyn,
		Reader: reader,
	}, nil
}

// dumpCluster reads a discovery dump as a cluster that holds no object.
func dumpCluster(file string) (*onboarding.Cluster, error) {
	content, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("--api-resources: %w", err)
	}
	var dump discoveryDump
	if err := json.Unmarshal(content, &dump); err != nil {
		return nil, fmt.Errorf("--api-resources %s is not a discovery dump: %w", file, err)
	}
	if len(dump.Resources) == 0 {
		return nil, fmt.Errorf("--api-resources %s holds no resource list", file)
	}
	return &onboarding.Cluster{
		Name: fmt.Sprintf("the discovery dump %s", file), Discovery: dumpDiscovery{dump: dump}, Captured: true,
	}, nil
}

// dumpDiscovery serves a discovery dump as discovery: its failed group/versions fail again.
type dumpDiscovery struct{ dump discoveryDump }

func (d dumpDiscovery) ServerGroupsAndResources() ([]*metav1.APIGroup, []*metav1.APIResourceList, error) {
	if len(d.dump.FailedGroupVersions) == 0 {
		return d.dump.Groups, d.dump.Resources, nil
	}
	failed := map[schema.GroupVersion]error{}
	for gv, msg := range d.dump.FailedGroupVersions {
		parsed, err := schema.ParseGroupVersion(gv)
		if err != nil {
			continue
		}
		failed[parsed] = errors.New(msg)
	}
	return d.dump.Groups, d.dump.Resources, &discovery.ErrGroupDiscoveryFailed{Groups: failed}
}
