package f1livetimingreceiver

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/CtrlSpice/bargeboard/internal/f1engine"
	"github.com/coder/websocket"
)

func TestParseNegotiateResponse(t *testing.T) {
	tests := []struct {
		name     string
		contents string
		want     string
		wantErr  string
	}{
		{
			name: "version one",
			contents: `{
				"connectionId":"public-id",
				"connectionToken":"secret-token",
				"negotiateVersion":1,
				"availableTransports":[{"transport":"WebSockets","transferFormats":["Text","Binary"]}]
			}`,
			want: "secret-token",
		},
		{
			name: "version zero",
			contents: `{
				"connectionId":"connection-id",
				"negotiateVersion":0,
				"availableTransports":[{"transport":"WebSockets","transferFormats":["Text"]}]
			}`,
			want: "connection-id",
		},
		{
			name:     "server error",
			contents: `{"error":"not allowed"}`,
			wantErr:  "rejected",
		},
		{
			name:     "redirect",
			contents: `{"url":"https://example.test/hub","accessToken":"redirect-token"}`,
			wantErr:  "redirects",
		},
		{
			name: "missing connection token",
			contents: `{
				"connectionId":"public-id",
				"negotiateVersion":1,
				"availableTransports":[{"transport":"WebSockets","transferFormats":["Text"]}]
			}`,
			wantErr: "connection token",
		},
		{
			name: "invalid version",
			contents: `{
				"connectionId":"connection-id",
				"negotiateVersion":-1,
				"availableTransports":[{"transport":"WebSockets","transferFormats":["Text"]}]
			}`,
			wantErr: "unsupported version",
		},
		{
			name: "future version",
			contents: `{
				"connectionId":"public-id",
				"connectionToken":"secret-token",
				"negotiateVersion":2,
				"availableTransports":[{"transport":"WebSockets","transferFormats":["Text"]}]
			}`,
			wantErr: "unsupported version",
		},
		{
			name: "version one missing connection ID",
			contents: `{
				"connectionToken":"secret-token",
				"negotiateVersion":1,
				"availableTransports":[{"transport":"WebSockets","transferFormats":["Text"]}]
			}`,
			wantErr: "connection ID",
		},
		{
			name: "missing WebSocket transport",
			contents: `{
				"connectionId":"public-id",
				"connectionToken":"secret-token",
				"negotiateVersion":1,
				"availableTransports":[{"transport":"LongPolling","transferFormats":["Text"]}]
			}`,
			wantErr: "WebSockets",
		},
		{
			name: "binary only",
			contents: `{
				"connectionId":"public-id",
				"connectionToken":"secret-token",
				"negotiateVersion":1,
				"availableTransports":[{"transport":"WebSockets","transferFormats":["Binary"]}]
			}`,
			wantErr: "text frames",
		},
		{
			name:     "invalid UTF-8",
			contents: "{\"connectionId\":\"public-id\",\"connectionToken\":\"\xff\",\"negotiateVersion\":1}",
			wantErr:  "UTF-8",
		},
		{name: "malformed", contents: `{`, wantErr: "decode"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := parseNegotiateResponse([]byte(test.contents))
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("parseNegotiateResponse() error = %v, want containing %q", err, test.wantErr)
				}
				if !errors.Is(err, f1engine.ErrInvalidLiveTimingData) {
					t.Errorf("parseNegotiateResponse() error does not wrap errInvalidLiveTimingData")
				}
				return
			}
			if err != nil {
				t.Fatalf("parseNegotiateResponse() error = %v", err)
			}
			if got.connectionToken != test.want {
				t.Errorf("connection token = %q, want %q", got.connectionToken, test.want)
			}
		})
	}
}

func TestNegotiateEndpoint(t *testing.T) {
	got, err := negotiateEndpoint("https://example.test/negotiate?existing=value")
	if err != nil {
		t.Fatalf("negotiateEndpoint() error = %v", err)
	}
	if got != "https://example.test/negotiate?existing=value&negotiateVersion=1" {
		t.Errorf("negotiateEndpoint() = %q", got)
	}
}

func TestWebsocketEndpoint(t *testing.T) {
	got, err := websocketEndpoint("wss://example.test/hub?existing=value", "token /+=")
	if err != nil {
		t.Fatalf("websocketEndpoint() error = %v", err)
	}
	if got != "wss://example.test/hub?existing=value&id=token+%2F%2B%3D" {
		t.Errorf("websocketEndpoint() = %q", got)
	}
}

func TestCookiesForEndpoint(t *testing.T) {
	credentials := connectionCredentials{
		token: "subscription-token",
		affinityCookie: &http.Cookie{
			Name:   affinityCookieName,
			Value:  "first-affinity-token",
			Path:   "/signalrcore",
			Secure: true,
		},
	}
	cookies, err := cookiesForEndpoint(
		"https://example.test/signalrcore/negotiate",
		"wss://example.test/signalrcore",
		credentials.affinityCookie,
		[]*http.Cookie{
			{Name: "AWSALB", Value: "load-balancer-token", Path: "/signalrcore", Secure: true},
			{Name: affinityCookieName, Value: "refreshed-affinity-token", Path: "/signalrcore", Secure: true},
		},
	)
	if err != nil {
		t.Fatalf("cookiesForEndpoint() error = %v", err)
	}
	headers := credentials.headersWithCookies(cookies)

	if got := headers.Get("Authorization"); got != "Bearer subscription-token" {
		t.Errorf("Authorization header = %q", got)
	}
	if got := headers.Get("Cookie"); got != "AWSALBCORS=refreshed-affinity-token; AWSALB=load-balancer-token" {
		t.Errorf("Cookie header = %q", got)
	}
}

func TestCookiesForEndpointHonorsScopeAndDeletion(t *testing.T) {
	initial := &http.Cookie{Name: affinityCookieName, Value: "affinity-token", Path: "/signalrcore", Secure: true}
	tests := []struct {
		name     string
		target   string
		response []*http.Cookie
		want     int
	}{
		{name: "matching secure endpoint", target: "wss://example.test/signalrcore", want: 1},
		{name: "different host", target: "wss://other.test/signalrcore", want: 0},
		{name: "different path", target: "wss://example.test/other", want: 0},
		{name: "insecure endpoint", target: "ws://example.test/signalrcore", want: 0},
		{
			name:   "deleted cookie",
			target: "wss://example.test/signalrcore",
			response: []*http.Cookie{
				{Name: affinityCookieName, Path: "/signalrcore", MaxAge: -1},
			},
			want: 0,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := cookiesForEndpoint(
				"https://example.test/signalrcore/negotiate",
				test.target,
				initial,
				test.response,
			)
			if err != nil {
				t.Fatalf("cookiesForEndpoint() error = %v", err)
			}
			if len(got) != test.want {
				t.Errorf("cookiesForEndpoint() returned %d cookies, want %d", len(got), test.want)
			}
		})
	}
}

func TestSplitFirstRecord(t *testing.T) {
	record, remaining, complete := splitFirstRecord([]byte("{}\x1e{\"type\":6}\x1e"), 0)
	if !complete {
		t.Fatal("splitFirstRecord() did not find complete record")
	}
	if string(record) != "{}" || string(remaining) != "{\"type\":6}\x1e" {
		t.Errorf("splitFirstRecord() = %q, %q", record, remaining)
	}

	_, remaining, complete = splitFirstRecord([]byte("{"), 0)
	if complete || string(remaining) != "{" {
		t.Errorf("splitFirstRecord(incomplete) remaining = %q, complete = %v", remaining, complete)
	}
}

