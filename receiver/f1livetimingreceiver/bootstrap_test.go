package f1livetimingreceiver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/CtrlSpice/bargeboard/internal/f1engine"
	"github.com/coder/websocket"
	"go.opentelemetry.io/collector/component/componentstatus"
	"go.opentelemetry.io/collector/receiver/receivertest"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

func TestBootstrapConnection(t *testing.T) {
	const token = "secret-subscription-token"

	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method != http.MethodOptions {
			t.Errorf("request method = %s, want OPTIONS", request.Method)
		}
		if got := request.Header.Get("Authorization"); got != "" {
			t.Errorf("preflight Authorization header = %q, want empty", got)
		}
		http.SetCookie(writer, &http.Cookie{Name: affinityCookieName, Value: "affinity-token"})
		writer.WriteHeader(http.StatusMethodNotAllowed)
	}))
	t.Cleanup(server.Close)

	cfg := createDefaultConfig().(*Config)
	cfg.Auth.TokenFile = writeTokenFile(t, token+"\n")
	cfg.NegotiateEndpoint = server.URL

	credentials, err := bootstrapConnection(context.Background(), server.Client(), cfg)
	if err != nil {
		t.Fatalf("bootstrapConnection() error = %v", err)
	}
	if got := credentials.headers().Get("Authorization"); got != "Bearer "+token {
		t.Errorf("Authorization header = %q", got)
	}
	if got := credentials.headers().Get("Cookie"); got != affinityCookieName+"=affinity-token" {
		t.Errorf("Cookie header = %q", got)
	}
}

func TestBootstrapConnectionRejectsInvalidPreflight(t *testing.T) {
	tests := []struct {
		name    string
		handler http.HandlerFunc
		wantErr string
	}{
		{
			name: "failed response",
			handler: func(writer http.ResponseWriter, _ *http.Request) {
				writer.WriteHeader(http.StatusUnauthorized)
			},
			wantErr: "HTTP 401",
		},
		{
			name: "missing affinity cookie",
			handler: func(writer http.ResponseWriter, _ *http.Request) {
				writer.WriteHeader(http.StatusNoContent)
			},
			wantErr: affinityCookieName,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(test.handler)
			t.Cleanup(server.Close)

			cfg := createDefaultConfig().(*Config)
			cfg.Auth.TokenFile = writeTokenFile(t, "subscription-token")
			cfg.NegotiateEndpoint = server.URL

			_, err := bootstrapConnection(context.Background(), server.Client(), cfg)
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("bootstrapConnection() error = %v, want containing %q", err, test.wantErr)
			}
			if test.name == "failed response" {
				if failure := asSetupHTTPError(err); failure == nil || *failure != (setupHTTPError{stage: stagePreflight, status: 401}) {
					t.Errorf("bootstrapConnection() HTTP failure = %#v", failure)
				}
			} else if !errors.Is(err, f1engine.ErrInvalidLiveTimingData) {
				t.Errorf("bootstrapConnection() error does not wrap errInvalidLiveTimingData")
			}
		})
	}
}

func TestBootstrapConnectionUsesOnlyPreflightHeaders(t *testing.T) {
	for _, test := range []struct {
		name       string
		cookie     bool
		contextErr error
		wantErr    string
	}{
		{name: "cookie on 405", cookie: true},
		{name: "missing cookie", wantErr: "negotiation preflight returned HTTP 405"},
		{name: "canceled with cookie", cookie: true, contextErr: context.Canceled, wantErr: "perform negotiation preflight: context canceled"},
		{name: "canceled without cookie", contextErr: context.Canceled, wantErr: "perform negotiation preflight: context canceled"},
		{name: "deadline with cookie", cookie: true, contextErr: context.DeadlineExceeded, wantErr: "perform negotiation preflight: context deadline exceeded"},
		{name: "deadline without cookie", contextErr: context.DeadlineExceeded, wantErr: "perform negotiation preflight: context deadline exceeded"},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(context.Background())
			defer cancel(nil)
			if test.contextErr == context.DeadlineExceeded {
				var stop context.CancelFunc
				ctx, stop = context.WithDeadlineCause(ctx, time.Unix(1, 0), errors.New("synthetic-confidential-cause"))
				defer stop()
			}
			body := &preflightTestBody{}
			client := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
				if test.contextErr == context.Canceled {
					cancel(errors.New("synthetic-confidential-cause"))
				}
				header := make(http.Header)
				if test.cookie {
					header.Set("Set-Cookie", "AWSALBCORS=affinity-token")
				}
				return &http.Response{StatusCode: http.StatusMethodNotAllowed, Header: header, Body: body}, nil
			})}
			cfg := connectionTestConfig(t, "http://example.test")
			got, err := bootstrapConnection(ctx, client, cfg)
			want := connectionCredentials{}
			if test.wantErr == "" {
				want = connectionCredentials{token: "subscription-token", affinityCookie: &http.Cookie{
					Name: affinityCookieName, Value: "affinity-token", Raw: "AWSALBCORS=affinity-token",
				}}
				if err != nil {
					t.Errorf("bootstrapConnection() error = %v", err)
				}
			} else {
				if err == nil || err.Error() != test.wantErr {
					t.Errorf("bootstrapConnection() error = %v, want %q", err, test.wantErr)
				}
				wantClass := test.contextErr
				if wantClass == nil {
					if failure := asSetupHTTPError(err); failure == nil || *failure != (setupHTTPError{stage: stagePreflight, status: 405}) {
						t.Errorf("HTTP failure = %#v", failure)
					}
				} else if !errors.Is(err, wantClass) {
					t.Errorf("bootstrapConnection() error = %v, want classification %v", err, wantClass)
				}
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("bootstrapConnection() credentials = %#v, want %#v", got, want)
			}
			if *body != (preflightTestBody{closes: 1}) {
				t.Errorf("preflight body operations = %+v, want zero reads and one close", *body)
			}
		})
	}
}

func TestBootstrapConnectionDoesNotWaitForPreflightBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		http.SetCookie(writer, &http.Cookie{Name: affinityCookieName, Value: "affinity-token"})
		writer.WriteHeader(http.StatusMethodNotAllowed)
		writer.(http.Flusher).Flush()
		<-request.Context().Done()
	}))
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	got, err := bootstrapConnection(ctx, server.Client(), connectionTestConfig(t, server.URL))
	want := connectionCredentials{token: "subscription-token", affinityCookie: &http.Cookie{
		Name: affinityCookieName, Value: "affinity-token", Raw: "AWSALBCORS=affinity-token",
	}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("bootstrapConnection() = (%#v, %v), want (%#v, nil)", got, err, want)
	}
	if err := ctx.Err(); err != nil {
		t.Errorf("bootstrapConnection() waited for the stalled body until %v", err)
	}
}

type preflightTestBody struct {
	reads  int
	closes int
}

func (body *preflightTestBody) Read([]byte) (int, error) {
	body.reads++
	return 0, errors.New("synthetic-confidential-body-error")
}

func (body *preflightTestBody) Close() error {
	body.closes++
	return errors.New("synthetic-confidential-close-error")
}

