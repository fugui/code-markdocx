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

func TestDiskCacheResultValidatorAndSelfHeal(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		code := "badDiag\\nA-->B"
		if n >= 2 {
			code = "flowchart TD\\n  A --> B"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{
					"message": map[string]any{
						"content": `{"category":"uml_diagram","diagram_type":"flowchart","mermaid_code":"` + code + `","summary":"test","confidence":"high"}`,
					},
				},
			},
		})
	}))
	defer srv.Close()

	cacheDir := t.TempDir()
	validator := func(r *VLMResult) (bool, string) {
		if r.MermaidCode == "badDiag\nA-->B" {
			return false, "unknown diagram"
		}
		return true, ""
	}
	client := NewClient(ClientConfig{
		BaseURL:         srv.URL,
		APIKey:          "test-key",
		Model:           "test-model",
		Timeout:         5 * time.Second,
		CacheDir:        cacheDir,
		ResultValidator: validator,
	})

	in := ConvertImageInput{
		ImageID:     "img-1",
		ImageBytes:  []byte{9, 8, 7, 6},
		ContentType: "image/png",
	}

	// 1. First call returns invalid mermaid -> must NOT be cached.
	res1, err := client.ConvertImage(context.Background(), in)
	if err != nil {
		t.Fatalf("first ConvertImage failed: %v", err)
	}
	if res1.MermaidCode != "badDiag\nA-->B" {
		t.Fatalf("unexpected res1: %+v", res1)
	}
	key := ComputeCacheKey(in.ImageBytes, "test-model", "", "")
	if _, ok := NewDiskCache(cacheDir).Get(key); ok {
		t.Fatalf("invalid result must not be written to cache")
	}

	// 2. Seed a dirty entry directly into disk cache -> ConvertImage must ignore it and self-heal.
	if err := NewDiskCache(cacheDir).Put(key, res1); err != nil {
		t.Fatalf("seed dirty cache failed: %v", err)
	}
	res2, err := client.ConvertImage(context.Background(), in)
	if err != nil {
		t.Fatalf("second ConvertImage failed: %v", err)
	}
	if calls.Load() != 2 || res2.MermaidCode != "flowchart TD\n  A --> B" {
		t.Fatalf("expected dirty cache self-heal, calls=%d res2=%+v", calls.Load(), res2)
	}

	// 3. Subsequent call hits the clean cache without calling HTTP.
	res3, err := client.ConvertImage(context.Background(), in)
	if err != nil {
		t.Fatalf("third ConvertImage failed: %v", err)
	}
	if calls.Load() != 2 || res3.MermaidCode != res2.MermaidCode {
		t.Fatalf("expected cache hit after self-heal, calls=%d res3=%+v", calls.Load(), res3)
	}

	// 4. PutCache refuses invalid result.
	in2 := ConvertImageInput{ImageID: "img-2", ImageBytes: []byte{5, 5, 5}, ContentType: "image/png"}
	client.PutCache(in2, &VLMResult{Category: CategoryUMLDiagram, MermaidCode: "badDiag\nA-->B"})
	key2 := ComputeCacheKey(in2.ImageBytes, "test-model", "", "")
	if _, ok := NewDiskCache(cacheDir).Get(key2); ok {
		t.Fatalf("PutCache must reject invalid result")
	}
}
