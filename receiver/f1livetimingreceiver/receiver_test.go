package f1livetimingreceiver

import (
	"bytes"
	"compress/flate"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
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
	"go.opentelemetry.io/collector/consumer"
	"go.opentelemetry.io/collector/consumer/consumertest"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/plog"
	"go.opentelemetry.io/collector/pdata/pmetric"
	"go.opentelemetry.io/collector/pdata/ptrace"
	"go.opentelemetry.io/collector/receiver/receivertest"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestReceiverReconnectsAfterLivenessExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var connections atomic.Int32
		firstPeer := make(chan *websocket.Conn, 1)
		firstClosed := make(chan struct{})
		client := livenessWebSocketClient(t, func(socket *websocket.Conn) {
			_, handshake, err := socket.Read(t.Context())
			if err != nil || string(handshake) != handshakeRequest {
				t.Errorf("handshake = %q, %v", handshake, err)
				return
			}
			if err := socket.Write(t.Context(), websocket.MessageText, []byte("{}\x1e")); err != nil {
				t.Error(err)
				return
			}
			_, subscription, err := socket.Read(t.Context())
			wantSubscription, _ := encodeSubscribeInvocation(subscriptionTopics())
			if err != nil || string(subscription) != string(wantSubscription) {
				t.Errorf("subscription = %q, %v", subscription, err)
				return
			}
			if connections.Add(1) == 1 {
				defer close(firstClosed)
				firstPeer <- socket
				for {
					if _, _, err := socket.Read(t.Context()); err != nil {
						return
					}
				}
			}
			if err := socket.Write(t.Context(), websocket.MessageText, []byte(incrementalFeedA+incrementalClose)); err != nil {
				t.Error(err)
			}
		})
		r := newLiveTimingReceiver(connectionTestConfig(t, "http://synthetic.test"), receivertest.NewNopSettings(Type))
		r.client = client
		logs, observed := observer.New(zap.WarnLevel)
		r.settings.Logger = zap.New(logs)
		var attempts []int
		r.retryDelay = func(attempt int) time.Duration {
			attempts = append(attempts, attempt)
			return reconnectDelay(attempt)
		}
		// Racing observation time deliberately does not advance with liveness.
		observation := time.Unix(1, 0)
		r.now = func() time.Time { return observation }
		var batches []f1engine.Batch
		r.consume = func(_ context.Context, batch f1engine.Batch) error {
			batches = append(batches, batch)
			return nil
		}
		if err := r.Start(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		server := <-firstPeer
		for range 2 {
			time.Sleep(10 * time.Second)
			if err := server.Write(t.Context(), websocket.MessageText, []byte(hubPingRecord)); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}
		time.Sleep(10 * time.Second)
		synctest.Wait()
		<-firstClosed
		if connections.Load() != 1 || !reflect.DeepEqual(attempts, []int{0}) {
			t.Fatalf("before backoff: connections = %d, attempts = %v", connections.Load(), attempts)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		<-r.done
		if err := r.Shutdown(t.Context()); err != nil {
			t.Fatal(err)
		}
		want, err := f1engine.NormalizeBatch(incrementalWantFeed("Started", "2026-08-21T10:30:00Z"), observation)
		if err != nil {
			t.Fatal(err)
		}
		if connections.Load() != 2 || !reflect.DeepEqual(attempts, []int{0}) || !reflect.DeepEqual(batches, []f1engine.Batch{want}) {
			t.Fatalf("connections = %d, attempts = %v, batches = %#v", connections.Load(), attempts, batches)
		}
		var messages []string
		for _, entry := range observed.All() {
			messages = append(messages, entry.Message)
		}
		if !reflect.DeepEqual(messages, []string{
			outageMessage,
			errSourceStopped.Error(),
		}) {
			t.Fatalf("receiver logs = %q", messages)
		}
	})
}

func TestReceiverReconnectsAndConsumesFeed(t *testing.T) {
	var connections atomic.Int32
	retryAttempts := make(chan int, 8)
	server := newConnectionTestServer(t, func(connection *websocket.Conn) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		_, _, _ = connection.Read(ctx)
		_ = connection.Write(ctx, websocket.MessageText, []byte("{}\x1e"))
		_, _, _ = connection.Read(ctx)

		if connections.Add(1) <= 2 {
			_ = connection.Close(websocket.StatusGoingAway, "test reconnect")
			return
		}
		_ = connection.Write(ctx, websocket.MessageText, []byte(
			`{"type":1,"target":"feed","arguments":["SessionStatus",`,
		))
		_ = connection.Write(ctx, websocket.MessageText, []byte(
			`{"Status":"Started"},"2026-08-21T10:30:00.034Z"]}`+"\x1e",
		))
		_, _, _ = connection.Read(ctx)
	})

	receiver := newLiveTimingReceiver(connectionTestConfig(t, server.URL), receivertest.NewNopSettings(Type))
	observationTime := time.Date(2026, 8, 21, 10, 30, 1, 0, time.FixedZone("test", 2*60*60))
	receiver.now = func() time.Time { return observationTime }
	receiver.retryDelay = func(attempt int) time.Duration {
		retryAttempts <- attempt
		return 0
	}
	batches := make(chan f1engine.Batch, 1)
	receiver.consume = func(_ context.Context, batch f1engine.Batch) error {
		batches <- batch
		return nil
	}

	if err := receiver.Start(context.Background(), nil); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = receiver.Shutdown(ctx)
	})

	select {
	case batch := <-batches:
		if batch.Source != f1engine.Feed {
			t.Errorf("batch source = %d, want feed", batch.Source)
		}
		if batch.ObservationTime != observationTime {
			t.Errorf("batch observation time = %s, want exact input %s", batch.ObservationTime, observationTime)
		}
		if len(batch.Updates) != 1 {
			t.Fatalf("batch update count = %d, want 1", len(batch.Updates))
		}
		update := batch.Updates[0]
		if update.Topic != "SessionStatus" {
			t.Errorf("update topic = %q", update.Topic)
		}
		if string(update.Payload) != `{"Status":"Started"}` {
			t.Errorf("update payload = %s", update.Payload)
		}
		if got := update.Timestamp.Format(time.RFC3339Nano); got != "2026-08-21T10:30:00.034Z" {
			t.Errorf("update timestamp = %q", got)
		}
		if update.Source != f1engine.Feed {
			t.Errorf("update source = %d, want feed", update.Source)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for feed update after reconnect")
	}
	if got := connections.Load(); got != 3 {
		t.Errorf("connection count = %d, want 3", got)
	}
	for _, want := range []int{0, 1} {
		select {
		case got := <-retryAttempts:
			if got != want {
				t.Errorf("retry attempt = %d, want %d", got, want)
			}
		default:
			t.Fatalf("missing retry attempt %d", want)
		}
	}
}

