// Command agentdemo is the runtime behind the "Text lab" catalog entry.
//
// It is deliberately small and dependency-free so the console can demonstrate
// an end-to-end prompt round trip without a model provider: the pod receives a
// prompt, transforms it deterministically, and reports which replica served it.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
)

type server struct {
	name        string
	namespace   string
	model       string
	template    string
	displayName string
	description string
	policy      string
	policyRev   string
	buildID     string
	started     time.Time
}

type chatRequest struct {
	Prompt string `json:"prompt"`
}

type chatResponse struct {
	Agent       string            `json:"agent"`
	Namespace   string            `json:"namespace"`
	Template    string            `json:"template"`
	DisplayName string            `json:"displayName"`
	Reply       string            `json:"reply"`
	Details     map[string]string `json:"details"`
}

func main() {
	s := &server{
		name:        env("AGENT_NAME", "text-lab"),
		namespace:   env("AGENT_NAMESPACE", "ideabot"),
		model:       env("AGENT_MODEL", "gpt-4o-mini"),
		template:    env("AGENT_TEMPLATE", "text-lab"),
		displayName: env("AGENT_DISPLAY_NAME", "Text lab"),
		description: env("AGENT_DESCRIPTION", "Reverses a prompt and reports deterministic statistics."),
		policy:      env("AGENT_POLICY", ""),
		policyRev:   env("AGENT_POLICY_REVISION", ""),
		buildID:     env("AGENT_BUILD_ID", ""),
		started:     time.Now(),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	mux.HandleFunc("GET /v1/info", s.info)
	mux.HandleFunc("POST /v1/chat", s.chat)

	addr := ":" + env("PORT", "8080")
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	log.Printf("agentdemo %s/%s listening on %s", s.namespace, s.name, addr)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Fatal(err)
	}
}

func (s *server) info(w http.ResponseWriter, _ *http.Request) {
	host, _ := os.Hostname()
	writeJSON(w, http.StatusOK, map[string]any{
		"agent":       s.name,
		"namespace":   s.namespace,
		"model":       s.model,
		"template":    s.template,
		"displayName": s.displayName,
		"description": s.description,
		"policy":      s.policy,
		"policyRev":   s.policyRev,
		"buildId":     s.buildID,
		"hostname":    host,
		"uptime":      time.Since(s.started).Round(time.Second).String(),
	})
}

func (s *server) chat(w http.ResponseWriter, r *http.Request) {
	var req chatRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		http.Error(w, "invalid JSON body", http.StatusBadRequest)
		return
	}
	prompt := strings.TrimSpace(req.Prompt)
	if prompt == "" {
		http.Error(w, "prompt is required", http.StatusBadRequest)
		return
	}

	reversed := reverse(prompt)
	sum := sha256.Sum256([]byte(prompt))
	digest := hex.EncodeToString(sum[:])[:12]
	host, _ := os.Hostname()
	words := len(strings.Fields(prompt))

	reply := fmt.Sprintf("“%s” backwards is “%s” — %d %s, %d %s, sha256 %s…",
		prompt, reversed, words, plural(words, "word", "words"),
		len([]rune(prompt)), plural(len([]rune(prompt)), "character", "characters"), digest)

	writeJSON(w, http.StatusOK, chatResponse{
		Agent:       s.name,
		Namespace:   s.namespace,
		Template:    s.template,
		DisplayName: s.displayName,
		Reply:       reply,
		Details: map[string]string{
			"reversed":   reversed,
			"sha256":     digest,
			"words":      fmt.Sprint(words),
			"characters": fmt.Sprint(len([]rune(prompt))),
			"hostname":   host,
			"uptime":     time.Since(s.started).Round(time.Second).String(),
			"policy":     s.policy,
			"policyRev":  s.policyRev,
			"buildId":    s.buildID,
		},
	})
}

func reverse(s string) string {
	runes := []rune(s)
	for i, j := 0, len(runes)-1; i < j; i, j = i+1, j-1 {
		runes[i], runes[j] = runes[j], runes[i]
	}
	return string(runes)
}

func plural(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func env(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
