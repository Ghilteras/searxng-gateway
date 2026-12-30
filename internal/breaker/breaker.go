// Package breaker: per-engine circuit breaker for provider faults.
//
// Premium providers are admitted through gobreaker's TwoStepCircuitBreaker.
// Provider faults (auth, quota, rate limit, network, 5xx, degraded, invalid
// response, provider timeout, panic) trip the breaker; non-provider failures
// (caller cancellation, overall request deadline, query-validation errors,
// empty results, missing config) complete admission as successes, except that
// a neutral completion admitted as a half-open probe of a confirmed quota
// circuit is excluded natively: it neither recovers nor re-trips the circuit
// and releases the single probe permit.
//
// A confirmed quota exhaustion opens on the first event and holds the circuit
// open for EngineSettings.QuotaTimeout (default 1h) or the provider's
// RetryAfter, floored by the native Timeout. Other open epochs keep the native
// Timeout (default 5m).
package breaker

import (
	"errors"
	"log"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/sony/gobreaker/v2"
)

var (
	breakerState = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "searxng_gateway_circuit_breaker_state",
			Help: "0=closed, 1=half-open, 2=open. Premium providers trip on genuine provider faults; SearXNG engines on client errors.",
		},
		[]string{"engine"},
	)

	breakerTriggeredAt = promauto.NewGaugeVec(
		prometheus.GaugeOpts{
			Name: "searxng_gateway_circuit_breaker_triggered_at",
			Help: "Unix timestamp when circuit breaker went open (0 if closed)",
		},
		[]string{"engine", "reason"},
	)

	breakerTripsTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "searxng_gateway_circuit_breaker_trips_total",
			Help: "Total number of times circuit breaker tripped (provider faults or client errors)",
		},
		[]string{"engine", "reason"},
	)

	breakerRecoveryTotal = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "searxng_gateway_circuit_breaker_recovery_total",
			Help: "Total auto-recoveries (closed state after open)",
		},
		[]string{"engine"},
	)
)

// CompletionKind classifies one admitted call's terminal result for the breaker.
type CompletionKind uint8

const (
	CompletionSuccess CompletionKind = iota
	CompletionNeutral
	CompletionFault
	CompletionQuota
)

// Completion is the typed terminal outcome of one admitted provider call.
type Completion struct {
	Kind       CompletionKind
	Reason     string
	RetryAfter time.Duration
}

const (
	defaultTimeout      = 5 * time.Minute
	defaultQuotaTimeout = time.Hour
	maxQuotaRetryAfter  = 32 * 24 * time.Hour
)

var (
	errExcluded = errors.New("breaker: excluded completion")
	errFault    = errors.New("breaker: provider fault")
)

// EngineSettings holds per-engine circuit breaker tuning.
type EngineSettings struct {
	MaxRequests  uint32
	Interval     time.Duration
	Timeout      time.Duration
	QuotaTimeout time.Duration
	Name         string
}

// DefaultSettings returns the default circuit breaker settings.
func DefaultSettings() EngineSettings {
	return EngineSettings{
		MaxRequests:  1,
		Interval:     60 * time.Second,
		Timeout:      5 * time.Minute,
		QuotaTimeout: time.Hour,
	}
}

// PerEngineSettings returns settings for a specific engine.
func PerEngineSettings(engine string) EngineSettings {
	s := DefaultSettings()
	s.Name = engine
	return s
}

// Manager holds per-engine circuit breakers.
type Manager struct {
	mu       sync.RWMutex
	breakers map[string]*breakerEntry
	settings func(engine string) EngineSettings
}

type breakerEntry struct {
	mu            sync.Mutex
	cb            *gobreaker.TwoStepCircuitBreaker[struct{}]
	settings      EngineSettings
	tripReason    string
	accounting    Completion
	accountingSet bool
	quotaOpen     bool
	holdUntil     time.Time
}

// AdmissionSnapshot is the state and frozen trip provenance observed when an
// admission is rejected. An empty/unknown Reason means UNKNOWN, never "not
// structural"; consumers must treat unknown as a veto rather than evidence that
// the provider is structurally unavailable.
type AdmissionSnapshot struct {
	State  gobreaker.State
	Reason string
}

// ReasonContention identifies a rejected half-open admission because its probe
// slot is already occupied; it is not the reason that opened the breaker.
const ReasonContention = "contention"