func TestReceiverConsumesEmptySubscriptionSnapshot(t *testing.T) {
	var connections atomic.Int32
	retryAttempts := make(chan int, 8)
	server := newConnectionTestServer(t, func(connection *websocket.Conn) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		_, _, _ = connection.Read(ctx)
		_ = connection.Write(ctx, websocket.MessageText, []byte("{}\x1e"))
		_, _, _ = connection.Read(ctx)
		connectionNumber := connections.Add(1)
		if connectionNumber <= 2 {
			_ = connection.Write(ctx, websocket.MessageText, []byte(`{"type":6}`+"\x1e"))
			_ = connection.Close(websocket.StatusGoingAway, "test reconnect")
			return
		}
		if connectionNumber > 3 {
			_, _, _ = connection.Read(ctx)
			return
		}
		_ = connection.Write(ctx, websocket.MessageText, []byte(
			`{"type":3,"invocationId":"0","result":null}`+"\x1e",
		))
		_ = connection.Close(websocket.StatusGoingAway, "test reconnect")
	})

	receiver := newLiveTimingReceiver(connectionTestConfig(t, server.URL), receivertest.NewNopSettings(Type))
	observationTime := time.Date(2026, 8, 21, 10, 30, 1, 0, time.UTC)
	var observationCalls atomic.Int32
	receiver.now = func() time.Time {
		observationCalls.Add(1)
		return observationTime
	}
	receiver.retryDelay = func(attempt int) time.Duration {
		retryAttempts <- attempt
		return 0
	}
	batches := make(chan f1engine.Batch, 1)
	receiver.consume = func(_ context.Context, batch f1engine.Batch) error {
		batches <- batch
		return nil
	}
	wantRequestedTopics, err := f1engine.NormalizeLiveTimingTopics(subscriptionTopics())
	if err != nil {
		t.Fatalf("normalizeLiveTimingTopics() error = %v", err)
	}

	if err := receiver.Start(context.Background(), nil); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = receiver.Shutdown(ctx)
	})

	select {
	case batch := <-batches:
		if batch.Source != f1engine.Snapshot {
			t.Errorf("batch source = %d, want snapshot", batch.Source)
		}
		if !reflect.DeepEqual(batch.RequestedTopics, wantRequestedTopics) {
			t.Errorf("requested topics = %q, want %q", batch.RequestedTopics, wantRequestedTopics)
		}
		if len(batch.PresentTopics) != 0 || len(batch.Updates) != 0 {
			t.Errorf("empty snapshot present topics = %q, updates = %#v", batch.PresentTopics, batch.Updates)
		}
		if !batch.ObservationTime.Equal(observationTime) {
			t.Errorf("batch observation time = %s, want %s", batch.ObservationTime, observationTime)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for empty subscription snapshot")
	}
	if got := observationCalls.Load(); got != 1 {
		t.Errorf("observation clock calls = %d, want 1", got)
	}

	for _, want := range []int{0, 1, 0} {
		select {
		case got := <-retryAttempts:
			if got != want {
				t.Errorf("retry attempt = %d, want %d", got, want)
			}
		case <-time.After(time.Second):
			t.Fatalf("timed out waiting for retry attempt %d", want)
		}
	}
}

func TestReceiverContinuesAfterConsumeFailure(t *testing.T) {
	var connections atomic.Int32
	var retries atomic.Int32
	server := newConnectionTestServer(t, func(connection *websocket.Conn) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		_, _, _ = connection.Read(ctx)
		_ = connection.Write(ctx, websocket.MessageText, []byte("{}\x1e"))
		_, _, _ = connection.Read(ctx)
		connections.Add(1)
		_ = connection.Write(ctx, websocket.MessageText, []byte(
			`{"type":1,"target":"feed","arguments":["SessionStatus",{"Status":"Started"},"2026-08-21T10:30:00Z"]}`+"\x1e"+
				`{"type":1,"target":"feed","arguments":["SessionStatus",{"Status":"Finished"},"2026-08-21T10:31:00Z"]}`+"\x1e",
		))
		_, _, _ = connection.Read(ctx)
	})

	core, observedLogs := observer.New(zap.WarnLevel)
	settings := receivertest.NewNopSettings(Type)
	settings.Logger = zap.New(core)
	receiver := newLiveTimingReceiver(connectionTestConfig(t, server.URL), settings)
	receiver.retryDelay = func(int) time.Duration {
		retries.Add(1)
		return 0
	}
	consumed := make(chan string, 2)
	var consumeCalls atomic.Int32
	receiver.consume = func(_ context.Context, batch f1engine.Batch) error {
		consumed <- batch.Updates[0].Topic
		if consumeCalls.Add(1) == 1 {
			return errors.New("sensitive downstream failure")
		}
		return nil
	}

	if err := receiver.Start(context.Background(), nil); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = receiver.Shutdown(ctx)
	})

	for range 2 {
		select {
		case topic := <-consumed:
			if topic != "SessionStatus" {
				t.Errorf("consumed topic = %q, want SessionStatus", topic)
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for batch consumption")
		}
	}
	if got := connections.Load(); got != 1 {
		t.Errorf("connection count = %d, want 1", got)
	}
	if got := retries.Load(); got != 0 {
		t.Errorf("retry count = %d, want 0", got)
	}
	logs := observedLogs.All()
	if len(logs) != 1 || logs[0].Message != "F1 live timing batch consumer failed; input observation does not imply export" {
		t.Fatalf("consumer failure logs = %#v", logs)
	}
	if strings.Contains(logs[0].Message, "sensitive downstream failure") {
		t.Errorf("consumer failure log exposed downstream error: %q", logs[0].Message)
	}
}

func TestReceiverStopsWhenServerDisallowsReconnect(t *testing.T) {
	var connections atomic.Int32
	var retries atomic.Int32
	server := newConnectionTestServer(t, func(connection *websocket.Conn) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()

		_, _, _ = connection.Read(ctx)
		_ = connection.Write(ctx, websocket.MessageText, []byte("{}\x1e"))
		_, _, _ = connection.Read(ctx)
		connections.Add(1)
		_ = connection.Write(ctx, websocket.MessageText, []byte("{\"type\":7}\x1e"))
	})

	receiver := newLiveTimingReceiver(connectionTestConfig(t, server.URL), receivertest.NewNopSettings(Type))
	receiver.retryDelay = func(int) time.Duration {
		retries.Add(1)
		return 0
	}
	if err := receiver.Start(context.Background(), nil); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	done := receiver.done
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = receiver.Shutdown(ctx)
	})

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for receiver to stop")
	}
	if got := connections.Load(); got != 1 {
		t.Errorf("connection count = %d, want 1", got)
	}
	if got := retries.Load(); got != 0 {
		t.Errorf("retry count = %d, want 0", got)
	}
}

func TestReceiverReportsPermanentInvalidServerData(t *testing.T) {
	validCompressed := compressedJSONPayload(t, []byte(`{"Entries":[]}`))
	invalidCompressed := compressedJSONPayload(t, []byte(`{`))
	tests := []struct {
		name      string
		message   string
		sensitive []string
	}{
		{
			name:      "invalid normalized update",
			message:   `{"type":1,"target":"feed","arguments":["sensitive-topic",{"secret":"sensitive-payload"},"not-a-timestamp"]}`,
			sensitive: []string{"sensitive-topic", "sensitive-payload", "not-a-timestamp"},
		},
		{
			name:      "invalid subscription snapshot",
			message:   `{"type":3,"invocationId":"0","result":"sensitive-snapshot"}`,
			sensitive: []string{"sensitive-snapshot"},
		},
		{
			name:      "scalar-invalid routing control",
			message:   `{"type":1,"target":"feed","arguments":["sensitive-\uD800",{},"2026-08-21T10:30:00Z"]}`,
			sensitive: []string{"sensitive-", `\uD800`, "�"},
		},
		{
			name:      "scalar-invalid control key",
			message:   `{"type":6,"sensitive-\uD800":true}`,
			sensitive: []string{"sensitive-", `\uD800`, "�"},
		},
		{
			name: "snapshot with valid and invalid compressed siblings",
			message: `{"type":3,"invocationId":"0","result":{"CarData.z":` + string(validCompressed) +
				`,"Position.z":` + string(invalidCompressed) + `}}` + "\x1e" + incrementalFeedC,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var connections atomic.Int32
			var retries atomic.Int32
			server := newConnectionTestServer(t, func(connection *websocket.Conn) {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()

				_, _, _ = connection.Read(ctx)
				_ = connection.Write(ctx, websocket.MessageText, []byte("{}\x1e"))
				_, _, _ = connection.Read(ctx)
				connections.Add(1)
				_ = connection.Write(ctx, websocket.MessageText, []byte(test.message+"\x1e"))
			})

			core, observedLogs := observer.New(zap.ErrorLevel)
			settings := receivertest.NewNopSettings(Type)
			settings.Logger = zap.New(core)
			receiver := newLiveTimingReceiver(connectionTestConfig(t, server.URL), settings)
			var consumed []f1engine.Batch
			receiver.consume = func(_ context.Context, batch f1engine.Batch) error {
				consumed = append(consumed, batch)
				return nil
			}
			receiver.retryDelay = func(int) time.Duration {
				retries.Add(1)
				return 0
			}
			host := &statusHost{events: make(chan *componentstatus.Event, 4)}
			if err := receiver.Start(context.Background(), host); err != nil {
				t.Fatalf("Start() error = %v", err)
			}
			requireAwaitingInput(t, host)
			done := receiver.done
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				_ = receiver.Shutdown(ctx)
			})

			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for receiver to stop")
			}
			if consumed != nil {
				t.Errorf("invalid batch reached normalized consumer: %#v", consumed)
			}
			if s := receiver.operational.state.Load(); s.updates != 0 || !s.lastUpdate.IsZero() || s.subscription || s.recoveries != 0 {
				t.Errorf("invalid whole batch manufactured operational input: %+v", s)
			}
			if got := connections.Load(); got != 1 {
				t.Errorf("connection count = %d, want 1", got)
			}
			if got := retries.Load(); got != 0 {
				t.Errorf("retry count = %d, want 0", got)
			}

			select {
			case event := <-host.events:
				if event.Status() != componentstatus.StatusPermanentError {
					t.Errorf("reported status = %s, want permanent error", event.Status())
				}
				if !errors.Is(event.Err(), errPermanentLiveTimingFailure) {
					t.Errorf("reported error = %v, want permanent live timing failure", event.Err())
				}
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for permanent status")
			}

			logs := observedLogs.All()
			if len(logs) != 1 {
				t.Fatalf("error log count = %d, want 1", len(logs))
			}
			message := logs[0].Message
			if message != errPermanentLiveTimingFailure.Error() {
				t.Errorf("error log = %q, want sanitized permanent failure", message)
			}
			if len(message) > 128 {
				t.Errorf("error log is not bounded and sanitized: %q", message)
			}
			for _, sensitive := range test.sensitive {
				if strings.Contains(message, sensitive) {
					t.Errorf("error log contains sensitive server data %q: %q", sensitive, message)
				}
			}
		})
	}
}

