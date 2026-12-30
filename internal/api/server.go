package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/bdobrica/SecondContext/internal/config"
	"github.com/bdobrica/SecondContext/internal/decisions"
	"github.com/bdobrica/SecondContext/internal/knowledge"
	"github.com/bdobrica/SecondContext/internal/llm"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Server struct {
	decisions        *decisions.Client
	cfg              config.Config
	logger           *slog.Logger
	dbPool           *pgxpool.Pool
	llm              llm.Client
	learningLLM      llm.Client
	knowledge        knowledge.KnowledgeProvider
	auth             *requestAuthenticator
	obs              *observability
	rate             *requestRateLimiter
	client           *clientIPResolver
	subjectLockSlots chan struct{}
}

type healthResponse struct {
	Status      string `json:"status"`
	Service     string `json:"service"`
	Environment string `json:"environment"`
	Postgres    string `json:"postgres"`
	Timestamp   string `json:"timestamp"`
}

func NewServer(cfg config.Config, logger *slog.Logger, dbPool *pgxpool.Pool) *Server {
	primary := llm.NewOpenAIClient(cfg.OpenAI)
	var learning llm.Client
	if cfg.Learning.UsesSeparateClient(cfg.OpenAI) {
		learning = llm.NewOpenAIClient(cfg.Learning.OpenAIConfig(cfg.OpenAI))
	}
	return NewServerWithClients(cfg, logger, dbPool, primary, learning)
}

func NewServerWithClient(cfg config.Config, logger *slog.Logger, dbPool *pgxpool.Pool, client llm.Client) *Server {
	return NewServerWithClients(cfg, logger, dbPool, client, nil)
}

func NewServerWithClients(cfg config.Config, logger *slog.Logger, dbPool *pgxpool.Pool, client, learningClient llm.Client) *Server {
	obs := newObservability(cfg.App.Name, cfg.App.Env)
	var provider knowledge.KnowledgeProvider
	if cfg.Knowledge.Enabled {
		provider = knowledge.NewHTTPProvider(cfg.Knowledge)
	}
	maxLockConns := int(cfg.Postgres.MaxConns)
	if maxLockConns <= 0 {
		maxLockConns = 16
	}
	if maxLockConns > 32 {
		maxLockConns = 32
	}
	if maxLockConns < 4 {
		maxLockConns = 4
	}
	observedPrimary := newObservedLLMClient(client, logger, obs)
	observedLearning := observedPrimary
	if learningClient != nil {
		observedLearning = newObservedLLMClient(learningClient, logger, obs)
	}
	return &Server{
		cfg:              cfg,
		decisions:        decisions.New(cfg.Decisions),
		knowledge:        provider,
		logger:           logger,
		dbPool:           dbPool,
		llm:              observedPrimary,
		learningLLM:      observedLearning,
		auth:             newRequestAuthenticator(cfg.Auth),
		obs:              obs,
		rate:             newRequestRateLimiter(cfg.HTTP.RateLimitRPM, time.Minute),
		client:           newClientIPResolver(cfg.HTTP.TrustedProxies),
		subjectLockSlots: make(chan struct{}, maxLockConns),
	}
}

func (s *Server) learningClient() llm.Client {
	if s.learningLLM != nil {
		return s.learningLLM
	}
	return s.llm
}

func (s *Server) learningModel() string {
	return s.cfg.Learning.EffectiveModel(s.cfg.OpenAI.ChatModel)
}

func (s *Server) requestTimeout(r *http.Request) time.Duration {
	base := s.cfg.OpenAI.RequestTimeout
	if base <= 0 {
		base = 30 * time.Second
	}
	switch r.URL.Path {
	case "/v1/chat/completions", "/v1/responses":
		streamCeiling := base * 4
		if streamCeiling < 5*time.Minute {
			streamCeiling = 5 * time.Minute
		}
		return streamCeiling
	case "/memory/notes":
		noteLimit := s.cfg.Knowledge.Timeout
		if noteLimit < 20*time.Second {
			noteLimit = 20 * time.Second
		}
		return noteLimit + 10*time.Second
	default:
		if base < 30*time.Second {
			return 30 * time.Second
		}
		return base + 15*time.Second
	}
}

func (s *Server) requestTimeoutMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.serveWithTimeout(s.requestTimeout(r), next, w, r)
	})
}

