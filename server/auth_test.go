package server_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	commonAuth "code-common/backend/auth"
	commonModels "code-common/backend/models"
	"code-common/backend/testdb"
	"code-markdocx/config"
	"code-markdocx/models"
	"code-markdocx/pkg/vlm"
	"code-markdocx/server"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/bcrypt"
)

func signTestJWT(t *testing.T, secret string, userID uint, username, email, name string, roles []string, duration time.Duration) string {
	t.Helper()
	tok, err := commonAuth.GenerateTokenWithEmployeeID(
		userID,
		username,
		email,
		name,
		"E001",
		false,
		roles,
		secret,
		duration,
	)
	if err != nil {
		t.Fatalf("GenerateTokenWithEmployeeID: %v", err)
	}
	return tok
}

func setupAuthTestRouter(t *testing.T) (*gin.Engine, *config.Config, *server.JobStore) {
	t.Helper()
	gin.SetMode(gin.TestMode)

	vlmSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{
				{"message": map[string]string{
					"content": `{"category":"uml_diagram","diagram_type":"sequence","mermaid_code":"sequenceDiagram\n  A->>B: Ok","summary":"测试图","confidence":"high"}`,
				}},
			},
		})
	}))
	t.Cleanup(vlmSrv.Close)

	cfg := config.DefaultConfig()
	cfg.Auth.JWTSecret = "test-shared-jwt-secret-123456"
	cfg.Storage.DataDir = t.TempDir()
	cfg.VLM.BaseURL = vlmSrv.URL
	cfg.VLM.APIKey = "sk-mock"
	cfg.VLM.Model = "mock-vl"

	db := testdb.SetupIsolatedDB(t, "markdocx", models.AllOwnModels()...)
	store, err := server.NewJobStore(db, server.StoreOptions{
		DataDir:             cfg.Storage.DataDir,
		RetentionDays:       30,
		ReapIntervalMinutes: 60,
		MaxRunningJobs:      10,
		MaxRunningPerUser:   3,
		MaxJobsPerUser:      100,
		MaxStorageMBPerUser: 500,
		RefDocMaxBytes:      524288,
	})
	if err != nil {
		t.Fatalf("NewJobStore: %v", err)
	}
	t.Cleanup(store.Close)

	vlmClient := vlm.NewClient(vlm.ClientConfig{
		BaseURL: cfg.VLM.BaseURL,
		APIKey:  cfg.VLM.APIKey,
		Model:   cfg.VLM.Model,
		Timeout: 5 * time.Second,
	})

	r := gin.New()
	server.RegisterRoutes(r, server.NewHandlers(cfg, store, vlmClient).WithDB(db))
	return r, cfg, store
}

func uploadDocxAsUser(t *testing.T, r *gin.Engine, token, filename string) server.JobDetail {
	t.Helper()
	return uploadWithOptions(t, r, token, filename, nil)
}

func uploadWithOptions(t *testing.T, r *gin.Engine, token, filename string, opts map[string]string) server.JobDetail {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("file", filename)
	_, _ = fw.Write(buildIntegrationDocx(t))
	for k, v := range opts {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	_ = mw.Close()

	req := httptest.NewRequest(http.MethodPost, "/api/jobs", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("upload failed: %d %s", rec.Code, rec.Body.String())
	}
	var detail server.JobDetail
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode upload detail: %v", err)
	}
	return detail
}

