package providers

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"testing/iotest"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// Keep the real HTTP client and its redirect policy, replacing only the wire.
func accessTestClient(t *testing.T, transport generationTestTransport) (*Client, *bytes.Buffer) {
	t.Helper()
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	http.DefaultTransport = transport
	var logs bytes.Buffer
	logger := zap.New(zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), zapcore.AddSync(&logs), zap.DebugLevel))
	return &Client{at: "secret-token", sessionID: "secret-session", cookieHeader: "session=secret-cookie",
		cachedModels: generationTestModels(), language: "en", log: logger, maxRetries: 3}, &logs
}

func accessTestResponse(r *http.Request, status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: make(http.Header),
		Body: io.NopCloser(strings.NewReader(body)), Request: r}
}

func accessTestRedirect(r *http.Request, target string) *http.Response {
	resp := accessTestResponse(r, http.StatusFound, "")
	resp.Header.Set("Location", target)
	return resp
}

func checkAccessRedaction(t *testing.T, logs *bytes.Buffer, err error) {
	t.Helper()
	for _, marker := range []string{"secret-", "continue=", "?at=", "f.sid=", "body_snippet"} {
		if strings.Contains(logs.String(), marker) {
			t.Errorf("log contains %q", marker)
		}
		if err != nil && strings.Contains(err.Error(), marker) {
			t.Errorf("returned error contains %q", marker)
		}
	}
}

func TestGenerateContentVerificationStopsBeforeFollowingAndDoesNotBlockNextCall(t *testing.T) {
	for _, tc := range []struct {
		name          string
		redirectFirst bool
		wantRequests  int
	}{
		{"direct", false, 1}, {"after ordinary redirect", true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := 0
			recovered := false
			client, logs := accessTestClient(t, func(r *http.Request) (*http.Response, error) {
				requests++
				if recovered {
					return accessTestResponse(r, 200, frameAnswer), nil
				}
				if r.URL.Hostname() == "www.google.com" {
					t.Fatal("sent a request to the verification page")
				}
				if tc.redirectFirst && requests == 1 {
					return accessTestRedirect(r, "/next"), nil
				}
				return accessTestRedirect(r, "https://www.google.com/sorry/index?continue="+url.QueryEscape(r.URL.String())+"&q=secret-challenge"), nil
			})
			_, err := client.GenerateContent(context.Background(), "hello", WithModel("gemini-flash"))
			if !errors.Is(err, errGoogleVerificationRequired) || !strings.Contains(err.Error(), "Google verification required") || requests != tc.wantRequests {
				t.Fatalf("requests = %d, error = %v", requests, err)
			}
			checkAccessRedaction(t, logs, err)
			for _, field := range []string{`"reason":"google_verification_required"`, `"redirect_host":"www.google.com"`, `"redirect_path":"/sorry/index"`, `"attempt":1`, `"retryable":false`} {
				if !strings.Contains(logs.String(), field) {
					t.Errorf("missing diagnostic field %s", field)
				}
			}
			recovered = true
			resp, err := client.GenerateContent(context.Background(), "again", WithModel("gemini-flash"))
			if err != nil || resp.Text != "OK" || requests != tc.wantRequests+1 {
				t.Fatalf("next call: requests = %d, response = %v, error = %v", requests, resp, err)
			}
		})
	}
}

func TestGenerateContentOrdinaryRedirects(t *testing.T) {
	for _, target := range []string{"/next", "https://www.google.com.example.org/sorry/index", "https://www.google.com/sorry/index-extra", "https://www.google.com/next?continue=https://www.google.com/sorry/index"} {
		t.Run(target, func(t *testing.T) {
			requests := 0
			client, _ := accessTestClient(t, func(r *http.Request) (*http.Response, error) {
				requests++
				if requests == 1 {
					return accessTestRedirect(r, target), nil
				}
				return accessTestResponse(r, 200, frameAnswer), nil
			})
			resp, err := client.GenerateContent(context.Background(), "hello", WithModel("gemini-flash"))
			if err != nil || resp.Text != "OK" || requests != 2 {
				t.Fatalf("requests = %d, response = %v, error = %v", requests, resp, err)
			}
		})
	}
}

