package imgprep

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"code-markdocx/pkg/pathutil"
)

var sofficeMu sync.Mutex

func IsVectorFormat(ext string, raw []byte) bool {
	e := strings.ToLower(strings.TrimSpace(ext))
	if e == ".emf" || e == ".wmf" {
		return true
	}
	// WMF Aldus Placeable Header: D7 CD C6 9A
	if len(raw) >= 4 && raw[0] == 0xD7 && raw[1] == 0xCD && raw[2] == 0xC6 && raw[3] == 0x9A {
		return true
	}
	return false
}

func DetectSoffice(configuredPath string) string {
	if p := strings.TrimSpace(configuredPath); p != "" {
		if info, err := os.Stat(p); err == nil && !info.IsDir() {
			return p
		}
	}
	if p, err := exec.LookPath("soffice"); err == nil {
		return p
	}
	return ""
}

func ConvertVectorToPNG(sofficePath, ext string, raw []byte) ([]byte, error) {
	if sofficePath == "" {
		return nil, fmt.Errorf("soffice not available")
	}
	if ext == "" {
		ext = ".emf"
	}

	sofficeMu.Lock()
	defer sofficeMu.Unlock()

	tmpDir, err := os.MkdirTemp("", "markdocx-vec-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmpDir)

	profileDir := filepath.Join(tmpDir, "lo_profile")
	if err := os.MkdirAll(profileDir, 0700); err != nil {
		return nil, err
	}
	inPath := filepath.Join(tmpDir, "diagram"+ext)
	if err := os.WriteFile(inPath, raw, 0600); err != nil {
		return nil, err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var stderr bytes.Buffer
	cmd := exec.CommandContext(
		ctx,
		sofficePath,
		"--headless",
		"-env:UserInstallation="+pathutil.ToFileURI(profileDir),
		"--convert-to", "png",
		"--outdir", tmpDir,
		inPath,
	)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
	}

	outPath := filepath.Join(tmpDir, "diagram.png")
	pngBytes, err := os.ReadFile(outPath)
	if err != nil {
		return nil, fmt.Errorf("read converted png: %w", err)
	}
	return pngBytes, nil
}

// ConvertOfficeDoc converts a legacy Office file (.doc / .xls) to a modern OOXML format
// (docx / xlsx) via LibreOffice soffice headless mode. The source file is staged under an
// ASCII temp filename to avoid Windows trailing-space, CJK, and parenthesis issues.
func ConvertOfficeDoc(sofficePath, srcPath, targetFormat, outDir string) (string, error) {
	if strings.TrimSpace(sofficePath) == "" {
		return "", fmt.Errorf("soffice not available: 需人工预转换为 .%s", targetFormat)
	}
	targetFormat = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(targetFormat), "."))
	if targetFormat != "docx" && targetFormat != "xlsx" {
		return "", fmt.Errorf("unsupported soffice target format: %s", targetFormat)
	}

	srcData, err := pathutil.ReadFileSafe(srcPath)
	if err != nil {
		return "", fmt.Errorf("read source file: %w", err)
	}
	if len(srcData) == 0 {
		return "", fmt.Errorf("empty source file (0 bytes): %s", srcPath)
	}

	sofficeMu.Lock()
	defer sofficeMu.Unlock()

	tmpDir, err := os.MkdirTemp("", "markdocx-conv-*")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmpDir)

	profileDir := filepath.Join(tmpDir, "lo_profile")
	if err := os.MkdirAll(profileDir, 0700); err != nil {
		return "", err
	}

	srcExt := strings.ToLower(filepath.Ext(srcPath))
	if srcExt == "" {
		if targetFormat == "xlsx" {
			srcExt = ".xls"
		} else {
			srcExt = ".doc"
		}
	}
	stagedIn := filepath.Join(tmpDir, "input"+srcExt)
	if err := os.WriteFile(stagedIn, srcData, 0600); err != nil {
		return "", err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	var stderr bytes.Buffer
	cmd := exec.CommandContext(
		ctx,
		sofficePath,
		"--headless",
		"-env:UserInstallation="+pathutil.ToFileURI(profileDir),
		"--convert-to", targetFormat,
		"--outdir", tmpDir,
		stagedIn,
	)
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("soffice convert-to %s failed (%w): %s", targetFormat, err, strings.TrimSpace(stderr.String()))
	}

	convertedTmp := filepath.Join(tmpDir, "input."+targetFormat)
	outBytes, err := os.ReadFile(convertedTmp)
	if err != nil {
		return "", fmt.Errorf("soffice output missing (%s): %w", convertedTmp, err)
	}

	if err := os.MkdirAll(outDir, 0755); err != nil {
		return "", err
	}
	dest := filepath.Join(outDir, "converted."+targetFormat)
	if err := pathutil.WriteFileAtomic(dest, outBytes, 0644); err != nil {
		return "", err
	}
	return dest, nil
}
