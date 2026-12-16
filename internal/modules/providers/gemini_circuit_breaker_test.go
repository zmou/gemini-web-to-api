package providers

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"gemini-web-to-api/internal/commons/configs"

	"go.uber.org/zap"
)

func TestCircuitBreakerDefaultStopsOtherModelsBeforeUpload(t *testing.T) {
	t.Setenv("GEMINI_COOKIES", "__Secure-1PSID=fake; __Secure-1PSIDTS=fake-ts")
	t.Setenv("GEMINI_CIRCUIT_BREAKER_SECONDS", "")
	t.Setenv("GEMINI_CIRCUIT_BREAKER_MAX_SECONDS", "")
	cfg, err := configs.New()
	if err != nil {
		t.Fatal(err)
	}
	requests := 0
	stub, logs := accessTestClient(t, func(r *http.Request) (*http.Response, error) {
		requests++
		return accessTestRedirect(r, "https://www.google.com/sorry/index?continue=secret-url"), nil
	})
	client := NewClient(cfg, stub.log)
	client.at, client.cachedModels = stub.at, stub.cachedModels
	ctx := context.Background()
	_, first := client.GenerateContent(ctx, "hello", WithModel("gemini-flash"))
	_, next := client.GenerateContent(ctx, "new", WithModel("gemini-pro"), WithFiles([]string{"missing-file"}))
	_, last := client.GenerateContent(ctx, "another", WithModel("gemini-pro"))
	for _, err := range []error{first, next, last} {
		if err == nil || !strings.Contains(err.Error(), "120 seconds") {
			t.Errorf("expected 120s cooldown, got %v", err)
		}
		checkAccessRedaction(t, logs, err)
	}
	if requests != 1 || strings.Count(logs.String(), "Gemini circuit breaker opened") != 1 {
		t.Fatalf("expected one upstream attempt and one transition, got %d requests, logs %s", requests, logs)
	}
}

func requireCooldown(t *testing.T, err error, seconds int64) {
	t.Helper()
	var blocked *CircuitOpenError
	if !errors.As(err, &blocked) || blocked == nil || blocked.RetryAfter != seconds {
		t.Fatalf("error = %v, want cooldown of %d seconds", err, seconds)
	}
}

func TestCircuitBreakerBackoffAndRecovery(t *testing.T) {
	now := time.Unix(100, 0)
	requests := 0
	client, logs := accessTestClient(t, func(r *http.Request) (*http.Response, error) {
		requests++
		if requests == 6 {
			return accessTestResponse(r, 200, frameAnswer), nil
		}
		return accessTestRedirect(r, "https://www.google.com/sorry/index?continue=secret-url"), nil
	})
	client.breaker = newGenerationBreaker(120*time.Second, 900*time.Second, client.log)
	client.breaker.now = func() time.Time { return now }
	generate := func() error {
		_, err := client.GenerateContent(context.Background(), "hello", WithModel("gemini-flash"))
		return err
	}
	for _, seconds := range []int64{120, 240, 480, 900, 900} {
		requireCooldown(t, generate(), seconds)
		now = now.Add(time.Duration(seconds)*time.Second - time.Millisecond)
		requireCooldown(t, generate(), 1)
		now = now.Add(time.Millisecond)
	}
	if err := generate(); err != nil {
		t.Fatal(err)
	}
	requireCooldown(t, generate(), 120)
	if requests != 7 || strings.Count(logs.String(), "Gemini circuit breaker half-open") != 5 || strings.Count(logs.String(), "Gemini circuit breaker closed") != 1 {
		t.Fatalf("unexpected requests (%d) or transitions: %s", requests, logs)
	}
	checkAccessRedaction(t, logs, nil)
}

func TestCircuitBreakerSingleProbeAndStaleResults(t *testing.T) {
	now := time.Unix(100, 0)
	b := newGenerationBreaker(time.Minute, time.Hour, zap.NewNop())
	b.now = func() time.Time { return now }
	old, err := b.begin()
	if err != nil {
		t.Fatal(err)
	}
	const workers = 32
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Go(func() { old.block() })
	}
	wg.Wait()
	requireCooldown(t, old.check(), 60)
	now = now.Add(time.Minute)
	probes := make(chan generationPermit, workers)
	for i := 0; i < workers; i++ {
		wg.Go(func() {
			permit, err := b.begin()
			if err == nil {
				probes <- permit
				return
			}
			var blocked *CircuitOpenError
			if !errors.As(err, &blocked) || !blocked.Probing || blocked.RetryAfter != 15 {
				t.Errorf("unexpected refusal: %v", err)
			}
		})
	}
	wg.Wait()
	if len(probes) != 1 {
		t.Fatalf("got %d probes", len(probes))
	}
	probe := <-probes
	if !probe.probe || probe.check() != nil {
		t.Fatal("probe cannot run")
	}
	old.block()
	requireCooldown(t, old.check(), 15)
	requireCooldown(t, probe.block(), 120)
	probe.finish(true)
	requireCooldown(t, old.check(), 120)
}

