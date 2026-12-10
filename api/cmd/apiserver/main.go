// Command apiserver serves the console REST API over Agent resources.
package main

import (
	"log/slog"
	"net/http"
	"os"
	"time"

	v1alpha1 "github.com/rcook/agent-runtime-api/api/v1alpha1"
	"github.com/rcook/agent-runtime-api/internal/apiserver"

	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/dynamic"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	scheme := runtime.NewScheme()
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(v1alpha1.AddToScheme(scheme))

	cfg, err := ctrl.GetConfig()
	if err != nil {
		logger.Error("unable to load Kubernetes config", "error", err)
		os.Exit(1)
	}
	kube, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		logger.Error("unable to build Kubernetes client", "error", err)
		os.Exit(1)
	}
	dyn, err := dynamic.NewForConfig(cfg)
	if err != nil {
		logger.Error("unable to build dynamic client", "error", err)
		os.Exit(1)
	}

	namespace := env("AGENT_NAMESPACE", "ideabot")
	srv := apiserver.New(apiserver.Options{
		Client:           kube,
		Dynamic:          dyn,
		Namespace:        namespace,
		Logger:           logger,
		OpenShellAddr:    env("OPENSHELL_ADDR", "openshell.openshell.svc.cluster.local:8080"),
		Registry:         env("AGENT_REGISTRY", ""),
		RegistryInsecure: env("AGENT_REGISTRY_INSECURE", "false") == "true",
		BuildNamespace:   env("AGENT_BUILD_NAMESPACE", "agent-builds"),
		ImageNamespace:   env("AGENT_IMAGE_NAMESPACE", "agent-runtime"),
		AuthDisabled:     env("AGENT_AUTH_DISABLED", "false") == "true",
		SignOutPath:      env("OAUTH_SIGN_OUT_PATH", "/oauth2/sign_out"),
		DevUser:          env("AGENT_DEV_USER", "local"),
		Org:              env("GITHUB_ORG", ""),
		GitHubToken:      env("GITHUB_TOKEN", ""),
		GitHubAPI:        env("GITHUB_API_URL", ""),
	})

	addr := ":" + env("PORT", "8080")
	httpServer := &http.Server{
		Addr:              addr,
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	logger.Info("api server listening", "addr", addr, "namespace", namespace)
	if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		logger.Error("api server failed", "error", err)
		os.Exit(1)
	}
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
