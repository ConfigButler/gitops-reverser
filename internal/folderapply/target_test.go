// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	meta "github.com/fluxcd/pkg/apis/meta"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply/protocol"
)

// anotherCluster is a control plane of its own, beside the one the applier runs in, and a client for it. It serves
// a cluster-scoped type the applier's own does not.
func anotherCluster(t *testing.T) (*rest.Config, client.Client) {
	t.Helper()
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("testdata", "ring-crd.yaml")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	require.NoError(t, err)
	t.Cleanup(func() { _ = env.Stop() })
	c, err := client.New(cfg, client.Options{})
	require.NoError(t, err)
	return cfg, c
}

// kubeConfigOf is a kubeconfig that reaches the cluster of cfg, with change made to it.
func kubeConfigOf(t *testing.T, cfg *rest.Config, change func(*clientcmdapi.Cluster, *clientcmdapi.AuthInfo)) []byte {
	t.Helper()
	cluster := &clientcmdapi.Cluster{Server: cfg.Host, CertificateAuthorityData: cfg.CAData}
	user := &clientcmdapi.AuthInfo{ClientCertificateData: cfg.CertData, ClientKeyData: cfg.KeyData}
	if change != nil {
		change(cluster, user)
	}
	raw, err := clientcmd.Write(clientcmdapi.Config{
		Clusters: map[string]*clientcmdapi.Cluster{
			"c": cluster,
		},
		AuthInfos:      map[string]*clientcmdapi.AuthInfo{"u": user},
		Contexts:       map[string]*clientcmdapi.Context{"x": {Cluster: "c", AuthInfo: "u"}},
		CurrentContext: "x",
	})
	require.NoError(t, err)
	return raw
}

// remoteApplier is a process that serves one FolderApplier, web in ns, with spec changed by change, and apply, which
// has it apply files.
func remoteApplier(t *testing.T, ns string, change func(*v1alpha3.FolderApplierSpec)) (
	*process, func(files map[string]string) protocol.Run) {
	t.Helper()
	p := startProcess(t)
	p.reconciler.REST = rest.CopyConfig(p.reconciler.REST)
	p.reconciler.REST.QPS, p.reconciler.REST.Burst = 50, 300 // cmd/folder-apply's defaults
	key := p.folderApplier(t, ns)
	// Created again, since most of what change sets is immutable.
	da := p.get(t, key)
	require.NoError(t, p.client.Delete(context.Background(), &da))
	da.ObjectMeta = metav1.ObjectMeta{Namespace: ns, Name: "web"}
	change(&da.Spec)
	require.NoError(t, p.client.Create(context.Background(), &da))
	p.reconcile(t, key)
	runs := 0
	return p, func(files map[string]string) protocol.Run {
		t.Helper()
		runs++
		run, err := p.host.Applier(key).Run(context.Background(), protocol.Request{
			Protocol: protocol.Version, ID: fmt.Sprintf("run-%d", runs), Repository: da.Spec.Repository,
			Branch: da.Spec.Branch, Commit: "c1", Files: toBytes(files),
		}, nil)
		require.NoError(t, err)
		return run
	}
}

func inCluster(secret string) func(*v1alpha3.FolderApplierSpec) {
	return func(s *v1alpha3.FolderApplierSpec) {
		s.KubeConfig = &v1alpha3.FolderApplierKubeConfig{SecretRef: meta.SecretKeyReference{Name: secret}}
	}
}

func ring(name string) string {
	return "apiVersion: test.configbutler.ai/v1\nkind: Ring\nmetadata: {name: " + name + "}\n"
}

