package main

import (
	"context"
	"embed"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	commonAudit "code-common/backend/audit"
	"code-common/backend/configutil"
	commonModels "code-common/backend/models"
	commonServer "code-common/backend/server"
	commonVersion "code-common/backend/version"
	"code-markdocx/cli"
	"code-markdocx/config"
	"code-markdocx/models"
	"code-markdocx/pkg/mdpolish"
	"code-markdocx/pkg/vlm"
	"code-markdocx/server"

	"github.com/gin-gonic/gin"
)

//go:embed all:frontend/dist
var frontendFS embed.FS

func securityHeadersMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		c.Writer.Header().Set("X-Content-Type-Options", "nosniff")
		c.Writer.Header().Set("X-Frame-Options", "SAMEORIGIN")
		c.Writer.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		c.Next()
	}
}

func main() {
	config.AppVersion = commonVersion.Short()

	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "convert":
			os.Exit(cli.RunConvert(os.Args[2:]))
		case "batch":
			os.Exit(cli.RunBatch(os.Args[2:]))
		case "frontmatter":
			os.Exit(cli.RunFrontmatter(os.Args[2:]))
		case "verify":
			os.Exit(cli.RunVerify(os.Args[2:]))
		case "doctor":
			os.Exit(cli.RunDoctor(os.Args[2:]))
		case "normalize-name":
			os.Exit(cli.RunNormalizeName(os.Args[2:]))
		case "version":
			commonVersion.PrintCLI(config.ServiceName)
			return
		case "serve":
			os.Args = append([]string{os.Args[0]}, os.Args[2:]...)
		}
	}

	configPath := flag.String("config", "config.yaml", "配置文件路径")
	showVersion := flag.Bool("version", false, "显示版本信息并退出")
	flag.Parse()

	if *showVersion {
		commonVersion.PrintCLI(config.ServiceName)
		os.Exit(0)
	}

	commonVersion.LogStartup(config.ServiceName, "启动文档转换与审阅服务")

	cfg, err := config.LoadConfig(*configPath)
	if err != nil {
		log.Fatalf("[%s] 加载配置失败: %v", config.ServiceName, err)
	}
	configutil.EnsureJWTSecret(&cfg.Auth.JWTSecret, config.ServiceName)
	if cfg.VLM.IsConfigured() {
		log.Printf("[%s] VLM 已配置: model=%s, base_url=%s, concurrency=%d",
			config.ServiceName, cfg.VLM.Model, cfg.VLM.BaseURL, cfg.VLM.MaxConcurrency)
	} else {
		log.Printf("[%s] 提示: config.yaml 尚未配置有效 VLM 参数（仅文本与占位提取可用，修改配置后需重启生效）", config.ServiceName)
	}

	db, err := models.InitDB(cfg.Database)
	if err != nil {
		log.Fatalf("[%s] 初始化数据库失败: %v", config.ServiceName, err)
	}
	auditEnabled := db.Migrator().HasTable(&commonModels.SysAuditLog{})
	if auditEnabled {
		commonAudit.Init(db)
	}

	store, err := server.NewJobStore(db, server.StoreOptions{
		DataDir:             cfg.Storage.EffectiveDataDir(),
		AssetRetentionDays:  cfg.Storage.AssetRetentionDays,
		RetentionDays:       cfg.Storage.EffectiveRetentionDays(),
		ReapIntervalMinutes: cfg.Storage.ReapIntervalMinutes,
		MaxRunningJobs:      cfg.Storage.MaxRunningJobs,
		MaxRunningPerUser:   cfg.Storage.MaxRunningPerUser,
		MaxJobsPerUser:      cfg.Storage.MaxJobsPerUser,
		MaxStorageMBPerUser: cfg.Storage.MaxStorageMBPerUser,
		RefDocMaxBytes:      cfg.Convert.RefDocMaxBytes,
	})
	if err != nil {
		log.Fatalf("[%s] 初始化持久化任务存储失败: %v", config.ServiceName, err)
	}

	mermaidValidator := mdpolish.NewMermaidValidator(mdpolish.MermaidValidatorOptions{
		Mode:         cfg.Convert.MermaidValidator,
		ValidatorDir: cfg.Convert.MermaidValidatorDir,
	})
	log.Printf("[%s] Mermaid 语法校验后端: %s (max_repairs=%d)",
		config.ServiceName, mermaidValidator.Backend(), cfg.Convert.MermaidMaxRepairs)

	vlmClient := vlm.NewClient(vlm.ClientConfig{
		BaseURL:           cfg.VLM.BaseURL,
		APIKey:            cfg.VLM.APIKey,
		Model:             cfg.VLM.Model,
		Timeout:           time.Duration(cfg.VLM.TimeoutSeconds) * time.Second,
		MaxRetries:        cfg.VLM.MaxRetries,
		Temperature:       cfg.VLM.Temperature,
		MaxTokens:         cfg.VLM.MaxTokens,
		UserAgent:         cfg.VLM.EffectiveUserAgent(),
		ExtraSystemPrompt: cfg.VLM.ExtraSystemPrompt,
		CacheDir:          cfg.VLM.CacheDir,
		ResultValidator: func(r *vlm.VLMResult) (bool, string) {
			if r == nil || r.RecommendedSkip || strings.TrimSpace(r.MermaidCode) == "" {
				return true, ""
			}
			if r.Category == vlm.CategoryTableShot || r.Category == vlm.CategoryCodeShot || r.Category == vlm.CategoryUIOrDecorative {
				return true, ""
			}
			vctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			return mermaidValidator.Validate(vctx, mdpolish.SanitizeMermaid(r.MermaidCode))
		},
	})
	h := server.NewHandlers(cfg, store, vlmClient).WithDB(db).WithMermaidValidator(mermaidValidator)

	err = commonServer.Run(commonServer.Options{
		ServiceName:       config.ServiceName,
		Prefix:            config.ModuleKey,
		Port:              cfg.Server.Port,
		GinLog:            cfg.Server.GinLog,
		ReadTimeout:       cfg.Server.ReadTimeout,
		ReadHeaderTimeout: cfg.Server.ReadHeaderTimeout,
		WriteTimeout:      cfg.Server.WriteTimeout,
		IdleTimeout:       cfg.Server.IdleTimeout,
		MaxHeaderBytes:    cfg.Server.MaxHeaderBytes,
		FrontendFS:        &frontendFS,
		FrontendDistPath:  "frontend/dist",
		CustomMiddlewares: []gin.HandlerFunc{
			securityHeadersMiddleware(),
			gin.CustomRecovery(func(c *gin.Context, recovered any) {
				if recovered == http.ErrAbortHandler {
					c.Abort()
					return
				}
				errStr := fmt.Sprintf("%v", recovered)
				if strings.Contains(errStr, "net/http: abort Handler") || strings.Contains(errStr, "broken pipe") {
					c.Abort()
					return
				}
				log.Printf("[Recovery] panic recovered: %v", recovered)
				c.AbortWithStatus(http.StatusInternalServerError)
			}),
		},
		OnShutdown: func(ctx context.Context) {
			log.Printf("[%s] 收到停机信号，正在停止运行中任务并保存持久化状态...", config.ServiceName)
			store.Close()
			if err := h.Close(); err != nil {
				log.Printf("[%s] 关闭 Mermaid 校验器失败: %v", config.ServiceName, err)
			}
			if err := mermaidValidator.Close(); err != nil {
				log.Printf("[%s] 关闭共享 Mermaid 校验器失败: %v", config.ServiceName, err)
			}
			if auditEnabled {
				if err := commonAudit.Close(ctx); err != nil {
					log.Printf("[%s] 关闭审计日志队列失败: %v", config.ServiceName, err)
				}
			}
		},
		RegisterRoutes: func(r *gin.Engine) {
			server.RegisterRoutes(r, h)
		},
	})
	if err != nil {
		log.Fatalf("[%s] 服务运行异常退出: %v", config.ServiceName, err)
	}
}
