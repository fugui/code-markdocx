package mdpolish

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"code-markdocx/pkg/docxparser"
	"code-markdocx/pkg/vlm"
)

func TestValidateMermaid(t *testing.T) {
	validCases := []string{
		"flowchart TD\n  A[Start] --> B([Process])\n  B --> C{OK?}\n  C -->|yes| D[(DB)]",
		"flowchart TD\n  A[\"网关服务 (Gateway)\"] --> B[\"认证服务: v2\"]\n  subgraph sg_1[\"核心层 (Core)\"]\n    B --> C[\"DB\"]\n  end",
		"%%{init: {'theme': 'neutral'}}%%\nsequenceDiagram\n  Client->>Auth: Login\n  alt ok\n    Auth-->>Client: 200\n  end",
		"classDiagram\n  class User {\n    +string name\n  }",
		"erDiagram\n  USER ||--o{ ORDER : places",
		"stateDiagram-v2\n  [*] --> Active",
	}
	for _, c := range validCases {
		if ok, reason := ValidateMermaid(c); !ok {
			t.Fatalf("expected valid mermaid, got %q for:\n%s", reason, c)
		}
	}

	invalidCases := []struct {
		code string
		want string
	}{
		{"", "空"},
		{"notADiagram\n  A --> B", "关键字"},
		{"flowchart TD\n  A[Open --> B", "未闭合"},
		{"flowchart TD\n  A[\"unclosed] --> B", "双引号"},
		{"flowchart TD\n  subgraph G\n  A --> B", "end"},
		{"flowchart INVALID\n  A --> B", "方向参数"},
		{"flowchart TD\n  A --> end", "保留字 end"},
		{"flowchart TD\n  end --> B", "保留字 end"},
		{"flowchart TD\n  A[Start (1)] --> B", "双引号"},
		{"flowchart TD\n  subgraph 核心层 (v1)\n    A --> B\n  end", "subgraph"},
		{"flowchart TD\n  A --> B\nsequenceDiagram\n  A->>B: hi", "重复或混拼"},
		{"sequenceDiagram\n  A--->B: bad arrow", "非法箭头"},
		{"sequenceDiagram\n  A->>B missing colon", "冒号"},
	}
	for _, tc := range invalidCases {
		if ok, reason := ValidateMermaid(tc.code); ok || !strings.Contains(reason, tc.want) {
			t.Fatalf("expected invalid (%s) for %q, got ok=%v reason=%q", tc.want, tc.code, ok, reason)
		}
	}
}

