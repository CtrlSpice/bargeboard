package f1livetimingreceiver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/CtrlSpice/bargeboard/internal/f1engine"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/component/componentstatus"
	"go.opentelemetry.io/collector/receiver/receivertest"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// Synthetic encoding probes exercise input quality, not source field semantics.
func TestPayloadQualityScalarScan(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		want      bool
	}{
		{"non-string scalars", `[null,true,false,0,-1.2e3]`, false},
		{"empty containers", `[{},[],""]`, false},
		{"replacement and literal astral", `["�","\uFFFD","🚀"]`, false},
		{"BMP boundaries", `["\uD7FF","\uE000","\uFFFF"]`, false},
		{"pair boundaries", `["\uD800\uDC00","\uDBFF\uDFFF"]`, false},
		{"mixed case pairs", `{"\ud83D\uDe80":"\uD800\uDC00\uDBFF\uDFFF"}`, false},
		{"literal escape text", `["\\uD800","\u005cuD800","\\\"\\uD800"]`, false},
		{"ordinary escapes", `"\b\f\n\r\t\/\u0000\"\\"`, false},
		{"first high", `"\uD800"`, true},
		{"last high", `"\uDBFF"`, true},
		{"first low", `"\uDC00"`, true},
		{"last low", `"\uDFFF"`, true},
		{"reversed", `"\uDC00\uD800"`, true},
		{"high high", `"\uD800\uDBFF"`, true},
		{"low low", `"\uDC00\uDFFF"`, true},
		{"above low", `"\uDBFF\uE000"`, true},
		{"interrupted pair", `"\uD800x\uDC00"`, true},
		{"escaped low text", `"\uD800\\uDC00"`, true},
		{"separate strings", `["\uD800","\uDC00"]`, true},
		{"key value boundary", `{"\uD800":"\uDC00"}`, true},
		{"nested unknown key", `{"unused":[0,{"\uDC00":null}]}`, true},
		{"overwritten value", `{"unused":"\uD800","unused":"ok"}`, true},
		{"noncollapsing keys", `{"\uD800":1,"\uDFFF":2,"�":3}`, true},
		{"escaped quote before surrogate", `"\"\\\"\uD800"`, true},
		{"pair then high", `"\uD800\uDC00\uD800"`, true},
		{"pair then low", `"\uD800\uDC00\uDC00"`, true},
		{"deep valid limit", strings.Repeat("[", 10000) + `"\\uD800"` + strings.Repeat("]", 10000), false},
		{"deep invalid scalar limit", nestedJSONArrays(10000), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := []byte(tc.raw)
			if !json.Valid(raw) {
				t.Fatal("test requires valid JSON grammar")
			}
			if got := f1engine.HasInvalidJSONScalars(raw); got != tc.want || string(raw) != tc.raw {
				t.Fatalf("scan = %t, want %t; preserved=%t", got, tc.want, string(raw) == tc.raw)
			}
			// The same original representation must survive both normalization paths.
			for _, compressed := range []bool{false, true} {
				topic, payload := "Unused", json.RawMessage(raw)
				if compressed {
					topic, payload = "Unused.z", compressedJSONPayload(t, raw)
				}
				before := bytes.Clone(payload)
				at := time.Date(2026, 8, 21, 10, 30, 0, 0, time.UTC)
				batch := f1engine.WireBatch{Source: f1engine.Feed, Updates: []f1engine.WireUpdate{{Topic: topic, Payload: payload, Timestamp: "2026-08-21T10:30:00Z", Source: f1engine.Feed}}}
				got, err := f1engine.NormalizeBatch(batch, at)
				want := f1engine.Batch{Source: f1engine.Feed, RequestedTopics: []string{}, PresentTopics: []string{}, ObservationTime: at,
					Updates: []f1engine.Update{{Topic: "Unused", Payload: json.RawMessage(tc.raw), Timestamp: at, Source: f1engine.Feed}}}
				if tc.want {
					want.InvalidUnicodeUpdates = 1
				}
				if err != nil || !reflect.DeepEqual(got, want) || !bytes.Equal(payload, before) {
					t.Fatalf("compressed=%t: err=%v, full result match=%t, input preserved=%t", compressed, err, reflect.DeepEqual(got, want), bytes.Equal(payload, before))
				}
				payload[0] = '!'
				if !reflect.DeepEqual(got, want) {
					t.Fatal("normalized payload aliases wire storage")
				}
				payload[0] = before[0]
			}
		})
	}
}

