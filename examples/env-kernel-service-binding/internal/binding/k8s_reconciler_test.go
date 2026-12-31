package binding

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

type stubDynamicClient struct{}

func (stubDynamicClient) Resource(_ schema.GroupVersionResource) dynamic.NamespaceableResourceInterface {
	return stubResource{}
}

type stubResource struct {
	dynamic.NamespaceableResourceInterface
}

func (s stubResource) Namespace(_ string) dynamic.ResourceInterface { return s }

func (stubResource) List(_ context.Context, _ metav1.ListOptions) (*unstructured.UnstructuredList, error) {
	return &unstructured.UnstructuredList{}, nil
}

func TestK8sReconcilerPushSyncAuthAndHeartbeat(t *testing.T) {
	now := time.Date(2026, 12, 28, 10, 0, 0, 123456789, time.UTC)
	const validToken = "reconciler-test-sync-token"

	var (
		mu       sync.Mutex
		calls    int
		lastAuth string
		payloads []SyncPayload
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/sync" || r.Method != http.MethodPut {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		calls++
		lastAuth = r.Header.Get("Authorization")
		mu.Unlock()

		if lastAuth != "Bearer "+validToken {
			http.Error(w, "invalid sync token", http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var p SyncPayload
		if err := json.Unmarshal(body, &p); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		payloads = append(payloads, p)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"synced":true}`))
	}))
	defer srv.Close()

	// 1. Missing SYNC_TOKEN fails closed before making any HTTP call.
	recNoToken := &K8sReconciler{
		Client:      stubDynamicClient{},
		RiskSyncURL: srv.URL,
		Now:         func() time.Time { return now },
	}
	err := recNoToken.ReconcileOnce(context.Background())
	if !errors.Is(err, ErrSyncTokenNotConfigured) {
		t.Fatalf("expected ErrSyncTokenNotConfigured, got %v", err)
	}
	mu.Lock()
	if calls != 0 {
		t.Fatalf("expected 0 HTTP calls when SYNC_TOKEN is empty, got %d", calls)
	}
	mu.Unlock()

	// 2. Wrong SYNC_TOKEN gets HTTP 401 and never leaks token in error text.
	const wrongToken = "wrong-secret-sync-token-value"
	recWrong := &K8sReconciler{
		Client:      stubDynamicClient{},
		RiskSyncURL: srv.URL,
		SyncToken:   wrongToken,
		Now:         func() time.Time { return now },
	}
	err = recWrong.ReconcileOnce(context.Background())
	if err == nil || !strings.Contains(err.Error(), "HTTP 401") {
		t.Fatalf("expected HTTP 401 error, got %v", err)
	}
	if strings.Contains(err.Error(), wrongToken) {
		t.Fatalf("error message leaked sync token: %v", err)
	}

	// 3. Valid SYNC_TOKEN sends Bearer header, RFC3339Nano syncedAt, and monotonic sequence on every tick.
	cur := now
	recOK := &K8sReconciler{
		Client:      stubDynamicClient{},
		RiskSyncURL: srv.URL,
		SyncToken:   validToken,
		Now:         func() time.Time { return cur },
	}
	if err := recOK.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("tick 1 ReconcileOnce: %v", err)
	}
	cur = cur.Add(2 * time.Second)
	if err := recOK.ReconcileOnce(context.Background()); err != nil {
		t.Fatalf("tick 2 ReconcileOnce: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(payloads) != 2 {
		t.Fatalf("expected 2 unconditional sync payloads across 2 ticks, got %d", len(payloads))
	}
	if payloads[0].Sequence != 1 || payloads[1].Sequence != 2 {
		t.Fatalf("expected monotonic sequences 1,2 got %d,%d", payloads[0].Sequence, payloads[1].Sequence)
	}
	t1, err1 := time.Parse(time.RFC3339Nano, payloads[0].SyncedAt)
	t2, err2 := time.Parse(time.RFC3339Nano, payloads[1].SyncedAt)
	if err1 != nil || err2 != nil || !t2.After(t1) {
		t.Fatalf("expected valid advancing RFC3339Nano syncedAt timestamps, got %q (%v), %q (%v)",
			payloads[0].SyncedAt, err1, payloads[1].SyncedAt, err2)
	}
}