func TestGenerateContentRedirectLimitRedactsLocation(t *testing.T) {
	requests := 0
	client, logs := accessTestClient(t, func(r *http.Request) (*http.Response, error) {
		requests++
		if requests > 10 {
			t.Fatal("followed too many redirects")
		}
		return accessTestRedirect(r, "/loop?continue=https%3A%2F%2Fexample.org%2F%3Fat%3Dsecret-nested"), nil
	})
	client.maxRetries = 1
	_, err := client.GenerateContent(context.Background(), "hello", WithModel("gemini-flash"))
	if err == nil || !strings.Contains(err.Error(), "stopped after 10 redirects") || requests != 10 {
		t.Fatalf("requests = %d, error = %v", requests, err)
	}
	checkAccessRedaction(t, logs, err)
}

func TestGenerateContentNetworkErrorRedactedAcrossRetries(t *testing.T) {
	requests := 0
	client, logs := accessTestClient(t, func(r *http.Request) (*http.Response, error) {
		requests++
		return nil, &url.Error{Op: "Get", URL: "https://example.org/?continue=" + url.QueryEscape(r.URL.String()), Err: errors.New("failed at " + r.URL.String())}
	})
	client.maxRetries = 2
	_, err := client.GenerateContent(context.Background(), "hello", WithModel("gemini-flash"))
	if err == nil || requests != 2 {
		t.Fatalf("requests = %d, error = %v", requests, err)
	}
	checkAccessRedaction(t, logs, err)
}

func TestGenerateContentNetworkErrorPreservesTimeoutAndCancellation(t *testing.T) {
	for _, cause := range []error{context.DeadlineExceeded, context.Canceled, os.ErrDeadlineExceeded} {
		t.Run(cause.Error(), func(t *testing.T) {
			client, logs := accessTestClient(t, func(r *http.Request) (*http.Response, error) { return nil, cause })
			client.maxRetries = 1
			_, err := client.GenerateContent(context.Background(), "hello", WithModel("gemini-flash"))
			if !errors.Is(err, cause) {
				t.Fatalf("error = %v, want %v", err, cause)
			}
			checkAccessRedaction(t, logs, err)
		})
	}
}

func TestGenerateContentStreamReadErrorRedacted(t *testing.T) {
	client, logs := accessTestClient(t, func(r *http.Request) (*http.Response, error) {
		resp := accessTestResponse(r, 200, "")
		resp.Body = io.NopCloser(iotest.ErrReader(errors.New("read failed at " + r.URL.String())))
		return resp, nil
	})
	client.maxRetries = 1
	_, err := client.GenerateContent(context.Background(), "hello", WithModel("gemini-flash"))
	if err == nil {
		t.Fatal("missing stream read error")
	}
	checkAccessRedaction(t, logs, err)
}

func TestGenerateContentBardErrorIsNotVerification(t *testing.T) {
	client, _ := accessTestClient(t, func(r *http.Request) (*http.Response, error) {
		return accessTestResponse(r, 200, frameBard), nil
	})
	client.maxRetries = 1
	_, err := client.GenerateContent(context.Background(), "hello", WithModel("gemini-flash"))
	var bard *bardError
	if !errors.As(err, &bard) || !strings.Contains(bard.Error(), "[13 1100]") {
		t.Fatalf("unexpected Bard error: %v", err)
	}
}

func TestGenerateContentNon200DoesNotExposeBody(t *testing.T) {
	client, logs := accessTestClient(t, func(r *http.Request) (*http.Response, error) {
		return accessTestResponse(r, 405, "<!DOCTYPE html><p>secret-body</p>"), nil
	})
	_, err := client.GenerateContent(context.Background(), "hello", WithModel("gemini-flash"))
	if err == nil || err.Error() != "generate failed with status: 405" {
		t.Fatalf("ordinary 405 changed: %v", err)
	}
	checkAccessRedaction(t, logs, err)
	if !strings.Contains(logs.String(), `"response_type":"text/html`) {
		t.Error("missing response type for 405")
	}
}