func TestPayloadQualitySnapshotAtomicity(t *testing.T) {
	at := time.Unix(100, 0)
	const affected = ` { "unused":"\uD800", "\uDC00":["\uDBFF", "\uDFFF"] } `
	const clean = `{"text":"�","pair":"\uD800\uDC00"}`
	batch := f1engine.WireBatch{Source: f1engine.Snapshot,
		RequestedTopics: []string{"Missing", "Plain", "Inflated.z", "Clean"}, PresentTopics: []string{"Clean", "Inflated.z", "Plain"},
		Updates: []f1engine.WireUpdate{
			{Topic: "Clean", Payload: json.RawMessage(clean), Source: f1engine.Snapshot},
			{Topic: "Inflated.z", Payload: compressedJSONPayload(t, []byte(affected)), Source: f1engine.Snapshot},
			{Topic: "Plain", Payload: json.RawMessage(affected), Source: f1engine.Snapshot},
		}}
	got, err := f1engine.NormalizeBatch(batch, at)
	want := f1engine.Batch{Source: f1engine.Snapshot,
		RequestedTopics: []string{"Missing", "Plain", "Inflated", "Clean"}, PresentTopics: []string{"Clean", "Inflated", "Plain"}, ObservationTime: at, InvalidUnicodeUpdates: 2,
		Updates: []f1engine.Update{
			{Topic: "Clean", Payload: json.RawMessage(clean), Source: f1engine.Snapshot},
			{Topic: "Inflated", Payload: json.RawMessage(affected), Source: f1engine.Snapshot},
			{Topic: "Plain", Payload: json.RawMessage(affected), Source: f1engine.Snapshot},
		}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("snapshot = %#v, %v; want %#v", got, err, want)
	}
	batch.RequestedTopics[0], batch.PresentTopics[0] = "changed", "changed"
	for i := range batch.Updates {
		batch.Updates[i].Payload[0] = '!'
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatal("normalized snapshot aliases source bytes or manifests")
	}
}

func TestPayloadQualityRejectedBatchHasNoFindings(t *testing.T) {
	for _, tc := range []struct {
		name, topic string
		payload     json.RawMessage
	}{
		{"raw UTF8", "B", json.RawMessage("\"\xff\"")},
		{"JSON grammar", "B", json.RawMessage(`{"bad":"\uD800",}`)},
		{"escape grammar", "B", json.RawMessage(`"\uD80G"`)},
		{"depth", "B", json.RawMessage(nestedJSONArrays(10001))},
		{"inflated UTF8", "B.z", compressedJSONPayload(t, []byte("\"\xff\""))},
		{"inflated grammar", "B.z", compressedJSONPayload(t, []byte(`"\uD800" false`))},
		{"inflated depth", "B.z", compressedJSONPayload(t, []byte(nestedJSONArrays(10001)))},
		{"inflated size", "B.z", compressedJSONPayload(t, []byte(`"\uD800`+strings.Repeat("x", f1engine.MaxDecompressedPayloadSize-7)+`"`))},
		{"encoded size", "B.z", json.RawMessage(`"` + strings.Repeat("A", f1engine.MaxEncodedPayloadSize+1) + `"`)},
		{"base64", "B.z", json.RawMessage(`"!"`)},
		{"DEFLATE", "B.z", json.RawMessage(`"AAAA"`)},
		{"compressed outer scalar", "B.z", json.RawMessage(`"\uD800"`)},
		{"manifest normalized collision", "A.z", compressedJSONPayload(t, []byte(`{}`))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, badFirst := range []bool{false, true} {
				batch := f1engine.WireBatch{Source: f1engine.Snapshot, RequestedTopics: []string{"A", tc.topic}, PresentTopics: []string{"A", tc.topic},
					Updates: []f1engine.WireUpdate{
						{Topic: "A", Payload: json.RawMessage(`{"\uD800":"\uDC00"}`), Source: f1engine.Snapshot},
						{Topic: tc.topic, Payload: bytes.Clone(tc.payload), Source: f1engine.Snapshot},
					}}
				if badFirst {
					batch.PresentTopics[0], batch.PresentTopics[1] = batch.PresentTopics[1], batch.PresentTopics[0]
					batch.Updates[0], batch.Updates[1] = batch.Updates[1], batch.Updates[0]
				}
				payloads := []string{string(batch.Updates[0].Payload), string(batch.Updates[1].Payload)}
				got, err := f1engine.NormalizeBatch(batch, time.Unix(100, 0))
				if !errors.Is(err, f1engine.ErrInvalidLiveTimingData) || !reflect.DeepEqual(got, f1engine.Batch{}) {
					t.Fatalf("badFirst=%t: rejected batch = %#v, %v", badFirst, got, err)
				}
				if string(batch.Updates[0].Payload) != payloads[0] || string(batch.Updates[1].Payload) != payloads[1] {
					t.Fatal("rejected normalization changed source bytes")
				}
			}
		})
	}
}