func TestEncodeHandshakeRequest(t *testing.T) {
	first := encodeHandshakeRequest()
	if string(first) != handshakeRequest {
		t.Fatalf("encodeHandshakeRequest() = %q", first)
	}
	first[0] = 'x'
	if got := string(encodeHandshakeRequest()); got != handshakeRequest {
		t.Errorf("second encodeHandshakeRequest() = %q", got)
	}
}

func TestParseHandshakeResponse(t *testing.T) {
	tests := []struct {
		name    string
		record  string
		wantErr string
	}{
		{name: "success", record: `{}`},
		{name: "future success field", record: `{"extension":true}`},
		{name: "hub message", record: `{"type":6}`, wantErr: "expected"},
		{name: "server error", record: `{"error":"unsupported protocol"}`, wantErr: "rejected"},
		{name: "empty error", record: `{"error":""}`, wantErr: "decode"},
		{name: "invalid UTF-8", record: "{\"extension\":\"\xff\"}", wantErr: "UTF-8"},
		{name: "malformed", record: `{`, wantErr: "decode"},
		{name: "null", record: `null`, wantErr: "decode"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := parseHandshakeResponse([]byte(test.record))
			if test.wantErr == "" {
				if err != nil {
					t.Fatalf("parseHandshakeResponse() error = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("parseHandshakeResponse() error = %v, want containing %q", err, test.wantErr)
			}
			if !errors.Is(err, f1engine.ErrInvalidLiveTimingData) {
				t.Errorf("parseHandshakeResponse() error does not wrap errInvalidLiveTimingData")
			}
		})
	}
}

func TestInvalidWebSocketRead(t *testing.T) {
	if !invalidWebSocketRead(fmt.Errorf("read limit: %w", websocket.ErrMessageTooBig)) {
		t.Error("invalidWebSocketRead() did not recognize wrapped ErrMessageTooBig")
	}

	tests := []struct {
		status websocket.StatusCode
		want   bool
	}{
		{status: websocket.StatusProtocolError, want: true},
		{status: websocket.StatusUnsupportedData, want: true},
		{status: websocket.StatusInvalidFramePayloadData, want: true},
		{status: websocket.StatusMessageTooBig, want: true},
		{status: websocket.StatusGoingAway, want: false},
		{status: websocket.StatusServiceRestart, want: false},
	}

	for _, test := range tests {
		err := websocket.CloseError{Code: test.status, Reason: "sensitive-reason"}
		if got := invalidWebSocketRead(err); got != test.want {
			t.Errorf("invalidWebSocketRead(%s) = %t, want %t", test.status, got, test.want)
		}
	}
}

func TestSensitiveConnectionValuesAreRedacted(t *testing.T) {
	values := []any{
		negotiation{connectionToken: "secret-connection-token"},
		connectionCredentials{
			token:          "secret-subscription-token",
			affinityCookie: &http.Cookie{Name: affinityCookieName, Value: "secret-cookie"},
		},
	}
	for _, value := range values {
		for _, format := range []string{"%v", "%+v", "%#v"} {
			if got := fmt.Sprintf(format, value); strings.Contains(got, "secret") {
				t.Errorf("Sprintf(%q) exposed credentials: %q", format, got)
			}
		}
	}
}

func TestHTTPTransportErrorsAreSanitized(t *testing.T) {
	const sensitive = "secret-route-or-transport"
	endpoint := "https://example.test/" + sensitive
	credentials := connectionCredentials{token: "subscription-token"}

	tests := []struct {
		name    string
		client  *http.Client
		request func(*http.Client) error
		want    string
	}{
		{
			name: "preflight request",
			client: &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New(sensitive)
			})},
			request: func(client *http.Client) error {
				cfg := createDefaultConfig().(*Config)
				cfg.Auth.TokenFile = writeTokenFile(t, "subscription-token")
				cfg.NegotiateEndpoint = endpoint
				_, err := bootstrapConnection(context.Background(), client, cfg)
				return err
			},
			want: "perform negotiation preflight failed",
		},
		{
			name: "negotiation request",
			client: &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
				return nil, errors.New(sensitive)
			})},
			request: func(client *http.Client) error {
				_, _, err := negotiate(context.Background(), client, endpoint, credentials, nil)
				return err
			},
			want: "perform SignalR negotiation failed",
		},
		{
			name: "negotiation response body",
			client: &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       failingReadCloser{err: errors.New(sensitive)},
					Header:     make(http.Header),
				}, nil
			})},
			request: func(client *http.Client) error {
				_, _, err := negotiate(context.Background(), client, endpoint, credentials, nil)
				return err
			},
			want: "read SignalR negotiation response failed",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := test.request(test.client)
			if err == nil || err.Error() != test.want {
				t.Fatalf("request error = %v, want %q", err, test.want)
			}
			if strings.Contains(err.Error(), sensitive) {
				t.Errorf("request error exposed sensitive endpoint or transport data: %q", err)
			}
		})
	}
}

func TestSanitizedTransportErrorPreservesContextFailure(t *testing.T) {
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	tests := []struct {
		name         string
		ctx          context.Context
		transportErr error
		want         error
	}{
		{
			name:         "caller cancellation",
			ctx:          cancelledCtx,
			transportErr: errors.New("sensitive transport error"),
			want:         context.Canceled,
		},
		{
			name:         "client timeout",
			ctx:          context.Background(),
			transportErr: fmt.Errorf("sensitive transport error: %w", context.DeadlineExceeded),
			want:         context.DeadlineExceeded,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := sanitizedTransportError(test.ctx, "perform request", test.transportErr)
			if !errors.Is(err, test.want) {
				t.Fatalf("sanitizedTransportError() = %v, want %v", err, test.want)
			}
			if strings.Contains(err.Error(), "sensitive") {
				t.Errorf("sanitizedTransportError() exposed transport data: %q", err)
			}
		})
	}
}

func TestSetupWebSocketErrorsAreSanitized(t *testing.T) {
	const confidential = "synthetic-confidential-close-reason"
	for _, operation := range []string{"read SignalR handshake", "write SignalR handshake", "write F1 topic subscription"} {
		for _, status := range []websocket.StatusCode{
			websocket.StatusGoingAway,
			websocket.StatusServiceRestart,
			websocket.StatusProtocolError,
			websocket.StatusUnsupportedData,
			websocket.StatusInvalidFramePayloadData,
			websocket.StatusMessageTooBig,
		} {
			t.Run(operation+"/"+status.String(), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				server := newConnectionTestServer(t, func(connection *websocket.Conn) {
					if operation == "read SignalR handshake" {
						if _, _, err := connection.Read(ctx); err != nil {
							t.Errorf("read handshake request: %v", err)
							return
						}
					}
					_ = connection.Close(status, confidential)
				})
				conn, _, err := websocket.Dial(ctx, server.URL, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer conn.CloseNow()
				if operation != "read SignalR handshake" {
					// Consume the real peer close before writing so failure is deterministic.
					_, _, err := conn.Read(ctx)
					var closeErr websocket.CloseError
					if !errors.As(err, &closeErr) || closeErr != (websocket.CloseError{Code: status, Reason: confidential}) {
						t.Fatalf("peer close = %v, want synthetic close with status %v", err, status)
					}
				}
				connection := &signalRConnection{conn: conn, pending: []byte("pending"), requestedTopics: []string{"existing"}}
				wantState := &signalRConnection{conn: conn, pending: []byte("pending"), requestedTopics: []string{"existing"}}
				if operation == "write F1 topic subscription" {
					err = connection.subscribe(ctx)
				} else {
					var pending []byte
					pending, err = exchangeHandshake(ctx, conn)
					if pending != nil {
						t.Errorf("failed handshake returned pending data: %q", pending)
					}
				}
				wantPermanent := operation == "read SignalR handshake" && status != websocket.StatusGoingAway && status != websocket.StatusServiceRestart
				wantErr := operation + " failed"
				if wantPermanent {
					wantErr = "invalid F1 live timing data: SignalR handshake WebSocket data is invalid"
				}
				if err == nil || err.Error() != wantErr {
					t.Errorf("setup error = %v, want %q", err, wantErr)
				}
				if errors.Is(err, f1engine.ErrInvalidLiveTimingData) != wantPermanent {
					t.Errorf("setup error permanent classification = %t, want %t", errors.Is(err, f1engine.ErrInvalidLiveTimingData), wantPermanent)
				}
				var closeErr websocket.CloseError
				if errors.As(err, &closeErr) {
					t.Error("setup error retained the raw WebSocket close")
				}
				for cause := err; cause != nil; cause = errors.Unwrap(cause) {
					for _, format := range []string{"%v", "%+v", "%#v"} {
						if strings.Contains(fmt.Sprintf(format, cause), confidential) {
							t.Errorf("setup error chain exposed synthetic confidential marker with %s", format)
						}
					}
				}
				if !reflect.DeepEqual(connection, wantState) {
					t.Error("failed setup changed connection state")
				}
			})
		}
	}
}

