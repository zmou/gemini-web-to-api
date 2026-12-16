package server

import (
	"strconv"
	"strings"

	"gemini-web-to-api/internal/commons/configs"
	"gemini-web-to-api/internal/commons/models"
	"gemini-web-to-api/internal/modules/providers"

	"github.com/gofiber/fiber/v3"
	"go.uber.org/zap"
)

func newGuardWithCircuitBreaker(cfg *configs.Config, log *zap.Logger, client *providers.Client) Guard {
	guard := NewInferenceGuard(cfg, log)
	if cfg.Gemini.CircuitBreakerSeconds == 0 {
		return guard
	}
	return withCircuitCheck(guard, client.GenerationRestriction)
}

// Reject before queuing and recheck after each wait, before opening a stream
// or submitting a job. The provider still arbitrates concurrent probes.
func withCircuitCheck(waits Guard, check func() *providers.CircuitOpenError) Guard {
	preflight := inferenceOnly(func(c fiber.Ctx) error {
		if blocked := check(); blocked != nil {
			return SendCircuitOpen(c, blocked)
		}
		return c.Next()
	})
	guard := Guard{preflight}
	for _, wait := range waits {
		guard = append(guard, wait, preflight)
	}
	return guard
}

// SendCircuitOpen is for requests whose response headers are not committed yet.
func SendCircuitOpen(c fiber.Ctx, blocked *providers.CircuitOpenError) error {
	c.Set("Retry-After", strconv.FormatInt(blocked.RetryAfter, 10))
	body := models.ErrorResponse{Error: models.Error{
		Message: blocked.Error(), Type: "service_unavailable", Code: "google_verification_required",
	}}
	if strings.HasPrefix(c.Path(), "/claude/") {
		body.Type = "error"
	}
	return c.Status(fiber.StatusServiceUnavailable).JSON(body)
}
