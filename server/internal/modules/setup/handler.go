package setup

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"tianshu/internal/platform/httpserver"
)

const defaultInitRateLimitPerMinute = 5

// HandlerOptions configures optional setup HTTP transport behavior.
type HandlerOptions struct {
	InitRateLimit int
	// RateLimiter backs the per-IP init limit; nil uses private in-process counters.
	RateLimiter *httpserver.RateLimiter
}

// Handler exposes HTTP endpoints for system initialization.
type Handler struct {
	service       *Service
	initRateLimit int
	limiter       *httpserver.RateLimiter
}

// NewHandler creates a setup Handler backed by service.
func NewHandler(service *Service, opts ...HandlerOptions) *Handler {
	limit := defaultInitRateLimitPerMinute
	var limiter *httpserver.RateLimiter
	if len(opts) > 0 {
		if opts[0].InitRateLimit > 0 {
			limit = opts[0].InitRateLimit
		}
		limiter = opts[0].RateLimiter
	}
	return &Handler{
		service:       service,
		initRateLimit: limit,
		limiter:       limiter,
	}
}

func (h *Handler) status(c *gin.Context) {
	st, err := h.service.Status(c.Request.Context())
	if err != nil {
		_ = c.Error(err)
		return
	}
	c.JSON(http.StatusOK, toStatusResponse(st))
}

func (h *Handler) init(c *gin.Context) {
	var req initRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		_ = c.Error(err)
		return
	}

	admin, err := h.service.Init(c.Request.Context(), InitInput{
		Username:    req.Username,
		Email:       req.Email,
		DisplayName: req.DisplayName,
		Password:    req.Password,
		ClientIP:    c.ClientIP(),
		UserAgent:   c.GetHeader("User-Agent"),
		Method:      "wizard",
	})
	if err != nil {
		_ = c.Error(err)
		return
	}
	c.JSON(http.StatusCreated, toInitResponse(admin))
}