func TestParseToken(t *testing.T) {
	tests := []struct {
		name     string
		contents string
		want     string
		wantErr  string
	}{
		{name: "raw token", contents: "subscription-token", want: "subscription-token"},
		{name: "surrounding whitespace", contents: " \nsubscription-token\r\n", want: "subscription-token"},
		{name: "empty", contents: " \n", wantErr: "empty"},
		{name: "multiline", contents: "invented-token\nanother-line", wantErr: "one line"},
		{name: "too large", contents: strings.Repeat("x", maxTokenFileSize+1), wantErr: "exceeds"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := parseToken([]byte(test.contents))
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("parseToken() error = %v, want containing %q", err, test.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseToken() error = %v", err)
			}
			if got != test.want {
				t.Errorf("parseToken() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestCredentialsFromPreflight(t *testing.T) {
	tests := []struct {
		name       string
		statusCode int
		cookies    []*http.Cookie
		wantErr    string
	}{
		{
			name:       "successful response with affinity cookie",
			statusCode: http.StatusNoContent,
			cookies:    []*http.Cookie{{Name: affinityCookieName, Value: "affinity-token"}},
		},
		{
			name:       "failed response with affinity cookie",
			statusCode: http.StatusMethodNotAllowed,
			cookies:    []*http.Cookie{{Name: affinityCookieName, Value: "affinity-token"}},
		},
		{
			name:       "successful response without affinity cookie",
			statusCode: http.StatusNoContent,
			cookies:    []*http.Cookie{{Name: "other", Value: "cookie"}},
			wantErr:    affinityCookieName,
		},
		{
			name:       "failed response without affinity cookie",
			statusCode: http.StatusMethodNotAllowed,
			wantErr:    "HTTP 405",
		},
		{
			name:       "empty affinity cookie",
			statusCode: http.StatusNoContent,
			cookies:    []*http.Cookie{{Name: affinityCookieName}},
			wantErr:    affinityCookieName,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			credentials, err := credentialsFromPreflight(
				"subscription-token",
				test.statusCode,
				test.cookies,
			)
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("credentialsFromPreflight() error = %v, want containing %q", err, test.wantErr)
				}
				if test.statusCode == http.StatusMethodNotAllowed {
					if failure := asSetupHTTPError(err); failure == nil || *failure != (setupHTTPError{stage: stagePreflight, status: 405}) {
						t.Errorf("HTTP failure = %#v", failure)
					}
				} else if !errors.Is(err, f1engine.ErrInvalidLiveTimingData) {
					t.Errorf("credentialsFromPreflight() error does not wrap errInvalidLiveTimingData")
				}
				return
			}
			if err != nil {
				t.Fatalf("credentialsFromPreflight() error = %v", err)
			}
			if got := credentials.headers().Get("Cookie"); got != affinityCookieName+"=affinity-token" {
				t.Errorf("Cookie header = %q", got)
			}
		})
	}
}

func TestConnectionCredentialsAreRedacted(t *testing.T) {
	credentials := connectionCredentials{
		token:          "secret-subscription-token",
		affinityCookie: &http.Cookie{Name: affinityCookieName, Value: "secret-affinity-token"},
	}
	for _, format := range []string{"%v", "%+v", "%#v"} {
		got := fmt.Sprintf(format, credentials)
		if strings.Contains(got, "secret") {
			t.Errorf("Sprintf(%q) exposed credentials: %q", format, got)
		}
	}
}

func TestConnectionCredentialsHeadersReturnsFreshValue(t *testing.T) {
	credentials := connectionCredentials{
		token:          "subscription-token",
		affinityCookie: &http.Cookie{Name: affinityCookieName, Value: "affinity-token"},
	}

	first := credentials.headers()
	first.Set("Authorization", "changed")
	if got := credentials.headers().Get("Authorization"); got != "Bearer subscription-token" {
		t.Errorf("Authorization header = %q", got)
	}
}

func TestCredentialsFromPreflightCopiesAffinityCookie(t *testing.T) {
	cookie := &http.Cookie{Name: affinityCookieName, Value: "affinity-token"}
	credentials, err := credentialsFromPreflight(
		"subscription-token",
		http.StatusNoContent,
		[]*http.Cookie{cookie},
	)
	if err != nil {
		t.Fatalf("credentialsFromPreflight() error = %v", err)
	}

	cookie.Value = "changed"
	if got := credentials.headers().Get("Cookie"); got != affinityCookieName+"=affinity-token" {
		t.Errorf("Cookie header after input mutation = %q", got)
	}
}

func writeTokenFile(t *testing.T, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "f1tv-token")
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatalf("WriteFile() error = %v", err)
	}
	return path
}

func TestHTTPRejectedNegotiationBodyIsUnread(t *testing.T) {
	for _, status := range []int{301, 401, 403, 404, 408, 429, 500, 502, 503, 504} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			body := &preflightTestBody{}
			client := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: status, Header: make(http.Header), Body: body}, nil
			})}
			got, cookies, err := negotiate(context.Background(), client, "https://synthetic.test/private-route", connectionCredentials{}, nil)
			if err == nil || got != (negotiation{}) || cookies != nil {
				t.Fatalf("negotiation = %#v, %v, %v", got, cookies, err)
			}
			if *body != (preflightTestBody{closes: 1}) {
				t.Fatalf("body operations = %+v; want zero reads and one close", body)
			}
		})
	}
}

func TestHTTPStageStatusMatrix(t *testing.T) {
	var success []int
	for status := 200; status <= 299; status++ {
		success = append(success, status)
	}
	// These rows encode the approved stage table, independently of the
	// classifier's stage/status branching. Every unlisted response is terminal.
	for _, contract := range []struct {
		stage, errorStage setupStage
		accepted, retry   []int
	}{
		{stage: 0},
		{stage: stagePreflight, errorStage: stagePreflight, accepted: success, retry: []int{408, 429, 500, 502, 503, 504}},
		{stage: stageNegotiate, errorStage: stageNegotiate, accepted: success, retry: []int{408, 429, 500, 502, 503, 504}},
		{stage: stageUpgrade, errorStage: stageUpgrade, accepted: []int{101}, retry: []int{404, 408, 429, 500, 502, 503, 504}},
		{stage: 255},
	} {
		expected := make(map[int]httpDisposition)
		for _, status := range contract.accepted {
			expected[status] = httpAccept
		}
		for _, status := range contract.retry {
			expected[status] = httpRetry
		}
		for status := 100; status <= 999; status++ {
			want, listed := expected[status]
			if !listed {
				want = httpStop
			}
			if got := classifySetupHTTP(contract.stage, status); got != want {
				t.Fatalf("stage %d HTTP %d = %d, want %d", contract.stage, status, got, want)
			}
			if want != httpAccept {
				now := time.Unix(100, 0)
				got := setupHTTPFailure(contract.stage, status, "60", now)
				wantError := setupHTTPError{stage: contract.errorStage, status: status}
				if want == httpRetry {
					wantError.retryAt = now.Add(time.Minute)
				}
				if *got != wantError || got.permanent() != (want == httpStop) || errors.Is(got, f1engine.ErrInvalidLiveTimingData) {
					t.Fatalf("HTTP failure = %#v, want %#v", got, wantError)
				}
			}
		}
	}
	for _, status := range []int{-1, 0, 99, 1000, math.MaxInt} {
		if got := setupHTTPFailure(255, status, "60", time.Unix(1, 0)); *got != (setupHTTPError{}) || !got.permanent() {
			t.Fatalf("unbounded failure = %#v", got)
		}
	}
}

func TestHTTPPreflightCookieFirstMatrix(t *testing.T) {
	for status := 100; status <= 599; status++ {
		for _, cookie := range []bool{false, true} {
			cookies := []*http.Cookie{nil, {Name: "other", Value: "private"}, {Name: affinityCookieName}}
			want := connectionCredentials{}
			if cookie {
				cookies = append(cookies, &http.Cookie{Name: affinityCookieName, Value: "private"})
				want = connectionCredentials{token: "private", affinityCookie: &http.Cookie{Name: affinityCookieName, Value: "private"}}
			}
			got, err := credentialsFromPreflight("private", status, cookies)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("HTTP %d cookie=%v credentials mismatch", status, cookie)
			}
			if cookie {
				if err != nil {
					t.Fatal(err)
				}
			} else if status >= 200 && status < 300 {
				if !errors.Is(err, f1engine.ErrInvalidLiveTimingData) || asSetupHTTPError(err) != nil {
					t.Fatalf("HTTP %d = %v", status, err)
				}
			} else if failure := asSetupHTTPError(err); failure == nil || *failure != (setupHTTPError{stage: stagePreflight, status: status}) {
				t.Fatalf("HTTP %d = %v", status, err)
			}
		}
	}
}

func TestHTTPRetryAfter(t *testing.T) {
	now := time.Date(2026, 9, 14, 12, 0, 0, 500000000, time.UTC)
	for _, test := range []struct {
		value string
		delay time.Duration
	}{
		{"0", 0}, {"000", 0}, {"1", time.Second}, {"00042", 42 * time.Second}, {" \t60\t ", time.Minute},
		{"9223372036", 9223372036 * time.Second},
		{"Mon, 14 Sep 2026 12:01:00 GMT", 59500 * time.Millisecond},
		{"Monday, 14-Sep-26 12:01:00 GMT", 59500 * time.Millisecond},
		{"Mon Sep 14 12:01:00 2026", 59500 * time.Millisecond},
		{" \tMon, 14 Sep 2026 12:01:00 GMT\t ", 59500 * time.Millisecond},
		{"Mon, 14 Sep 2026 12:00:00 GMT", 0}, {"Sun, 13 Sep 2026 12:01:00 GMT", 0},
		{"", 0}, {" \t", 0}, {"-1", 0}, {"+1", 0}, {"1.5", 0}, {"1e2", 0}, {"１", 0}, {"١", 0},
		{"1 2", 0}, {"1\n", 0}, {"\u00a01", 0}, {"1, 2", 0}, {"private-hint", 0},
		{"9223372037", 0}, {"18446744073709551616", 0}, {strings.Repeat("9", 100), 0},
		{"Fri, 31 Dec 9999 23:59:59 GMT", 0}, {"Mon, 99 Sep 2026 12:01:00 GMT", 0},
	} {
		t.Run(test.value, func(t *testing.T) {
			want := time.Time{}
			if test.delay > 0 {
				want = now.Add(test.delay)
			}
			if got := retryAfterDeadline(test.value, now); got != want {
				t.Fatalf("deadline = %v, want %v", got, want)
			}
		})
	}
	// Supplied process time must survive as a value, not just an equal wall time.
	monotonic := time.Now()
	if got := retryAfterDeadline("60", monotonic); got != monotonic.Add(time.Minute) {
		t.Fatalf("monotonic seconds = %v", got)
	}
	date := monotonic.Add(time.Minute).UTC().Truncate(time.Second)
	if got := retryAfterDeadline(date.Format(http.TimeFormat), monotonic); got != monotonic.Add(date.Sub(monotonic)) {
		t.Fatalf("monotonic date = %v", got)
	}
	// HTTP dates have second precision, but their distance from the supplied
	// observation may be exactly MaxInt64 nanoseconds, or overflow by just one.
	limit := date.Add(-time.Duration(math.MaxInt64))
	if got := retryAfterDeadline(date.Format(http.TimeFormat), limit); got != limit.Add(time.Duration(math.MaxInt64)) {
		t.Fatalf("exact duration limit = %v", got)
	}
	if got := retryAfterDeadline(date.Format(http.TimeFormat), limit.Add(-1)); !got.IsZero() {
		t.Fatalf("date overflow was accepted: %v", got)
	}
}