func TestSetupWebSocketErrorsPreserveContext(t *testing.T) {
	for _, operation := range []string{"read SignalR handshake", "write SignalR handshake", "write F1 topic subscription"} {
		for _, want := range []error{context.Canceled, context.DeadlineExceeded} {
			t.Run(operation+"/"+want.Error(), func(t *testing.T) {
				release := make(chan struct{})
				defer close(release)
				server := newConnectionTestServer(t, func(*websocket.Conn) {
					<-release
				})
				dialCtx, stopDial := context.WithTimeout(context.Background(), 5*time.Second)
				defer stopDial()
				conn, _, err := websocket.Dial(dialCtx, server.URL, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer conn.CloseNow()
				if operation == "read SignalR handshake" {
					// Complete the write with a live context before testing the read
					// boundary; deadline expiry must not race with the write phase.
					if err := conn.Write(dialCtx, websocket.MessageText, encodeHandshakeRequest()); err != nil {
						t.Fatal(err)
					}
				}
				ctx, cancel := context.WithCancelCause(context.Background())
				defer cancel(nil)
				if want == context.DeadlineExceeded {
					var stop context.CancelFunc
					ctx, stop = context.WithDeadlineCause(ctx, time.Unix(1, 0), errors.New("synthetic-confidential-cause"))
					defer stop()
				} else {
					cancel(errors.New("synthetic-confidential-cause"))
				}
				if operation != "read SignalR handshake" {
					// A small write can succeed even with a canceled context; force an
					// I/O failure to verify that its sanitization preserves context.
					_ = conn.CloseNow()
				}
				if operation == "write F1 topic subscription" {
					connection := &signalRConnection{conn: conn}
					err = connection.subscribe(ctx)
					if !reflect.DeepEqual(connection, &signalRConnection{conn: conn}) {
						t.Error("canceled subscription changed connection state")
					}
				} else {
					var pending []byte
					if operation == "read SignalR handshake" {
						pending, err = readHandshakeResponse(ctx, conn)
					} else {
						pending, err = exchangeHandshake(ctx, conn)
					}
					if pending != nil {
						t.Errorf("canceled handshake returned pending data: %q", pending)
					}
				}
				if !errors.Is(err, want) || err.Error() != operation+": "+want.Error() || errors.Unwrap(err) != want {
					t.Errorf("setup error = %v, want operation wrapping only canonical %v", err, want)
				}
			})
		}
	}
}

func TestConnectSignalRHonorsWebSocketDialCancellation(t *testing.T) {
	dialStarted := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.Method {
		case http.MethodOptions:
			http.SetCookie(writer, &http.Cookie{Name: affinityCookieName, Value: "affinity-token"})
			writer.WriteHeader(http.StatusMethodNotAllowed)
		case http.MethodPost:
			_, _ = writer.Write([]byte(`{
				"connectionId":"public-id",
				"connectionToken":"connection-token",
				"negotiateVersion":1,
				"availableTransports":[{"transport":"WebSockets","transferFormats":["Text"]}]
			}`))
		case http.MethodGet:
			close(dialStarted)
			<-request.Context().Done()
		default:
			writer.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(server.Close)

	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	cfg := connectionTestConfig(t, server.URL+"/sensitive-path")
	go func() {
		_, err := connectSignalR(ctx, server.Client(), cfg)
		result <- err
	}()

	select {
	case <-dialStarted:
		cancel()
	case err := <-result:
		cancel()
		t.Fatalf("connectSignalR() returned before WebSocket dial: %v", err)
	case <-time.After(time.Second):
		cancel()
		t.Fatal("connectSignalR() did not reach WebSocket dial")
	}

	var err error
	select {
	case err = <-result:
	case <-time.After(time.Second):
		t.Fatal("connectSignalR() did not return after cancellation")
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("connectSignalR() error = %v, want context canceled", err)
	}
	if strings.Contains(err.Error(), "sensitive-path") {
		t.Errorf("connectSignalR() error exposed endpoint path: %q", err)
	}
}

func TestBootstrapConnectionPreservesHTTPClientTimeout(t *testing.T) {
	requestStarted := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, request *http.Request) {
		close(requestStarted)
		<-request.Context().Done()
	}))
	t.Cleanup(server.Close)

	client := server.Client()
	client.Timeout = 25 * time.Millisecond
	cfg := createDefaultConfig().(*Config)
	cfg.Auth.TokenFile = writeTokenFile(t, "subscription-token")
	cfg.NegotiateEndpoint = server.URL + "/sensitive-path"

	_, err := bootstrapConnection(context.Background(), client, cfg)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("bootstrapConnection() error = %v, want deadline exceeded", err)
	}
	select {
	case <-requestStarted:
	default:
		t.Fatal("bootstrapConnection() did not start HTTP request")
	}
	if strings.Contains(err.Error(), "sensitive-path") {
		t.Errorf("bootstrapConnection() error exposed endpoint path: %q", err)
	}
}

func TestConnectSignalRHonorsHandshakeContext(t *testing.T) {
	server := newConnectionTestServer(t, func(*websocket.Conn) {
		time.Sleep(250 * time.Millisecond)
	})
	cfg := connectionTestConfig(t, server.URL)

	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Millisecond)
	defer cancel()
	_, err := connectSignalR(ctx, server.Client(), cfg)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("connectSignalR() error = %v, want deadline exceeded", err)
	}
}

func TestSignalRConnectionRejectsDuplicateSubscriptionCompletion(t *testing.T) {
	server := newConnectionTestServer(t, func(connection *websocket.Conn) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()

		_, _, _ = connection.Read(ctx)
		_ = connection.Write(ctx, websocket.MessageText, []byte("{}\x1e"))
		_, _, _ = connection.Read(ctx)
		_ = connection.Write(ctx, websocket.MessageText, []byte(
			`{"type":3,"invocationId":"0","result":{}}`+"\x1e"+
				`{"type":3,"invocationId":"0","result":{}}`+"\x1e",
		))
	})
	connection, err := connectSignalR(context.Background(), server.Client(), connectionTestConfig(t, server.URL))
	if err != nil {
		t.Fatalf("connectSignalR() error = %v", err)
	}
	defer connection.close(context.Background())
	if err := connection.subscribe(context.Background()); err != nil {
		t.Fatalf("subscribe() error = %v", err)
	}

	consumed := 0
	err = connection.read(context.Background(), func(_ context.Context, batch f1engine.WireBatch) error {
		consumed++
		if batch.Source != f1engine.Snapshot {
			t.Errorf("batch source = %d, want snapshot", batch.Source)
		}
		return nil
	})
	if !errors.Is(err, f1engine.ErrInvalidLiveTimingData) {
		t.Fatalf("read() error = %v, want invalid live timing data", err)
	}
	if consumed != 1 {
		t.Errorf("consumed batches = %d, want 1", consumed)
	}
}

