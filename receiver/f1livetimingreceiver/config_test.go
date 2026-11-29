package f1livetimingreceiver

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"go.opentelemetry.io/collector/component"
	"go.opentelemetry.io/collector/component/componentstatus"
	"go.opentelemetry.io/collector/component/componenttest"
	"go.opentelemetry.io/collector/consumer/consumertest"
	"go.opentelemetry.io/collector/receiver/receivertest"
)

func TestValidateEndpointHostname(t *testing.T) {
	for _, field := range []struct {
		name    string
		schemes []string
	}{
		{"endpoint", []string{"ws", "wss"}},
		{"negotiate_endpoint", []string{"http", "https"}},
	} {
		for _, scheme := range field.schemes {
			for _, authority := range []string{"", ":443", ":", "[]", "[]:443"} {
				t.Run(field.name+"/"+scheme+"/"+authority, func(t *testing.T) {
					err := validateEndpoint(field.name, scheme+"://"+authority+"/signalrcore", field.schemes...)
					wantErr := field.name + " must be an absolute URL"
					if err == nil || err.Error() != wantErr {
						t.Fatalf("validateEndpoint() error = %v, want %q", err, wantErr)
					}
				})
			}
		}
	}
}

func TestConfigRejectsEmptyEndpointHostname(t *testing.T) {
	for _, authority := range []string{":443", ":", "[]", "[]:443"} {
		for _, field := range []string{"both", "endpoint", "negotiate_endpoint"} {
			t.Run(authority+"/"+field, func(t *testing.T) {
				cfg := createDefaultConfig().(*Config)
				cfg.Auth.TokenFile = "unused-token-file"
				if field != "negotiate_endpoint" {
					cfg.Endpoint = "wss://" + authority + "/private-stream-route"
				}
				if field != "endpoint" {
					cfg.NegotiateEndpoint = "https://" + authority + "/private-negotiate-route"
				}
				want := *cfg
				wantField := field
				if field == "both" {
					wantField = "endpoint"
				}
				wantErr := wantField + " must be an absolute URL"
				err := cfg.Validate()
				if err == nil || err.Error() != wantErr {
					t.Errorf("Validate() error = %v, want %q", err, wantErr)
				}
				if *cfg != want {
					t.Errorf("Validate() config = %#v, want unchanged %#v", *cfg, want)
				}
			})
		}
	}
}

func TestConfigEndpointHostnameCompatibility(t *testing.T) {
	for _, test := range []struct {
		name      string
		stream    string
		negotiate string
		wantErr   string
	}{
		{name: "DNS", stream: "wss://Example.test", negotiate: "https://example.test"},
		{name: "DNS port", stream: "wss://example.test:443", negotiate: "https://example.test:443"},
		{name: "IPv4", stream: "wss://192.0.2.1", negotiate: "https://192.0.2.1"},
		{name: "IPv4 port", stream: "wss://192.0.2.1:443", negotiate: "https://192.0.2.1:443"},
		{name: "IPv6", stream: "wss://[2001:db8::1]", negotiate: "https://[2001:db8::1]"},
		{name: "IPv6 port", stream: "wss://[2001:db8::1]:443", negotiate: "https://[2001:db8::1]:443"},
		{name: "localhost", stream: "ws://LOCALHOST", negotiate: "http://localhost"},
		{name: "localhost port", stream: "ws://localhost:8080", negotiate: "http://localhost:8080"},
		{name: "loopback IPv4", stream: "ws://127.0.0.1", negotiate: "http://127.0.0.1"},
		{name: "loopback IPv4 port", stream: "ws://127.0.0.1:8080", negotiate: "http://127.0.0.1:8080"},
		{name: "loopback IPv6", stream: "ws://[::1]", negotiate: "http://[::1]"},
		{name: "loopback IPv6 port", stream: "ws://[::1]:8080", negotiate: "http://[::1]:8080"},
		// These preserve accepted syntax, not DNS validity or network reachability.
		{name: "underscore", stream: "wss://under_score.test", negotiate: "https://under_score.test"},
		{name: "empty port", stream: "wss://example.test:", negotiate: "https://example.test:"},
		{name: "out of range port", stream: "wss://example.test:65536", negotiate: "https://example.test:65536"},
		{name: "different ports", stream: "wss://example.test:443", negotiate: "https://example.test:444", wantErr: "endpoint and negotiate_endpoint must use the same authority"},
		{name: "implicit versus explicit port", stream: "wss://example.test", negotiate: "https://example.test:443", wantErr: "endpoint and negotiate_endpoint must use the same authority"},
		{name: "different security", stream: "wss://localhost", negotiate: "http://localhost", wantErr: "endpoint and negotiate_endpoint must use matching security"},
		{name: "insecure remote", stream: "ws://example.test", negotiate: "http://example.test", wantErr: "insecure endpoints are only allowed on loopback hosts"},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := Config{
				Endpoint:          test.stream + "/signalrcore",
				NegotiateEndpoint: test.negotiate + "/signalrcore/negotiate",
				Auth:              AuthConfig{TokenFile: "unused-token-file"},
			}
			want := cfg
			err := cfg.Validate()
			if test.wantErr == "" {
				if err != nil {
					t.Errorf("Validate() error = %v", err)
				}
			} else if err == nil || err.Error() != test.wantErr {
				t.Errorf("Validate() error = %v, want %q", err, test.wantErr)
			}
			if cfg != want {
				t.Errorf("Validate() config = %#v, want unchanged %#v", cfg, want)
			}
		})
	}
}

