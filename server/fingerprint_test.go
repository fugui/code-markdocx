package server

import (
	"testing"

	"code-markdocx/config"
)

func TestConversionFingerprint(t *testing.T) {
	cfg := config.DefaultConfig()
	h := NewHandlers(cfg, nil, nil)
	initial := h.fingerprint("abc", JobOptions{}, "")
	if h.fingerprint("abcd", JobOptions{}, "") == initial || h.fingerprint("abc", JobOptions{}, "hint") == initial {
		t.Fatal("文件或术语未参与指纹")
	}
	for _, opts := range []JobOptions{{StripCover: true}, {StripTOC: true}, {StripRevisionTable: true}, {SkipVLM: true}, {KeepUnconvertedOriginals: true}, {AILayoutPolish: true}} {
		if h.fingerprint("abc", opts, "") == initial {
			t.Fatalf("缺少选项 %+v", opts)
		}
	}
	cfg.VLM.APIKey = "rotated"
	cfg.VLM.MaxConcurrency++
	if initial != h.fingerprint("abc", JobOptions{}, "") {
		t.Fatal("轮转密钥或调整并发不应失效")
	}
	for _, change := range []func(){
		func() { cfg.VLM.Model = "new-model" },
		func() { cfg.VLM.ExtraSystemPrompt = "new-prompt" },
		func() { cfg.VLM.Temperature++ },
		func() { cfg.Convert.MaxImageDim++ },
		func() { cfg.Convert.MinImagePx++ },
		func() { cfg.Convert.DedupeLogoThreshold++ },
	} {
		before := h.fingerprint("abc", JobOptions{}, "")
		change()
		if before == h.fingerprint("abc", JobOptions{}, "") {
			t.Fatal("转换配置未参与指纹")
		}
	}
}