func TestSignalRConnectionRejectsMessageOverReadLimit(t *testing.T) {
	server := newConnectionTestServer(t, func(connection *websocket.Conn) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()

		_, _, _ = connection.Read(ctx)
		_ = connection.Write(ctx, websocket.MessageText, []byte("{}\x1e"))
		_, _, _ = connection.Read(ctx)
		_ = connection.Write(ctx, websocket.MessageText, []byte(strings.Repeat("x", 17)))
	})
	connection, err := connectSignalR(context.Background(), server.Client(), connectionTestConfig(t, server.URL))
	if err != nil {
		t.Fatalf("connectSignalR() error = %v", err)
	}
	defer connection.close(context.Background())
	connection.conn.SetReadLimit(16)
	if err := connection.subscribe(context.Background()); err != nil {
		t.Fatalf("subscribe() error = %v", err)
	}

	err = connection.read(context.Background(), func(context.Context, f1engine.WireBatch) error { return nil })
	if !errors.Is(err, f1engine.ErrInvalidLiveTimingData) {
		t.Fatalf("read() error = %v, want invalid live timing data", err)
	}
}

func TestConnectSignalRRejectsInapplicableAffinityCookie(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodOptions {
			t.Errorf("unexpected request method %s", request.Method)
			writer.WriteHeader(http.StatusInternalServerError)
			return
		}
		http.SetCookie(writer, &http.Cookie{
			Name:   affinityCookieName,
			Value:  "secure-affinity-token",
			Path:   "/signalrcore",
			Secure: true,
		})
		writer.WriteHeader(http.StatusMethodNotAllowed)
	}))
	t.Cleanup(server.Close)

	_, err := connectSignalR(context.Background(), server.Client(), connectionTestConfig(t, server.URL))
	if err == nil || !strings.Contains(err.Error(), "does not apply") {
		t.Fatalf("connectSignalR() error = %v, want inapplicable cookie error", err)
	}
	if !errors.Is(err, f1engine.ErrInvalidLiveTimingData) {
		t.Errorf("connectSignalR() error does not wrap errInvalidLiveTimingData")
	}
}

func TestSignalRConnectionCloseHonorsContext(t *testing.T) {
	server := newConnectionTestServer(t, func(connection *websocket.Conn) {
		_, _, _ = connection.Read(context.Background())
		_ = connection.Write(context.Background(), websocket.MessageText, []byte("{}\x1e"))
		time.Sleep(250 * time.Millisecond)
	})
	connection, err := connectSignalR(context.Background(), server.Client(), connectionTestConfig(t, server.URL))
	if err != nil {
		t.Fatalf("connectSignalR() error = %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	started := time.Now()
	if err := connection.close(ctx); err != nil {
		t.Fatalf("close() error = %v", err)
	}
	if elapsed := time.Since(started); elapsed >= 100*time.Millisecond {
		t.Fatalf("close() took %s, want less than context deadline", elapsed)
	}
}

func TestSignalRConnectionCloseHonorsCancelledContext(t *testing.T) {
	server := newConnectionTestServer(t, func(connection *websocket.Conn) {
		_, _, _ = connection.Read(context.Background())
		_ = connection.Write(context.Background(), websocket.MessageText, []byte("{}\x1e"))
		time.Sleep(250 * time.Millisecond)
	})
	connection, err := connectSignalR(context.Background(), server.Client(), connectionTestConfig(t, server.URL))
	if err != nil {
		t.Fatalf("connectSignalR() error = %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := connection.close(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("close() error = %v, want context canceled", err)
	}
}

func newConnectionTestServer(t *testing.T, connected func(*websocket.Conn)) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.Method {
		case http.MethodOptions:
			http.SetCookie(writer, &http.Cookie{Name: affinityCookieName, Value: "affinity-token"})
			writer.WriteHeader(http.StatusMethodNotAllowed)
		case http.MethodPost:
			writer.Header().Set("Content-Type", "application/json")
			_, _ = writer.Write([]byte(`{
				"connectionId":"public-id",
				"connectionToken":"connection-token",
				"negotiateVersion":1,
				"availableTransports":[{"transport":"WebSockets","transferFormats":["Text"]}]
			}`))
		case http.MethodGet:
			connection, err := websocket.Accept(writer, request, nil)
			if err != nil {
				t.Errorf("Accept() error = %v", err)
				return
			}
			defer connection.CloseNow()
			connected(connection)
		default:
			writer.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(server.Close)
	return server
}

func connectionTestConfig(t *testing.T, serverURL string) *Config {
	t.Helper()
	cfg := createDefaultConfig().(*Config)
	cfg.Endpoint = "ws" + strings.TrimPrefix(serverURL, "http") + "/signalrcore"
	cfg.NegotiateEndpoint = serverURL + "/signalrcore/negotiate"
	cfg.Auth.TokenFile = writeTokenFile(t, "subscription-token")
	return cfg
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (roundTrip roundTripperFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return roundTrip(request)
}

type failingReadCloser struct {
	err error
}

func (reader failingReadCloser) Read([]byte) (int, error) {
	return 0, reader.err
}

func (failingReadCloser) Close() error {
	return nil
}

var _ io.ReadCloser = failingReadCloser{}

func TestServerWaitBudget(t *testing.T) {
	for _, test := range []struct {
		name       string
		initial    serverWaitBudget
		elapsed    time.Duration
		accept     bool
		completion bool
		want       serverWaitBudget
		remaining  time.Duration
		expired    error
	}{
		{name: "initial receive only", initial: newServerWaitBudget(false), want: serverWaitBudget{receive: 30 * time.Second}, remaining: 30 * time.Second},
		{name: "initial subscription", initial: newServerWaitBudget(true), want: serverWaitBudget{30 * time.Second, 30 * time.Second, true}, remaining: 30 * time.Second},
		{name: "remaining", initial: newServerWaitBudget(true), elapsed: 12 * time.Second, want: serverWaitBudget{18 * time.Second, 18 * time.Second, true}, remaining: 18 * time.Second},
		{name: "before expiry", initial: newServerWaitBudget(true), elapsed: 30*time.Second - 1, want: serverWaitBudget{1, 1, true}, remaining: 1},
		{name: "receive boundary", initial: newServerWaitBudget(false), elapsed: 30 * time.Second, want: serverWaitBudget{}, expired: errSignalRReceiveTimeout},
		{name: "subscription boundary", initial: newServerWaitBudget(true), elapsed: 30 * time.Second, want: serverWaitBudget{pending: true}, expired: errSignalRSubscriptionTimeout},
		{name: "after expiry saturates", initial: newServerWaitBudget(true), elapsed: 30*time.Second + 1, want: serverWaitBudget{pending: true}, expired: errSignalRSubscriptionTimeout},
		{name: "ping or ignored record", initial: newServerWaitBudget(true), elapsed: 12 * time.Second, accept: true, want: serverWaitBudget{30 * time.Second, 18 * time.Second, true}, remaining: 18 * time.Second},
		{name: "partial or empty read", initial: serverWaitBudget{20 * time.Second, 10 * time.Second, true}, elapsed: 9 * time.Second, want: serverWaitBudget{11 * time.Second, time.Second, true}, remaining: time.Second},
		{name: "completion disables subscription", initial: newServerWaitBudget(true), elapsed: 29 * time.Second, accept: true, completion: true, want: serverWaitBudget{receive: 30 * time.Second}, remaining: 30 * time.Second},
		{name: "completed stays disabled", initial: serverWaitBudget{receive: 30 * time.Second}, elapsed: 29 * time.Second, want: serverWaitBudget{receive: time.Second}, remaining: time.Second},
		{name: "local work supplies zero wait", initial: serverWaitBudget{20 * time.Second, 10 * time.Second, true}, want: serverWaitBudget{20 * time.Second, 10 * time.Second, true}, remaining: 10 * time.Second},
		{name: "subscription expires despite receive resets", initial: serverWaitBudget{30 * time.Second, time.Second, true}, elapsed: time.Second, want: serverWaitBudget{29 * time.Second, 0, true}, expired: errSignalRSubscriptionTimeout},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := test.initial.wait(test.elapsed)
			if test.accept {
				got = got.accepted(test.completion)
			}
			if got != test.want || got.remaining() != test.remaining || got.expired() != test.expired {
				t.Errorf("state = %+v, remaining = %s, expired = %v; want %+v, %s, %v", got, got.remaining(), got.expired(), test.want, test.remaining, test.expired)
			}
		})
	}
}

func TestHubPingDelay(t *testing.T) {
	last := time.Unix(100, 0)
	for _, test := range []struct{ elapsed, want time.Duration }{
		{0, 15 * time.Second},
		{14 * time.Second, time.Second},
		{15*time.Second - 1, 1},
		{15 * time.Second, 0},
		{15*time.Second + 1, 0},
		{30 * time.Second, 0},
	} {
		if got := hubPingDelay(last, last.Add(test.elapsed)); got != test.want {
			t.Errorf("delay after %s = %s, want %s", test.elapsed, got, test.want)
		}
	}
}

// Synthetic message-level I/O: time advances only in the synctest bubble.
type livenessRead struct {
	contents string
	err      error
}

type livenessSocket struct {
	mu     sync.Mutex
	reads  chan livenessRead
	writes []string
	write  func(context.Context, []byte) error
}

func newLivenessSocket() *livenessSocket {
	return &livenessSocket{reads: make(chan livenessRead)}
}

func (s *livenessSocket) Read(ctx context.Context) (websocket.MessageType, []byte, error) {
	select {
	case message := <-s.reads:
		return websocket.MessageText, []byte(message.contents), message.err
	case <-ctx.Done():
		return 0, nil, ctx.Err()
	}
}

func (s *livenessSocket) Write(ctx context.Context, kind websocket.MessageType, contents []byte) error {
	if kind != websocket.MessageText {
		panic("non-text hub write")
	}
	if s.write != nil {
		if err := s.write(ctx, contents); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.writes = append(s.writes, string(contents))
	s.mu.Unlock()
	return nil
}

func (s *livenessSocket) written() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.writes)
}

func (*livenessSocket) CloseNow() error    { return nil }
func (*livenessSocket) SetReadLimit(int64) {}

func TestLivenessIdleReadExpires(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		socket := newLivenessSocket()
		connection := &signalRConnection{conn: socket}
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		started := time.Now()
		err := connection.read(ctx, func(context.Context, f1engine.WireBatch) error {
			t.Error("idle connection delivered a batch")
			return nil
		})
		if elapsed := time.Since(started); elapsed != 30*time.Second {
			t.Errorf("idle read lasted %s, want 30s", elapsed)
		}
		if err == nil || err.Error() != "SignalR receive timeout" || errors.Is(err, f1engine.ErrInvalidLiveTimingData) {
			t.Errorf("idle read = %v, want sanitized transient receive timeout", err)
		}
	})
}

