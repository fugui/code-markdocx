package vlm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestDiskCacheAndClientHit(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		resp := map[string]any{
			"choices": []map[string]any{
				{
					"message": map[string]any{
						"content": `{"category":"uml_diagram","diagram_type":"flowchart","mermaid_code":"flowchart TD\nA-->B","summary":"test","confidence":"high"}`,
					},
				},
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer srv.Close()

	cacheDir := t.TempDir()
	client := NewClient(ClientConfig{
		BaseURL:              srv.URL,
		APIKey:               "test-key",
		Model:                "test-model",
		Timeout:              5 * time.Second,
		MaxGlobalConcurrency: 2,
		CacheDir:             cacheDir,
	})

	in := ConvertImageInput{
		ImageID:     "img-1",
		ImageBytes:  []byte{1, 2, 3, 4},
		ContentType: "image/png",
	}
	res1, err := client.ConvertImage(context.Background(), in)
	if err != nil {
		t.Fatalf("first ConvertImage failed: %v", err)
	}
	res2, err := client.ConvertImage(context.Background(), in)
	if err != nil {
		t.Fatalf("second ConvertImage failed: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 HTTP call due to disk cache, got %d", calls.Load())
	}
	if res1.MermaidCode != res2.MermaidCode {
		t.Fatalf("cached result mismatch: %q vs %q", res1.MermaidCode, res2.MermaidCode)
	}
}

func TestClientPingAndGlobalSemaphore(t *testing.T) {
	var inFlight, maxInFlight atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := inFlight.Add(1)
		for {
			prev := maxInFlight.Load()
			if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
				break
			}
		}
		time.Sleep(40 * time.Millisecond)
		inFlight.Add(-1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"{\"category\":\"ui_or_decorative\",\"summary\":\"ok\",\"confidence\":\"high\"}"}}]}`))
	}))
	defer srv.Close()

	client := NewClient(ClientConfig{
		BaseURL:              srv.URL,
		APIKey:               "test-key",
		Model:                "test-model",
		Timeout:              5 * time.Second,
		MaxGlobalConcurrency: 2,
	})

	if err := client.Ping(context.Background()); err != nil {
		t.Fatalf("Ping failed: %v", err)
	}

	inputs := make([]ConvertImageInput, 6)
	for i := range inputs {
		inputs[i] = ConvertImageInput{
			ImageID:     "img",
			ImageBytes:  []byte{byte(i + 1)},
			ContentType: "image/png",
		}
	}
	ProcessBatch(context.Background(), client, inputs, 6, nil)
	if maxInFlight.Load() > 2 {
		t.Fatalf("expected global concurrency <= 2, observed %d", maxInFlight.Load())
	}
}