func TestCircuitBreakerLateSuccessCannotClose(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	client, _ := accessTestClient(t, func(r *http.Request) (*http.Response, error) {
		select {
		case <-started:
			return accessTestRedirect(r, "https://www.google.com/sorry/index"), nil
		default:
			close(started)
			<-release
			return accessTestResponse(r, http.StatusOK, frameAnswer), nil
		}
	})
	client.log = zap.NewNop()
	client.breaker = newGenerationBreaker(time.Minute, time.Hour, client.log)
	client.breaker.now = func() time.Time { return time.Unix(100, 0) }
	generate := func() error {
		_, err := client.GenerateContent(context.Background(), "hello", WithModel("gemini-flash"))
		return err
	}
	done := make(chan error, 1)
	go func() { done <- generate() }()
	select {
	case <-started:
	case err := <-done:
		t.Fatalf("first call returned before reaching transport: %v", err)
	}
	err := generate()
	close(release)
	if late := <-done; late != nil {
		t.Fatalf("in-flight generation failed: %v", late)
	}
	requireCooldown(t, err, 60)
	requireCooldown(t, client.GenerationRestriction(), 60)
}

func TestCircuitBreakerInconclusiveProbe(t *testing.T) {
	now := time.Unix(100, 0)
	requests := 0
	client, _ := accessTestClient(t, func(r *http.Request) (*http.Response, error) {
		requests++
		if requests == 2 {
			return nil, context.DeadlineExceeded
		}
		return accessTestRedirect(r, "https://www.google.com/sorry/index"), nil
	})
	client.breaker = newGenerationBreaker(120*time.Second, 900*time.Second, client.log)
	client.breaker.now = func() time.Time { return now }
	generate := func(opts ...GenerateOption) error {
		_, err := client.GenerateContent(context.Background(), "hello", append(opts, WithModel("gemini-flash"))...)
		return err
	}
	requireCooldown(t, generate(), 120)
	now = now.Add(120 * time.Second)
	if err := generate(WithFiles([]string{"missing-file"})); err == nil {
		t.Fatal("expected upload failure")
	}
	requireCooldown(t, generate(), 15)
	now = now.Add(15 * time.Second)
	if err := generate(); !errors.Is(err, context.DeadlineExceeded) || requests != 2 {
		t.Fatalf("probe retried or lost timeout: %v, %d requests", err, requests)
	}
	requireCooldown(t, generate(), 15)
	now = now.Add(15 * time.Second)
	requireCooldown(t, generate(), 240)
}

func TestCircuitBreakerCookieSessionChange(t *testing.T) {
	c := newCookieTestClient(t, func(context.Context, string) error { return nil })
	t.Cleanup(func() { _ = c.Close() })
	markHealthy(c)
	c.breaker = newGenerationBreaker(time.Minute, time.Hour, c.log)
	old, _ := c.breaker.begin()
	old.block()
	if _, err := c.UpdateCookies(context.Background(), "__Secure-1PSID="+testCookiePSID+"; __Secure-1PSIDTS=rotated"); err != nil {
		t.Fatal(err)
	}
	requireCooldown(t, c.GenerationRestriction(), 60)
	if _, err := c.UpdateCookies(context.Background(), "__Secure-1PSID=new; __Secure-1PSIDTS=rotated"); err != nil {
		t.Fatal(err)
	}
	old.block()
	if err := c.GenerationRestriction(); err != nil {
		t.Fatalf("new session blocked: %v", err)
	}
}

