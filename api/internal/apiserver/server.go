// Package apiserver exposes the console's REST API over Agent resources.
package apiserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	v1alpha1 "github.com/rcook/agent-runtime-api/api/v1alpha1"
	"github.com/rcook/agent-runtime-api/internal/policy"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

// Tekton resources created and read by the API. They are untyped because the
// control plane must keep working when Tekton is not installed.
var (
	pipelineRunGVR = schema.GroupVersionResource{Group: "tekton.dev", Version: "v1", Resource: "pipelineruns"}
	taskRunGVR     = schema.GroupVersionResource{Group: "tekton.dev", Version: "v1", Resource: "taskruns"}
)

const (
	// defaultWakeTimeout bounds how long a prompt waits for an offloaded
	// agent to scale back to a ready replica.
	defaultWakeTimeout = 60 * time.Second
	// defaultWakePollInterval is how often the wake path re-reads the Agent.
	defaultWakePollInterval = 500 * time.Millisecond
	// agentRequestTimeout bounds the prompt proxy once the agent is ready.
	agentRequestTimeout = 20 * time.Second
)

// promptGuard is a server-side admission flag for one Agent. A prompt sets the
// flag before waking and releases it after the proxy; lifecycle handlers hold
// the mutex only for their short update and return 409 while the flag is set.
// No lock is held across the wake wait or the outbound request.
type promptGuard struct {
	mu    sync.Mutex
	until time.Time
}

func (s *Server) promptGuard(namespace, name string) *promptGuard {
	value, _ := s.promptGuards.LoadOrStore(namespace+"/"+name, &promptGuard{})
	return value.(*promptGuard)
}

func (g *promptGuard) tryAcquire(ttl time.Duration) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if time.Now().Before(g.until) {
		return false
	}
	g.until = time.Now().Add(ttl)
	return true
}

func (g *promptGuard) release() {
	g.mu.Lock()
	g.until = time.Time{}
	g.mu.Unlock()
}

// beginLifecycle locks the guard for a lifecycle update and reports whether a
// prompt currently owns the Agent.
func (g *promptGuard) beginLifecycle() bool {
	g.mu.Lock()
	return time.Now().Before(g.until)
}

func (g *promptGuard) endLifecycle() { g.mu.Unlock() }

// errAgentWakeTimeout means the Agent stayed offloaded or unavailable for the
// whole wake window.
var errAgentWakeTimeout = errors.New("agent did not become ready in time")

// agentNotReadyError is a conflict the chat handler can return verbatim.
type agentNotReadyError struct {
	reason string
}

func (e *agentNotReadyError) Error() string { return e.reason }

// buildSucceeded reports whether a build-enabled Agent has passed its pipeline
// smoke test. Agents that do not build are always ready by this measure.
func buildSucceeded(agent *v1alpha1.Agent) bool {
	if agent.Spec.Build == nil || !agent.Spec.Build.Enabled {
		return true
	}
	status := agent.Status.BuildPhase
	if status == "" {
		status = agent.Annotations[v1alpha1.BuildStatusAnnotation]
	}
	return status == v1alpha1.BuildStatusSucceeded
}

// agentReadyForChat requires status to have observed the current spec. That
// keeps a stale available replica from the pre-offload revision out of the
// prompt path while the controller applies desiredState=Running.
func desiredRunning(agent *v1alpha1.Agent) bool {
	return agent.Spec.DesiredState == "" || agent.Spec.DesiredState == v1alpha1.DesiredStateRunning
}

func agentReadyForChat(agent *v1alpha1.Agent) bool {
	return desiredRunning(agent) &&
		agent.Status.Phase == v1alpha1.PhaseRunning &&
		agent.Status.AvailableReplicas > 0 &&
		agent.Status.ObservedGeneration == agent.Generation &&
		buildSucceeded(agent)
}

// Options configures the API server.
type Options struct {
	Client    client.Client
	Dynamic   dynamic.Interface
	Namespace string
	Logger    *slog.Logger
	// OpenShellAddr is the gateway address probed by the OpenShell page.
	OpenShellAddr string
	// Registry is the image registry the build pipeline pushes to. Builds are
	// refused when it is empty.
	Registry string
	// RegistryInsecure allows plaintext pushes for a local kind registry.
	RegistryInsecure bool
	// BuildNamespace runs PipelineRuns. It is separate from the project
	// namespace because Kaniko needs a root build pod and the project
	// namespace enforces the restricted Pod Security Standard.
	BuildNamespace string
	// ImageNamespace holds the console and catalog images. Per-user
	// namespaces are granted pull access to it when they are provisioned.
	ImageNamespace string
	// AuthDisabled serves the console as a single local user in Namespace.
	// It is for local development and tests, never for a shared deployment.
	AuthDisabled bool
	// SignOutPath is the OAuth proxy's sign-out endpoint. The kind oauth2-proxy
	// uses /oauth2/sign_out; the OpenShift oauth-proxy uses /oauth/sign_out.
	SignOutPath string
	// DevUser is the identity used when AuthDisabled is set.
	DevUser string
	// Org is the GitHub organization allowed to sign in. The OAuth proxy
	// enforces it at login; the API uses it when granting access.
	Org string
	// GitHubToken optionally verifies that an invited user is an org member.
	GitHubToken string
	// GitHubAPI overrides the GitHub API base URL for GitHub Enterprise.
	GitHubAPI string
	// WakeTimeout bounds how long a chat request waits for an offloaded Agent
	// to become ready. It defaults to 60 seconds.
	WakeTimeout time.Duration
	// WakePollInterval controls how often the wake path re-reads the Agent.
	// It defaults to 500 milliseconds.
	WakePollInterval time.Duration
}

// Server serves the REST API.
type Server struct {
	client           client.Client
	dynamic          dynamic.Interface
	namespace        string
	log              *slog.Logger
	mux              *http.ServeMux
	http             *http.Client
	openShellAddr    string
	registry         string
	registryInsecure bool
	buildNamespace   string
	imageNamespace   string
	authDisabled     bool
	signOutPath      string
	devUser          string
	org              string
	githubToken      string
	githubAPI        string
	wakeTimeout      time.Duration
	wakePollInterval time.Duration
	promptGuards     sync.Map
	provisioned      sync.Map
	provisionMu      sync.Mutex
	namespaceCache   sync.Map
}