func waitJobDoneWithToken(t *testing.T, r *gin.Engine, token, jobID string) server.JobDetail {
	t.Helper()
	var detail server.JobDetail
	for i := 0; i < 40; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/jobs/"+jobID, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code == http.StatusOK {
			_ = json.Unmarshal(rec.Body.Bytes(), &detail)
			if detail.Status == server.JobDone || detail.Status == server.JobFailed {
				return detail
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("job %s did not finish in time", jobID)
	return detail
}

func TestAuthRejectsMissingForgedAndWrongSecretTokens(t *testing.T) {
	r, cfg, _ := setupAuthTestRouter(t)

	// 1. 免密路由可正常访问
	for _, path := range []string{"/api/health", "/api/auth/config"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("expected public route %s to return 200, got %d: %s", path, rec.Code, rec.Body.String())
		}
	}

	// 构造未签名伪造 JWT（仅 Base64 Payload）、错签 JWT、过期 JWT、UserID=0 JWT
	forgedPayload := base64.RawURLEncoding.EncodeToString([]byte(`{"user_id":101,"username":"hacker"}`))
	forgedToken := "eyJhbGciOiJIUzI1NiJ9." + forgedPayload + ".fakesig"
	wrongSecretToken := signTestJWT(t, "wrong-secret", 101, "alice", "alice@example.com", "Alice", []string{"user"}, time.Hour)
	expiredToken := signTestJWT(t, cfg.Auth.JWTSecret, 101, "alice", "alice@example.com", "Alice", []string{"user"}, -time.Minute)
	zeroUserToken := signTestJWT(t, cfg.Auth.JWTSecret, 0, "ghost", "ghost@example.com", "Ghost", []string{"user"}, time.Hour)

	badTokens := []string{"", forgedToken, wrongSecretToken, expiredToken, zeroUserToken}
	protectedEndpoints := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/auth/me"},
		{http.MethodGet, "/api/jobs"},
		{http.MethodPost, "/api/jobs"},
		{http.MethodGet, "/api/jobs/some-id"},
		{http.MethodDelete, "/api/jobs/some-id"},
		{http.MethodPost, "/api/jobs/some-id/extend"},
		{http.MethodGet, "/api/jobs/some-id/images/img-001"},
		{http.MethodPatch, "/api/jobs/some-id/images/img-001"},
		{http.MethodPost, "/api/jobs/some-id/images/keep-originals"},
		{http.MethodPost, "/api/jobs/some-id/images/img-001/retry"},
		{http.MethodPost, "/api/jobs/some-id/layout-polish"},
		{http.MethodPost, "/api/jobs/some-id/layout-polish/revert"},
		{http.MethodGet, "/api/jobs/some-id/export"},
	}

	for _, ep := range protectedEndpoints {
		for _, tok := range badTokens {
			req := httptest.NewRequest(ep.method, ep.path, nil)
			if tok != "" {
				req.Header.Set("Authorization", "Bearer "+tok)
			}
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("%s %s with bad token expected 401, got %d: %s", ep.method, ep.path, rec.Code, rec.Body.String())
			}
		}
	}
}

func TestCrossUserIDORIsolationAcrossAllEndpoints(t *testing.T) {
	r, cfg, _ := setupAuthTestRouter(t)

	tokAlice := signTestJWT(t, cfg.Auth.JWTSecret, 101, "alice", "alice@example.com", "Alice", []string{"user"}, time.Hour)
	tokBob := signTestJWT(t, cfg.Auth.JWTSecret, 202, "bob", "bob@example.com", "Bob", []string{"user"}, time.Hour)
	tokAdmin := signTestJWT(t, cfg.Auth.JWTSecret, 999, "admin", "admin@example.com", "SuperAdmin", []string{"super_admin", "markdocx_admin"}, time.Hour)

	created := uploadDocxAsUser(t, r, tokAlice, "alice-secret.docx")
	waitJobDoneWithToken(t, r, tokAlice, created.ID)

	for _, otherTok := range []string{tokBob, tokAdmin} {
		// 列表只能看到自己的（空）
		listReq := httptest.NewRequest(http.MethodGet, "/api/jobs", nil)
		listReq.Header.Set("Authorization", "Bearer "+otherTok)
		listRec := httptest.NewRecorder()
		r.ServeHTTP(listRec, listReq)
		if listRec.Code != http.StatusOK {
			t.Fatalf("GET /api/jobs expected 200, got %d", listRec.Code)
		}
		var listBody server.JobListResult
		if err := json.Unmarshal(listRec.Body.Bytes(), &listBody); err != nil {
			t.Fatalf("decode list: %v", err)
		}
		if listBody.Total != 0 || len(listBody.Jobs) != 0 {
			t.Fatalf("expected 0 jobs for other user, got %+v", listBody)
		}

		// 所有单任务操作全部必须返回 404（不暴露任务存在）
		cases := []struct {
			method string
			path   string
			body   string
		}{
			{http.MethodGet, "/api/jobs/" + created.ID, ""},
			{http.MethodGet, "/api/jobs/" + created.ID + "/images/img-001", ""},
			{http.MethodPatch, "/api/jobs/" + created.ID + "/images/img-001", `{"summary":"tamper"}`},
			{http.MethodPost, "/api/jobs/" + created.ID + "/images/keep-originals", `{"keep_original":true}`},
			{http.MethodPost, "/api/jobs/" + created.ID + "/images/img-001/retry", `{"instruction":"hack"}`},
			{http.MethodPost, "/api/jobs/" + created.ID + "/layout-polish", ""},
			{http.MethodPost, "/api/jobs/" + created.ID + "/layout-polish/revert", ""},
			{http.MethodPost, "/api/jobs/" + created.ID + "/extend", ""},
			{http.MethodGet, "/api/jobs/" + created.ID + "/export", ""},
			{http.MethodGet, "/api/jobs/" + created.ID + "/export?split=true", ""},
			{http.MethodGet, "/api/jobs/" + created.ID + "/export?bundle=true", ""},
			{http.MethodDelete, "/api/jobs/" + created.ID, ""},
		}

		for _, tc := range cases {
			var bodyReader *strings.Reader
			if tc.body != "" {
				bodyReader = strings.NewReader(tc.body)
			} else {
				bodyReader = strings.NewReader("")
			}
			req := httptest.NewRequest(tc.method, tc.path, bodyReader)
			req.Header.Set("Authorization", "Bearer "+otherTok)
			if tc.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if rec.Code != http.StatusNotFound {
				t.Fatalf("IDOR breach or wrong status on %s %s: expected 404, got %d: %s", tc.method, tc.path, rec.Code, rec.Body.String())
			}
		}
	}

	// 验证 Alice 的任务完好无损
	getReq := httptest.NewRequest(http.MethodGet, "/api/jobs/"+created.ID, nil)
	getReq.Header.Set("Authorization", "Bearer "+tokAlice)
	getRec := httptest.NewRecorder()
	r.ServeHTTP(getRec, getReq)
	if getRec.Code != http.StatusOK {
		t.Fatalf("Alice should still access her job, got %d", getRec.Code)
	}
}

