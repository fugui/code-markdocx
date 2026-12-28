package vlm

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

type ClientConfig struct {
	BaseURL              string
	APIKey               string
	Model                string
	Timeout              time.Duration
	MaxRetries           int
	Temperature          float64
	MaxTokens            int
	UserAgent            string
	ExtraSystemPrompt    string
	MaxGlobalConcurrency int
	CacheDir             string
	ResultValidator      func(*VLMResult) (bool, string)
}

type Client struct {
	cfg        ClientConfig
	httpClient *http.Client
	sem        chan struct{}
	cache      *DiskCache
}

func NewClient(cfg ClientConfig) *Client {
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = 90 * time.Second
	}
	if cfg.MaxTokens <= 0 {
		cfg.MaxTokens = 4096
	}
	var sem chan struct{}
	if cfg.MaxGlobalConcurrency > 0 {
		sem = make(chan struct{}, cfg.MaxGlobalConcurrency)
	}
	return &Client{
		cfg: cfg,
		httpClient: &http.Client{
			Timeout: timeout,
		},
		sem:   sem,
		cache: NewDiskCache(cfg.CacheDir),
	}
}

func (c *Client) ConvertImage(ctx context.Context, in ConvertImageInput) (*VLMResult, error) {
	if c.cache != nil && len(in.ImageBytes) > 0 {
		key := ComputeCacheKey(in.ImageBytes, c.cfg.Model, in.GlossaryHints, c.cfg.ExtraSystemPrompt)
		if cached, ok := c.cache.Get(key); ok {
			if c.cfg.ResultValidator == nil {
				return cached, nil
			}
			if valid, _ := c.cfg.ResultValidator(cached); valid {
				return cached, nil
			}
			// Cached entry failed validation; treat as cache miss and re-query VLM to self-heal.
		}
		res, err := c.callVision(ctx, in, BuildImageUserPrompt(in))
		if err != nil {
			return nil, err
		}
		if c.cfg.ResultValidator == nil {
			_ = c.cache.Put(key, res)
		} else if valid, _ := c.cfg.ResultValidator(res); valid {
			_ = c.cache.Put(key, res)
		}
		return res, nil
	}
	return c.callVision(ctx, in, BuildImageUserPrompt(in))
}

// PutCache stores a validated VLMResult into the disk cache if caching is enabled
// and the result passes ResultValidator (when configured).
func (c *Client) PutCache(in ConvertImageInput, res *VLMResult) {
	if c == nil || c.cache == nil || res == nil || len(in.ImageBytes) == 0 {
		return
	}
	if c.cfg.ResultValidator != nil {
		if valid, _ := c.cfg.ResultValidator(res); !valid {
			return
		}
	}
	key := ComputeCacheKey(in.ImageBytes, c.cfg.Model, in.GlossaryHints, c.cfg.ExtraSystemPrompt)
	_ = c.cache.Put(key, res)
}

func (c *Client) RepairImage(ctx context.Context, in RepairImageInput) (*VLMResult, error) {
	return c.callVision(ctx, in.ConvertImageInput, BuildRepairUserPrompt(in))
}

// Ping sends a minimal 1x1 PNG request to verify VLM gateway connectivity and credentials.
func (c *Client) Ping(ctx context.Context) error {
	if strings.TrimSpace(c.cfg.BaseURL) == "" || strings.TrimSpace(c.cfg.Model) == "" {
		return fmt.Errorf("VLM 未配置 base_url 或 model")
	}
	// Minimal valid 1x1 transparent PNG.
	oneByOnePNG, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=")
	dataURI := "data:image/png;base64," + base64.StdEncoding.EncodeToString(oneByOnePNG)
	messages := []map[string]any{
		{
			"role": "user",
			"content": []map[string]any{
				{"type": "text", "text": "Respond with OK."},
				{"type": "image_url", "image_url": map[string]string{"url": dataURI}},
			},
		},
	}
	return c.callChatWithRetry(ctx, messages, func(_ string) error { return nil })
}

