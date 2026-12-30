package breaker

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/sony/gobreaker/v2"
)

func failAdmission(t *testing.T, m *Manager, engine, reason string) {
	t.Helper()
	done, _, err := m.Allow(engine)
	if err != nil {
		t.Fatalf("admission for %s: %v", engine, err)
	}
	done(Completion{Kind: CompletionFault, Reason: reason})
}

func TestManagerSnapshotStatesAndUnknownDoesNotCreateEntry(t *testing.T) {
	m := NewWithSettings(func(engine string) EngineSettings {
		return EngineSettings{Name: engine, MaxRequests: 1, Timeout: 20 * time.Millisecond, QuotaTimeout: 20 * time.Millisecond}
	})
	if got := m.Snapshot("unknown"); got != (AdmissionSnapshot{State: gobreaker.StateClosed}) {
		t.Fatalf("unknown snapshot = %#v", got)
	}
	if len(m.breakers) != 0 {
		t.Fatal("unknown snapshot created an entry")
	}
	closed := m.Snapshot("premium:snapshot")
	if closed != (AdmissionSnapshot{State: gobreaker.StateClosed}) {
		t.Fatalf("new breaker snapshot = %#v", closed)
	}
	failAdmission(t, m, "premium:snapshot", "transient")
	failAdmission(t, m, "premium:snapshot", "structural-quota")
	open := m.Snapshot("premium:snapshot")
	if open != (AdmissionSnapshot{State: gobreaker.StateOpen, Reason: "structural-quota"}) {
		t.Fatalf("open snapshot = %#v", open)
	}
	waitForState(t, m, "premium:snapshot", gobreaker.StateHalfOpen)
	halfOpen := m.Snapshot("premium:snapshot")
	if halfOpen != (AdmissionSnapshot{State: gobreaker.StateHalfOpen}) {
		t.Fatalf("half-open snapshot = %#v, want no structural reason", halfOpen)
	}
}

func TestAllowBooleanCompletionControlsFailureAccounting(t *testing.T) {
	m := New()
	done, _, err := m.Allow("premium:boolean")
	if err != nil {
		t.Fatal(err)
	}
	done(Completion{Kind: CompletionSuccess}) // cancellation/validation/empty outcomes are successes.
	failAdmission(t, m, "premium:boolean", "first-provider-fault")
	if got := m.Snapshot("premium:boolean"); got.State != gobreaker.StateClosed || got.Reason != "" {
		t.Fatalf("one failure after success = %#v, want closed", got)
	}
	failAdmission(t, m, "premium:boolean", "provider-fault")
	if got := m.Snapshot("premium:boolean"); got != (AdmissionSnapshot{State: gobreaker.StateOpen, Reason: "provider-fault"}) {
		t.Fatalf("two provider failures = %#v", got)
	}
}

func TestOpenSnapshotWithEmptyTripReasonStaysUnknown(t *testing.T) {
	m := New()
	failAdmission(t, m, "premium:unknown-provenance", "")
	failAdmission(t, m, "premium:unknown-provenance", "")
	_, snapshot, err := m.Allow("premium:unknown-provenance")
	if !errors.Is(err, gobreaker.ErrOpenState) {
		t.Fatalf("open breaker admission error = %v, want ErrOpenState", err)
	}
	want := AdmissionSnapshot{State: gobreaker.StateOpen, Reason: "unknown"}
	if snapshot != want {
		t.Fatalf("open snapshot with empty trip reason = %#v, want %#v", snapshot, want)
	}
	if got := m.Snapshot("premium:unknown-provenance"); got != want {
		t.Fatalf("snapshot with empty trip reason = %#v, want %#v", got, want)
	}
}