// New creates a new Manager.
func New() *Manager {
	return &Manager{
		breakers: make(map[string]*breakerEntry),
		settings: PerEngineSettings,
	}
}

// NewWithSettings creates a Manager whose breakers use settings(engine).
func NewWithSettings(settings func(engine string) EngineSettings) *Manager {
	m := New()
	if settings != nil {
		m.settings = settings
	}
	return m
}

// Allow admits a request through the breaker. The returned completion must be
// invoked exactly once when the admitted call ends. The snapshot is meaningful
// on rejection: an open epoch carries its frozen trip reason and half-open
// contention carries ReasonContention.
func (m *Manager) Allow(engine string) (done func(Completion), snapshot AdmissionSnapshot, err error) {
	if engine == "" {
		return func(Completion) {}, AdmissionSnapshot{State: gobreaker.StateClosed}, nil
	}
	return m.allow(m.getBreaker(engine))
}

func (e *breakerEntry) held(now time.Time) bool {
	return !e.holdUntil.IsZero() && now.Before(e.holdUntil)
}

func (m *Manager) allow(entry *breakerEntry) (func(Completion), AdmissionSnapshot, error) {
	entry.mu.Lock()
	defer entry.mu.Unlock()

	now := time.Now()
	if entry.held(now) {
		return nil, AdmissionSnapshot{State: gobreaker.StateOpen, Reason: entry.tripReason}, gobreaker.ErrOpenState
	}
	nativeDone, err := entry.cb.Allow()
	if err != nil {
		snap := AdmissionSnapshot{}
		if errors.Is(err, gobreaker.ErrTooManyRequests) {
			snap = AdmissionSnapshot{State: gobreaker.StateHalfOpen, Reason: ReasonContention}
		} else if errors.Is(err, gobreaker.ErrOpenState) {
			snap = AdmissionSnapshot{State: gobreaker.StateOpen, Reason: entry.tripReason}
		} else {
			snap = AdmissionSnapshot{State: entry.cb.State()}
		}
		return nil, snap, err
	}
	admittedState := entry.cb.State()
	quotaProbe := admittedState == gobreaker.StateHalfOpen && entry.quotaOpen
	snapshot := AdmissionSnapshot{State: admittedState}

	return func(c Completion) {
		entry.mu.Lock()
		defer entry.mu.Unlock()

		now := time.Now()
		if entry.held(now) {
			// A stale or overlapping completion from an invalidated generation:
			// never touch native state while an extended hold is active.
			return
		}
		var nativeErr error
		switch c.Kind {
		case CompletionSuccess:
			nativeErr = nil
		case CompletionNeutral:
			if quotaProbe {
				nativeErr = errExcluded
			} else {
				nativeErr = nil
			}
		default:
			nativeErr = errFault
		}
		entry.accounting = c
		entry.accountingSet = true
		nativeDone(nativeErr)
		entry.accounting = Completion{}
		entry.accountingSet = false
	}, snapshot, nil
}

// IsOpen returns true if the circuit breaker for engine is open.
func (m *Manager) IsOpen(engine string) bool {
	return m.State(engine) == gobreaker.StateOpen
}