func TestHTTPErrorIsOpaqueAndExtractable(t *testing.T) {
	failure := setupHTTPFailure(stageUpgrade, 404, "private-hint", time.Unix(1, 0))
	for _, value := range []any{failure, *failure} {
		for _, format := range []string{"%v", "%+v", "%#v"} {
			if got := fmt.Sprintf(format, value); got != "SignalR WebSocket upgrade returned HTTP 404" {
				t.Fatalf("formatted error = %q", got)
			}
		}
	}
	if got := asSetupHTTPError(fmt.Errorf("bounded wrapper: %w", failure)); got != failure || errors.Unwrap(got) != nil {
		t.Fatalf("error chain = %#v", got)
	}
	if asSetupHTTPError(errors.New("other")) != nil || asSetupHTTPError(nil) != nil {
		t.Fatal("non-HTTP error extracted")
	}
}

func TestHTTPErrorPreservesPointerIdentity(t *testing.T) {
	failure := setupHTTPFailure(stageNegotiate, http.StatusServiceUnavailable, "60", time.Unix(100, 0))
	wrapped := fmt.Errorf("bounded wrapper: %w", failure)
	if !errors.Is(wrapped, failure) || errors.Unwrap(wrapped) != failure || asSetupHTTPError(wrapped) != failure {
		t.Fatalf("wrapped HTTP error lost pointer identity: %v", wrapped)
	}
	if errors.Is(wrapped, setupHTTPFailure(stageNegotiate, http.StatusServiceUnavailable, "60", time.Unix(100, 0))) {
		t.Fatal("distinct HTTP failures share error identity")
	}
	if _, ok := any(*failure).(error); ok {
		t.Fatal("a copied HTTP failure can enter an error chain without pointer identity")
	}
	if got, want := *failure, (setupHTTPError{
		stage: stageNegotiate, status: http.StatusServiceUnavailable, retryAt: time.Unix(160, 0),
	}); got != want {
		t.Fatalf("wrapping changed HTTP metadata: got %#v, want %#v", got, want)
	}
}

func TestHTTPRetryAfterRejectsMonotonicDeadlineOverflow(t *testing.T) {
	// Obtain a monotonic value, then place its reading above the sub-second
	// headroom left by the largest representable whole-second duration.
	now := time.Now().Add(time.Hour)
	if now == now.Round(0) {
		t.Fatal("the supported native clock did not supply a monotonic reading")
	}
	for _, value := range []string{
		"9223372036",
		now.Add(time.Duration(math.MaxInt64)).UTC().Format(http.TimeFormat),
	} {
		if got := retryAfterDeadline(value, now); !got.IsZero() {
			t.Fatalf("accepted a hint that loses the process clock: %v", got)
		}
	}
	if got := retryAfterDeadline("3600", now); got != now.Add(time.Hour) || got == got.Round(0) {
		t.Fatalf("ordinary retry deadline lost its monotonic reading: %v", got)
	}
}

func TestOperationalHTTPDeadlineFloor(t *testing.T) {
	at := time.Unix(100, 0)
	before := operationalState{started: at.Add(-time.Hour), outage: true, outageStarted: at.Add(-time.Minute), attempts: 3, outages: 1, updates: 2, ready: true}
	for _, notBefore := range []time.Time{{}, at.Add(-time.Second), at.Add(time.Second), at.Add(30 * time.Second), at.Add(time.Hour)} {
		want := before
		want.retryAt = at.Add(30 * time.Second)
		if notBefore.After(want.retryAt) {
			want.retryAt = notBefore
		}
		got, notice := reduceOperational(before, operationalInput{event: opSchedule, at: at, delay: 30 * time.Second, notBefore: notBefore})
		if got != want || notice != noticeProgress {
			t.Fatalf("schedule = %+v / %v, want %+v", got, notice, want)
		}
	}
	want := before
	want.stopped = true
	got, notice := reduceOperational(before, operationalInput{event: opSetupStopped, at: at, setupStage: stageNegotiate, httpStatus: 401})
	if got != want || notice != noticeSetupStopped {
		t.Fatalf("terminal = %+v / %v, want %+v", got, notice, want)
	}
	for _, event := range []operationalEvent{opConnected, opBatch, opSchedule, opAttempt, opSetupStopped} {
		if after, notice := reduceOperational(got, operationalInput{event: event, at: at, updates: 5}); after != got || notice != noticeNone {
			t.Fatal("stopped state changed")
		}
	}
}

func TestOperationalHTTPStopClearsConnectionAndSchedule(t *testing.T) {
	at := time.Unix(100, 0)
	for _, outage := range []bool{false, true} {
		before := operationalState{started: at.Add(-time.Hour), lastUpdate: at.Add(-time.Minute), retryAt: at.Add(time.Hour),
			connection: true, subscription: true, connectionData: true, ready: true, attempts: 5, updates: 3, recoveries: 2, outages: 2,
			consumerFailures: 1, closedOutageDuration: time.Minute}
		if outage {
			before.outage, before.outageStarted, before.outages = true, at.Add(-time.Second), 3
		}
		want := before
		want.connection, want.subscription, want.connectionData, want.retryAt = false, false, false, time.Time{}
		want.stopped, want.outage, want.outages = true, true, 3
		if !outage {
			want.outageStarted = at
		}
		got, notice := reduceOperational(before, operationalInput{event: opSetupStopped, at: at, setupStage: stageUpgrade, httpStatus: 403})
		if got != want || notice != noticeSetupStopped {
			t.Fatalf("stop=%+v / %v, want %+v", got, notice, want)
		}
	}
}

func TestHTTPRedirectClassificationBeforeLocationParsing(t *testing.T) {
	for _, stage := range []setupStage{stagePreflight, stageNegotiate} {
		for _, location := range []string{"%", "http://[::1", "https://private.test/redirect", ""} {
			t.Run(fmt.Sprintf("%s/%q", stage, location), func(t *testing.T) {
				body := &preflightTestBody{}
				header := http.Header{"Retry-After": {"60"}, "X-Private": {"private-header"}}
				if location != "" {
					header.Set("Location", location)
				}
				wantHeader := header.Clone()
				response := &http.Response{StatusCode: 302, Header: header, Body: body}
				wantResponse := *response
				calls, redirects := 0, 0
				client := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
					calls++
					return response, nil
				}), CheckRedirect: func(*http.Request, []*http.Request) error { redirects++; return http.ErrUseLastResponse }}
				var err error
				if stage == stagePreflight {
					var credentials connectionCredentials
					credentials, err = bootstrapConnection(t.Context(), client, connectionTestConfig(t, "http://synthetic.test/private-route"))
					if !reflect.DeepEqual(credentials, connectionCredentials{}) {
						t.Fatal("rejected preflight returned credentials")
					}
				} else {
					var result negotiation
					var cookies []*http.Cookie
					result, cookies, err = negotiate(t.Context(), client, "http://synthetic.test/private-route", connectionCredentials{}, nil)
					if result != (negotiation{}) || cookies != nil {
						t.Fatal("rejected negotiation returned state")
					}
				}
				if failure := asSetupHTTPError(err); failure == nil || *failure != (setupHTTPError{stage: stage, status: 302}) || !failure.permanent() || errors.Unwrap(err) != nil || errors.Is(err, f1engine.ErrInvalidLiveTimingData) {
					t.Errorf("error=%v; want bare terminal HTTP 302 at %s", err, stage)
				}
				for _, format := range []string{"%v", "%+v", "%#v"} {
					if got := fmt.Sprintf(format, err); got != fmt.Sprintf("%s returned HTTP 302", stage) {
						t.Errorf("error formatting=%q", got)
					}
				}
				if calls != 1 || redirects != 0 || *body != (preflightTestBody{closes: 1}) {
					t.Errorf("calls=%d redirects=%d body=%+v", calls, redirects, body)
				}
				if !reflect.DeepEqual(header, wantHeader) || !reflect.DeepEqual(*response, wantResponse) {
					t.Fatal("response or headers mutated")
				}
			})
		}
	}
}