func TestReceiverStopsOnInvalidReconnectSetup(t *testing.T) {
	tests := []struct {
		name               string
		failure            string
		wantNegotiations   int32
		wantWebConnections int32
	}{
		{name: "missing preflight cookie", failure: "preflight", wantNegotiations: 1, wantWebConnections: 1},
		{name: "malformed negotiation", failure: "negotiation", wantNegotiations: 2, wantWebConnections: 1},
		{name: "missing upgrade affinity", failure: "affinity", wantNegotiations: 2, wantWebConnections: 1},
		{name: "malformed WebSocket upgrade", failure: "upgrade", wantNegotiations: 2, wantWebConnections: 2},
		{name: "malformed handshake", failure: "handshake", wantNegotiations: 2, wantWebConnections: 2},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var preflights atomic.Int32
			var negotiations atomic.Int32
			var webConnections atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				switch request.Method {
				case http.MethodOptions:
					attempt := preflights.Add(1)
					if attempt > 1 && test.failure == "preflight" {
						writer.WriteHeader(http.StatusNoContent)
						return
					}
					http.SetCookie(writer, &http.Cookie{Name: affinityCookieName, Value: "affinity-token"})
					writer.WriteHeader(http.StatusMethodNotAllowed)
				case http.MethodPost:
					attempt := negotiations.Add(1)
					if attempt > 1 && test.failure == "negotiation" {
						_, _ = writer.Write([]byte(`{`))
						return
					}
					if attempt > 1 && test.failure == "affinity" {
						http.SetCookie(writer, &http.Cookie{Name: affinityCookieName, MaxAge: -1})
						http.SetCookie(writer, &http.Cookie{Name: "AWSALB", Value: "unrelated-cookie"})
					}
					_, _ = writer.Write([]byte(`{
						"connectionId":"public-id",
						"connectionToken":"connection-token",
						"negotiateVersion":1,
						"availableTransports":[{"transport":"WebSockets","transferFormats":["Text"]}]
					}`))
				case http.MethodGet:
					attempt := webConnections.Add(1)
					if attempt > 1 && test.failure == "upgrade" {
						connection, buffered, err := writer.(http.Hijacker).Hijack()
						if err != nil {
							t.Errorf("Hijack() error = %v", err)
							return
						}
						_, _ = buffered.WriteString("HTTP/1.1 101 Switching Protocols\r\n" +
							"Connection: Upgrade\r\n" +
							"Upgrade: websocket\r\n" +
							"Sec-WebSocket-Accept: invalid\r\n\r\n")
						_ = buffered.Flush()
						_ = connection.Close()
						return
					}
					connection, err := websocket.Accept(writer, request, nil)
					if err != nil {
						t.Errorf("Accept() error = %v", err)
						return
					}
					defer connection.CloseNow()
					ctx, cancel := context.WithTimeout(context.Background(), time.Second)
					defer cancel()
					_, _, _ = connection.Read(ctx)
					if attempt > 1 && test.failure == "handshake" {
						_ = connection.Write(ctx, websocket.MessageText, []byte("{\x1e"))
						return
					}
					_ = connection.Write(ctx, websocket.MessageText, []byte("{}\x1e"))
					_, _, _ = connection.Read(ctx)
					_ = connection.Close(websocket.StatusGoingAway, "force reconnect")
				default:
					writer.WriteHeader(http.StatusMethodNotAllowed)
				}
			}))
			t.Cleanup(server.Close)

			var retries atomic.Int32
			receiver := newLiveTimingReceiver(connectionTestConfig(t, server.URL), receivertest.NewNopSettings(Type))
			receiver.retryDelay = func(int) time.Duration {
				retries.Add(1)
				return 0
			}
			host := &statusHost{events: make(chan *componentstatus.Event, 4)}
			if err := receiver.Start(context.Background(), host); err != nil {
				t.Fatalf("Start() error = %v", err)
			}
			requireAwaitingInput(t, host)
			done := receiver.done
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				_ = receiver.Shutdown(ctx)
			})

			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for receiver to stop")
			}
			if got := negotiations.Load(); got != test.wantNegotiations {
				t.Errorf("negotiation count = %d, want %d", got, test.wantNegotiations)
			}
			if got := preflights.Load(); got != 2 {
				t.Errorf("preflight count = %d, want 2", got)
			}
			if got := webConnections.Load(); got != test.wantWebConnections {
				t.Errorf("WebSocket connection count = %d, want %d", got, test.wantWebConnections)
			}
			if got := retries.Load(); got != 1 {
				t.Errorf("retry-delay count = %d, want 1", got)
			}
			select {
			case event := <-host.events:
				if event.Status() != componentstatus.StatusRecoverableError {
					t.Fatalf("first status = %v", event.Status())
				}
				event = <-host.events
				if event.Status() != componentstatus.StatusPermanentError ||
					!errors.Is(event.Err(), errPermanentLiveTimingFailure) {
					t.Errorf("reported event = %s, %v, want permanent live timing failure", event.Status(), event.Err())
				}
			case <-time.After(time.Second):
				t.Fatal("timed out waiting for permanent status")
			}
		})
	}
}

