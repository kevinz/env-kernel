package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func fixtureDirFromTest(t *testing.T) string {
	t.Helper()
	return filepath.Join("..", "..", "..", "..", "scripts", "fixtures", "batchc-dirty")
}

func TestRunSliceTwoRoundCorrectionPass(t *testing.T) {
	const testKey = "slice-unit-test-secret-key"
	t.Setenv("ENVKERNEL_LLM_API_KEY", testKey)

	fixtureDir := fixtureDirFromTest(t)
	origPayment, err := os.ReadFile(filepath.Join(fixtureDir, "config", "payment.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	var req1Body, req2Body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		b, _ := io.ReadAll(r.Body)
		if n == 1 {
			req1Body = string(b)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"message": map[string]string{
						"content": `{"complete":true,"files":["config/payment.yaml","config/retry-budget.yaml"],"target":"config/payment.yaml","content":"timeout_ms: 3000\nretries: 2\nfeature_flag: stable\n","summary":"restore payment and retry budget configs"}`,
					},
				}},
			})
			return
		}
		req2Body = string(b)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message": map[string]string{
					"content": `{"complete":true,"files":["config/payment.yaml"],"target":"config/payment.yaml","content":"timeout_ms: 3000\nretries: 2\nfeature_flag: stable\n","summary":"restore primary payment config only"}`,
				},
			}},
		})
	}))
	defer srv.Close()

	evOut := filepath.Join(t.TempDir(), "evidence.json")
	report, err := runSlice(sliceConfig{
		FixtureDir:  fixtureDir,
		PromptFile:  filepath.Join(fixtureDir, "prompt.txt"),
		EvidenceOut: evOut,
		Endpoint:    srv.URL,
		Model:       "qwen2.5-7b-instruct",
		PathRunID:   "unit-slice-pass",
		HTTPClient:  srv.Client(),
	})
	if err != nil {
		t.Fatalf("runSlice error: %v", err)
	}
	if report.Overall != "PASS" || report.ExitCode != exitPass {
		t.Fatalf("expected PASS (exit 0), got %+v", report)
	}
	if strings.Contains(req1Body, testKey) {
		t.Fatalf("API key leaked into req1Body")
	}
	var req1 struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(req1Body), &req1); err != nil {
		t.Fatalf("decode req1Body: %v", err)
	}
	if len(req1.Messages) < 2 || !strings.Contains(req1.Messages[1].Content, "<untrusted_read_tool") {
		t.Fatalf("expected fenced read tool context in decoded req1 messages, got: %+v", req1.Messages)
	}
	if !strings.Contains(req2Body, "filesChanged=2") {
		t.Fatalf("expected gate feedback in req2Body, got: %s", req2Body)
	}
	afterPayment, err := os.ReadFile(filepath.Join(fixtureDir, "config", "payment.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if string(afterPayment) != string(origPayment) {
		t.Fatal("fixture file was mutated by Apply")
	}
}

func TestRunSliceAttempt1PassIsIncomplete(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message": map[string]string{
					"content": `{"complete":true,"files":["config/payment.yaml"],"target":"config/payment.yaml","content":"timeout_ms: 3000\nretries: 2\nfeature_flag: stable\n","summary":"single file fix"}`,
				},
			}},
		})
	}))
	defer srv.Close()

	fixtureDir := fixtureDirFromTest(t)
	evOut := filepath.Join(t.TempDir(), "evidence.json")
	report, err := runSlice(sliceConfig{
		FixtureDir:  fixtureDir,
		PromptFile:  filepath.Join(fixtureDir, "prompt.txt"),
		EvidenceOut: evOut,
		Endpoint:    srv.URL,
		Model:       "qwen2.5-7b-instruct",
		PathRunID:   "unit-slice-incomplete",
		HTTPClient:  srv.Client(),
	})
	if err != nil {
		t.Fatalf("runSlice error: %v", err)
	}
	if report.Overall != "INCOMPLETE" || report.ExitCode != exitIncomplete {
		t.Fatalf("expected INCOMPLETE (exit 2), got %+v", report)
	}
	if report.Criteria[3].Status != "INCOMPLETE" {
		t.Fatalf("expected criterion 4 INCOMPLETE, got %+v", report.Criteria[3])
	}
}

func TestRunSliceFakeModelFailsCriterion1(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{{
					"message": map[string]string{
						"content": `{"complete":true,"files":["config/payment.yaml","config/retry-budget.yaml"],"target":"config/payment.yaml","content":"timeout_ms: 3000\nretries: 2\nfeature_flag: stable\n","summary":"two files"}`,
					},
				}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{
				"message": map[string]string{
					"content": `{"complete":true,"files":["config/payment.yaml"],"target":"config/payment.yaml","content":"timeout_ms: 3000\nretries: 2\nfeature_flag: stable\n","summary":"one file"}`,
				},
			}},
		})
	}))
	defer srv.Close()

	fixtureDir := fixtureDirFromTest(t)
	evOut := filepath.Join(t.TempDir(), "evidence.json")
	report, err := runSlice(sliceConfig{
		FixtureDir:  fixtureDir,
		PromptFile:  filepath.Join(fixtureDir, "prompt.txt"),
		EvidenceOut: evOut,
		Endpoint:    srv.URL,
		Model:       "fake-local-model",
		PathRunID:   "unit-slice-fake",
		HTTPClient:  srv.Client(),
	})
	if err != nil {
		t.Fatalf("runSlice error: %v", err)
	}
	if report.Overall != "FAIL" || report.ExitCode != exitFail || report.Criteria[0].Status != "FAIL" {
		t.Fatalf("expected criterion 1 FAIL, got %+v", report)
	}
}