func TestSanitizeMermaid(t *testing.T) {
	raw := "\ufeff```mermaid\nflowchart: TD\r\n  subgraph 核心层 (v1)\n    A[\"开始\u00a0(ok)\"] --> end\n    end --> B[完成]\n  end\n```\u200b"
	got := SanitizeMermaid(raw)
	want := "flowchart TD\n  subgraph sg_1[\"核心层 (v1)\"]\n    A[\"开始 (ok)\"] --> end_node\n    end_node --> B[完成]\n  end"
	if got != want {
		t.Fatalf("SanitizeMermaid mismatch:\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
	if ok, reason := ValidateMermaid(got); !ok {
		t.Fatalf("expected sanitized mermaid to pass validation, got %q:\n%s", reason, got)
	}
	// Idempotency
	if got2 := SanitizeMermaid(got); got2 != got {
		t.Fatalf("SanitizeMermaid must be idempotent:\nfirst:\n%s\nsecond:\n%s", got, got2)
	}

	// Sequence header colon & stateDiagram_v2 underscore fixes
	if s := SanitizeMermaid("sequenceDiagram:\n  A->>B: ping"); !strings.HasPrefix(s, "sequenceDiagram\n") {
		t.Fatalf("expected sequenceDiagram header normalized, got %q", s)
	}
	if s := SanitizeMermaid("stateDiagram_v2\n  [*] --> Ready"); !strings.HasPrefix(s, "stateDiagram-v2\n") {
		t.Fatalf("expected stateDiagram-v2 normalized, got %q", s)
	}

	// Valid diagram untouched
	valid := "flowchart TD\n  subgraph sg1[\"核心层\"]\n    A[\"start\"] --> B[\"end\"]\n  end"
	if s := SanitizeMermaid(valid); s != valid {
		t.Fatalf("expected valid diagram untouched, got:\n%s", s)
	}
}

func TestNodeMermaidValidator(t *testing.T) {
	goV := NewMermaidValidator(MermaidValidatorOptions{Mode: "go"})
	if goV.Backend() != MermaidBackendGo {
		t.Fatalf("expected go-builtin backend, got %s", goV.Backend())
	}
	_ = goV.Close()

	nodeBin, valDir, ok := DetectNodeMermaidEnv("", "")
	if !ok {
		t.Skipf("node + mermaid environment not available (node=%q dir=%q)", nodeBin, valDir)
	}

	mv := NewMermaidValidator(MermaidValidatorOptions{Mode: "auto"})
	defer func() {
		if err := mv.Close(); err != nil {
			t.Fatalf("Close failed: %v", err)
		}
	}()
	if mv.Backend() != MermaidBackendNode {
		t.Fatalf("expected node-mermaid backend, got %s", mv.Backend())
	}

	ctx := context.Background()
	if valid, reason := mv.Validate(ctx, "flowchart TD\n  A[\"网关 (v1)\"] --> B[\"认证\"]"); !valid {
		t.Fatalf("expected valid flowchart, got %q", reason)
	}
	if valid, reason := mv.Validate(ctx, "flowchart TD\n  A[Start (bad] --> B"); valid || reason == "" {
		t.Fatalf("expected invalid flowchart with reason, got valid=%v reason=%q", valid, reason)
	}
	if valid, reason := mv.Validate(ctx, "flowchart TD\n  A --> end"); valid || reason == "" {
		t.Fatalf("expected bare end ID rejected by node-mermaid, got valid=%v reason=%q", valid, reason)
	}
	if valid, reason := mv.Validate(ctx, "sequenceDiagram\n  Client->>Auth: Login\n  Auth-->>Client: 200"); !valid {
		t.Fatalf("expected valid sequenceDiagram, got %q", reason)
	}

	// Concurrent safety check under -race
	var wg sync.WaitGroup
	errs := make(chan string, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if idx%2 == 0 {
				if v, r := mv.Validate(ctx, "stateDiagram-v2\n  [*] --> Running"); !v {
					errs <- "expected valid stateDiagram-v2, got " + r
				}
			} else {
				if v, _ := mv.Validate(ctx, "flowchart TD\n  A[unclosed"); v {
					errs <- "expected invalid flowchart"
				}
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for msg := range errs {
		t.Fatal(msg)
	}
}

func TestValidateAndRepairMermaid(t *testing.T) {
	in := vlm.ConvertImageInput{
		ImageID:     "img-1",
		ImageBytes:  []byte("fake-image-bytes"),
		ContentType: "image/png",
	}

	// 1. Valid after SanitizeMermaid -> 0 repair calls, writes sanitized result to cache
	t.Run("sanitized_no_repair", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			t.Error("unexpected VLM call")
		}))
		defer srv.Close()
		cacheDir := t.TempDir()
		client := vlm.NewClient(vlm.ClientConfig{
			BaseURL:  srv.URL,
			APIKey:   "k",
			Model:    "m",
			CacheDir: cacheDir,
		})
		out := ValidateAndRepairMermaid(context.Background(), in, &vlm.VLMResult{
			Category:    vlm.CategoryUMLDiagram,
			MermaidCode: "flowchart: TD\n  A --> end",
			Summary:     "ok",
		}, MermaidRepairOptions{
			VLMClient:         client,
			Validator:         NewMermaidValidator(MermaidValidatorOptions{Mode: "go"}),
			MaxRepairAttempts: 2,
		})
		if !out.Valid || !out.Sanitized || out.RepairAttempts != 0 || calls.Load() != 0 {
			t.Fatalf("unexpected outcome: %+v calls=%d", out, calls.Load())
		}
		if cached, ok := NewDiskCacheHelper(cacheDir, "m", in).Get(); !ok || !strings.Contains(cached.MermaidCode, "end_node") {
			t.Fatalf("expected sanitized mermaid persisted in cache, got ok=%v cached=%+v", ok, cached)
		}
	})

	// 2. Succeeds on 2nd repair attempt
	t.Run("repaired_on_second_attempt", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			code := "badDiag\\nA-->B"
			if n == 2 {
				code = "flowchart TD\\n  A --> B"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{
					{"message": map[string]string{
						"content": `{"category":"uml_diagram","diagram_type":"flowchart","mermaid_code":"` + code + `","summary":"fixed","confidence":"high"}`,
					}},
				},
			})
		}))
		defer srv.Close()
		cacheDir := t.TempDir()
		client := vlm.NewClient(vlm.ClientConfig{
			BaseURL:  srv.URL,
			APIKey:   "k",
			Model:    "m",
			Timeout:  3 * time.Second,
			CacheDir: cacheDir,
		})
		out := ValidateAndRepairMermaid(context.Background(), in, &vlm.VLMResult{
			Category:    vlm.CategoryUMLDiagram,
			MermaidCode: "notADiagram\nA-->B",
			Summary:     "broken",
		}, MermaidRepairOptions{
			VLMClient:         client,
			Validator:         NewMermaidValidator(MermaidValidatorOptions{Mode: "go"}),
			MaxRepairAttempts: 2,
		})
		if !out.Valid || out.RepairAttempts != 2 || calls.Load() != 2 {
			t.Fatalf("expected valid on 2nd repair, got %+v calls=%d", out, calls.Load())
		}
		if cached, ok := NewDiskCacheHelper(cacheDir, "m", in).Get(); !ok || cached.MermaidCode != "flowchart TD\n  A --> B" {
			t.Fatalf("expected repaired result cached, got ok=%v cached=%+v", ok, cached)
		}
	})

	// 3. Still invalid after exhausting repair attempts -> Valid=false and NOT cached
	t.Run("exhausted_not_cached", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"choices": []map[string]any{
					{"message": map[string]string{
						"content": `{"category":"uml_diagram","diagram_type":"flowchart","mermaid_code":"stillBad\\nA[open","summary":"still broken","confidence":"medium"}`,
					}},
				},
			})
		}))
		defer srv.Close()
		cacheDir := t.TempDir()
		client := vlm.NewClient(vlm.ClientConfig{
			BaseURL:  srv.URL,
			APIKey:   "k",
			Model:    "m",
			Timeout:  3 * time.Second,
			CacheDir: cacheDir,
		})
		out := ValidateAndRepairMermaid(context.Background(), in, &vlm.VLMResult{
			Category:    vlm.CategoryUMLDiagram,
			MermaidCode: "badHeader\nA-->B",
			Summary:     "broken",
		}, MermaidRepairOptions{
			VLMClient:         client,
			Validator:         NewMermaidValidator(MermaidValidatorOptions{Mode: "go"}),
			MaxRepairAttempts: 2,
		})
		if out.Valid || out.Error == "" || out.RepairAttempts != 2 || calls.Load() != 2 {
			t.Fatalf("expected exhausted invalid outcome, got %+v calls=%d", out, calls.Load())
		}
		if _, ok := NewDiskCacheHelper(cacheDir, "m", in).Get(); ok {
			t.Fatalf("invalid mermaid result must not be written to disk cache")
		}
	})
}