func TestListJobsPaginationSearchStatusQuotaAndExtend(t *testing.T) {
	r, cfg, _ := setupAuthTestRouter(t)
	tokAlice := signTestJWT(t, cfg.Auth.JWTSecret, 101, "alice", "alice@example.com", "Alice", []string{"user"}, time.Hour)

	j1 := uploadDocxAsUser(t, r, tokAlice, "订单架构设计.docx")
	j2 := uploadDocxAsUser(t, r, tokAlice, "支付网关说明.docx")
	waitJobDoneWithToken(t, r, tokAlice, j1.ID)
	waitJobDoneWithToken(t, r, tokAlice, j2.ID)

	// 搜索 + 分页
	req := httptest.NewRequest(http.MethodGet, "/api/jobs?page=1&page_size=15&q=%E6%94%AF%E4%BB%98&status=done", nil)
	req.Header.Set("Authorization", "Bearer "+tokAlice)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/jobs search expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
	var res server.JobListResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if res.Total != 1 || len(res.Jobs) != 1 || res.Jobs[0].Filename != "支付网关说明.docx" {
		t.Fatalf("unexpected search result: %+v", res)
	}
	if res.Quota.UsedJobs != 2 || res.Quota.MaxJobs != 100 || res.Quota.RetentionDays != 30 {
		t.Fatalf("unexpected quota: %+v", res.Quota)
	}

	// 顺延 30 天
	extReq := httptest.NewRequest(http.MethodPost, "/api/jobs/"+j1.ID+"/extend", nil)
	extReq.Header.Set("Authorization", "Bearer "+tokAlice)
	extRec := httptest.NewRecorder()
	r.ServeHTTP(extRec, extReq)
	if extRec.Code != http.StatusOK {
		t.Fatalf("POST /extend expected 200, got %d: %s", extRec.Code, extRec.Body.String())
	}
	var extResp struct {
		ID            string    `json:"id"`
		ExpiresAt     time.Time `json:"expires_at"`
		RetentionDays int       `json:"retention_days"`
	}
	_ = json.Unmarshal(extRec.Body.Bytes(), &extResp)
	if extResp.ID != j1.ID || extResp.RetentionDays != 30 || time.Until(extResp.ExpiresAt).Hours()/24 < 29.5 {
		t.Fatalf("unexpected extend resp: %+v", extResp)
	}

	// 私有缓存控制与 UTF-8 Content-Disposition 响应头
	imgReq := httptest.NewRequest(http.MethodGet, "/api/jobs/"+j1.ID+"/images/img-001", nil)
	imgReq.Header.Set("Authorization", "Bearer "+tokAlice)
	imgRec := httptest.NewRecorder()
	r.ServeHTTP(imgRec, imgReq)
	if imgRec.Code != http.StatusOK || imgRec.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("expected private no-store cache header on image, got %d %q", imgRec.Code, imgRec.Header().Get("Cache-Control"))
	}

	expReq := httptest.NewRequest(http.MethodGet, "/api/jobs/"+j1.ID+"/export", nil)
	expReq.Header.Set("Authorization", "Bearer "+tokAlice)
	expRec := httptest.NewRecorder()
	r.ServeHTTP(expRec, expReq)
	if expRec.Code != http.StatusOK || expRec.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("expected private no-store on export, got %d %q", expRec.Code, expRec.Header().Get("Cache-Control"))
	}
	if !strings.Contains(expRec.Header().Get("Content-Disposition"), "filename*=UTF-8''") {
		t.Fatalf("expected RFC 5987 filename*=UTF-8'' header, got %q", expRec.Header().Get("Content-Disposition"))
	}
	if !strings.Contains(expRec.Header().Get("Access-Control-Expose-Headers"), "Content-Disposition") {
		t.Fatalf("expected Access-Control-Expose-Headers to expose Content-Disposition")
	}
}