func TestPayloadQualityInflatedSizeBoundary(t *testing.T) {
	for _, size := range []int{f1engine.MaxDecompressedPayloadSize - 1, f1engine.MaxDecompressedPayloadSize} {
		t.Run(fmt.Sprint(size), func(t *testing.T) {
			payload := `"\uD800` + strings.Repeat("x", size-8) + `"`
			at := time.Unix(100, 0)
			got, err := f1engine.NormalizeBatch(f1engine.WireBatch{Source: f1engine.Snapshot, RequestedTopics: []string{"A.z"}, PresentTopics: []string{"A.z"},
				Updates: []f1engine.WireUpdate{{Topic: "A.z", Payload: compressedJSONPayload(t, []byte(payload)), Source: f1engine.Snapshot}}}, at)
			want := f1engine.Batch{Source: f1engine.Snapshot, RequestedTopics: []string{"A"}, PresentTopics: []string{"A"}, ObservationTime: at, InvalidUnicodeUpdates: 1,
				Updates: []f1engine.Update{{Topic: "A", Payload: json.RawMessage(payload), Source: f1engine.Snapshot}}}
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatalf("size=%d: err=%v, full result match=%t", size, err, reflect.DeepEqual(got, want))
			}
		})
	}
}

func TestPayloadQualityOperationalReduction(t *testing.T) {
	at := time.Unix(100, 0)
	state := operationalState{started: at, connection: true}
	want := state
	step := func(in operationalInput, notice operationalNotice) {
		t.Helper()
		in.at = at
		got, effect := reduceOperational(state, in)
		if got != want || effect != notice {
			t.Fatalf("event=%v: state=%+v notice=%v; want %+v / %v", in.event, got, effect, want, notice)
		}
		state = got
	}
	step(operationalInput{event: opPeriodicTick}, noticeWaiting)
	want.subscription, want.connectionData, want.ready = true, true, true
	want.updates, want.lastUpdate = 3, at
	want.invalidUnicodeUpdates, want.reportedInvalidUnicodeUpdates = 2, 2
	step(operationalInput{event: opBatch, snapshot: true, updates: 3, invalidUnicodeUpdates: 2}, noticeFirstData)
	want.updates, want.invalidUnicodeUpdates = 5, 4
	step(operationalInput{event: opBatch, updates: 2, invalidUnicodeUpdates: 2}, noticeNone)
	// Retry progress uses opTick too; it must not flush the quality cadence.
	step(operationalInput{event: opTick}, noticeNone)
	want.consumerFailures = 1
	step(operationalInput{event: opConsumerFailure}, noticeConsumerFailure)
	want.updates = 6
	step(operationalInput{event: opBatch, updates: 1}, noticeNone)
	want.reportedInvalidUnicodeUpdates = 4
	step(operationalInput{event: opPeriodicTick}, noticeNone)
	step(operationalInput{event: opPeriodicTick}, noticeNone)
	want.connection, want.subscription, want.connectionData = false, false, false
	want.outage, want.outageStarted, want.outages = true, at, 1
	step(operationalInput{event: opOutage}, noticeOutage)
	want.connection = true
	step(operationalInput{event: opConnected}, noticeNone)
	want.updates, want.invalidUnicodeUpdates, want.connectionData = 7, 5, true
	step(operationalInput{event: opBatch, updates: 1, invalidUnicodeUpdates: 1}, noticeNone)
	// Quality reporting and transport progress coexist; neither erases the other.
	want.reportedInvalidUnicodeUpdates = 5
	step(operationalInput{event: opPeriodicTick}, noticeProgress)
	want.subscription, want.outage, want.outageStarted, want.recoveries = true, false, time.Time{}, 1
	step(operationalInput{event: opBatch, snapshot: true}, noticeRecovered)
	want.updates, want.invalidUnicodeUpdates = 8, 6
	step(operationalInput{event: opBatch, updates: 1, invalidUnicodeUpdates: 1}, noticeNone)
	want.connection, want.subscription, want.connectionData, want.stopped = false, false, false, true
	want.outage, want.outageStarted, want.outages = true, at, 2
	step(operationalInput{event: opInvalid}, noticeInvalid)
	want.summarized = true
	step(operationalInput{event: opFinish}, noticeSummary)
	step(operationalInput{event: opFinish}, noticeNone)
	step(operationalInput{event: opBatch, updates: 100, invalidUnicodeUpdates: 100}, noticeNone)
	step(operationalInput{event: opPeriodicTick}, noticeStopped)
	step(operationalInput{event: opTick}, noticeStopped)
}