func startLivenessRead(ctx context.Context, connection *signalRConnection, consume func(context.Context, f1engine.WireBatch) error) <-chan error {
	result := make(chan error, 1)
	go func() { result <- connection.read(ctx, consume) }()
	synctest.Wait()
	return result
}

func noLivenessBatch(t *testing.T) func(context.Context, f1engine.WireBatch) error {
	return func(context.Context, f1engine.WireBatch) error {
		t.Error("unexpected batch")
		return nil
	}
}

func requireLivenessRunning(t *testing.T, result <-chan error) {
	t.Helper()
	synctest.Wait()
	select {
	case err := <-result:
		t.Fatalf("read stopped early: %v", err)
	default:
	}
}

func requireLivenessResult(t *testing.T, result <-chan error, want error) {
	t.Helper()
	synctest.Wait()
	select {
	case err := <-result:
		if !errors.Is(err, want) {
			t.Fatalf("read = %v, want %v", err, want)
		}
	default:
		t.Fatal("read did not stop")
	}
}

func TestLivenessSubscribeClockAndPingEncoding(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		socket := newLivenessSocket()
		socket.write = func(context.Context, []byte) error {
			time.Sleep(4 * time.Second) // Virtual write duration, not server wait.
			return nil
		}
		connection := &signalRConnection{conn: socket}
		if err := connection.subscribe(t.Context()); err != nil {
			t.Fatal(err)
		}
		success := time.Now()
		if connection.subscribedAt != success || !reflect.DeepEqual(connection.requestedTopics, subscriptionTopics()) {
			t.Fatalf("subscription state = %+v", connection)
		}
		socket.write = nil
		time.Sleep(7 * time.Second) // Initial handoff must not restart keepalive.
		connection.pending = []byte(`{"type":3,"invocationId":"0"}` + "\x1e")
		ctx, cancel := context.WithCancel(t.Context())
		var batches []f1engine.WireBatch
		result := startLivenessRead(ctx, connection, func(_ context.Context, batch f1engine.WireBatch) error {
			batches = append(batches, batch)
			return nil
		})
		wantBatch := f1engine.WireBatch{Source: f1engine.Snapshot, RequestedTopics: subscriptionTopics(), PresentTopics: []string{}, Updates: []f1engine.WireUpdate{}}
		if !reflect.DeepEqual(batches, []f1engine.WireBatch{wantBatch}) || connection.requestedTopics != nil || connection.pending != nil {
			t.Fatal("initial pending completion or manifest was not consumed")
		}
		time.Sleep(8*time.Second - 1)
		synctest.Wait()
		if len(socket.written()) != 1 {
			t.Fatalf("ping before idle boundary: %q", socket.written())
		}
		time.Sleep(1)
		synctest.Wait()
		encoded, _ := encodeSubscribeInvocation(subscriptionTopics())
		if !reflect.DeepEqual(socket.written(), []string{string(encoded), "{\"type\":6}\x1e"}) {
			t.Fatalf("outbound messages = %q", socket.written())
		}
		// A successful ping restarts the outbound clock, without a burst.
		time.Sleep(15*time.Second - 1)
		synctest.Wait()
		if len(socket.written()) != 2 {
			t.Fatal("ping did not suppress writes until the next idle boundary")
		}
		cancel()
		requireLivenessResult(t, result, context.Canceled)
		time.Sleep(time.Minute)
		if len(socket.written()) != 2 || connection.subscribedAt != success {
			t.Fatal("writer survived read exit or changed subscription timestamp")
		}
	})
}

func TestLivenessInitialServerWait(t *testing.T) {
	for _, delay := range []time.Duration{12 * time.Second, 30 * time.Second, 31 * time.Second} {
		t.Run(delay.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				connection := &signalRConnection{conn: newLivenessSocket()}
				if err := connection.subscribe(t.Context()); err != nil {
					t.Fatal(err)
				}
				time.Sleep(delay)
				started := time.Now()
				err := connection.read(t.Context(), noLivenessBatch(t))
				if err != errSignalRSubscriptionTimeout || time.Since(started) != max(0, 30*time.Second-delay) {
					t.Fatalf("initial handoff: error = %v, remaining wait = %s", err, time.Since(started))
				}
			})
		})
	}
}

