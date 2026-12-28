package mdpolish

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

const (
	MermaidBackendNode = "node-mermaid"
	MermaidBackendGo   = "go-builtin"

	defaultNodeValidateTimeout = 8 * time.Second
)

// MermaidSyntaxValidator checks Mermaid source syntax and manages any underlying runtime.
type MermaidSyntaxValidator interface {
	Validate(ctx context.Context, code string) (valid bool, reason string)
	Backend() string
	Close() error
}

// MermaidValidatorOptions controls backend selection for NewMermaidValidator.
type MermaidValidatorOptions struct {
	Mode         string        // "auto" (default) | "node" | "go"
	NodePath     string        // optional explicit path to node binary
	ValidatorDir string        // optional directory containing node_modules/mermaid and node_modules/dompurify
	Timeout      time.Duration // per-validation timeout (default 8s)
}

type goMermaidValidator struct{}

func (goMermaidValidator) Validate(_ context.Context, code string) (bool, string) {
	return ValidateMermaid(code)
}

func (goMermaidValidator) Backend() string {
	return MermaidBackendGo
}

func (goMermaidValidator) Close() error {
	return nil
}

// NewMermaidValidator creates a MermaidSyntaxValidator. In "auto" (default) and "node" modes,
// it prefers the lightweight Node mermaid.parse() subprocess when node + node_modules/mermaid
// + node_modules/dompurify are available, and gracefully falls back to the built-in Go checker.
func NewMermaidValidator(opts MermaidValidatorOptions) MermaidSyntaxValidator {
	mode := strings.ToLower(strings.TrimSpace(opts.Mode))
	if mode == "go" {
		return goMermaidValidator{}
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = defaultNodeValidateTimeout
	}
	nodeBin, dir, ok := DetectNodeMermaidEnv(opts.NodePath, opts.ValidatorDir)
	if !ok {
		return goMermaidValidator{}
	}
	return &nodeMermaidValidator{
		nodeBin: nodeBin,
		dir:     dir,
		timeout: timeout,
	}
}

// DetectNodeMermaidEnv locates a usable node binary and a directory holding both
// node_modules/mermaid/package.json and node_modules/dompurify/package.json.
func DetectNodeMermaidEnv(nodePath, validatorDir string) (resolvedNode, resolvedDir string, ok bool) {
	if strings.TrimSpace(nodePath) != "" {
		if p, err := exec.LookPath(strings.TrimSpace(nodePath)); err == nil {
			resolvedNode = p
		} else {
			return "", "", false
		}
	} else if p, err := exec.LookPath("node"); err == nil {
		resolvedNode = p
	} else {
		return "", "", false
	}

	candidates := make([]string, 0, 12)
	addCandidate := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		if strings.EqualFold(filepath.Base(p), "node_modules") {
			p = filepath.Dir(p)
		}
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		candidates = append(candidates, p)
	}

	addCandidate(validatorDir)
	addCandidate(os.Getenv("MARKDOCX_MERMAID_VALIDATOR_DIR"))
	if wd, err := os.Getwd(); err == nil {
		addCandidate(filepath.Join(wd, "frontend"))
		addCandidate(wd)
		addCandidate(filepath.Join(wd, "..", "frontend"))
		addCandidate(filepath.Join(wd, "..", "..", "frontend"))
	}
	if exe, err := os.Executable(); err == nil {
		exeDir := filepath.Dir(exe)
		addCandidate(filepath.Join(exeDir, "frontend"))
		addCandidate(filepath.Join(exeDir, "mermaid-validator"))
		addCandidate(exeDir)
	}

	seen := make(map[string]bool, len(candidates))
	for _, dir := range candidates {
		if seen[dir] {
			continue
		}
		seen[dir] = true
		if hasMermaidNodeModules(dir) {
			return resolvedNode, dir, true
		}
	}
	return "", "", false
}

func hasMermaidNodeModules(dir string) bool {
	if dir == "" {
		return false
	}
	mermaidPkg := filepath.Join(dir, "node_modules", "mermaid", "package.json")
	domPurifyPkg := filepath.Join(dir, "node_modules", "dompurify", "package.json")
	if _, err := os.Stat(mermaidPkg); err != nil {
		return false
	}
	if _, err := os.Stat(domPurifyPkg); err != nil {
		return false
	}
	return true
}

// nodeMermaidScript runs inside Node.js with cmd.Dir set to the directory containing
// node_modules/mermaid and node_modules/dompurify so ESM imports share the exact same
// DOMPurify singleton that mermaid imports internally.
const nodeMermaidScript = `
import readline from "node:readline";
import DOMPurify from "dompurify";

// Redirect non-error console output so stdout remains strictly JSON-lines.
const writeErr = (...args) => { process.stderr.write(args.map(String).join(" ") + "\n"); };
console.log = writeErr;
console.warn = writeErr;
console.info = writeErr;

if (typeof DOMPurify.addHook !== "function") {
  DOMPurify.addHook = () => {};
  DOMPurify.sanitize = (s) => s;
}

const { default: mermaid } = await import("mermaid");
mermaid.initialize({ startOnLoad: false, securityLevel: "strict" });

const rl = readline.createInterface({ input: process.stdin, crlfDelay: Infinity });
rl.on("close", () => process.exit(0));

for await (const line of rl) {
  if (!line.trim()) continue;
  let req;
  try {
    req = JSON.parse(line);
  } catch (e) {
    process.stdout.write(JSON.stringify({ id: 0, valid: false, error: "invalid request json" }) + "\n");
    continue;
  }
  const id = req.id || 0;
  const code = typeof req.code === "string" ? req.code : "";
  try {
    await mermaid.parse(code);
    process.stdout.write(JSON.stringify({ id, valid: true, error: "" }) + "\n");
  } catch (err) {
    const msg = err instanceof Error ? err.message : String(err);
    process.stdout.write(JSON.stringify({ id, valid: false, error: msg }) + "\n");
  }
}
`