// New builds the API server and its routes.
func New(opts Options) *Server {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	wakeTimeout := opts.WakeTimeout
	if wakeTimeout <= 0 {
		wakeTimeout = defaultWakeTimeout
	}
	wakePollInterval := opts.WakePollInterval
	if wakePollInterval <= 0 {
		wakePollInterval = defaultWakePollInterval
	}
	s := &Server{
		client:           opts.Client,
		dynamic:          opts.Dynamic,
		namespace:        opts.Namespace,
		log:              opts.Logger,
		mux:              http.NewServeMux(),
		http:             &http.Client{Timeout: agentRequestTimeout},
		openShellAddr:    opts.OpenShellAddr,
		registry:         strings.TrimSuffix(opts.Registry, "/"),
		registryInsecure: opts.RegistryInsecure,
		buildNamespace:   opts.BuildNamespace,
		imageNamespace:   opts.ImageNamespace,
		authDisabled:     opts.AuthDisabled,
		signOutPath:      firstNonEmpty(opts.SignOutPath, "/oauth2/sign_out"),
		devUser:          firstNonEmpty(opts.DevUser, "local"),
		org:              opts.Org,
		githubToken:      opts.GitHubToken,
		githubAPI:        firstNonEmpty(opts.GitHubAPI, "https://api.github.com"),
		wakeTimeout:      wakeTimeout,
		wakePollInterval: wakePollInterval,
	}
	if s.buildNamespace == "" {
		s.buildNamespace = "agent-builds"
	}
	if s.imageNamespace == "" {
		s.imageNamespace = "agent-runtime"
	}
	s.routes()
	return s
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /api/v1/healthz", s.handleHealth)
	s.mux.HandleFunc("GET /api/v1/me", s.handleMe)
	s.mux.HandleFunc("GET /api/v1/access", s.handleAccessList)
	s.mux.HandleFunc("POST /api/v1/access", s.handleAccessGrant)
	s.mux.HandleFunc("DELETE /api/v1/access/{username}", s.handleAccessRevoke)
	s.mux.HandleFunc("GET /api/v1/catalog", s.handleCatalog)
	s.mux.HandleFunc("GET /api/v1/catalog/{name}", s.handleCatalogEntry)
	s.mux.HandleFunc("GET /api/v1/policies", s.handlePolicies)
	s.mux.HandleFunc("GET /api/v1/policies/{name}", s.handlePolicy)
	s.mux.HandleFunc("GET /api/v1/openshell/gateway", s.handleGateway)
	s.mux.HandleFunc("GET /api/v1/agents", s.handleListAgents)
	s.mux.HandleFunc("POST /api/v1/agents", s.handleCreateAgent)
	s.mux.HandleFunc("GET /api/v1/agents/{name}", s.handleGetAgent)
	s.mux.HandleFunc("GET /api/v1/agents/{name}/build", s.handleBuild)
	s.mux.HandleFunc("DELETE /api/v1/agents/{name}", s.handleDeleteAgent)
	s.mux.HandleFunc("GET /api/v1/agents/{name}/manifest", s.handleManifest)
	s.mux.HandleFunc("POST /api/v1/agents/{name}/hibernate", s.handleHibernate)
	s.mux.HandleFunc("POST /api/v1/agents/{name}/resume", s.handleResume)
	s.mux.HandleFunc("POST /api/v1/agents/{name}/restart", s.handleRestart)
	s.mux.HandleFunc("POST /api/v1/agents/{name}/quarantine", s.handleQuarantine)
	s.mux.HandleFunc("POST /api/v1/agents/{name}/violations", s.handleQuarantine)
	s.mux.HandleFunc("POST /api/v1/agents/{name}/release", s.handleRelease)
	s.mux.HandleFunc("POST /api/v1/agents/{name}/chat", s.handleChat)
	s.mux.HandleFunc("GET /api/v1/activity", s.handleActivity)
}

// Handler returns the HTTP handler with request logging. The API is served
// same-origin behind the console's nginx proxy, so it deliberately emits no
// CORS headers: another origin must not be able to drive the console identity.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		if err := s.authenticate(r); err != nil {
			status := http.StatusUnauthorized
			if failure, ok := err.(authFailure); ok {
				status = failure.status
			}
			writeError(rec, status, err.Error())
			return
		}
		s.mux.ServeHTTP(rec, r)
		s.log.Info("request", "method", r.Method, "path", r.URL.Path, "status", rec.status, "duration", time.Since(start).String())
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status = code
	r.ResponseWriter.WriteHeader(code)
}

/* ------------------------------------------------------------- requests --- */

// createAgentRequest is the wizard payload from the console.
type createAgentRequest struct {
	Name        string `json:"name"`
	Template    string `json:"template"`
	Policy      string `json:"policy"`
	Model       string `json:"model"`
	Sandbox     string `json:"sandbox"`
	Isolation   string `json:"isolation"`
	Egress      string `json:"egress"`
	TTL         string `json:"ttl"`
	IdleOffload bool   `json:"idleOffload"`
	Build       bool   `json:"build"`
}

// agentView is the console's view of an Agent plus its workload.
type agentView struct {
	Name             string     `json:"name"`
	Namespace        string     `json:"namespace"`
	Model            string     `json:"model"`
	Sandbox          string     `json:"sandbox"`
	Isolation        string     `json:"isolation"`
	Egress           string     `json:"egress"`
	TTL              string     `json:"ttl"`
	Phase            string     `json:"phase"`
	Runtime          string     `json:"runtime"`
	Template         string     `json:"template"`
	TemplateName     string     `json:"templateName"`
	Policy           string     `json:"policy"`
	PolicyName       string     `json:"policyName"`
	PolicyRevision   int32      `json:"policyRevision"`
	QuarantineReason string     `json:"quarantineReason,omitempty"`
	QuarantineDetail string     `json:"quarantineDetail,omitempty"`
	QuarantinedAt    string     `json:"quarantinedAt,omitempty"`
	Description      string     `json:"description"`
	Image            string     `json:"image"`
	Examples         []string   `json:"examples,omitempty"`
	LastActive       string     `json:"lastActive"`
	IdlePolicy       string     `json:"idlePolicy"`
	Service          string     `json:"service"`
	Replicas         int32      `json:"availableReplicas"`
	Message          string     `json:"message,omitempty"`
	CreatedAt        string     `json:"createdAt"`
	Build            *buildView `json:"build,omitempty"`
}

// buildTaskView is one Tekton task in the build pipeline.
type buildTaskView struct {
	Name           string `json:"name"`
	Status         string `json:"status"`
	StartedAt      string `json:"startedAt,omitempty"`
	CompletionTime string `json:"completionTime,omitempty"`
}

// buildView is the console's view of the Tekton build and smoke test.
type buildView struct {
	PipelineRun string          `json:"pipelineRun,omitempty"`
	Status      string          `json:"status"`
	Message     string          `json:"message,omitempty"`
	Image       string          `json:"image,omitempty"`
	Digest      string          `json:"digest,omitempty"`
	StartedAt   string          `json:"startedAt,omitempty"`
	CompletedAt string          `json:"completedAt,omitempty"`
	Tasks       []buildTaskView `json:"tasks,omitempty"`
}

// policyView is one selectable sandbox policy with its usage count.
type policyView struct {
	Name        string   `json:"name"`
	DisplayName string   `json:"displayName"`
	Description string   `json:"description"`
	Revision    int32    `json:"revision"`
	Tags        []string `json:"tags,omitempty"`
	Document    string   `json:"document"`
	Egress      string   `json:"egress"`
	EgressPorts []int32  `json:"egressPorts,omitempty"`
	Hosts       []string `json:"hosts,omitempty"`
	Writable    []string `json:"writablePaths,omitempty"`
	RunAsUser   *int64   `json:"runAsUser,omitempty"`
	Agents      int      `json:"agents"`
	Valid       bool     `json:"valid"`
	Validation  string   `json:"validation,omitempty"`
}

// catalogView is one entry in the agent catalog with its usage count.
type catalogView struct {
	Name             string   `json:"name"`
	DisplayName      string   `json:"displayName"`
	Description      string   `json:"description"`
	Image            string   `json:"image"`
	Port             int32    `json:"port"`
	DefaultModel     string   `json:"defaultModel"`
	DefaultEgress    string   `json:"defaultEgress"`
	DefaultIsolation string   `json:"defaultIsolation"`
	DefaultTTL       string   `json:"defaultTTL"`
	Tags             []string `json:"tags,omitempty"`
	Examples         []string `json:"examples,omitempty"`
	Agents           int      `json:"agents"`
}

/* -------------------------------------------------------------- handlers --- */

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleCatalog(w http.ResponseWriter, r *http.Request) {
	var templates v1alpha1.AgentTemplateList
	if err := s.client.List(r.Context(), &templates); err != nil {
		s.fail(w, err)
		return
	}
	var agents v1alpha1.AgentList
	if err := s.client.List(r.Context(), &agents, client.InNamespace(namespaceFor(r.Context()))); err != nil {
		s.fail(w, err)
		return
	}
	usage := map[string]int{}
	for i := range agents.Items {
		usage[agents.Items[i].Spec.Template]++
	}

	views := make([]catalogView, 0, len(templates.Items))
	for i := range templates.Items {
		views = append(views, toCatalogView(&templates.Items[i], usage[templates.Items[i].Name]))
	}
	sort.Slice(views, func(i, j int) bool { return views[i].DisplayName < views[j].DisplayName })
	writeJSON(w, http.StatusOK, views)
}

func (s *Server) handleCatalogEntry(w http.ResponseWriter, r *http.Request) {
	tpl := &v1alpha1.AgentTemplate{}
	key := types.NamespacedName{Name: r.PathValue("name")}
	if err := s.client.Get(r.Context(), key, tpl); err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, toCatalogView(tpl, 0))
}

