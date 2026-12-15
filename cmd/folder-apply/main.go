// SPDX-License-Identifier: Apache-2.0

// Command folder-apply is GitOps Reverser's own applier (docs/future/folder-apply-plan.md): it serves
// the protocol of every FolderApplier in its cluster at /appliers/<namespace>/<name>, and applies a
// FolderApplier's folder, from the files a request carries, when GitOps Reverser asks. It holds no Git
// credential, and imports nothing of the operator's: only internal/folderapply, the render it builds
// with, and the API types.
package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/certwatcher"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/ConfigButler/gitops-reverser/api/v1alpha3"
	"github.com/ConfigButler/gitops-reverser/internal/folderapply"
)

// config is the applier's flags.
type config struct {
	bindAddress     string
	probeAddress    string
	certDir         string
	certName        string
	keyName         string
	audience        string
	shutdownTimeout time.Duration
	// metricsAddress serves the metrics; "0" serves none.
	metricsAddress string
	concurrent     int
	concurrentSSA  int
	// overrideManagers are the --override-manager flags.
	overrideManagers []string
	qps              float64
	burst            int
}

const (
	// defaultShutdownTimeout is how long a stop waits for a running apply: a FolderApplier's default
	// spec.timeout and a margin.
	defaultShutdownTimeout = 5*time.Minute + 30*time.Second
	// defaultQPS and defaultBurst are kustomize-controller's client rate.
	defaultQPS   = 50
	defaultBurst = 300
	// readHeaderTimeout bounds how long a caller may take to send a request's headers.
	readHeaderTimeout = 10 * time.Second
)

func parseFlags(fs *flag.FlagSet, args []string) (config, *zap.Options, error) {
	var cfg config
	fs.StringVar(&cfg.bindAddress, "bind-address", ":9443", "The address the protocol is served at.")
	fs.StringVar(&cfg.probeAddress, "health-probe-bind-address", ":8081", "The address the probes are served at.")
	fs.StringVar(&cfg.certDir, "cert-dir", "",
		"The directory of the serving certificate. Empty serves plain HTTP: for tests only, since a bearer "+
			"token and an answer are then readable on the way.")
	fs.StringVar(&cfg.certName, "cert-name", "tls.crt", "The certificate file in --cert-dir.")
	fs.StringVar(&cfg.keyName, "key-name", "tls.key", "The key file in --cert-dir.")
	fs.StringVar(&cfg.audience, "token-audience", v1alpha3.FolderApplyTokenAudience,
		"The only audience a caller's ServiceAccount token is taken for.")
	fs.DurationVar(&cfg.shutdownTimeout, "shutdown-timeout", defaultShutdownTimeout,
		"How long a stop waits for a running apply to end.")
	fs.StringVar(&cfg.metricsAddress, "metrics-bind-address", "0",
		"The address the metrics are served at, over plain HTTP. 0 serves none.")
	fs.IntVar(&cfg.concurrent, "concurrent", folderapply.DefaultConcurrent,
		"How many applies run at once. A request beyond it is answered 429, and GitOps Reverser asks again.")
	fs.IntVar(&cfg.concurrentSSA, "concurrent-ssa", folderapply.DefaultConcurrentSSA,
		"How many writes one apply sends at once.")
	fs.Func("override-manager", "A field manager, by the start of its name, whose fields an apply takes over, so that "+
		"one the folder no longer holds is removed. Can be given more than once; kubectl's are always taken over.",
		func(name string) error {
			if name == "" {
				return errors.New("a field manager needs a name")
			}
			cfg.overrideManagers = append(cfg.overrideManagers, name)
			return nil
		})
	fs.Float64Var(&cfg.qps, "kube-api-qps", defaultQPS, "Requests a second to the API server it applies to.")
	fs.IntVar(&cfg.burst, "kube-api-burst", defaultBurst, "Requests in a burst to the API server it applies to.")
	opts := &zap.Options{}
	opts.BindFlags(fs)
	if err := fs.Parse(args); err != nil {
		return config{}, nil, err
	}
	if cfg.concurrent < 1 || cfg.concurrentSSA < 1 {
		return config{}, nil, errors.New("--concurrent and --concurrent-ssa must be at least 1")
	}
	return cfg, opts, nil
}

// memoryLimitEnv holds the container's memory limit in bytes (the chart sets it from
// folderApply.resources).
const memoryLimitEnv = "MEMORY_LIMIT"

// limitMemory has Go collect garbage harder before its memory passes four fifths of limit, the container's
// in bytes: left alone it lets the heap double, and building a large folder would get the process killed.
// It does nothing for an empty limit, or when GOMEMLIMIT already says one.
func limitMemory(limit string) error {
	if limit == "" || os.Getenv("GOMEMLIMIT") != "" {
		return nil
	}
	bytes, err := strconv.ParseInt(limit, 10, 64)
	if err != nil || bytes <= 0 {
		return fmt.Errorf("%s %q is no number of bytes", memoryLimitEnv, limit)
	}
	debug.SetMemoryLimit(bytes / 5 * 4) //nolint:mnd // four fifths, as above
	return nil
}