func TestReceiverSanitizesHandshakeCloseOutcomes(t *testing.T) {
	for _, startup := range []bool{true, false} {
		for _, status := range []websocket.StatusCode{websocket.StatusServiceRestart, websocket.StatusProtocolError} {
			name := "reconnect/"
			if startup {
				name = "startup/"
			}
			t.Run(name+status.String(), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				var connections atomic.Int32
				server := newConnectionTestServer(t, func(connection *websocket.Conn) {
					attempt := connections.Add(1)
					if _, _, err := connection.Read(ctx); err != nil {
						t.Errorf("read handshake request: %v", err)
						return
					}
					if !startup && attempt == 1 {
						_ = connection.Write(ctx, websocket.MessageText, []byte("{}\x1e"))
						_, _, _ = connection.Read(ctx)
						_ = connection.Close(websocket.StatusGoingAway, "force reconnect")
						return
					}
					_ = connection.Close(status, "synthetic-confidential-close-reason")
				})
				core, logs := observer.New(zap.WarnLevel)
				settings := receivertest.NewNopSettings(Type)
				settings.Logger = zap.New(core)
				r := newLiveTimingReceiver(connectionTestConfig(t, server.URL), settings)
				host := &statusHost{events: make(chan *componentstatus.Event, 2)}
				permanent := status == websocket.StatusProtocolError
				if startup {
					err := r.Start(ctx, host)
					want := "connect to F1 live timing: read SignalR handshake failed"
					if permanent {
						want = "connect to F1 live timing: invalid F1 live timing data: SignalR handshake WebSocket data is invalid"
					}
					if err == nil || err.Error() != want || errors.Is(err, f1engine.ErrInvalidLiveTimingData) != permanent {
						t.Errorf("Start() = %v, want %q (permanent=%t)", err, want, permanent)
					}
					if r.cancel != nil || r.done != nil || connections.Load() != 1 || logs.Len() != 0 || len(host.events) != 0 {
						t.Error("failed startup created lifecycle state, retried, logged, or reported status")
					}
					return
				}
				connection, err := r.connect(ctx)
				if err != nil {
					t.Fatal(err)
				}
				var attempts []int
				r.retryDelay = func(attempt int) time.Duration {
					attempts = append(attempts, attempt)
					if attempt == 1 {
						cancel()
						return time.Hour
					}
					return 0
				}
				done := make(chan struct{})
				r.operational, err = newOperationalReporter(t.Context(), settings)
				if err != nil {
					t.Fatal(err)
				}
				r.operational.start(host)
				requireAwaitingInput(t, host)
				defer r.operational.stop(t.Context())
				r.run(ctx, connection, done)
				wantAttempts := []int{0, 1}
				wantMessages := []string{outageMessage}
				if event := <-host.events; event.Status() != componentstatus.StatusRecoverableError {
					t.Fatalf("first status = %v", event.Status())
				}
				if permanent {
					wantAttempts = []int{0}
					wantMessages = append(wantMessages, errPermanentLiveTimingFailure.Error())
					select {
					case event := <-host.events:
						if event.Status() != componentstatus.StatusPermanentError || event.Err() != errPermanentLiveTimingFailure {
							t.Errorf("permanent status = %v, error = %v", event.Status(), event.Err())
						}
					default:
						t.Error("missing permanent failure status")
					}
				}
				var messages []string
				for _, entry := range logs.All() {
					messages = append(messages, entry.Message)
					if strings.Contains(entry.Message+fmt.Sprint(entry.ContextMap()), "synthetic-confidential") {
						t.Error("confidential error exposed")
					}
				}
				if !reflect.DeepEqual(messages, wantMessages) {
					t.Errorf("logs = %#v, want %#v", messages, wantMessages)
				}
				if connections.Load() != 2 || !reflect.DeepEqual(attempts, wantAttempts) || len(host.events) != 0 {
					t.Errorf("connections=%d, retries=%v, remaining statuses=%d", connections.Load(), attempts, len(host.events))
				}
				select {
				case <-done:
				default:
					t.Error("run did not close done")
				}
			})
		}
	}
}

func TestReconnectDelay(t *testing.T) {
	tests := []struct {
		attempt int
		want    time.Duration
	}{
		{attempt: -1, want: time.Second},
		{attempt: 0, want: time.Second},
		{attempt: 1, want: 2 * time.Second},
		{attempt: 4, want: 16 * time.Second},
		{attempt: 5, want: 30 * time.Second},
		{attempt: 100, want: 30 * time.Second},
	}

	for _, test := range tests {
		if got := reconnectDelay(test.attempt); got != test.want {
			t.Errorf("reconnectDelay(%d) = %s, want %s", test.attempt, got, test.want)
		}
	}
}

type statusHost struct {
	events chan *componentstatus.Event
}

func requireAwaitingInput(t *testing.T, host *statusHost) {
	t.Helper()
	select {
	case event := <-host.events:
		if event.Status() != componentstatus.StatusRecoverableError || event.Err() != errAwaitingInput {
			t.Fatalf("initial input status = %v, %v", event.Status(), event.Err())
		}
	default:
		t.Fatal("missing initial not-receiving status")
	}
}

func (h *statusHost) GetExtensions() map[component.ID]component.Component {
	return nil
}

func (h *statusHost) Report(event *componentstatus.Event) {
	h.events <- event
}

func TestReceiverOwnsSessionInfoStateAcrossReconnect(t *testing.T) {
	var connections atomic.Int32
	server := newConnectionTestServer(t, func(connection *websocket.Conn) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		_, _, _ = connection.Read(ctx)
		_ = connection.Write(ctx, websocket.MessageText, []byte("{}\x1e"))
		_, _, _ = connection.Read(ctx)

		switch connections.Add(1) {
		case 1:
			_ = connection.Write(ctx, websocket.MessageText, []byte(
				sessionInfoRuntimeFeed(identityGateDescriptorA, "2022-01-01T00:00:02Z"),
			))
			_ = connection.Close(websocket.StatusGoingAway, "test reconnect")
		case 2:
			_ = connection.Write(ctx, websocket.MessageText, []byte(
				sessionInfoRuntimeFeed(identityGateDescriptorB, "2022-01-01T00:00:01Z")+incrementalClose,
			))
		default:
			t.Errorf("unexpected connection %d", connections.Load())
		}
	})

	settings := receivertest.NewNopSettings(Type)
	receiver := newLiveTimingReceiver(connectionTestConfig(t, server.URL), settings)
	receiver.now = func() time.Time { return identityGateTestState(t).Origin }
	receiver.retryDelay = func(int) time.Duration { return 0 }
	states := make(chan f1engine.State, 2)
	var consumeCalls atomic.Int32
	receiver.consume = func(context.Context, f1engine.Batch) error {
		states <- receiver.state
		if consumeCalls.Add(1) == 1 {
			return errors.New("synthetic downstream failure")
		}
		return nil
	}

	if err := receiver.Start(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = receiver.Shutdown(ctx)
	})
	select {
	case <-receiver.done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for receiver completion")
	}

	wantA := identityGateTestState(t)
	wantBReduction, err := f1engine.ReduceBatch(
		wantA,
		normalizeIdentityGateSessionInfoFeed(t, identityGateDescriptorB, "2022-01-01T00:00:01Z"),
	)
	if err != nil {
		t.Fatal(err)
	}
	gotStates := make([]f1engine.State, 0, 2)
	for range 2 {
		select {
		case state := <-states:
			gotStates = append(gotStates, state)
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for post-reduction state")
		}
	}
	if wantStates := []f1engine.State{wantA, wantBReduction.State}; !reflect.DeepEqual(gotStates, wantStates) {
		t.Fatalf("runtime states = %#v, want %#v", gotStates, wantStates)
	}
	if !reflect.DeepEqual(receiver.state, wantBReduction.State) {
		t.Fatalf("receiver state = %#v, want %#v", receiver.state, wantBReduction.State)
	}
	if connections.Load() != 2 {
		t.Fatalf("connections = %d, want 2", connections.Load())
	}
	if got := receiver.operational.state.Load(); got.consumerFailures != 1 || got.updates != 2 {
		t.Fatalf("operational state = %+v", got)
	}
}