func TestConfigValidate(t *testing.T) {
	tests := []struct {
		name      string
		mutate    func(*Config)
		wantErr   string
		forbidden string
	}{
		{
			name: "valid",
			mutate: func(cfg *Config) {
				cfg.Auth.TokenFile = "/run/secrets/f1tv-token"
			},
		},
		{
			name:    "missing token file",
			mutate:  func(*Config) {},
			wantErr: "auth.token_file",
		},
		{
			name: "invalid stream endpoint",
			mutate: func(cfg *Config) {
				cfg.Endpoint = "https://livetiming.formula1.com/signalrcore"
				cfg.Auth.TokenFile = "/run/secrets/f1tv-token"
			},
			wantErr: "unsupported scheme",
		},
		{
			name: "invalid negotiate endpoint",
			mutate: func(cfg *Config) {
				cfg.NegotiateEndpoint = "signalrcore/negotiate"
				cfg.Auth.TokenFile = "/run/secrets/f1tv-token"
			},
			wantErr: "absolute URL",
		},
		{
			name: "mismatched authorities",
			mutate: func(cfg *Config) {
				cfg.NegotiateEndpoint = "https://example.test/signalrcore/negotiate"
				cfg.Auth.TokenFile = "/run/secrets/f1tv-token"
			},
			wantErr: "same authority",
		},
		{
			name: "mismatched security",
			mutate: func(cfg *Config) {
				cfg.Endpoint = "ws://livetiming.formula1.com/signalrcore"
				cfg.Auth.TokenFile = "/run/secrets/f1tv-token"
			},
			wantErr: "matching security",
		},
		{
			name: "insecure remote endpoint",
			mutate: func(cfg *Config) {
				cfg.Endpoint = "ws://example.test/signalrcore"
				cfg.NegotiateEndpoint = "http://example.test/signalrcore/negotiate"
				cfg.Auth.TokenFile = "/run/secrets/f1tv-token"
			},
			wantErr: "loopback",
		},
		{
			name: "endpoint user information",
			mutate: func(cfg *Config) {
				cfg.Endpoint = "wss://user:secret@livetiming.formula1.com/signalrcore"
				cfg.Auth.TokenFile = "/run/secrets/f1tv-token"
			},
			wantErr:   "must not include user information",
			forbidden: "secret",
		},
		{
			name: "endpoint query parameters",
			mutate: func(cfg *Config) {
				cfg.NegotiateEndpoint = "https://livetiming.formula1.com/signalrcore/negotiate?access_token=secret"
				cfg.Auth.TokenFile = "/run/secrets/f1tv-token"
			},
			wantErr:   "must not include query parameters",
			forbidden: "secret",
		},
		{
			name: "endpoint fragment",
			mutate: func(cfg *Config) {
				cfg.Endpoint = "wss://livetiming.formula1.com/signalrcore#secret"
				cfg.Auth.TokenFile = "/run/secrets/f1tv-token"
			},
			wantErr:   "must not include a fragment",
			forbidden: "secret",
		},
		{
			name: "insecure loopback endpoint",
			mutate: func(cfg *Config) {
				cfg.Endpoint = "ws://127.0.0.1:8080/signalrcore"
				cfg.NegotiateEndpoint = "http://127.0.0.1:8080/signalrcore/negotiate"
				cfg.Auth.TokenFile = "/run/secrets/f1tv-token"
			},
		},
		{
			name: "circuit enrichment default endpoint",
			mutate: func(cfg *Config) {
				cfg.Auth.TokenFile = "/run/secrets/f1tv-token"
				cfg.CircuitEnrichment.Enabled = true
			},
		},
		{
			name: "circuit enrichment loopback endpoint",
			mutate: func(cfg *Config) {
				cfg.Auth.TokenFile = "/run/secrets/f1tv-token"
				cfg.CircuitEnrichment.Enabled = true
				cfg.CircuitEnrichment.Endpoint = "http://127.0.0.1:8080/circuits"
			},
		},
		{
			name: "circuit enrichment insecure remote endpoint",
			mutate: func(cfg *Config) {
				cfg.Auth.TokenFile = "/run/secrets/f1tv-token"
				cfg.CircuitEnrichment.Enabled = true
				cfg.CircuitEnrichment.Endpoint = "http://example.test/circuits"
			},
			wantErr: "circuit_enrichment.endpoint",
		},
		{
			name: "circuit enrichment secret query",
			mutate: func(cfg *Config) {
				cfg.Auth.TokenFile = "/run/secrets/f1tv-token"
				cfg.CircuitEnrichment.Enabled = true
				cfg.CircuitEnrichment.Endpoint = "https://example.test/circuits?token=secret"
			},
			wantErr:   "circuit_enrichment.endpoint",
			forbidden: "secret",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := createDefaultConfig().(*Config)
			test.mutate(cfg)
			err := cfg.Validate()
			if test.wantErr == "" {
				if err != nil {
					t.Fatalf("Validate() error = %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("Validate() error = %v, want containing %q", err, test.wantErr)
			}
			if test.forbidden != "" && strings.Contains(err.Error(), test.forbidden) {
				t.Errorf("Validate() error exposed forbidden value %q", test.forbidden)
			}
		})
	}
}

func TestFactoriesRejectEmptyEndpointHostname(t *testing.T) {
	for _, authority := range []string{":443", ":", "[]", "[]:443"} {
		for _, field := range []string{"endpoint", "negotiate_endpoint"} {
			t.Run(authority+"/"+field, func(t *testing.T) {
				cfg := createDefaultConfig().(*Config)
				// An unusable path needs no fixture: validation must precede Start's I/O.
				cfg.Auth.TokenFile = "\x00unused-token-file"
				cfg.NegotiateEndpoint = "https://" + authority + "/private-negotiate-route"
				if field == "endpoint" {
					cfg.Endpoint = "wss://" + authority + "/private-stream-route"
				}
				want := *cfg
				m := newReceiverMap()
				settings := receivertest.NewNopSettings(Type)
				next := consumertest.NewNop()
				traces, tracesErr := m.createTraces(t.Context(), settings, cfg, next)
				metrics, metricsErr := m.createMetrics(t.Context(), settings, cfg, next)
				logs, logsErr := m.createLogs(t.Context(), settings, cfg, next)
				for _, result := range []struct {
					name     string
					receiver component.Component
					err      error
				}{
					{"traces", traces, tracesErr},
					{"metrics", metrics, metricsErr},
					{"logs", logs, logsErr},
				} {
					wantErr := field + " must be an absolute URL"
					if result.receiver != nil || result.err == nil || result.err.Error() != wantErr {
						t.Errorf("%s factory = (%v, %v), want (nil, %q)", result.name, result.receiver, result.err, wantErr)
					}
				}
				if len(m.receivers) != 0 {
					t.Errorf("receiver cache has %d entries, want none", len(m.receivers))
				}
				if *cfg != want {
					t.Errorf("factory config = %#v, want unchanged %#v", *cfg, want)
				}
			})
		}
	}
}

func TestOptionalMissingTokenAcrossPipelines(t *testing.T) {
	f := NewFactory()
	c := f.CreateDefaultConfig().(*Config)
	if c.Auth.OptionalToken || !c.CircuitEnrichment.Enabled {
		t.Fatal("incorrect live defaults")
	}
	c.Auth.OptionalToken = true
	c.Auth.TokenFile = filepath.Join(t.TempDir(), "missing")
	set := receivertest.NewNopSettings(Type)
	tr, err := f.CreateTraces(t.Context(), set, c, consumertest.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	met, err := f.CreateMetrics(t.Context(), set, c, consumertest.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []component.Component{tr, met} {
		if err := r.Start(t.Context(), componenttest.NewNopHost()); err != nil {
			t.Fatal(err)
		}
	}
	if err := tr.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestOptionalTokenStillRejectsInvalidFiles(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("invalid token reached the preflight server")
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()

	unreadable := writeTokenFile(t, "invented-token")
	if err := os.Chmod(unreadable, 0); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name, path, want string
		optional         bool
	}{
		{"required missing", filepath.Join(t.TempDir(), "missing"), "file does not exist", false},
		{"empty", writeTokenFile(t, "\n"), "is empty", true},
		{"multiline", writeTokenFile(t, "invented-token\nanother-line"), "one line", true},
		{"directory", t.TempDir(), "auth token file", true},
		{"unreadable", unreadable, "open auth token file", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.name == "unreadable" {
				f, err := os.Open(tt.path)
				if err == nil {
					f.Close()
					t.Skip("process can read a file with mode 000")
				}
				if !errors.Is(err, os.ErrPermission) {
					t.Fatal(err)
				}
			}
			f := NewFactory()
			c := f.CreateDefaultConfig().(*Config)
			c.Auth = AuthConfig{OptionalToken: tt.optional, TokenFile: tt.path}
			c.NegotiateEndpoint = server.URL + "/negotiate"
			c.Endpoint = "ws" + strings.TrimPrefix(server.URL, "http") + "/connect"
			r, err := f.CreateTraces(t.Context(), receivertest.NewNopSettings(Type), c, consumertest.NewNop())
			if err != nil {
				t.Fatal(err)
			}
			if err := r.Start(t.Context(), componenttest.NewNopHost()); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("Start() = %v, want %q", err, tt.want)
			}
		})
	}
}

func TestFactorySharesReceiverAcrossSignals(t *testing.T) {
	var preflights atomic.Int32
	var negotiations atomic.Int32
	var webSockets atomic.Int32
	subscribed := make(chan struct{}, 2)
	wantSubscription, err := encodeSubscribeInvocation(subscriptionTopics())
	if err != nil {
		t.Fatalf("encodeSubscribeInvocation() error = %v", err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.Method {
		case http.MethodOptions:
			preflights.Add(1)
			http.SetCookie(writer, &http.Cookie{Name: affinityCookieName, Value: "initial-affinity-token"})
			writer.WriteHeader(http.StatusMethodNotAllowed)
		case http.MethodPost:
			negotiations.Add(1)
			if got := request.URL.Query().Get("negotiateVersion"); got != "1" {
				t.Errorf("negotiateVersion = %q, want 1", got)
			}
			if got := request.Header.Get("Authorization"); got != "Bearer subscription-token" {
				t.Errorf("negotiation Authorization header = %q", got)
			}
			if got := request.Header.Get("Cookie"); got != affinityCookieName+"=initial-affinity-token" {
				t.Errorf("negotiation Cookie header = %q", got)
			}
			http.SetCookie(writer, &http.Cookie{Name: affinityCookieName, Value: "refreshed-affinity-token"})
			http.SetCookie(writer, &http.Cookie{Name: "AWSALB", Value: "load-balancer-token"})
			writer.Header().Set("Content-Type", "application/json")
			_, _ = writer.Write([]byte(`{
				"connectionId":"public-id",
				"connectionToken":"connection-token",
				"negotiateVersion":1,
				"availableTransports":[{"transport":"WebSockets","transferFormats":["Text"]}]
			}`))
		case http.MethodGet:
			webSockets.Add(1)
			if got := request.URL.Query().Get("id"); got != "connection-token" {
				t.Errorf("WebSocket id = %q", got)
			}
			if got := request.URL.Query().Get("access_token"); got != "" {
				t.Errorf("WebSocket access_token query = %q, want empty", got)
			}
			if got := request.Header.Get("Authorization"); got != "Bearer subscription-token" {
				t.Errorf("WebSocket Authorization header = %q", got)
			}
			cookie := request.Header.Get("Cookie")
			if !strings.Contains(cookie, affinityCookieName+"=refreshed-affinity-token") ||
				!strings.Contains(cookie, "AWSALB=load-balancer-token") {
				t.Errorf("WebSocket Cookie header = %q", cookie)
			}
			if strings.Contains(cookie, "initial-affinity-token") {
				t.Errorf("WebSocket Cookie header retained stale affinity: %q", cookie)
			}

			connection, err := websocket.Accept(writer, request, nil)
			if err != nil {
				t.Errorf("Accept() error = %v", err)
				return
			}
			defer connection.CloseNow()
			messageType, contents, err := connection.Read(context.Background())
			if err != nil {
				t.Errorf("Read() handshake error = %v", err)
				return
			}
			if messageType != websocket.MessageText || string(contents) != handshakeRequest {
				t.Errorf("handshake request = %q", contents)
				return
			}
			if err := connection.Write(context.Background(), websocket.MessageText, []byte("{")); err != nil {
				t.Errorf("Write() handshake error = %v", err)
				return
			}
			if err := connection.Write(
				context.Background(),
				websocket.MessageText,
				[]byte("}\x1e{\"type\":6}\x1e"),
			); err != nil {
				t.Errorf("Write() handshake completion error = %v", err)
				return
			}
			readCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			messageType, contents, err = connection.Read(readCtx)
			if err != nil {
				t.Errorf("Read() subscription error = %v", err)
				return
			}
			if messageType != websocket.MessageText || !bytes.Equal(contents, wantSubscription) {
				t.Errorf("subscription request = %q", contents)
				return
			}
			subscribed <- struct{}{}
			_, _, _ = connection.Read(readCtx)
		default:
			t.Errorf("unexpected request method %s", request.Method)
			writer.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(server.Close)

	factory := NewFactory()
	config := factory.CreateDefaultConfig().(*Config)
	config.Auth.TokenFile = filepath.Join(t.TempDir(), "f1tv-token")
	config.Endpoint = "ws" + strings.TrimPrefix(server.URL, "http") + "/signalrcore"
	config.NegotiateEndpoint = server.URL + "/signalrcore/negotiate"
	settings := receivertest.NewNopSettings(Type)
	next := consumertest.NewNop()

	traces, err := factory.CreateTraces(context.Background(), settings, config, next)
	if err != nil {
		t.Fatalf("CreateTraces() error = %v", err)
	}
	metrics, err := factory.CreateMetrics(context.Background(), settings, config, next)
	if err != nil {
		t.Fatalf("CreateMetrics() error = %v", err)
	}
	logs, err := factory.CreateLogs(context.Background(), settings, config, next)
	if err != nil {
		t.Fatalf("CreateLogs() error = %v", err)
	}

	shared := traces.(*sharedReceiver)
	if metrics.(*sharedReceiver) != shared || logs.(*sharedReceiver) != shared {
		t.Fatal("factory created more than one receiver for the same config")
	}

	ctx := context.Background()
	host := componenttest.NewNopHost()
	if err := os.WriteFile(config.Auth.TokenFile, []byte("subscription-token"), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	if err := traces.Start(ctx, host); err != nil {
		t.Fatalf("Start() error = %v", err)
	}
	select {
	case <-subscribed:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for subscription")
	}
	if err := metrics.Start(ctx, host); err != nil {
		t.Fatalf("second Start() error = %v", err)
	}
	if got := preflights.Load(); got != 1 {
		t.Fatalf("preflight count = %d, want 1", got)
	}
	if got := negotiations.Load(); got != 1 {
		t.Fatalf("negotiation count = %d, want 1", got)
	}
	if got := webSockets.Load(); got != 1 {
		t.Fatalf("WebSocket count = %d, want 1", got)
	}
	if err := logs.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown() error = %v", err)
	}

	recreated, err := factory.CreateLogs(ctx, settings, config, next)
	if err != nil {
		t.Fatalf("CreateLogs() after shutdown error = %v", err)
	}
	if recreated.(*sharedReceiver) == shared {
		t.Fatal("factory reused a shutdown receiver")
	}
	if err := recreated.Start(ctx, host); err != nil {
		t.Fatalf("recreated Start() error = %v", err)
	}
	select {
	case <-subscribed:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for recreated subscription")
	}
	if got := preflights.Load(); got != 2 {
		t.Fatalf("preflight count after recreated Start() = %d, want 2", got)
	}
	if got := negotiations.Load(); got != 2 {
		t.Fatalf("negotiation count after recreated Start() = %d, want 2", got)
	}
	if got := webSockets.Load(); got != 2 {
		t.Fatalf("WebSocket count after recreated Start() = %d, want 2", got)
	}
	if err := recreated.Shutdown(ctx); err != nil {
		t.Fatalf("recreated Shutdown() error = %v", err)
	}
}

func TestSharedReceiverReportsPermanentStatusToEverySignalHost(t *testing.T) {
	server := newConnectionTestServer(t, func(connection *websocket.Conn) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()

		_, _, _ = connection.Read(ctx)
		_ = connection.Write(ctx, websocket.MessageText, []byte("{}\x1e"))
		_, _, _ = connection.Read(ctx)
		_ = connection.Write(ctx, websocket.MessageText, []byte(
			`{"type":3,"invocationId":"0","result":"invalid-snapshot"}`+"\x1e",
		))
	})

	factory := NewFactory()
	config := connectionTestConfig(t, server.URL)
	settings := receivertest.NewNopSettings(Type)
	next := consumertest.NewNop()
	traces, err := factory.CreateTraces(context.Background(), settings, config, next)
	if err != nil {
		t.Fatalf("CreateTraces() error = %v", err)
	}
	metrics, err := factory.CreateMetrics(context.Background(), settings, config, next)
	if err != nil {
		t.Fatalf("CreateMetrics() error = %v", err)
	}
	logs, err := factory.CreateLogs(context.Background(), settings, config, next)
	if err != nil {
		t.Fatalf("CreateLogs() error = %v", err)
	}

	hosts := []*statusHost{
		{events: make(chan *componentstatus.Event, 1)},
		{events: make(chan *componentstatus.Event, 1)},
		{events: make(chan *componentstatus.Event, 1)},
	}
	if err := traces.Start(context.Background(), hosts[0]); err != nil {
		t.Fatalf("traces Start() error = %v", err)
	}
	requireAwaitingInput(t, hosts[0])
	shared := traces.(*sharedReceiver)
	select {
	case <-shared.receiver.done:
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for shared receiver to stop")
	}
	if err := metrics.Start(context.Background(), hosts[1]); err != nil {
		t.Fatalf("metrics Start() error = %v", err)
	}
	if err := logs.Start(context.Background(), hosts[2]); err != nil {
		t.Fatalf("logs Start() error = %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = logs.Shutdown(ctx)
	})

	for index, host := range hosts {
		select {
		case event := <-host.events:
			if event.Status() != componentstatus.StatusPermanentError {
				t.Errorf("host %d status = %s, want permanent error", index, event.Status())
			}
		case <-time.After(time.Second):
			t.Errorf("host %d did not receive permanent status", index)
		}
	}
}