// State returns the current state of the breaker for engine.
func (m *Manager) State(engine string) gobreaker.State {
	m.mu.RLock()
	entry, ok := m.breakers[engine]
	m.mu.RUnlock()
	if !ok {
		return gobreaker.StateClosed
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.held(time.Now()) {
		return gobreaker.StateOpen
	}
	return entry.cb.State()
}

// Snapshot returns the breaker state and its frozen trip provenance from one
// entry-lock observation. Unknown engines do not create entries.
func (m *Manager) Snapshot(engine string) AdmissionSnapshot {
	m.mu.RLock()
	entry := m.breakers[engine]
	m.mu.RUnlock()
	if entry == nil {
		return AdmissionSnapshot{State: gobreaker.StateClosed}
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	if entry.held(time.Now()) {
		return AdmissionSnapshot{State: gobreaker.StateOpen, Reason: entry.tripReason}
	}
	snapshot := AdmissionSnapshot{State: entry.cb.State()}
	if snapshot.State == gobreaker.StateOpen {
		snapshot.Reason = entry.tripReason
	}
	return snapshot
}

// RecordClientError trips the breaker for a SearXNG engine reporting a client
// error (blocked/rate-limited).
func (m *Manager) RecordClientError(engine, reason string) {
	if engine == "" {
		return
	}
	done, _, err := m.allow(m.getBreaker(engine))
	if err == nil {
		done(Completion{Kind: CompletionFault, Reason: reason})
	}
}

// RecordEngineSeen ensures the circuit breaker state gauge series exists for an
// engine without triggering a state transition.
func (m *Manager) RecordEngineSeen(engine string) {
	if engine == "" {
		return
	}
	entry := m.getBreaker(engine)
	entry.mu.Lock()
	defer entry.mu.Unlock()
	state := gobreaker.StateOpen
	if !entry.held(time.Now()) {
		state = entry.cb.State()
	}
	breakerState.WithLabelValues(engine).Set(stateFloat(state))
}

// RecordSuccess feeds a success (closes the breaker if half-open).
func (m *Manager) RecordSuccess(engine string) {
	if engine == "" {
		return
	}
	done, _, err := m.allow(m.getBreaker(engine))
	if err == nil {
		done(Completion{Kind: CompletionSuccess})
	}
}

func (m *Manager) getBreaker(engine string) *breakerEntry {
	m.mu.RLock()
	cb, ok := m.breakers[engine]
	m.mu.RUnlock()
	if ok {
		return cb
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if cb, ok = m.breakers[engine]; ok {
		return cb
	}
	settings := PerEngineSettings(engine)
	if m.settings != nil {
		settings = m.settings(engine)
	}
	if settings.Timeout <= 0 {
		settings.Timeout = defaultTimeout
	}
	if settings.QuotaTimeout <= 0 {
		settings.QuotaTimeout = defaultQuotaTimeout
	}
	name := engine
	if name == "" {
		name = "default"
	}
	entry := &breakerEntry{settings: settings}
	entry.cb = gobreaker.NewTwoStepCircuitBreaker[struct{}](gobreaker.Settings{
		Name:        name,
		MaxRequests: settings.MaxRequests,
		Interval:    settings.Interval,
		Timeout:     settings.Timeout,
		IsSuccessful: func(err error) bool {
			return err == nil
		},
		IsExcluded: func(err error) bool {
			return errors.Is(err, errExcluded)
		},
		ReadyToTrip: func(counts gobreaker.Counts) bool {
			if entry.accountingSet && entry.accounting.Kind == CompletionQuota && counts.ConsecutiveFailures >= 1 {
				return true
			}
			return counts.ConsecutiveFailures >= 2
		},
		OnStateChange: func(name string, from, to gobreaker.State) {
			breakerState.WithLabelValues(name).Set(stateFloat(to))
			switch to {
			case gobreaker.StateOpen:
				entry.holdUntil = time.Time{}
				entry.quotaOpen = false
				reason := "unknown"
				if entry.accountingSet && entry.accounting.Reason != "" {
					reason = entry.accounting.Reason
				}
				if entry.accountingSet && entry.accounting.Kind == CompletionQuota {
					entry.quotaOpen = true
					hold := entry.settings.QuotaTimeout
					if ra := entry.accounting.RetryAfter; ra > 0 {
						if ra > maxQuotaRetryAfter {
							ra = maxQuotaRetryAfter
						}
						hold = ra
					}
					if hold < entry.settings.Timeout {
						hold = entry.settings.Timeout
					}
					entry.holdUntil = time.Now().Add(hold)
				}
				entry.tripReason = reason
				timestamp := float64(time.Now().Unix())
				breakerTriggeredAt.WithLabelValues(name, reason).Set(timestamp)
				breakerTripsTotal.WithLabelValues(name, reason).Inc()
			case gobreaker.StateHalfOpen:
				entry.holdUntil = time.Time{}
			case gobreaker.StateClosed:
				entry.holdUntil = time.Time{}
				entry.quotaOpen = false
				entry.tripReason = ""
				if from != gobreaker.StateClosed {
					breakerRecoveryTotal.WithLabelValues(name).Inc()
					log.Printf("[CB] %s recovered: %s -> %s", name, from, to)
				}
			}
		},
	})
	m.breakers[engine] = entry
	return entry
}

func stateFloat(s gobreaker.State) float64 {
	switch s {
	case gobreaker.StateClosed:
		return 0
	case gobreaker.StateHalfOpen:
		return 1
	case gobreaker.StateOpen:
		return 2
	}
	return -1
}
