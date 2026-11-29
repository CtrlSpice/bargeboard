package f1livetimingreceiver

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/CtrlSpice/bargeboard/internal/f1engine"
	"github.com/coder/websocket"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/component/componentstatus"
	"go.opentelemetry.io/collector/consumer/consumertest"
	"go.opentelemetry.io/collector/receiver"
	"go.opentelemetry.io/collector/receiver/receivertest"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"
)

func TestOperationalLifecycle(t *testing.T) {
	at := time.Unix(100, 0)
	want := operationalState{}
	state := operationalState{}
	step := func(input operationalInput, notice operationalNotice) {
		t.Helper()
		input.at = at
		got, effect := reduceOperational(state, input)
		if got != want || effect != notice {
			t.Fatalf("event %d: state = %+v, notice = %d; want %+v, %d", input.event, got, effect, want, notice)
		}
		state = got
	}
	want.started = at
	step(operationalInput{event: opStart}, noticeStarting)
	want.connection = true
	step(operationalInput{event: opConnected}, noticeNone)
	step(operationalInput{event: opTick}, noticeWaiting)
	want.subscription = true
	step(operationalInput{event: opBatch, snapshot: true}, noticeNone)
	step(operationalInput{event: opTick}, noticeWaiting)
	want.connectionData, want.ready, want.lastUpdate, want.updates = true, true, at, 2
	step(operationalInput{event: opBatch, updates: 2}, noticeFirstData)
	step(operationalInput{event: opTick}, noticeNone)
	want.consumerFailures++
	step(operationalInput{event: opConsumerFailure}, noticeConsumerFailure)
	want.consumerFailures++
	step(operationalInput{event: opConsumerFailure}, noticeNone)
	at = at.Add(time.Second)
	want.connection, want.subscription, want.connectionData = false, false, false
	want.outage, want.outageStarted, want.outages = true, at, 1
	step(operationalInput{event: opOutage}, noticeOutage)
	want.retryAt = at.Add(4 * time.Second)
	step(operationalInput{event: opSchedule, delay: 4 * time.Second}, noticeProgress)
	at = at.Add(2 * time.Second)
	if state.currentOutageDuration(at) != 2*time.Second || state.nextDelay(at) != 2*time.Second {
		t.Fatal("incorrect outage progress")
	}
	step(operationalInput{event: opTick}, noticeProgress)
	at = at.Add(2 * time.Second)
	want.retryAt, want.attempts = time.Time{}, 1
	step(operationalInput{event: opAttempt}, noticeNone)
	step(operationalInput{event: opOutage}, noticeNone)
	want.connection = true
	step(operationalInput{event: opConnected}, noticeNone)
	// Feed-before-completion counts envelopes but cannot establish recovery alone.
	want.updates, want.lastUpdate, want.connectionData = 3, at, true
	step(operationalInput{event: opBatch, updates: 1}, noticeNone)
	want.subscription, want.outage, want.outageStarted, want.recoveries = true, false, time.Time{}, 1
	want.closedOutageDuration = 4 * time.Second
	step(operationalInput{event: opBatch, snapshot: true}, noticeRecovered)
	step(operationalInput{event: opBatch, snapshot: true}, noticeNone)
	at = at.Add(time.Second)
	want.connection, want.subscription, want.connectionData = false, false, false
	want.outage, want.outageStarted, want.outages, want.stopped = true, at, 2, true
	step(operationalInput{event: opInvalid}, noticeInvalid)
	want.summarized = true
	step(operationalInput{event: opFinish}, noticeSummary)
	step(operationalInput{event: opFinish}, noticeNone)
	step(operationalInput{event: opTick}, noticeStopped)
	step(operationalInput{event: opConnected}, noticeNone)
	step(operationalInput{event: opBatch, snapshot: true, updates: 100}, noticeNone)
	step(operationalInput{event: opOutage}, noticeNone)
	step(operationalInput{event: opConsumerFailure}, noticeNone)
}

func TestOperationalRecoveryRequiresCurrentConnectionEvidence(t *testing.T) {
	at := time.Unix(1, 0)
	initial := operationalState{started: at, outageStarted: at, outage: true, outages: 1}
	for _, tc := range []struct {
		name    string
		events  []operationalInput
		want    operationalState
		notices []operationalNotice
	}{
		{"empty completion", []operationalInput{{event: opConnected}, {event: opBatch, snapshot: true}},
			operationalState{started: at, outageStarted: at, outage: true, outages: 1, connection: true, subscription: true}, []operationalNotice{noticeNone, noticeNone}},
		{"nonempty snapshot", []operationalInput{{event: opConnected}, {event: opBatch, snapshot: true, updates: 3}},
			operationalState{started: at, outages: 1, connection: true, subscription: true, connectionData: true, ready: true, recoveries: 1, updates: 3, lastUpdate: at}, []operationalNotice{noticeNone, noticeFirstData}},
		{"flapping loses feed evidence", []operationalInput{{event: opConnected}, {event: opBatch, updates: 1}, {event: opOutage}, {event: opConnected}, {event: opBatch, snapshot: true}},
			operationalState{started: at, outageStarted: at, outage: true, outages: 1, connection: true, subscription: true, updates: 1, lastUpdate: at}, []operationalNotice{noticeNone, noticeNone, noticeNone, noticeNone, noticeNone}},
		{"canceled backoff", []operationalInput{{event: opSchedule, delay: time.Second}, {event: opFinish}},
			operationalState{started: at, outageStarted: at, outage: true, outages: 1, stopped: true, summarized: true}, []operationalNotice{noticeProgress, noticeSummary}},
		{"source stopped", []operationalInput{{event: opSourceStopped}, {event: opFinish}},
			operationalState{started: at, outageStarted: at, outage: true, outages: 1, stopped: true, summarized: true}, []operationalNotice{noticeSourceStopped, noticeSummary}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := initial
			var notices []operationalNotice
			for _, in := range tc.events {
				in.at = at
				var n operationalNotice
				s, n = reduceOperational(s, in)
				notices = append(notices, n)
			}
			if s != tc.want || !reflect.DeepEqual(notices, tc.notices) {
				t.Fatalf("got %+v / %v; want %+v / %v", s, notices, tc.want, tc.notices)
			}
		})
	}
}

func TestOperationalRetainsOutageDurations(t *testing.T) {
	origin := time.Unix(1000, 0)
	state := operationalState{}
	step := func(seconds int, event operationalEvent, updates int, want operationalState, notice operationalNotice, timing operationalDurations) {
		t.Helper()
		at := origin.Add(time.Duration(seconds) * time.Second)
		got, effect := reduceOperational(state, operationalInput{event: event, at: at, snapshot: event == opBatch, updates: updates})
		if got != want || effect != notice || operationalTiming(state, got, at) != timing {
			t.Fatalf("event %v at %d: state=%+v effect=%v timing=%+v; want %+v %v %+v", event, seconds, got, effect, operationalTiming(state, got, at), want, notice, timing)
		}
		state = got
	}
	want := operationalState{started: origin}
	step(0, opStart, 0, want, noticeStarting, operationalDurations{})
	want.connection = true
	step(0, opConnected, 0, want, noticeNone, operationalDurations{})
	want.subscription, want.connectionData, want.ready, want.updates, want.lastUpdate = true, true, true, 1, origin
	step(0, opBatch, 1, want, noticeFirstData, operationalDurations{})
	want.connection, want.subscription, want.connectionData = false, false, false
	want.outage, want.outages, want.outageStarted = true, 1, origin.Add(time.Hour)
	step(3600, opOutage, 0, want, noticeOutage, operationalDurations{run: time.Hour})
	want.connection = true
	step(3607, opConnected, 0, want, noticeNone, operationalDurations{3607 * time.Second, 7 * time.Second, 7 * time.Second})
	want.subscription, want.connectionData, want.outage, want.outageStarted = true, true, false, time.Time{}
	want.updates, want.recoveries, want.lastUpdate, want.closedOutageDuration = 2, 1, origin.Add(3610*time.Second), 10*time.Second
	step(3610, opBatch, 1, want, noticeRecovered, operationalDurations{3610 * time.Second, 10 * time.Second, 10 * time.Second})
	step(3620, opTick, 0, want, noticeNone, operationalDurations{run: 3620 * time.Second, totalOutage: 10 * time.Second})
	want.connection, want.subscription, want.connectionData = false, false, false
	want.outage, want.outages, want.outageStarted = true, 2, origin.Add(2*time.Hour)
	step(7200, opOutage, 0, want, noticeOutage, operationalDurations{run: 2 * time.Hour, totalOutage: 10 * time.Second})
	want.stopped, want.summarized = true, true
	step(7225, opFinish, 0, want, noticeSummary, operationalDurations{7225 * time.Second, 25 * time.Second, 35 * time.Second})
	step(7225, opFinish, 0, want, noticeNone, operationalDurations{7225 * time.Second, 25 * time.Second, 35 * time.Second})
}

func TestOperationalFirstDataClosesPriorOutageWithoutResumedClaim(t *testing.T) {
	at := time.Unix(1000, 0)
	before := operationalState{started: at.Add(-time.Hour), outage: true, outageStarted: at.Add(-12 * time.Second), outages: 1, connection: true}
	got, notice := reduceOperational(before, operationalInput{event: opBatch, at: at, snapshot: true, updates: 2})
	want := operationalState{started: before.started, connection: true, subscription: true, connectionData: true, ready: true, outages: 1, recoveries: 1, updates: 2, lastUpdate: at, closedOutageDuration: 12 * time.Second}
	if got != want || notice != noticeFirstData || operationalTiming(before, got, at) != (operationalDurations{time.Hour, 12 * time.Second, 12 * time.Second}) {
		t.Fatalf("first data closure = %+v / %v / %+v", got, notice, operationalTiming(before, got, at))
	}
}

func TestOperationalPreAttemptLoggingCancellation(t *testing.T) {
	for _, test := range []struct {
		name    string
		blocked time.Duration
		cancel  bool
	}{
		{"cancel at eligibility", 0, true},
		{"cancel past eligibility", 20 * time.Second, true},
		{"commit after slow notice", 20 * time.Second, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				reader := sdkmetric.NewManualReader()
				provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
				defer func() { _ = provider.Shutdown(t.Context()) }()
				entered, release := make(chan struct{}), make(chan struct{})
				releaseLog := sync.OnceFunc(func() { close(release) })
				progressCount := 0
				core, logs := observer.New(zap.InfoLevel)
				settings := receivertest.NewNopSettings(Type)
				settings.ID, settings.MeterProvider = component.NewID(Type), provider
				settings.Logger = zap.New(core, zap.Hooks(func(entry zapcore.Entry) error {
					if strings.Contains(entry.Message, "reconnect progress") {
						progressCount++
						if progressCount == 2 {
							close(entered)
							<-release
						}
					}
					return nil
				}))
				r := newLiveTimingReceiver(connectionTestConfig(t, "http://127.0.0.1"), settings)
				var err error
				r.operational, err = newOperationalReporter(t.Context(), settings)
				if err != nil {
					t.Fatal(err)
				}
				requests := make(chan struct{}, 1)
				r.client = &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
					requests <- struct{}{}
					return httptest.NewRecorder().Result(), nil
				})}
				r.retryDelay = func(int) time.Duration { return 30 * time.Second }
				ctx, cancel := context.WithCancel(t.Context())
				r.cancel, r.done = cancel, make(chan struct{})
				defer func() {
					cancel()
					releaseLog()
					if err := r.Shutdown(context.Background()); err != nil {
						t.Error(err)
					}
				}()
				origin := time.Now()
				// Drive the actual run, including its wait and connect call site.
				// Only its second progress notice blocks; scheduling has completed.
				r.operational.apply(operationalInput{event: opStart})
				socket := newLivenessSocket()
				go r.run(ctx, &signalRConnection{conn: socket}, r.done)
				socket.reads <- livenessRead{err: errors.New("synthetic transport failure")}
				time.Sleep(30 * time.Second)
				<-entered
				time.Sleep(test.blocked)
				wantState := operationalState{started: origin, outageStarted: origin, retryAt: origin.Add(30 * time.Second), outage: true, outages: 1}
				if got := *r.operational.state.Load(); got != wantState {
					t.Fatalf("uncommitted attempt state = %+v, want %+v", got, wantState)
				}
				wantFields := map[string]any{"attempt": int64(0), "run_elapsed_seconds": float64(0), "outage_duration_seconds": float64(0), "total_outage_duration_seconds": float64(0), "next_delay_seconds": float64(30), "connection_active": false, "subscription_active": false, "normalized_updates": int64(0)}
				progress := logs.FilterMessageSnippet("reconnect progress").All()
				if len(progress) != 2 || !reflect.DeepEqual(progress[0].ContextMap(), wantFields) {
					t.Fatalf("scheduled progress = %+v", progress)
				}
				wantFields["run_elapsed_seconds"], wantFields["outage_duration_seconds"], wantFields["total_outage_duration_seconds"], wantFields["next_delay_seconds"] = float64(30), float64(30), float64(30), float64(0)
				if !reflect.DeepEqual(progress[1].ContextMap(), wantFields) {
					t.Fatalf("pre-attempt progress = %+v, want %+v", progress[1].ContextMap(), wantFields)
				}
				wantMetrics := zeroOperationalMetrics("f1livetiming")
				wantMetrics[metricPrefix+"outages"].Points[0].Value = 1
				wantMetrics[metricPrefix+"outage_active"].Points[0].Value = 1
				elapsed := (30*time.Second + test.blocked).Seconds()
				wantMetrics[metricPrefix+"outage_duration"].Points[0].Value = elapsed
				if got := collectOperational(t, reader); !reflect.DeepEqual(got, wantMetrics) {
					t.Fatalf("uncommitted metrics = %#v, want %#v", got, wantMetrics)
				}
				if test.cancel {
					cancel()
				}
				releaseLog()
				<-r.done
				wantState.retryAt, wantState.stopped, wantState.summarized = time.Time{}, true, true
				wantRequests, wantLogs := 0, 5
				if !test.cancel {
					wantState.attempts = 1
					wantMetrics[metricPrefix+"reconnect_attempts"].Points[0].Value = 1
					wantFields["attempt"] = int64(1)
					wantRequests, wantLogs = 1, 6 // The synthetic preflight then stops on missing affinity.
				}
				if got := *r.operational.state.Load(); got != wantState || len(requests) != wantRequests {
					t.Fatalf("run = %+v, requests=%d; want %+v, %d", got, len(requests), wantState, wantRequests)
				}
				if got := collectOperational(t, reader); !reflect.DeepEqual(got, wantMetrics) {
					t.Fatalf("final metrics = %#v, want %#v", got, wantMetrics)
				}
				wantFields["run_elapsed_seconds"], wantFields["outage_duration_seconds"], wantFields["total_outage_duration_seconds"] = elapsed, elapsed, elapsed
				wantFields["outages"], wantFields["recoveries"], wantFields["consumer_failures"], wantFields["unresolved_outage"] = int64(1), int64(0), int64(0), true
				wantFields["invalid_unicode_updates"] = int64(0)
				summary := logs.FilterMessageSnippet("interruption summary").All()
				if len(summary) != 1 || !reflect.DeepEqual(summary[0].ContextMap(), wantFields) {
					t.Fatalf("summary = %+v, want %+v", summary, wantFields)
				}
				if logs.Len() != wantLogs || logs.FilterMessageSnippet("First Live Timing").Len() != 0 || logs.FilterMessage(recoveryMessage).Len() != 0 {
					t.Fatalf("unexpected outcome claims: %+v", logs.All())
				}
			})
		})
	}
}

