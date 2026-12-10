// Command controller reconciles Agent resources into Kubernetes workloads.
package main

import (
	"log/slog"
	"os"

	v1alpha1 "github.com/rcook/agent-runtime-api/api/v1alpha1"
	"github.com/rcook/agent-runtime-api/internal/controller"

	"github.com/go-logr/logr"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/dynamic"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)
	ctrl.SetLogger(logr.FromSlogHandler(logger.Handler()))

	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(v1alpha1.AddToScheme(scheme))

	namespace := env("AGENT_NAMESPACE", "ideabot")
	cfg := ctrl.GetConfigOrDie()
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		logger.Error("unable to build dynamic client", "error", err)
		os.Exit(1)
	}

	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:                  scheme,
		Metrics:                 server.Options{BindAddress: "0"},
		Cache:                   cache.Options{},
		HealthProbeBindAddress:  ":8081",
		LeaderElection:          env("AGENT_LEADER_ELECTION", "true") == "true",
		LeaderElectionID:        "agent-runtime-controller.agents.openshell.io",
		LeaderElectionNamespace: env("POD_NAMESPACE", "agent-runtime"),
	})
	if err != nil {
		logger.Error("unable to start manager", "error", err)
		os.Exit(1)
	}

	reconciler := &controller.AgentReconciler{
		Client:         mgr.GetClient(),
		Scheme:         mgr.GetScheme(),
		Dynamic:        dyn,
		BuildNamespace: env("AGENT_BUILD_NAMESPACE", "agent-builds"),
		UseSCCUID:      env("AGENT_USE_SCC_UID", "false") == "true",
		Recorder:       mgr.GetEventRecorderFor("agent-runtime"),
	}
	if err := reconciler.SetupWithManager(mgr); err != nil {
		logger.Error("unable to create controller", "error", err)
		os.Exit(1)
	}
	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		logger.Error("unable to add health check", "error", err)
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		logger.Error("unable to add readiness check", "error", err)
		os.Exit(1)
	}

	logger.Info("starting controller", "namespace", namespace)
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		logger.Error("manager exited", "error", err)
		os.Exit(1)
	}
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