func toCatalogView(tpl *v1alpha1.AgentTemplate, agents int) catalogView {
	port := tpl.Spec.Port
	if port == 0 {
		port = 8080
	}
	return catalogView{
		Name:             tpl.Name,
		DisplayName:      tpl.Spec.DisplayName,
		Description:      tpl.Spec.Description,
		Image:            tpl.Spec.Image,
		Port:             port,
		DefaultModel:     tpl.Spec.DefaultModel,
		DefaultEgress:    tpl.Spec.DefaultEgress,
		DefaultIsolation: tpl.Spec.DefaultIsolation,
		DefaultTTL:       tpl.Spec.DefaultTTL,
		Tags:             tpl.Spec.Tags,
		Examples:         tpl.Spec.Examples,
		Agents:           agents,
	}
}

func (s *Server) handlePolicies(w http.ResponseWriter, r *http.Request) {
	var list v1alpha1.SandboxPolicyList
	if err := s.client.List(r.Context(), &list); err != nil {
		s.fail(w, err)
		return
	}
	var agents v1alpha1.AgentList
	if err := s.client.List(r.Context(), &agents, client.InNamespace(namespaceFor(r.Context()))); err != nil {
		s.fail(w, err)
		return
	}
	usage := map[string]int{}
	for i := range agents.Items {
		usage[agents.Items[i].Spec.Policy]++
	}

	views := make([]policyView, 0, len(list.Items))
	for i := range list.Items {
		views = append(views, toPolicyView(&list.Items[i], usage[list.Items[i].Name]))
	}
	sort.Slice(views, func(i, j int) bool { return views[i].DisplayName < views[j].DisplayName })
	writeJSON(w, http.StatusOK, views)
}

func (s *Server) handlePolicy(w http.ResponseWriter, r *http.Request) {
	var custom v1alpha1.SandboxPolicy
	key := types.NamespacedName{Name: r.PathValue("name")}
	if err := s.client.Get(r.Context(), key, &custom); err != nil {
		s.fail(w, err)
		return
	}
	var agents v1alpha1.AgentList
	if err := s.client.List(r.Context(), &agents, client.InNamespace(namespaceFor(r.Context()))); err != nil {
		s.fail(w, err)
		return
	}
	usage := 0
	for i := range agents.Items {
		if agents.Items[i].Spec.Policy == custom.Name {
			usage++
		}
	}
	writeJSON(w, http.StatusOK, toPolicyView(&custom, usage))
}

func toPolicyView(custom *v1alpha1.SandboxPolicy, agents int) policyView {
	view := policyView{
		Name:        custom.Name,
		DisplayName: custom.Spec.DisplayName,
		Description: custom.Spec.Description,
		Revision:    custom.Spec.Revision,
		Tags:        custom.Spec.Tags,
		Document:    custom.Spec.Document,
		Agents:      agents,
		Valid:       true,
	}
	if view.Revision == 0 {
		view.Revision = 1
	}
	compiled, err := policy.Compile(custom.Name, custom.Spec.Document, view.Revision)
	if err != nil {
		view.Valid = false
		view.Validation = err.Error()
		return view
	}
	view.Egress = compiled.EgressMode()
	view.EgressPorts = compiled.EgressPorts
	view.Hosts = compiled.Hosts
	view.Writable = compiled.WritablePaths
	view.RunAsUser = compiled.RunAsUser
	return view
}

// handleGateway reports whether the in-cluster OpenShell gateway answers. The
// console shows this next to the policy catalog so a deployed-but-unreachable
// gateway is visible instead of implied.
func (s *Server) handleGateway(w http.ResponseWriter, r *http.Request) {
	addr := s.openShellAddr
	if addr == "" {
		addr = "openshell.openshell.svc.cluster.local:8080"
	}
	reachable := false
	if conn, err := net.DialTimeout("tcp", addr, 2*time.Second); err == nil {
		reachable = true
		_ = conn.Close()
	}
	version := os.Getenv("OPENSHELL_VERSION")
	if version == "" {
		version = "v0.1.9"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"name":      "openshell",
		"namespace": "openshell",
		"address":   addr,
		"version":   version,
		"reachable": reachable,
		"tls":       false,
	})
}