// Err keeps the real context semantics and records whether admission checks it
// inside the reporting critical section. TryLock is nonblocking, including when
// a periodic notice owns the mutex while another goroutine requests admission.
type attemptLockContext struct {
	context.Context
	reporter *operationalReporter
	checks   chan bool
}

func (c attemptLockContext) Err() error {
	held := true
	if c.reporter.mu.TryLock() {
		held = false
		c.reporter.mu.Unlock()
	}
	c.checks <- held
	return c.Context.Err()
}

func TestOperationalAttemptCommitChecksCancellationUnderLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader := sdkmetric.NewManualReader()
		provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		defer func() { _ = provider.Shutdown(t.Context()) }()
		entered, release := make(chan struct{}), make(chan struct{})
		releaseLog := sync.OnceFunc(func() { close(release) })
		progressCount := 0
		core, logs := observer.New(zap.InfoLevel)
		settings := receivertest.NewNopSettings(Type)
		settings.ID, settings.MeterProvider = component.NewID(Type), provider
		settings.Logger = zap.New(core, zap.Hooks(func(entry zapcore.Entry) error {
			if strings.Contains(entry.Message, "reconnect progress") {
				progressCount++
				if progressCount == 2 {
					close(entered)
					<-release
				}
			}
			return nil
		}))
		r, err := newOperationalReporter(t.Context(), settings)
		if err != nil {
			t.Fatal(err)
		}
		defer func() {
			releaseLog()
			if err := r.stop(context.Background()); err != nil {
				t.Error(err)
			}
		}()
		host := &statusHost{events: make(chan *componentstatus.Event, 8)}
		r.host = host
		r.apply(operationalInput{event: opStart})
		r.apply(operationalInput{event: opOutage})
		r.apply(operationalInput{event: opSchedule, delay: 30 * time.Second})
		time.Sleep(30 * time.Second)
		periodicDone := make(chan struct{})
		go func() { r.apply(operationalInput{event: opTick}); close(periodicDone) }()
		<-entered
		before, beforeLogs, beforeStatuses := *r.state.Load(), logs.Len(), len(host.events)
		base, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		checks := make(chan bool, 2)
		ctx := attemptLockContext{Context: base, reporter: r, checks: checks}
		requesting, result := make(chan struct{}), make(chan bool, 1)
		go func() { close(requesting); result <- r.beginAttempt(ctx) }()
		<-requesting
		// No synctest.Wait while a mutex waiter exists. Cancellation precedes
		// releasing the actual periodic notice's critical section.
		cancel(errors.New("private cancellation cause"))
		releaseLog()
		<-periodicDone
		if <-result {
			t.Fatal("canceled admission succeeded after periodic reporting")
		}
		if len(checks) != 1 || !<-checks {
			t.Fatal("cancellation was not checked inside the commit lock")
		}
		if got := *r.state.Load(); got != before || logs.Len() != beforeLogs || len(host.events) != beforeStatuses {
			t.Fatalf("rejected admission changed state or output: %+v", got)
		}
		wantMetrics := zeroOperationalMetrics("f1livetiming")
		wantMetrics[metricPrefix+"outages"].Points[0].Value = 1
		wantMetrics[metricPrefix+"outage_active"].Points[0].Value = 1
		wantMetrics[metricPrefix+"outage_duration"].Points[0].Value = 30
		if got := collectOperational(t, reader); !reflect.DeepEqual(got, wantMetrics) {
			t.Fatalf("rejected admission metrics = %#v, want %#v", got, wantMetrics)
		}
		// With no other mutex owner, this also deterministically rejects moving
		// Err outside the lock, independent of how the contended case was scheduled.
		ctx.Context = t.Context()
		if !r.beginAttempt(ctx) {
			t.Fatal("live admission failed")
		}
		if len(checks) != 1 || !<-checks {
			t.Fatal("live context was checked outside the commit lock")
		}
		before.attempts++
		before.retryAt = time.Time{}
		if got := *r.state.Load(); got != before || logs.Len() != beforeLogs || len(host.events) != beforeStatuses {
			t.Fatalf("commit state/output = %+v, want %+v and no output", got, before)
		}
		wantMetrics[metricPrefix+"reconnect_attempts"].Points[0].Value = 1
		if got := collectOperational(t, reader); !reflect.DeepEqual(got, wantMetrics) {
			t.Fatalf("commit metrics = %#v, want %#v", got, wantMetrics)
		}
	})
}

// Wrap the public SDK API to expose entry to Unregister, without changing the
// SDK's locking. Channel blocking is also usable with a noop provider.
type cleanupTestProvider struct {
	metric.MeterProvider
	entered, release               chan struct{}
	registrationErr, unregisterErr error
	calls                          atomic.Int64
	callbacks                      []metric.Callback
}

func (p *cleanupTestProvider) Meter(name string, opts ...metric.MeterOption) metric.Meter {
	return cleanupTestMeter{Meter: p.MeterProvider.Meter(name, opts...), provider: p}
}

type cleanupTestMeter struct {
	metric.Meter
	provider *cleanupTestProvider
}

func (m cleanupTestMeter) RegisterCallback(callback metric.Callback, instruments ...metric.Observable) (metric.Registration, error) {
	reg, err := m.Meter.RegisterCallback(callback, instruments...)
	if err != nil {
		return reg, err
	}
	p := m.provider
	p.callbacks = append(p.callbacks, callback)
	return cleanupTestRegistration{Registration: reg, entered: p.entered, release: p.release, err: p.unregisterErr, calls: &p.calls}, p.registrationErr
}

type cleanupTestRegistration struct {
	metric.Registration
	entered, release chan struct{}
	err              error
	calls            *atomic.Int64
}

func (r cleanupTestRegistration) Unregister() error {
	r.calls.Add(1)
	if r.entered != nil {
		close(r.entered)
	}
	if r.release != nil {
		<-r.release
	}
	return errors.Join(r.Registration.Unregister(), r.err)
}

func cleanupTestShared(t *testing.T, settings receiver.Settings) (*receiverMap, *sharedReceiver, *Config) {
	t.Helper()
	m := newReceiverMap()
	cfg := createDefaultConfig().(*Config)
	cfg.Auth.TokenFile = "unused-synthetic-path"
	r, err := m.receiver(t.Context(), cfg, settings)
	if err != nil {
		t.Fatal(err)
	}
	return m, r, cfg
}

func requireCleanupReservation(t *testing.T, m *receiverMap, shared *sharedReceiver, cfg *Config, settings receiver.Settings) {
	t.Helper()
	if got, err := m.receiver(t.Context(), cfg, settings); got != nil || err != errReceiverStopping {
		t.Fatalf("stopping factory = %v, %v", got, err)
	}
	if err := shared.Start(t.Context(), nil); err != errReceiverStopping {
		t.Fatalf("stopping Start = %v", err)
	}
	m.mu.Lock()
	reserved := m.receivers[cfg] == shared
	m.mu.Unlock()
	if !reserved {
		t.Fatal("cleanup lost the factory reservation")
	}
	select {
	case <-shared.receiver.operational.stopDone:
		t.Fatal("cleanup completed while blocked")
	default:
	}
}

func TestOperationalCleanupDeadlineWithAdmittedObserver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		provider := &cleanupTestProvider{MeterProvider: noop.NewMeterProvider(), unregisterErr: errors.New("synthetic unregister failure")}
		settings := receivertest.NewNopSettings(Type)
		settings.MeterProvider = provider
		m, shared, cfg := cleanupTestShared(t, settings)
		r := shared.receiver
		// Input has already completed; only metric observations hold ownership.
		r.done = make(chan struct{})
		close(r.done)
		r.operational.apply(operationalInput{event: opConnected})
		o := &blockedCallbackObserver{entered: make(chan struct{}), release: make(chan struct{})}
		observed := make(chan error, 1)
		go func() { observed <- provider.callbacks[0](t.Context(), o) }()
		<-o.entered
		ctx, cancel := context.WithTimeoutCause(t.Context(), time.Millisecond, errors.New("private shutdown cause"))
		defer cancel()
		// Expire while the observer is admitted, before the cleanup worker tries
		// its RWMutex: mutex waits are not durably blocked in synctest.
		time.Sleep(time.Millisecond)
		if err := shared.Shutdown(ctx); err != context.DeadlineExceeded {
			t.Fatalf("Shutdown = %v", err)
		}
		requireCleanupReservation(t, m, shared, cfg, settings)
		// A longer-waiting caller must not hold shared stopOnce across its wait.
		joined := make(chan error, 1)
		go func() { joined <- shared.Shutdown(t.Context()) }()
		if err := shared.Shutdown(ctx); err != context.DeadlineExceeded {
			t.Fatalf("second Shutdown = %v", err)
		}
		close(o.release)
		if err := <-observed; err != nil {
			t.Fatal(err)
		}
		if err := <-joined; err != nil {
			t.Fatal(err)
		}
		if provider.calls.Load() != 1 {
			t.Fatal("cleanup ran more than once")
		}
		if want := []any{int64(1), int64(0), int64(0), float64(0)}; !reflect.DeepEqual(o.values, want) {
			t.Fatalf("admitted observations = %v", o.values)
		}
		provider.unregisterErr = nil
		recreated, err := m.receiver(t.Context(), cfg, settings)
		if err != nil || recreated == shared {
			t.Fatalf("recreation = %v, %v", recreated, err)
		}
		late := &callbackObservations{}
		if err := provider.callbacks[0](t.Context(), late); err != nil || len(late.values) != 0 {
			t.Fatalf("old observations after recreation = %v, %v", late.values, err)
		}
		if err := recreated.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}

