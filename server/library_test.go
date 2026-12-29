package server_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"code-common/backend/testdb"
	"code-markdocx/config"
	"code-markdocx/models"
	"code-markdocx/pkg/vlm"
	"code-markdocx/server"
	"github.com/gin-gonic/gin"
)

func libraryRequest(t *testing.T, r *gin.Engine, token, method, path, body string, status int) []byte {
	t.Helper()
	req := httptest.NewRequest(method, "/api/"+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := serveAuthed(r, token, req)
	if rec.Code != status {
		t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body.String())
	}
	return rec.Body.Bytes()
}

func TestLibraryReuseAndIsolation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var calls atomic.Int32
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		if n == 3 {
			http.Error(w, "unavailable", 500)
			return
		}
		if err := json.NewEncoder(w).Encode(gin.H{"choices": []gin.H{{"message": gin.H{"content": fmt.Sprintf(`{"category":"uml_diagram","diagram_type":"sequence","mermaid_code":"sequenceDiagram\n A->>B: Version%d","confidence":"high"}`, n)}}}}); err != nil {
			t.Error(err)
		}
	}))
	defer upstream.Close()
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	cfg := config.DefaultConfig()
	cfg.Auth.JWTSecret = "library-test"
	cfg.VLM.Model = "model"
	cfg.VLM.BaseURL = upstream.URL
	dir := t.TempDir()
	db := testdb.SetupIsolatedDB(t, "markdocx", models.AllOwnModels()...)
	start := func() (*gin.Engine, *server.JobStore) {
		s, err := server.NewJobStore(db, server.StoreOptions{DataDir: dir, MaxRunningJobs: 1})
		if err != nil {
			t.Fatal(err)
		}
		r := gin.New()
		server.RegisterRoutes(r, server.NewHandlers(cfg, s, vlm.NewClient(vlm.ClientConfig{BaseURL: upstream.URL, Model: "model", Timeout: 5 * time.Second})))
		return r, s
	}
	r, store := start()
	t.Cleanup(store.Close)
	token := func(id uint, role string) string {
		return signTestJWT(t, cfg.Auth.JWTSecret, id, fmt.Sprintf("tester%d", id), "", "", []string{role}, time.Hour)
	}
	a, b, admin, super := token(1, "user"), token(2, "user"), token(3, "markdocx_admin"), token(4, "super_admin")
	first := uploadDocxAsUser(t, r, a, "first.docx")
	joined := uploadDocxAsUser(t, r, b, "second.docx")
	if first.ID == joined.ID || joined.Status != server.JobRunning {
		t.Fatal("应合并执行、独立登记")
	}
	if running, _, pending := store.LoadStats(); running != 1 || pending != 1 {
		t.Errorf("重复计算负载 %d %d", running, pending)
	}
	libraryRequest(t, r, a, "DELETE", "jobs/"+first.ID, "", 200)
	close(release)
	base := waitJobDoneWithToken(t, r, b, joined.ID)
	if calls.Load() != 1 || !strings.Contains(base.Markdown, "Version1") {
		t.Fatalf("未复用或误取消 %d %s", calls.Load(), base.Markdown)
	}
	libraryRequest(t, r, b, "PATCH", "jobs/"+joined.ID+"/images/img-001", `{"mermaid_code":"sequenceDiagram\n A->>B: Private"}`, 200)
	store.Close()
	r, store = start()
	defer store.Close()
	for _, tok := range []string{a, b} {
		hit := uploadDocxAsUser(t, r, tok, "copy.docx")
		if hit.Status != server.JobDone || hit.Markdown != base.Markdown || hit.Filename != "copy.docx" || hit.ID == joined.ID || calls.Load() != 1 {
			t.Fatalf("命中错误 %+v", hit)
		}
		libraryRequest(t, r, tok, "GET", "jobs/"+hit.ID+"/images/img-001", "", 200)
		libraryRequest(t, r, tok, "GET", "jobs/"+hit.ID+"/export?bundle=true", "", 200)
	}
	data := buildIntegrationDocx(t)
	id := fmt.Sprintf("%x", sha256.Sum256(data))
	orig := filepath.Join(dir, "documents", id[:2], id+".docx")
	if got, err := os.ReadFile(orig); err != nil || !bytes.Equal(got, data) {
		t.Fatalf("原件不一致 %v", err)
	}
	libraryRequest(t, r, admin, "GET", "jobs/"+joined.ID, "", 404)
	var doc struct{ Versions []struct{ ID string } }
	if err := json.Unmarshal(libraryRequest(t, r, admin, "GET", "admin/documents/"+id, "", 200), &doc); err != nil || len(doc.Versions) != 1 {
		t.Fatalf("查询版本 %v %+v", err, doc)
	}
	path := "admin/conversions/" + doc.Versions[0].ID
	for _, p := range []string{"admin/documents?q=second", "admin/documents/" + id, "admin/uploads?document_id=" + id, "admin/stats", path, path + "/images/img-001"} {
		libraryRequest(t, r, a, "GET", p, "", 403)
		libraryRequest(t, r, "", "GET", p, "", 401)
		for _, tok := range []string{admin, super} {
			out := string(libraryRequest(t, r, tok, "GET", p, "", 200))
			if strings.Contains(out, "Private") || (p == path && !strings.Contains(out, "Version1")) {
				t.Fatal(out)
			}
		}
	}
	libraryRequest(t, r, admin, "DELETE", path, "", 404)
	var stats map[string]int
	if err := json.Unmarshal(libraryRequest(t, r, admin, "GET", "admin/stats", "", 200), &stats); err != nil || stats["documents"] != 1 || stats["uploads"] != 4 || stats["hits"] != 2 || stats["joined"] != 1 || stats["conversions"] != 1 || stats["uploaded_bytes"] != 4*len(data) {
		t.Fatalf("统计错误 %v %+v", err, stats)
	}
	convert := func(opts map[string]string) server.JobDetail {
		j := uploadWithOptions(t, r, a, "force.docx", opts)
		return waitJobDoneWithToken(t, r, a, j.ID)
	}
	newer := convert(map[string]string{"force_reconvert": "true"})
	if !strings.Contains(newer.Markdown, "Version2") || convert(nil).Markdown != newer.Markdown {
		t.Fatal("强制更新失败")
	}
	if !strings.Contains(string(libraryRequest(t, r, admin, "GET", path, "", 200)), "Version1") {
		t.Fatal("旧版本被修改")
	}
	opts := map[string]string{"glossary": "custom", "keep_unconverted_originals": "true"}
	convert(opts)
	if again := convert(opts); !strings.Contains(again.Markdown, "Version4") {
		t.Fatalf("失败结果被复用: %s / %d", again.Markdown, calls.Load())
	}
	convert(map[string]string{"strip_toc": "false"})
	if calls.Load() != 5 {
		t.Fatalf("配置分离失败 %d", calls.Load())
	}
	if _, err := store.ReapExpiredOnce(time.Now().AddDate(0, 2, 0)); err != nil {
		t.Fatal(err)
	}
	if hit := uploadDocxAsUser(t, r, b, "fresh.docx"); hit.Markdown != newer.Markdown || calls.Load() != 5 {
		t.Fatal("个人清理影响标准结果")
	}
	if _, err := store.ReapExpiredOnce(time.Now().AddDate(2, 0, 0)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(orig); !os.IsNotExist(err) {
		t.Fatal("原件未清理")
	}
	libraryRequest(t, r, admin, "GET", path, "", 404)
}