func TestAllowFreezesTripReasonAcrossOverlappingGeneration(t *testing.T) {
	m := New()
	firstDone, _, err := m.Allow("premium:overlap")
	if err != nil {
		t.Fatal(err)
	}
	tripDone, _, err := m.Allow("premium:overlap")
	if err != nil {
		t.Fatal(err)
	}
	lateDone, _, err := m.Allow("premium:overlap")
	if err != nil {
		t.Fatal(err)
	}
	firstDone(Completion{Kind: CompletionFault, Reason: "transient-network"})
	tripDone(Completion{Kind: CompletionFault, Reason: "structural-quota"})
	if got := m.Snapshot("premium:overlap"); got != (AdmissionSnapshot{State: gobreaker.StateOpen, Reason: "structural-quota"}) {
		t.Fatalf("snapshot after trip = %#v", got)
	}
	lateDone(Completion{Kind: CompletionFault, Reason: "late-transient"})
	if got := m.Snapshot("premium:overlap"); got != (AdmissionSnapshot{State: gobreaker.StateOpen, Reason: "structural-quota"}) {
		t.Fatalf("late completion rewrote trip provenance: %#v", got)
	}
}

func TestAllowHalfOpenContentionKeepsBlockedProbeSlot(t *testing.T) {
	m := NewWithSettings(func(engine string) EngineSettings {
		return EngineSettings{Name: engine, MaxRequests: 1, Timeout: 20 * time.Millisecond}
	})
	failAdmission(t, m, "premium:contention", "transient")
	failAdmission(t, m, "premium:contention", "structural-credentials")
	waitForState(t, m, "premium:contention", gobreaker.StateHalfOpen)
	entered, release := make(chan struct{}), make(chan struct{})
	probeResult := make(chan error, 1)
	go func() {
		probeDone, _, admissionErr := m.Allow("premium:contention")
		if admissionErr != nil {
			probeResult <- admissionErr
			return
		}
		close(entered)
		<-release // provider probe remains in flight until the blocked call returns.
		probeDone(Completion{Kind: CompletionSuccess})
		probeResult <- nil
	}()
	select {
	case <-entered:
	case err := <-probeResult:
		t.Fatalf("probe admission: %v", err)
	case <-time.After(time.Second):
		t.Fatal("probe did not enter")
	}
	var wg sync.WaitGroup
	const callers = 15
	denied := make(chan struct{}, callers)
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, snapshot, admissionErr := m.Allow("premium:contention")
			if errors.Is(admissionErr, gobreaker.ErrTooManyRequests) && snapshot.State == gobreaker.StateHalfOpen && snapshot.Reason == ReasonContention {
				denied <- struct{}{}
			}
		}()
	}
	for range callers {
		select {
		case <-denied:
		case <-time.After(time.Second):
			close(release)
			t.Fatal("half-open admission was not rejected")
		}
	}
	wg.Wait()
	close(release)
	if err := <-probeResult; err != nil {
		t.Fatalf("probe completion: %v", err)
	}
	if got := m.Snapshot("premium:contention"); got.State != gobreaker.StateClosed {
		t.Fatalf("successful probe state = %#v", got)
	}
}

func TestManagerConcurrentTransitionsAndSnapshots(t *testing.T) {
	m := NewWithSettings(func(engine string) EngineSettings {
		return EngineSettings{Name: engine, MaxRequests: 1, Timeout: time.Millisecond}
	})
	const goroutines, iterations = 32, 200
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			for j := 0; j < iterations; j++ {
				engine := []string{"premium:a", "premium:b"}[(id+j)%2]
				switch j % 3 {
				case 0:
					m.RecordClientError(engine, "403")
				case 1:
					m.RecordSuccess(engine)
				default:
					_ = m.Snapshot(engine)
				}
			}
		}(i)
	}
	close(start)
	wg.Wait()
}