func (s *Server) handleListAgents(w http.ResponseWriter, r *http.Request) {
	var list v1alpha1.AgentList
	if err := s.client.List(r.Context(), &list, client.InNamespace(namespaceFor(r.Context()))); err != nil {
		s.fail(w, err)
		return
	}
	templates, err := s.templatesByName(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	policies, err := s.policiesByName(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	views := make([]agentView, 0, len(list.Items))
	for i := range list.Items {
		views = append(views, s.toView(r.Context(), &list.Items[i], templates[list.Items[i].Spec.Template], policies[list.Items[i].Spec.Policy]))
	}
	sort.Slice(views, func(i, j int) bool { return views[i].Name < views[j].Name })
	writeJSON(w, http.StatusOK, views)
}

func (s *Server) handleGetAgent(w http.ResponseWriter, r *http.Request) {
	agent := s.get(w, r)
	if agent == nil {
		return
	}
	templates, err := s.templatesByName(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	policies, err := s.policiesByName(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.toView(r.Context(), agent, templates[agent.Spec.Template], policies[agent.Spec.Policy]))
}

// validModelName keeps request values in the small character set that the
// workload environment expects. The model is passed as an env value, not a
// shell fragment, but rejecting control characters and separators avoids
// surprising downstream providers.
func validModelName(name string) bool {
	if name == "" || len(name) > 128 {
		return false
	}
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') ||
			r == '.' || r == '_' || r == '-' || r == ':' || r == '/' {
			continue
		}
		return false
	}
	return true
}

// validateTTL accepts the duration grammar used by the console and refuses
// values that would keep a sandbox alive indefinitely or for more than a month.
func validateTTL(value string) error {
	d, err := time.ParseDuration(value)
	if err != nil {
		return fmt.Errorf("ttl must be a duration such as 4h")
	}
	if d <= 0 || d > 30*24*time.Hour {
		return fmt.Errorf("ttl must be greater than zero and at most 720h")
	}
	return nil
}

func approvedBaseImage(image string) bool {
	for _, prefix := range []string{
		"image-registry.openshift-image-registry.svc:5000/",
		"kind-registry.kube-system.svc.cluster.local:5000/",
		"quay.io/redhat-et/",
	} {
		if strings.HasPrefix(image, prefix) {
			return true
		}
	}
	return false
}

func (s *Server) handleCreateAgent(w http.ResponseWriter, r *http.Request) {
	var req createAgentRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		writeError(w, http.StatusBadRequest, "name is required")
		return
	}
	// The name also becomes the Service name and the pod label value, so it
	// must be a DNS label (no dots), not just any DNS subdomain.
	if errs := validation.IsDNS1123Label(req.Name); len(errs) > 0 {
		writeError(w, http.StatusBadRequest, "name is not a valid DNS label: "+strings.Join(errs, ", "))
		return
	}
	if len(req.Name) > 63 {
		writeError(w, http.StatusBadRequest, "name must be 63 characters or fewer")
		return
	}
	req.Template = strings.TrimSpace(req.Template)
	if req.Template == "" {
		writeError(w, http.StatusBadRequest, "template is required")
		return
	}

	// The catalog entry is the source of the image and the defaults. A request
	// may override the non-image defaults, never the image itself.
	tpl := &v1alpha1.AgentTemplate{}
	if err := s.client.Get(r.Context(), types.NamespacedName{Name: req.Template}, tpl); err != nil {
		if apierrors.IsNotFound(err) {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("catalog entry %q does not exist", req.Template))
			return
		}
		s.fail(w, err)
		return
	}
	if tpl.Spec.Image == "" {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("catalog entry %q has no image", req.Template))
		return
	}

	// Every agent is admitted under a policy. The policy is the source of
	// truth for egress; the request cannot widen it.
	req.Policy = strings.TrimSpace(req.Policy)
	if req.Policy == "" {
		writeError(w, http.StatusBadRequest, "policy is required")
		return
	}
	custom := &v1alpha1.SandboxPolicy{}
	if err := s.client.Get(r.Context(), types.NamespacedName{Name: req.Policy}, custom); err != nil {
		if apierrors.IsNotFound(err) {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("sandbox policy %q does not exist", req.Policy))
			return
		}
		s.fail(w, err)
		return
	}
	compiled, err := policy.Compile(custom.Name, custom.Spec.Document, custom.Spec.Revision)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	model := firstNonEmpty(req.Model, tpl.Spec.DefaultModel, "gpt-4o-mini")
	if !validModelName(model) {
		writeError(w, http.StatusBadRequest, "model name is not valid")
		return
	}
	isolation := strings.ToLower(firstNonEmpty(req.Isolation, tpl.Spec.DefaultIsolation, "namespace"))
	if isolation != "namespace" && isolation != "microvm" {
		writeError(w, http.StatusBadRequest, "isolation must be namespace or microvm")
		return
	}
	egress := compiled.EgressMode()
	ttl := firstNonEmpty(req.TTL, tpl.Spec.DefaultTTL, "4h")
	if err := validateTTL(ttl); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	runtimeName := "openshell"
	switch strings.ToLower(strings.TrimSpace(req.Sandbox)) {
	case "", "openshell":
	case "tidepool":
		runtimeName = "tidepool"
	default:
		writeError(w, http.StatusBadRequest, "sandbox must be openshell or tidepool")
		return
	}
	idle := "never"
	if req.IdleOffload {
		idle = "15m"
	}

	annotations := map[string]string{}
	var buildSpec *v1alpha1.AgentBuildSpec
	outputImage := ""
	if req.Build {
		if !approvedBaseImage(tpl.Spec.Image) {
			writeError(w, http.StatusBadRequest, "catalog image is not on an approved registry for builds")
			return
		}
		if s.registry == "" {
			writeError(w, http.StatusBadRequest, "build requested but AGENT_REGISTRY is not configured")
			return
		}
		outputImage = fmt.Sprintf("%s/%s:build-%d", s.registry, req.Name, time.Now().Unix())
		buildSpec = &v1alpha1.AgentBuildSpec{
			Enabled:     true,
			BaseImage:   tpl.Spec.Image,
			OutputImage: outputImage,
		}
		annotations[v1alpha1.BuildStatusAnnotation] = v1alpha1.BuildStatusBuilding
		annotations[v1alpha1.PipelineRunAnnotation] = v1alpha1.PipelineRunNameForBuild(
			namespaceFor(r.Context()), req.Name, fmt.Sprintf("%d", time.Now().UnixNano()))
	}

	agent := &v1alpha1.Agent{
		ObjectMeta: metav1.ObjectMeta{
			Name:        req.Name,
			Namespace:   namespaceFor(r.Context()),
			Annotations: annotations,
			Labels: map[string]string{
				"app.kubernetes.io/part-of":    "agent-runtime",
				"app.kubernetes.io/managed-by": "agent-runtime",
				"agents.openshell.io/template": tpl.Name,
				"agents.openshell.io/policy":   custom.Name,
			},
		},
		Spec: v1alpha1.AgentSpec{
			Model:            v1alpha1.ModelSpec{Provider: "openai-compatible", Name: model},
			DesiredState:     v1alpha1.DesiredStateRunning,
			IdleOffloadAfter: idle,
			Sandbox: v1alpha1.SandboxSpec{
				Runtime:   runtimeName,
				Isolation: isolation,
				Egress:    egress,
				TTL:       ttl,
			},
			Template: tpl.Name,
			Policy:   custom.Name,
			Build:    buildSpec,
		},
	}
	if !s.authDisabled {
		agent.Annotations[v1alpha1.CreatedByAnnotation] = sessionFrom(r.Context()).User
	}
	if buildSpec != nil {
		// The PipelineRun lives in another namespace and cannot have an owner
		// reference to the Agent. The finalizer makes direct `kubectl delete`
		// paths clean up the run too.
		agent.Finalizers = []string{v1alpha1.BuildCleanupFinalizer}
	}
	if err := s.client.Create(r.Context(), agent); err != nil {
		s.fail(w, err)
		return
	}
	if buildSpec != nil {
		if err := s.startBuild(r.Context(), agent, agent.Annotations[v1alpha1.PipelineRunAnnotation]); err != nil {
			// Do not leave a half-created agent behind when the pipeline could
			// not be started: the user can retry the create. If deletion itself
			// fails, clear the finalizer and record the failure so the Agent
			// cannot sit in Building forever without a PipelineRun.
			if delErr := s.client.Delete(r.Context(), agent); delErr != nil && !apierrors.IsNotFound(delErr) {
				s.log.Error("unable to delete failed agent", "agent", agent.Name, "error", delErr)
				agent.Finalizers = nil
				agent.Annotations[v1alpha1.BuildStatusAnnotation] = v1alpha1.BuildStatusFailed
				agent.Annotations[v1alpha1.BuildMessageAnnotation] = "unable to start the build pipeline"
				if updateErr := s.client.Update(r.Context(), agent); updateErr != nil {
					s.log.Error("unable to mark failed agent", "agent", agent.Name, "error", updateErr)
				}
			}
			s.log.Error("unable to start build", "agent", agent.Name, "error", err)
			writeError(w, http.StatusInternalServerError, "unable to start the build pipeline; check the API logs")
			return
		}
	}
	writeJSON(w, http.StatusCreated, s.toView(r.Context(), agent, tpl, custom))
}

