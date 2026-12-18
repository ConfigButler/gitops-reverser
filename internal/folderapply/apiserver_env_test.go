// SPDX-License-Identifier: Apache-2.0

package folderapply

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

const (
	testWait = 10 * time.Second
	testPoll = 20 * time.Millisecond
)

var configMapsGVR = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}

// apiServer is one envtest control plane: a real kube-apiserver and etcd, no controllers.
type apiServer struct {
	config  *rest.Config
	client  client.Client
	dynamic dynamic.Interface
}

// shared is the package's one control plane, started by TestMain; each test works in namespaces
// of its own.
var shared *apiServer

func TestMain(m *testing.M) {
	if of := os.Getenv(memoryChildEnv); of != "" {
		if err := measureMemory(of); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	// The FolderApplier CRD, for the applier process's own objects; every other test applies core kinds.
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		fmt.Fprintf(os.Stderr, "start envtest control plane: %v\n", err)
		os.Exit(1)
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme.Scheme})
	if err == nil {
		var dyn dynamic.Interface
		if dyn, err = dynamic.NewForConfig(cfg); err == nil {
			shared = &apiServer{config: cfg, client: c, dynamic: dyn}
		}
	}
	code := 1
	if err == nil {
		code = m.Run()
	} else {
		fmt.Fprintf(os.Stderr, "clients: %v\n", err)
	}
	_ = env.Stop()
	os.Exit(code)
}

func startAPIServer(t *testing.T) *apiServer {
	t.Helper()
	return shared
}

// namespace creates a namespace of its own for one test, named after name: unique across repeated
// runs on the shared control plane.
func (s *apiServer) namespace(t *testing.T, name string) string {
	t.Helper()
	name = fmt.Sprintf("%s-%d", name, namespaces.Add(1))
	require.NoError(t, s.client.Create(context.Background(), &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: name},
	}))
	return name
}

var namespaces atomic.Int64