func TestPayloadQualityFirstFindingDuringTransportRecovery(t *testing.T) {
	at := time.Unix(100, 0)
	before := operationalState{started: at.Add(-time.Hour), ready: true, outage: true, outageStarted: at.Add(-time.Second), outages: 1, connection: true, updates: 3, lastUpdate: at.Add(-time.Minute)}
	got, notice := reduceOperational(before, operationalInput{event: opBatch, at: at, snapshot: true, updates: 2, invalidUnicodeUpdates: 1})
	want := operationalState{started: before.started, ready: true, connection: true, subscription: true, connectionData: true, outages: 1, recoveries: 1, closedOutageDuration: time.Second,
		updates: 5, lastUpdate: at, invalidUnicodeUpdates: 1, reportedInvalidUnicodeUpdates: 1}
	if got != want || notice != noticeRecovered {
		t.Fatalf("state=%+v notice=%v; want %+v / %v", got, notice, want, noticeRecovered)
	}
}

func TestPayloadQualityResultShapesStayBounded(t *testing.T) {
	for _, tc := range []struct {
		value  any
		fields string
	}{
		{f1engine.Batch{}, "Source RequestedTopics PresentTopics ObservationTime Updates InvalidUnicodeUpdates"},
		{f1engine.Update{}, "Topic Payload Timestamp Source InitialArchiveRadio"},
		{operationalState{}, "started outageStarted lastUpdate retryAt connection subscription connectionData ready outage stopped summarized outages attempts recoveries updates consumerFailures invalidUnicodeUpdates reportedInvalidUnicodeUpdates closedOutageDuration"},
		{operationalInput{}, "event at delay notBefore setupStage httpStatus updates invalidUnicodeUpdates snapshot"},
	} {
		typeOf := reflect.TypeOf(tc.value)
		var fields []string
		for i := 0; i < typeOf.NumField(); i++ {
			fields = append(fields, typeOf.Field(i).Name)
		}
		if strings.Join(fields, " ") != tc.fields {
			t.Fatalf("review complete oracle for %s: %v", typeOf, fields)
		}
	}
}

// Independent exact notice oracle: no payload-derived fields or category labels.
const wantPayloadQualityMessage = "Live Timing payload contains malformed Unicode scalar escapes; normalized payload bytes preserved; input observation does not imply racing export"

func assertPayloadQualityWarnings(t *testing.T, logs *observer.ObservedLogs, totals, deltas []int64) {
	t.Helper()
	warnings := logs.FilterMessage(wantPayloadQualityMessage).All()
	if len(warnings) != len(totals) || len(totals) != len(deltas) {
		t.Fatalf("quality warnings=%+v; want totals=%v deltas=%v", warnings, totals, deltas)
	}
	for i, warning := range warnings {
		want := map[string]any{"invalid_unicode_updates": totals[i], "new_invalid_unicode_updates": deltas[i]}
		if warning.Level != zap.WarnLevel || !reflect.DeepEqual(warning.ContextMap(), want) {
			t.Fatalf("warning=%+v; want fields=%v", warning, want)
		}
	}
}