func TestHTTPRedirectPreflightCookieUsesConfiguredNegotiation(t *testing.T) {
	for _, location := range []string{"%", "http://[::1", "https://private.test/redirect", ""} {
		t.Run(fmt.Sprintf("%q", location), func(t *testing.T) {
			cfg := connectionTestConfig(t, "http://synthetic.test/configured")
			header := http.Header{"Set-Cookie": {"AWSALBCORS=synthetic-affinity; Path=/", "other=synthetic-other"}, "Retry-After": {"60"}}
			if location != "" {
				header.Set("Location", location)
			}
			wantHeader := header.Clone()
			preflightBody, negotiateBody := &preflightTestBody{}, &preflightTestBody{}
			response := &http.Response{StatusCode: 302, Status: "302 Found", Header: header, Body: preflightBody}
			wantResponse := *response
			var requests []string
			redirects := 0
			client := &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
				requests = append(requests, request.Method+" "+request.URL.String())
				if len(requests) == 1 {
					return response, nil
				}
				if request.Header.Get("Authorization") != "Bearer subscription-token" || request.Header.Get("Cookie") != "AWSALBCORS=synthetic-affinity" {
					t.Error("negotiation credentials changed")
				}
				return &http.Response{StatusCode: 401, Body: negotiateBody}, nil
			}), CheckRedirect: func(*http.Request, []*http.Request) error { redirects++; return http.ErrUseLastResponse }}
			connection, err := connectSignalR(t.Context(), client, cfg)
			if failure := asSetupHTTPError(err); connection != nil || failure == nil || *failure != (setupHTTPError{stage: stageNegotiate, status: 401}) {
				t.Errorf("connection=%v error=%v; want configured negotiation's 401", connection, err)
			}
			wantRequests := []string{"OPTIONS " + cfg.NegotiateEndpoint, "POST " + cfg.NegotiateEndpoint + "?negotiateVersion=1"}
			if !reflect.DeepEqual(requests, wantRequests) || redirects != 0 {
				t.Errorf("requests=%v redirects=%d", requests, redirects)
			}
			if *preflightBody != (preflightTestBody{closes: 1}) || *negotiateBody != (preflightTestBody{closes: 1}) {
				t.Errorf("preflight=%+v negotiation=%+v", preflightBody, negotiateBody)
			}
			if !reflect.DeepEqual(header, wantHeader) || !reflect.DeepEqual(*response, wantResponse) {
				t.Fatal("original response or cookie headers mutated")
			}
		})
	}
}

func TestHTTPRedirectContextPriority(t *testing.T) {
	for _, stage := range []setupStage{stagePreflight, stageNegotiate} {
		for _, cookie := range []bool{false, true} {
			for _, deadline := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/cookie=%v/deadline=%v", stage, cookie, deadline), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						ctx, cancel := context.WithCancelCause(t.Context())
						defer cancel(nil)
						wantErr := context.Canceled
						if deadline {
							var stop context.CancelFunc
							ctx, stop = context.WithTimeoutCause(ctx, time.Second, errors.New("private-deadline-cause"))
							defer stop()
							wantErr = context.DeadlineExceeded
						}
						body := &preflightTestBody{}
						header := http.Header{"Location": {"%"}, "Retry-After": {"60"}}
						if cookie {
							header.Set("Set-Cookie", "AWSALBCORS=synthetic-affinity")
						}
						wantHeader := header.Clone()
						calls, redirects := 0, 0
						client := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
							calls++
							if deadline {
								time.Sleep(time.Second)
							} else {
								cancel(errors.New("private-cancel-cause"))
							}
							return &http.Response{StatusCode: 302, Header: header, Body: body}, nil
						}), CheckRedirect: func(*http.Request, []*http.Request) error { redirects++; return http.ErrUseLastResponse }}
						var err error
						if stage == stagePreflight {
							var got connectionCredentials
							got, err = bootstrapConnection(ctx, client, connectionTestConfig(t, "http://synthetic.test"))
							if !reflect.DeepEqual(got, connectionCredentials{}) {
								t.Fatal("canceled preflight returned credentials")
							}
						} else {
							var got negotiation
							var cookies []*http.Cookie
							got, cookies, err = negotiate(ctx, client, "http://synthetic.test", connectionCredentials{}, nil)
							if got != (negotiation{}) || cookies != nil {
								t.Fatal("canceled negotiation returned state")
							}
						}
						operation := "perform " + stage.String()
						if !errors.Is(err, wantErr) || errors.Unwrap(err) != wantErr || err.Error() != operation+": "+wantErr.Error() || asSetupHTTPError(err) != nil {
							t.Fatalf("context error=%v", err)
						}
						if calls != 1 || redirects != 0 || *body != (preflightTestBody{closes: 1}) || !reflect.DeepEqual(header, wantHeader) {
							t.Fatalf("calls=%d redirects=%d body=%+v", calls, redirects, body)
						}
					})
				})
			}
		}
	}
}

func TestHTTPRedirectAcceptedResponsePreservesStatusAndOwnership(t *testing.T) {
	for _, status := range []int{300, 301, 302, 303, 304, 305, 306, 307, 308, 399} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			body := &preflightTestBody{}
			original := &http.Response{StatusCode: status, Status: fmt.Sprintf("%d synthetic status", status), Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
				Header: http.Header{"Location": {"%"}, "Set-Cookie": {"AWSALBCORS=synthetic-affinity; Path=/"}, "X-Private": {"private-header"}}, Body: body, ContentLength: -1}
			before := *original
			before.Header = original.Header.Clone()
			transport := setupHTTPTransport{stage: stagePreflight, base: roundTripperFunc(func(*http.Request) (*http.Response, error) { return original, nil })}
			request, err := http.NewRequestWithContext(t.Context(), http.MethodOptions, "http://synthetic.test", nil)
			if err != nil {
				t.Fatal(err)
			}
			got, err := transport.RoundTrip(request)
			want := before
			want.Header = before.Header.Clone()
			want.Header.Del("Location")
			if err != nil || got == original || !reflect.DeepEqual(got, &want) || !reflect.DeepEqual(original, &before) || *body != (preflightTestBody{}) {
				t.Fatalf("adapter changed status/ownership or original response: error=%v", err)
			}
			got.Header.Set("Set-Cookie", "other=changed")
			if !reflect.DeepEqual(original, &before) {
				t.Fatal("accepted headers alias original")
			}
			_ = got.Body.Close()
			if *body != (preflightTestBody{closes: 1}) {
				t.Fatal("accepted body ownership changed")
			}
		})
	}
}

func TestHTTPSetupResponseBoundary(t *testing.T) {
	for _, stage := range []setupStage{stagePreflight, stageNegotiate, stageUpgrade} {
		for _, status := range []int{300, 301, 302, 303, 307, 308, 400, 401, 403, 404, 405, 408, 429, 500, 501, 502, 503, 504, 505} {
			t.Run(fmt.Sprintf("%s/%d", stage, status), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					body := &preflightTestBody{}
					var methods []string
					client := livenessWebSocketClient(t, func(*websocket.Conn) { t.Error("unexpected upgrade") })
					base := client.Transport
					client.Transport = roundTripperFunc(func(request *http.Request) (*http.Response, error) {
						methods = append(methods, request.Method)
						method := map[setupStage]string{stagePreflight: http.MethodOptions, stageNegotiate: http.MethodPost, stageUpgrade: http.MethodGet}[stage]
						if request.Method != method {
							return base.RoundTrip(request)
						}
						return &http.Response{StatusCode: status, Header: http.Header{
							"Retry-After": {"60"}, "Location": {"https://private-redirect.test/private-token"}, "X-Private": {"private-header"},
						}, Body: body}, nil
					})
					client.CheckRedirect = func(*http.Request, []*http.Request) error {
						t.Error("redirect attempted")
						return http.ErrUseLastResponse
					}
					now := time.Now()
					connection, err := connectSignalR(t.Context(), client, connectionTestConfig(t, "http://synthetic.test/private-route"))
					want := setupHTTPError{stage: stage, status: status}
					if classifySetupHTTP(stage, status) == httpRetry {
						want.retryAt = now.Add(time.Minute)
					}
					failure := asSetupHTTPError(err)
					if connection != nil || failure == nil || *failure != want || errors.Is(err, f1engine.ErrInvalidLiveTimingData) || errors.Unwrap(err) != nil {
						t.Fatalf("connection=%v error=%#v; want %#v", connection, err, want)
					}
					if *body != (preflightTestBody{closes: 1}) {
						t.Fatalf("body = %+v", body)
					}
					wantMethods := []string{http.MethodOptions, http.MethodPost, http.MethodGet}[:int(stage)]
					if !reflect.DeepEqual(methods, wantMethods) {
						t.Fatalf("methods = %v, want %v", methods, wantMethods)
					}
					for _, format := range []string{"%v", "%+v", "%#v"} {
						if got := fmt.Sprintf(format, err); got != fmt.Sprintf("%s returned HTTP %d", stage, status) {
							t.Fatalf("error format = %q", got)
						}
					}
				})
			})
		}
	}
}