func (c *Client) callVision(ctx context.Context, in ConvertImageInput, userPrompt string) (*VLMResult, error) {
	if strings.TrimSpace(c.cfg.BaseURL) == "" || strings.TrimSpace(c.cfg.Model) == "" {
		return nil, fmt.Errorf("VLM 未配置 base_url 或 model")
	}
	if len(in.ImageBytes) == 0 {
		return nil, fmt.Errorf("图片内容为空 (%s)", in.ImageID)
	}
	ct := strings.TrimSpace(in.ContentType)
	if ct == "" {
		ct = "image/png"
	}
	dataURI := fmt.Sprintf("data:%s;base64,%s", ct, base64.StdEncoding.EncodeToString(in.ImageBytes))

	messages := []map[string]any{
		{
			"role":    "system",
			"content": BuildSystemPrompt(c.cfg.ExtraSystemPrompt),
		},
		{
			"role": "user",
			"content": []map[string]any{
				{"type": "text", "text": userPrompt},
				{"type": "image_url", "image_url": map[string]string{"url": dataURI}},
			},
		},
	}

	var parsed *VLMResult
	err := c.callChatWithRetry(ctx, messages, func(rawContent string) error {
		res, parseErr := ParseVLMJSON(rawContent)
		if parseErr != nil {
			return parseErr
		}
		parsed = res
		return nil
	})
	if err != nil {
		return nil, err
	}
	return parsed, nil
}

func (c *Client) callChatWithRetry(ctx context.Context, messages []map[string]any, parseFn func(string) error) error {
	payload := map[string]any{
		"model":       c.cfg.Model,
		"temperature": c.cfg.Temperature,
		"max_tokens":  c.cfg.MaxTokens,
		"messages":    messages,
	}

	reqBody, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal VLM payload: %w", err)
	}

	endpoint := strings.TrimRight(strings.TrimSpace(c.cfg.BaseURL), "/") + "/chat/completions"

	var lastErr error
	attempts := c.cfg.MaxRetries + 1
	if attempts < 1 {
		attempts = 1
	}

	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			backoff := time.Duration(attempt*attempt) * time.Second
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(backoff):
			}
		}

		rawContent, retryable, err := c.doHTTP(ctx, endpoint, reqBody)
		if err != nil {
			lastErr = err
			if !retryable || ctx.Err() != nil {
				break
			}
			continue
		}

		if parseErr := parseFn(rawContent); parseErr != nil {
			lastErr = parseErr
			continue
		}
		return nil
	}

	return lastErr
}

type chatCompletionResp struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