func TestLibrarySynchronousVersionsAndRetention(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := config.DefaultConfig()
	cfg.Auth.JWTSecret = "sync-convert"
	db := testdb.SetupIsolatedDB(t, "markdocx", models.AllOwnModels()...)
	dir := t.TempDir()
	store, err := server.NewJobStore(db, server.StoreOptions{DataDir: dir, AssetRetentionDays: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	r := gin.New()
	server.RegisterRoutes(r, server.NewHandlers(cfg, store, nil))
	tok := signTestJWT(t, cfg.Auth.JWTSecret, 15, "user", "", "", []string{"user"}, time.Hour)
	adm := signTestJWT(t, cfg.Auth.JWTSecret, 16, "admin", "", "", []string{"markdocx_admin"}, time.Hour)
	opts := map[string]string{"skip_vlm": "true", "keep_unconverted_originals": "true"}
	one := uploadWithOptions(t, r, tok, "one.docx", opts)
	two := uploadWithOptions(t, r, tok, "two.docx", opts)
	if one.ID == two.ID || one.Status != server.JobDone || one.Markdown != two.Markdown || !strings.Contains(two.Markdown, "assets/") {
		t.Fatal("同步转换工作副本异常")
	}
	id := fmt.Sprintf("%x", sha256.Sum256(buildIntegrationDocx(t)))
	var listing struct {
		Total int
		Items []struct {
			ID, Filename             string
			Users, Uploads, Versions int
		}
	}
	if err := json.Unmarshal(libraryRequest(t, r, adm, "GET", "admin/documents?q=two", "", 200), &listing); err != nil {
		t.Fatal(err)
	}
	if listing.Total != 1 || len(listing.Items) != 1 || listing.Items[0].Users != 1 || listing.Items[0].Uploads != 2 || listing.Items[0].Versions != 1 || listing.Items[0].ID != id || listing.Items[0].Filename != "one.docx" {
		t.Fatalf("原件列表错误 %+v", listing)
	}
	var history struct {
		Total int
		Items []struct{ Filename, Mode string }
	}
	if err := json.Unmarshal(libraryRequest(t, r, adm, "GET", "admin/uploads?page_size=1&document_id="+id, "", 200), &history); err != nil || history.Total != 2 || len(history.Items) != 1 || history.Items[0].Mode != "hit" || history.Items[0].Filename != "two.docx" {
		t.Fatalf("上传记录错误 %v %+v", err, history)
	}
	if n, err := store.ReapExpiredOnce(time.Now().AddDate(0, 0, 2)); err != nil || n != 0 {
		t.Fatalf("提前清理 %d %v", n, err)
	}
	libraryRequest(t, r, adm, "GET", "admin/documents/"+id, "", 200)
	var version models.MarkdocxConversion
	if err := db.First(&version).Error; err != nil {
		t.Fatal(err)
	}
	stat := func(path string) os.FileInfo {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return fi
	}
	file := filepath.Join("images", one.Images[0].AssetFilename)
	if !os.SameFile(stat(filepath.Join(dir, "jobs", one.ID, file)), stat(filepath.Join(dir, "jobs", two.ID, file))) {
		t.Fatal("图片未复用")
	}
	if err := os.Remove(filepath.Join(dir, "conversions", version.ID, file)); err != nil {
		t.Fatal(err)
	}
	three := uploadWithOptions(t, r, tok, "three.docx", opts)
	libraryRequest(t, r, tok, "GET", "jobs/"+three.ID+"/images/img-001", "", 200)
	libraryRequest(t, r, tok, "GET", "jobs/"+one.ID+"/images/img-001", "", 200)
	for _, j := range []server.JobDetail{one, two, three} {
		libraryRequest(t, r, tok, "DELETE", "jobs/"+j.ID, "", 200)
	}
	if n, err := store.ReapExpiredOnce(time.Now().AddDate(0, 0, 2)); err != nil || n != 0 {
		t.Fatalf("无个人任务时清理异常 %d %v", n, err)
	}
	libraryRequest(t, r, adm, "GET", "admin/documents/"+id, "", 404)
}

func TestLibraryPersistedLegacyJob(t *testing.T) {
	db := testdb.SetupIsolatedDB(t, "markdocx", models.AllOwnModels()...)
	row := models.MarkdocxJob{ID: "legacy", OwnerUserID: 9, Filename: "legacy.docx", Status: "done", ExpiresAt: time.Now().Add(time.Hour)}
	if err := db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	for _, column := range []string{"DocumentID", "ConversionID"} {
		if err := db.Migrator().DropColumn(&row, column); err != nil {
			t.Fatal(err)
		}
	}
	if err := models.SetupWithDB(db); err != nil {
		t.Fatal(err)
	}
	store, err := server.NewJobStore(db, server.StoreOptions{DataDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	r := gin.New()
	cfg := config.DefaultConfig()
	cfg.Auth.JWTSecret = "legacy"
	server.RegisterRoutes(r, server.NewHandlers(cfg, store, nil))
	admin := signTestJWT(t, "legacy", 12, "admin", "", "", []string{"super_admin"}, time.Hour)
	data := libraryRequest(t, r, admin, "GET", "admin/uploads?q=legacy", "", 200)
	if !bytes.Contains(data, []byte(`"mode":"legacy"`)) {
		t.Fatal(string(data))
	}
	if _, err := store.GetDetail(9, row.ID); err != nil {
		t.Fatal(err)
	}
}

func TestAdminDocumentReconvertAndJobReconvert(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			http.Error(w, "temporary upstream failure", http.StatusInternalServerError)
			return
		}
		if err := json.NewEncoder(w).Encode(gin.H{
			"choices": []gin.H{
				{"message": gin.H{
					"content": fmt.Sprintf(`{"category":"uml_diagram","diagram_type":"sequence","mermaid_code":"sequenceDiagram\n  A->>B: Reconv%d","confidence":"high"}`, n),
				}},
			},
		}); err != nil {
			t.Error(err)
		}
	}))
	defer upstream.Close()

	cfg := config.DefaultConfig()
	cfg.Auth.JWTSecret = "reconvert-test"
	cfg.VLM.Model = "mock-vl"
	cfg.VLM.BaseURL = upstream.URL
	cfg.Convert.MermaidValidator = "go"

	dir := t.TempDir()
	db := testdb.SetupIsolatedDB(t, "markdocx", models.AllOwnModels()...)
	store, err := server.NewJobStore(db, server.StoreOptions{DataDir: dir, MaxRunningJobs: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	h := server.NewHandlers(cfg, store, vlm.NewClient(vlm.ClientConfig{
		BaseURL: upstream.URL,
		Model:   "mock-vl",
		Timeout: 5 * time.Second,
	}))
	defer func() { _ = h.Close() }()
	r := gin.New()
	server.RegisterRoutes(r, h)

	token := func(id uint, role string) string {
		return signTestJWT(t, cfg.Auth.JWTSecret, id, fmt.Sprintf("u%d", id), "", "", []string{role}, time.Hour)
	}
	userA, userB := token(21, "user"), token(22, "user")
	admin, super := token(23, "markdocx_admin"), token(24, "super_admin")

	// Insert a legacy job with no document_id to verify 400 on /jobs/:id/reconvert.
	legacy := models.MarkdocxJob{
		ID:          "legacy-no-orig",
		OwnerUserID: 21,
		Filename:    "legacy.docx",
		Status:      "failed",
		ExpiresAt:   time.Now().Add(time.Hour),
	}
	if err := db.Create(&legacy).Error; err != nil {
		t.Fatal(err)
	}
	libraryRequest(t, r, userA, "POST", "jobs/legacy-no-orig/reconvert", "", http.StatusBadRequest)

	// Upload initial document with custom glossary and strip_toc=false; first upstream call fails -> partial.
	first := uploadWithOptions(t, r, userA, "spec.docx", map[string]string{
		"glossary":  "GW=网关",
		"strip_toc": "false",
	})
	firstDone := waitJobDoneWithToken(t, r, userA, first.ID)
	if firstDone.DocumentID == "" {
		t.Fatalf("expected document_id populated on JobDetail")
	}
	docID := firstDone.DocumentID

	// RBAC: unauthenticated 401 & regular user 403 on admin reconvert.
	libraryRequest(t, r, "", "POST", "admin/documents/"+docID+"/reconvert", "", http.StatusUnauthorized)
	libraryRequest(t, r, userA, "POST", "admin/documents/"+docID+"/reconvert", "", http.StatusForbidden)

	// Verify latest_status exposed on GET /api/admin/documents.
	var listResp struct {
		Items []struct {
			ID           string `json:"id"`
			LatestStatus string `json:"latest_status"`
			Versions     int64  `json:"versions"`
		} `json:"items"`
	}
	if err := json.Unmarshal(libraryRequest(t, r, admin, "GET", "admin/documents", "", http.StatusOK), &listResp); err != nil {
		t.Fatal(err)
	}
	if len(listResp.Items) != 1 || listResp.Items[0].ID != docID || listResp.Items[0].LatestStatus != "partial" {
		t.Fatalf("unexpected documents list: %+v", listResp)
	}

	// Unknown document_id -> 404.
	libraryRequest(t, r, admin, "POST", "admin/documents/"+strings.Repeat("0", 64)+"/reconvert", "", http.StatusNotFound)

	// Cross-document conversion_id -> 404.
	libraryRequest(t, r, admin, "POST", "admin/documents/"+docID+"/reconvert", `{"conversion_id":"nonexistent-conv"}`, http.StatusNotFound)

	// Admin reconvert with empty body inherits latest options & glossary, creates new version, keeps old version.
	var admResp1 struct {
		Job          server.JobDetail `json:"job"`
		DocumentID   string           `json:"document_id"`
		ConversionID string           `json:"conversion_id"`
		Mode         string           `json:"mode"`
	}
	raw1 := libraryRequest(t, r, admin, "POST", "admin/documents/"+docID+"/reconvert", "", http.StatusCreated)
	if err := json.Unmarshal(raw1, &admResp1); err != nil {
		t.Fatal(err)
	}
	if admResp1.DocumentID != docID || admResp1.Mode != "forced" || admResp1.Job.GlossaryHints != "GW=网关" || admResp1.Job.Options.StripTOC {
		t.Fatalf("expected inherited options/glossary and forced mode, got %+v", admResp1)
	}
	done1 := waitJobDoneWithToken(t, r, admin, admResp1.Job.ID)
	if !strings.Contains(done1.Markdown, "Reconv2") {
		t.Fatalf("expected Reconv2 in reconverted markdown:\n%s", done1.Markdown)
	}

	// Super admin reconvert with explicit conversion_id & custom options override.
	raw2 := libraryRequest(t, r, super, "POST", "admin/documents/"+docID+"/reconvert",
		fmt.Sprintf(`{"conversion_id":%q,"filename":"override.docx","options":{"strip_toc":true,"strip_cover":false,"strip_revision_table":true,"skip_vlm":false}}`, admResp1.ConversionID),
		http.StatusCreated)
	var admResp2 struct {
		Job server.JobDetail `json:"job"`
	}
	if err := json.Unmarshal(raw2, &admResp2); err != nil {
		t.Fatal(err)
	}
	if admResp2.Job.Filename != "override.docx" || !admResp2.Job.Options.StripTOC {
		t.Fatalf("expected overridden filename and strip_toc, got %+v", admResp2.Job)
	}
	done2 := waitJobDoneWithToken(t, r, super, admResp2.Job.ID)
	if !strings.Contains(done2.Markdown, "Reconv3") {
		t.Fatalf("expected Reconv3 in markdown:\n%s", done2.Markdown)
	}

	// Verify latest_status is now done and versions count is 3.
	if err := json.Unmarshal(libraryRequest(t, r, admin, "GET", "admin/documents", "", http.StatusOK), &listResp); err != nil {
		t.Fatal(err)
	}
	if listResp.Items[0].LatestStatus != "done" || listResp.Items[0].Versions != 3 {
		t.Fatalf("expected latest_status=done versions=3, got %+v", listResp.Items[0])
	}

	// Subsequent matching upload by userA reuses the latest version (Reconv2 for strip_toc=false).
	hit := uploadWithOptions(t, r, userA, "again.docx", map[string]string{
		"glossary":  "GW=网关",
		"strip_toc": "false",
	})
	if hit.Status != server.JobDone || !strings.Contains(hit.Markdown, "Reconv2") {
		t.Fatalf("expected cache hit on Reconv2, got status=%s md=%s", hit.Status, hit.Markdown)
	}

	// User job reconvert: IDOR rejected (404), owner succeeds (201).
	libraryRequest(t, r, userB, "POST", "jobs/"+first.ID+"/reconvert", "", http.StatusNotFound)
	var userReconv server.JobDetail
	if err := json.Unmarshal(libraryRequest(t, r, userA, "POST", "jobs/"+first.ID+"/reconvert", "", http.StatusCreated), &userReconv); err != nil {
		t.Fatal(err)
	}
	userReconvDone := waitJobDoneWithToken(t, r, userA, userReconv.ID)
	if !strings.Contains(userReconvDone.Markdown, "Reconv4") {
		t.Fatalf("expected Reconv4 from user reconvert, got:\n%s", userReconvDone.Markdown)
	}

	// Corrupted original file -> 409 Conflict; deleted original -> 404 NotFound.
	origPath := filepath.Join(dir, "documents", docID[:2], docID+".docx")
	if err := os.WriteFile(origPath, []byte("corrupted"), 0600); err != nil {
		t.Fatal(err)
	}
	libraryRequest(t, r, admin, "POST", "admin/documents/"+docID+"/reconvert", "", http.StatusConflict)
	if err := os.Remove(origPath); err != nil {
		t.Fatal(err)
	}
	libraryRequest(t, r, admin, "POST", "admin/documents/"+docID+"/reconvert", "", http.StatusNotFound)
}