func TestReceiverContainsReductionFailure(t *testing.T) {
	var connections atomic.Int32
	releaseClose := make(chan struct{})
	server := newConnectionTestServer(t, func(connection *websocket.Conn) {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		_, _, _ = connection.Read(ctx)
		_ = connection.Write(ctx, websocket.MessageText, []byte("{}\x1e"))
		_, _, _ = connection.Read(ctx)
		connections.Add(1)
		_ = connection.Write(ctx, websocket.MessageText, []byte(
			sessionInfoRuntimeFeed(identityGateDescriptorA, "2022-01-01T00:00:00Z")+
				incrementalFeedA+incrementalFeedC,
		))
		<-releaseClose
		_ = connection.Write(ctx, websocket.MessageText, []byte(incrementalClose))
	})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseClose) }) }
	t.Cleanup(release)

	core, observedLogs := observer.New(zap.WarnLevel)
	settings := receivertest.NewNopSettings(Type)
	settings.Logger = zap.New(core)
	host := &statusHost{events: make(chan *componentstatus.Event, 8)}
	receiver := newLiveTimingReceiver(connectionTestConfig(t, server.URL), settings)
	receiver.now = func() time.Time { return identityGateTestState(t).Origin }
	baseReduce := receiver.reduce
	var reduceCalls atomic.Int32
	var accountedUpdates []int64
	receiver.reduce = func(state f1engine.State, batch f1engine.Batch) (f1engine.Reduction, error) {
		accountedUpdates = append(accountedUpdates, receiver.operational.state.Load().updates)
		if reduceCalls.Add(1) == 2 {
			return f1engine.Reduction{}, errors.New("sensitive synthetic reduction failure")
		}
		return baseReduce(state, batch)
	}
	var retries atomic.Int32
	receiver.retryDelay = func(int) time.Duration {
		retries.Add(1)
		return 0
	}
	type consumedBatch struct {
		topic   string
		payload string
	}
	consumed := make(chan consumedBatch, 2)
	receiver.consume = func(_ context.Context, batch f1engine.Batch) error {
		consumed <- consumedBatch{topic: batch.Updates[0].Topic, payload: string(batch.Updates[0].Payload)}
		return nil
	}

	if err := receiver.Start(context.Background(), host); err != nil {
		t.Fatal(err)
	}
	requireAwaitingInput(t, host)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = receiver.Shutdown(ctx)
	})

	for _, want := range []consumedBatch{
		{topic: "SessionInfo", payload: identityGateDescriptorA},
		{topic: "SessionStatus", payload: `{"Status":"Finished"}`},
	} {
		select {
		case got := <-consumed:
			if got != want {
				t.Fatalf("consumed batch = %#v, want %#v", got, want)
			}
		case <-receiver.done:
			t.Fatalf("receiver stopped before consuming batch %#v", want)
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for successful batch %#v", want)
		}
	}
	if want := []int64{1, 2, 3}; !reflect.DeepEqual(accountedUpdates, want) {
		t.Fatalf("updates at reducer entry = %v, want %v", accountedUpdates, want)
	}
	if reduceCalls.Load() != 3 || connections.Load() != 1 || retries.Load() != 0 {
		t.Fatalf("reduce calls = %d, connections = %d, retries = %d", reduceCalls.Load(), connections.Load(), retries.Load())
	}
	wantState := identityGateTestState(t)
	wantState.Status.Status = "Finished"
	if !reflect.DeepEqual(receiver.state, wantState) {
		t.Fatalf("failed reduction did not preserve receiver state: %#v", receiver.state)
	}
	gotOperational := *receiver.operational.state.Load()
	wantOperational := operationalState{
		started: gotOperational.started, lastUpdate: gotOperational.lastUpdate,
		connection: true, connectionData: true, updates: 3, consumerFailures: 1,
	}
	if gotOperational.started.IsZero() || gotOperational.lastUpdate.IsZero() || gotOperational != wantOperational {
		t.Fatalf("operational state before source close = %+v, want %+v", gotOperational, wantOperational)
	}
	if len(host.events) != 0 {
		t.Fatalf("reduction failure emitted status events: %#v", host.events)
	}
	consumerLogs := observedLogs.All()
	if len(consumerLogs) != 1 || consumerLogs[0].Level != zap.WarnLevel ||
		consumerLogs[0].Message != "F1 live timing batch consumer failed; input observation does not imply export" {
		t.Fatalf("reduction failure logs = %#v", observedLogs.All())
	}
	if len(consumerLogs[0].Context) != 0 {
		t.Fatalf("reduction failure log fields = %#v, want none", consumerLogs[0].ContextMap())
	}

	release()
	select {
	case <-receiver.done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for receiver completion")
	}
	if connections.Load() != 1 || retries.Load() != 0 {
		t.Fatalf("connections = %d, retries = %d after source close", connections.Load(), retries.Load())
	}
}

func TestLiveTimingReceiverStateIsInstanceOwned(t *testing.T) {
	first := newLiveTimingReceiver(nil, receivertest.NewNopSettings(Type))
	second := newLiveTimingReceiver(nil, receivertest.NewNopSettings(Type))
	r, err := first.reduce(first.state,
		normalizeIdentityGateSessionInfoFeed(t, identityGateDescriptorA, "2022-01-01T00:00:00Z"),
	)
	if err != nil {
		t.Fatal(err)
	}
	first.state = r.State
	if !reflect.DeepEqual(first.state, identityGateTestState(t)) {
		t.Fatalf("first receiver state = %#v", first.state)
	}
	if !reflect.DeepEqual(second.state, f1engine.State{}) {
		t.Fatalf("new receiver inherited state = %#v", second.state)
	}
}

func sessionInfoRuntimeFeed(payload, timestamp string) string {
	return `{"type":1,"target":"feed","arguments":["SessionInfo",` + payload + `,"` + timestamp + `"]}` + "\x1e"
}

func TestProtocolFailureFlushesAcceptedDataOnShutdown(t *testing.T) {
	first := strings.SplitN(projectionSession(t), "\x1e", 3)
	wire := strings.Join(first[:2], "\x1e") + "\x1e" + `{"type":1,"target":"feed","arguments":["PitStop",{"RacingNumber":"1","Lap":"2","PitStopTime":"2.3"},"1970-01-01T00:00:04Z"]}` + "\x1e{\x1e"
	server := newConnectionTestServer(t, func(socket *websocket.Conn) {
		_, _, _ = socket.Read(t.Context())
		_ = socket.Write(t.Context(), websocket.MessageText, []byte("{}\x1e"))
		_, _, _ = socket.Read(t.Context())
		_ = socket.Write(t.Context(), websocket.MessageText, []byte(wire))
	})
	r := newLiveTimingReceiver(connectionTestConfig(t, server.URL), receivertest.NewNopSettings(Type))
	ts, ms := &consumertest.TracesSink{}, &consumertest.MetricsSink{}
	r.registerTraces(ts)
	r.registerMetrics(ms)
	if err := r.Start(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := waitForCompletion(ctx, r.done); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := r.Shutdown(ctx); err != nil {
			t.Fatal(err)
		}
		if ts.SpanCount() != 1 || ms.DataPointCount() != 1 {
			t.Fatalf("shutdown exported %d spans, %d points", ts.SpanCount(), ms.DataPointCount())
		}
	}
	m := ms.AllMetrics()[0].ResourceMetrics().At(0).ScopeMetrics().At(0).Metrics().At(0)
	p := m.Histogram().DataPoints().At(0)
	if m.Name() != "f1.pit.stop_duration" || p.Sum() != 2.3 || p.StartTimestamp() != 1e9 || p.Timestamp() != 4e9 {
		t.Fatal(m.Name(), p.Sum(), p.StartTimestamp(), p.Timestamp())
	}

	// A blocked failing consumer during terminal flush must honor Shutdown deadlines
	// and record its failure before the final input summary.
	rBlocked := newLiveTimingReceiver(connectionTestConfig(t, server.URL), receivertest.NewNopSettings(Type))
	entered, release := make(chan struct{}), make(chan struct{})
	blockedTraces, err := consumer.NewTraces(func(delivery context.Context, _ ptrace.Traces) error {
		if delivery.Err() != nil {
			t.Errorf("terminal delivery context canceled: %v", delivery.Err())
		}
		close(entered)
		<-release
		return errors.New("synthetic terminal flush failure")
	})
	if err != nil {
		t.Fatal(err)
	}
	rBlocked.registerTraces(blockedTraces)
	if err := rBlocked.Start(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("terminal flush did not reach consumer")
	}
	shortCtx, shortCancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer shortCancel()
	if err := rBlocked.Shutdown(shortCtx); !errors.Is(err, context.DeadlineExceeded) || rBlocked.operational.state.Load().summarized {
		t.Fatalf("blocked terminal flush = %v, state = %+v", err, rBlocked.operational.state.Load())
	}
	close(release)
	if err := rBlocked.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if s := rBlocked.operational.state.Load(); !s.summarized || s.consumerFailures != 1 {
		t.Fatalf("terminal summary state = %+v", s)
	}
}

func TestTransportLossCancelsTimerDelivery(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	blocked, reconnected := make(chan struct{}), make(chan struct{})
	var connections atomic.Int32
	server := newConnectionTestServer(t, func(c *websocket.Conn) {
		n := connections.Add(1)
		_, _, _ = c.Read(ctx)
		_ = c.Write(ctx, websocket.MessageText, []byte("{}\x1e"))
		_, _, _ = c.Read(ctx)
		if n == 1 {
			select {
			case <-blocked:
			case <-ctx.Done():
			}
			return
		}
		close(reconnected)
		_, _, _ = c.Read(ctx)
	})
	r := newLiveTimingReceiver(connectionTestConfig(t, server.URL), receivertest.NewNopSettings(Type))
	r.retryDelay = func(int) time.Duration { return 0 }
	ticks := make(chan time.Time, 1)
	r.newRacingTicker = func() (<-chan time.Time, func()) { return ticks, func() {} }
	r.state = runtimeRoster(t)
	r.state = runtimeFeed(t, r.state, 2, "TimingData", `{"Lines":{"1":{"Position":"1"}}}`)
	r.now = func() time.Time { return fieldTime(100) }
	r.state.Origin = fieldTime(1)
	m, err := consumer.NewMetrics(func(cb context.Context, _ pmetric.Metrics) error { close(blocked); <-cb.Done(); return cb.Err() })
	if err != nil {
		t.Fatal(err)
	}
	r.registerMetrics(m)
	if err := r.Start(ctx, nil); err != nil {
		t.Fatal(err)
	}
	defer r.Shutdown(context.Background())
	ticks <- fieldTime(100)
	select {
	case <-reconnected:
	case <-ctx.Done():
		t.Fatal("timer consumer prevented reconnect")
	}
}

