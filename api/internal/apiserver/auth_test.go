package apiserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	v1alpha1 "github.com/rcook/agent-runtime-api/api/v1alpha1"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/fake"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestAuthenticatePreservesGitHubCasing(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = rbacv1.AddToScheme(scheme)
	kube := clientfake.NewClientBuilder().WithScheme(scheme).Build()
	s := New(Options{
		Client:         kube,
		AuthDisabled:   false,
		ImageNamespace: "agent-runtime",
		BuildNamespace: "agent-builds",
	})

	req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	req.Header.Set("X-Forwarded-User", "DefinitelyTyped")
	if err := s.authenticate(req); err != nil {
		t.Fatalf("authenticate: %v", err)
	}
	current := sessionFrom(req.Context())
	if current.User != "DefinitelyTyped" {
		t.Fatalf("user = %q, want exact proxy spelling", current.User)
	}
	if current.OwnNamespace != "definitelytyped-agents" {
		t.Fatalf("namespace = %q", current.OwnNamespace)
	}

	var ns corev1.Namespace
	if err := kube.Get(context.Background(), client.ObjectKey{Name: current.OwnNamespace}, &ns); err != nil {
		t.Fatalf("get namespace: %v", err)
	}
	if got := ns.Annotations[ownerAnnotation]; got != "DefinitelyTyped" {
		t.Fatalf("owner annotation = %q", got)
	}

	var owner rbacv1.RoleBinding
	if err := kube.Get(context.Background(), client.ObjectKey{Namespace: current.OwnNamespace, Name: "agent-runtime-owner"}, &owner); err != nil {
		t.Fatalf("get owner binding: %v", err)
	}
	if len(owner.Subjects) != 1 || owner.Subjects[0].Name != "DefinitelyTyped" {
		t.Fatalf("owner subjects = %#v", owner.Subjects)
	}

	var puller rbacv1.RoleBinding
	if err := kube.Get(context.Background(), client.ObjectKey{
		Namespace: "agent-runtime",
		Name:      imagePullerBindingName(current.OwnNamespace),
	}, &puller); err != nil {
		t.Fatalf("get image puller binding: %v", err)
	}
	if len(puller.Subjects) != 1 || puller.Subjects[0].Kind != "Group" ||
		puller.Subjects[0].Name != "system:serviceaccounts:"+current.OwnNamespace {
		t.Fatalf("image puller subjects = %#v", puller.Subjects)
	}
}

func TestEnsureRoleBindingRefusesRetarget(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = rbacv1.AddToScheme(scheme)
	existing := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "agent-access-bob",
			Namespace: "alice-agents",
			Labels:    map[string]string{"app.kubernetes.io/part-of": "agent-runtime"},
		},
		RoleRef: rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName,
			Kind:     "ClusterRole",
			Name:     "agent-runtime-user",
		},
		Subjects: []rbacv1.Subject{{APIGroup: rbacv1.GroupName, Kind: "User", Name: "wrong"}},
	}
	kube := clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(existing).Build()
	s := New(Options{Client: kube, ImageNamespace: "agent-runtime"})
	if err := s.ensureRoleBinding(context.Background(), "alice-agents", "agent-access-bob", "agent-runtime-user", userSubject("Bob")); err == nil {
		t.Fatal("ensureRoleBinding must refuse to retarget an existing binding")
	}
}

func TestResolveGitHubLoginUsesCanonicalSpelling(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/users/definitelytyped" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer token" {
			t.Errorf("authorization = %q", r.Header.Get("Authorization"))
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"login": "DefinitelyTyped"})
	}))
	defer server.Close()
	s := New(Options{Client: nil, GitHubToken: "token", GitHubAPI: server.URL})
	login, found, err := s.resolveGitHubLogin(context.Background(), "definitelytyped")
	if err != nil {
		t.Fatalf("resolveGitHubLogin: %v", err)
	}
	if !found || login != "DefinitelyTyped" {
		t.Fatalf("login = %q found=%v", login, found)
	}
}

func TestOrgMemberRequiresToken(t *testing.T) {
	s := New(Options{Client: nil, Org: "example"})
	if _, err := s.orgMember(context.Background(), "invitee"); err == nil {
		t.Fatal("orgMember must fail without GITHUB_TOKEN")
	}
	if _, _, err := s.resolveGitHubLogin(context.Background(), "invitee"); err == nil {
		t.Fatal("resolveGitHubLogin must fail without GITHUB_TOKEN")
	}
}

func TestEnsureRoleBindingRefusesUnmanaged(t *testing.T) {
	scheme := runtime.NewScheme()
	_ = rbacv1.AddToScheme(scheme)
	existing := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: "agent-access-bob", Namespace: "alice-agents"},
	}
	kube := clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(existing).Build()
	s := New(Options{Client: kube})
	if err := s.ensureRoleBinding(context.Background(), "alice-agents", "agent-access-bob", "agent-runtime-user", userSubject("Bob")); err == nil {
		t.Fatal("ensureRoleBinding must refuse an unmanaged RoleBinding")
	}
}

func TestResolvePipelineRunRejectsForgedAnnotation(t *testing.T) {
	victim := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "tekton.dev/v1",
		"kind":       "PipelineRun",
		"metadata": map[string]interface{}{
			"name":      "victim-run",
			"namespace": "agent-builds",
			"labels": map[string]interface{}{
				v1alpha1.AgentLabel:   "victim",
				v1alpha1.ProjectLabel: "bob-agents",
			},
		},
	}}
	dyn := fake.NewSimpleDynamicClient(runtime.NewScheme(), victim)
	s := New(Options{Dynamic: dyn, BuildNamespace: "agent-builds"})
	agent := &v1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{
		Name:      "demo",
		Namespace: "alice-agents",
		Annotations: map[string]string{
			v1alpha1.PipelineRunAnnotation: "victim-run",
		},
	}}
	name, run := s.resolvePipelineRun(context.Background(), agent)
	if run != nil {
		t.Fatalf("resolved another tenant's run: %s", run.GetName())
	}
	if name != v1alpha1.PipelineRunName("alice-agents", "demo") {
		t.Fatalf("name = %q", name)
	}
}

func TestResolvePipelineRunAcceptsMatchingLabels(t *testing.T) {
	name := v1alpha1.PipelineRunName("alice-agents", "demo")
	own := &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "tekton.dev/v1",
		"kind":       "PipelineRun",
		"metadata": map[string]interface{}{
			"name":      name,
			"namespace": "agent-builds",
			"labels": map[string]interface{}{
				v1alpha1.AgentLabel:   "demo",
				v1alpha1.ProjectLabel: "alice-agents",
			},
		},
	}}
	dyn := fake.NewSimpleDynamicClient(runtime.NewScheme(), own)
	s := New(Options{Dynamic: dyn, BuildNamespace: "agent-builds"})
	agent := &v1alpha1.Agent{ObjectMeta: metav1.ObjectMeta{
		Name:      "demo",
		Namespace: "alice-agents",
		Annotations: map[string]string{
			v1alpha1.PipelineRunAnnotation: name,
		},
	}}
	gotName, run := s.resolvePipelineRun(context.Background(), agent)
	if run == nil || gotName != name {
		t.Fatalf("matching run not found: name=%q run=%v", gotName, run)
	}
}