type nodeValidateReq struct {
	ID   int64  `json:"id"`
	Code string `json:"code"`
}

type nodeValidateResp struct {
	ID    int64  `json:"id"`
	Valid bool   `json:"valid"`
	Error string `json:"error"`
}

type nodeMermaidValidator struct {
	nodeBin string
	dir     string
	timeout time.Duration

	mu     sync.Mutex
	closed bool
	nextID int64
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
	waitCh chan error
}

func (v *nodeMermaidValidator) Backend() string {
	return MermaidBackendNode
}

func (v *nodeMermaidValidator) Validate(ctx context.Context, code string) (bool, string) {
	trimmed := strings.TrimSpace(code)
	if trimmed == "" {
		return false, "Mermaid 内容为空"
	}

	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return ValidateMermaid(trimmed)
	}

	for attempt := 0; attempt < 2; attempt++ {
		if err := v.ensureStartedLocked(); err != nil {
			return ValidateMermaid(trimmed)
		}
		valid, errMsg, transportErr := v.roundTripLocked(ctx, trimmed)
		if transportErr == nil {
			if !valid {
				return false, formatMermaidParseError(errMsg)
			}
			return true, ""
		}
		v.stopLocked()
		if ctx.Err() != nil {
			return ValidateMermaid(trimmed)
		}
	}
	return ValidateMermaid(trimmed)
}

func (v *nodeMermaidValidator) ensureStartedLocked() error {
	if v.cmd != nil && v.stdin != nil && v.stdout != nil {
		return nil
	}
	cmd := exec.Command(v.nodeBin, "--input-type=module", "-e", nodeMermaidScript)
	cmd.Dir = v.dir
	cmd.Stderr = io.Discard

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdoutPipe.Close()
		return err
	}

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()

	v.cmd = cmd
	v.stdin = stdin
	v.stdout = bufio.NewReaderSize(stdoutPipe, 64*1024)
	v.waitCh = waitCh
	return nil
}

func (v *nodeMermaidValidator) roundTripLocked(ctx context.Context, code string) (valid bool, errMsg string, transportErr error) {
	v.nextID++
	reqID := v.nextID
	payload, err := json.Marshal(nodeValidateReq{ID: reqID, Code: code})
	if err != nil {
		return false, "", err
	}
	payload = append(payload, '\n')

	if _, err := v.stdin.Write(payload); err != nil {
		return false, "", err
	}

	type readResult struct {
		line string
		err  error
	}
	ch := make(chan readResult, 1)
	reader := v.stdout
	go func() {
		line, rerr := reader.ReadString('\n')
		ch <- readResult{line: line, err: rerr}
	}()

	timer := time.NewTimer(v.timeout)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		return false, "", ctx.Err()
	case <-timer.C:
		return false, "", fmt.Errorf("node mermaid.parse timeout after %s", v.timeout)
	case rr := <-ch:
		if rr.err != nil {
			return false, "", rr.err
		}
		var resp nodeValidateResp
		if err := json.Unmarshal([]byte(strings.TrimSpace(rr.line)), &resp); err != nil {
			return false, "", err
		}
		if resp.ID != reqID {
			return false, "", fmt.Errorf("mismatched response id: want %d got %d", reqID, resp.ID)
		}
		return resp.Valid, resp.Error, nil
	}
}

func (v *nodeMermaidValidator) stopLocked() {
	if v.stdin != nil {
		_ = v.stdin.Close()
		v.stdin = nil
	}
	cmd := v.cmd
	waitCh := v.waitCh
	v.cmd = nil
	v.stdout = nil
	v.waitCh = nil
	if cmd == nil {
		return
	}
	if waitCh == nil {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		return
	}
	select {
	case <-waitCh:
		return
	case <-time.After(1 * time.Second):
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		<-waitCh
	}
}

func (v *nodeMermaidValidator) Close() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.closed = true
	v.stopLocked()
	return nil
}

func formatMermaidParseError(raw string) string {
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")
	kept := make([]string, 0, 4)
	for _, l := range lines {
		t := strings.TrimSpace(l)
		if t == "" {
			continue
		}
		kept = append(kept, t)
		if len(kept) >= 4 {
			break
		}
	}
	msg := strings.Join(kept, "\n")
	if msg == "" {
		return "Mermaid 语法解析失败"
	}
	runes := []rune(msg)
	if len(runes) > 400 {
		return string(runes[:400]) + "..."
	}
	return msg
}
