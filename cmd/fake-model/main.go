// Command fake-model is a tiny OpenAI-compatible endpoint used by the
// out-of-the-box demo's scene 5: it proves the agent body can be swapped
// through the same provider interface a real model uses, without requiring
// a GPU or an API key. Point MODEL_ENDPOINT at a real endpoint to use a
// real model instead; the Golden Path does not change either way.
package main

import (
	"encoding/json"
	"flag"
	"log"
	"net/http"
	"strings"
)

const (
	defaultModel            = "fake-sre-1"
	correctionModel         = "fake-sre-correction-1"
	proposalJSON            = `{"complete":true,"files":["config/payment.yaml"],"target":"config/payment.yaml","content":"timeout_ms: 3000\nretries: 2\nfeature_flag: stable\n","summary":"roll back payment config to last known good values (fake-model)"}`
	incompleteProposalJSON  = `{"complete":false,"files":["config/payment.yaml"],"target":"config/payment.yaml","content":"","summary":"incomplete initial proposal awaiting gate feedback"}`
	gateFeedbackPromptToken = "Gate feedback on your previous proposal:"
)

func newHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"object": "list",
			"data": []map[string]any{
				{"id": defaultModel, "object": "model"},
				{"id": correctionModel, "object": "model"},
			},
		})
	})
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Model    string `json:"model"`
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		model := req.Model
		if model == "" {
			model = defaultModel
		}
		content := proposalJSON
		if model == correctionModel {
			hasFeedback := false
			for _, m := range req.Messages {
				if strings.Contains(m.Content, gateFeedbackPromptToken) {
					hasFeedback = true
					break
				}
			}
			if !hasFeedback {
				content = incompleteProposalJSON
			}
		}
		writeJSON(w, map[string]any{
			"id":     "chatcmpl-fake",
			"object": "chat.completion",
			"model":  model,
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]string{"role": "assistant", "content": content},
				"finish_reason": "stop",
			}},
		})
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	return mux
}

func main() {
	addr := flag.String("addr", ":8080", "listen address")
	flag.Parse()

	log.Printf("fake-model listening on %s (OpenAI-compatible demo endpoint)", *addr)
	log.Fatal(http.ListenAndServe(*addr, newHandler()))
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