func TestRacingDiagnosticsUseStaticMessagesOnce(t *testing.T) {
	core, entries := observer.New(zap.WarnLevel)
	settings := receivertest.NewNopSettings(Type)
	r := newLiveTimingReceiver(nil, settings)
	r.operational = &operationalReporter{logger: zap.New(core)}
	for range 3 {
		r.reportDiagnostics(f1engine.RacingDiagnostics{true, true, true})
	}
	want := []string{"F1 span ID collision; affected span subtree suppressed", "F1 late metric observation excluded after window finalization", "F1 session record bound reached; excess records suppressed"}
	if entries.Len() != len(want) {
		t.Fatal(entries.All())
	}
	for i, entry := range entries.All() {
		if entry.Message != want[i] || len(entry.Context) != 0 || entry.Level != zap.WarnLevel {
			t.Fatal(entry)
		}
	}
}

func TestGraceExpiresDuringReconnect(t *testing.T) {
	for _, setup := range []bool{false, true} {
		t.Run(fmt.Sprintf("during_setup=%t", setup), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			ready, connecting := make(chan struct{}), make(chan struct{})
			var calls atomic.Int32
			server := newConnectionTestServer(t, func(c *websocket.Conn) {
				_, _, _ = c.Read(ctx)
				if calls.Add(1) == 2 {
					close(connecting)
					_, _, _ = c.Read(ctx)
					return
				}
				_ = c.Write(ctx, websocket.MessageText, []byte("{}\x1e"))
				_, _, _ = c.Read(ctx)
			})
			r := newLiveTimingReceiver(connectionTestConfig(t, server.URL), receivertest.NewNopSettings(Type))
			r.retryDelay = func(int) time.Duration {
				if setup {
					return 0
				}
				return time.Hour
			}
			r.state = runtimeRoster(t)
			r.state = runtimeFeed(t, r.state, 1, "SessionData", `{"StatusSeries":{"0":{"Utc":"1970-01-01T00:00:01Z","SessionStatus":"Started"}}}`)
			r.state = runtimeFeed(t, r.state, 12, "SessionData", `{"StatusSeries":{"1":{"Utc":"1970-01-01T00:00:12Z","SessionStatus":"Finalised"}}}`)
			r.state = f1engine.ReduceDisconnect(r.state)
			r.now = func() time.Time { return fieldTime(312) }
			ticks := make(chan time.Time)
			var tickers int
			r.newRacingTicker = func() (<-chan time.Time, func()) {
				tickers++
				if tickers == 2 {
					close(ready)
				}
				return ticks, func() {}
			}
			delivered := make(chan ptrace.Traces, 1)
			tr, err := consumer.NewTraces(func(_ context.Context, p ptrace.Traces) error { delivered <- p; return nil })
			if err != nil {
				t.Fatal(err)
			}
			r.registerTraces(tr)
			if err = r.Start(ctx, nil); err != nil {
				t.Fatal(err)
			}
			defer r.Shutdown(context.Background())
			stage := ready
			if setup {
				stage = connecting
			}
			select {
			case <-stage:
			case <-ctx.Done():
				t.Fatal("did not reach reconnect stage")
			}
			select {
			case ticks <- r.now():
			case <-ctx.Done():
				t.Fatal("tick not serviced")
			}
			select {
			case batch := <-delivered:
				if batch.SpanCount() != 2 {
					t.Fatal(batch.SpanCount())
				}
				for _, span := range batch.ResourceSpans().At(0).ScopeSpans().At(0).Spans().All() {
					if span.EndTimestamp() != 12e9 {
						t.Fatal(span.EndTimestamp())
					}
				}
			case <-ctx.Done():
				t.Fatal("no grace closure")
			}
		})
	}
}

// One driver completes a lap and makes a pit visit. The radio index arrives
// after Ends but its capture belongs to the driver's first lap.
func projectionSession(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	b.WriteString(`{"type":3,"invocationId":"0","result":{"DriverList":{"1":{"Tla":"ABC","RacingNumber":"1","FullName":"Example Driver","TeamName":"Example Team"}},"SessionInfo":` + identityGateDescriptorB + `}}` + "\x1e")
	feed := func(sec int64, topic, p string) {
		fmt.Fprintf(&b, `{"type":1,"target":"feed","arguments":[%q,%s,%q]}`+"\x1e", topic, p, fieldTime(sec).Format(time.RFC3339))
	}
	status := func(index, sec int64, k, v string) {
		feed(sec, "SessionData", fmt.Sprintf(`{"StatusSeries":{"%d":{"Utc":%q,%q:%q}}}`, index, fieldTime(sec).Format(time.RFC3339), k, v))
	}
	line := func(sec int64, fields string) { feed(sec, "TimingData", `{"Lines":{"1":{`+fields+`}}}`) }
	status(0, 1, "SessionStatus", "Started")
	feed(2, "LapCount", `{"CurrentLap":1,"TotalLaps":2}`)
	feed(2, "ExtrapolatedClock", `{"Utc":"1970-01-01T00:00:02Z","Remaining":"00:02:00","Extrapolating":false}`)
	feed(3, "WeatherData", `{"Rainfall":"0"}`)
	feed(4, "WeatherData", `{"Rainfall":"1"}`)
	feed(5, "TimingAppData", `{"Lines":{"1":{"Stints":{"0":{"Compound":"Soft","TotalLaps":0}}}}}`)
	feed(5, "TimingStats", `{"Lines":{"1":{"BestSpeeds":{"I1":{"Value":"299"}}}}}`)
	feed(8, "CarData.z", string(compressedJSONPayload(t, []byte(`{"Entries":[`+carRow(fieldTime(8), fieldCar(1, `"2":250`))+`]}`))))
	line(10, `"Position":"1","Stopped":false,"NumberOfLaps":1,"InPit":false`)
	status(1, 11, "TrackStatus", "Yellow")
	feed(12, "Position.z", string(compressedJSONPayload(t, []byte(`{"Position":[{"Timestamp":"1970-01-01T00:00:12Z","Entries":{"1":{"X":10,"Y":20,"Z":30}}}]}`))))
	feed(12, "RaceControlMessages", `{"Messages":{"0":{"Category":"Flag","Scope":"Driver","Flag":"BLUE","RacingNumber":"1","Message":"blue"},"1":{"Category":"CarEvent","RacingNumber":"1","Message":"notice"}}}`)
	line(30, `"Sectors":{"0":{"Value":"20.000"}}`)
	line(50, `"Sectors":{"1":{"Value":"20.000"}}`)
	line(70, `"NumberOfLaps":2,"InPit":true,"NumberOfPitStops":1,"LastLapTime":{"Value":"1:00.000","PersonalFastest":true},"Speeds":{"ST":{"Value":"310"},"FL":{"Value":"300"}}`)
	line(74, `"Sectors":{"2":{"Value":"20.000"}},"InPit":false`)
	feed(75, "PitLaneTimeCollection", `{"PitTimes":{"1":{"Lap":"2","Duration":"21.4"}}}`)
	feed(75, "PitStop", `{"RacingNumber":"1","Lap":"2","PitStopTime":"2.3","PitLaneTime":"21.499"}`)
	status(2, 80, "SessionStatus", "Finalised")
	status(3, 81, "SessionStatus", "Ends")
	feed(82, "TeamRadio", `{"Captures":{"0":{"Utc":"1970-01-01T00:00:40Z","RacingNumber":"1","Path":"TeamRadio/ABC_1_20220101_000040.mp3"},"1":{"RacingNumber":"1","Path":"https://private.invalid/?token=synthetic-secret"}}}`)
	b.WriteString(incrementalClose)
	return b.String()
}