func TestPayloadQualityRuntimeCadenceAndSummary(t *testing.T) {
	for _, metricsEnabled := range []bool{false, true} {
		name := "metrics-None"
		if metricsEnabled {
			name = "metrics-enabled"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				reader := sdkmetric.NewManualReader()
				provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
				defer func() { _ = provider.Shutdown(t.Context()) }()
				settings := receivertest.NewNopSettings(Type)
				settings.ID = component.NewIDWithName(Type, "quality")
				core, logs := observer.New(zap.InfoLevel)
				settings.Logger = zap.New(core)
				if metricsEnabled {
					settings.MeterProvider = provider
				}
				r := newLiveTimingReceiver(nil, settings)
				var err error
				r.operational, err = newOperationalReporter(t.Context(), settings)
				if err != nil {
					t.Fatal(err)
				}
				host := &statusHost{events: make(chan *componentstatus.Event, 8)}
				origin := time.Now()
				r.operational.start(host)
				requireAwaitingInput(t, host)
				ctx, cancel := context.WithCancel(t.Context())
				r.cancel, r.done = cancel, make(chan struct{})
				socket := newLivenessSocket()
				connection := &signalRConnection{conn: socket}
				if err := connection.subscribe(ctx); err != nil {
					t.Fatal(err)
				}
				go r.run(ctx, connection, r.done)
				defer func() { _ = r.Shutdown(context.Background()) }()
				send := func(record string) { socket.reads <- livenessRead{contents: record}; synctest.Wait() }
				advance := func(d time.Duration) { time.Sleep(d); synctest.Wait() }
				const affected = `{"unused-secret-key":"synthetic-private-text\uD800","nested":["\uDC00","\uDFFF"]}`
				inflated := compressedJSONPayload(t, []byte(affected))
				feed := `{"type":1,"target":"feed","arguments":["Unused",` + affected + `,"2026-08-21T10:30:30Z"]}` + "\x1e"
				advance(10 * time.Second)
				send(hubPingRecord)
				advance(10 * time.Second)
				send(hubPingRecord)
				advance(9 * time.Second)
				// First quality notice accompanies a fully accepted nonempty snapshot.
				send(`{"type":3,"invocationId":"0","result":{"SessionInfo":` + affected + `,"CarData.z":` + string(inflated) + `,"Heartbeat":{}}}` + "\x1e")
				assertPayloadQualityWarnings(t, logs, []int64{2}, []int64{2})
				if (<-host.events).Status() != componentstatus.StatusOK || logs.FilterMessageSnippet("First Live Timing").Len() != 1 {
					t.Fatal("quality finding displaced first-data readiness")
				}
				// A/affected-B/C in one frame continues through C, counting B only once.
				send(incrementalFeedA + feed + incrementalFeedC)
				assertPayloadQualityWarnings(t, logs, []int64{2}, []int64{2})
				want := operationalState{started: origin, connection: true, subscription: true, connectionData: true, ready: true, updates: 6, lastUpdate: time.Now(), invalidUnicodeUpdates: 3, reportedInvalidUnicodeUpdates: 2}
				if *r.operational.state.Load() != want {
					t.Fatalf("accepted state=%+v; want %+v", r.operational.state.Load(), want)
				}
				advance(time.Second - time.Nanosecond)
				assertPayloadQualityWarnings(t, logs, []int64{2}, []int64{2})
				advance(time.Nanosecond) // Existing tick at t=30, not 30 seconds after first finding.
				assertPayloadQualityWarnings(t, logs, []int64{2, 3}, []int64{2, 1})
				send(feed) // After the tick: pending until t=60.
				r.operational.apply(operationalInput{event: opTick})
				assertPayloadQualityWarnings(t, logs, []int64{2, 3}, []int64{2, 1})
				for range 2 {
					advance(10 * time.Second)
					send(hubPingRecord)
				}
				advance(10*time.Second - time.Nanosecond)
				assertPayloadQualityWarnings(t, logs, []int64{2, 3}, []int64{2, 1})
				advance(time.Nanosecond)
				assertPayloadQualityWarnings(t, logs, []int64{2, 3, 4}, []int64{2, 1, 1})
				send(incrementalFeedC)
				for range 2 {
					advance(10 * time.Second)
					send(hubPingRecord)
				}
				advance(10 * time.Second)
				assertPayloadQualityWarnings(t, logs, []int64{2, 3, 4}, []int64{2, 1, 1})
				send(feed) // Shutdown must retain this unreported finding in its summary.
				want.updates, want.lastUpdate = 9, time.Now()
				want.invalidUnicodeUpdates, want.reportedInvalidUnicodeUpdates = 5, 4
				if *r.operational.state.Load() != want || len(host.events) != 0 {
					t.Fatalf("quality changed transport state/status: %+v", r.operational.state.Load())
				}
				wantMetrics := map[string]metricResult{}
				if metricsEnabled {
					wantMetrics = zeroOperationalMetrics("f1livetiming/quality")
					for name, value := range map[string]float64{"connection_active": 1, "subscription_active": 1, "normalized_updates": 9, "invalid_unicode_updates": 5} {
						wantMetrics[metricPrefix+name].Points[0].Value = value
					}
					wantMetrics[metricPrefix+"last_update_age"] = metricResult{"s", "Float64Gauge", []metricPoint{{"f1livetiming/quality", 0}}}
				}
				for range 2 {
					if got := collectOperational(t, reader); !reflect.DeepEqual(got, wantMetrics) || *r.operational.state.Load() != want {
						t.Fatalf("metrics=%#v; want %#v", got, wantMetrics)
					}
				}
				if err := r.Shutdown(t.Context()); err != nil {
					t.Fatal(err)
				}
				want.connection, want.subscription, want.connectionData, want.stopped, want.summarized = false, false, false, true, true
				if *r.operational.state.Load() != want {
					t.Fatalf("final state=%+v; want %+v", r.operational.state.Load(), want)
				}
				summary := logs.FilterMessageSnippet("interruption summary").All()
				wantSummary := map[string]any{"attempt": int64(0), "run_elapsed_seconds": float64(90), "outage_duration_seconds": float64(0), "total_outage_duration_seconds": float64(0), "next_delay_seconds": float64(0),
					"connection_active": false, "subscription_active": false, "normalized_updates": int64(9), "outages": int64(0), "recoveries": int64(0), "consumer_failures": int64(0), "unresolved_outage": false, "invalid_unicode_updates": int64(5)}
				if len(summary) != 1 || summary[0].Level != zap.InfoLevel || !reflect.DeepEqual(summary[0].ContextMap(), wantSummary) {
					t.Fatalf("summary=%+v; want fields=%v", summary, wantSummary)
				}
				assertPayloadQualityWarnings(t, logs, []int64{2, 3, 4}, []int64{2, 1, 1})
				// Exact complete log inventory forbids raw-text or semantic-recovery extras.
				if logs.Len() != 6 {
					t.Fatalf("unexpected output: %+v", logs.All())
				}
				advance(time.Minute)
				if logs.Len() != 6 {
					t.Fatal("reporter survived shutdown")
				}
			})
		})
	}
}