func TestOperationalCleanupDeadlineWithOtherSDKCallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader := sdkmetric.NewManualReader()
		sdk := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		defer func() { _ = sdk.Shutdown(t.Context()) }()
		provider := &cleanupTestProvider{MeterProvider: sdk, entered: make(chan struct{})}
		settings := receivertest.NewNopSettings(Type)
		settings.ID, settings.MeterProvider = component.NewID(Type), provider
		m, shared, cfg := cleanupTestShared(t, settings)
		r := shared.receiver
		r.done = make(chan struct{})
		close(r.done)
		r.operational.apply(operationalInput{event: opConnected})
		r.operational.apply(operationalInput{event: opBatch, snapshot: true, updates: 3})
		otherMeter := sdk.Meter("synthetic-other-component")
		gauge, err := otherMeter.Int64ObservableGauge("synthetic_other")
		if err != nil {
			t.Fatal(err)
		}
		entered, release := make(chan struct{}), make(chan struct{})
		other, err := otherMeter.RegisterCallback(func(context.Context, metric.Observer) error { close(entered); <-release; return nil }, gauge)
		if err != nil {
			t.Fatal(err)
		}
		collected := make(chan error, 1)
		go func() { var data metricdata.ResourceMetrics; collected <- reader.Collect(t.Context(), &data) }()
		<-entered
		if !r.operational.callbackMu.TryLock() {
			t.Fatal("F1 callback lock unexpectedly held")
		}
		r.operational.callbackMu.Unlock()
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		time.Sleep(time.Millisecond)
		if err := shared.Shutdown(ctx); err != context.DeadlineExceeded {
			t.Fatalf("Shutdown = %v", err)
		}
		<-provider.entered // The worker has reached the actual SDK Unregister.
		requireCleanupReservation(t, m, shared, cfg, settings)
		select {
		case <-r.operational.cleanupDone:
			t.Fatal("Unregister escaped the other SDK callback")
		default:
		}
		// Also cancel a live caller while Unregister is blocked on the SDK's
		// pipeline mutex, without attempting unsupported reentrant collection.
		waiting, cancelWaiting := context.WithCancelCause(t.Context())
		result := make(chan error, 1)
		go func() { result <- shared.Shutdown(waiting) }()
		cancelWaiting(errors.New("private cancellation cause"))
		if err := <-result; err != context.Canceled {
			t.Fatalf("canceled Shutdown = %v", err)
		}
		close(release)
		if err := <-collected; err != nil {
			t.Fatal(err)
		}
		<-r.operational.stopDone
		if err := other.Unregister(); err != nil {
			t.Fatal(err)
		}
		provider.entered = nil
		recreated, err := m.receiver(t.Context(), cfg, settings)
		if err != nil {
			t.Fatal(err)
		}
		want := zeroOperationalMetrics("f1livetiming")
		want[metricPrefix+"normalized_updates"].Points[0].Value = 3
		if got := collectOperational(t, reader); !reflect.DeepEqual(got, want) {
			t.Fatalf("recreated metrics = %#v, want %#v", got, want)
		}
		if err := recreated.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}

func TestOperationalCleanupDeadlineWithPeriodicJoin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		entered, release := make(chan struct{}), make(chan struct{})
		core, logs := observer.New(zap.InfoLevel)
		settings := receivertest.NewNopSettings(Type)
		settings.Logger = zap.New(core, zap.Hooks(func(entry zapcore.Entry) error {
			if strings.HasPrefix(entry.Message, "Live Timing input stopped;") {
				close(entered)
				<-release
			}
			return nil
		}))
		m, shared, cfg := cleanupTestShared(t, settings)
		r := shared.receiver
		ctx, cancel := context.WithCancel(t.Context())
		r.cancel, r.done = cancel, make(chan struct{})
		r.operational.start(nil)
		socket := newLivenessSocket()
		go r.run(ctx, &signalRConnection{conn: socket}, r.done)
		socket.reads <- livenessRead{contents: incrementalClose}
		<-r.done
		time.Sleep(30 * time.Second)
		<-entered
		shutdown, stop := context.WithTimeout(t.Context(), time.Millisecond)
		defer stop()
		started := time.Now()
		if err := shared.Shutdown(shutdown); err != context.DeadlineExceeded || time.Since(started) != time.Millisecond {
			t.Fatalf("Shutdown = %v after %s", err, time.Since(started))
		}
		requireCleanupReservation(t, m, shared, cfg, settings)
		if logs.FilterMessageSnippet("interruption summary").Len() != 1 {
			t.Fatal("reporter cleanup manufactured a run summary")
		}
		close(release)
		<-r.operational.stopDone
		recreated, err := m.receiver(t.Context(), cfg, settings)
		if err != nil {
			t.Fatal(err)
		}
		if err := recreated.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}

func TestOperationalCleanupConcurrentShutdownCallers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		provider := &cleanupTestProvider{MeterProvider: noop.NewMeterProvider(), entered: make(chan struct{}), release: make(chan struct{})}
		settings := receivertest.NewNopSettings(Type)
		settings.MeterProvider = provider
		m, shared, cfg := cleanupTestShared(t, settings)
		// This receiver was constructed but never started. Its first caller may
		// wait indefinitely without imposing that wait on a later caller.
		first := make(chan error, 1)
		go func() { first <- shared.Shutdown(t.Context()) }()
		<-provider.entered
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		at := time.Now()
		if err := shared.Shutdown(ctx); err != context.DeadlineExceeded || time.Since(at) != time.Millisecond {
			t.Fatalf("second Shutdown = %v after %s", err, time.Since(at))
		}
		requireCleanupReservation(t, m, shared, cfg, settings)
		close(provider.release)
		if err := <-first; err != nil {
			t.Fatal(err)
		}
		if err := shared.Shutdown(t.Context()); err != nil {
			t.Fatalf("previous caller's timeout became sticky: %v", err)
		}
		if provider.calls.Load() != 1 {
			t.Fatal("concurrent callers duplicated cleanup")
		}
	})
}

func TestOperationalCleanupFailedStartPreservesCause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		provider := &cleanupTestProvider{MeterProvider: noop.NewMeterProvider(), entered: make(chan struct{}), release: make(chan struct{}), unregisterErr: errors.New("private unregister failure")}
		settings := receivertest.NewNopSettings(Type)
		core, logs := observer.New(zap.WarnLevel)
		settings.Logger, settings.MeterProvider = zap.New(core), provider
		m := newReceiverMap()
		cfg := connectionTestConfig(t, "http://127.0.0.1")
		shared, err := m.receiver(t.Context(), cfg, settings)
		if err != nil {
			t.Fatal(err)
		}
		shared.receiver.client = &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) { return httptest.NewRecorder().Result(), nil })}
		ctx, cancel := context.WithTimeoutCause(t.Context(), time.Millisecond, errors.New("private start deadline"))
		defer cancel()
		err = shared.Start(ctx, nil)
		if !errors.Is(err, f1engine.ErrInvalidLiveTimingData) || !errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "private") {
			t.Fatalf("Start lost its sanitized cause or cleanup deadline: %v", err)
		}
		<-provider.entered
		requireCleanupReservation(t, m, shared, cfg, settings)
		close(provider.release)
		<-shared.receiver.operational.stopDone
		if logs.FilterMessage("Live Timing internal metric callback cleanup failed").Len() != 1 {
			t.Fatal("eventual cleanup failure was not reported")
		}
		if logs.FilterMessageSnippet("interruption summary").Len() != 0 {
			t.Fatal("failed Start manufactured a run summary")
		}
		provider.entered, provider.release, provider.unregisterErr = nil, nil, nil
		recreated, err := m.receiver(t.Context(), cfg, settings)
		if err != nil {
			t.Fatal(err)
		}
		if err := recreated.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}

func TestOperationalCleanupPartialRegistrationDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cause := errors.New("synthetic partial registration")
		provider := &cleanupTestProvider{MeterProvider: noop.NewMeterProvider(), entered: make(chan struct{}), release: make(chan struct{}), registrationErr: cause}
		settings := receivertest.NewNopSettings(Type)
		settings.MeterProvider = provider
		ctx, cancel := context.WithTimeout(t.Context(), time.Millisecond)
		defer cancel()
		if r, err := newOperationalReporter(ctx, settings); r != nil || !errors.Is(err, cause) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("partial construction = %v, %v", r, err)
		}
		<-provider.entered
		observed := &callbackObservations{}
		if err := provider.callbacks[0](t.Context(), observed); err != nil || len(observed.values) != 0 {
			t.Fatal("partial registration emitted observations")
		}
		close(provider.release)
		synctest.Wait()
		if provider.calls.Load() != 1 {
			t.Fatal("partial registration cleanup not singular")
		}
	})
}

func TestOperationalCleanupNeverStartedWithoutReporter(t *testing.T) {
	r := newLiveTimingReceiver(nil, receivertest.NewNopSettings(Type))
	if err := r.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := r.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := r.Shutdown(ctx); err != context.Canceled {
		t.Fatalf("canceled Shutdown = %v", err)
	}
}

type metricPoint struct {
	Receiver string
	Value    float64
}
type metricResult struct {
	Unit, Kind string
	Points     []metricPoint
}

// Independent metadata oracle: do not read descriptions from instrument specs.
var expectedOperationalDescriptions = map[string]string{
	"otelcol_f1livetiming_connection_active":       "Established Live Timing transport with Subscribe written (1 or 0); not confirmed input or export.",
	"otelcol_f1livetiming_subscription_active":     "Current connection has a fully normalized Subscribe completion (1 or 0); updates may still be absent.",
	"otelcol_f1livetiming_outage_active":           "Unresolved detected input interruption (1 or 0), including a terminally stopped input.",
	"otelcol_f1livetiming_outages":                 "Detected Live Timing input interruption episodes, including terminal failures.",
	"otelcol_f1livetiming_reconnect_attempts":      "Actual Live Timing reconnect calls, excluding initial startup and canceled waits.",
	"otelcol_f1livetiming_recoveries":              "Input outages closed by validated subscription and normalized updates; not racing export success.",
	"otelcol_f1livetiming_outage_duration":         "Process seconds in the current unresolved input outage; zero after recovery.",
	"otelcol_f1livetiming_normalized_updates":      "Envelopes in fully normalized input batches, not cars, datapoints, or exported racing signals.",
	"otelcol_f1livetiming_last_update_age":         "Process seconds since local acceptance of a nonempty normalized batch; omitted before first input, not source freshness.",
	"otelcol_f1livetiming_consumer_failures":       "Failed normalized-batch state reductions or post-reduction consumer calls, counted independently of input outages.",
	"otelcol_f1livetiming_invalid_unicode_updates": "Envelopes with malformed Unicode scalar escapes in fully normalized payloads; not rejected input or dropped racing signals.",
}

func collectOperational(t *testing.T, reader *sdkmetric.ManualReader) map[string]metricResult {
	t.Helper()
	var data metricdata.ResourceMetrics
	if err := reader.Collect(t.Context(), &data); err != nil {
		t.Fatal(err)
	}
	result := map[string]metricResult{}
	for _, scope := range data.ScopeMetrics {
		if scope.Scope.Name != "github.com/CtrlSpice/bargeboard/receiver/f1livetimingreceiver" || scope.Scope.Version != "" || scope.Scope.SchemaURL != "" || scope.Scope.Attributes.Len() != 0 {
			t.Fatalf("unexpected scope: %+v", scope.Scope)
		}
		for _, m := range scope.Metrics {
			if want, ok := expectedOperationalDescriptions[m.Name]; !ok || m.Description != want {
				t.Fatalf("%s description = %q, want %q", m.Name, m.Description, want)
			}
			r := metricResult{Unit: m.Unit}
			add := func(attrs attribute.Set, value float64, start, end time.Time, exemplars int) {
				t.Helper()
				id, ok := attrs.Value("receiver")
				if !ok || attrs.Len() != 1 || id.Type() != attribute.STRING || end.IsZero() || (!start.IsZero() && start.After(end)) || exemplars != 0 {
					t.Fatalf("unexpected datapoint: %v %v %v %d", attrs, start, end, exemplars)
				}
				r.Points = append(r.Points, metricPoint{id.AsString(), value})
			}
			switch d := m.Data.(type) {
			case metricdata.Sum[int64]:
				if !d.IsMonotonic || d.Temporality != metricdata.CumulativeTemporality {
					t.Fatalf("wrong sum contract: %+v", d)
				}
				r.Kind = "Int64Counter"
				for _, p := range d.DataPoints {
					add(p.Attributes, float64(p.Value), p.StartTime, p.Time, len(p.Exemplars))
				}
			case metricdata.Gauge[int64]:
				r.Kind = "Int64Gauge"
				for _, p := range d.DataPoints {
					add(p.Attributes, float64(p.Value), p.StartTime, p.Time, len(p.Exemplars))
				}
			case metricdata.Gauge[float64]:
				r.Kind = "Float64Gauge"
				for _, p := range d.DataPoints {
					add(p.Attributes, p.Value, p.StartTime, p.Time, len(p.Exemplars))
				}
			default:
				t.Fatalf("unexpected aggregation %T", d)
			}
			sort.Slice(r.Points, func(i, j int) bool { return r.Points[i].Receiver < r.Points[j].Receiver })
			if _, exists := result[m.Name]; exists {
				t.Fatalf("duplicate metric %s", m.Name)
			}
			result[m.Name] = r
		}
	}
	return result
}

func zeroOperationalMetrics(id string) map[string]metricResult {
	result := map[string]metricResult{}
	for _, spec := range []struct{ name, unit, kind string }{
		{"connection_active", "1", "Int64Gauge"}, {"subscription_active", "1", "Int64Gauge"}, {"outage_active", "1", "Int64Gauge"},
		{"outage_duration", "s", "Float64Gauge"},
		{"outages", "{outage}", "Int64Counter"}, {"reconnect_attempts", "{attempt}", "Int64Counter"},
		{"recoveries", "{recovery}", "Int64Counter"}, {"normalized_updates", "{update}", "Int64Counter"}, {"consumer_failures", "{failure}", "Int64Counter"},
		{"invalid_unicode_updates", "{update}", "Int64Counter"},
	} {
		result[metricPrefix+spec.name] = metricResult{spec.unit, spec.kind, []metricPoint{{id, 0}}}
	}
	return result
}

func TestOperationalMetricsLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader, other := sdkmetric.NewManualReader(), sdkmetric.NewManualReader()
		provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader), sdkmetric.WithReader(other))
		defer func() { _ = provider.Shutdown(t.Context()) }()
		settings := receivertest.NewNopSettings(Type)
		settings.ID = component.NewID(Type)
		settings.MeterProvider = provider
		r, err := newOperationalReporter(t.Context(), settings)
		if err != nil {
			t.Fatal(err)
		}
		defer r.stop(t.Context())
		want := zeroOperationalMetrics("f1livetiming")
		check := func() {
			t.Helper()
			before := *r.state.Load()
			for _, rd := range []*sdkmetric.ManualReader{reader, other, reader} {
				if got := collectOperational(t, rd); !reflect.DeepEqual(got, want) {
					t.Fatalf("metrics = %#v; want %#v", got, want)
				}
			}
			if *r.state.Load() != before {
				t.Fatal("collection changed run state")
			}
		}
		set := func(name string, value float64) { want[metricPrefix+name].Points[0].Value = value }
		check()
		r.apply(operationalInput{event: opStart})
		r.apply(operationalInput{event: opConnected})
		set("connection_active", 1)
		check()
		r.apply(operationalInput{event: opBatch, snapshot: true})
		set("subscription_active", 1)
		check()
		r.apply(operationalInput{event: opBatch, updates: 2, invalidUnicodeUpdates: 2})
		set("normalized_updates", 2)
		set("invalid_unicode_updates", 2)
		want[metricPrefix+"last_update_age"] = metricResult{"s", "Float64Gauge", []metricPoint{{"f1livetiming", 0}}}
		check()
		r.apply(operationalInput{event: opOutage})
		r.apply(operationalInput{event: opSchedule, delay: 30 * time.Second})
		time.Sleep(5 * time.Second)
		set("connection_active", 0)
		set("subscription_active", 0)
		set("outage_active", 1)
		set("outages", 1)
		set("outage_duration", 5)
		set("last_update_age", 5)
		check()
		r.apply(operationalInput{event: opAttempt})
		r.apply(operationalInput{event: opConnected})
		r.apply(operationalInput{event: opBatch, snapshot: true})
		set("reconnect_attempts", 1)
		set("connection_active", 1)
		set("subscription_active", 1)
		check() // empty completion has not recovered
		r.apply(operationalInput{event: opBatch, updates: 1, invalidUnicodeUpdates: 1})
		r.apply(operationalInput{event: opConsumerFailure})
		set("recoveries", 1)
		set("normalized_updates", 3)
		set("invalid_unicode_updates", 3)
		set("consumer_failures", 1)
		set("outage_active", 0)
		set("outage_duration", 0)
		set("last_update_age", 0)
		check()
		r.apply(operationalInput{event: opSourceStopped})
		r.apply(operationalInput{event: opFinish})
		time.Sleep(7 * time.Second)
		set("connection_active", 0)
		set("subscription_active", 0)
		set("outage_active", 1)
		set("outages", 2)
		set("outage_duration", 7)
		set("last_update_age", 7)
		check() // terminal state remains observable and ages keep increasing
		r.stop(t.Context())
		r.stop(t.Context())
		for name, m := range want {
			if m.Kind != "Int64Counter" {
				delete(want, name)
			}
		}
		check()
		// Same provider/ID retains synchronous counter history but starts fresh gauges
		// and run totals, with no random run-ID dimension.
		recreated, err := newOperationalReporter(t.Context(), settings)
		if err != nil {
			t.Fatal(err)
		}
		defer recreated.stop(t.Context())
		for name, m := range zeroOperationalMetrics("f1livetiming") {
			if m.Kind != "Int64Counter" {
				want[name] = m
			}
		}
		check()
		if *recreated.state.Load() != (operationalState{}) {
			t.Fatal("recreated run inherited old run totals")
		}
		recreated.apply(operationalInput{event: opOutage})
		set("outages", 3)
		set("outage_active", 1)
		check()
	})
}

// Structural injection double follows the pinned Collector's public method.
type injectedMeterProvider struct {
	metric.MeterProvider
	drops atomic.Int32
}

func (p *injectedMeterProvider) DropInjectedAttributes(keys ...string) metric.MeterProvider {
	if !reflect.DeepEqual(keys, []string{"otelcol.signal"}) {
		panic("unexpected dropped keys")
	}
	p.drops.Add(1)
	return p.MeterProvider
}
func (p *injectedMeterProvider) Meter(name string, opts ...metric.MeterOption) metric.Meter {
	return p.MeterProvider.Meter(name, append(opts, metric.WithInstrumentationAttributes(attribute.String("otelcol.signal", "traces")))...)
}

func TestOperationalMetricsSharedFactoriesAndIDs(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { _ = provider.Shutdown(t.Context()) }()
	injected := &injectedMeterProvider{MeterProvider: provider}
	factory := NewFactory()
	want := zeroOperationalMetrics("f1livetiming/a")
	for name, m := range want {
		m.Points = append(m.Points, metricPoint{"f1livetiming/b", 0})
		want[name] = m
	}
	for _, id := range []string{"a", "b"} {
		settings := receivertest.NewNopSettings(Type)
		settings.ID = component.NewIDWithName(Type, id)
		settings.MeterProvider = injected
		cfg := factory.CreateDefaultConfig().(*Config)
		cfg.Auth.TokenFile = "synthetic-unread-token-file"
		traces, err := factory.CreateTraces(t.Context(), settings, cfg, consumertest.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		metrics, err := factory.CreateMetrics(t.Context(), settings, cfg, consumertest.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		logs, err := factory.CreateLogs(t.Context(), settings, cfg, consumertest.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		if traces != metrics || traces != logs {
			t.Fatal("signal factories did not share receiver")
		}
		defer func() { _ = traces.Shutdown(t.Context()) }()
	}
	if injected.drops.Load() != 2 {
		t.Fatalf("injection drops = %d", injected.drops.Load())
	}
	if got := collectOperational(t, reader); !reflect.DeepEqual(got, want) {
		t.Fatalf("metrics = %#v; want %#v", got, want)
	}
}

type failingMeterProvider struct {
	noop.MeterProvider
	meter failingMeter
}

func (p *failingMeterProvider) Meter(string, ...metric.MeterOption) metric.Meter { return &p.meter }

type failingMeter struct {
	noop.Meter
	fail                           bool
	failInstrument                 string
	registrations, unregisters     int
	partial                        bool
	registrationErr, unregisterErr error
	callbacks                      []metric.Callback
}

func (m *failingMeter) Int64Counter(name string, opts ...metric.Int64CounterOption) (metric.Int64Counter, error) {
	if name == metricPrefix+m.failInstrument {
		return nil, errors.New("synthetic instrument failure")
	}
	return m.Meter.Int64Counter(name, opts...)
}
func (m *failingMeter) Int64ObservableGauge(name string, opts ...metric.Int64ObservableGaugeOption) (metric.Int64ObservableGauge, error) {
	if name == metricPrefix+m.failInstrument {
		return nil, errors.New("synthetic instrument failure")
	}
	return m.Meter.Int64ObservableGauge(name, opts...)
}
func (m *failingMeter) Float64ObservableGauge(name string, opts ...metric.Float64ObservableGaugeOption) (metric.Float64ObservableGauge, error) {
	if name == metricPrefix+m.failInstrument {
		return nil, errors.New("synthetic instrument failure")
	}
	return m.Meter.Float64ObservableGauge(name, opts...)
}
func (m *failingMeter) RegisterCallback(callback metric.Callback, _ ...metric.Observable) (metric.Registration, error) {
	m.registrations++
	reg := countedRegistration{unregisters: &m.unregisters, err: m.unregisterErr}
	if m.partial {
		m.callbacks = append(m.callbacks, callback)
		return reg, m.registrationErr
	}
	if m.fail {
		return nil, errors.New("synthetic registration failure")
	}
	m.callbacks = append(m.callbacks, callback)
	return reg, nil
}

type countedRegistration struct {
	noop.Registration
	unregisters *int
	err         error
}

func (r countedRegistration) Unregister() error { *r.unregisters++; return r.err }

type callbackObservations struct {
	metric.Observer
	values []any
}

type blockedCallbackObserver struct {
	callbackObservations
	entered, release chan struct{}
	once             sync.Once
}

func (o *blockedCallbackObserver) ObserveInt64(instrument metric.Int64Observable, value int64, opts ...metric.ObserveOption) {
	o.once.Do(func() { close(o.entered); <-o.release })
	o.callbackObservations.ObserveInt64(instrument, value, opts...)
}

func TestOperationalCallbackShutdownDrainsObservations(t *testing.T) {
	provider := &failingMeterProvider{meter: failingMeter{unregisterErr: errors.New("synthetic retained callback")}}
	settings := receivertest.NewNopSettings(Type)
	settings.MeterProvider = provider
	r, err := newOperationalReporter(t.Context(), settings)
	if err != nil {
		t.Fatal(err)
	}
	o := &blockedCallbackObserver{entered: make(chan struct{}), release: make(chan struct{})}
	collected := make(chan error, 1)
	go func() { collected <- provider.meter.callbacks[0](t.Context(), o) }()
	<-o.entered
	// The lifetime barrier must still cover the external observation call.
	if r.callbackMu.TryLock() {
		r.callbackMu.Unlock()
		close(o.release)
		<-collected
		r.stop(t.Context())
		t.Fatal("callback released its lifetime guard before observations finished")
	}
	stopped := make(chan struct{})
	go func() { r.stop(t.Context()); close(stopped) }()
	close(o.release)
	if err := <-collected; err != nil {
		t.Fatal(err)
	}
	<-stopped
	if want := []any{int64(0), int64(0), int64(0), float64(0)}; !reflect.DeepEqual(o.values, want) {
		t.Fatalf("admitted observations = %v", o.values)
	}
	late := &callbackObservations{}
	if err := provider.meter.callbacks[0](t.Context(), late); err != nil || len(late.values) != 0 {
		t.Fatalf("late callback = %v, %v", err, late.values)
	}
}

func (o *callbackObservations) ObserveInt64(_ metric.Int64Observable, value int64, _ ...metric.ObserveOption) {
	o.values = append(o.values, value)
}
func (o *callbackObservations) ObserveFloat64(_ metric.Float64Observable, value float64, _ ...metric.ObserveOption) {
	o.values = append(o.values, value)
}

func TestOperationalPartialRegistrationUnwinds(t *testing.T) {
	for _, cleanupFails := range []bool{false, true} {
		t.Run(fmt.Sprint(cleanupFails), func(t *testing.T) {
			registrationErr := errors.New("synthetic partial registration failure")
			var cleanupErr error
			if cleanupFails {
				cleanupErr = errors.New("synthetic unregister failure")
			}
			provider := &failingMeterProvider{meter: failingMeter{partial: true, registrationErr: registrationErr, unregisterErr: cleanupErr}}
			settings := receivertest.NewNopSettings(Type)
			settings.MeterProvider = provider
			m := newReceiverMap()
			cfg := createDefaultConfig().(*Config)
			cfg.Auth.TokenFile = "unused-synthetic-path"
			r, err := m.receiver(t.Context(), cfg, settings)
			if r != nil || !errors.Is(err, registrationErr) || (cleanupFails && !errors.Is(err, cleanupErr)) || len(m.receivers) != 0 || provider.meter.unregisters != 1 {
				t.Fatalf("partial construction = %v, %v; cache=%d unregisters=%d", r, err, len(m.receivers), provider.meter.unregisters)
			}
			provider.meter.partial, provider.meter.unregisterErr = false, nil
			recreated, err := m.receiver(t.Context(), cfg, settings)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = recreated.Shutdown(t.Context()) }()
			// A bad provider can retain the old callback despite Unregister. Only
			// the recreated receiver may observe gauges under this same ID.
			observed := &callbackObservations{}
			for _, callback := range provider.meter.callbacks {
				if err := callback(t.Context(), observed); err != nil {
					t.Fatal(err)
				}
			}
			if want := []any{int64(0), int64(0), int64(0), float64(0)}; !reflect.DeepEqual(observed.values, want) {
				t.Fatalf("observations = %v, want %v", observed.values, want)
			}
		})
	}
}

func TestOperationalFailedUnregisterDisablesRetainedCallback(t *testing.T) {
	provider := &failingMeterProvider{meter: failingMeter{unregisterErr: errors.New("private cleanup error")}}
	settings := receivertest.NewNopSettings(Type)
	core, logs := observer.New(zap.WarnLevel)
	settings.Logger, settings.MeterProvider = zap.New(core), provider
	r, err := newOperationalReporter(t.Context(), settings)
	if err != nil {
		t.Fatal(err)
	}
	r.apply(operationalInput{event: opConnected})
	r.apply(operationalInput{event: opBatch, snapshot: true, updates: 1})
	r.stop(t.Context())
	r.stop(t.Context())
	if provider.meter.unregisters != 1 || logs.FilterMessage("Live Timing internal metric callback cleanup failed").Len() != 1 {
		t.Fatal("cleanup not attempted and reported exactly once")
	}
	provider.meter.unregisterErr = nil
	recreated, err := newOperationalReporter(t.Context(), settings)
	if err != nil {
		t.Fatal(err)
	}
	defer recreated.stop(t.Context())
	// Late run completion/publication must not re-enable the old callback.
	r.apply(operationalInput{event: opFinish})
	observed := &callbackObservations{}
	for _, callback := range provider.meter.callbacks {
		if err := callback(t.Context(), observed); err != nil {
			t.Fatal(err)
		}
	}
	if want := []any{int64(0), int64(0), int64(0), float64(0)}; !reflect.DeepEqual(observed.values, want) {
		t.Fatalf("retained callbacks emitted %v, want %v", observed.values, want)
	}
}

type retainingSDKProvider struct {
	metric.MeterProvider
	unregisterErr error
}

func (p *retainingSDKProvider) Meter(name string, opts ...metric.MeterOption) metric.Meter {
	return retainingSDKMeter{Meter: p.MeterProvider.Meter(name, opts...), unregisterErr: p.unregisterErr}
}

type retainingSDKMeter struct {
	metric.Meter
	unregisterErr error
}

func (m retainingSDKMeter) RegisterCallback(callback metric.Callback, instruments ...metric.Observable) (metric.Registration, error) {
	reg, err := m.Meter.RegisterCallback(callback, instruments...)
	return retainedSDKRegistration{Registration: reg, err: m.unregisterErr}, err
}

type retainedSDKRegistration struct {
	metric.Registration
	err error
}

func (r retainedSDKRegistration) Unregister() error {
	if r.err != nil {
		return r.err
	}
	return r.Registration.Unregister()
}

func TestOperationalFailedUnregisterRecreationWithSDK(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader := sdkmetric.NewManualReader()
		sdk := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		defer func() { _ = sdk.Shutdown(t.Context()) }()
		provider := &retainingSDKProvider{MeterProvider: sdk, unregisterErr: errors.New("synthetic retained callback")}
		settings := receivertest.NewNopSettings(Type)
		settings.ID, settings.MeterProvider = component.NewID(Type), provider
		old, err := newOperationalReporter(t.Context(), settings)
		if err != nil {
			t.Fatal(err)
		}
		old.apply(operationalInput{event: opConnected})
		old.apply(operationalInput{event: opBatch, snapshot: true, updates: 3})
		_ = collectOperational(t, reader)
		old.stop(t.Context())
		provider.unregisterErr = nil
		recreated, err := newOperationalReporter(t.Context(), settings)
		if err != nil {
			t.Fatal(err)
		}
		defer recreated.stop(t.Context())
		want := zeroOperationalMetrics("f1livetiming")
		want[metricPrefix+"normalized_updates"].Points[0].Value = 3
		for range 3 {
			if got := collectOperational(t, reader); !reflect.DeepEqual(got, want) {
				t.Fatalf("recreated metrics = %#v, want %#v", got, want)
			}
		}
	})
}