func TestProjectionRuntime(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "waterfall", true: "failing traces"}[fail], func(t *testing.T) {
			wire := projectionSession(t)
			var connections, failures atomic.Int32
			server := newConnectionTestServer(t, func(socket *websocket.Conn) {
				connections.Add(1)
				_, _, _ = socket.Read(t.Context())
				_ = socket.Write(t.Context(), websocket.MessageText, []byte("{}\x1e"))
				_, _, _ = socket.Read(t.Context())
				_ = socket.Write(t.Context(), websocket.MessageText, []byte(wire))
			})
			f := NewFactory()
			cfg := connectionTestConfig(t, server.URL)
			settings := receivertest.NewNopSettings(Type)
			ts, ms, ls := &consumertest.TracesSink{}, &consumertest.MetricsSink{}, &consumertest.LogsSink{}
			var next consumer.Traces = ts
			if fail {
				var err error
				next, err = consumer.NewTraces(func(context.Context, ptrace.Traces) error { failures.Add(1); return errors.New("synthetic failure") })
				if err != nil {
					t.Fatal(err)
				}
			}
			c, err := f.CreateTraces(t.Context(), settings, cfg, next)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = f.CreateMetrics(t.Context(), settings, cfg, ms); err != nil {
				t.Fatal(err)
			}
			if _, err = f.CreateLogs(t.Context(), settings, cfg, ls); err != nil {
				t.Fatal(err)
			}
			if err = c.Start(t.Context(), nil); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.Shutdown(context.Background()) })
			r := c.(*sharedReceiver).receiver
			select {
			case <-r.done:
			case <-time.After(5 * time.Second):
				t.Fatal("source did not close")
			}
			if connections.Load() != 1 || r.operational.state.Load().attempts != 0 || r.operational.state.Load().consumerFailures != int64(failures.Load()) || fail && failures.Load() == 0 {
				t.Fatal("consumer failure accounting or reconnect", failures.Load())
			}
			check := func(b []byte, err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
				for _, secret := range []string{"subscription-token", "affinity-token", "connection-token", "private.invalid", "synthetic-secret", server.URL, "https://", "http://"} {
					if strings.Contains(string(b), secret) {
						t.Fatal("credential or URL in OTLP")
					}
				}
			}
			id := r.state.SessionInfo.Identity
			root := f1engine.DeterministicRootSpanID(id, 1)
			lap := func(n int64) pcommon.SpanID { return f1engine.DeterministicLapSpanID(id, 1, "none", n) }
			bodies := map[string]int{}
			for _, batch := range ls.AllLogs() {
				check((&plog.JSONMarshaler{}).MarshalLogs(batch))
				for _, p := range batch.ResourceLogs().At(0).ScopeLogs().At(0).LogRecords().All() {
					bodies[p.Body().Str()]++
					if p.Body().Str() == "f1.team_radio.available" {
						number, ok := p.Attributes().Get("f1.lap.number")
						if !ok || number.Int() != 1 || p.SpanID() != lap(1) || p.TraceID() != f1engine.DeterministicTraceID(id, 1) {
							t.Fatal("expected radio capture on lap 1", p.SpanID(), p.Attributes().AsRaw())
						}
					}
				}
			}
			for body, n := range map[string]int{"f1.session.status.changed": 3, "f1.track_status.changed": 1, "f1.weather.rainfall.changed": 1, "blue": 1, "notice": 1, "f1.team_radio.available": 1} {
				if bodies[body] != n {
					t.Fatal(body, bodies)
				}
			}
			names := map[string]bool{}
			for _, batch := range ms.AllMetrics() {
				check((&pmetric.JSONMarshaler{}).MarshalMetrics(batch))
				for _, m := range batch.ResourceMetrics().At(0).ScopeMetrics().At(0).Metrics().All() {
					names[m.Name()] = true
				}
			}
			for _, name := range []string{f1engine.CurrentLapMetric, f1engine.TotalLapsMetric, f1engine.ClockMetric, "f1.field.speed", "f1.driver.blue_flags", "f1.driver.last_lap_time", "f1.driver.sector_time", "f1.driver.lap_time", "f1.pit.stop_duration", "f1.pit.lane_duration", "f1.driver.best_speed_trap", "f1.driver.tyre.age"} {
				if !names[name] {
					t.Fatal(name, names)
				}
			}
			if fail {
				return
			}
			stint := func(n int64) pcommon.SpanID { return f1engine.DeterministicStintSpanID(id, 1, "none", n) }
			parents := map[pcommon.SpanID]pcommon.SpanID{root: {}, stint(1): root, stint(2): root, lap(1): stint(1), lap(2): stint(2)}
			for i := int64(1); i <= 3; i++ {
				parents[f1engine.DeterministicSectorSpanID(id, 1, "none", 1, i)] = lap(1)
			}
			events := map[string]bool{}
			for _, batch := range ts.AllTraces() {
				check((&ptrace.JSONMarshaler{}).MarshalTraces(batch))
				for _, s := range batch.ResourceSpans().At(0).ScopeSpans().At(0).Spans().All() {
					parent, ok := parents[s.SpanID()]
					if !ok || s.ParentSpanID() != parent || s.TraceID() != f1engine.DeterministicTraceID(id, 1) {
						t.Fatal(s.Name(), s.ParentSpanID())
					}
					delete(parents, s.SpanID())
					if s.SpanID() == root {
						for k, want := range map[string]string{"f1.meeting.name": "Example Grand Prix", "f1.driver.name": "Example Driver", "f1.constructor.name": "Example Team"} {
							if v, ok := s.Attributes().Get(k); !ok || v.Str() != want {
								t.Fatal(k, want)
							}
						}
					}
					for _, ev := range s.Events().All() {
						events[ev.Name()] = true
						if ev.Name() == "f1.blue_flag.shown" {
							if x, ok := ev.Attributes().Get("f1.position.x"); !ok || x.Double() != 1 {
								t.Fatal("missing Position.z enrichment")
							}
						}
					}
				}
			}
			if len(parents) > 0 {
				t.Fatal("missing spans", parents)
			}
			for _, name := range []string{"f1.track_status.changed", "f1.personal_best", "f1.pit.entry", "f1.pit.stop", "f1.blue_flag.shown", "f1.race_control.driver_notice"} {
				if !events[name] {
					t.Fatal(name, events)
				}
			}
		})
	}
}

