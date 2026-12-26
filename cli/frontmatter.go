package cli

import (
	"flag"
	"fmt"
	iofs "io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"code-markdocx/pkg/frontmatter"
	"code-markdocx/pkg/nameutil"
	"code-markdocx/pkg/pathutil"
)

func RunFrontmatter(args []string) int {
	fs := flag.NewFlagSet("frontmatter", flag.ContinueOnError)
	tplPath := fs.String("template", "", "Frontmatter 模板 YAML 路径（留空使用内置默认模板）")
	inPath := fs.String("in", "", "目标 Markdown 文件或目录（必填）")
	overwrite := fs.Bool("overwrite", false, "覆盖/合并更新已有 Frontmatter")
	forceDate := fs.Bool("force-date", false, "覆盖时强制刷新 converted_at")
	sourcePath := fs.String("source-path", "", "可选 source_path 字段")
	targetRepo := fs.String("target-repo", "", "可选 target_repo 字段")
	docType := fs.String("doc-type", "", "可选 doc_type 字段")
	layer := fs.String("layer", "", "可选 layer 字段")
	tagsRaw := fs.String("tags", "", "可选逗号分隔 tags")

	if err := fs.Parse(args); err != nil {
		return 2
	}
	if strings.TrimSpace(*inPath) == "" {
		fmt.Fprintln(os.Stderr, "用法: code-markdocx-server frontmatter --in <file.md|dir> [--template tpl.yaml] [--overwrite]")
		fs.PrintDefaults()
		return 2
	}

	tpl, err := frontmatter.LoadTemplate(*tplPath)
	if err != nil {
		printErr("加载模板失败: %v", err)
		return 2
	}

	info, err := pathutil.StatSafe(*inPath)
	if err != nil {
		printErr("访问输入路径失败: %v", err)
		return 2
	}

	var files []string
	if info.IsDir() {
		err = filepath.WalkDir(*inPath, func(p string, d iofs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() && strings.EqualFold(filepath.Ext(p), ".md") {
				files = append(files, p)
			}
			return nil
		})
		if err != nil {
			printErr("遍历目录失败: %v", err)
			return 1
		}
	} else {
		files = []string{*inPath}
	}

	var tags []string
	for _, t := range strings.Split(*tagsRaw, ",") {
		if s := strings.TrimSpace(t); s != "" {
			tags = append(tags, s)
		}
	}
	today := time.Now().Format("2006-01-02")

	var injected, updated, skipped int
	for _, f := range files {
		raw, err := pathutil.ReadFileSafe(f)
		if err != nil {
			printErr("读取 %s 失败: %v", f, err)
			return 1
		}
		norm := nameutil.NormalizeFilename(f, nil)
		sp := *sourcePath
		if sp == "" {
			sp = f
		}
		out, st, err := frontmatter.Inject(string(raw), tpl, frontmatter.Vars{
			Title:         "", // fallback to H1
			SourcePath:    sp,
			SourceVersion: strings.Join(norm.Versions, "_"),
			TargetRepo:    *targetRepo,
			DocType:       *docType,
			Layer:         *layer,
			ConvertedAt:   today,
			ConvertedBy:   programVersion(),
			Tags:          tags,
		}, frontmatter.InjectOptions{
			Overwrite: *overwrite,
			ForceDate: *forceDate,
		})
		if err != nil {
			printErr("处理 %s 失败: %v", f, err)
			return 1
		}
		switch st {
		case "injected":
			injected++
		case "updated":
			updated++
		default:
			skipped++
			continue
		}
		if err := pathutil.WriteFileAtomic(f, []byte(out), 0644); err != nil {
			printErr("写入 %s 失败: %v", f, err)
			return 1
		}
	}
	fmt.Fprintf(os.Stderr, "Frontmatter 处理完成: injected=%d updated=%d skipped=%d\n", injected, updated, skipped)
	return 0
}
