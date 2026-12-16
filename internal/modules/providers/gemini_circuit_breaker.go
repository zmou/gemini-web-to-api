package providers

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"go.uber.org/zap"
)

// CircuitOpenError is safe to send to clients, including in a stream event.
type CircuitOpenError struct {
	RetryAfter int64 // whole seconds, rounded up
	Probing    bool
}

func (e *CircuitOpenError) Error() string {
	if e.Probing {
		return fmt.Sprintf("Gemini Web recovery check in progress. Please retry after %d seconds.", e.RetryAfter)
	}
	return fmt.Sprintf("Gemini Web access is temporarily restricted. Please retry after %d seconds.", e.RetryAfter)
}

// AsCircuitOpen preserves the classification through service-level wrapping.
func AsCircuitOpen(err error) *CircuitOpenError {
	var blocked *CircuitOpenError
	errors.As(err, &blocked)
	return blocked
}

// A nil breaker disables cooldowns. With no blocks the circuit is closed.
// After the deadline, only begin can transition it to half-open (probing).
type generationBreaker struct {
	mu             sync.Mutex
	now            func() time.Time
	log            *zap.Logger
	first, maximum time.Duration
	version        uint64
	blocks         int
	cooldown       time.Duration
	until          time.Time
	probing        bool
}

func newGenerationBreaker(first, maximum time.Duration, log *zap.Logger) *generationBreaker {
	if first <= 0 {
		return nil
	}
	return &generationBreaker{first: first, maximum: max(first, maximum), now: time.Now, log: log}
}

// A permit belongs to a single generation and session. Late responses cannot
// mutate a later cooldown, a half-open probe, or a replacement session.
type generationPermit struct {
	b       *generationBreaker
	version uint64
	probe   bool
}

func (b *generationBreaker) restrictionLocked() *CircuitOpenError {
	if b.blocks == 0 {
		return nil
	}
	if b.probing {
		return &CircuitOpenError{RetryAfter: 15, Probing: true}
	}
	if left := b.until.Sub(b.now()); left > 0 {
		return &CircuitOpenError{RetryAfter: 1 + int64((left-1)/time.Second)}
	}
	return nil
}

// GenerationRestriction is a read-only preflight. Only a validated request
// about to upload or generate can claim the single recovery probe.
func (c *Client) GenerationRestriction() *CircuitOpenError {
	b := c.breaker
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.restrictionLocked()
}

func (b *generationBreaker) begin() (generationPermit, error) {
	if b == nil {
		return generationPermit{}, nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if blocked := b.restrictionLocked(); blocked != nil {
		return generationPermit{}, blocked
	}
	if b.blocks > 0 {
		b.version++
		b.probing = true
		b.log.Info("Gemini circuit breaker half-open", zap.Int("consecutive_blocks", b.blocks))
	}
	return generationPermit{b: b, version: b.version, probe: b.probing}, nil
}

func (p generationPermit) check() error {
	b := p.b
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if p.version == b.version {
		return nil
	}
	if blocked := b.restrictionLocked(); blocked != nil {
		return blocked
	}
	// The request still holds a stale cookie snapshot, even if the new
	// session is already available. Do not send it or claim another probe.
	return errors.New("Gemini generation session changed; please retry")
}

func (p generationPermit) block() error {
	b := p.b
	b.mu.Lock()
	defer b.mu.Unlock()
	if p.version != b.version {
		if blocked := b.restrictionLocked(); blocked != nil {
			return blocked
		}
		return errGoogleVerificationRequired
	}
	b.version++
	b.probing = false
	b.blocks++
	switch {
	case b.blocks == 1:
		b.cooldown = b.first
	case b.cooldown > b.maximum/2:
		b.cooldown = b.maximum
	default:
		b.cooldown *= 2
	}
	b.until = b.now().Add(b.cooldown)
	seconds := int64(b.cooldown / time.Second)
	b.log.Warn("Gemini circuit breaker opened", zap.String("reason", "google_verification_required"),
		zap.Int("consecutive_blocks", b.blocks), zap.Int64("cooldown_seconds", seconds))
	return &CircuitOpenError{RetryAfter: seconds}
}

// Called on every probe exit. A verification redirect has already changed
// the version in block, so the deferred cleanup cannot shorten that cooldown.
func (p generationPermit) finish(success bool) {
	b := p.b
	b.mu.Lock()
	defer b.mu.Unlock()
	if !p.probe || p.version != b.version {
		return
	}
	if success {
		b.closeLocked("generation_succeeded")
		return
	}
	b.version++
	b.probing = false
	wait := min(15*time.Second, b.first)
	b.until = b.now().Add(wait)
	b.log.Info("Gemini circuit breaker probe inconclusive", zap.Int64("cooldown_seconds", int64(wait/time.Second)))
}

func (b *generationBreaker) closeLocked(reason string) {
	b.version++
	if b.blocks > 0 {
		b.log.Info("Gemini circuit breaker closed", zap.String("reason", reason))
	}
	b.blocks, b.cooldown, b.until, b.probing = 0, 0, time.Time{}, false
}

func (b *generationBreaker) resetSession() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.closeLocked("session_changed")
}
