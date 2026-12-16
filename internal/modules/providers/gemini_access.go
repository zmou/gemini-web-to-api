package providers

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"strings"
)

const (
	googleVerificationHost = "www.google.com"
	googleVerificationPath = "/sorry/index"
)

var (
	errGoogleVerificationRequired = errors.New("Gemini Web access restricted: Google verification required. Automatic retries have been stopped.")
	errGenerateRedirectLimit      = errors.New("stopped after 10 redirects")
)

func checkGenerateRedirect(req *http.Request, via []*http.Request) error {
	if strings.EqualFold(req.URL.Hostname(), googleVerificationHost) && req.URL.Path == googleVerificationPath {
		return errGoogleVerificationRequired
	}
	// Installing CheckRedirect replaces net/http's default limit.
	if len(via) >= 10 {
		return errGenerateRedirectLimit
	}
	return nil
}

// Both url.Error and its cause can contain the session URL, including inside a
// redirect's continue parameter. Only return known safe errors to callers.
func safeGenerateNetworkError(err error) error {
	var netErr net.Error
	switch {
	case errors.Is(err, errGenerateRedirectLimit):
		return errGenerateRedirectLimit
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded):
		return context.DeadlineExceeded
	case errors.As(err, &netErr) && netErr.Timeout():
		return os.ErrDeadlineExceeded
	default:
		return errors.New("Gemini Web network request failed")
	}
}