type cacheGetter struct {
	cache *vlm.DiskCache
	key   string
}

func NewDiskCacheHelper(dir, model string, in vlm.ConvertImageInput) cacheGetter {
	return cacheGetter{
		cache: vlm.NewDiskCache(dir),
		key:   vlm.ComputeCacheKey(in.ImageBytes, model, in.GlossaryHints, ""),
	}
}

func (c cacheGetter) Get() (*vlm.VLMResult, bool) {
	return c.cache.Get(c.key)
}

func TestAssembleBlocksInvalidMermaid(t *testing.T) {
	doc := &docxparser.DocumentIR{
		Blocks: []docxparser.Block{
			{Kind: docxparser.BlockImage, ImageID: "img-001"},
		},
	}
	states := map[string]*ImageState{
		"img-001": {
			ImageID:      "img-001",
			OrigFilename: "arch.png",
			Caption:      "架构图",
			Status:       StatusDone,
			Category:     vlm.CategoryUMLDiagram,
			MermaidCode:  "flowchart TD\n  A[broken",
			MermaidError: "第 2 行括号未闭合",
			Summary:      "核心调用链说明",
		},
	}
	md := Assemble(doc, states)
	if strings.Contains(md, "```mermaid") {
		t.Fatalf("Assemble must never emit fenced mermaid block when MermaidError is set:\n%s", md)
	}
	if !strings.Contains(md, "Mermaid 语法校验未通过") || !strings.Contains(md, "核心调用链说明") {
		t.Fatalf("expected safe fallback notice and summary:\n%s", md)
	}
	if !IsUnconvertedToStructured(&ImageState{
		HasImageFile:  true,
		AssetFilename: "img-001.png",
		Status:        StatusDone,
		Category:      vlm.CategoryUMLDiagram,
		MermaidCode:   "flowchart TD\n  A[broken",
		MermaidError:  "syntax error",
	}) {
		t.Fatalf("expected image with MermaidError to be flagged as unconverted")
	}

	// KeepPolicyAuto must downgrade invalid mermaid to KeepOriginal
	st := &ImageState{
		ImageID:       "img-001",
		HasImageFile:  true,
		AssetFilename: "img-001.png",
		Status:        StatusDone,
		Category:      vlm.CategoryUMLDiagram,
		MermaidCode:   "flowchart TD\n  A[broken",
		MermaidError:  "syntax error",
		Confidence:    vlm.ConfidenceHigh,
		Summary:       "保留说明",
	}
	kept := ApplyKeepPolicy([]*ImageState{st}, KeepPolicyAuto, false)
	if kept != 1 || !st.KeepOriginal {
		t.Fatalf("expected KeepPolicyAuto to downgrade invalid mermaid to KeepOriginal, got kept=%d st=%+v", kept, st)
	}
}

func TestValidateMarkdownMermaidBlocks(t *testing.T) {
	md := "# Title\n\n```mermaid\nflowchart TD\n  A --> B\n```\n\n```mermaid\nunknownDiag\n  X --> Y\n```\n"
	issues := ValidateMarkdownMermaidBlocks(md)
	if len(issues) != 1 || issues[0].Line != 8 {
		t.Fatalf("expected 1 issue at line 8, got %+v", issues)
	}

	unclosed := "```mermaid\nflowchart TD\n  A --> B\n"
	issues2 := ValidateMarkdownMermaidBlocks(unclosed)
	if len(issues2) != 1 || !strings.Contains(issues2[0].Reason, "未闭合") {
		t.Fatalf("expected unclosed fence issue, got %+v", issues2)
	}
}