func TestOperationalMetricsConstructionAndFailedStartCleanup(t *testing.T) {
	provider := &failingMeterProvider{meter: failingMeter{fail: true}}
	settings := receivertest.NewNopSettings(Type)
	settings.MeterProvider = provider
	m := newReceiverMap()
	cfg := createDefaultConfig().(*Config)
	cfg.Auth.TokenFile = "unused-synthetic-path"
	if r, err := m.receiver(t.Context(), cfg, settings); err == nil || r != nil || len(m.receivers) != 0 {
		t.Fatal("failed construction cached a receiver")
	}
	provider.meter.fail = false
	r, err := m.receiver(t.Context(), cfg, settings)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := r.Start(ctx, nil); err == nil {
		t.Fatal("canceled start succeeded")
	}
	<-r.receiver.operational.stopDone
	if len(m.receivers) != 0 || provider.meter.unregisters != 1 {
		t.Fatal("failed start retained cache or callback")
	}
	if err := r.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if provider.meter.unregisters != 1 {
		t.Fatal("callback unregistered twice")
	}
	if provider.meter.registrations != 2 {
		t.Fatal("construction was not retried")
	}
}

func TestOperationalInstrumentErrorsDoNotCache(t *testing.T) {
	for _, name := range []string{"outages", "invalid_unicode_updates", "subscription_active", "last_update_age"} {
		t.Run(name, func(t *testing.T) {
			provider := &failingMeterProvider{meter: failingMeter{failInstrument: name}}
			settings := receivertest.NewNopSettings(Type)
			settings.MeterProvider = provider
			m := newReceiverMap()
			cfg := createDefaultConfig().(*Config)
			cfg.Auth.TokenFile = "unused-synthetic-path"
			if r, err := m.receiver(t.Context(), cfg, settings); r != nil || err == nil || len(m.receivers) != 0 || provider.meter.registrations != 0 {
				t.Fatal("instrument failure cached a receiver or callback")
			}
			provider.meter.failInstrument = ""
			r, err := m.receiver(t.Context(), cfg, settings)
			if err != nil {
				t.Fatal(err)
			}
			if err := r.Shutdown(t.Context()); err != nil {
				t.Fatal(err)
			}
			if provider.meter.registrations != 1 || provider.meter.unregisters != 1 {
				t.Fatal("incorrect callback lifetime")
			}
		})
	}
}

func operationalTestRun(t *testing.T, host component.Host) (*liveTimingReceiver, *livenessSocket, *observer.ObservedLogs) {
	t.Helper()
	core, logs := observer.New(zap.InfoLevel)
	settings := receivertest.NewNopSettings(Type)
	settings.Logger = zap.New(core)
	r := newLiveTimingReceiver(nil, settings)
	var err error
	r.operational, err = newOperationalReporter(t.Context(), settings)
	if err != nil {
		t.Fatal(err)
	}
	r.operational.start(host)
	ctx, cancel := context.WithCancel(t.Context())
	r.cancel, r.done = cancel, make(chan struct{})
	socket := newLivenessSocket()
	connection := &signalRConnection{conn: socket}
	if err := connection.subscribe(ctx); err != nil {
		t.Fatal(err)
	}
	go r.run(ctx, connection, r.done)
	t.Cleanup(func() { _ = r.Shutdown(context.Background()) })
	synctest.Wait()
	return r, socket, logs
}

func TestOperationalPeriodicWaitingAndOutage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := &statusHost{events: make(chan *componentstatus.Event, 8)}
		r, socket, logs := operationalTestRun(t, host)
		requireAwaitingInput(t, host)
		// The racing observation clock cannot affect operational elapsed time.
		r.now = func() time.Time { return time.Unix(1, 0) }
		r.retryDelay = func(int) time.Duration { return time.Hour }
		send := func(record string) { socket.reads <- livenessRead{contents: record}; synctest.Wait() }
		send(`{"type":3,"invocationId":"0","result":{}}` + "\x1e")
		for range 6 {
			time.Sleep(10 * time.Second)
			send(hubPingRecord)
		}
		waiting := logs.FilterMessageSnippet("Waiting for validated").All()
		if len(waiting) != 3 {
			t.Fatalf("waiting notices = %d", len(waiting))
		}
		for i, log := range waiting {
			fields := log.ContextMap()
			if fields["run_elapsed_seconds"] != float64(i*30) || fields["outage_duration_seconds"] != float64(0) || fields["total_outage_duration_seconds"] != float64(0) || fields["normalized_updates"] != int64(0) {
				t.Fatalf("waiting fields = %v", fields)
			}
		}
		if r.operational.state.Load().outages != 0 || len(host.events) != 0 {
			t.Fatal("ping-only waiting manufactured an outage or OK")
		}
		send(incrementalFeedA)
		if logs.FilterMessageSnippet("First Live Timing").Len() != 1 || (<-host.events).Status() != componentstatus.StatusOK {
			t.Fatal("missing first data notice")
		}
		for range 3 {
			time.Sleep(10 * time.Second)
			send(hubPingRecord)
		}
		if logs.FilterMessageSnippet("Waiting for validated").Len() != 3 {
			t.Fatal("stale waiting after first data")
		}
		socket.reads <- livenessRead{err: errors.New("synthetic-confidential-transport")}
		synctest.Wait()
		outage := logs.FilterMessage(outageMessage).All()
		if len(outage) != 1 || (<-host.events).Status() != componentstatus.StatusRecoverableError {
			t.Fatal("outage was not visible before backoff")
		}
		progress := logs.FilterMessageSnippet("reconnect progress").All()
		wantFields := map[string]any{"attempt": int64(0), "run_elapsed_seconds": float64(90), "outage_duration_seconds": float64(0), "total_outage_duration_seconds": float64(0), "next_delay_seconds": float64(3600), "connection_active": false, "subscription_active": false, "normalized_updates": int64(1)}
		if len(progress) != 1 || !reflect.DeepEqual(progress[0].ContextMap(), wantFields) {
			t.Fatalf("scheduled progress = %#v", progress)
		}
		time.Sleep(30 * time.Second)
		synctest.Wait()
		progress = logs.FilterMessageSnippet("reconnect progress").All()
		wantFields["run_elapsed_seconds"], wantFields["outage_duration_seconds"], wantFields["total_outage_duration_seconds"], wantFields["next_delay_seconds"] = float64(120), float64(30), float64(30), float64(3570)
		if len(progress) != 2 || !reflect.DeepEqual(progress[1].ContextMap(), wantFields) {
			t.Fatalf("periodic progress = %#v", progress)
		}
		if err := r.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
		summary := logs.FilterMessageSnippet("interruption summary").All()
		wantFields["next_delay_seconds"] = float64(0)
		wantFields["outages"], wantFields["recoveries"], wantFields["consumer_failures"], wantFields["unresolved_outage"] = int64(1), int64(0), int64(0), true
		wantFields["invalid_unicode_updates"] = int64(0)
		if len(summary) != 1 || !reflect.DeepEqual(summary[0].ContextMap(), wantFields) {
			t.Fatalf("summary = %#v", summary)
		}
		count := logs.Len()
		time.Sleep(time.Minute)
		synctest.Wait()
		if logs.Len() != count {
			t.Fatal("reporter survived shutdown")
		}
		for _, log := range logs.All() {
			if strings.Contains(log.Message, "confidential") {
				t.Fatal("raw error escaped")
			}
		}
	})
}

func TestOperationalShutdownTimeoutWaitsForCallbackSummary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, socket, logs := operationalTestRun(t, nil)
		entered, release := make(chan struct{}), make(chan struct{})
		r.consume = func(context.Context, f1engine.Batch) error {
			close(entered)
			<-release
			return errors.New("private downstream error")
		}
		socket.reads <- livenessRead{contents: incrementalFeedA}
		<-entered
		done := r.done
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := r.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("shutdown = %v", err)
		}
		if logs.FilterMessageSnippet("interruption summary").Len() != 0 {
			t.Fatal("summary claimed callback had finished")
		}
		if s := r.operational.state.Load(); s.updates != 1 || s.consumerFailures != 0 || s.summarized {
			t.Fatalf("callback state = %+v", s)
		}
		close(release)
		<-done
		if s := r.operational.state.Load(); s.updates != 1 || s.consumerFailures != 1 || !s.summarized || s.outages != 0 {
			t.Fatalf("finished state = %+v", s)
		}
		if logs.FilterMessageSnippet("interruption summary").Len() != 1 {
			t.Fatal("missing completed summary")
		}
		count := logs.Len()
		time.Sleep(time.Minute)
		synctest.Wait()
		if logs.Len() != count {
			t.Fatal("periodic reporter survived timed-out shutdown")
		}
	})
}