func TestHTTPSetupCancellationAtHeaders(t *testing.T) {
	for _, stage := range []setupStage{stagePreflight, stageNegotiate, stageUpgrade} {
		for _, status := range []int{101, 200, 401, 503} {
			for _, deadline := range []bool{false, true} {
				t.Run(fmt.Sprintf("%s/%d/deadline=%v", stage, status, deadline), func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						ctx, cancel := context.WithCancelCause(t.Context())
						defer cancel(nil)
						wantErr := context.Canceled
						if deadline {
							var stop context.CancelFunc
							ctx, stop = context.WithTimeoutCause(ctx, time.Second, errors.New("private-cause"))
							defer stop()
							wantErr = context.DeadlineExceeded
						}
						body := &preflightTestBody{}
						client := livenessWebSocketClient(t, func(*websocket.Conn) { t.Error("unexpected upgrade") })
						base := client.Transport
						calls := 0
						client.Transport = roundTripperFunc(func(request *http.Request) (*http.Response, error) {
							calls++
							if calls != int(stage) {
								return base.RoundTrip(request)
							}
							if deadline {
								time.Sleep(time.Second)
							} else {
								cancel(errors.New("private-cause"))
							}
							return &http.Response{StatusCode: status, Header: http.Header{"Retry-After": {"999999"}, "Set-Cookie": {"AWSALBCORS=private-cookie"}}, Body: body}, nil
						})
						connection, err := connectSignalR(ctx, client, connectionTestConfig(t, "http://synthetic.test/private-route"))
						if connection != nil || !errors.Is(err, wantErr) || errors.Unwrap(err) != wantErr || asSetupHTTPError(err) != nil || errors.Is(err, f1engine.ErrInvalidLiveTimingData) {
							t.Fatalf("connection=%v error=%v", connection, err)
						}
						if *body != (preflightTestBody{closes: 1}) || calls != int(stage) {
							t.Fatalf("body=%+v calls=%d", body, calls)
						}
						if strings.Contains(fmt.Sprintf("%+v %#v", err, err), "private") {
							t.Fatal("private cancellation escaped")
						}
					})
				})
			}
		}
	}
}

func TestHTTPUpgrade101CodecFailureIsProtocol(t *testing.T) {
	client := livenessWebSocketClient(t, func(*websocket.Conn) { t.Error("unexpected upgrade") })
	base := client.Transport
	body := &preflightTestBody{}
	client.Transport = roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		if request.Method != http.MethodGet {
			return base.RoundTrip(request)
		}
		return &http.Response{StatusCode: 101, Header: http.Header{"Connection": {"private-invalid-handshake"}, "Retry-After": {"999999"}}, Body: body}, nil
	})
	connection, err := connectSignalR(t.Context(), client, connectionTestConfig(t, "http://synthetic.test/private-route"))
	if connection != nil || !errors.Is(err, f1engine.ErrInvalidLiveTimingData) || asSetupHTTPError(err) != nil || err.Error() != "invalid F1 live timing data: SignalR WebSocket upgrade response is invalid" {
		t.Fatalf("connection=%v error=%v", connection, err)
	}
	// The pinned codec owns 101 validation and its failed-handshake cleanup.
	if *body != (preflightTestBody{reads: 1, closes: 1}) {
		t.Fatalf("codec cleanup = %+v", body)
	}
}

func TestHTTPAcceptedNegotiationRemainsBoundedAndValidated(t *testing.T) {
	for _, contents := range []string{"{", strings.Repeat(" ", maxNegotiateResponseSize+1)} {
		body := &countedHTTPBody{Reader: strings.NewReader(contents)}
		client := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: http.Header{"Retry-After": {"60"}}, Body: body}, nil
		})}
		got, cookies, err := negotiate(t.Context(), client, "http://synthetic.test", connectionCredentials{}, nil)
		if got != (negotiation{}) || cookies != nil || !errors.Is(err, f1engine.ErrInvalidLiveTimingData) || asSetupHTTPError(err) != nil || body.closes != 1 || body.bytes > maxNegotiateResponseSize+1 {
			t.Fatalf("negotiation=%#v cookies=%v error=%v body=%+v", got, cookies, err, body)
		}
	}
}

type countedHTTPBody struct {
	*strings.Reader
	bytes, closes int
}

func (b *countedHTTPBody) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	b.bytes += n
	return n, err
}
func (b *countedHTTPBody) Close() error { b.closes++; return nil }

func TestHTTPInitialStartFailsWithoutRetryAndCleansUp(t *testing.T) {
	for _, status := range []int{401, 403, 429, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				core, logs := observer.New(zap.InfoLevel)
				settings := receivertest.NewNopSettings(Type)
				settings.Logger = zap.New(core)
				r := newLiveTimingReceiver(connectionTestConfig(t, "http://synthetic.test/private-route"), settings)
				calls := 0
				body := &preflightTestBody{}
				r.client.Transport = roundTripperFunc(func(*http.Request) (*http.Response, error) {
					calls++
					return &http.Response{StatusCode: status, Header: http.Header{"Retry-After": {"60"}}, Body: body}, nil
				})
				host := &statusHost{events: make(chan *componentstatus.Event, 8)}
				started := time.Now()
				err := r.Start(t.Context(), host)
				want := setupHTTPError{stage: stagePreflight, status: status}
				if status == 429 || status == 503 {
					want.retryAt = started.Add(time.Minute)
				}
				if failure := asSetupHTTPError(err); failure == nil || *failure != want || err.Error() != fmt.Sprintf("connect to F1 live timing: negotiation preflight returned HTTP %d", status) {
					t.Fatalf("Start = %v", err)
				}
				if time.Now() != started || calls != 1 || r.done != nil || r.cancel != nil || *r.operational.state.Load() != (operationalState{}) || logs.Len() != 0 || len(host.events) != 0 || *body != (preflightTestBody{closes: 1}) {
					t.Fatal("failed Start entered runtime or lost cleanup")
				}
				select {
				case <-r.operational.stopDone:
				default:
					t.Fatal("cleanup not joined")
				}
				if r.operational.callbackEnabled {
					t.Fatal("failed Start retained callback")
				}
				if err := r.Shutdown(t.Context()); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

func TestHTTPUpgradeTransportNetworkFailure(t *testing.T) {
	for _, cause := range []error{io.EOF, context.Canceled, context.DeadlineExceeded} {
		client := livenessWebSocketClient(t, func(*websocket.Conn) { t.Error("unexpected upgrade") })
		base := client.Transport
		client.Transport = roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			if request.Method != http.MethodGet {
				return base.RoundTrip(request)
			}
			return nil, fmt.Errorf("private-network: %w", cause)
		})
		connection, err := connectSignalR(t.Context(), client, connectionTestConfig(t, "http://synthetic.test/private-route"))
		want := "SignalR WebSocket upgrade failed"
		if cause != io.EOF {
			want = "SignalR WebSocket upgrade: " + cause.Error()
		}
		if connection != nil || err == nil || err.Error() != want || asSetupHTTPError(err) != nil || errors.Is(err, f1engine.ErrInvalidLiveTimingData) {
			t.Fatalf("connection=%v error=%v", connection, err)
		}
	}
}

func TestHTTPSetupTransportEmptyResponses(t *testing.T) {
	for _, stage := range []setupStage{stagePreflight, stageNegotiate, stageUpgrade} {
		for _, test := range []struct {
			name     string
			response *http.Response
			wantHTTP bool
		}{
			{name: "nil response remains a client error"},
			{name: "rejected response without body", response: &http.Response{StatusCode: http.StatusServiceUnavailable}, wantHTTP: true},
		} {
			t.Run(stage.String()+"/"+test.name, func(t *testing.T) {
				client := livenessWebSocketClient(t, func(*websocket.Conn) { t.Error("unexpected upgrade") })
				base := client.Transport
				client.Transport = roundTripperFunc(func(request *http.Request) (*http.Response, error) {
					method := map[setupStage]string{stagePreflight: http.MethodOptions, stageNegotiate: http.MethodPost, stageUpgrade: http.MethodGet}[stage]
					if request.Method != method {
						return base.RoundTrip(request)
					}
					return test.response, nil
				})
				connection, err := connectSignalR(t.Context(), client, connectionTestConfig(t, "http://synthetic.test/private-route"))
				if connection != nil || err == nil || errors.Is(err, f1engine.ErrInvalidLiveTimingData) || errors.Unwrap(err) != nil {
					t.Fatalf("connection=%v error=%v", connection, err)
				}
				if test.wantHTTP {
					failure := asSetupHTTPError(err)
					if failure == nil || *failure != (setupHTTPError{stage: stage, status: http.StatusServiceUnavailable}) {
						t.Fatalf("HTTP failure=%#v", failure)
					}
				} else {
					operation := stage.String()
					if stage != stageUpgrade {
						operation = "perform " + operation
					}
					if asSetupHTTPError(err) != nil || err.Error() != operation+" failed" {
						t.Fatalf("client error=%v", err)
					}
				}
			})
		}
	}
}