func TestPayloadQualityRuntimeRejectsWholeSnapshot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := &statusHost{events: make(chan *componentstatus.Event, 8)}
		r, socket, logs := operationalTestRun(t, host)
		requireAwaitingInput(t, host)
		origin := time.Now()
		var delivered []f1engine.Batch
		r.consume = func(_ context.Context, batch f1engine.Batch) error {
			delivered = append(delivered, batch)
			return nil
		}
		r.now = func() time.Time { return origin }
		socket.reads <- livenessRead{contents: incrementalFeedA + `{"type":3,"invocationId":"0","result":{"SessionInfo":{"unused":"\uD800"},"CarData.z":"AAAA"}}` + "\x1e" + incrementalFeedC}
		<-r.done
		want := operationalState{started: origin, outageStarted: origin, lastUpdate: origin, outage: true, stopped: true, summarized: true, outages: 1, updates: 1}
		wantBatch := f1engine.Batch{Source: f1engine.Feed, RequestedTopics: []string{}, PresentTopics: []string{}, ObservationTime: origin,
			Updates: []f1engine.Update{{Topic: "SessionStatus", Payload: []byte(`{"Status":"Started"}`), Timestamp: time.Date(2026, 8, 21, 10, 30, 0, 0, time.UTC), Source: f1engine.Feed}}}
		if *r.operational.state.Load() != want || !reflect.DeepEqual(delivered, []f1engine.Batch{wantBatch}) {
			t.Fatalf("state=%+v delivered=%#v; want %+v / %#v", r.operational.state.Load(), delivered, want, wantBatch)
		}
		assertPayloadQualityWarnings(t, logs, nil, nil)
		if (<-host.events).Status() != componentstatus.StatusPermanentError || len(host.events) != 0 || logs.FilterMessage(errPermanentLiveTimingFailure.Error()).Len() != 1 {
			t.Fatal("rejected normalization changed terminal failure policy")
		}
	})
}

