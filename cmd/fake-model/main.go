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
)

const proposalJSON = `{"complete":true,"files":["config/payment.yaml"],"target":"config/payment.yaml","content":"timeout_ms: 3000\nretries: 2\nfeature_flag: stable\n","summary":"roll back payment config to last known good values (fake-model)"}`

func main() {
	addr := flag.String("addr", ":8080", "listen address")
	flag.Parse()

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/models", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, map[string]any{
			"object": "list",
			"data":   []map[string]any{{"id": "fake-sre-1", "object": "model"}},
		})
	})
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		writeJSON(w, map[string]any{
			"id":     "chatcmpl-fake",
			"object": "chat.completion",
			"model":  "fake-sre-1",
			"choices": []map[string]any{{
				"index":         0,
				"message":       map[string]string{"role": "assistant", "content": proposalJSON},
				"finish_reason": "stop",
			}},
		})
	})
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	log.Printf("fake-model listening on %s (OpenAI-compatible demo endpoint)", *addr)
	log.Fatal(http.ListenAndServe(*addr, mux))
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