func TestLivenessAcceptedRecordsResetReceive(t *testing.T) {
	for _, record := range []string{
		"{\"type\":6}\x1e", "{\"type\":42}\x1e",
		`{"type":1,"target":"ignored"}` + "\x1e",
		`{"type":3,"invocationId":"other"}` + "\x1e",
		incrementalFeedA,
	} {
		t.Run(record, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				socket := newLivenessSocket()
				connection := &signalRConnection{conn: socket}
				var batches []f1engine.WireBatch
				result := startLivenessRead(t.Context(), connection, func(_ context.Context, batch f1engine.WireBatch) error {
					batches = append(batches, batch)
					return nil
				})
				for range 2 {
					time.Sleep(20 * time.Second)
					socket.reads <- livenessRead{contents: record}
					requireLivenessRunning(t, result)
				}
				time.Sleep(30*time.Second - 1)
				requireLivenessRunning(t, result)
				time.Sleep(1)
				requireLivenessResult(t, result, errSignalRReceiveTimeout)
				var want []f1engine.WireBatch
				if record == incrementalFeedA {
					want = []f1engine.WireBatch{incrementalWantFeed("Started", "2026-08-21T10:30:00Z"), incrementalWantFeed("Started", "2026-08-21T10:30:00Z")}
				}
				if !reflect.DeepEqual(batches, want) || len(socket.written()) != 0 || connection.requestedTopics != nil {
					t.Fatalf("batches = %#v, writes = %q, manifest = %q", batches, socket.written(), connection.requestedTopics)
				}
			})
		})
	}
}

func TestLivenessPartialAndEmptyReads(t *testing.T) {
	for _, complete := range []bool{false, true} {
		t.Run(map[bool]string{false: "no complete record", true: "completed fragments"}[complete], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				socket := newLivenessSocket()
				result := startLivenessRead(t.Context(), &signalRConnection{conn: socket}, noLivenessBatch(t))
				time.Sleep(10 * time.Second)
				socket.reads <- livenessRead{contents: `{"type":`}
				time.Sleep(10 * time.Second)
				socket.reads <- livenessRead{}
				if complete {
					socket.reads <- livenessRead{contents: "6}\x1e"}
				}
				time.Sleep(10*time.Second - 1)
				requireLivenessRunning(t, result)
				time.Sleep(1)
				if complete {
					requireLivenessRunning(t, result)
					time.Sleep(20 * time.Second)
				}
				requireLivenessResult(t, result, errSignalRReceiveTimeout)
			})
		})
	}
}

func TestLivenessSubscriptionTimeoutDespitePings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		socket := newLivenessSocket()
		connection := &signalRConnection{conn: socket}
		if err := connection.subscribe(t.Context()); err != nil {
			t.Fatal(err)
		}
		result := startLivenessRead(t.Context(), connection, noLivenessBatch(t))
		for range 5 {
			time.Sleep(5 * time.Second)
			socket.reads <- livenessRead{contents: hubPingRecord}
			requireLivenessRunning(t, result)
		}
		time.Sleep(5*time.Second - 1)
		requireLivenessRunning(t, result)
		time.Sleep(1)
		requireLivenessResult(t, result, errSignalRSubscriptionTimeout)
		if !reflect.DeepEqual(connection.requestedTopics, subscriptionTopics()) {
			t.Fatal("pings satisfied subscription completion")
		}
	})
}

func TestLivenessLocalProcessingPausesBothBudgetsButNotPings(t *testing.T) {
	for _, completion := range []bool{false, true} {
		t.Run(map[bool]string{false: "feed while subscription pending", true: "completion"}[completion], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				socket := newLivenessSocket()
				connection := &signalRConnection{conn: socket}
				if err := connection.subscribe(t.Context()); err != nil {
					t.Fatal(err)
				}
				var batches []f1engine.WireBatch
				result := startLivenessRead(t.Context(), connection, func(_ context.Context, batch f1engine.WireBatch) error {
					// Normalization and the receiver's synchronous consume execute here.
					time.Sleep(time.Minute)
					batches = append(batches, batch)
					return nil
				})
				time.Sleep(10 * time.Second)
				record := incrementalFeedA
				want := incrementalWantFeed("Started", "2026-08-21T10:30:00Z")
				if completion {
					record = `{"type":3,"invocationId":"0","result":null}` + "\x1e"
					want = f1engine.WireBatch{Source: f1engine.Snapshot, RequestedTopics: subscriptionTopics(), PresentTopics: []string{}, Updates: []f1engine.WireUpdate{}}
				}
				socket.reads <- livenessRead{contents: record}
				synctest.Wait()
				time.Sleep(time.Minute)
				requireLivenessRunning(t, result)
				if len(socket.written()) != 5 || !reflect.DeepEqual(batches, []f1engine.WireBatch{want}) {
					t.Fatalf("local work: writes = %q, batches = %#v", socket.written(), batches)
				}
				remaining, expiry := 20*time.Second, errSignalRSubscriptionTimeout
				if completion {
					remaining, expiry = 30*time.Second, errSignalRReceiveTimeout
				}
				time.Sleep(remaining - 1)
				requireLivenessRunning(t, result)
				time.Sleep(1)
				requireLivenessResult(t, result, expiry)
			})
		})
	}
}

func TestLivenessPingFailureInterruptsRead(t *testing.T) {
	for _, failure := range []string{"peer error", "write timeout", "parent cancellation"} {
		t.Run(failure, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				socket := newLivenessSocket()
				connection := &signalRConnection{conn: socket}
				if err := connection.subscribe(t.Context()); err != nil {
					t.Fatal(err)
				}
				connection.pending = []byte(`{"type":3,"invocationId":"0"}` + "\x1e")
				writeExited := false
				socket.write = func(ctx context.Context, _ []byte) error {
					defer func() { writeExited = true }()
					if failure == "peer error" {
						return websocket.CloseError{Code: websocket.StatusProtocolError, Reason: "synthetic-confidential-peer-text"}
					}
					<-ctx.Done()
					return ctx.Err()
				}
				ctx, cancel := context.WithCancelCause(t.Context())
				defer cancel(nil)
				result := startLivenessRead(ctx, connection, func(context.Context, f1engine.WireBatch) error { return nil })
				time.Sleep(15 * time.Second)
				want := "write SignalR ping failed"
				if failure != "peer error" {
					requireLivenessRunning(t, result)
					time.Sleep(5 * time.Second)
					socket.reads <- livenessRead{contents: hubPingRecord}
					if failure == "parent cancellation" {
						cancel(errors.New("synthetic-confidential-cause"))
						want = "context canceled"
					} else {
						time.Sleep(20 * time.Second)
						socket.reads <- livenessRead{contents: hubPingRecord}
						time.Sleep(5 * time.Second)
						want = "write SignalR ping: context deadline exceeded"
					}
				}
				synctest.Wait()
				select {
				case err := <-result:
					if err == nil || err.Error() != want || errors.Is(err, f1engine.ErrInvalidLiveTimingData) {
						t.Fatalf("ping failure = %v, want sanitized transient %q", err, want)
					}
					if cause := errors.Unwrap(err); cause != nil && cause != context.DeadlineExceeded {
						t.Fatalf("unexpected error cause: %v", cause)
					}
				default:
					t.Fatal("ping failure did not interrupt blocked read")
				}
				if !writeExited || len(socket.written()) != 1 {
					t.Fatal("writer not joined or failed write recorded as successful")
				}
				time.Sleep(time.Minute)
				if len(socket.written()) != 1 {
					t.Fatal("writer survived read exit")
				}
			})
		})
	}
}