func TestHTTPSetupClientTimeoutAtHeaders(t *testing.T) {
	for _, stage := range []setupStage{stagePreflight, stageNegotiate, stageUpgrade} {
		t.Run(stage.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := livenessWebSocketClient(t, func(*websocket.Conn) { t.Error("unexpected upgrade") })
				client.Timeout = time.Second
				base := client.Transport
				calls := 0
				body := &preflightTestBody{}
				client.Transport = roundTripperFunc(func(request *http.Request) (*http.Response, error) {
					calls++
					if calls != int(stage) {
						return base.RoundTrip(request)
					}
					<-request.Context().Done()
					return &http.Response{StatusCode: 302, Header: http.Header{"Location": {"%"}, "Set-Cookie": {"AWSALBCORS=synthetic-affinity"}}, Body: body}, nil
				})
				started := time.Now()
				connection, err := connectSignalR(t.Context(), client, connectionTestConfig(t, "http://synthetic.test"))
				operation := stage.String()
				if stage != stageUpgrade {
					operation = "perform " + operation
				}
				if connection != nil || !errors.Is(err, context.DeadlineExceeded) || errors.Unwrap(err) != context.DeadlineExceeded || err.Error() != operation+": context deadline exceeded" || asSetupHTTPError(err) != nil {
					t.Fatalf("client timeout=%v", err)
				}
				if time.Since(started) != time.Second || t.Context().Err() != nil || calls != int(stage) || *body != (preflightTestBody{closes: 1}) || client.Timeout != time.Second {
					t.Fatal("client timeout or body ownership changed")
				}
				if _, ok := client.Transport.(roundTripperFunc); !ok {
					t.Fatal("original client transport replaced")
				}
			})
		})
	}
}

const negotiationTextCapability = `{"transport":"WebSockets","transferFormats":["Text"]}`
const negotiationValidMembers = `"connectionId":"id","availableTransports":[` + negotiationTextCapability + `]`

func TestNegotiationControlsSourceExamples(t *testing.T) {
	raw, err := os.ReadFile("testdata/negotiation/responses.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixtures []struct {
		Name     string
		Response json.RawMessage
	}
	if err := json.Unmarshal(raw, &fixtures); err != nil {
		t.Fatal(err)
	}
	transports := []negotiateTransport{
		{Transport: "WebSockets", TransferFormats: []f1engine.JSONControlString{"Text", "Binary"}},
		{Transport: "ServerSentEvents", TransferFormats: []f1engine.JSONControlString{"Text"}},
		{Transport: "LongPolling", TransferFormats: []f1engine.JSONControlString{"Text", "Binary"}},
	}
	wants := []struct {
		name    string
		decoded negotiateResponse
		result  negotiation
		reason  string
	}{
		{"version 1", negotiateResponse{ConnectionID: "807809a5-31bf-470d-9e23-afaee35d8a0d", ConnectionToken: "05265228-1e2c-46c5-82a1-6a5bcc3f0143", NegotiateVersion: 1, AvailableTransports: transports}, negotiation{connectionToken: "05265228-1e2c-46c5-82a1-6a5bcc3f0143"}, ""},
		{"version 0", negotiateResponse{ConnectionID: "807809a5-31bf-470d-9e23-afaee35d8a0d", AvailableTransports: transports}, negotiation{connectionToken: "807809a5-31bf-470d-9e23-afaee35d8a0d"}, ""},
		{"redirect", negotiateResponse{URL: "https://myapp.com/chat", AccessToken: "accessToken"}, negotiation{}, "SignalR negotiation redirects are not supported"},
		{"error", negotiateResponse{ErrorNonempty: true}, negotiation{}, "SignalR negotiation rejected the connection"},
	}
	if len(fixtures) != len(wants) {
		t.Fatalf("fixture count = %d, want %d", len(fixtures), len(wants))
	}
	for i, fixture := range fixtures {
		want := wants[i]
		t.Run(want.name, func(t *testing.T) {
			if fixture.Name != want.name {
				t.Fatalf("fixture name = %q", fixture.Name)
			}
			assertNegotiationResult(t, string(fixture.Response), want.decoded, want.result, want.reason)
		})
	}
}

func assertNegotiationResult(t *testing.T, raw string, wantDecoded negotiateResponse, want negotiation, reason string) {
	t.Helper()
	input := []byte(raw)
	decoded, err := decodeNegotiateResponse(input)
	if err != nil || !reflect.DeepEqual(decoded, wantDecoded) {
		t.Fatalf("decoded = %#v, %v; want %#v", decoded, err, wantDecoded)
	}
	got, err := parseNegotiateResponse(input)
	if got != want {
		t.Errorf("parsed result mismatch: got token %q, want %q", got.connectionToken, want.connectionToken)
	}
	if reason == "" {
		if err != nil {
			t.Errorf("parse error = %v", err)
		}
	} else if !errors.Is(err, f1engine.ErrInvalidLiveTimingData) || err.Error() != "invalid F1 live timing data: "+reason {
		t.Errorf("parse error = %v, want %s", err, reason)
	}
	if string(input) != raw {
		t.Error("decoding changed input bytes")
	}
	clear(input)
	if !reflect.DeepEqual(decoded, wantDecoded) || got != want {
		t.Error("result retains mutable input storage")
	}
}

// Synthetic mutations of the attributed negotiation examples in
// testdata/negotiation; these are not captured F1 wire responses.
func TestNegotiationControlsRejectionErasureAndInheritance(t *testing.T) {
	for _, raw := range []string{
		`{"connectionId":"id","error":"denied","ERROR":"","availableTransports":[{"transport":"WebSockets","transferFormats":["Text"]}]}`,
		`{"connectionId":"id","availableTransports":[{"transport":"WebSockets","transferFormats":["Binary"]}],"availableTransports":[{"transferFormats":["Text"]}]}`,
	} {
		assertNegotiationDecodeFailure(t, raw)
	}
}

func assertNegotiationDecodeFailure(t *testing.T, raw string) {
	t.Helper()
	input := []byte(raw)
	before := bytes.Clone(input)
	decoded, decodeErr := decodeNegotiateResponse(input)
	if decodeErr == nil || !reflect.DeepEqual(decoded, negotiateResponse{}) {
		t.Errorf("decode accepted invalid controls or returned partial state: %#v, %v", decoded, decodeErr)
	}
	got, err := parseNegotiateResponse(input)
	if got != (negotiation{}) || !errors.Is(err, f1engine.ErrInvalidLiveTimingData) || err.Error() != "invalid F1 live timing data: decode SignalR negotiation response" {
		t.Errorf("parse accepted invalid controls or returned partial state: %#v, %v", got, err)
	}
	if !bytes.Equal(input, before) {
		t.Error("decoding changed input bytes")
	}
}

func TestNegotiationControlsKnownMemberMatrix(t *testing.T) {
	for _, scope := range []struct {
		name    string
		fields  []string
		values  []string
		enclose func(string) string
	}{
		{"response", []string{"connectionId", "connectionToken", "negotiateVersion", "url", "accessToken", "error", "availableTransports"},
			[]string{`"id"`, `"token"`, `1`, `""`, `""`, `""`, `[` + negotiationTextCapability + `]`},
			func(members string) string { return `{` + members + `}` }},
		{"selected capability", []string{"transport", "transferFormats"}, []string{`"WebSockets"`, `["Text"]`},
			func(members string) string { return `{"connectionId":"id","availableTransports":[{` + members + `}]}` }},
		// A later irrelevant entry must still be checked after a usable capability.
		{"irrelevant capability", []string{"transport", "transferFormats"}, []string{`"LongPolling"`, `["Binary"]`},
			func(members string) string {
				return `{"connectionId":"id","availableTransports":[` + negotiationTextCapability + `,{` + members + `}]}`
			}},
	} {
		for index, name := range scope.fields {
			value := scope.values[index]
			key := `"` + name + `"`
			escaped := fmt.Sprintf(`"\u%04x%s"`, name[0], name[1:])
			alias := `"` + strings.ToUpper(name) + `"`
			escapedAlias := fmt.Sprintf(`"\u%04x%s"`, strings.ToUpper(name)[0], name[1:])
			member := key + `:` + value
			for _, mutation := range []struct{ name, members string }{
				{"identical duplicate", member + `,` + member},
				{"escaped duplicate", member + `,` + escaped + `:` + value},
				{"escaped first duplicate", escaped + `:` + value + `,` + member},
				{"case alias alone", alias + `:` + value},
				{"escaped case alias alone", escapedAlias + `:` + value},
				{"case alias last", member + `,` + alias + `:` + value},
				{"case alias first", alias + `:` + value + `,` + member},
				{"null alone", key + `: null `},
				{"null last", member + `,` + key + `:null`},
				{"null first", key + `:null,` + member},
				{"wrong type", key + `:true`},
			} {
				t.Run(scope.name+"/"+name+"/"+mutation.name, func(t *testing.T) {
					members := make([]string, len(scope.fields))
					for i, field := range scope.fields {
						members[i] = `"` + field + `":` + scope.values[i]
					}
					members[index] = mutation.members
					assertNegotiationDecodeFailure(t, scope.enclose(strings.Join(members, ",")))
				})
			}
		}
	}
}