func TestPayloadQualityRuntimeTerminalSummary(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		host := &statusHost{events: make(chan *componentstatus.Event, 8)}
		r, socket, logs := operationalTestRun(t, host)
		requireAwaitingInput(t, host)
		origin := time.Now()
		feed := `{"type":1,"target":"feed","arguments":["Unused",{"unused":"\uD800"},"2026-08-21T10:30:00Z"]}` + "\x1e"
		socket.reads <- livenessRead{contents: feed + feed + incrementalClose}
		<-r.done
		want := operationalState{started: origin, outageStarted: origin, lastUpdate: origin, outage: true, stopped: true, summarized: true, outages: 1, updates: 2,
			invalidUnicodeUpdates: 2, reportedInvalidUnicodeUpdates: 1}
		if *r.operational.state.Load() != want {
			t.Fatalf("terminal state=%+v; want %+v", r.operational.state.Load(), want)
		}
		assertPayloadQualityWarnings(t, logs, []int64{1}, []int64{1})
		wantSummary := map[string]any{"attempt": int64(0), "run_elapsed_seconds": float64(0), "outage_duration_seconds": float64(0), "total_outage_duration_seconds": float64(0), "next_delay_seconds": float64(0),
			"connection_active": false, "subscription_active": false, "normalized_updates": int64(2), "outages": int64(1), "recoveries": int64(0), "consumer_failures": int64(0), "unresolved_outage": true, "invalid_unicode_updates": int64(2)}
		summary := logs.FilterMessageSnippet("interruption summary").All()
		if len(summary) != 1 || !reflect.DeepEqual(summary[0].ContextMap(), wantSummary) || logs.FilterMessage(errSourceStopped.Error()).Len() != 1 || logs.Len() != 4 {
			t.Fatalf("terminal output=%+v", logs.All())
		}
		if (<-host.events).Status() != componentstatus.StatusPermanentError || len(host.events) != 0 {
			t.Fatal("quality findings changed component status")
		}
		time.Sleep(30 * time.Second)
		synctest.Wait()
		assertPayloadQualityWarnings(t, logs, []int64{1}, []int64{1})
		if *r.operational.state.Load() != want || logs.FilterMessageSnippet("Live Timing input stopped;").Len() != 1 || logs.FilterMessageSnippet("interruption summary").Len() != 1 || logs.Len() != 5 {
			t.Fatalf("periodic reporting changed terminal quality result: %+v / %+v", r.operational.state.Load(), logs.All())
		}
	})
}