func TestOperationalSharedShutdownTimeoutKeepsOwnership(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader := sdkmetric.NewManualReader()
		provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		defer func() { _ = provider.Shutdown(t.Context()) }()
		settings := receivertest.NewNopSettings(Type)
		settings.MeterProvider = provider
		m := newReceiverMap()
		cfg := createDefaultConfig().(*Config)
		cfg.Auth.TokenFile = "unused-synthetic-path"
		shared, err := m.receiver(t.Context(), cfg, settings)
		if err != nil {
			t.Fatal(err)
		}
		r := shared.receiver
		entered, release := make(chan struct{}), make(chan struct{})
		r.consume = func(context.Context, f1engine.Batch) error { close(entered); <-release; return nil }
		ctx, cancel := context.WithCancel(t.Context())
		r.cancel, r.done = cancel, make(chan struct{})
		r.operational.start(nil)
		socket := newLivenessSocket()
		go r.run(ctx, &signalRConnection{conn: socket}, r.done)
		socket.reads <- livenessRead{contents: incrementalFeedA}
		<-entered
		shutdown, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()
		if err := shared.Shutdown(shutdown); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("shutdown = %v", err)
		}
		retained, err := m.receiver(t.Context(), cfg, settings)
		if !errors.Is(err, errReceiverStopping) || retained != nil {
			t.Fatal("factory returned a receiver that is still stopping")
		}
		if err := shared.Start(t.Context(), nil); !errors.Is(err, errReceiverStopping) {
			t.Fatal("a stopped shared receiver reported a successful restart")
		}
		m.mu.Lock()
		ownsConfig := m.receivers[cfg] == shared
		m.mu.Unlock()
		if !ownsConfig {
			t.Fatal("timed-out run lost ownership before its callback finished")
		}
		for _, value := range collectOperational(t, reader) {
			if value.Kind != "Int64Counter" {
				t.Fatal("callback still registered after timeout")
			}
		}
		close(release)
		<-r.done
		synctest.Wait()
		recreated, err := m.receiver(t.Context(), cfg, settings)
		if err != nil || recreated == shared {
			t.Fatal("completed run retained factory cache")
		}
		if err := recreated.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}

func TestOperationalTerminalRemainsVisible(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, socket, logs := operationalTestRun(t, nil)
		socket.reads <- livenessRead{contents: incrementalClose}
		<-r.done
		if logs.FilterMessage(errSourceStopped.Error()).Len() != 1 {
			t.Fatal("terminal error absent")
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if logs.FilterMessageSnippet("Live Timing input stopped;").Len() != 2 {
			t.Fatal("terminal input silently stopped while Collector remains running")
		}
		if logs.FilterMessageSnippet("interruption summary").Len() != 1 {
			t.Fatal("summary not singular")
		}
	})
}

type collectingStatusHost struct {
	reader *sdkmetric.ManualReader
	t      *testing.T
}

func (*collectingStatusHost) GetExtensions() map[component.ID]component.Component { return nil }
func (h collectingStatusHost) Report(*componentstatus.Event) {
	var data metricdata.ResourceMetrics
	if err := h.reader.Collect(context.Background(), &data); err != nil {
		h.t.Error(err)
	}
}

func TestOperationalConcurrentReportingAndCollection(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
	defer func() { _ = provider.Shutdown(t.Context()) }()
	core, logs := observer.New(zap.InfoLevel)
	settings := receivertest.NewNopSettings(Type)
	settings.Logger, settings.MeterProvider = zap.New(core), provider
	r, err := newOperationalReporter(t.Context(), settings)
	if err != nil {
		t.Fatal(err)
	}
	defer r.stop(t.Context())
	r.host = &collectingStatusHost{reader, t}
	r.apply(operationalInput{event: opStart})
	r.apply(operationalInput{event: opConnected})
	r.apply(operationalInput{event: opBatch, updates: 1, snapshot: true})
	r.apply(operationalInput{event: opOutage})
	r.apply(operationalInput{event: opConnected})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for range 30 {
				r.apply(operationalInput{event: opTick})
			}
		})
		wg.Go(func() {
			for range 30 {
				var data metricdata.ResourceMetrics
				if err := reader.Collect(t.Context(), &data); err != nil {
					t.Error(err)
				}
			}
		})
	}
	wg.Go(func() { r.apply(operationalInput{event: opBatch, updates: 1, snapshot: true}) })
	wg.Wait()
	recovered := false
	for _, log := range logs.All() {
		if log.Message == recoveryMessage {
			recovered = true
			continue
		}
		if recovered && strings.Contains(log.Message, "reconnect progress") {
			t.Fatal("stale periodic outage after recovery")
		}
	}
	if !recovered || logs.FilterMessage(recoveryMessage).Len() != 1 {
		t.Fatal("recovery not singular")
	}
}

func TestOperationalInputDoesNotImplyRacingEmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader := sdkmetric.NewManualReader()
		provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		defer func() { _ = provider.Shutdown(t.Context()) }()
		settings := receivertest.NewNopSettings(Type)
		settings.ID, settings.MeterProvider = component.NewID(Type), provider
		factory := NewFactory()
		cfg := connectionTestConfig(t, "http://127.0.0.1")
		traces, metrics, logs := &consumertest.TracesSink{}, &consumertest.MetricsSink{}, &consumertest.LogsSink{}
		sharedTraces, err := factory.CreateTraces(t.Context(), settings, cfg, traces)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := factory.CreateMetrics(t.Context(), settings, cfg, metrics); err != nil {
			t.Fatal(err)
		}
		if _, err := factory.CreateLogs(t.Context(), settings, cfg, logs); err != nil {
			t.Fatal(err)
		}
		shared := sharedTraces.(*sharedReceiver)
		shared.receiver.client = livenessWebSocketClient(t, func(socket *websocket.Conn) {
			_, _, _ = socket.Read(t.Context())
			_ = socket.Write(t.Context(), websocket.MessageText, []byte("{}\x1e"))
			_, _, _ = socket.Read(t.Context())
			_ = socket.Write(t.Context(), websocket.MessageText, []byte(
				`{"type":3,"invocationId":"0","result":{"SessionInfo":`+identityGateDescriptorA+`}}`+"\x1e"+incrementalClose,
			))
		})
		if err := shared.Start(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		<-shared.receiver.done
		want := zeroOperationalMetrics("f1livetiming")
		for _, name := range []string{"normalized_updates", "outages", "outage_active"} {
			want[metricPrefix+name].Points[0].Value = 1
		}
		want[metricPrefix+"last_update_age"] = metricResult{"s", "Float64Gauge", []metricPoint{{"f1livetiming", 0}}}
		if got := collectOperational(t, reader); !reflect.DeepEqual(got, want) {
			t.Fatalf("input metrics = %#v, want %#v", got, want)
		}
		if shared.receiver.state.SessionInfo != identityGateTestState(t).SessionInfo {
			t.Fatalf("receiver state = %#v, want synchronized SessionInfo", shared.receiver.state)
		}
		if len(traces.AllTraces()) != 0 || len(metrics.AllMetrics()) != 0 || len(logs.AllLogs()) != 0 {
			t.Fatal("SessionInfo alone emitted racing data")
		}
		if err := shared.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
	})
}

func TestOperationalCanceledReconnectSetup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		settings := receivertest.NewNopSettings(Type)
		settings.Logger = zap.New(core)
		r := newLiveTimingReceiver(connectionTestConfig(t, "http://synthetic.test"), settings)
		client := livenessWebSocketClient(t, func(socket *websocket.Conn) {
			_, _, _ = socket.Read(t.Context())
			_ = socket.Write(t.Context(), websocket.MessageText, []byte("{}\x1e"))
			_, _, _ = socket.Read(t.Context())
			_ = socket.Write(t.Context(), websocket.MessageText, []byte(`{"type":7,"allowReconnect":true}`+"\x1e"))
		})
		transport := client.Transport
		entered := make(chan struct{})
		preflights := 0
		client.Transport = roundTripperFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method == http.MethodOptions {
				preflights++
				if preflights == 2 {
					close(entered)
					<-req.Context().Done()
					return nil, req.Context().Err()
				}
			}
			return transport.RoundTrip(req)
		})
		r.client = client
		r.retryDelay = func(int) time.Duration { return 0 }
		if err := r.Start(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		<-entered
		if state := r.operational.state.Load(); state.attempts != 1 || state.outages != 1 || state.summarized {
			t.Fatalf("setup state = %+v", state)
		}
		progress := logs.FilterMessageSnippet("reconnect progress").All()
		if len(progress) != 2 || progress[0].ContextMap()["attempt"] != int64(0) || progress[1].ContextMap()["attempt"] != int64(0) {
			t.Fatalf("attempt notices = %v", progress)
		}
		if err := r.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
		if preflights != 2 || logs.FilterMessageSnippet("interruption summary").Len() != 1 || logs.FilterMessage(outageMessage).Len() != 1 {
			t.Fatal("cancellation retried or lost summary")
		}
	})
}

func TestOperationalRecoveryAndSummaryDurationFields(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		core, logs := observer.New(zap.InfoLevel)
		settings := receivertest.NewNopSettings(Type)
		settings.Logger = zap.New(core)
		r, err := newOperationalReporter(t.Context(), settings)
		if err != nil {
			t.Fatal(err)
		}
		defer r.stop(t.Context())
		r.apply(operationalInput{event: opStart})
		r.apply(operationalInput{event: opConnected})
		r.apply(operationalInput{event: opBatch, snapshot: true, updates: 1})
		time.Sleep(time.Hour)
		r.apply(operationalInput{event: opOutage})
		time.Sleep(10 * time.Second)
		r.apply(operationalInput{event: opConnected})
		r.apply(operationalInput{event: opBatch, snapshot: true, updates: 1})
		want := map[string]any{"attempt": int64(0), "run_elapsed_seconds": float64(3610), "outage_duration_seconds": float64(10), "total_outage_duration_seconds": float64(10), "next_delay_seconds": float64(0), "connection_active": true, "subscription_active": true, "normalized_updates": int64(2)}
		recovered := logs.FilterMessage(recoveryMessage).All()
		if len(recovered) != 1 || !reflect.DeepEqual(recovered[0].ContextMap(), want) {
			t.Fatalf("recovery fields = %+v; want %+v", recovered, want)
		}
		time.Sleep(3590 * time.Second)
		r.apply(operationalInput{event: opOutage})
		time.Sleep(25 * time.Second)
		r.apply(operationalInput{event: opFinish})
		want["run_elapsed_seconds"], want["outage_duration_seconds"], want["total_outage_duration_seconds"] = float64(7225), float64(25), float64(35)
		want["connection_active"], want["subscription_active"] = false, false
		want["outages"], want["recoveries"], want["consumer_failures"], want["unresolved_outage"] = int64(2), int64(1), int64(0), true
		want["invalid_unicode_updates"] = int64(0)
		summary := logs.FilterMessageSnippet("interruption summary").All()
		if len(summary) != 1 || !reflect.DeepEqual(summary[0].ContextMap(), want) {
			t.Fatalf("summary fields = %+v; want %+v", summary, want)
		}
	})
}

func TestOperationalRetryDeadlineIncludesScheduleLogging(t *testing.T) {
	for _, test := range []struct {
		name    string
		blocked time.Duration
		cancel  bool
	}{
		{"log takes 20 seconds", 20 * time.Second, false},
		{"log exceeds deadline", 40 * time.Second, false},
		{"cancel before deadline", 20 * time.Second, true},
		{"cancel after deadline", 40 * time.Second, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const delay = 30 * time.Second
				entered, release := make(chan struct{}), make(chan struct{})
				releaseLog := sync.OnceFunc(func() { close(release) })
				var scheduleLog sync.Once
				core, logs := observer.New(zap.InfoLevel)
				settings := receivertest.NewNopSettings(Type)
				settings.Logger = zap.New(core, zap.Hooks(func(entry zapcore.Entry) error {
					if strings.Contains(entry.Message, "reconnect progress") {
						scheduleLog.Do(func() { close(entered); <-release })
					}
					return nil
				}))
				r := newLiveTimingReceiver(connectionTestConfig(t, "http://127.0.0.1"), settings)
				var err error
				r.operational, err = newOperationalReporter(t.Context(), settings)
				if err != nil {
					t.Fatal(err)
				}
				attempts := make(chan time.Time, 1)
				r.client = &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
					if request.Method != http.MethodOptions {
						t.Errorf("unexpected reconnect request: %s", request.Method)
					}
					attempts <- time.Now()
					// Missing synthetic affinity stops this actual reconnect attempt
					// through the existing permanent-data policy, with no network I/O.
					return httptest.NewRecorder().Result(), nil
				})}
				r.retryDelay = func(int) time.Duration { return delay }
				ctx, cancel := context.WithCancel(t.Context())
				r.cancel, r.done = cancel, make(chan struct{})
				defer func() {
					cancel()
					releaseLog()
					if err := r.Shutdown(context.Background()); err != nil {
						t.Error(err)
					}
				}()
				origin := time.Now()
				// No periodic goroutine: the production run still schedules, logs,
				// waits, and reconnects. Explicit ticks below inspect its countdown
				// without a ticker contending on the deliberately blocked log mutex.
				r.operational.apply(operationalInput{event: opStart})
				socket := newLivenessSocket()
				go r.run(ctx, &signalRConnection{conn: socket}, r.done)
				socket.reads <- livenessRead{err: errors.New("synthetic transport failure")}
				<-entered
				wantState := operationalState{started: origin, outageStarted: origin, retryAt: origin.Add(delay), outage: true, outages: 1}
				if got := *r.operational.state.Load(); got != wantState {
					t.Fatalf("scheduled state = %+v, want %+v", got, wantState)
				}
				wantProgress := map[string]any{"attempt": int64(0), "run_elapsed_seconds": float64(0), "outage_duration_seconds": float64(0), "total_outage_duration_seconds": float64(0), "next_delay_seconds": float64(30), "connection_active": false, "subscription_active": false, "normalized_updates": int64(0)}
				checkProgress := func(index int) {
					t.Helper()
					entries := logs.FilterMessageSnippet("reconnect progress").All()
					if len(entries) != index+1 || !reflect.DeepEqual(entries[index].ContextMap(), wantProgress) {
						t.Fatalf("progress = %+v; want entry %d with %+v", entries, index, wantProgress)
					}
				}
				checkProgress(0)
				time.Sleep(test.blocked)
				if got := *r.operational.state.Load(); got != wantState || got.nextDelay(time.Now()) != max(0, delay-test.blocked) {
					t.Fatalf("blocked-log state = %+v", got)
				}
				if len(attempts) != 0 {
					t.Fatal("reconnect occurred while the schedule log was blocked")
				}
				if test.cancel {
					cancel()
				}
				releaseLog()
				synctest.Wait()
				if test.cancel {
					select {
					case <-r.done:
					default:
						t.Fatal("canceled run did not finish")
					}
					if len(attempts) != 0 || r.operational.state.Load().attempts != 0 {
						t.Fatal("cancellation while logging manufactured an attempt")
					}
					checkProgress(0)
					return
				}
				progressIndex := 1
				if test.blocked < delay {
					for _, elapsed := range []time.Duration{20 * time.Second, 29 * time.Second} {
						time.Sleep(elapsed - time.Since(origin))
						synctest.Wait()
						if len(attempts) != 0 || r.operational.state.Load().attempts != 0 {
							t.Fatal("reconnect occurred before the scheduled deadline")
						}
						r.operational.apply(operationalInput{event: opTick})
						wantProgress["run_elapsed_seconds"], wantProgress["outage_duration_seconds"], wantProgress["total_outage_duration_seconds"] = elapsed.Seconds(), elapsed.Seconds(), elapsed.Seconds()
						wantProgress["next_delay_seconds"] = (delay - elapsed).Seconds()
						checkProgress(progressIndex)
						progressIndex++
					}
					time.Sleep(time.Second)
					synctest.Wait()
				}
				wantAttemptAt := origin.Add(max(delay, test.blocked))
				select {
				case at := <-attempts:
					if at != wantAttemptAt {
						t.Fatalf("attempt at %s, want %s", at, wantAttemptAt)
					}
				default:
					t.Fatalf("no reconnect at %s; schedule logging must not start a fresh full backoff", wantAttemptAt)
				}
				if state := r.operational.state.Load(); state.attempts != 1 || !state.retryAt.IsZero() {
					t.Fatalf("attempt state = %+v", state)
				}
				elapsed := max(delay, test.blocked).Seconds()
				wantProgress["attempt"], wantProgress["next_delay_seconds"] = int64(0), float64(0)
				wantProgress["run_elapsed_seconds"], wantProgress["outage_duration_seconds"], wantProgress["total_outage_duration_seconds"] = elapsed, elapsed, elapsed
				checkProgress(progressIndex)
			})
		})
	}
}