// With spec.kubeConfig a folder is applied, changed and pruned in the cluster that names, also objects of a type
// the applier's own cluster does not serve. The FolderApplier's status stays in the applier's own, and nothing
// of the folder reaches that one.
func TestProcess_AppliesToTheClusterOfItsKubeConfig(t *testing.T) {
	ctx := context.Background()
	cfg, remote := anotherCluster(t)
	ns := startAPIServer(t).namespace(t, "process-remote")
	require.NoError(t, remote.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop"}}))
	p, apply := remoteApplier(t, ns, func(s *v1alpha3.FolderApplierSpec) {
		inCluster("shop-kubeconfig")(s)
		s.TargetNamespace = "shop"
	})

	run := apply(map[string]string{"apps/cm.yaml": configMapYAML("web")})
	require.Equal(t, protocol.CauseKubeConfigInvalid, run.Cause, run.Reason)
	require.Contains(t, run.Reason, ns+"/shop-kubeconfig")

	// Created after the FolderApplier: each run reads it.
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "shop-kubeconfig"},
		Data: map[string][]byte{"value.yaml": kubeConfigOf(t, cfg, nil)}}
	require.NoError(t, p.client.Create(ctx, secret))
	files := map[string]string{
		"apps/cm.yaml": configMapYAML("web"), "apps/old.yaml": configMapYAML("old"),
		"apps/rings.yaml": ring("a") + "---\n" + ring("b"),
	}
	run = apply(files)
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	var cm corev1.ConfigMap
	require.NoError(t, remote.Get(ctx, types.NamespacedName{Namespace: "shop", Name: "web"}, &cm),
		"in spec.targetNamespace, whatever its file says")
	require.Contains(t, run.Written, protocol.Write{UID: string(cm.UID), Version: cm.ResourceVersion})
	require.Len(t, run.Written, 4)

	// The same again writes nothing: every object was read where it is, the cluster-scoped ones too, which kustomize
	// gave the namespace as well.
	run = apply(files)
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	require.Empty(t, run.Written)

	files["apps/rings.yaml"] = ring("a")
	delete(files, "apps/old.yaml")
	run = apply(files)
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	require.Len(t, run.Deleted, 2, "what left the folder is pruned there")
	require.Len(t, p.get(t, types.NamespacedName{Namespace: ns, Name: "web"}).Status.Inventory, 2)
	for _, namespace := range []string{ns, "shop", "team-a"} {
		err := p.client.Get(ctx, types.NamespacedName{Namespace: namespace, Name: "web"}, &corev1.ConfigMap{})
		require.True(t, apierrors.IsNotFound(err), "nothing is written in the applier's own cluster: %v", err)
	}

	// With spec.serviceAccountName as well, the applies are made as that ServiceAccount there.
	key := types.NamespacedName{Namespace: ns, Name: "web"}
	da := p.get(t, key)
	da.Spec.ServiceAccountName = "deployer"
	require.NoError(t, p.client.Update(ctx, &da))
	p.reconcile(t, key)
	run = apply(map[string]string{"apps/cm.yaml": configMapYAML("web")})
	require.Equal(t, protocol.CauseWriteRefused, run.Cause, run.Reason)
	require.Contains(t, run.Reason, "system:serviceaccount:"+ns+":deployer")
	require.NoError(t, remote.Create(ctx, &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "deployer"},
		RoleRef:    rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: "cluster-admin"},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Namespace: ns, Name: "deployer"}},
	}))
	require.Eventually(t, func() bool {
		return apply(map[string]string{"apps/cm.yaml": configMapYAML("web")}).Phase == protocol.PhaseSucceeded
	}, testWait, 200*time.Millisecond)
}

// The client of a kubeconfig has the request rate of the process. One made without it sends 5 requests a second,
// and these take a quarter of a minute.
func TestProcess_AKubeConfigsClientKeepsTheRequestRate(t *testing.T) {
	s := startAPIServer(t)
	ns := s.namespace(t, "process-rate")
	p, apply := remoteApplier(t, ns, inCluster("self"))
	require.NoError(t, p.client.Create(context.Background(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "self"},
		Data:       map[string][]byte{"value": kubeConfigOf(t, s.config, nil)}}))
	files := map[string]string{}
	for i := range 75 {
		name := fmt.Sprintf("cm-%02d", i)
		files["apps/"+name+".yaml"] = strings.ReplaceAll(configMapYAML(name), "team-a", ns)
	}
	started := time.Now()
	run := apply(files)
	require.Equal(t, protocol.PhaseSucceeded, run.Phase, run.Reason)
	require.Len(t, run.Written, 75)
	require.Less(t, time.Since(started), 8*time.Second)
}