func TestCircuitBreakerOnlyVerificationOpens(t *testing.T) {
	for _, code := range []int{403, 405, 429, 503, 200, 0} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			client, _ := accessTestClient(t, func(r *http.Request) (*http.Response, error) {
				if code == 0 {
					return nil, context.Canceled
				}
				return accessTestResponse(r, code, frameBard), nil
			})
			client.maxRetries = 1
			client.breaker = newGenerationBreaker(time.Minute, time.Hour, client.log)
			_, err := client.GenerateContent(context.Background(), "hello", WithModel("gemini-flash"))
			if err == nil || AsCircuitOpen(err) != nil || client.GenerationRestriction() != nil {
				t.Fatalf("unexpected result: %v", err)
			}
		})
	}
}

func TestCircuitBreakerDisabledDoesNotRetryVerification(t *testing.T) {
	requests := 0
	client, _ := accessTestClient(t, func(r *http.Request) (*http.Response, error) {
		requests++
		return accessTestRedirect(r, "https://www.google.com/sorry/index"), nil
	})
	client.breaker = newGenerationBreaker(0, time.Hour, client.log)
	for i := 0; i < 2; i++ {
		_, err := client.GenerateContent(context.Background(), "hello", WithModel("gemini-flash"))
		if !errors.Is(err, errGoogleVerificationRequired) || client.GenerationRestriction() != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	}
	if requests != 2 {
		t.Fatalf("sent %d requests, want 2", requests)
	}
}

func TestCircuitBreakerCanceledProbeAndShortCooldown(t *testing.T) {
	now := time.Unix(100, 0)
	client, _ := accessTestClient(t, func(r *http.Request) (*http.Response, error) { return nil, context.Canceled })
	client.breaker = newGenerationBreaker(5*time.Second, time.Hour, client.log)
	client.breaker.now = func() time.Time { return now }
	p, _ := client.breaker.begin()
	p.block()
	now = now.Add(5 * time.Second)
	_, err := client.GenerateContent(context.Background(), "hello", WithModel("gemini-flash"))
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	requireCooldown(t, client.GenerationRestriction(), 5)
	now = now.Add(5 * time.Second)
	probe, err := client.breaker.begin()
	if err != nil || !probe.probe {
		t.Fatalf("second probe failed: %v", err)
	}
	requireCooldown(t, probe.block(), 10)
}

func TestCircuitBreakerLargeDelayDoesNotOverflow(t *testing.T) {
	now := time.Unix(100, 0)
	b := newGenerationBreaker(6_000_000_000*time.Second, 9_000_000_000*time.Second, zap.NewNop())
	b.now = func() time.Time { return now }
	p, _ := b.begin()
	requireCooldown(t, p.block(), 6_000_000_000)
	now = now.Add(6_000_000_000 * time.Second)
	probe, err := b.begin()
	if err != nil {
		t.Fatal(err)
	}
	requireCooldown(t, probe.block(), 9_000_000_000)
}

func TestCircuitBreakerPreservesGenerationErrors(t *testing.T) {
	for _, kind := range []string{"music", "video", "submit-video", "research", "research-stream"} {
		t.Run(kind, func(t *testing.T) {
			requests := 0
			client, _ := accessTestClient(t, func(r *http.Request) (*http.Response, error) {
				requests++
				if strings.HasPrefix(kind, "research") && requests == 1 {
					return accessTestResponse(r, 200, frameAnswer), nil
				}
				return accessTestRedirect(r, "https://www.google.com/sorry/index"), nil
			})
			client.breaker = newGenerationBreaker(time.Minute, time.Hour, client.log)
			var err error
			ctx := context.Background()
			switch kind {
			case "music":
				_, err = client.GenerateMusic(ctx, "hello", "gemini-flash", MusicConfig{})
			case "video":
				_, err = client.GenerateVideo(ctx, "hello", "gemini-flash", VideoAspectLandscape, 0)
			case "submit-video":
				p, _ := client.breaker.begin()
				p.block()
				_, err = client.StartVideoJob("hello", "gemini-flash", VideoAspectLandscape)
				if client.videoJobs != nil {
					client.videoJobs.close()
				}
			case "research":
				_, err = client.DeepResearch(ctx, "hello")
			case "research-stream":
				events := 0
				err = client.DeepResearchStream(ctx, "hello", func(ev DeepResearchEvent) bool {
					if ev.Event == EventTypeError && strings.Contains(ev.Error, "60 seconds") {
						events++
					}
					return true
				})
				if events != 1 {
					t.Errorf("got %d cooldown events", events)
				}
			}
			requireCooldown(t, err, 60)
		})
	}
}