func TestLivenessPingFailureCancelsActiveCallback(t *testing.T) {
	for _, timeout := range []bool{false, true} {
		t.Run(map[bool]string{false: "peer error", true: "write timeout"}[timeout], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				releaseCallback := make(chan struct{})
				defer close(releaseCallback)
				callbackCanceled := make(chan struct{})
				writerExited := make(chan struct{})
				socket := newLivenessSocket()
				connection := &signalRConnection{conn: socket}
				if err := connection.subscribe(ctx); err != nil {
					t.Fatal(err)
				}
				subscribedAt := connection.subscribedAt
				connection.pending = []byte(`{"type":3,"invocationId":"0"}` + "\x1e" + incrementalFeedA + incrementalFeedC)
				socket.write = func(writeCtx context.Context, _ []byte) error {
					defer close(writerExited)
					if timeout {
						<-writeCtx.Done()
						return writeCtx.Err()
					}
					return errors.New("synthetic-confidential-ping-error")
				}
				var batches []f1engine.WireBatch
				var callbackErr error
				result := startLivenessRead(ctx, connection, func(callbackCtx context.Context, batch f1engine.WireBatch) error {
					batches = append(batches, batch)
					if batch.Source == f1engine.Snapshot {
						return nil
					}
					<-callbackCtx.Done()
					callbackErr = callbackCtx.Err()
					close(callbackCanceled)
					<-releaseCallback
					return callbackErr
				})
				wait := 15 * time.Second
				wantError := "write SignalR ping failed"
				if timeout {
					wait = 45 * time.Second
					wantError = "write SignalR ping: context deadline exceeded"
				}
				time.Sleep(wait)
				synctest.Wait()
				select {
				case <-callbackCanceled:
				default:
					t.Fatal("ping failure did not cancel the active callback")
				}
				if callbackErr != context.Canceled || ctx.Err() != nil {
					t.Fatalf("callback error = %v, caller error = %v", callbackErr, ctx.Err())
				}
				time.Sleep(time.Minute)
				requireLivenessRunning(t, result) // Cancellation must not abandon local work.
				releaseCallback <- struct{}{}
				synctest.Wait()
				err := <-result
				if err == nil || err.Error() != wantError || errors.Is(err, f1engine.ErrInvalidLiveTimingData) {
					t.Fatalf("read after callback completion = %v, want %q", err, wantError)
				}
				var wantCause error
				if timeout {
					wantCause = context.DeadlineExceeded
				}
				if errors.Unwrap(err) != wantCause {
					t.Fatalf("error cause = %v, want %v", errors.Unwrap(err), wantCause)
				}
				select {
				case <-writerExited:
				default:
					t.Fatal("read returned before the ping writer exited")
				}
				want := []f1engine.WireBatch{
					{Source: f1engine.Snapshot, RequestedTopics: subscriptionTopics(), PresentTopics: []string{}, Updates: []f1engine.WireUpdate{}},
					incrementalWantFeed("Started", "2026-08-21T10:30:00Z"),
				}
				encoded, _ := encodeSubscribeInvocation(subscriptionTopics())
				if !reflect.DeepEqual(batches, want) || !reflect.DeepEqual(socket.written(), []string{string(encoded)}) ||
					ctx.Err() != nil || connection.pending != nil || connection.requestedTopics != nil || connection.subscribedAt != subscribedAt {
					t.Fatal("unexpected delivery, writes, caller cancellation, or connection state")
				}
			})
		})
	}
}

func TestLivenessReadExitJoinsBlockedWriter(t *testing.T) {
	consumerErr := errors.New("synthetic consumer failure")
	for _, test := range []struct {
		name, record string
		callbackErr  error
		want         error
	}{
		{"invalid record", "{\x1e", nil, f1engine.ErrInvalidLiveTimingData},
		{"source close", incrementalClose, nil, errSignalRClosed},
		{"reconnect close", "{\"type\":7,\"allowReconnect\":true}\x1e", nil, errSignalRReconnectAllowed},
		{"consumer exit", incrementalFeedA, consumerErr, consumerErr},
		{"normalization exit", incrementalFeedA, f1engine.InvalidLiveTimingData("synthetic normalization failure"), f1engine.ErrInvalidLiveTimingData},
	} {
		t.Run(test.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				socket := newLivenessSocket()
				connection := &signalRConnection{conn: socket}
				if err := connection.subscribe(t.Context()); err != nil {
					t.Fatal(err)
				}
				exited := false
				socket.write = func(ctx context.Context, _ []byte) error {
					<-ctx.Done()
					exited = true
					return ctx.Err()
				}
				result := startLivenessRead(t.Context(), connection, func(context.Context, f1engine.WireBatch) error { return test.callbackErr })
				time.Sleep(16 * time.Second)
				socket.reads <- livenessRead{contents: test.record}
				requireLivenessResult(t, result, test.want)
				if !exited || len(socket.written()) != 1 {
					t.Fatal("read returned before writer cleanup")
				}
			})
		})
	}
}

func TestLivenessFailedReadDiscardsBytesAndSanitizes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		socket := newLivenessSocket()
		connection := &signalRConnection{conn: socket, pending: []byte(incrementalFeedA)}
		var batches []f1engine.WireBatch
		result := startLivenessRead(t.Context(), connection, func(_ context.Context, batch f1engine.WireBatch) error {
			batches = append(batches, batch)
			return nil
		})
		socket.reads <- livenessRead{contents: incrementalFeedC, err: errors.New("synthetic-confidential-read-error")}
		synctest.Wait()
		err := <-result
		if err == nil || err.Error() != "read F1 live timing message failed" || errors.Unwrap(err) != nil ||
			!reflect.DeepEqual(batches, []f1engine.WireBatch{incrementalWantFeed("Started", "2026-08-21T10:30:00Z")}) {
			t.Fatalf("failed read = %v, batches = %#v", err, batches)
		}
	})
}

func TestLivenessCallerDeadlineWinsTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeoutCause(t.Context(), 30*time.Second, errors.New("synthetic-confidential-deadline-cause"))
		defer cancel()
		connection := &signalRConnection{conn: newLivenessSocket()}
		err := connection.read(ctx, noLivenessBatch(t))
		if err != context.DeadlineExceeded {
			t.Fatalf("simultaneous caller and receive deadline = %v, want canonical caller deadline", err)
		}
	})
}

func TestLivenessSuccessfulPingWriteStartsNextInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		socket := newLivenessSocket()
		first := true
		socket.write = func(context.Context, []byte) error {
			if first {
				time.Sleep(5 * time.Second)
				first = false
			}
			return nil
		}
		ctx, cancel := context.WithCancel(t.Context())
		started := time.Now()
		done := make(chan error, 1)
		go func() { done <- writeHubPings(ctx, socket, started) }()
		time.Sleep(20 * time.Second)
		synctest.Wait()
		if !reflect.DeepEqual(socket.written(), []string{hubPingRecord}) {
			t.Fatalf("first completed write = %q", socket.written())
		}
		time.Sleep(15*time.Second - 1)
		synctest.Wait()
		if len(socket.written()) != 1 {
			t.Fatal("write start, rather than successful completion, reset outbound clock")
		}
		time.Sleep(1)
		synctest.Wait()
		if !reflect.DeepEqual(socket.written(), []string{hubPingRecord, hubPingRecord}) {
			t.Fatalf("second write = %q", socket.written())
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	})
}

