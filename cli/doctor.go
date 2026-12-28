package cli

import (
	"archive/zip"
	"bytes"
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"code-markdocx/pkg/batch"
	"code-markdocx/pkg/imgprep"
	"code-markdocx/pkg/mdpolish"
	"code-markdocx/pkg/pathutil"
)

func RunDoctor(args []string) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	cfgPath := fs.String("config", "config.yaml", "配置文件路径")
	outDir := fs.String("out-dir", "", "可选输出目录可写性检查路径（默认系统临时目录）")
	skipVLM := fs.Bool("skip-vlm", false, "跳过 VLM 网关连通性探测")

	if err := fs.Parse(args); err != nil {
		return 2
	}

	cfg, err := loadCLIConfig(fs, *cfgPath)
	if err != nil {
		printErr("[FAIL] config: %v", err)
		return 2
	}
	fmt.Printf("[OK]   config: 已加载 (%s)\n", *cfgPath)

	failed := false

	// 1. VLM ping
	if *skipVLM {
		fmt.Println("[SKIP] vlm: 已跳过 (--skip-vlm)")
	} else if !cfg.VLM.IsConfigured() {
		fmt.Println("[WARN] vlm: 未配置有效 base_url/api_key/model")
	} else {
		client := buildVLMClient(cfg, "", 1, nil)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		err := client.Ping(ctx)
		cancel()
		if err != nil {
			fmt.Printf("[FAIL] vlm: 网关连通失败 (%v)\n", err)
			failed = true
		} else {
			fmt.Printf("[OK]   vlm: 网关连通正常 (model=%s)\n", cfg.VLM.Model)
		}
	}

	// 2. LibreOffice soffice probe
	if soffice := imgprep.DetectSoffice(cfg.Convert.SofficePath); soffice != "" {
		fmt.Printf("[OK]   soffice: %s\n", soffice)
	} else {
		fmt.Println("[WARN] soffice: 未检测到（EMF/WMF 矢量图与 .doc/.xls 预转换不可用）")
	}

	// 2.5. Mermaid syntax validator probe
	if nodeBin, valDir, ok := mdpolish.DetectNodeMermaidEnv("", cfg.Convert.MermaidValidatorDir); ok && cfg.Convert.MermaidValidator != "go" {
		mv := buildMermaidValidator(cfg)
		vOK, vErr := mv.Validate(context.Background(), "flowchart TD\n  A[\"ok\"] --> B[\"done\"]")
		_ = mv.Close()
		if vOK {
			fmt.Printf("[OK]   mermaid_validator: node-mermaid (node=%s, dir=%s)\n", nodeBin, valDir)
		} else {
			fmt.Printf("[WARN] mermaid_validator: node-mermaid 探测异常 (%s)，将回退内置 Go 校验\n", vErr)
		}
	} else {
		fmt.Println("[WARN] mermaid_validator: go-builtin（未检测到 Node/mermaid，使用内置 Go 规则校验）")
	}

	// 3. Output directory writability probe
	checkDir := *outDir
	if checkDir == "" {
		checkDir = os.TempDir()
	}
	probeFile := filepath.Join(checkDir, fmt.Sprintf(".markdocx-doctor-%d", time.Now().UnixNano()))
	if err := os.MkdirAll(checkDir, 0755); err != nil {
		fmt.Printf("[FAIL] output_dir: 无法创建目录 %s (%v)\n", checkDir, err)
		failed = true
	} else if err := os.WriteFile(probeFile, []byte("ok"), 0644); err != nil {
		fmt.Printf("[FAIL] output_dir: 目录不可写 %s (%v)\n", checkDir, err)
		failed = true
	} else {
		_ = os.Remove(probeFile)
		fmt.Printf("[OK]   output_dir: 可写 (%s)\n", checkDir)
		if freeBytes, derr := pathutil.FreeDiskBytes(checkDir); derr != nil {
			fmt.Printf("[WARN] disk_free: 无法读取可用空间 (%v)\n", derr)
		} else {
			gb := float64(freeBytes) / (1024 * 1024 * 1024)
			if freeBytes < 1<<30 {
				fmt.Printf("[WARN] disk_free: 可用空间不足 1 GB (%.2f GB)\n", gb)
			} else {
				fmt.Printf("[OK]   disk_free: %.2f GB 可用\n", gb)
			}
		}
	}

	// 4. Built-in sample .docx dry-run conversion
	tmpDir, err := os.MkdirTemp("", "markdocx-doctor-*")
	if err != nil {
		fmt.Printf("[FAIL] sample_convert: 创建临时目录失败 (%v)\n", err)
		failed = true
	} else {
		defer os.RemoveAll(tmpDir)
		sampleDocx := filepath.Join(tmpDir, "sample.docx")
		sampleMD := filepath.Join(tmpDir, "sample.md")
		if err := os.WriteFile(sampleDocx, buildDoctorSampleDocx(), 0644); err != nil {
			fmt.Printf("[FAIL] sample_convert: 写入样例失败 (%v)\n", err)
			failed = true
		} else if _, err := batch.ConvertSingle(context.Background(), batch.SingleConvertOptions{
			InputPath:  sampleDocx,
			OutputPath: sampleMD,
			NoVLM:      true,
		}); err != nil {
			fmt.Printf("[FAIL] sample_convert: 试转失败 (%v)\n", err)
			failed = true
		} else {
			fmt.Println("[OK]   sample_convert: 内置样例 .docx 试转通过")
		}
	}

	if failed {
		return 1
	}
	return 0
}

func buildDoctorSampleDocx() []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	entries := map[string]string{
		"word/styles.xml":   `<?xml version="1.0" encoding="UTF-8"?><w:styles xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:style w:type="paragraph" w:styleId="Heading1"><w:name w:val="heading 1"/><w:pPr><w:outlineLvl w:val="0"/></w:pPr></w:style></w:styles>`,
		"word/document.xml": `<?xml version="1.0" encoding="UTF-8"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:pPr><w:pStyle w:val="Heading1"/></w:pPr><w:r><w:t>Doctor Probe</w:t></w:r></w:p><w:p><w:r><w:t>OK</w:t></w:r></w:p></w:body></w:document>`,
	}
	for k, v := range entries {
		w, _ := zw.Create(k)
		_, _ = w.Write([]byte(v))
	}
	_ = zw.Close()
	return buf.Bytes()
}