func (s *Server) serveWithTimeout(timeout time.Duration, next http.Handler, w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	wrapped, ok := w.(middleware.WrapResponseWriter)
	if !ok {
		wrapped = middleware.NewWrapResponseWriter(w, r.ProtoMajor)
	}
	next.ServeHTTP(wrapped, r.WithContext(ctx))
	if ctx.Err() == context.DeadlineExceeded && r.Context().Err() == nil && wrapped.Status() == 0 {
		s.writeAPIError(wrapped, r, http.StatusGatewayTimeout, "request timed out", "server_error", "gateway_timeout", "")
	}
}

func (s *Server) Handler() http.Handler {
	router := chi.NewRouter()
	router.Use(middleware.RequestID)
	router.Use(s.client.middleware)
	router.Use(middleware.Recoverer)
	if s.auth != nil {
		router.Use(s.auth.middleware(s))
	}
	if s.rate != nil {
		router.Use(s.rate.middleware(s))
	}
	router.Use(s.loggingMiddleware)
	router.Use(s.requestTimeoutMiddleware)
	router.Use(s.subjectFence)

	if s.cfg.HTTP.MetricsEnabled {
		router.Get(s.cfg.HTTP.MetricsPath, s.handleMetrics)
	}
	router.Get("/healthz", s.handleHealthz)
	router.Get("/v1/models", s.handleListModels)
	router.Post("/v1/responses", s.handleCreateResponse)
	router.Post("/v1/chat/completions", s.handleChatCompletion)
	router.Post("/v1/context/capabilities", s.handleHistoryCapabilities)
	router.Post("/v1/context/turns/finalize", s.handleHistoryFinalize)
	router.Post("/v1/subjects/purge", s.handlePurgeSubject)
	router.Post("/v1/knowledge/upsert", s.handleProjection)
	router.Post("/v1/knowledge/query", s.handleProjection)
	router.Post("/v1/knowledge/delete", s.handleProjection)
	router.Post("/v1/knowledge/capabilities", s.handleProjectionCapabilities)
	router.Post("/memory/ingest", s.handleMemoryIngest)
	router.Post("/memory/extract", s.handleMemoryExtract)
	router.Post("/memory/search", s.handleMemorySearch)
	router.Post("/interactions/outcome", s.handleCreateInteractionOutcome)
	router.Get("/memory", s.handleListMemories)
	router.Get("/memory/observations", s.handleObservations)
	router.Get("/memory/evidence", s.handleContextEvidence)
	router.Get("/memory/inspector", s.handleLearningInspector)
	router.Get("/memory/inspector.js", s.handleLearningInspector)
	router.Get("/memory/learning", s.handleLearning)
	router.Put("/memory/learning", s.handleLearning)
	router.Post("/memory/learning/retry", s.handleLearningRetry)
	router.Post("/memory/notes", s.handleMeetingNote)
	router.Delete("/memory/{memoryID}", s.handleDeleteMemory)
	router.Patch("/memory/{memoryID}", s.handleCorrectObservation)
	if s.debugEndpointsEnabled() {
		router.Get("/debug/context", s.handleGetDebugContext)
		router.Post("/debug/context", s.handlePostDebugContext)
		router.Get("/debug/beliefs", s.handleListDebugBeliefs)
		router.Get("/debug/person/{personID}", s.handleGetDebugPerson)
		router.Put("/debug/person/{personID}", s.handleUpdateDebugPerson)
	}

	return router
}

func (s *Server) debugEndpointsEnabled() bool {
	return isDevelopmentLikeEnv(s.cfg.App.Env) && !s.cfg.App.DisableDebugEndpoints
}

func isDevelopmentLikeEnv(environment string) bool {
	return config.IsDevelopmentLikeEnv(environment)
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	response := healthResponse{
		Status:      "ok",
		Service:     s.cfg.App.Name,
		Environment: s.cfg.App.Env,
		Postgres:    "disabled",
		Timestamp:   time.Now().UTC().Format(time.RFC3339),
	}
	statusCode := http.StatusOK

	if s.dbPool != nil {
		ctx, cancel := context.WithTimeout(r.Context(), time.Second)
		defer cancel()

		if err := s.dbPool.Ping(ctx); err != nil {
			response.Status = "degraded"
			response.Postgres = "unavailable"
			statusCode = http.StatusServiceUnavailable
		} else {
			response.Postgres = "ok"
		}
	}

	writeJSON(w, statusCode, response)
}

func writeJSON(w http.ResponseWriter, statusCode int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)

	if err := json.NewEncoder(w).Encode(value); err != nil {
		http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
	}
}
