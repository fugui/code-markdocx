package batch

import (
	"encoding/base64"
	"fmt"
	"html"
	"strings"

	"code-markdocx/pkg/imgprep"
	"code-markdocx/pkg/mdpolish"
	"code-markdocx/pkg/pathutil"
)

// BuildOfflineReviewHTML renders a self-contained side-by-side HTML review page
// comparing original prepared images with converted Mermaid/table/code outputs.
func BuildOfflineReviewHTML(title string, states []*mdpolish.ImageState, prepByID map[string]*imgprep.PreparedImage) string {
	var cards strings.Builder
	for _, st := range states {
		p := prepByID[st.ImageID]
		imgTag := "<em>无预览图</em>"
		if p != nil && len(p.PreparedData) > 0 {
			ct := p.PreparedCT
			if ct == "" {
				ct = "image/png"
			}
			imgTag = fmt.Sprintf(`<img src="data:%s;base64,%s" alt="%s" style="max-width:100%%;border:1px solid #cbd5e1;border-radius:6px"/>`,
				html.EscapeString(ct),
				base64.StdEncoding.EncodeToString(p.PreparedData),
				html.EscapeString(st.ImageID),
			)
		}
		right := ""
		if st.MermaidCode != "" {
			right = fmt.Sprintf(`<pre class="mermaid">%s</pre><details open><summary>Mermaid 源码</summary><pre><code>%s</code></pre></details>`,
				html.EscapeString(st.MermaidCode),
				html.EscapeString(st.MermaidCode),
			)
		} else if st.CodeContent != "" {
			right = fmt.Sprintf(`<pre><code>%s</code></pre>`, html.EscapeString(st.CodeContent))
		} else if st.MarkdownTable != "" {
			right = fmt.Sprintf(`<pre><code>%s</code></pre>`, html.EscapeString(st.MarkdownTable))
		} else {
			statusNote := st.SkipReason + st.VectorWarning + st.Error
			if st.KeepOriginal && st.AssetFilename != "" {
				statusNote = "已保留原图: assets/" + st.AssetFilename
			}
			right = fmt.Sprintf(`<p>状态：%s %s</p>`, html.EscapeString(string(st.Status)), html.EscapeString(statusNote))
		}
		cards.WriteString(fmt.Sprintf(`
<div class="card">
  <div class="meta"><strong>%s</strong> · %s · %s · %s</div>
  <div class="grid">
    <div>%s</div>
    <div>%s<p class="sum">%s</p></div>
  </div>
</div>`,
			html.EscapeString(st.ImageID),
			html.EscapeString(st.SectionPath),
			html.EscapeString(st.Caption),
			html.EscapeString(string(st.Status)),
			imgTag,
			right,
			html.EscapeString(st.Summary),
		))
	}
	return fmt.Sprintf(`<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><title>MarkDocx 图文对照 - %s</title>
<style>body{font-family:sans-serif;background:#f8fafc;color:#0f172a;margin:24px} .card{background:#fff;border:1px solid #e2e8f0;border-radius:8px;padding:16px;margin-bottom:16px} .meta{font-size:13px;color:#475569;margin-bottom:12px} .grid{display:grid;grid-template-columns:1fr 1fr;gap:16px} .sum{font-size:13px;color:#334155;background:#f1f5f9;padding:8px;border-radius:6px} pre{overflow:auto;background:#f8fafc;padding:8px;border-radius:6px}</style>
</head><body><h1>%s 图文转换对照</h1>%s</body></html>`,
		html.EscapeString(title), html.EscapeString(title), cards.String())
}

// WriteReviewIndex writes an index.html linking all per-document review pages.
func WriteReviewIndex(indexPath string, entries []ReportRow) error {
	var rows strings.Builder
	for _, e := range entries {
		link := html.EscapeString(e.ID + ".html")
		if e.Status == StateSkipped || e.Status == StateFailed {
			link = "-"
		} else {
			link = fmt.Sprintf(`<a href="%s">查看对照</a>`, link)
		}
		rows.WriteString(fmt.Sprintf(`<tr><td>%s</td><td>%s</td><td>%s</td><td>%s</td><td>%d/%d/%d</td><td>%s</td></tr>`,
			html.EscapeString(e.ID),
			html.EscapeString(e.Input),
			html.EscapeString(e.Output),
			html.EscapeString(e.Status),
			e.ImagesTotal, e.ImagesDone, e.ImagesFailed,
			link,
		))
	}
	doc := fmt.Sprintf(`<!doctype html>
<html lang="zh-CN"><head><meta charset="utf-8"><title>MarkDocx 批量转换审阅汇总</title>
<style>body{font-family:sans-serif;background:#f8fafc;color:#0f172a;margin:24px} table{border-collapse:collapse;width:100%%;background:#fff} th,td{border:1px solid #e2e8f0;padding:8px;text-align:left;font-size:13px} th{background:#f1f5f9}</style>
</head><body><h1>MarkDocx 批量转换审阅汇总</h1><table><thead><tr><th>ID</th><th>源文件</th><th>目标文件</th><th>状态</th><th>图片(总/成功/失败)</th><th>审阅</th></tr></thead><tbody>%s</tbody></table></body></html>`,
		rows.String())
	return pathutil.WriteFileAtomic(indexPath, []byte(doc), 0644)
}