func TestPayloadQualitySummaryWaitsForConsumer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, socket, logs := operationalTestRun(t, nil)
		origin := time.Now()
		entered, release := make(chan struct{}), make(chan struct{})
		r.consume = func(context.Context, f1engine.Batch) error {
			close(entered)
			<-release
			return errors.New("synthetic private consumer failure")
		}
		socket.reads <- livenessRead{contents: `{"type":3,"invocationId":"0","result":{"SessionInfo":{"unused":"\uD800"}}}` + "\x1e"}
		<-entered
		want := operationalState{started: origin, lastUpdate: origin, connection: true, subscription: true, connectionData: true, ready: true, updates: 1, invalidUnicodeUpdates: 1, reportedInvalidUnicodeUpdates: 1}
		assertPayloadQualityWarnings(t, logs, []int64{1}, []int64{1})
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		if err := r.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) || *r.operational.state.Load() != want || logs.FilterMessageSnippet("interruption summary").Len() != 0 {
			t.Fatalf("premature summary/state change: err=%v state=%+v", err, r.operational.state.Load())
		}
		close(release)
		<-r.done
		want.connection, want.subscription, want.connectionData, want.stopped, want.summarized = false, false, false, true, true
		want.consumerFailures = 1
		if *r.operational.state.Load() != want {
			t.Fatalf("consumer completion=%+v; want %+v", r.operational.state.Load(), want)
		}
		wantSummary := map[string]any{"attempt": int64(0), "run_elapsed_seconds": float64(1), "outage_duration_seconds": float64(0), "total_outage_duration_seconds": float64(0), "next_delay_seconds": float64(0),
			"connection_active": false, "subscription_active": false, "normalized_updates": int64(1), "outages": int64(0), "recoveries": int64(0), "consumer_failures": int64(1), "unresolved_outage": false, "invalid_unicode_updates": int64(1)}
		summary := logs.FilterMessageSnippet("interruption summary").All()
		consumer := logs.FilterMessage("F1 live timing batch consumer failed; input observation does not imply export").All()
		if len(summary) != 1 || !reflect.DeepEqual(summary[0].ContextMap(), wantSummary) || len(consumer) != 1 || len(consumer[0].Context) != 0 || logs.Len() != 5 {
			t.Fatalf("unexpected completion output: %+v", logs.All())
		}
	})
}

func TestPayloadQualityDistinctInputsHaveFixedCardinality(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader := sdkmetric.NewManualReader()
		provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
		defer func() { _ = provider.Shutdown(t.Context()) }()
		settings := receivertest.NewNopSettings(Type)
		settings.ID, settings.MeterProvider = component.NewID(Type), provider
		core, logs := observer.New(zap.InfoLevel)
		settings.Logger = zap.New(core)
		r, err := newOperationalReporter(t.Context(), settings)
		if err != nil {
			t.Fatal(err)
		}
		defer r.stop(t.Context())
		origin := time.Now()
		r.apply(operationalInput{event: opStart})
		r.apply(operationalInput{event: opConnected})
		for i := range 128 {
			// Vary topics, nested keys, and text independently; none is a label.
			batch, err := f1engine.NormalizeBatch(f1engine.WireBatch{Source: f1engine.Feed, Updates: []f1engine.WireUpdate{{
				Topic: fmt.Sprintf("Unused%d", i), Payload: []byte(fmt.Sprintf(`{"key%d":{"nested%d":"text%d\uD800","\uDC00":null}}`, i, i*2, i*3)),
				Timestamp: "2026-08-21T10:30:00Z", Source: f1engine.Feed,
			}}}, origin)
			if err != nil {
				t.Fatal(err)
			}
			r.apply(operationalInput{event: opBatch, updates: len(batch.Updates), invalidUnicodeUpdates: batch.InvalidUnicodeUpdates})
		}
		assertPayloadQualityWarnings(t, logs, []int64{1}, []int64{1})
		r.apply(operationalInput{event: opPeriodicTick})
		assertPayloadQualityWarnings(t, logs, []int64{1, 128}, []int64{1, 127})
		want := operationalState{started: origin, lastUpdate: origin, connection: true, connectionData: true, updates: 128, invalidUnicodeUpdates: 128, reportedInvalidUnicodeUpdates: 128}
		if *r.state.Load() != want {
			t.Fatalf("state=%+v; want %+v", r.state.Load(), want)
		}
		wantMetrics := zeroOperationalMetrics("f1livetiming")
		wantMetrics[metricPrefix+"connection_active"].Points[0].Value = 1
		wantMetrics[metricPrefix+"normalized_updates"].Points[0].Value = 128
		wantMetrics[metricPrefix+"invalid_unicode_updates"].Points[0].Value = 128
		wantMetrics[metricPrefix+"last_update_age"] = metricResult{"s", "Float64Gauge", []metricPoint{{"f1livetiming", 0}}}
		if got := collectOperational(t, reader); !reflect.DeepEqual(got, wantMetrics) {
			t.Fatalf("metrics=%#v; want %#v", got, wantMetrics)
		}
	})
}