func TestConfirmedQuotaHoldAndRetryAfter(t *testing.T) {
	t.Run("quota timeout opens on first completion and freezes reason", func(t *testing.T) {
		m := NewWithSettings(func(engine string) EngineSettings {
			return EngineSettings{Name: engine, MaxRequests: 1, Timeout: 15 * time.Millisecond, QuotaTimeout: 80 * time.Millisecond}
		})
		done, _, err := m.Allow("premium:quota-short")
		if err != nil {
			t.Fatal(err)
		}
		done(Completion{Kind: CompletionQuota, Reason: "quota_exhausted"})
		if got := m.Snapshot("premium:quota-short"); got != (AdmissionSnapshot{State: gobreaker.StateOpen, Reason: "quota_exhausted"}) {
			t.Fatalf("first quota completion snapshot = %#v", got)
		}
		if _, snap, err := m.Allow("premium:quota-short"); !errors.Is(err, gobreaker.ErrOpenState) || snap.Reason != "quota_exhausted" {
			t.Fatalf("held admission = (%#v, %v), want frozen open quota reason", snap, err)
		}
		waitForState(t, m, "premium:quota-short", gobreaker.StateHalfOpen)
	})

	t.Run("retry after overrides quota timeout and is floored by native timeout", func(t *testing.T) {
		m := NewWithSettings(func(engine string) EngineSettings {
			return EngineSettings{Name: engine, MaxRequests: 1, Timeout: 15 * time.Millisecond, QuotaTimeout: 40 * time.Millisecond}
		})
		done, _, err := m.Allow("premium:quota-retry")
		if err != nil {
			t.Fatal(err)
		}
		done(Completion{Kind: CompletionQuota, Reason: "quota_exhausted", RetryAfter: 150 * time.Millisecond})
		time.Sleep(80 * time.Millisecond)
		if got := m.State("premium:quota-retry"); got != gobreaker.StateOpen {
			t.Fatalf("state at 80ms = %v, want open", got)
		}
		waitForState(t, m, "premium:quota-retry", gobreaker.StateHalfOpen)
		if _, snap, err := m.Allow("premium:quota-retry"); err != nil || snap.State != gobreaker.StateHalfOpen {
			t.Fatalf("admission after RetryAfter = (%#v, %v), want half-open probe", snap, err)
		}
	})

	t.Run("retry after below native timeout is floored", func(t *testing.T) {
		m := NewWithSettings(func(engine string) EngineSettings {
			return EngineSettings{Name: engine, MaxRequests: 1, Timeout: 80 * time.Millisecond, QuotaTimeout: 200 * time.Millisecond}
		})
		start := time.Now()
		done, _, err := m.Allow("premium:quota-floor")
		if err != nil {
			t.Fatal(err)
		}
		done(Completion{Kind: CompletionQuota, Reason: "quota_floor", RetryAfter: 10 * time.Millisecond})
		m.breakers["premium:quota-floor"].mu.Lock()
		holdUntil := m.breakers["premium:quota-floor"].holdUntil
		m.breakers["premium:quota-floor"].mu.Unlock()
		if got := holdUntil.Sub(start); got < 80*time.Millisecond {
			t.Fatalf("effective hold = %v, want at least native timeout 80ms", got)
		}
		time.Sleep(20 * time.Millisecond)
		if got := m.State("premium:quota-floor"); got != gobreaker.StateOpen {
			t.Fatalf("state after 20ms = %v, want open", got)
		}
		waitForState(t, m, "premium:quota-floor", gobreaker.StateHalfOpen)
	})
}