func TestNegotiationControlsExactDecodedNamesAndOpaqueExtensions(t *testing.T) {
	// Every known name is escaped but decodes to the canonical spelling.
	raw := `{"\u0063onnectionId":"id","\u0063onnectionToken":"token","\u006eegotiateVersion":1,"\u0075rl":"","\u0061ccessToken":"","\u0065rror":"","\u0061vailableTransports":[{"\u0074ransport":"WebSockets","\u0074ransferFormats":["Text"]}]}`
	want := negotiateResponse{ConnectionID: "id", ConnectionToken: "token", NegotiateVersion: 1, AvailableTransports: []negotiateTransport{{Transport: "WebSockets", TransferFormats: []f1engine.JSONControlString{"Text"}}}}
	assertNegotiationResult(t, raw, want, negotiation{connectionToken: "token"}, "")
	// Nonempty values prove that escaped rejection controls were recognized too.
	raw = strings.Replace(raw, `"\u0075rl":""`, `"\u0075rl":"https://synthetic.test/redirect"`, 1)
	raw = strings.Replace(raw, `"\u0061ccessToken":""`, `"\u0061ccessToken":"redirect-token"`, 1)
	raw = strings.Replace(raw, `"\u0065rror":""`, `"\u0065rror":"\uD800"`, 1)
	want.URL, want.AccessToken, want.ErrorNonempty = "https://synthetic.test/redirect", "redirect-token", true
	assertNegotiationResult(t, raw, want, negotiation{}, "SignalR negotiation rejected the connection")
	// Decoding once does not interpret a literal backslash escape a second time,
	// normalize confusables, trim keys, or inspect nested unknown values.
	const extensions = `"connection\\u0049d":"\uD800","connectionId ":null,"cоnnectionId":false,"extension":{"\uD800":"\uDC00","error":null},"exten\u0073ion":"\uD800","�":null,"\uFFFD":[],"\uD83D\uDE80":"\uD800"`
	raw = `{"connectionId":"id",` + extensions + `,"availableTransports":[{"transport":"WebSockets","transferFormats":["Text"],` + extensions + `}]}`
	want = negotiateResponse{ConnectionID: "id", AvailableTransports: []negotiateTransport{{Transport: "WebSockets", TransferFormats: []f1engine.JSONControlString{"Text"}}}}
	assertNegotiationResult(t, raw, want, negotiation{connectionToken: "id"}, "")
	for _, member := range []string{`"acceſsToken":""`, `"connectionToKen":""`, `"availableTranſports":[]`} {
		assertNegotiationDecodeFailure(t, `{`+negotiationValidMembers+`,`+member+`}`)
	}
	for _, member := range []string{`"tranſport":"LongPolling"`, `"transferFormatſ":[]`} {
		assertNegotiationDecodeFailure(t, `{"connectionId":"id","availableTransports":[`+negotiationTextCapability+`,{`+member+`}]}`)
	}
}

func TestNegotiationControlsArrayEntriesAndLosslessStrings(t *testing.T) {
	for _, entry := range []string{
		`null`, `1`, `[]`, `"WebSockets"`,
		`{"transport":null}`, `{"transferFormats":null}`, `{"transferFormats":[null]}`,
		`{"transport":"WebSockets","transferFormats":["Text",null]}`,
		`{"transport":"WebSockets","transferFormats":[null,"Text"]}`,
		`{"transport":"LongPolling","transferFormats":["Binary",null]}`,
		`{"transport":"\uD800"}`, `{"transferFormats":["Text","\uDC00"]}`,
		`{"\uD800":null}`, `{"�":1,"\uD800":2}`,
	} {
		for _, entries := range []string{entry + `,` + negotiationTextCapability, negotiationTextCapability + `,` + entry} {
			assertNegotiationDecodeFailure(t, `{"connectionId":"id","availableTransports":[`+entries+`]}`)
		}
	}
	for _, member := range []string{
		`"connectionId":"\uD800"`, `"connectionToken":"\uD800"`, `"url":"\uD800"`, `"accessToken":"\uD800"`,
		`"\uD800":null`, `"�":null,"\uD800":null`,
	} {
		// No duplicate is needed to reject malformed strings, including unused v0 tokens.
		assertNegotiationDecodeFailure(t, `{`+member+`,"availableTransports":[`+negotiationTextCapability+`]}`)
	}
}

func TestNegotiationControlsPreservedDomainDecisions(t *testing.T) {
	capability := []negotiateTransport{{Transport: "WebSockets", TransferFormats: []f1engine.JSONControlString{"Text"}}}
	for _, version := range []string{"", `,"negotiateVersion":0`, `,"negotiateVersion":1`} {
		want := negotiateResponse{ConnectionID: "id", ConnectionToken: "token", AvailableTransports: capability}
		result := negotiation{connectionToken: "id"}
		if strings.HasSuffix(version, ":1") {
			want.NegotiateVersion, result.connectionToken = 1, "token"
		}
		assertNegotiationResult(t, `{`+negotiationValidMembers+`,"connectionToken":"token","error":"","url":"","accessToken":""`+version+`}`, want, result, "")
	}
	for _, test := range []struct {
		raw     string
		decoded negotiateResponse
		reason  string
	}{
		{`{"connectionId":""}`, negotiateResponse{}, "SignalR negotiation did not return a connection token"},
		{`{"connectionId":"","connectionToken":"token","negotiateVersion":1}`, negotiateResponse{ConnectionToken: "token", NegotiateVersion: 1}, "SignalR negotiation did not return a connection ID"},
		{`{"connectionId":"id","connectionToken":"","negotiateVersion":1}`, negotiateResponse{ConnectionID: "id", NegotiateVersion: 1}, "SignalR negotiation did not return a connection token"},
		{`{"connectionId":"id","negotiateVersion":2}`, negotiateResponse{ConnectionID: "id", NegotiateVersion: 2}, "SignalR negotiation returned unsupported version 2"},
		{`{"connectionId":"id","negotiateVersion":-1}`, negotiateResponse{ConnectionID: "id", NegotiateVersion: -1}, "SignalR negotiation returned unsupported version -1"},
		{`{"url":"https://synthetic.test/private"}`, negotiateResponse{URL: "https://synthetic.test/private"}, "SignalR negotiation redirects are not supported"},
		{`{"accessToken":"private"}`, negotiateResponse{AccessToken: "private"}, "SignalR negotiation redirects are not supported"},
		{`{"error":"\uD800"}`, negotiateResponse{ErrorNonempty: true}, "SignalR negotiation rejected the connection"},
	} {
		assertNegotiationResult(t, test.raw, test.decoded, negotiation{}, test.reason)
	}
	for _, test := range []struct {
		entries string
		want    []negotiateTransport
	}{
		{"", []negotiateTransport{}},
		{`{}`, []negotiateTransport{{}}},
		{`{"transport":"WebSockets"}`, []negotiateTransport{{Transport: "WebSockets"}}},
		{`{"transferFormats":["Text"]}`, []negotiateTransport{{TransferFormats: []f1engine.JSONControlString{"Text"}}}},
		{`{"transport":"WebSockets","transferFormats":[]}`, []negotiateTransport{{Transport: "WebSockets", TransferFormats: []f1engine.JSONControlString{}}}},
		{`{"transport":"","transferFormats":["Text"]}`, []negotiateTransport{{TransferFormats: []f1engine.JSONControlString{"Text"}}}},
		{`{"transport":"WebSockets","transferFormats":[""]}`, []negotiateTransport{{Transport: "WebSockets", TransferFormats: []f1engine.JSONControlString{""}}}},
		{`{"transport":"WebSockets","transferFormats":["Binary"]},{"transferFormats":["Text"]}`, []negotiateTransport{{Transport: "WebSockets", TransferFormats: []f1engine.JSONControlString{"Binary"}}, {TransferFormats: []f1engine.JSONControlString{"Text"}}}},
	} {
		want := negotiateResponse{ConnectionID: "id", AvailableTransports: test.want}
		assertNegotiationResult(t, `{"connectionId":"id","availableTransports":[`+test.entries+`]}`, want, negotiation{}, "SignalR negotiation does not support WebSockets with text frames")
		if test.entries != "" {
			want.AvailableTransports = append(append([]negotiateTransport(nil), test.want...), capability...)
			assertNegotiationResult(t, `{"connectionId":"id","availableTransports":[`+test.entries+`,`+negotiationTextCapability+`]}`, want, negotiation{connectionToken: "id"}, "")
		}
	}
}