func TestCancellationDeliversOwnedRoot(t *testing.T) {
	wire := projectionSession(t)
	// Stop the source after the first Started record.
	first := strings.SplitN(wire, "\x1e", 3)
	server := newConnectionTestServer(t, func(socket *websocket.Conn) {
		_, _, _ = socket.Read(t.Context())
		_ = socket.Write(t.Context(), websocket.MessageText, []byte("{}\x1e"))
		_, _, _ = socket.Read(t.Context())
		_ = socket.Write(t.Context(), websocket.MessageText, []byte(strings.Join(first[:2], "\x1e")+"\x1e"))
		_, _, _ = socket.Read(t.Context())
	})
	r := newLiveTimingReceiver(connectionTestConfig(t, server.URL), receivertest.NewNopSettings(Type))
	calls := 0
	tr, err := consumer.NewTraces(func(delivery context.Context, batch ptrace.Traces) error {
		calls++
		span := batch.ResourceSpans().At(0).ScopeSpans().At(0).Spans().At(0)
		if err := delivery.Err(); err != nil || batch.SpanCount() != 1 || span.Name() != "driver.session ABC" || span.StartTimestamp() != 1e9 || span.EndTimestamp() != 1e9 {
			t.Errorf("terminal delivery: %v, %s [%v,%v]", err, span.Name(), span.StartTimestamp(), span.EndTimestamp())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	r.registerTraces(tr)
	started := make(chan struct{})
	r.consume = func(_ context.Context, b f1engine.Batch) error {
		if b.Source == f1engine.Feed {
			close(started)
		}
		return nil
	}
	if err := r.Start(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("no Started transition")
	}
	if err := r.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatal("shutdown trace deliveries", calls)
	}
}

func TestProjectionRuntimeCircuitEnrichment(t *testing.T) {
	sessionWithCircuit := strings.Replace(identityGateDescriptorB, `"Meeting":{"Key":1200,`, `"Meeting":{"Key":1200,"Circuit":{"Key":77,"ShortName":"Synthetic Ring"},`, 1)
	fullWire := strings.Replace(projectionSession(t), identityGateDescriptorB, sessionWithCircuit, 1)
	snapshotWire, feedWire, ok := strings.Cut(fullWire, "\x1e")
	if !ok {
		t.Fatal("missing snapshot separator")
	}

	for _, mode := range []string{"enriched", "unavailable fallback", "stalled nonblocking", "duplicate circuit key"} {
		t.Run(mode, func(t *testing.T) {
			var circuitHits atomic.Int32
			handlerEntered := make(chan struct{})
			var enteredOnce sync.Once
			releaseStall := make(chan struct{})
			defer func() {
				select {
				case <-releaseStall:
				default:
					close(releaseStall)
				}
			}()
			circuitServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				circuitHits.Add(1)
				enteredOnce.Do(func() { close(handlerEntered) })
				if req.URL.Path != "/77/2022" || req.Header.Get("Authorization") != "" {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				switch mode {
				case "unavailable fallback":
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				case "stalled nonblocking":
					<-releaseStall
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"circuitKey":77,"year":2022,"corners":[{"number":4,"letter":"A","trackPosition":{"x":10,"y":20}}],"marshalSectors":[{"number":8,"trackPosition":{"x":10,"y":20}}]}`))
			}))
			t.Cleanup(circuitServer.Close)

			snap := snapshotWire
			if mode == "duplicate circuit key" {
				snap = strings.Replace(snapshotWire, `"Key":77`, `"Key":77,"Key":78`, 1)
			}
			settled := make(chan struct{})
			server := newConnectionTestServer(t, func(socket *websocket.Conn) {
				_, _, _ = socket.Read(t.Context())
				_ = socket.Write(t.Context(), websocket.MessageText, []byte("{}\x1e"))
				_, _, _ = socket.Read(t.Context())
				_ = socket.Write(t.Context(), websocket.MessageText, []byte(snap+"\x1e"))
				switch mode {
				case "enriched", "unavailable fallback":
					select {
					case <-settled:
					case <-t.Context().Done():
						return
					}
				case "stalled nonblocking":
					select {
					case <-handlerEntered:
					case <-t.Context().Done():
						return
					}
				}
				_ = socket.Write(t.Context(), websocket.MessageText, []byte(feedWire))
			})
			f := NewFactory()
			cfg := connectionTestConfig(t, server.URL)
			cfg.CircuitEnrichment = CircuitEnrichmentConfig{Enabled: true, Endpoint: circuitServer.URL}
			core, recorded := observer.New(zap.WarnLevel)
			settings := receivertest.NewNopSettings(Type)
			settings.Logger = zap.New(core)
			ts := &consumertest.TracesSink{}
			c, err := f.CreateTraces(t.Context(), settings, cfg, ts)
			if err != nil {
				t.Fatal(err)
			}
			var settleOnce sync.Once
			c.(*sharedReceiver).receiver.onCircuitSettled = func() {
				settleOnce.Do(func() { close(settled) })
			}
			if err := c.Start(t.Context(), nil); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = c.Shutdown(context.Background()) })
			select {
			case <-c.(*sharedReceiver).receiver.done:
			case <-time.After(5 * time.Second):
				t.Fatal("source did not close")
			}
			wantHits := int32(1)
			if mode == "duplicate circuit key" {
				wantHits = 0
			}
			if circuitHits.Load() != wantHits {
				t.Fatalf("circuit requests = %d, want %d", circuitHits.Load(), wantHits)
			}
			foundBlue := false
			wantEnriched := mode == "enriched"
			for _, batch := range ts.AllTraces() {
				raw, err := (&ptrace.JSONMarshaler{}).MarshalTraces(batch)
				if err != nil || strings.Contains(string(raw), circuitServer.URL) {
					t.Fatal("marshal error or URL leak", err)
				}
				for _, s := range batch.ResourceSpans().At(0).ScopeSpans().At(0).Spans().All() {
					for _, ev := range s.Events().All() {
						if ev.Name() != "f1.blue_flag.shown" {
							continue
						}
						foundBlue = true
						corner, hasCorner := ev.Attributes().Get("f1.circuit.corner.label")
						sector, hasSector := ev.Attributes().Get("f1.circuit.marshal_sector")
						if wantEnriched && (!hasCorner || corner.Str() != "4A" || !hasSector || sector.Int() != 8) {
							t.Fatalf("missing enrichment: %v", ev.Attributes().AsRaw())
						}
						if !wantEnriched && (hasCorner || hasSector) {
							t.Fatalf("unexpected enrichment: %v", ev.Attributes().AsRaw())
						}
					}
				}
			}
			if !foundBlue {
				t.Fatal("missing f1.blue_flag.shown event")
			}
			warns := recorded.FilterMessage("F1 circuit geometry unavailable; event enrichment skipped").All()
			wantWarns := 0
			if mode == "unavailable fallback" {
				wantWarns = 1
			}
			if len(warns) != wantWarns {
				t.Fatalf("circuit warnings = %d, want %d", len(warns), wantWarns)
			}
		})
	}
}

const identityGateDescriptorA = `{"Meeting":{"Key":21,"Name":"Example Grand Prix"},"Key":101,"Type":"Practice","Name":"Practice 1","StartDate":"2021-05-04T10:15:00","EndDate":"2021-05-04T11:45:00","GmtOffset":"02:00:00"}`
const identityGateDescriptorB = `{"Meeting":{"Key":1200,"Name":"Example Grand Prix"},"Key":7000,"Type":"Race","Name":"Race","StartDate":"2022-01-01T12:00:00","EndDate":"2022-01-01T14:00:00","GmtOffset":"00:00:00"}`

func fieldTime(sec int64) time.Time { return time.Unix(sec, 0).UTC() }
func runtimeRoster(t *testing.T) f1engine.State {
	b := f1engine.Batch{Source: f1engine.Snapshot, ObservationTime: fieldTime(1)}
	for i, p := range []string{identityGateDescriptorB, `{"1":{"Tla":"ABC","RacingNumber":"1"},"7":{"Tla":"XYZ","RacingNumber":"7"}}`} {
		topic := []string{"SessionInfo", "DriverList"}[i]
		b.RequestedTopics = append(b.RequestedTopics, topic)
		b.PresentTopics = append(b.PresentTopics, topic)
		b.Updates = append(b.Updates, f1engine.Update{Topic: topic, Payload: []byte(p), Source: b.Source})
	}
	r, e := f1engine.ReduceBatch(f1engine.State{}, b)
	if e != nil {
		t.Fatal(e)
	}
	return r.State
}
func runtimeFeed(t *testing.T, s f1engine.State, sec int64, topic, p string) f1engine.State {
	at := fieldTime(sec)
	r, e := f1engine.ReduceBatch(s, f1engine.Batch{ObservationTime: at, Source: f1engine.Feed, Updates: []f1engine.Update{{Topic: topic, Payload: []byte(p), Timestamp: at, Source: f1engine.Feed}}})
	if e != nil {
		t.Fatal(e)
	}
	return r.State
}
func identityGateTestState(t *testing.T) f1engine.State {
	r, e := f1engine.ReduceBatch(f1engine.State{}, normalizeIdentityGateSessionInfoFeed(t, identityGateDescriptorA, "2022-01-01T00:00:02Z"))
	if e != nil {
		t.Fatal(e)
	}
	return r.State
}
func normalizeIdentityGateSessionInfoFeed(t *testing.T, p, ts string) f1engine.Batch {
	b, e := f1engine.NormalizeBatch(f1engine.WireBatch{Source: f1engine.Feed, Updates: []f1engine.WireUpdate{{Topic: "SessionInfo", Payload: []byte(p), Timestamp: ts, Source: f1engine.Feed}}}, time.Date(2026, 9, 7, 0, 0, 0, 0, time.UTC))
	if e != nil {
		t.Fatal(e)
	}
	return b
}
func carRow(t time.Time, cars string) string {
	return fmt.Sprintf(`{"Utc":%q,"Cars":{%s}}`, t.Format(time.RFC3339Nano), cars)
}
func fieldCar(n int64, ch string) string { return fmt.Sprintf(`"%d":{"Channels":{%s}}`, n, ch) }
func compressedJSONPayload(t *testing.T, contents []byte) json.RawMessage {
	t.Helper()
	var compressed bytes.Buffer
	writer, err := flate.NewWriter(&compressed, flate.BestSpeed)
	if err != nil {
		t.Fatalf("NewWriter() error = %v", err)
	}
	if _, err := writer.Write(contents); err != nil {
		t.Fatalf("Write() error = %v", err)
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	return json.RawMessage(strconv.Quote(base64.StdEncoding.EncodeToString(compressed.Bytes())))
}