func TestQuotaProbeCompletionsAndStaleCompletion(t *testing.T) {
	for _, tc := range []struct {
		name string
		c    Completion
		want gobreaker.State
	}{
		{"success recovers", Completion{Kind: CompletionSuccess}, gobreaker.StateClosed},
		{"neutral excluded", Completion{Kind: CompletionNeutral}, gobreaker.StateHalfOpen},
		{"quota reopens", Completion{Kind: CompletionQuota, Reason: "quota_again"}, gobreaker.StateOpen},
		{"fault reopens natively", Completion{Kind: CompletionFault, Reason: "transient"}, gobreaker.StateOpen},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewWithSettings(func(engine string) EngineSettings {
				return EngineSettings{Name: engine, MaxRequests: 1, Timeout: 30 * time.Millisecond, QuotaTimeout: 500 * time.Millisecond}
			})
			done, _, err := m.Allow("premium:quota-probe-" + tc.name)
			if err != nil {
				t.Fatal(err)
			}
			done(Completion{Kind: CompletionQuota, Reason: "quota_initial"})
			waitForState(t, m, "premium:quota-probe-"+tc.name, gobreaker.StateHalfOpen)
			probe, snap, err := m.Allow("premium:quota-probe-" + tc.name)
			if err != nil || snap.State != gobreaker.StateHalfOpen {
				t.Fatalf("probe admission = (%#v, %v)", snap, err)
			}
			probe(tc.c)
			if got := m.State("premium:quota-probe-" + tc.name); got != tc.want {
				t.Fatalf("state after probe = %v, want %v", got, tc.want)
			}
			if tc.c.Kind == CompletionNeutral {
				next, nextSnap, err := m.Allow("premium:quota-probe-" + tc.name)
				if err != nil || nextSnap.State != gobreaker.StateHalfOpen {
					t.Fatalf("next neutral probe = (%#v, %v)", nextSnap, err)
				}
				next(Completion{Kind: CompletionSuccess})
			}
			if tc.c.Kind == CompletionQuota {
				engine := "premium:quota-probe-" + tc.name
				if got := m.Snapshot(engine); got != (AdmissionSnapshot{State: gobreaker.StateOpen, Reason: "quota_again"}) {
					t.Fatalf("reopened quota snapshot = %#v", got)
				}
				time.Sleep(60 * time.Millisecond)
				if got := m.Snapshot(engine); got != (AdmissionSnapshot{State: gobreaker.StateOpen, Reason: "quota_again"}) {
					t.Fatalf("quota hold after native timeout = %#v", got)
				}
				if _, snap, err := m.Allow(engine); !errors.Is(err, gobreaker.ErrOpenState) || snap.Reason != "quota_again" {
					t.Fatalf("held admission = (%#v, %v), want quota_again", snap, err)
				}
				waitForState(t, m, engine, gobreaker.StateHalfOpen)
			}
			if tc.c.Kind == CompletionFault {
				time.Sleep(60 * time.Millisecond)
				if got := m.State("premium:quota-probe-" + tc.name); got != gobreaker.StateHalfOpen {
					t.Fatalf("fault state after native timeout = %v, want half-open", got)
				}
			}
		})
	}

	m := NewWithSettings(func(engine string) EngineSettings {
		return EngineSettings{Name: engine, MaxRequests: 2, Timeout: 30 * time.Millisecond, QuotaTimeout: 500 * time.Millisecond}
	})
	a, _, _ := m.Allow("premium:stale-hold")
	b, _, _ := m.Allow("premium:stale-hold")
	b(Completion{Kind: CompletionQuota, Reason: "frozen"})
	time.Sleep(60 * time.Millisecond)
	a(Completion{Kind: CompletionSuccess})
	if got := m.Snapshot("premium:stale-hold"); got != (AdmissionSnapshot{State: gobreaker.StateOpen, Reason: "frozen"}) {
		t.Fatalf("stale completion changed hold: %#v", got)
	}
	if _, snap, err := m.Allow("premium:stale-hold"); !errors.Is(err, gobreaker.ErrOpenState) || snap.Reason != "frozen" {
		t.Fatalf("held admission = (%#v, %v), want frozen", snap, err)
	}
	waitForState(t, m, "premium:stale-hold", gobreaker.StateHalfOpen)
}

func waitForState(t *testing.T, m *Manager, engine string, want gobreaker.State) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for m.Snapshot(engine).State != want && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := m.Snapshot(engine).State; got != want {
		t.Fatalf("state = %v, want %v", got, want)
	}
}