func TestHealthAndAuthMeEndpoints(t *testing.T) {
	r, cfg, _ := setupAuthTestRouter(t)
	tok := signTestJWT(t, cfg.Auth.JWTSecret, 303, "carol", "carol@example.com", "Carol", []string{"user"}, time.Hour)

	hReq := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	hRec := httptest.NewRecorder()
	r.ServeHTTP(hRec, hReq)
	if hRec.Code != http.StatusOK {
		t.Fatalf("GET /api/health expected 200, got %d", hRec.Code)
	}
	var hBody map[string]any
	_ = json.Unmarshal(hRec.Body.Bytes(), &hBody)
	if hBody["retention_days"] != float64(30) || hBody["auth_required"] != true {
		t.Fatalf("unexpected health response: %+v", hBody)
	}

	meReq := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	meReq.Header.Set("Authorization", "Bearer "+tok)
	meRec := httptest.NewRecorder()
	r.ServeHTTP(meRec, meReq)
	if meRec.Code != http.StatusOK {
		t.Fatalf("GET /api/auth/me expected 200, got %d: %s", meRec.Code, meRec.Body.String())
	}
	var meBody struct {
		UserID uint   `json:"user_id"`
		Email  string `json:"email"`
		Name   string `json:"name"`
	}
	_ = json.Unmarshal(meRec.Body.Bytes(), &meBody)
	if meBody.UserID != 303 || meBody.Email != "carol@example.com" || meBody.Name != "Carol" {
		t.Fatalf("unexpected /api/auth/me response: %+v", meBody)
	}
}

func TestStandaloneLoginFlowWhenDisabledAndEnabled(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db := testdb.SetupIsolatedDB(t, "markdocx", models.AllOwnModels()...)
	cfg := config.DefaultConfig()
	cfg.Auth.JWTSecret = "standalone-login-secret"
	cfg.Storage.DataDir = t.TempDir()

	store, err := server.NewJobStore(db, server.StoreOptions{DataDir: cfg.Storage.DataDir, RetentionDays: 30})
	if err != nil {
		t.Fatalf("NewJobStore: %v", err)
	}
	defer store.Close()

	// 1. 未开启 standalone_mode 时拒绝账密登录 (403)
	rDisabled := gin.New()
	server.RegisterRoutes(rDisabled, server.NewHandlers(cfg, store, nil).WithDB(db))
	loginReq1 := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"username":"alice","password":"pw"}`))
	loginReq1.Header.Set("Content-Type", "application/json")
	loginRec1 := httptest.NewRecorder()
	rDisabled.ServeHTTP(loginRec1, loginReq1)
	if loginRec1.Code != http.StatusForbidden {
		t.Fatalf("expected 403 when standalone login disabled, got %d", loginRec1.Code)
	}

	// 2. 开启 standalone_mode 且存在测试 users 表时可签发有效 JWT
	if err := db.AutoMigrate(&commonModels.User{}); err != nil {
		t.Fatalf("migrate test users table: %v", err)
	}
	hashed, _ := bcrypt.GenerateFromPassword([]byte("Passw0rd!"), bcrypt.MinCost)
	u := commonModels.User{
		Username: "alice",
		Email:    "alice@example.com",
		Name:     "Alice",
		Password: string(hashed),
		Roles:    []byte(`["user"]`),
		IsActive: true,
	}
	if err := db.Create(&u).Error; err != nil {
		t.Fatalf("seed user: %v", err)
	}

	cfg.Auth.StandaloneMode = true
	rEnabled := gin.New()
	server.RegisterRoutes(rEnabled, server.NewHandlers(cfg, store, nil).WithDB(db))

	loginReq2 := httptest.NewRequest(http.MethodPost, "/api/login", strings.NewReader(`{"email":"alice@example.com","password":"Passw0rd!"}`))
	loginReq2.Header.Set("Content-Type", "application/json")
	loginRec2 := httptest.NewRecorder()
	rEnabled.ServeHTTP(loginRec2, loginReq2)
	if loginRec2.Code != http.StatusOK {
		t.Fatalf("expected 200 on valid login, got %d: %s", loginRec2.Code, loginRec2.Body.String())
	}
	var loginResp struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(loginRec2.Body.Bytes(), &loginResp)
	if loginResp.Token == "" {
		t.Fatalf("expected non-empty jwt token")
	}

	meReq := httptest.NewRequest(http.MethodGet, "/api/auth/me", nil)
	meReq.Header.Set("Authorization", "Bearer "+loginResp.Token)
	meRec := httptest.NewRecorder()
	rEnabled.ServeHTTP(meRec, meReq)
	if meRec.Code != http.StatusOK {
		t.Fatalf("expected 200 on /api/auth/me with login token, got %d", meRec.Code)
	}
}