// A kubeconfig that would have the applier run a command, read a file of its pod, or trust any server is refused, and
// so is what is no kubeconfig. The reason quotes nothing of it.
func TestProcess_RefusesAKubeConfigThatReachesIntoItsPod(t *testing.T) {
	s := startAPIServer(t)
	for _, tc := range []struct {
		name, key string
		data      map[string][]byte
		want      string
	}{
		{name: "a command", want: "runs a command", data: map[string][]byte{"value": kubeConfigOf(t, s.config,
			func(_ *clientcmdapi.Cluster, u *clientcmdapi.AuthInfo) {
				u.Exec = &clientcmdapi.ExecConfig{Command: "/bin/sh", APIVersion: "client.authentication.k8s.io/v1",
					InteractiveMode: clientcmdapi.NeverExecInteractiveMode}
			})}},
		{name: "a token file", want: "names a file", data: map[string][]byte{"value": kubeConfigOf(t, s.config,
			func(_ *clientcmdapi.Cluster, u *clientcmdapi.AuthInfo) { u.TokenFile = "/var/run/secrets/token" })}},
		{name: "no TLS verification", want: "skips TLS verification", data: map[string][]byte{"value": kubeConfigOf(t,
			s.config, func(c *clientcmdapi.Cluster, _ *clientcmdapi.AuthInfo) {
				c.InsecureSkipTLSVerify, c.CertificateAuthorityData = true, nil
			})}},
		{name: "no kubeconfig", want: "is no kubeconfig", data: map[string][]byte{"value": []byte("hunter2: [")}},
		{name: "another key", key: "kube", want: `no entry "kube"`, data: map[string][]byte{"value": []byte("x")}},
		{name: "no key of its own", want: `no entry "value" or "value.yaml"`, data: map[string][]byte{"k": []byte("x")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := s.namespace(t, "process-kubeconfig")
			p, apply := remoteApplier(t, ns, func(spec *v1alpha3.FolderApplierSpec) {
				inCluster("remote")(spec)
				spec.KubeConfig.SecretRef.Key = tc.key
			})
			require.NoError(t, p.client.Create(context.Background(), &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "remote"}, Data: tc.data}))
			run := apply(map[string]string{"apps/cm.yaml": configMapYAML("web")})
			require.Equal(t, protocol.PhaseFailed, run.Phase)
			require.Equal(t, protocol.CauseKubeConfigInvalid, run.Cause)
			require.Contains(t, run.Reason, tc.want)
			require.NotContains(t, run.Reason, "hunter2")
		})
	}
}

// Where a FolderApplier applies to cannot change: its inventory is of that place. What it leaves out can.
func TestFolderApplier_WhereItAppliesToIsImmutable(t *testing.T) {
	ctx := context.Background()
	p := startProcess(t)
	ns := startAPIServer(t).namespace(t, "immutable-place")
	key := p.folderApplier(t, ns)
	for name, change := range map[string]func(*v1alpha3.FolderApplierSpec){
		"kubeConfig added":      inCluster("remote"),
		"targetNamespace added": func(s *v1alpha3.FolderApplierSpec) { s.TargetNamespace = "shop" },
	} {
		da := p.get(t, key)
		change(&da.Spec)
		require.ErrorContains(t, p.client.Update(ctx, &da), "is immutable", name)
	}
	da := p.get(t, key)
	da.Spec.Ignore = "/docs/"
	require.NoError(t, p.client.Update(ctx, &da))
}