func TestHTTPOperationalRetryAndQualifiedRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader := sdkmetric.NewManualReader()
		provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		defer func() { _ = provider.Shutdown(t.Context()) }()
		core, logs := observer.New(zap.InfoLevel)
		settings := receivertest.NewNopSettings(Type)
		settings.ID, settings.Logger, settings.MeterProvider = component.NewID(Type), zap.New(core), provider
		r := newLiveTimingReceiver(connectionTestConfig(t, "http://synthetic.test"), settings)
		var err error
		r.operational, err = newOperationalReporter(t.Context(), settings)
		if err != nil {
			t.Fatal(err)
		}
		host := &statusHost{events: make(chan *componentstatus.Event, 8)}
		r.operational.start(host)
		ctx, cancel := context.WithCancel(t.Context())
		r.cancel, r.done = cancel, make(chan struct{})
		defer func() { _ = r.Shutdown(context.Background()) }()
		origin := time.Now()
		initial := newLivenessSocket()
		connection := &signalRConnection{conn: initial}
		if err := connection.subscribe(ctx); err != nil {
			t.Fatal(err)
		}
		go r.run(ctx, connection, r.done)
		initial.reads <- livenessRead{contents: `{"type":3,"invocationId":"0","result":{}}` + "\x1e" + incrementalFeedA}
		synctest.Wait()
		requireAwaitingInput(t, host)
		requireHTTPStatus(t, host, componentstatus.StatusOK, nil)
		peer := make(chan *websocket.Conn, 1)
		client := livenessWebSocketClient(t, func(socket *websocket.Conn) {
			_, _, _ = socket.Read(t.Context())
			_ = socket.Write(t.Context(), websocket.MessageText, []byte("{}\x1e"))
			_, _, _ = socket.Read(t.Context())
			peer <- socket
			for {
				if _, _, err := socket.Read(t.Context()); err != nil {
					return
				}
			}
		})
		base := client.Transport
		var methods []string
		var calls []time.Time
		var callCount atomic.Int64
		var bodies []*preflightTestBody
		client.Transport = roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			methods = append(methods, request.Method)
			if request.Method == http.MethodOptions {
				calls = append(calls, time.Now())
				callCount.Add(1)
			}
			status, hint := 0, ""
			switch {
			case len(calls) == 1:
				status, hint = 503, "60"
			case len(calls) == 2:
				status, hint = 429, "2" // Must not shorten the four-second backoff.
			case len(calls) == 3 && request.Method == http.MethodGet:
				status, hint = 404, origin.Add(75*time.Second).UTC().Format(http.TimeFormat)
			}
			if status != 0 {
				body := &preflightTestBody{}
				bodies = append(bodies, body)
				return &http.Response{StatusCode: status, Header: http.Header{"Retry-After": {hint}}, Body: body}, nil
			}
			response, err := base.RoundTrip(request)
			if response != nil {
				response.Header.Set("Retry-After", "999999")
			} // Success has no hint authority.
			return response, err
		})
		r.client = client
		var indexes []int
		r.retryDelay = func(index int) time.Duration { indexes = append(indexes, index); return reconnectDelay(index) }
		initial.reads <- livenessRead{err: errors.New("private-transport")}
		synctest.Wait()
		requireHTTPStatus(t, host, componentstatus.StatusRecoverableError, errInputOutage)
		want := operationalState{started: origin, lastUpdate: origin, ready: true, outage: true, outageStarted: origin, outages: 1, updates: 1, retryAt: origin.Add(time.Second)}
		checkState := func() {
			t.Helper()
			if got := *r.operational.state.Load(); got != want {
				t.Fatalf("state=%+v, want %+v", got, want)
			}
		}
		checkState()
		time.Sleep(time.Second)
		synctest.Wait()
		want.attempts, want.retryAt = 1, origin.Add(61*time.Second)
		checkState()
		checkProgress := func(elapsed, delay float64, attempt int64) {
			t.Helper()
			entries := logs.FilterMessageSnippet("reconnect progress").All()
			want := httpProgressFields(attempt, elapsed, elapsed, delay, 1)
			if len(entries) == 0 || !reflect.DeepEqual(entries[len(entries)-1].ContextMap(), want) {
				t.Fatalf("progress=%+v, want %+v", entries, want)
			}
		}
		checkProgress(1, 60, 1)
		for _, seconds := range []int{30, 60} {
			time.Sleep(time.Duration(seconds)*time.Second - time.Since(origin))
			synctest.Wait()
			checkState()
			checkProgress(float64(seconds), float64(61-seconds), 1)
			if callCount.Load() != 1 || len(host.events) != 0 {
				t.Fatal("Retry-After wait retried or changed status")
			}
		}
		time.Sleep(time.Second)
		synctest.Wait()
		want.attempts, want.retryAt = 2, origin.Add(65*time.Second)
		checkState()
		checkProgress(61, 4, 2)
		time.Sleep(4 * time.Second)
		synctest.Wait()
		want.attempts, want.retryAt = 3, origin.Add(75*time.Second)
		checkState()
		checkProgress(65, 10, 3)
		time.Sleep(10 * time.Second)
		synctest.Wait()
		server := <-peer
		want.attempts, want.retryAt, want.connection = 4, time.Time{}, true
		checkState()
		if err := server.Write(t.Context(), websocket.MessageText, []byte(`{"type":3,"invocationId":"0","result":{}}`+"\x1e")); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		want.subscription = true
		checkState()
		if len(host.events) != 0 || logs.FilterMessage(recoveryMessage).Len() != 0 {
			t.Fatal("empty completion claimed recovery")
		}
		if err := server.Write(t.Context(), websocket.MessageText, []byte(incrementalFeedC)); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		want.outage, want.outageStarted, want.connectionData = false, time.Time{}, true
		want.recoveries, want.updates, want.lastUpdate, want.closedOutageDuration = 1, 2, origin.Add(75*time.Second), 75*time.Second
		checkState()
		requireHTTPStatus(t, host, componentstatus.StatusOK, nil)
		wantCalls := []time.Time{origin.Add(time.Second), origin.Add(61 * time.Second), origin.Add(65 * time.Second), origin.Add(75 * time.Second)}
		wantMethods := []string{"OPTIONS", "OPTIONS", "OPTIONS", "POST", "GET", "OPTIONS", "POST", "GET"}
		if !reflect.DeepEqual(calls, wantCalls) || !reflect.DeepEqual(methods, wantMethods) || !reflect.DeepEqual(indexes, []int{0, 1, 2, 3}) {
			t.Fatalf("calls=%v methods=%v indexes=%v", calls, methods, indexes)
		}
		for _, body := range bodies {
			if *body != (preflightTestBody{closes: 1}) {
				t.Fatalf("body=%+v", body)
			}
		}
		wantMetrics := zeroOperationalMetrics("f1livetiming")
		for name, value := range map[string]float64{"connection_active": 1, "subscription_active": 1, "outages": 1, "reconnect_attempts": 4, "recoveries": 1, "normalized_updates": 2} {
			wantMetrics[metricPrefix+name].Points[0].Value = value
		}
		wantMetrics[metricPrefix+"last_update_age"] = metricResult{"s", "Float64Gauge", []metricPoint{{"f1livetiming", 0}}}
		if got := collectOperational(t, reader); !reflect.DeepEqual(got, wantMetrics) {
			t.Fatalf("metrics=%#v, want %#v", got, wantMetrics)
		}
		fields := httpProgressFields(4, 75, 75, 0, 2)
		fields["connection_active"], fields["subscription_active"] = true, true
		recovered := logs.FilterMessage(recoveryMessage).All()
		if len(recovered) != 1 || !reflect.DeepEqual(recovered[0].ContextMap(), fields) || logs.FilterMessage(outageMessage).Len() != 1 || logs.FilterMessageSnippet("First Live Timing").Len() != 1 {
			t.Fatalf("recovery notices=%+v", recovered)
		}
		if err := r.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
		want.connection, want.subscription, want.connectionData, want.stopped, want.summarized = false, false, false, true, true
		checkState()
		fields["connection_active"], fields["subscription_active"], fields["outage_duration_seconds"] = false, false, float64(0)
		fields["outages"], fields["recoveries"], fields["consumer_failures"], fields["unresolved_outage"] = int64(1), int64(1), int64(0), false
		fields["invalid_unicode_updates"] = int64(0)
		summary := logs.FilterMessageSnippet("interruption summary").All()
		if len(summary) != 1 || !reflect.DeepEqual(summary[0].ContextMap(), fields) || len(host.events) != 0 {
			t.Fatalf("summary=%+v", summary)
		}
	})
}

func httpProgressFields(attempt int64, elapsed, outage, delay float64, updates int64) map[string]any {
	return map[string]any{"attempt": attempt, "run_elapsed_seconds": elapsed, "outage_duration_seconds": outage, "total_outage_duration_seconds": outage, "next_delay_seconds": delay, "connection_active": false, "subscription_active": false, "normalized_updates": updates}
}

func requireHTTPStatus(t *testing.T, host *statusHost, status componentstatus.Status, want error) {
	t.Helper()
	select {
	case event := <-host.events:
		if event.Status() != status || !errors.Is(event.Err(), want) {
			t.Fatalf("status=%v error=%v, want %v / %v", event.Status(), event.Err(), status, want)
		}
	default:
		t.Fatalf("missing status %v", status)
	}
}