func (s *Server) handleDeleteAgent(w http.ResponseWriter, r *http.Request) {
	agent := s.get(w, r)
	if agent == nil {
		return
	}
	guard := s.promptGuard(agent.Namespace, agent.Name)
	if guard.beginLifecycle() {
		guard.endLifecycle()
		writeError(w, http.StatusConflict, "a prompt is in progress; retry")
		return
	}
	defer guard.endLifecycle()
	if s.dynamic != nil && s.buildNamespace != "" {
		// The PipelineRun cannot be owned across namespaces, so remove every
		// run whose labels identify this Agent. The annotation is user-writable
		// and is not trusted as the only source.
		s.deleteBuildRuns(r.Context(), agent)
	}
	policy := metav1.DeletePropagationBackground
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		current := &v1alpha1.Agent{}
		if err := s.client.Get(r.Context(), types.NamespacedName{Namespace: agent.Namespace, Name: agent.Name}, current); err != nil {
			return err
		}
		rv := current.ResourceVersion
		return s.client.Delete(r.Context(), current, &client.DeleteOptions{
			PropagationPolicy: &policy,
			Preconditions:     &metav1.Preconditions{ResourceVersion: &rv},
		})
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleManifest(w http.ResponseWriter, r *http.Request) {
	agent := s.get(w, r)
	if agent == nil {
		return
	}
	copy := agent.DeepCopy()
	copy.ManagedFields = nil
	copy.TypeMeta = metav1.TypeMeta{APIVersion: v1alpha1.GroupVersion.String(), Kind: v1alpha1.AgentKind}
	out, err := yaml.Marshal(copy)
	if err != nil {
		s.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/yaml")
	w.Write(out)
}

func (s *Server) handleHibernate(w http.ResponseWriter, r *http.Request) {
	s.setDesiredState(w, r, v1alpha1.DesiredStateOffloaded)
}

func (s *Server) handleResume(w http.ResponseWriter, r *http.Request) {
	s.setDesiredState(w, r, v1alpha1.DesiredStateRunning)
}

func (s *Server) handleRestart(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	agent := &v1alpha1.Agent{}
	key := types.NamespacedName{Namespace: namespaceFor(r.Context()), Name: name}
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := s.client.Get(r.Context(), key, agent); err != nil {
			return err
		}
		if agent.Annotations == nil {
			agent.Annotations = map[string]string{}
		}
		agent.Annotations[v1alpha1.RestartedAtAnnotation] = time.Now().UTC().Format(time.RFC3339Nano)
		return s.client.Update(r.Context(), agent)
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.agentView(r.Context(), agent))
}

// handleQuarantine is the enforcement entry point. The console uses it for a
// manual quarantine; a runtime supervisor reports a denied request through the
// same endpoint. The controller does the actual containment: it scales the
// Deployment to zero and replaces the NetworkPolicy with deny-all.
func (s *Server) handleQuarantine(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Reason string `json:"reason"`
		Detail string `json:"detail"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req)
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if req.Reason == "" {
		req.Reason = "Policy violation reported by the runtime"
	}

	name := r.PathValue("name")
	namespace := namespaceFor(r.Context())
	guard := s.promptGuard(namespace, name)
	if guard.beginLifecycle() {
		guard.endLifecycle()
		writeError(w, http.StatusConflict, "a prompt is in progress; retry")
		return
	}
	defer guard.endLifecycle()
	agent := &v1alpha1.Agent{}
	key := types.NamespacedName{Namespace: namespace, Name: name}
	now := time.Now().UTC().Format(time.RFC3339)
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := s.client.Get(r.Context(), key, agent); err != nil {
			return err
		}
		agent.Spec.DesiredState = v1alpha1.DesiredStateQuarantined
		if agent.Annotations == nil {
			agent.Annotations = map[string]string{}
		}
		agent.Annotations[v1alpha1.QuarantineReasonAnnotation] = req.Reason
		agent.Annotations[v1alpha1.QuarantinedAtAnnotation] = now
		if req.Detail != "" {
			agent.Annotations[v1alpha1.QuarantineDetailAnnotation] = req.Detail
		}
		return s.client.Update(r.Context(), agent)
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.agentView(r.Context(), agent))
}

// handleRelease clears a quarantine and restores the workload. The policy and
// image are unchanged, so the agent resumes under the same revision.
func (s *Server) handleRelease(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	namespace := namespaceFor(r.Context())
	guard := s.promptGuard(namespace, name)
	if guard.beginLifecycle() {
		guard.endLifecycle()
		writeError(w, http.StatusConflict, "a prompt is in progress; retry")
		return
	}
	defer guard.endLifecycle()
	agent := &v1alpha1.Agent{}
	key := types.NamespacedName{Namespace: namespace, Name: name}
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := s.client.Get(r.Context(), key, agent); err != nil {
			return err
		}
		agent.Spec.DesiredState = v1alpha1.DesiredStateRunning
		delete(agent.Annotations, v1alpha1.QuarantineReasonAnnotation)
		delete(agent.Annotations, v1alpha1.QuarantineDetailAnnotation)
		delete(agent.Annotations, v1alpha1.QuarantinedAtAnnotation)
		return s.client.Update(r.Context(), agent)
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.agentView(r.Context(), agent))
}

// handleActivity maps Kubernetes Events in the agent namespace to feed items.
func (s *Server) handleActivity(w http.ResponseWriter, r *http.Request) {
	var agents v1alpha1.AgentList
	if err := s.client.List(r.Context(), &agents, client.InNamespace(namespaceFor(r.Context()))); err != nil {
		s.fail(w, err)
		return
	}
	names := make([]string, 0, len(agents.Items))
	for i := range agents.Items {
		names = append(names, agents.Items[i].Name)
	}

	var events corev1.EventList
	if err := s.client.List(r.Context(), &events, client.InNamespace(namespaceFor(r.Context()))); err != nil {
		s.fail(w, err)
		return
	}
	type item struct {
		Kind   string    `json:"kind"`
		Reason string    `json:"reason"`
		Type   string    `json:"type"`
		Text   string    `json:"text"`
		Agent  string    `json:"agent,omitempty"`
		When   string    `json:"when"`
		Time   string    `json:"time"`
		ts     time.Time `json:"-"`
	}
	items := make([]item, 0, len(events.Items))
	for i := range events.Items {
		e := &events.Items[i]
		ts := e.LastTimestamp.Time
		if ts.IsZero() {
			ts = e.EventTime.Time
		}
		if ts.IsZero() {
			ts = e.CreationTimestamp.Time
		}
		// Attribute the event to the owning Agent. Pods, ReplicaSets and
		// Deployments all carry the agent name as a prefix.
		owner := ""
		for _, name := range names {
			if e.InvolvedObject.Name == name || strings.HasPrefix(e.InvolvedObject.Name, name+"-") {
				owner = name
				break
			}
		}
		// Everything a workload emits belongs to the agent lifecycle; other
		// resources (future policy objects) are separated for the feed filter.
		kind := "policy"
		switch e.InvolvedObject.Kind {
		case "Agent", "Deployment", "ReplicaSet", "Pod", "Service", "NetworkPolicy":
			kind = "agent"
		}
		items = append(items, item{
			Kind:   kind,
			Reason: e.Reason,
			Type:   e.Type,
			Text:   e.Message,
			Agent:  owner,
			When:   relativeTime(ts),
			Time:   ts.Local().Format("15:04"),
			ts:     ts,
		})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ts.After(items[j].ts) })
	if len(items) > 50 {
		items = items[:50]
	}
	writeJSON(w, http.StatusOK, items)
}

/* --------------------------------------------------------------- helpers --- */

func (s *Server) setDesiredState(w http.ResponseWriter, r *http.Request, state v1alpha1.DesiredState) {
	name := r.PathValue("name")
	namespace := namespaceFor(r.Context())
	guard := s.promptGuard(namespace, name)
	if guard.beginLifecycle() {
		guard.endLifecycle()
		writeError(w, http.StatusConflict, "a prompt is in progress; retry")
		return
	}
	defer guard.endLifecycle()
	agent := &v1alpha1.Agent{}
	key := types.NamespacedName{Namespace: namespace, Name: name}
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := s.client.Get(r.Context(), key, agent); err != nil {
			return err
		}
		agent.Spec.DesiredState = state
		return s.client.Update(r.Context(), agent)
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.agentView(r.Context(), agent))
}

// agentView renders one agent, tolerating a missing template or policy.
func (s *Server) agentView(ctx context.Context, agent *v1alpha1.Agent) agentView {
	templates, terr := s.templatesByName(ctx)
	if terr != nil {
		s.log.Error("list catalog entries", "error", terr)
	}
	policies, perr := s.policiesByName(ctx)
	if perr != nil {
		s.log.Error("list sandbox policies", "error", perr)
	}
	return s.toView(ctx, agent, templates[agent.Spec.Template], policies[agent.Spec.Policy])
}

func (s *Server) get(w http.ResponseWriter, r *http.Request) *v1alpha1.Agent {
	agent := &v1alpha1.Agent{}
	key := types.NamespacedName{Namespace: namespaceFor(r.Context()), Name: r.PathValue("name")}
	if err := s.client.Get(r.Context(), key, agent); err != nil {
		s.fail(w, err)
		return nil
	}
	return agent
}

func (s *Server) toView(ctx context.Context, agent *v1alpha1.Agent, tpl *v1alpha1.AgentTemplate, custom *v1alpha1.SandboxPolicy) agentView {
	phase := string(agent.Status.Phase)
	if phase == "" {
		phase = string(v1alpha1.PhasePending)
	}
	runtime := "running"
	switch v1alpha1.AgentPhase(phase) {
	case v1alpha1.PhaseOffloaded:
		runtime = "hibernated"
	case v1alpha1.PhaseQuarantined:
		runtime = "quarantined"
	case v1alpha1.PhaseStarting, v1alpha1.PhasePending, v1alpha1.PhaseBuilding, v1alpha1.PhaseProvisioning:
		runtime = "starting"
	case v1alpha1.PhaseError:
		runtime = "suspended"
	}

	sandbox := "OpenShell"
	if agent.Spec.Sandbox.Runtime == "tidepool" {
		sandbox = "Tidepool"
	}
	idle := "Never offload"
	if agent.Spec.IdleOffloadAfter != "" && agent.Spec.IdleOffloadAfter != "never" {
		idle = "Offload after " + agent.Spec.IdleOffloadAfter + " idle"
	}
	lastActive := "never"
	if agent.Status.LastActiveTime != nil {
		lastActive = relativeTime(agent.Status.LastActiveTime.Time)
	}

	view := agentView{
		Name:             agent.Name,
		Namespace:        agent.Namespace,
		Model:            agent.Spec.Model.Name,
		Sandbox:          sandbox,
		Isolation:        agent.Spec.Sandbox.Isolation,
		Egress:           agent.Spec.Sandbox.Egress,
		TTL:              agent.Spec.Sandbox.TTL,
		Phase:            phase,
		Runtime:          runtime,
		Template:         agent.Spec.Template,
		Policy:           agent.Spec.Policy,
		PolicyRevision:   agent.Status.PolicyRevision,
		QuarantineReason: agent.Status.QuarantineReason,
		QuarantineDetail: agent.Status.QuarantineDetail,
		Image:            firstNonEmpty(agent.Status.Image, agent.Spec.Image),
		LastActive:       lastActive,
		IdlePolicy:       idle,
		Service:          agent.Name,
		Replicas:         agent.Status.AvailableReplicas,
		Message:          agent.Status.Message,
		CreatedAt:        agent.CreationTimestamp.UTC().Format(time.RFC3339),
	}
	if agent.Status.QuarantinedAt != nil {
		view.QuarantinedAt = agent.Status.QuarantinedAt.UTC().Format(time.RFC3339)
	}
	if custom != nil {
		view.PolicyName = custom.Spec.DisplayName
		if view.PolicyRevision == 0 {
			view.PolicyRevision = custom.Spec.Revision
		}
		// The policy is the source of truth for egress; agents patched or
		// created before the policy existed may carry a stale sandbox value.
		if compiled, err := policy.Compile(custom.Name, custom.Spec.Document, custom.Spec.Revision); err == nil {
			view.Egress = compiled.EgressMode()
		}
	}
	if view.PolicyRevision == 0 {
		view.PolicyRevision = 1
	}
	if tpl != nil {
		view.TemplateName = tpl.Spec.DisplayName
		view.Description = tpl.Spec.Description
		view.Examples = tpl.Spec.Examples
		if view.Image == "" {
			view.Image = tpl.Spec.Image
		}
	}
	view.Build = s.buildViewFor(ctx, agent)
	return view
}

// pipelineRunFor prefers the name recorded by the pipeline. Older builds used a
// different naming scheme, so the annotation is authoritative when present.
func pipelineRunFor(agent *v1alpha1.Agent) string {
	if name := agent.Annotations[v1alpha1.PipelineRunAnnotation]; name != "" {
		return name
	}
	return v1alpha1.PipelineRunName(agent.Namespace, agent.Name)
}

// resolvePipelineRun returns a PipelineRun only when its labels identify this
// Agent. The annotation is user-writable, so a tenant must not be able to point
// the API at another tenant's run in the shared build namespace.
func (s *Server) resolvePipelineRun(ctx context.Context, agent *v1alpha1.Agent) (string, *unstructured.Unstructured) {
	computed := v1alpha1.PipelineRunName(agent.Namespace, agent.Name)
	if s.dynamic == nil {
		return pipelineRunFor(agent), nil
	}
	candidates := make([]string, 0, 2)
	if annotated := agent.Annotations[v1alpha1.PipelineRunAnnotation]; annotated != "" && annotated != computed {
		candidates = append(candidates, annotated)
	}
	candidates = append(candidates, computed)
	for _, name := range candidates {
		run, err := s.dynamic.Resource(pipelineRunGVR).Namespace(s.buildNamespace).
			Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			continue
		}
		if v1alpha1.PipelineRunMatches(run.GetLabels(), agent.Namespace, agent.Name) {
			return name, run
		}
	}
	selector := fmt.Sprintf("%s=%s,%s=%s", v1alpha1.AgentLabel, agent.Name, v1alpha1.ProjectLabel, agent.Namespace)
	runs, err := s.dynamic.Resource(pipelineRunGVR).Namespace(s.buildNamespace).
		List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err == nil {
		var newest *unstructured.Unstructured
		for i := range runs.Items {
			run := &runs.Items[i]
			if !v1alpha1.PipelineRunMatches(run.GetLabels(), agent.Namespace, agent.Name) {
				continue
			}
			if newest == nil || run.GetCreationTimestamp().After(newest.GetCreationTimestamp().Time) {
				newest = run
			}
		}
		if newest != nil {
			return newest.GetName(), newest
		}
	}
	return computed, nil
}

// deleteBuildRuns removes every build run for an Agent. A failed retry leaves
// its own PipelineRun and TaskRuns behind, so deleting only the newest run
// would leak the rest.
func (s *Server) deleteBuildRuns(ctx context.Context, agent *v1alpha1.Agent) {
	if s.dynamic == nil {
		return
	}
	selector := fmt.Sprintf("%s=%s,%s=%s", v1alpha1.AgentLabel, agent.Name, v1alpha1.ProjectLabel, agent.Namespace)
	runs, err := s.dynamic.Resource(pipelineRunGVR).Namespace(s.buildNamespace).
		List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		s.log.Warn("unable to list agent builds", "agent", agent.Name, "error", err)
		return
	}
	for i := range runs.Items {
		run := &runs.Items[i]
		if !v1alpha1.PipelineRunMatches(run.GetLabels(), agent.Namespace, agent.Name) {
			continue
		}
		if err := s.dynamic.Resource(pipelineRunGVR).Namespace(s.buildNamespace).
			Delete(ctx, run.GetName(), metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			s.log.Warn("unable to delete agent build", "agent", agent.Name, "pipelineRun", run.GetName(), "error", err)
		}
	}
}

// startBuild creates the PipelineRun that builds, rolls out and smoke-tests
// the per-agent image. The PipelineRun cannot be owned across namespaces, so a
// finalizer on the Agent removes it when an operator deletes the Agent directly.
func (s *Server) startBuild(ctx context.Context, agent *v1alpha1.Agent, runName string) error {
	if s.dynamic == nil {
		return fmt.Errorf("Tekton client is not configured")
	}
	if s.registry == "" {
		return fmt.Errorf("AGENT_REGISTRY is not configured")
	}
	if agent.Spec.Build == nil {
		return fmt.Errorf("agent has no build spec")
	}
	if runName == "" {
		runName = v1alpha1.PipelineRunNameForBuild(agent.Namespace, agent.Name, fmt.Sprintf("%d", time.Now().UnixNano()))
	}
	insecure := "false"
	if s.registryInsecure {
		insecure = "true"
	}
	pullInsecure := "false"
	if s.registryInsecure {
		baseHost := strings.SplitN(agent.Spec.Build.BaseImage, "/", 2)[0]
		registryHost := strings.SplitN(s.registry, "/", 2)[0]
		if baseHost == registryHost || baseHost == "kind-registry.kube-system.svc.cluster.local:5000" {
			pullInsecure = "true"
		}
	}
	params := []interface{}{
		map[string]interface{}{"name": "agent", "value": agent.Name},
		map[string]interface{}{"name": "namespace", "value": agent.Namespace},
		map[string]interface{}{"name": "base-image", "value": agent.Spec.Build.BaseImage},
		map[string]interface{}{"name": "output-image", "value": agent.Spec.Build.OutputImage},
		map[string]interface{}{"name": "build-id", "value": fmt.Sprintf("%d", time.Now().Unix())},
		map[string]interface{}{"name": "build-run", "value": runName},
		map[string]interface{}{"name": "insecure-registry", "value": insecure},
		map[string]interface{}{"name": "pull-insecure", "value": pullInsecure},
	}
	run := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "tekton.dev/v1",
		"kind":       "PipelineRun",
		"metadata": map[string]interface{}{
			"name":      runName,
			"namespace": s.buildNamespace,
			"labels": map[string]interface{}{
				v1alpha1.AgentLabel:         agent.Name,
				v1alpha1.ProjectLabel:       agent.Namespace,
				"app.kubernetes.io/part-of": "agent-runtime",
			},
		},
		"spec": map[string]interface{}{
			"pipelineRef": map[string]interface{}{"name": "agent-build"},
			"taskRunTemplate": map[string]interface{}{
				"serviceAccountName": "agent-builder",
			},
			"params": params,
			"workspaces": []interface{}{
				map[string]interface{}{
					"name": "shared",
					"volumeClaimTemplate": map[string]interface{}{
						"spec": map[string]interface{}{
							"accessModes": []interface{}{"ReadWriteOnce"},
							"resources": map[string]interface{}{
								"requests": map[string]interface{}{"storage": "1Gi"},
							},
						},
					},
				},
				map[string]interface{}{"name": "dockerconfig", "emptyDir": map[string]interface{}{}},
			},
			"timeouts": map[string]interface{}{"pipeline": "15m"},
		},
	}}
	_, err := s.dynamic.Resource(pipelineRunGVR).Namespace(s.buildNamespace).Create(ctx, run, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("create PipelineRun: %w", err)
	}
	return nil
}

// buildViewFor projects the PipelineRun and its TaskRuns into the console view.
func (s *Server) buildViewFor(ctx context.Context, agent *v1alpha1.Agent) *buildView {
	if agent.Spec.Build == nil || !agent.Spec.Build.Enabled {
		return nil
	}
	status := agent.Annotations[v1alpha1.BuildStatusAnnotation]
	if status == "" {
		status = v1alpha1.BuildStatusBuilding
	}
	view := &buildView{
		PipelineRun: pipelineRunFor(agent),
		Status:      status,
		Message:     agent.Annotations[v1alpha1.BuildMessageAnnotation],
		Image:       firstNonEmpty(agent.Spec.Image, agent.Spec.Build.OutputImage),
		Digest:      agent.Annotations[v1alpha1.BuildDigestAnnotation],
	}
	if s.dynamic == nil {
		return view
	}
	name, run := s.resolvePipelineRun(ctx, agent)
	view.PipelineRun = name
	if run == nil {
		return view
	}
	if t, ok, _ := unstructured.NestedString(run.Object, "status", "startTime"); ok {
		view.StartedAt = t
	}
	if t, ok, _ := unstructured.NestedString(run.Object, "status", "completionTime"); ok {
		view.CompletedAt = t
	}
	if conds, ok, _ := unstructured.NestedSlice(run.Object, "status", "conditions"); ok {
		for _, raw := range conds {
			cond, _ := raw.(map[string]interface{})
			if cond == nil || cond["type"] != "Succeeded" {
				continue
			}
			switch cond["status"] {
			case "True":
				view.Status = v1alpha1.BuildStatusSucceeded
			case "False":
				view.Status = v1alpha1.BuildStatusFailed
				if msg, ok := cond["message"].(string); ok && msg != "" {
					view.Message = msg
				}
			}
		}
	}

	taskRuns, err := s.dynamic.Resource(taskRunGVR).Namespace(s.buildNamespace).
		List(ctx, metav1.ListOptions{LabelSelector: "tekton.dev/pipelineRun=" + view.PipelineRun})
	if err == nil {
		tasks := make([]buildTaskView, 0, len(taskRuns.Items))
		for i := range taskRuns.Items {
			item := &taskRuns.Items[i]
			name := item.GetLabels()["tekton.dev/pipelineTask"]
			if name == "" {
				name = item.GetName()
			}
			task := buildTaskView{Name: name, Status: "Pending"}
			if t, ok, _ := unstructured.NestedString(item.Object, "status", "startTime"); ok {
				task.StartedAt = t
			}
			if t, ok, _ := unstructured.NestedString(item.Object, "status", "completionTime"); ok {
				task.CompletionTime = t
			}
			if conds, ok, _ := unstructured.NestedSlice(item.Object, "status", "conditions"); ok {
				for _, raw := range conds {
					cond, _ := raw.(map[string]interface{})
					if cond == nil || cond["type"] != "Succeeded" {
						continue
					}
					if cond["status"] == "True" {
						task.Status = "Succeeded"
					} else if cond["status"] == "False" {
						task.Status = "Failed"
					} else {
						task.Status = "Running"
					}
				}
			}
			tasks = append(tasks, task)
		}
		sort.SliceStable(tasks, func(i, j int) bool {
			return taskOrder(tasks[i].Name) < taskOrder(tasks[j].Name)
		})
		view.Tasks = tasks
	}
	return view
}

// taskOrder keeps the pipeline steps in their declared order in the console.
func taskOrder(name string) int {
	switch name {
	case "generate":
		return 0
	case "build":
		return 1
	case "promote":
		return 2
	case "smoke":
		return 3
	case "finalize":
		return 4
	}
	return 9
}

func (s *Server) handleBuild(w http.ResponseWriter, r *http.Request) {
	agent := s.get(w, r)
	if agent == nil {
		return
	}
	view := s.buildViewFor(r.Context(), agent)
	if view == nil {
		writeError(w, http.StatusNotFound, "agent has no build")
		return
	}
	writeJSON(w, http.StatusOK, view)
}

// templatesByName indexes the catalog for a single request.
func (s *Server) templatesByName(ctx context.Context) (map[string]*v1alpha1.AgentTemplate, error) {
	var list v1alpha1.AgentTemplateList
	if err := s.client.List(ctx, &list); err != nil {
		return nil, err
	}
	out := make(map[string]*v1alpha1.AgentTemplate, len(list.Items))
	for i := range list.Items {
		out[list.Items[i].Name] = &list.Items[i]
	}
	return out, nil
}

// policiesByName indexes the sandbox policies for a single request.
func (s *Server) policiesByName(ctx context.Context) (map[string]*v1alpha1.SandboxPolicy, error) {
	var list v1alpha1.SandboxPolicyList
	if err := s.client.List(ctx, &list); err != nil {
		return nil, err
	}
	out := make(map[string]*v1alpha1.SandboxPolicy, len(list.Items))
	for i := range list.Items {
		out[list.Items[i].Name] = &list.Items[i]
	}
	return out, nil
}

// wakeWindow returns the configured wake budget.
func (s *Server) wakeWindow() time.Duration {
	timeout := s.wakeTimeout
	if timeout <= 0 {
		timeout = defaultWakeTimeout
	}
	return timeout
}

// ensureAgentAwake records the Running intent and waits for readiness. It is a
// convenience for callers that do not need to release a lease between the two
// phases.
func (s *Server) ensureAgentAwake(ctx context.Context, key types.NamespacedName, agent *v1alpha1.Agent) (*v1alpha1.Agent, error) {
	deadline := time.Now().Add(s.wakeWindow())
	awake, err := s.wakeAgent(ctx, key, agent)
	if err != nil {
		return awake, err
	}
	return s.waitAgentAwake(ctx, deadline, key)
}

// wakeAgent turns an offloaded Agent back into a running one. The controller
// owns the scale-up; this only records the intent. The patch is a
// compare-and-swap on resourceVersion so a concurrent quarantine or offload is
// re-read instead of being overwritten.
func (s *Server) wakeAgent(ctx context.Context, key types.NamespacedName, agent *v1alpha1.Agent) (*v1alpha1.Agent, error) {
	if agent.Spec.DesiredState != v1alpha1.DesiredStateOffloaded &&
		agent.Status.Phase != v1alpha1.PhaseOffloaded {
		if !agentReadyForChat(agent) {
			return agent, &agentNotReadyError{reason: "agent is not ready yet; retry"}
		}
		return agent, nil
	}

	initialGeneration := agent.Generation
	var updated v1alpha1.Agent
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		if err := s.client.Get(ctx, key, &updated); err != nil {
			return err
		}
		if updated.Generation != initialGeneration {
			return &agentNotReadyError{reason: "agent lifecycle changed; retry"}
		}
		if updated.Spec.DesiredState == v1alpha1.DesiredStateQuarantined ||
			updated.Status.Phase == v1alpha1.PhaseQuarantined {
			return &agentNotReadyError{reason: "agent is quarantined; release it before sending prompts"}
		}
		patch := []byte(fmt.Sprintf(
			`[{"op":"test","path":"/metadata/resourceVersion","value":%q},`+
				`{"op":"add","path":"/spec/desiredState","value":%q}]`,
			updated.ResourceVersion, v1alpha1.DesiredStateRunning))
		return s.client.Patch(ctx, &updated, client.RawPatch(types.JSONPatchType, patch))
	})
	if err != nil {
		return nil, err
	}
	if err := s.client.Get(ctx, key, &updated); err != nil {
		return nil, err
	}
	return &updated, nil
}

// waitAgentAwake polls until the Agent is ready or the wake deadline expires.
// A failed wake leaves the Running intent in place: the prompt was explicit
// activation, and the controller may still finish the rollout.
func (s *Server) waitAgentAwake(ctx context.Context, deadline time.Time, key types.NamespacedName) (*v1alpha1.Agent, error) {
	poll := s.wakePollInterval
	if poll <= 0 {
		poll = defaultWakePollInterval
	}
	for {
		var latest v1alpha1.Agent
		if err := s.client.Get(ctx, key, &latest); err != nil {
			return nil, err
		}
		if latest.Spec.DesiredState == v1alpha1.DesiredStateQuarantined ||
			latest.Status.Phase == v1alpha1.PhaseQuarantined {
			return &latest, &agentNotReadyError{reason: "agent is quarantined; release it before sending prompts"}
		}
		if !desiredRunning(&latest) {
			return &latest, &agentNotReadyError{reason: "agent lifecycle changed; retry"}
		}
		if latest.Spec.Build != nil && latest.Spec.Build.Enabled {
			if latest.Status.BuildPhase == v1alpha1.BuildStatusFailed ||
				latest.Annotations[v1alpha1.BuildStatusAnnotation] == v1alpha1.BuildStatusFailed {
				return &latest, &agentNotReadyError{reason: "agent build failed; check the pipeline before sending prompts"}
			}
		}
		if agentReadyForChat(&latest) {
			return &latest, nil
		}
		if time.Now().After(deadline) {
			return &latest, errAgentWakeTimeout
		}
		wait := poll
		if remaining := time.Until(deadline); remaining < wait {
			wait = remaining
		}
		if wait <= 0 {
			return &latest, errAgentWakeTimeout
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return &latest, ctx.Err()
		case <-timer.C:
		}
	}
}

// handleChat proxies a prompt to the agent's Service. This is what makes the
// playground real: the browser talks to the API, the API talks to the pod.
// An offloaded Agent is woken by the request itself: chat is traffic, and the
// proposal treats traffic-triggered restoration as the way to avoid paying for
// idle replicas. The request waits for Ready before it is proxied.
func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	agent := s.get(w, r)
	if agent == nil {
		return
	}
	if agent.Spec.DesiredState == v1alpha1.DesiredStateQuarantined || agent.Status.Phase == v1alpha1.PhaseQuarantined {
		writeError(w, http.StatusConflict, "agent is quarantined; release it before sending prompts")
		return
	}
	offloaded := agent.Spec.DesiredState == v1alpha1.DesiredStateOffloaded ||
		agent.Status.Phase == v1alpha1.PhaseOffloaded
	if !offloaded && (agent.Status.Phase == v1alpha1.PhaseBuilding || agent.Status.Phase == v1alpha1.PhaseProvisioning) {
		writeError(w, http.StatusConflict, "agent image is still building; wait for the pipeline smoke test")
		return
	}
	if agent.Spec.Build != nil && agent.Spec.Build.Enabled &&
		(agent.Status.BuildPhase == v1alpha1.BuildStatusFailed ||
			agent.Annotations[v1alpha1.BuildStatusAnnotation] == v1alpha1.BuildStatusFailed) {
		writeError(w, http.StatusConflict, "agent build failed; check the pipeline before sending prompts")
		return
	}
	if !offloaded && !buildSucceeded(agent) {
		writeError(w, http.StatusConflict, "agent image is still building; wait for the pipeline smoke test")
		return
	}
	if !offloaded && !agentReadyForChat(agent) {
		writeError(w, http.StatusConflict, "agent is not ready yet; wait for it to start")
		return
	}

	key := types.NamespacedName{Namespace: agent.Namespace, Name: agent.Name}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid body: "+err.Error())
		return
	}
	if len(bytes.TrimSpace(body)) == 0 {
		body = []byte(`{}`)
	}
	var chat struct {
		Prompt string `json:"prompt"`
	}
	if err := json.Unmarshal(body, &chat); err != nil {
		writeError(w, http.StatusBadRequest, "invalid chat request")
		return
	}
	if len([]rune(chat.Prompt)) > 16000 {
		writeError(w, http.StatusRequestEntityTooLarge, "prompt is too long")
		return
	}

	// Admit the prompt before the wake so lifecycle mutations return 409 for
	// the whole wake-and-proxy window. The guard is server-side and does not
	// hold a mutex across the wait or the outbound request.
	guard := s.promptGuard(agent.Namespace, agent.Name)
	if !guard.tryAcquire(s.wakeWindow() + agentRequestTimeout + 30*time.Second) {
		writeError(w, http.StatusConflict, "a prompt is already in progress; retry")
		return
	}
	defer guard.release()

	if offloaded {
		timeout := s.wakeTimeout
		if timeout <= 0 {
			timeout = defaultWakeTimeout
		}
		wakeDeadline := time.Now().Add(timeout)
		wakeCtx, cancel := context.WithDeadline(r.Context(), wakeDeadline)
		agent, err = s.wakeAgent(wakeCtx, key, agent)
		if err == nil {
			agent, err = s.waitAgentAwake(wakeCtx, wakeDeadline, key)
		}
		cancel()
		if err != nil {
			var notReady *agentNotReadyError
			switch {
			case errors.As(err, &notReady):
				writeError(w, http.StatusConflict, notReady.reason)
			case errors.Is(err, errAgentWakeTimeout), errors.Is(err, context.DeadlineExceeded):
				writeError(w, http.StatusGatewayTimeout, "agent did not become ready in time; try again")
			case errors.Is(err, context.Canceled):
				if r.Context().Err() != nil {
					return
				}
				writeError(w, http.StatusGatewayTimeout, "agent did not become ready in time; try again")
			case apierrors.IsNotFound(err):
				writeError(w, http.StatusNotFound, "agent not found")
			case apierrors.IsConflict(err):
				writeError(w, http.StatusConflict, "agent lifecycle changed; retry")
			default:
				s.fail(w, err)
			}
			return
		}
		if !agentReadyForChat(agent) {
			writeError(w, http.StatusConflict, "agent is not ready yet; retry")
			return
		}
	}

	// Re-read after the upload (and wake) so a concurrent offload/quarantine
	// cannot send work to an Agent that is no longer ready.
	var current v1alpha1.Agent
	if err := s.client.Get(r.Context(), key, &current); err != nil {
		if apierrors.IsNotFound(err) {
			writeError(w, http.StatusNotFound, "agent not found")
			return
		}
		s.fail(w, err)
		return
	}
	if !desiredRunning(&current) || !agentReadyForChat(&current) {
		writeError(w, http.StatusConflict, "agent is not ready yet; retry")
		return
	}
	agent = &current

	// The wake is bounded by WakeTimeout; the prompt gets its full request
	// window after Ready. The console proxy and Route allow both phases.
	url := fmt.Sprintf("http://%s.%s.svc.cluster.local:%d/v1/chat", agent.Name, agent.Namespace, 8080)
	ctx, cancel := context.WithTimeout(r.Context(), agentRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		s.fail(w, err)
		return
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.http.Do(req)
	if err != nil {
		s.log.Warn("agent request failed", "agent", agent.Name, "error", err)
		writeError(w, http.StatusBadGateway, "agent is not reachable")
		return
	}
	defer resp.Body.Close()

	payload, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		s.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(payload)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func (s *Server) fail(w http.ResponseWriter, err error) {
	switch {
	case apierrors.IsNotFound(err):
		writeError(w, http.StatusNotFound, "not found")
	case apierrors.IsAlreadyExists(err):
		writeError(w, http.StatusConflict, "already exists")
	case apierrors.IsInvalid(err):
		writeError(w, http.StatusBadRequest, err.Error())
	case apierrors.IsConflict(err):
		writeError(w, http.StatusConflict, "conflict; retry")
	default:
		var notReady *agentNotReadyError
		if errors.As(err, &notReady) {
			writeError(w, http.StatusConflict, notReady.reason)
			return
		}
		s.log.Error("request failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal error")
	}
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func relativeTime(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
}