func main() {
	cfg, opts, err := parseFlags(flag.CommandLine, os.Args[1:])
	if err != nil {
		os.Exit(2) //nolint:mnd // flag's own exit code for a bad flag
	}
	ctrl.SetLogger(zap.New(zap.UseFlagOptions(opts)))
	log := ctrl.Log.WithName("folder-apply")
	err = limitMemory(os.Getenv(memoryLimitEnv))
	if err == nil {
		err = run(ctrl.SetupSignalHandler(), cfg)
	}
	if err != nil {
		log.Error(err, "the applier stopped")
		os.Exit(1)
	}
}

func run(ctx context.Context, cfg config) error {
	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(apiextensionsv1.AddToScheme(scheme))
	utilruntime.Must(v1alpha3.AddToScheme(scheme))

	restCfg := ctrl.GetConfigOrDie()
	restCfg.QPS, restCfg.Burst = float32(cfg.qps), cfg.burst
	mgr, err := ctrl.NewManager(restCfg, ctrl.Options{
		Scheme:                  scheme,
		Metrics:                 metricsserver.Options{BindAddress: cfg.metricsAddress},
		HealthProbeBindAddress:  cfg.probeAddress,
		GracefulShutdownTimeout: ptrTo(cfg.shutdownTimeout + readHeaderTimeout),
	})
	if err != nil {
		return fmt.Errorf("create the manager: %w", err)
	}
	clientset, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		return fmt.Errorf("create the clientset: %w", err)
	}
	host := &folderapply.Host{
		Authorizer: &folderapply.KubeAuthorizer{Client: clientset, Audience: cfg.audience},
		Concurrent: cfg.concurrent,
	}
	runs, err := folderapply.NewMetrics(metrics.Registry)
	if err != nil {
		return fmt.Errorf("register the metrics: %w", err)
	}
	if err := (&folderapply.Reconciler{
		Client: mgr.GetClient(), REST: restCfg, Scheme: scheme, Mapper: mgr.GetRESTMapper(), Host: host,
		Concurrency: cfg.concurrentSSA, OverrideManagers: cfg.overrideManagers, Metrics: runs,
	}).SetupWithManager(mgr); err != nil {
		return fmt.Errorf("set up the FolderApplier reconciler: %w", err)
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		return err
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		return err
	}
	srv, err := newServer(cfg, host)
	if err != nil {
		return err
	}
	if err := mgr.Add(srv); err != nil {
		return err
	}
	return mgr.Start(ctx)
}

// server serves the protocol until its context ends, then waits for a running apply, up to the
// shutdown timeout, before it returns: a request in progress is a run that finishes and is recorded.
type server struct {
	cfg     config
	http    *http.Server
	watcher *certwatcher.CertWatcher
}

var _ manager.Runnable = (*server)(nil)

func newServer(cfg config, handler http.Handler) (*server, error) {
	s := &server{cfg: cfg, http: &http.Server{
		Addr: cfg.bindAddress, Handler: handler, ReadHeaderTimeout: readHeaderTimeout,
	}}
	if cfg.certDir == "" {
		return s, nil
	}
	watcher, err := certwatcher.New(filepath.Join(cfg.certDir, cfg.certName), filepath.Join(cfg.certDir, cfg.keyName))
	if err != nil {
		return nil, fmt.Errorf("read the serving certificate: %w", err)
	}
	s.watcher = watcher
	s.http.TLSConfig = &tls.Config{GetCertificate: watcher.GetCertificate, MinVersion: tls.VersionTLS12}
	return s, nil
}

// Start serves until ctx ends.
func (s *server) Start(ctx context.Context) error {
	log := ctrl.Log.WithName("folder-apply").WithName("server")
	if s.watcher != nil {
		go func() {
			if err := s.watcher.Start(ctx); err != nil {
				log.Error(err, "the certificate watcher stopped")
			}
		}()
	}
	errs := make(chan error, 1)
	go func() {
		var err error
		if s.watcher != nil {
			err = s.http.ListenAndServeTLS("", "")
		} else {
			log.Info("serving plain HTTP: no --cert-dir")
			err = s.http.ListenAndServe()
		}
		if !errors.Is(err, http.ErrServerClosed) {
			errs <- err
		}
		close(errs)
	}()
	log.Info("serving the FolderApplier protocol", "address", s.cfg.bindAddress)
	select {
	case err, ok := <-errs:
		if ok {
			return err
		}
		return nil
	case <-ctx.Done():
	}
	stop, cancel := context.WithTimeout(context.Background(), s.cfg.shutdownTimeout)
	defer cancel()
	log.Info("stopping: waiting for a running apply", "timeout", s.cfg.shutdownTimeout.String())
	return s.http.Shutdown(stop)
}

func ptrTo[T any](v T) *T { return &v }