func TestLivenessFailedSubscriptionPreservesClockAndState(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		socket := newLivenessSocket()
		connection := &signalRConnection{conn: socket, pending: []byte("pending"), requestedTopics: []string{"existing"}, subscribedAt: time.Now()}
		before := signalRConnection{conn: socket, pending: []byte("pending"), requestedTopics: []string{"existing"}, subscribedAt: connection.subscribedAt}
		socket.write = func(context.Context, []byte) error {
			time.Sleep(5 * time.Second)
			return errors.New("synthetic-confidential-write-error")
		}
		err := connection.subscribe(t.Context())
		if err == nil || err.Error() != "write F1 topic subscription failed" || errors.Unwrap(err) != nil || !reflect.DeepEqual(*connection, before) || len(socket.written()) != 0 {
			t.Fatalf("failed subscribe = %v, state preserved = %t, writes = %q", err, reflect.DeepEqual(*connection, before), socket.written())
		}
	})
}

func TestLivenessWriteDeadlineSurvivesReadCleanup(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stopRead := context.WithCancel(t.Context())
		defer stopRead()
		socket := newLivenessSocket()
		socket.write = func(writeCtx context.Context, _ []byte) error {
			<-writeCtx.Done()
			// The real WebSocket deadline closes the transport. Force the order
			// where the reader wakes and cancels its lifetime before Write returns.
			stopRead()
			return writeCtx.Err()
		}
		started := time.Now()
		err := writeHubPings(ctx, socket, started)
		if err == nil || err.Error() != "write SignalR ping: context deadline exceeded" ||
			errors.Unwrap(err) != context.DeadlineExceeded || time.Since(started) != 45*time.Second || len(socket.written()) != 0 {
			t.Fatalf("write deadline after read cleanup = %v, elapsed = %s, writes = %q", err, time.Since(started), socket.written())
		}
	})
}

// Use the real WebSocket codec over net.Pipe so synctest owns I/O and time.
// The recorder/hijacker technique follows coder/websocket v1.8.15's
// internal/test/wstest/pipe.go; all HTTP and hub data here are synthetic.
type livenessHijacker struct {
	*httptest.ResponseRecorder
	peer net.Conn
}

func (h livenessHijacker) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return h.peer, bufio.NewReadWriter(bufio.NewReader(h.peer), bufio.NewWriter(h.peer)), nil
}

func livenessWebSocketClient(t *testing.T, serve func(*websocket.Conn)) *http.Client {
	t.Helper()
	return &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		recorder := httptest.NewRecorder()
		switch request.Method {
		case http.MethodOptions:
			http.SetCookie(recorder, &http.Cookie{Name: affinityCookieName, Value: "synthetic-affinity"})
			recorder.WriteHeader(http.StatusMethodNotAllowed)
		case http.MethodPost:
			_, _ = recorder.WriteString(`{"connectionId":"synthetic-id","connectionToken":"synthetic-token","negotiateVersion":1,"availableTransports":[{"transport":"WebSockets","transferFormats":["Text"]}]}`)
		case http.MethodGet:
			client, peer := net.Pipe()
			connection, err := websocket.Accept(livenessHijacker{recorder, peer}, request, nil)
			if err != nil {
				_ = client.Close()
				_ = peer.Close()
				return nil, err
			}
			go func() {
				defer connection.CloseNow()
				serve(connection)
			}()
			response := recorder.Result()
			response.Body = client
			return response, nil
		default:
			t.Errorf("unexpected method %s", request.Method)
		}
		return recorder.Result(), nil
	})}
}

func TestLivenessWebSocketSuccessfulReadCancellationAndControlPings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		peer := make(chan *websocket.Conn, 1)
		var pings []string
		peerDone := make(chan struct{})
		client := livenessWebSocketClient(t, func(socket *websocket.Conn) {
			defer close(peerDone)
			_, contents, err := socket.Read(t.Context())
			wantSubscribe, _ := encodeSubscribeInvocation(subscriptionTopics())
			if err != nil || string(contents) != string(wantSubscribe) {
				t.Errorf("subscribe = %q, %v", contents, err)
				return
			}
			peer <- socket
			for {
				kind, contents, err := socket.Read(t.Context())
				if err != nil {
					return
				}
				if kind != websocket.MessageText {
					t.Error("non-text outbound ping")
				}
				pings = append(pings, string(contents))
			}
		})
		socket, _, err := websocket.Dial(t.Context(), "ws://synthetic.test/hub", &websocket.DialOptions{HTTPClient: client})
		if err != nil {
			t.Fatal(err)
		}
		defer socket.CloseNow()
		connection := &signalRConnection{conn: socket}
		if err := connection.subscribe(t.Context()); err != nil {
			t.Fatal(err)
		}
		server := <-peer
		var batches []f1engine.WireBatch
		result := startLivenessRead(t.Context(), connection, func(_ context.Context, batch f1engine.WireBatch) error {
			batches = append(batches, batch)
			return nil
		})
		write := func(contents string) {
			t.Helper()
			if err := server.Write(t.Context(), websocket.MessageText, []byte(contents)); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
		}
		write(`{"type":3,"invocationId":"0"}` + "\x1e")
		time.Sleep(5 * time.Second)
		write(incrementalFeedA)
		time.Sleep(5 * time.Second)
		write(incrementalFeedC)
		// All three successful Read child contexts have now been canceled. The
		// socket must still send hub pings and answer WebSocket control pings.
		time.Sleep(10 * time.Second)
		if err := server.Ping(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Second)
		if err := server.Ping(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10*time.Second - 1)
		requireLivenessRunning(t, result)
		time.Sleep(1)
		requireLivenessResult(t, result, errSignalRReceiveTimeout)
		<-peerDone
		want := []f1engine.WireBatch{
			{Source: f1engine.Snapshot, RequestedTopics: subscriptionTopics(), PresentTopics: []string{}, Updates: []f1engine.WireUpdate{}},
			incrementalWantFeed("Started", "2026-08-21T10:30:00Z"),
			incrementalWantFeed("Finished", "2026-08-21T10:31:00Z"),
		}
		if !reflect.DeepEqual(batches, want) || !reflect.DeepEqual(pings, []string{hubPingRecord, hubPingRecord}) {
			t.Fatalf("batches = %#v, pings = %q", batches, pings)
		}
	})
}

func TestLivenessWebSocketPingWriteTimeoutClosesBlockedRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		peer := make(chan *websocket.Conn, 1)
		release := make(chan struct{})
		defer close(release)
		client := livenessWebSocketClient(t, func(socket *websocket.Conn) {
			if _, _, err := socket.Read(t.Context()); err != nil {
				t.Error(err)
				return
			}
			peer <- socket
			<-release // Deliberately never read the client's hub ping.
		})
		socket, _, err := websocket.Dial(t.Context(), "ws://synthetic.test/hub", &websocket.DialOptions{HTTPClient: client})
		if err != nil {
			t.Fatal(err)
		}
		defer socket.CloseNow()
		connection := &signalRConnection{conn: socket}
		if err := connection.subscribe(t.Context()); err != nil {
			t.Fatal(err)
		}
		server := <-peer
		connection.pending = []byte(`{"type":3,"invocationId":"0"}` + "\x1e")
		result := startLivenessRead(t.Context(), connection, func(context.Context, f1engine.WireBatch) error { return nil })
		for range 4 {
			time.Sleep(10 * time.Second)
			if err := server.Write(t.Context(), websocket.MessageText, []byte(hubPingRecord)); err != nil {
				t.Fatal(err)
			}
			requireLivenessRunning(t, result)
		}
		time.Sleep(5 * time.Second)
		synctest.Wait()
		err = <-result
		if err == nil || err.Error() != "write SignalR ping: context deadline exceeded" {
			t.Fatalf("write timeout = %v", err)
		}
	})
}
