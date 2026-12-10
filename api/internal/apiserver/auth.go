package apiserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ownerAnnotation marks the GitHub user that owns a per-user namespace.
const ownerAnnotation = "agents.openshell.io/owner"

// namespaceSuffix is appended to the GitHub login.
const namespaceSuffix = "-agents"

// provisionTTL bounds how long a successful provisioning result is trusted.
// A namespace or binding deleted out of band is repaired within this window.
const provisionTTL = 30 * time.Second

// githubLogin matches a GitHub username: alphanumeric characters and single
// hyphens, not starting or ending with a hyphen (max 39 characters).
var githubLogin = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,37}[A-Za-z0-9])?$`)

type session struct {
	User         string
	Namespace    string
	OwnNamespace string
	AuthDisabled bool
}

type namespaceCacheEntry struct {
	namespaces []string
	at         time.Time
}

type sessionKey struct{}

// authFailure carries the HTTP status for a rejected request.
type authFailure struct {
	status  int
	message string
}

func (e authFailure) Error() string { return e.message }

func sessionFrom(ctx context.Context) session {
	value, _ := ctx.Value(sessionKey{}).(session)
	return value
}

// namespaceFor returns the project namespace of the authenticated user. Every
// agent-scoped handler goes through it; no handler trusts a namespace supplied
// by the browser.
func namespaceFor(ctx context.Context) string {
	return sessionFrom(ctx).Namespace
}

// authenticate resolves the identity passed by the OAuth proxy and provisions
// the user's namespace on first sight. It rewrites the request context.
func (s *Server) authenticate(r *http.Request) error {
	if r.URL.Path == "/api/v1/healthz" {
		return nil
	}
	if s.authDisabled {
		*r = *r.WithContext(context.WithValue(r.Context(), sessionKey{}, session{
			User:         s.devUser,
			Namespace:    s.namespace,
			OwnNamespace: s.namespace,
			AuthDisabled: true,
		}))
		return nil
	}
	user := strings.TrimSpace(r.Header.Get("X-Forwarded-User"))
	if user == "" {
		user = strings.TrimSpace(r.Header.Get("X-Auth-Request-User"))
	}
	if user == "" {
		return authFailure{status: http.StatusUnauthorized, message: "authentication required"}
	}
	// GitHub logins are case-insensitive, but Kubernetes RBAC subjects are not.
	// Preserve the proxy's exact spelling for the User subject and only
	// lowercase the derived namespace/binding names.
	if !githubLogin.MatchString(user) {
		return authFailure{status: http.StatusUnauthorized, message: "invalid GitHub username"}
	}
	own := strings.ToLower(user) + namespaceSuffix
	if err := s.ensureNamespace(r.Context(), own, user); err != nil {
		s.log.Error("provision user namespace", "user", user, "namespace", own, "error", err)
		return authFailure{status: http.StatusInternalServerError, message: "unable to provision the user namespace"}
	}
	accessible := s.accessibleNamespaces(r.Context(), user, own)
	active := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Agent-Namespace")))
	if active == "" {
		active = own
	}
	if !contains(accessible, active) {
		return authFailure{status: http.StatusForbidden, message: fmt.Sprintf("namespace %q is not accessible", active)}
	}
	*r = *r.WithContext(context.WithValue(r.Context(), sessionKey{}, session{
		User:         user,
		Namespace:    active,
		OwnNamespace: own,
	}))
	return nil
}

// ensureNamespace creates the user's namespace and the bindings that let the
// API, the build pipeline and the user itself work in it. It is idempotent and
// cached for the lifetime of the process.
func (s *Server) ensureNamespace(ctx context.Context, namespace, user string) error {
	cacheKey := strings.ToLower(user)
	if at, ok := s.provisioned.Load(cacheKey); ok {
		if created, ok := at.(time.Time); ok && time.Since(created) < provisionTTL {
			return nil
		}
	}
	s.provisionMu.Lock()
	defer s.provisionMu.Unlock()
	if at, ok := s.provisioned.Load(cacheKey); ok {
		if created, ok := at.(time.Time); ok && time.Since(created) < provisionTTL {
			return nil
		}
	}

	labels := map[string]string{
		"app.kubernetes.io/part-of":          "agent-runtime",
		"app.kubernetes.io/managed-by":       "agent-runtime",
		ownerAnnotation:                      user,
		"pod-security.kubernetes.io/enforce": "restricted",
		"pod-security.kubernetes.io/audit":   "restricted",
		"pod-security.kubernetes.io/warn":    "restricted",
	}
	var ns corev1.Namespace
	err := s.client.Get(ctx, types.NamespacedName{Name: namespace}, &ns)
	switch {
	case apierrors.IsNotFound(err):
		ns = corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name:        namespace,
				Labels:      labels,
				Annotations: map[string]string{ownerAnnotation: user},
			},
		}
		if err := s.client.Create(ctx, &ns); err != nil {
			if !apierrors.IsAlreadyExists(err) {
				return err
			}
			// A concurrent request won the create race. Re-read and validate
			// its namespace instead of failing the login.
			if err := s.client.Get(ctx, types.NamespacedName{Name: namespace}, &ns); err != nil {
				return err
			}
		}
	case err != nil:
		return err
	}
	// The API has no permission to modify existing namespaces. Refuse an
	// out-of-band namespace rather than repairing security labels with a
	// cluster-wide update credential. A namespace this request just created
	// carries the same labels and passes this check.
	owner := ns.Annotations[ownerAnnotation]
	if owner == "" {
		return fmt.Errorf("namespace %q already exists without an owner annotation; refusing to claim it", namespace)
	}
	if !strings.EqualFold(owner, user) {
		return fmt.Errorf("namespace %q belongs to another user", namespace)
	}
	for key, value := range labels {
		if ns.Labels[key] != value {
			return fmt.Errorf("namespace %q exists but is not managed by agent-runtime", namespace)
		}
	}

	bindings := []struct {
		name        string
		clusterRole string
		subject     rbacv1.Subject
	}{
		{
			name:        "agent-runtime-apiserver",
			clusterRole: "agent-runtime-apiserver-namespace",
			subject: rbacv1.Subject{
				Kind:      "ServiceAccount",
				Name:      "agent-runtime-apiserver",
				Namespace: "agent-runtime",
			},
		},
		{
			name:        "agent-runtime-builder",
			clusterRole: "agent-runtime-builder",
			subject: rbacv1.Subject{
				Kind:      "ServiceAccount",
				Name:      "agent-builder",
				Namespace: "agent-builds",
			},
		},
		{
			name:        "agent-runtime-owner",
			clusterRole: "agent-runtime-user",
			subject:     userSubject(user),
		},
	}
	for _, binding := range bindings {
		if err := s.ensureRoleBinding(ctx, namespace, binding.name, binding.clusterRole, binding.subject); err != nil {
			return err
		}
	}
	// Agent pods in the user namespace pull the catalog and built images from
	// the control namespace. The service account group is created by the
	// service account admission controller.
	if s.imageNamespace != "" {
		if err := s.ensureImagePullerBinding(ctx, namespace); err != nil {
			return err
		}
	}
	s.provisioned.Store(cacheKey, time.Now())
	return nil
}

func imagePullerBindingName(namespace string) string {
	return "agent-runtime-image-puller-" + strings.ToLower(namespace)
}

// ensureImagePullerBinding grants the tenant namespace's service accounts pull
// access to the shared image namespace. Unlike the access bindings, this one is
// never retargeted: an existing binding for the namespace must already name the
// expected service-account group, otherwise creation fails closed.
func (s *Server) ensureImagePullerBinding(ctx context.Context, namespace string) error {
	name := imagePullerBindingName(namespace)
	subject := rbacv1.Subject{
		APIGroup: rbacv1.GroupName,
		Kind:     "Group",
		Name:     "system:serviceaccounts:" + namespace,
	}
	var existing rbacv1.RoleBinding
	err := s.client.Get(ctx, types.NamespacedName{Namespace: s.imageNamespace, Name: name}, &existing)
	if apierrors.IsNotFound(err) {
		return s.ensureRoleBinding(ctx, s.imageNamespace, name, "system:image-puller", subject)
	}
	if err != nil {
		return err
	}
	if existing.Labels["app.kubernetes.io/part-of"] != "agent-runtime" ||
		existing.RoleRef.Name != "system:image-puller" ||
		len(existing.Subjects) != 1 || existing.Subjects[0] != subject {
		return fmt.Errorf("refusing to retarget image-puller RoleBinding %s/%s", s.imageNamespace, name)
	}
	return nil
}

func userSubject(user string) rbacv1.Subject {
	return rbacv1.Subject{
		APIGroup: rbacv1.GroupName,
		Kind:     "User",
		Name:     user,
	}
}

func (s *Server) ensureRoleBinding(ctx context.Context, namespace, name, clusterRole string, subject rbacv1.Subject) error {
	desiredRef := rbacv1.RoleRef{
		APIGroup: rbacv1.GroupName,
		Kind:     "ClusterRole",
		Name:     clusterRole,
	}
	var existing rbacv1.RoleBinding
	err := s.client.Get(ctx, types.NamespacedName{Namespace: namespace, Name: name}, &existing)
	if err == nil {
		if existing.Labels["app.kubernetes.io/part-of"] != "agent-runtime" {
			return fmt.Errorf("refusing to modify unmanaged RoleBinding %s/%s", namespace, name)
		}
		if existing.RoleRef != desiredRef || len(existing.Subjects) != 1 || existing.Subjects[0] != subject {
			return fmt.Errorf("refusing to retarget RoleBinding %s/%s", namespace, name)
		}
		return nil
	}
	if !apierrors.IsNotFound(err) {
		return err
	}
	binding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
			Labels: map[string]string{
				"app.kubernetes.io/part-of": "agent-runtime",
			},
		},
		RoleRef:  desiredRef,
		Subjects: []rbacv1.Subject{subject},
	}
	return s.client.Create(ctx, binding)
}

func accessBindingName(user string) string {
	return "agent-access-" + strings.ToLower(user)
}

/* ------------------------------------------------------------------ views --- */

type sessionView struct {
	User         string   `json:"user"`
	Namespace    string   `json:"namespace"`
	OwnNamespace string   `json:"ownNamespace"`
	Namespaces   []string `json:"namespaces"`
	Org          string   `json:"org,omitempty"`
	Owner        bool     `json:"owner"`
	AuthDisabled bool     `json:"authDisabled"`
	SignOutPath  string   `json:"signOutPath"`
}

type accessView struct {
	Namespace string   `json:"namespace"`
	Owner     string   `json:"owner"`
	Users     []string `json:"users"`
}

type accessRequest struct {
	Username string `json:"username"`
}

func (s *Server) handleMe(w http.ResponseWriter, r *http.Request) {
	current := sessionFrom(r.Context())
	owner := s.authDisabled || s.isOwner(r.Context(), current.Namespace, current.User)
	namespaces := []string{current.Namespace}
	if !current.AuthDisabled {
		namespaces = s.accessibleNamespaces(r.Context(), current.User, current.OwnNamespace)
	}
	writeJSON(w, http.StatusOK, sessionView{
		User:         current.User,
		Namespace:    current.Namespace,
		OwnNamespace: current.OwnNamespace,
		Namespaces:   namespaces,
		Org:          s.org,
		Owner:        owner,
		AuthDisabled: current.AuthDisabled,
		SignOutPath:  s.signOutPath,
	})
}

func (s *Server) handleAccessList(w http.ResponseWriter, r *http.Request) {
	current := sessionFrom(r.Context())
	view, err := s.accessFor(r.Context(), current.Namespace)
	if err != nil {
		s.fail(w, err)
		return
	}
	// Invited users may see the owner but not the full invitation list.
	if !s.authDisabled && !s.isOwner(r.Context(), current.Namespace, current.User) {
		view.Users = nil
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleAccessGrant(w http.ResponseWriter, r *http.Request) {
	current := sessionFrom(r.Context())
	if !s.authDisabled && !s.isOwner(r.Context(), current.Namespace, current.User) {
		writeError(w, http.StatusForbidden, "only the namespace owner can grant access")
		return
	}
	var req accessRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid JSON body: "+err.Error())
		return
	}
	target := strings.TrimSpace(req.Username)
	if !githubLogin.MatchString(target) {
		writeError(w, http.StatusBadRequest, "enter a valid GitHub username")
		return
	}
	if strings.EqualFold(target, current.User) {
		writeError(w, http.StatusBadRequest, "you already own this namespace")
		return
	}
	// Resolve the canonical GitHub spelling when a server token is available;
	// Kubernetes RBAC subjects are case-sensitive even though GitHub logins are
	// not. Without a token, use the operator's spelling and document the caveat.
	canonical, found, err := s.resolveGitHubLogin(r.Context(), target)
	if err != nil {
		s.fail(w, err)
		return
	}
	if !found {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("GitHub user %q was not found", target))
		return
	}
	target = canonical
	member, err := s.orgMember(r.Context(), target)
	if err != nil {
		s.fail(w, err)
		return
	}
	if !member {
		writeError(w, http.StatusForbidden, fmt.Sprintf("%s is not a member of the %s organization", target, s.org))
		return
	}
	if err := s.ensureRoleBinding(r.Context(), current.Namespace, accessBindingName(target), "agent-runtime-user", userSubject(target)); err != nil {
		s.fail(w, err)
		return
	}
	// The invitee should see the namespace on their next request.
	s.namespaceCache.Delete(strings.ToLower(target))
	view, err := s.accessFor(r.Context(), current.Namespace)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleAccessRevoke(w http.ResponseWriter, r *http.Request) {
	current := sessionFrom(r.Context())
	if !s.authDisabled && !s.isOwner(r.Context(), current.Namespace, current.User) {
		writeError(w, http.StatusForbidden, "only the namespace owner can revoke access")
		return
	}
	target := strings.TrimSpace(r.PathValue("username"))
	if !githubLogin.MatchString(target) {
		writeError(w, http.StatusBadRequest, "enter a valid GitHub username")
		return
	}
	if strings.EqualFold(target, current.User) {
		writeError(w, http.StatusBadRequest, "the owner cannot be removed from their own namespace")
		return
	}
	binding := &rbacv1.RoleBinding{}
	key := types.NamespacedName{Namespace: current.Namespace, Name: accessBindingName(target)}
	if err := s.client.Get(r.Context(), key, binding); err != nil {
		if !apierrors.IsNotFound(err) {
			s.fail(w, err)
			return
		}
	} else {
		if binding.Labels["app.kubernetes.io/part-of"] != "agent-runtime" {
			writeError(w, http.StatusConflict, "refusing to delete an unmanaged RoleBinding")
			return
		}
		if err := s.client.Delete(r.Context(), binding); err != nil && !apierrors.IsNotFound(err) {
			s.fail(w, err)
			return
		}
	}
	s.namespaceCache.Delete(strings.ToLower(target))
	view, err := s.accessFor(r.Context(), current.Namespace)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) accessFor(ctx context.Context, namespace string) (accessView, error) {
	owner := s.namespaceOwner(ctx, namespace)
	var bindings rbacv1.RoleBindingList
	if err := s.client.List(ctx, &bindings, client.InNamespace(namespace), client.MatchingLabels{"app.kubernetes.io/part-of": "agent-runtime"}); err != nil {
		return accessView{}, err
	}
	users := []string{}
	if owner != "" {
		users = append(users, owner)
	}
	for i := range bindings.Items {
		if !strings.HasPrefix(bindings.Items[i].Name, "agent-access-") {
			continue
		}
		for _, subject := range bindings.Items[i].Subjects {
			if subject.Kind == "User" && subject.Name != "" && !strings.EqualFold(subject.Name, owner) {
				users = append(users, subject.Name)
			}
		}
	}
	sortStringsFold(users)
	return accessView{Namespace: namespace, Owner: owner, Users: users}, nil
}

func sortStringsFold(values []string) {
	for i := 1; i < len(values); i++ {
		for j := i; j > 0 && strings.ToLower(values[j]) < strings.ToLower(values[j-1]); j-- {
			values[j], values[j-1] = values[j-1], values[j]
		}
	}
}

func (s *Server) isOwner(ctx context.Context, namespace, user string) bool {
	owner := s.namespaceOwner(ctx, namespace)
	return owner != "" && strings.EqualFold(owner, user)
}

func (s *Server) namespaceOwner(ctx context.Context, namespace string) string {
	var ns corev1.Namespace
	if err := s.client.Get(ctx, types.NamespacedName{Name: namespace}, &ns); err != nil {
		return ""
	}
	return ns.Annotations[ownerAnnotation]
}

// accessibleNamespaces returns the user's own namespace plus every namespace
// where an access grant names them. RoleBindings are listed cluster-wide; the
// API already has that permission for access management.
func (s *Server) accessibleNamespaces(ctx context.Context, user, own string) []string {
	cacheKey := strings.ToLower(user)
	if cached, ok := s.namespaceCache.Load(cacheKey); ok {
		entry := cached.(namespaceCacheEntry)
		if time.Since(entry.at) < 5*time.Second {
			return entry.namespaces
		}
	}
	names := []string{own}
	var bindings rbacv1.RoleBindingList
	if err := s.client.List(ctx, &bindings, client.MatchingLabels{"app.kubernetes.io/part-of": "agent-runtime"}); err == nil {
		for i := range bindings.Items {
			binding := &bindings.Items[i]
			if !strings.HasPrefix(binding.Name, "agent-access-") {
				continue
			}
			for _, subject := range binding.Subjects {
				if subject.Kind != "User" || !strings.EqualFold(subject.Name, user) {
					continue
				}
				if !strings.EqualFold(binding.Name, accessBindingName(subject.Name)) {
					continue
				}
				var ns corev1.Namespace
				if err := s.client.Get(ctx, types.NamespacedName{Name: binding.Namespace}, &ns); err != nil {
					continue
				}
				if ns.Annotations[ownerAnnotation] == "" || ns.Labels["app.kubernetes.io/part-of"] != "agent-runtime" {
					continue
				}
				if !contains(names, binding.Namespace) {
					names = append(names, binding.Namespace)
				}
			}
		}
	}
	sortStringsFold(names)
	s.namespaceCache.Store(cacheKey, namespaceCacheEntry{namespaces: names, at: time.Now()})
	return names
}

func contains(values []string, value string) bool {
	for _, candidate := range values {
		if candidate == value {
			return true
		}
	}
	return false
}

// resolveGitHubLogin returns the canonical spelling of a login and whether the
// account exists. A server token is mandatory for access grants: without it we
// cannot prove that an invited login exists or belongs to the organization.
// githubURL joins the configured API base with a path, refusing to send the
// bearer token to a non-TLS endpoint (loopback HTTP is allowed for tests).
func (s *Server) githubURL(path string) (string, error) {
	base := strings.TrimSuffix(s.githubAPI, "/")
	u, err := url.Parse(base)
	if err != nil || u.Host == "" {
		return "", fmt.Errorf("invalid GitHub API URL %q", s.githubAPI)
	}
	if u.Scheme != "https" {
		host := u.Hostname()
		if u.Scheme != "http" || (host != "127.0.0.1" && host != "localhost") {
			return "", fmt.Errorf("GitHub API URL must use HTTPS")
		}
	}
	return base + path, nil
}

func (s *Server) resolveGitHubLogin(ctx context.Context, user string) (string, bool, error) {
	if s.githubToken == "" {
		return "", false, fmt.Errorf("GITHUB_TOKEN is required to verify invited users")
	}
	endpoint, err := s.githubURL("/users/" + url.PathEscape(user))
	if err != nil {
		return "", false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", false, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+s.githubToken)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := s.http.Do(req)
	if err != nil {
		return "", false, fmt.Errorf("look up GitHub user: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		var body struct {
			Login string `json:"login"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
			return "", false, fmt.Errorf("decode GitHub user: %w", err)
		}
		if body.Login == "" {
			return "", false, fmt.Errorf("GitHub user lookup returned an empty login")
		}
		return body.Login, true, nil
	case http.StatusNotFound:
		return "", false, nil
	default:
		return "", false, fmt.Errorf("GitHub user lookup returned %s", resp.Status)
	}
}

// orgMember checks the invited user against the GitHub organization. Login is
// already restricted to the organization by the OAuth proxy/provider, but an
// access grant must be verified server-side; do not silently accept it when
// the token or organization is missing.
func (s *Server) orgMember(ctx context.Context, user string) (bool, error) {
	if s.githubToken == "" {
		return false, fmt.Errorf("GITHUB_TOKEN is required to verify organization membership")
	}
	if s.org == "" {
		return false, fmt.Errorf("GITHUB_ORG is required to verify organization membership")
	}
	endpoint, err := s.githubURL("/orgs/" + url.PathEscape(s.org) + "/members/" + url.PathEscape(user))
	if err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+s.githubToken)
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := s.http.Do(req)
	if err != nil {
		return false, fmt.Errorf("check GitHub organization membership: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusNoContent:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	default:
		return false, fmt.Errorf("GitHub membership check returned %s", resp.Status)
	}
}