func TestNegotiationControlsCapabilityDestinationAtomicity(t *testing.T) {
	for _, raw := range []string{
		`null`, `{"transport":"new","transferFormats":["Text",null]}`,
		`{"transport":"new","transport":"new"}`, `{"transport":"new","TRANSFERFORMATS":[]}`,
		`{"transferFormats":["Text"],"transport":"\uD800"}`,
		`{"transport":"new","extension":1,"\uD800":false}`, `{"transport":"new",`,
	} {
		originalFormats := []f1engine.JSONControlString{"Binary", "private-original"}
		destination := negotiateTransport{Transport: "original", TransferFormats: originalFormats}
		want := negotiateTransport{Transport: "original", TransferFormats: []f1engine.JSONControlString{"Binary", "private-original"}}
		input := []byte(raw)
		err := destination.UnmarshalJSON(input)
		if err == nil || !reflect.DeepEqual(destination, want) || &destination.TransferFormats[0] != &originalFormats[0] || !reflect.DeepEqual(originalFormats, want.TransferFormats) || string(input) != raw {
			t.Errorf("failed decode mutated destination/storage/input: %#v, %v", destination, err)
		}
	}
	for _, test := range []struct {
		raw  string
		want negotiateTransport
	}{
		{`{}`, negotiateTransport{}},
		{`{"transferFormats":["Text"]}`, negotiateTransport{TransferFormats: []f1engine.JSONControlString{"Text"}}},
		{`{"transport":"LongPolling"}`, negotiateTransport{Transport: "LongPolling"}},
	} {
		destination := negotiateTransport{Transport: "WebSockets", TransferFormats: []f1engine.JSONControlString{"Binary"}}
		input := []byte(test.raw)
		if err := json.Unmarshal(input, &destination); err != nil || !reflect.DeepEqual(destination, test.want) || string(input) != test.raw {
			t.Errorf("replacement inherited omitted fields: %#v, %v", destination, err)
		}
	}
}

func TestNegotiationControlsSetupPrevention(t *testing.T) {
	for _, raw := range []string{
		`{` + negotiationValidMembers + `,"error":"private-denial","ERROR":""}`,
		`{"connectionId":"private-id","availableTransports":[{"transport":"WebSockets","transferFormats":["Binary"]}],"availableTransports":[{"transferFormats":["Text"]}]}`,
		`{` + negotiationValidMembers + `,"connectionToken":"private-token","connectionToken":"private-token"}`,
		`{` + negotiationValidMembers + `,"url":"https://synthetic.test/private-redirect","url":""}`,
		`{` + negotiationValidMembers + `,"error":null}`,
		`{"connectionId":"private-id","availableTransports":[` + negotiationTextCapability + `,null]}`,
		`{"connectionId":"private-id","availableTransports":[` + negotiationTextCapability + `,{"transport":"LongPolling","transferFormats":[null]}]}`,
	} {
		cfg := connectionTestConfig(t, "http://synthetic.test/private-path")
		// Any attempt to construct the upgrade URL would replace the expected error.
		cfg.Endpoint = ":invalid-websocket-url"
		var requests []string
		preflight := &preflightTestBody{}
		body := &countedHTTPBody{Reader: strings.NewReader(raw)}
		client := &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
			requests = append(requests, request.Method+" "+request.URL.String())
			switch request.Method {
			case http.MethodOptions:
				return &http.Response{StatusCode: 200, Header: http.Header{"Set-Cookie": {"AWSALBCORS=private-affinity; Path=/"}}, Body: preflight}, nil
			case http.MethodPost:
				return &http.Response{StatusCode: 200, Header: http.Header{"Set-Cookie": {"AWSALBCORS=private-replacement; Path=/"}}, Body: body}, nil
			default:
				t.Error("invalid negotiation reached upgrade")
				return nil, errors.New("unexpected request")
			}
		})}
		connection, err := connectSignalR(t.Context(), client, cfg)
		wantRequests := []string{"OPTIONS " + cfg.NegotiateEndpoint, "POST " + cfg.NegotiateEndpoint + "?negotiateVersion=1"}
		if connection != nil || !reflect.DeepEqual(requests, wantRequests) || *preflight != (preflightTestBody{closes: 1}) || body.closes != 1 || body.bytes != len(raw) {
			t.Fatalf("setup leaked state or lost cleanup: connection=%v requests=%v preflight=%+v body=%+v", connection, requests, preflight, body)
		}
		assertNegotiationSetupError(t, err)
		// Exercise the HTTP seam directly to prove failed decoding cannot return
		// either a partial identity or cookies from the invalid response.
		requests = nil
		body = &countedHTTPBody{Reader: strings.NewReader(raw)}
		got, cookies, err := negotiate(t.Context(), client, cfg.NegotiateEndpoint, connectionCredentials{}, nil)
		if got != (negotiation{}) || cookies != nil || !reflect.DeepEqual(requests, wantRequests[1:]) || body.closes != 1 || body.bytes != len(raw) {
			t.Fatalf("negotiation leaked state/cookies or lost cleanup: %#v, %v, %v", got, cookies, err)
		}
		assertNegotiationSetupError(t, err)
	}
}

func assertNegotiationSetupError(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, f1engine.ErrInvalidLiveTimingData) || err.Error() != "invalid F1 live timing data: decode SignalR negotiation response" || errors.Unwrap(err) != f1engine.ErrInvalidLiveTimingData || asSetupHTTPError(err) != nil {
		t.Fatalf("unsanitized or misclassified setup error: %v", err)
	}
}

func TestNegotiationControlsDepthAndByteBounds(t *testing.T) {
	for _, depth := range []int{9997, 9998} {
		raw := `{"connectionId":"id","availableTransports":[{"transport":"WebSockets","transferFormats":["Text"],"extension":` + nestedJSONArrays(depth) + `}]}`
		if depth == 9998 {
			assertNegotiationDecodeFailure(t, raw)
		} else {
			want := negotiateResponse{ConnectionID: "id", AvailableTransports: []negotiateTransport{{Transport: "WebSockets", TransferFormats: []f1engine.JSONControlString{"Text"}}}}
			assertNegotiationResult(t, raw, want, negotiation{connectionToken: "id"}, "")
		}
	}
	base := `{` + negotiationValidMembers + `,"extension":""}`
	for _, extra := range []int{0, 1} {
		raw := strings.Replace(base, `"extension":""`, `"extension":"`+strings.Repeat("x", maxNegotiateResponseSize-len(base)+extra)+`"`, 1)
		body := &countedHTTPBody{Reader: strings.NewReader(raw)}
		client := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: body}, nil
		})}
		got, cookies, err := negotiate(t.Context(), client, "http://synthetic.test", connectionCredentials{}, nil)
		if extra == 0 {
			if got != (negotiation{connectionToken: "id"}) || !reflect.DeepEqual(cookies, []*http.Cookie{}) || err != nil {
				t.Errorf("exact byte cap rejected: %#v, %v, %v", got, cookies, err)
			}
		} else if got != (negotiation{}) || cookies != nil || !errors.Is(err, f1engine.ErrInvalidLiveTimingData) || err.Error() != "invalid F1 live timing data: SignalR negotiation response exceeds 65536 bytes" {
			t.Errorf("over byte cap accepted: %#v, %v, %v", got, cookies, err)
		}
		if body.closes != 1 || body.bytes != len(raw) {
			t.Errorf("bounded body read/close: %+v", body)
		}
	}
}

func TestNegotiationControlsResultShape(t *testing.T) {
	// New fields require an explicit review of the complete-result oracles.
	for _, test := range []struct {
		value any
		names []string
	}{
		{negotiation{}, []string{"connectionToken"}},
		{negotiateResponse{}, []string{"ConnectionID", "ConnectionToken", "NegotiateVersion", "URL", "AccessToken", "ErrorNonempty", "AvailableTransports"}},
		{negotiateTransport{}, []string{"Transport", "TransferFormats"}},
	} {
		typeOf := reflect.TypeOf(test.value)
		var names []string
		for i := 0; i < typeOf.NumField(); i++ {
			names = append(names, typeOf.Field(i).Name)
		}
		if !reflect.DeepEqual(names, test.names) {
			t.Errorf("%s fields = %v, want %v; update result oracles", typeOf.Name(), names, test.names)
		}
	}
}
