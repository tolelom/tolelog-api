package router

import (
	"context"
	"log/slog"
	"time"
	"tolelom_api/internal/comment"
	"tolelom_api/internal/config"
	"tolelom_api/internal/dto"
	"tolelom_api/internal/feed"
	"tolelom_api/internal/image"
	"tolelom_api/internal/middleware"
	"tolelom_api/internal/post"
	"tolelom_api/internal/series"
	"tolelom_api/internal/sitemap"
	"tolelom_api/internal/tag"
	"tolelom_api/internal/upload"
	"tolelom_api/internal/user"

	"github.com/gofiber/fiber/v2"
	"github.com/gofiber/fiber/v2/middleware/compress"
	"github.com/gofiber/fiber/v2/middleware/cors"
	"github.com/gofiber/fiber/v2/middleware/limiter"
	"gorm.io/gorm"

	_ "tolelom_api/docs"

	fiberSwagger "github.com/swaggo/fiber-swagger"
)

const (
	productionOrigins  = "https://tolelom.xyz, https://www.tolelom.xyz, https://blog.tolelom.xyz"
	developmentOrigins = "http://localhost:5173, http://localhost:3000"
	readinessTimeout   = 2 * time.Second
)

type HealthResponse struct {
	Status  string `json:"status" example:"ok"`
	Message string `json:"message,omitempty" example:"Server is running"`
}

type ReadinessResponse struct {
	Status   string `json:"status" example:"ok"`
	Database string `json:"database" example:"ok"`
}

// AppConfig 는 Cloudflare → cloudflared → Traefik 뒤에서 c.IP() 가 실제 클라이언트가 되도록,
// 신뢰 프록시에서 온 요청만 CF-Connecting-IP 를 읽는다(헤더가 없거나 잘못되면 접속 주소를 쓴다).
func AppConfig(cfg *config.Config) fiber.Config {
	return fiber.Config{
		ErrorHandler:            middleware.ErrorHandler,
		BodyLimit:               upload.MaxFileSize,
		ProxyHeader:             "CF-Connecting-IP",
		EnableTrustedProxyCheck: true,
		TrustedProxies:          cfg.TrustedProxies,
		EnableIPValidation:      true,
	}
}

func Setup(app *fiber.App, cfg *config.Config) {
	useMiddleware(app, cfg)
	app.Static("/uploads", "./uploads")

	h := newHandlers(cfg)
	g := newGuards(cfg)
	registerRootRoutes(app, cfg, h)

	api := app.Group("/api/v1")
	registerAuthRoutes(api.Group("/auth"), h, g)
	api.Post("/upload", g.uploadLimit, g.requireAuth, h.image.Upload)
	api.Get("/drafts", g.requireAuth, h.post.GetDrafts)
	api.Get("/tags", g.readLimit, h.tag.GetTags)
	registerPostRoutes(api.Group("/posts"), h, g)
	registerSeriesRoutes(api.Group("/series"), h, g)
	registerUserRoutes(api.Group("/users"), h, g)
}

func useMiddleware(app *fiber.App, cfg *config.Config) {
	// 다른 미들웨어의 panic 도 잡도록 맨 먼저 건다.
	app.Use(middleware.PanicRecovery())

	allowOrigins := productionOrigins
	if cfg.Environment == "development" {
		allowOrigins += ", " + developmentOrigins
	}
	app.Use(cors.New(cors.Config{
		AllowOrigins:     allowOrigins,
		AllowMethods:     "GET,POST,PUT,PATCH,DELETE,OPTIONS",
		AllowHeaders:     "Origin, Content-Type, Accept, Authorization",
		AllowCredentials: false,
	}))
	app.Use(middleware.SecurityHeaders())
	app.Use(compress.New(compress.Config{Level: compress.LevelDefault}))
	app.Use(middleware.RequestLogger())
}

type handlers struct {
	user    *user.Handler
	post    *post.Handler
	comment *comment.Handler
	image   *image.Handler
	series  *series.Handler
	tag     *tag.Handler
	feed    *feed.Handler
	sitemap *sitemap.Handler
}

func newHandlers(cfg *config.Config) handlers {
	postService := post.NewService(cfg.DB)
	return handlers{
		user:    user.NewHandler(user.NewAuthService(cfg.DB, cfg.JWTSecret), cfg.UploadDir),
		post:    post.NewHandler(postService),
		comment: comment.NewHandler(comment.NewService(cfg.DB)),
		image:   image.NewHandler(cfg.UploadDir),
		series:  series.NewHandler(series.NewService(cfg.DB)),
		tag:     tag.NewHandler(tag.NewService(cfg.DB)),
		feed:    feed.NewHandler(postService),
		sitemap: sitemap.NewHandler(sitemap.NewRepository(cfg.DB)),
	}
}

// guards 는 경로 앞에 세우는 인증과 IP 별 요청 한도다. 같은 칸을 쓰는 경로는 한도를 함께 쓴다.
type guards struct {
	requireAuth  fiber.Handler
	optionalAuth fiber.Handler

	authLimit    fiber.Handler
	searchLimit  fiber.Handler
	uploadLimit  fiber.Handler
	readLimit    fiber.Handler
	commentLimit fiber.Handler
}

