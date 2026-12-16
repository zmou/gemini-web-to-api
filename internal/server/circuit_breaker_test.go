package server

import (
	"encoding/json"
	"io"
	"net/http/httptest"
	"testing"

	"gemini-web-to-api/internal/modules/providers"

	"github.com/gofiber/fiber/v3"
)

func TestCircuitBreakerGuard(t *testing.T) {
	app := fiber.New()
	blocked := &providers.CircuitOpenError{RetryAfter: 108}
	waits := 0
	queue := inferenceOnly(func(c fiber.Ctx) error { waits++; return c.Next() })
	guard := withCircuitCheck(Guard{queue}, func() *providers.CircuitOpenError { return blocked })
	app.Group("/", guard...).All("/*", func(c fiber.Ctx) error { return c.SendString("ok") })
	for _, path := range []string{
		"/gemini/v1beta/models/test:streamGenerateContent", "/openai/v1/chat/completions",
		"/claude/v1/messages", "/gemini/v1beta/interactions", "/openai/v1/videos",
	} {
		resp, err := app.Test(httptest.NewRequest("POST", path, nil))
		if err != nil {
			t.Fatal(err)
		}
		var body struct {
			Type  string
			Error struct{ Code, Type, Message string }
		}
		err = json.NewDecoder(resp.Body).Decode(&body)
		resp.Body.Close()
		if err != nil || resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "108" ||
			body.Error.Code != "google_verification_required" || body.Error.Type != "service_unavailable" ||
			body.Error.Message != blocked.Error() || (body.Type == "error") != (path == "/claude/v1/messages") {
			t.Fatalf("%s: %d %+v %v", path, resp.StatusCode, body, err)
		}
	}
	for _, req := range []struct{ method, path string }{
		{"GET", "/gemini/v1beta/models"}, {"GET", "/openai/v1/videos/123"},
		{"POST", "/claude/v1/messages/count_tokens"}, {"DELETE", "/openai/v1/videos/123"},
	} {
		resp, err := app.Test(httptest.NewRequest(req.method, req.path, nil))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(body) != "ok" {
			t.Errorf("blocked %s", req.path)
		}
	}
	if waits != 0 {
		t.Fatalf("queued %d requests while open", waits)
	}
	blocked = nil
	resp, err := app.Test(httptest.NewRequest("POST", "/gemini/v1beta/interactions", nil))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if waits != 1 || resp.StatusCode != 200 {
		t.Fatal("normal request did not pass through queue")
	}
}

func TestCircuitBreakerGuardRechecksAfterQueue(t *testing.T) {
	app := fiber.New()
	var blocked *providers.CircuitOpenError
	queue := inferenceOnly(func(c fiber.Ctx) error {
		blocked = &providers.CircuitOpenError{RetryAfter: 15, Probing: true}
		return c.Next()
	})
	paced := false
	pacer := inferenceOnly(func(c fiber.Ctx) error { paced = true; return c.Next() })
	guard := withCircuitCheck(Guard{queue, pacer}, func() *providers.CircuitOpenError { return blocked })
	app.Group("/openai/v1", guard...).Post("/chat/completions", func(c fiber.Ctx) error { return c.SendString("ok") })
	resp, err := app.Test(httptest.NewRequest("POST", "/openai/v1/chat/completions", nil))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if paced || resp.StatusCode != 503 || resp.Header.Get("Retry-After") != "15" {
		t.Fatalf("paced=%t status=%d retry=%s", paced, resp.StatusCode, resp.Header.Get("Retry-After"))
	}
}