func TestHTTPOperationalTerminalSetup(t *testing.T) {
	for _, stage := range []setupStage{stagePreflight, stageNegotiate, stageUpgrade} {
		for _, status := range []int{401, 403, 404, 302} {
			if stage == stageUpgrade && status == 404 {
				continue
			}
			locations := []string{""}
			if status == 302 {
				locations = append(locations, "%", "http://[::1", "https://private.test/redirect")
			}
			for _, location := range locations {
				t.Run(fmt.Sprintf("%s/%d/%q", stage, status, location), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						host := &statusHost{events: make(chan *componentstatus.Event, 8)}
						r, socket, logs := operationalTestRun(t, host)
						origin := time.Now()
						r.config = connectionTestConfig(t, "http://synthetic.test/private-route")
						client := livenessWebSocketClient(t, func(*websocket.Conn) { t.Error("unexpected upgrade") })
						base := client.Transport
						calls := 0
						redirects := 0
						client.CheckRedirect = func(*http.Request, []*http.Request) error {
							redirects++
							return http.ErrUseLastResponse
						}
						body := &preflightTestBody{}
						client.Transport = roundTripperFunc(func(request *http.Request) (*http.Response, error) {
							calls++
							if calls != int(stage) {
								return base.RoundTrip(request)
							}
							header := http.Header{"Retry-After": {"999999"}}
							if location != "" {
								header.Set("Location", location)
							}
							return &http.Response{StatusCode: status, Header: header, Body: body}, nil
						})
						r.client = client
						socket.reads <- livenessRead{contents: `{"type":3,"invocationId":"0","result":{}}` + "\x1e" + incrementalFeedA}
						synctest.Wait()
						requireAwaitingInput(t, host)
						requireHTTPStatus(t, host, componentstatus.StatusOK, nil)
						socket.reads <- livenessRead{err: errors.New("private-transport")}
						time.Sleep(time.Second)
						synctest.Wait()
						select {
						case <-r.done:
						default:
							t.Fatal("terminal HTTP response did not stop the run after its first reconnect")
						}
						requireHTTPStatus(t, host, componentstatus.StatusRecoverableError, errInputOutage)
						event := <-host.events
						guidance := ""
						if status == 401 || status == 403 {
							guidance = " Check the F1 TV token and access."
						}
						message := fmt.Sprintf("Live Timing input stopped: %s returned HTTP %d; Collector can still run.%s Press Ctrl-C to stop the Collector.", stage, status, guidance)
						failure := asSetupHTTPError(event.Err())
						if event.Status() != componentstatus.StatusPermanentError || failure == nil || *failure != (setupHTTPError{stage: stage, status: status}) || event.Err().Error() != message || errors.Is(event.Err(), f1engine.ErrInvalidLiveTimingData) {
							t.Fatalf("terminal=%v / %v", event.Status(), event.Err())
						}
						want := operationalState{started: origin, lastUpdate: origin, ready: true, outage: true, outageStarted: origin, outages: 1, attempts: 1, updates: 1, stopped: true, summarized: true}
						if got := *r.operational.state.Load(); got != want {
							t.Fatalf("terminal state=%+v, want %+v", got, want)
						}
						fields := httpProgressFields(1, 1, 1, 0, 1)
						fields["setup_stage"], fields["http_status"] = stage.String(), int64(status)
						entries := logs.FilterMessage(message).All()
						if len(entries) != 1 || entries[0].Level != zap.ErrorLevel || !reflect.DeepEqual(entries[0].ContextMap(), fields) {
							t.Fatalf("terminal log=%+v, want %+v", entries, fields)
						}
						delete(fields, "setup_stage")
						delete(fields, "http_status")
						fields["outages"], fields["recoveries"], fields["consumer_failures"], fields["unresolved_outage"] = int64(1), int64(0), int64(0), true
						fields["invalid_unicode_updates"] = int64(0)
						summary := logs.FilterMessageSnippet("interruption summary").All()
						if len(summary) != 1 || !reflect.DeepEqual(summary[0].ContextMap(), fields) {
							t.Fatalf("summary=%+v", summary)
						}
						time.Sleep(59 * time.Second)
						synctest.Wait()
						if calls != int(stage) || redirects != 0 || *body != (preflightTestBody{closes: 1}) || *r.operational.state.Load() != want || len(host.events) != 0 {
							t.Fatal("terminal setup retried or changed status/state")
						}
						stopped := logs.FilterMessageSnippet("Live Timing input stopped;").All()
						if len(stopped) != 2 {
							t.Fatalf("stopped notices=%+v", stopped)
						}
						for i, entry := range stopped {
							if want := httpProgressFields(1, float64((i+1)*30), float64((i+1)*30), 0, 1); !reflect.DeepEqual(entry.ContextMap(), want) {
								t.Fatalf("stopped fields=%+v, want %+v", entry.ContextMap(), want)
							}
						}
					})
				})
			}
		}
	}
}

func TestHTTPOperationalRetryAfterLoggingAndCancellation(t *testing.T) {
	for _, test := range []struct {
		name    string
		blocked time.Duration
		cancel  bool
	}{
		{"cleanup and logging spend hint", 20 * time.Second, false},
		{"logging past deadline", 80 * time.Second, false},
		{"cancel blocked notice", 20 * time.Second, true},
		{"cancel notice past deadline", 80 * time.Second, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				core, logs := observer.New(zap.InfoLevel)
				entered, release := make(chan struct{}), make(chan struct{})
				releaseLog := sync.OnceFunc(func() { close(release) })
				progress := 0
				settings := receivertest.NewNopSettings(Type)
				settings.Logger = zap.New(core, zap.Hooks(func(entry zapcore.Entry) error {
					if strings.Contains(entry.Message, "reconnect progress") {
						progress++
						if progress == 3 {
							close(entered)
							<-release
						}
					}
					return nil
				}))
				r := newLiveTimingReceiver(connectionTestConfig(t, "http://synthetic.test"), settings)
				var err error
				r.operational, err = newOperationalReporter(t.Context(), settings)
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(t.Context())
				r.cancel, r.done = cancel, make(chan struct{})
				defer func() { cancel(); releaseLog(); _ = r.Shutdown(context.Background()) }()
				origin := time.Now()
				var calls []time.Time
				body := &slowHTTPCloseBody{delay: 5 * time.Second}
				r.client.Transport = roundTripperFunc(func(*http.Request) (*http.Response, error) {
					calls = append(calls, time.Now())
					if len(calls) == 1 {
						return &http.Response{StatusCode: 503, Header: http.Header{"Retry-After": {"60"}}, Body: body}, nil
					}
					return &http.Response{StatusCode: 401, Header: make(http.Header), Body: http.NoBody}, nil
				})
				// Explicit ticks avoid a periodic mutex waiter while logging blocks.
				r.operational.apply(operationalInput{event: opStart})
				socket := newLivenessSocket()
				go r.run(ctx, &signalRConnection{conn: socket}, r.done)
				socket.reads <- livenessRead{err: errors.New("private-transport")}
				<-entered // first failure observed at +1, body close ends at +6
				want := operationalState{started: origin, outage: true, outageStarted: origin, outages: 1, attempts: 1, retryAt: origin.Add(61 * time.Second)}
				if got := *r.operational.state.Load(); got != want || *body != (slowHTTPCloseBody{delay: 5 * time.Second, closes: 1}) {
					t.Fatalf("schedule=%+v body=%+v", got, body)
				}
				entries := logs.FilterMessageSnippet("reconnect progress").All()
				if len(entries) != 3 || !reflect.DeepEqual(entries[2].ContextMap(), httpProgressFields(1, 6, 6, 55, 0)) {
					t.Fatalf("schedule log=%+v", entries)
				}
				time.Sleep(test.blocked)
				if test.cancel {
					cancel()
				}
				releaseLog()
				synctest.Wait()
				if !test.cancel && time.Since(origin) < 61*time.Second {
					r.operational.apply(operationalInput{event: opTick})
					entries := logs.FilterMessageSnippet("reconnect progress").All()
					if !reflect.DeepEqual(entries[len(entries)-1].ContextMap(), httpProgressFields(1, 26, 26, 35, 0)) {
						t.Fatal("logging restarted server delay")
					}
					time.Sleep(35 * time.Second)
				}
				<-r.done
				want.retryAt, want.stopped, want.summarized = time.Time{}, true, true
				wantCalls := []time.Time{origin.Add(time.Second)}
				if !test.cancel {
					want.attempts = 2
					wantCalls = append(wantCalls, origin.Add(max(61*time.Second, 6*time.Second+test.blocked)))
				}
				if got := *r.operational.state.Load(); got != want || !reflect.DeepEqual(calls, wantCalls) {
					t.Fatalf("finished=%+v calls=%v, want %+v calls=%v", got, calls, want, wantCalls)
				}
				fields := httpProgressFields(want.attempts, time.Since(origin).Seconds(), time.Since(origin).Seconds(), 0, 0)
				fields["outages"], fields["recoveries"], fields["consumer_failures"], fields["unresolved_outage"] = int64(1), int64(0), int64(0), true
				fields["invalid_unicode_updates"] = int64(0)
				summary := logs.FilterMessageSnippet("interruption summary").All()
				if len(summary) != 1 || !reflect.DeepEqual(summary[0].ContextMap(), fields) {
					t.Fatalf("summary=%+v", summary)
				}
			})
		})
	}
}

type slowHTTPCloseBody struct {
	delay         time.Duration
	reads, closes int
}

func (b *slowHTTPCloseBody) Read([]byte) (int, error) {
	b.reads++
	return 0, errors.New("private-body")
}
func (b *slowHTTPCloseBody) Close() error { b.closes++; time.Sleep(b.delay); return nil }

func TestHTTPOperationalCancelLargeRetryAfterWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := &statusHost{events: make(chan *componentstatus.Event, 8)}
		r, socket, logs := operationalTestRun(t, host)
		r.config = connectionTestConfig(t, "http://synthetic.test")
		origin := time.Now()
		calls := 0
		r.client.Transport = roundTripperFunc(func(*http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"86400"}}, Body: http.NoBody}, nil
		})
		socket.reads <- livenessRead{err: errors.New("private-transport")}
		time.Sleep(30 * time.Second)
		synctest.Wait()
		want := operationalState{started: origin, outage: true, outageStarted: origin, outages: 1, attempts: 1, retryAt: origin.Add(time.Second).Add(24 * time.Hour)}
		if got := *r.operational.state.Load(); got != want {
			t.Fatalf("large hint=%+v, want %+v", got, want)
		}
		if err := r.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
		want.retryAt, want.stopped, want.summarized = time.Time{}, true, true
		if got := *r.operational.state.Load(); got != want || calls != 1 || time.Since(origin) != 30*time.Second {
			t.Fatalf("canceled state=%+v calls=%d", got, calls)
		}
		requireAwaitingInput(t, host)
		requireHTTPStatus(t, host, componentstatus.StatusRecoverableError, errInputOutage)
		if len(host.events) != 0 || logs.FilterMessageSnippet("interruption summary").Len() != 1 || logs.FilterMessage(recoveryMessage).Len() != 0 {
			t.Fatal("canceled wait manufactured status/recovery")
		}
	})
}

type orderedStatusHost struct {
	b                *statusBroadcaster
	entered, release chan struct{}
	mu               sync.Mutex
	events           []componentstatus.Status
}

func (*orderedStatusHost) GetExtensions() map[component.ID]component.Component { return nil }
func (h *orderedStatusHost) Report(e *componentstatus.Event) {
	// External reporting may query extensions. The broadcaster state lock must
	// not be held here, including during late-host replay.
	h.b.GetExtensions()
	if e.Status() == componentstatus.StatusRecoverableError {
		close(h.entered)
		<-h.release
	}
	h.mu.Lock()
	h.events = append(h.events, e.Status())
	h.mu.Unlock()
}

func TestStatusConcurrentReplayOrdering(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &statusBroadcaster{}
		b.Report(componentstatus.NewRecoverableErrorEvent(errInputOutage))
		h := &orderedStatusHost{b: b, entered: make(chan struct{}), release: make(chan struct{})}
		registered := make(chan struct{})
		go func() { b.register(h); close(registered) }()
		<-h.entered
		if b.delivery.TryLock() {
			b.delivery.Unlock()
			close(h.release)
			<-registered
			t.Fatal("replay released delivery ordering before external report finished")
		}
		reported := make(chan struct{})
		go func() { b.Report(componentstatus.NewEvent(componentstatus.StatusOK)); close(reported) }()
		close(h.release)
		<-registered
		<-reported
		want := []componentstatus.Status{componentstatus.StatusRecoverableError, componentstatus.StatusOK}
		if !reflect.DeepEqual(h.events, want) {
			t.Fatalf("late host received %v, want %v", h.events, want)
		}
		late := &statusHost{events: make(chan *componentstatus.Event, 1)}
		b.register(late)
		if e := <-late.events; e.Status() != componentstatus.StatusOK {
			t.Fatalf("latest replay = %v", e.Status())
		}
	})
}

func TestStatusConcurrentBroadcastOrdering(t *testing.T) {
	b := &statusBroadcaster{}
	h := &orderedStatusHost{b: b, entered: make(chan struct{}), release: make(chan struct{})}
	b.register(h)
	first, second := make(chan struct{}), make(chan struct{})
	go func() { b.Report(componentstatus.NewRecoverableErrorEvent(errInputOutage)); close(first) }()
	<-h.entered
	if b.delivery.TryLock() {
		b.delivery.Unlock()
		close(h.release)
		<-first
		t.Fatal("broadcast released delivery ordering before external report finished")
	}
	go func() { b.Report(componentstatus.NewEvent(componentstatus.StatusOK)); close(second) }()
	close(h.release)
	<-first
	<-second
	if want := []componentstatus.Status{componentstatus.StatusRecoverableError, componentstatus.StatusOK}; !reflect.DeepEqual(h.events, want) {
		t.Fatalf("broadcast order = %v, want %v", h.events, want)
	}
}