func newGuards(cfg *config.Config) guards {
	return guards{
		requireAuth:  middleware.AuthMiddleware(cfg),
		optionalAuth: middleware.OptionalAuthMiddleware(cfg),

		authLimit:    newRateLimiter(10, "요청이 너무 많습니다. 잠시 후 다시 시도해주세요."),
		searchLimit:  newRateLimiter(30, "검색 요청이 너무 많습니다. 잠시 후 다시 시도해주세요."),
		uploadLimit:  newRateLimiter(20, "업로드 요청이 너무 많습니다. 잠시 후 다시 시도해주세요."),
		readLimit:    newRateLimiter(60, "요청이 너무 많습니다. 잠시 후 다시 시도해주세요."),
		commentLimit: newRateLimiter(20, "댓글 요청이 너무 많습니다. 잠시 후 다시 시도해주세요."),
	}
}

func registerRootRoutes(app *fiber.App, cfg *config.Config, h handlers) {
	// /api/v1 밖이라 Swagger(BasePath /api/v1) 에 싣지 않는다.
	app.Get("/health", health)
	app.Get("/health/ready", readiness(cfg.DB))
	app.Get("/feed", h.feed.Feed)
	app.Get("/sitemap.xml", h.sitemap.Sitemap)

	if cfg.Environment != "production" {
		app.Get("/swagger/*", fiberSwagger.WrapHandler)
	}
}

func registerAuthRoutes(routes fiber.Router, h handlers, g guards) {
	routes.Post("/login", g.authLimit, h.user.Login)
	routes.Post("/register", g.authLimit, h.user.Register)
	routes.Post("/refresh", g.authLimit, h.user.RefreshToken)
	routes.Post("/logout", g.requireAuth, h.user.Logout)
}

func registerPostRoutes(routes fiber.Router, h handlers, g guards) {
	routes.Get("", g.readLimit, h.post.GetPublicPosts)
	routes.Get("/search", g.searchLimit, h.post.SearchPosts)
	routes.Get("/:id", g.readLimit, g.optionalAuth, h.post.GetPost)
	routes.Post("", g.requireAuth, h.post.CreatePost)
	routes.Put("/:id", g.requireAuth, h.post.UpdatePost)
	routes.Patch("/:id", g.requireAuth, h.post.UpdatePost)
	routes.Delete("/:id", g.requireAuth, h.post.DeletePost)
	routes.Post("/:id/like", g.requireAuth, h.post.ToggleLike)
	routes.Get("/:id/like", g.readLimit, g.optionalAuth, h.post.GetLikeStatus)
	routes.Get("/:id/comments", g.readLimit, g.optionalAuth, h.comment.GetComments)
	routes.Post("/:id/comments", g.commentLimit, g.requireAuth, h.comment.CreateComment)
	routes.Put("/:id/comments/:comment_id", g.commentLimit, g.requireAuth, h.comment.UpdateComment)
	routes.Delete("/:id/comments/:comment_id", g.commentLimit, g.requireAuth, h.comment.DeleteComment)
	routes.Get("/:id/series-nav", g.readLimit, g.optionalAuth, h.series.GetSeriesNavigation)
}

func registerSeriesRoutes(routes fiber.Router, h handlers, g guards) {
	routes.Get("/:id", g.readLimit, g.optionalAuth, h.series.GetSeries)
	routes.Post("", g.requireAuth, h.series.CreateSeries)
	routes.Put("/:id", g.requireAuth, h.series.UpdateSeries)
	routes.Delete("/:id", g.requireAuth, h.series.DeleteSeries)
	routes.Post("/:id/posts", g.requireAuth, h.series.AddPostToSeries)
	routes.Delete("/:id/posts/:post_id", g.requireAuth, h.series.RemovePostFromSeries)
	routes.Put("/:id/reorder", g.requireAuth, h.series.ReorderPosts)
}

func registerUserRoutes(routes fiber.Router, h handlers, g guards) {
	routes.Delete("/me", g.requireAuth, h.user.DeleteMe)
	routes.Put("/password", g.requireAuth, h.user.ChangePassword)
	routes.Put("/avatar", g.uploadLimit, g.requireAuth, h.user.UploadAvatar)
	routes.Get("/:user_id", g.readLimit, h.user.GetProfile)
	routes.Get("/:user_id/series", g.readLimit, g.optionalAuth, h.series.GetUserSeries)
	routes.Get("/:user_id/posts", g.readLimit, g.optionalAuth, h.post.GetUserPosts)
}

// newRateLimiter allows maxPerMinute requests per client IP.
func newRateLimiter(maxPerMinute int, message string) fiber.Handler {
	return limiter.New(limiter.Config{
		Max:        maxPerMinute,
		Expiration: time.Minute,
		LimitReached: func(c *fiber.Ctx) error {
			return c.Status(fiber.StatusTooManyRequests).JSON(dto.NewErrorResponse("rate_limit_exceeded", message))
		},
	})
}

func health(c *fiber.Ctx) error {
	return c.Status(fiber.StatusOK).JSON(HealthResponse{
		Status:  "ok",
		Message: "Server is running",
	})
}

func readiness(db *gorm.DB) fiber.Handler {
	return func(c *fiber.Ctx) error {
		ctx, cancel := context.WithTimeout(c.UserContext(), readinessTimeout)
		defer cancel()

		// 오류 원문(DB 호스트·포트 등)은 응답에 싣지 않고 서버 로그에만 남긴다.
		if err := pingDatabase(ctx, db); err != nil {
			slog.Error("readiness: database unavailable", "error", err)
			return c.Status(fiber.StatusServiceUnavailable).JSON(ReadinessResponse{Status: "degraded", Database: "error"})
		}
		return c.Status(fiber.StatusOK).JSON(ReadinessResponse{Status: "ok", Database: "ok"})
	}
}

func pingDatabase(ctx context.Context, db *gorm.DB) error {
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	return sqlDB.PingContext(ctx)
}