func (c *Client) doHTTP(ctx context.Context, endpoint string, reqBody []byte) (string, bool, error) {
	if c.sem != nil {
		select {
		case c.sem <- struct{}{}:
			defer func() { <-c.sem }()
		case <-ctx.Done():
			return "", false, ctx.Err()
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return "", false, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	}
	if c.cfg.UserAgent != "" {
		req.Header.Set("User-Agent", c.cfg.UserAgent)
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return "", false, err
		}
		return "", true, fmt.Errorf("VLM request error: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return "", true, fmt.Errorf("read VLM response: %w", err)
	}

	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return "", true, fmt.Errorf("VLM HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", false, fmt.Errorf("VLM HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var parsed chatCompletionResp
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", false, fmt.Errorf("decode VLM HTTP response: %w", err)
	}
	if parsed.Error != nil && parsed.Error.Message != "" {
		return "", false, fmt.Errorf("VLM API error: %s", parsed.Error.Message)
	}
	if len(parsed.Choices) == 0 {
		return "", false, fmt.Errorf("VLM returned empty choices")
	}
	return parsed.Choices[0].Message.Content, false, nil
}

func ParseVLMJSON(raw string) (*VLMResult, error) {
	cleaned := strings.TrimSpace(raw)
	if strings.HasPrefix(cleaned, "```") {
		lines := strings.Split(cleaned, "\n")
		if len(lines) >= 2 {
			lines = lines[1:]
			if len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "```" {
				lines = lines[:len(lines)-1]
			}
			cleaned = strings.TrimSpace(strings.Join(lines, "\n"))
		}
	}

	start := strings.IndexByte(cleaned, '{')
	end := strings.LastIndexByte(cleaned, '}')
	if start < 0 || end <= start {
		return nil, fmt.Errorf("VLM output does not contain a JSON object")
	}
	jsonSlice := cleaned[start : end+1]

	var res VLMResult
	if err := json.Unmarshal([]byte(jsonSlice), &res); err != nil {
		return nil, fmt.Errorf("parse VLM JSON: %w", err)
	}

	res.MermaidCode = stripCodeFence(res.MermaidCode)
	res.MarkdownTable = strings.TrimSpace(res.MarkdownTable)
	res.CodeLanguage = normalizeCodeLanguage(res.CodeLanguage)
	res.CodeContent = stripCodeFencePreserveIndent(res.CodeContent)
	res.Summary = strings.TrimSpace(res.Summary)
	res.Notes = strings.TrimSpace(res.Notes)

	switch res.Category {
	case CategoryUMLDiagram, CategoryComplexArch, CategoryTableShot, CategoryCodeShot, CategoryUIOrDecorative:
	default:
		if res.MermaidCode != "" {
			res.Category = CategoryUMLDiagram
		} else if res.MarkdownTable != "" {
			res.Category = CategoryTableShot
		} else if res.CodeContent != "" {
			res.Category = CategoryCodeShot
		} else {
			res.Category = CategoryUIOrDecorative
		}
	}

	switch res.DiagramType {
	case DiagramSequence, DiagramClass, DiagramState, DiagramFlowchart, DiagramER, DiagramOther:
	default:
		res.DiagramType = DiagramOther
	}

	switch res.Confidence {
	case ConfidenceHigh, ConfidenceMedium, ConfidenceLow:
	default:
		res.Confidence = ConfidenceMedium
	}

	return &res, nil
}

func stripCodeFence(code string) string {
	s := strings.TrimSpace(code)
	if !strings.HasPrefix(s, "```") {
		return s
	}
	lines := strings.Split(s, "\n")
	if len(lines) >= 2 {
		lines = lines[1:]
		if len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "```" {
			lines = lines[:len(lines)-1]
		}
		return strings.TrimSpace(strings.Join(lines, "\n"))
	}
	return s
}

func stripCodeFencePreserveIndent(code string) string {
	normalized := strings.ReplaceAll(code, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	lines := strings.Split(normalized, "\n")
	for len(lines) > 0 && strings.TrimSpace(lines[0]) == "" {
		lines = lines[1:]
	}
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) >= 2 && strings.HasPrefix(strings.TrimSpace(lines[0]), "```") {
		lines = lines[1:]
		if len(lines) > 0 && strings.HasPrefix(strings.TrimSpace(lines[len(lines)-1]), "```") {
			lines = lines[:len(lines)-1]
		}
	}
	for len(lines) > 0 && strings.TrimSpace(lines[0]) == "" {
		lines = lines[1:]
	}
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	return strings.Join(lines, "\n")
}

func normalizeCodeLanguage(lang string) string {
	l := strings.ToLower(strings.TrimSpace(lang))
	if l == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range l {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '+' || r == '#' || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	clean := b.String()
	switch clean {
	case "golang":
		return "go"
	case "py":
		return "python"
	case "js":
		return "javascript"
	case "ts":
		return "typescript"
	case "sh", "shell", "zsh":
		return "bash"
	case "yml":
		return "yaml"
	case "text", "plaintext", "txt", "none", "unknown":
		return ""
	}
	return clean
}
