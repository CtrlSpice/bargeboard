package f1livetimingreceiver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/CtrlSpice/bargeboard/internal/f1engine"
	"github.com/coder/websocket"
)

func TestSubscriptionTopicsReturnsCopy(t *testing.T) {
	first := subscriptionTopics()
	want := []string{
		"Heartbeat", "AudioStreams", "DriverList", "ExtrapolatedClock",
		"RaceControlMessages", "SessionInfo", "SessionStatus", "TeamRadio",
		"TimingAppData", "TimingStats", "TrackStatus", "WeatherData",
		"Position.z", "CarData.z", "ContentStreams", "SessionData",
		"TimingData", "TopThree", "RcmSeries", "LapCount",
		"PitLaneTimeCollection", "PitStop", "PitStopSeries",
	}
	if !reflect.DeepEqual(first, want) {
		t.Fatalf("subscriptionTopics() = %q, want %q", first, want)
	}
	first[0] = "changed"
	if got := subscriptionTopics()[0]; got != "Heartbeat" {
		t.Errorf("subscriptionTopics()[0] = %q", got)
	}
}

func TestEncodeSubscribeInvocation(t *testing.T) {
	encoded, err := encodeSubscribeInvocation([]string{"Heartbeat", "TimingData"})
	if err != nil {
		t.Fatalf("encodeSubscribeInvocation() error = %v", err)
	}
	want := "{\"type\":1,\"invocationId\":\"0\",\"target\":\"Subscribe\",\"arguments\":[[\"Heartbeat\",\"TimingData\"]]}\x1e"
	if string(encoded) != want {
		t.Errorf("encodeSubscribeInvocation() = %q, want %q", encoded, want)
	}
}

func TestEncodeSubscribeInvocationRejectsInvalidTopics(t *testing.T) {
	for _, topics := range [][]string{nil, {""}, {"Heartbeat", "Heartbeat"}} {
		if _, err := encodeSubscribeInvocation(topics); err == nil {
			t.Errorf("encodeSubscribeInvocation(%q) error = nil", topics)
		}
	}
}

func TestHubRecordBufferCompactsAtRecordBoundaries(t *testing.T) {
	const prefixSize = 1024 * 1024
	input := append(bytes.Repeat([]byte("x"), prefixSize), recordSeparator, '{')
	inputBefore := bytes.Clone(input)
	buffer := hubRecordBuffer{contents: input}
	first, complete, err := buffer.next()
	if err != nil || !complete || !bytes.Equal(first, inputBefore[:prefixSize]) || &first[0] != &input[0] {
		t.Fatalf("first next() = record length %d, complete %v, error %v", len(first), complete, err)
	}
	want := hubRecordBuffer{contents: []byte("{"), needsCompaction: true}
	if !reflect.DeepEqual(buffer, want) || &buffer.contents[0] != &input[prefixSize+1] {
		t.Fatalf("complete record did not advance to the unmodified tail: %#v", buffer)
	}

	// Compaction must detach the small tail from the large consumed prefix.
	record, complete, err := buffer.next()
	want.needsCompaction = false
	want.scanned = len(want.contents)
	if err != nil || complete || record != nil || !reflect.DeepEqual(buffer, want) {
		t.Fatalf("incomplete next() = %q, %v, %v; buffer = %#v", record, complete, err, buffer)
	}
	if &buffer.contents[0] == &input[prefixSize+1] {
		t.Fatal("incomplete tail still retains the consumed prefix")
	}

	// Appending may grow storage; incomplete checks themselves must not. Force
	// one append growth and also exercise small and empty fragments within capacity.
	fragments := [][]byte{nil, []byte(`"v"`), {}, []byte(":"), bytes.Repeat([]byte(" "), cap(buffer.contents)+1), []byte("true"), nil}
	for i, fragment := range fragments {
		fragmentBefore := bytes.Clone(fragment)
		storageBefore, capacityBefore := &buffer.contents[0], cap(buffer.contents)
		buffer.contents = append(buffer.contents, fragment...)
		want.contents = append(want.contents, fragment...)
		want.scanned = len(want.contents)
		storageAfterAppend, capacityAfterAppend := &buffer.contents[0], cap(buffer.contents)
		if len(buffer.contents) <= capacityBefore && storageAfterAppend != storageBefore {
			t.Fatalf("fragment %d: append within capacity changed storage", i)
		}
		if len(buffer.contents) > capacityBefore && storageAfterAppend == storageBefore {
			t.Fatalf("fragment %d: expected append growth", i)
		}
		for check := 0; check < 2; check++ {
			record, complete, err := buffer.next()
			if err != nil || complete || record != nil || !reflect.DeepEqual(buffer, want) {
				t.Fatalf("fragment %d: next() = %q, %v, %v; buffer = %#v", i, record, complete, err, buffer)
			}
			if &buffer.contents[0] != storageAfterAppend || cap(buffer.contents) != capacityAfterAppend {
				t.Fatalf("fragment %d: incomplete check replaced storage", i)
			}
		}
		if !bytes.Equal(fragment, fragmentBefore) || !bytes.Equal(input, inputBefore) || !bytes.Equal(first, inputBefore[:prefixSize]) {
			t.Fatalf("fragment %d: input or previously returned record changed", i)
		}
	}

	// Completing another record must rearm compaction without a caller-supplied flag.
	buffer.contents = append(buffer.contents, '}', recordSeparator, '{')
	wantRecord := append(bytes.Clone(want.contents), '}')
	record, complete, err = buffer.next()
	want = hubRecordBuffer{contents: []byte("{"), needsCompaction: true}
	if err != nil || !complete || !bytes.Equal(record, wantRecord) || !reflect.DeepEqual(buffer, want) {
		t.Fatalf("second complete next() = %q, %v, %v; buffer = %#v", record, complete, err, buffer)
	}
	storageBefore := &buffer.contents[0]
	previousRecord := record
	record, complete, err = buffer.next()
	want.needsCompaction = false
	want.scanned = len(want.contents)
	if err != nil || complete || record != nil || !reflect.DeepEqual(buffer, want) || &buffer.contents[0] == storageBefore {
		t.Fatalf("second boundary did not detach tail: %q, %v, %v; buffer = %#v", record, complete, err, buffer)
	}
	if !bytes.Equal(previousRecord, wantRecord) || !bytes.Equal(input, inputBefore) {
		t.Error("compaction changed previously returned record or input")
	}
}

func TestHubRecordBufferHandshakeTailAndEmptyState(t *testing.T) {
	input := []byte("{}\x1e{")
	buffer := hubRecordBuffer{contents: input[3:], needsCompaction: true}
	record, complete, err := buffer.next()
	if err != nil || complete || record != nil || !reflect.DeepEqual(buffer, hubRecordBuffer{contents: []byte("{"), scanned: 1}) ||
		&buffer.contents[0] == &input[3] || string(input) != "{}\x1e{" {
		t.Fatalf("handshake tail next() = %q, %v, %v; buffer = %#v", record, complete, err, buffer)
	}
	buffer.contents = append(buffer.contents, '}', recordSeparator)
	record, complete, err = buffer.next()
	if err != nil || !complete || string(record) != "{}" ||
		!reflect.DeepEqual(buffer, hubRecordBuffer{contents: []byte{}, needsCompaction: true}) {
		t.Fatalf("complete next() = %q, %v, %v; buffer = %#v", record, complete, err, buffer)
	}
	record, complete, err = buffer.next()
	if err != nil || complete || record != nil || cap(buffer.contents) != 0 ||
		!reflect.DeepEqual(buffer, hubRecordBuffer{contents: []byte{}}) {
		t.Fatalf("empty tail next() = %q, %v, %v; buffer = %#v", record, complete, err, buffer)
	}
	var empty hubRecordBuffer
	record, complete, err = empty.next()
	if err != nil || complete || record != nil || !reflect.DeepEqual(empty, hubRecordBuffer{}) {
		t.Fatalf("zero buffer next() = %q, %v, %v; buffer = %#v", record, complete, err, empty)
	}
}

func TestHubRecordBufferSizeErrorPreservesState(t *testing.T) {
	for _, terminated := range []bool{false, true} {
		t.Run(fmt.Sprintf("terminated=%v", terminated), func(t *testing.T) {
			input := bytes.Repeat([]byte("x"), maxHubRecordSize+1)
			if terminated {
				input = append(input, recordSeparator)
			}
			buffer := hubRecordBuffer{contents: input, needsCompaction: true}
			want := hubRecordBuffer{contents: bytes.Clone(input), needsCompaction: true}
			capacityBefore := cap(buffer.contents)
			record, complete, err := buffer.next()
			if !errors.Is(err, f1engine.ErrInvalidLiveTimingData) || record != nil || complete || !reflect.DeepEqual(buffer, want) ||
				&buffer.contents[0] != &input[0] || cap(buffer.contents) != capacityBefore {
				t.Fatalf("size error changed state: record length %d, complete %v, error %v", len(record), complete, err)
			}
		})
	}
}

func TestSplitHubRecord(t *testing.T) {
	for _, test := range []struct {
		name      string
		contents  []byte
		record    []byte
		remaining []byte
		complete  bool
	}{
		{name: "nil input"},
		{name: "empty record", contents: []byte("\x1e{"), record: []byte{}, remaining: []byte("{"), complete: true},
		{name: "first only", contents: []byte("{\"type\":6}\x1e{\"type\":1}\x1e{"), record: []byte(`{"type":6}`), remaining: []byte("{\"type\":1}\x1e{"), complete: true},
		{name: "incomplete", contents: []byte("{"), remaining: []byte("{")},
	} {
		t.Run(test.name, func(t *testing.T) {
			before := bytes.Clone(test.contents)
			record, remaining, complete, err := splitHubRecord(test.contents, 0)
			if err != nil || !reflect.DeepEqual(record, test.record) ||
				!reflect.DeepEqual(remaining, test.remaining) || complete != test.complete {
				t.Errorf("splitHubRecord() = %q, %q, %v, %v", record, remaining, complete, err)
			}
			if !bytes.Equal(test.contents, before) {
				t.Error("framing mutated input")
			}
		})
	}
}

func TestSplitHubRecordSizeBoundary(t *testing.T) {
	for _, size := range []int{maxHubRecordSize, maxHubRecordSize + 1} {
		for _, terminated := range []bool{false, true} {
			name := fmt.Sprintf("size=%d/terminated=%v", size, terminated)
			t.Run(name, func(t *testing.T) {
				contents := bytes.Repeat([]byte("x"), size)
				if terminated {
					contents = append(contents, recordSeparator, '{')
				}
				before := bytes.Clone(contents)
				record, remaining, complete, err := splitHubRecord(contents, 0)
				if size > maxHubRecordSize {
					if !errors.Is(err, f1engine.ErrInvalidLiveTimingData) || record != nil || remaining != nil || complete {
						t.Errorf("oversized result: record length %d, remaining length %d, complete %v, error %v", len(record), len(remaining), complete, err)
					}
				} else if terminated {
					if err != nil || !complete || !bytes.Equal(record, before[:size]) || string(remaining) != "{" {
						t.Errorf("complete boundary: lengths %d/%d, complete %v, error %v", len(record), len(remaining), complete, err)
					}
				} else if err != nil || complete || record != nil || !bytes.Equal(remaining, before) {
					t.Errorf("incomplete boundary: lengths %d/%d, complete %v, error %v", len(record), len(remaining), complete, err)
				}
				if !bytes.Equal(contents, before) {
					t.Error("framing mutated input")
				}
			})
		}
	}
}

func TestSplitHubRecordSeparatorDenseAllocations(t *testing.T) {
	contents := bytes.Repeat([]byte{recordSeparator}, maxWebSocketMessage)
	before := bytes.Clone(contents)
	allocs := testing.AllocsPerRun(100, func() {
		record, remaining, complete, err := splitHubRecord(contents, 0)
		if err != nil || !complete || len(record) != 0 || len(remaining) != len(contents)-1 ||
			&remaining[0] != &contents[1] {
			t.Fatal("framer did not return the first empty record and remaining input view")
		}
	})
	if allocs != 0 {
		t.Errorf("allocations = %v, want zero", allocs)
	}
	if !bytes.Equal(contents, before) {
		t.Error("framing mutated input")
	}
}

func BenchmarkSplitHubRecordSeparatorDense(b *testing.B) {
	for _, size := range []int{64 * 1024, maxWebSocketMessage} {
		b.Run(fmt.Sprintf("bytes=%d", size), func(b *testing.B) {
			contents := bytes.Repeat([]byte{recordSeparator}, size)
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				record, remaining, complete, err := splitHubRecord(contents, 0)
				if err != nil || !complete || len(record) != 0 || len(remaining) != size-1 {
					b.Fatal("invalid first record")
				}
			}
		})
	}
}

func TestDecodeHubRecord(t *testing.T) {
	requestedTopics := []string{"Heartbeat", "SessionInfo", "TimingData"}
	tests := []struct {
		name          string
		record        string
		wantBatch     *f1engine.WireBatch
		wantErr       string
		wantClosed    bool
		wantReconnect bool
	}{
		{
			name:   "feed update",
			record: `{"type":1,"target":"feed","arguments":["SessionStatus",{"Status":"Started"},"2026-08-21T10:30:00.034Z"]}`,
			wantBatch: &f1engine.WireBatch{
				Source: f1engine.Feed,
				Updates: []f1engine.WireUpdate{{
					Topic:     "SessionStatus",
					Payload:   json.RawMessage(`{"Status":"Started"}`),
					Timestamp: "2026-08-21T10:30:00.034Z",
					Source:    f1engine.Feed,
				}},
			},
		},
		{
			name:   "compressed feed update",
			record: `{"type":1,"target":"feed","arguments":["CarData.z","compressed-data","2026-08-21T10:30:00.034Z"]}`,
			wantBatch: &f1engine.WireBatch{
				Source: f1engine.Feed,
				Updates: []f1engine.WireUpdate{{
					Topic:     "CarData.z",
					Payload:   json.RawMessage(`"compressed-data"`),
					Timestamp: "2026-08-21T10:30:00.034Z",
					Source:    f1engine.Feed,
				}},
			},
		},
		{
			name:   "subscription snapshot",
			record: `{"type":3,"invocationId":"0","result":{"TimingData":{"Lines":{}},"Heartbeat":{"Utc":"now"}}}`,
			wantBatch: &f1engine.WireBatch{
				Source:          f1engine.Snapshot,
				RequestedTopics: requestedTopics,
				PresentTopics:   []string{"Heartbeat", "TimingData"},
				Updates: []f1engine.WireUpdate{
					{Topic: "Heartbeat", Payload: json.RawMessage(`{"Utc":"now"}`), Source: f1engine.Snapshot},
					{Topic: "TimingData", Payload: json.RawMessage(`{"Lines":{}}`), Source: f1engine.Snapshot},
				},
			},
		},
		{
			name:   "null subscription snapshot",
			record: `{"type":3,"invocationId":"0","result":null}`,
			wantBatch: &f1engine.WireBatch{
				Source:          f1engine.Snapshot,
				RequestedTopics: requestedTopics,
				PresentTopics:   []string{},
				Updates:         []f1engine.WireUpdate{},
			},
		},
		{
			name:   "subscription completion without result and with extensions",
			record: `{"type":3,"invocationId":"0","headers":{"traceparent":"value"},"futureExtension":true}`,
			wantBatch: &f1engine.WireBatch{
				Source:          f1engine.Snapshot,
				RequestedTopics: requestedTopics,
				PresentTopics:   []string{},
				Updates:         []f1engine.WireUpdate{},
			},
		},
		{
			name:   "empty subscription snapshot",
			record: `{"type":3,"invocationId":"0","result":{}}`,
			wantBatch: &f1engine.WireBatch{
				Source:          f1engine.Snapshot,
				RequestedTopics: requestedTopics,
				PresentTopics:   []string{},
				Updates:         []f1engine.WireUpdate{},
			},
		},
		{
			name:   "present null topic",
			record: `{"type":3,"invocationId":"0","result":{"SessionInfo":null}}`,
			wantBatch: &f1engine.WireBatch{
				Source:          f1engine.Snapshot,
				RequestedTopics: requestedTopics,
				PresentTopics:   []string{"SessionInfo"},
				Updates: []f1engine.WireUpdate{{
					Topic:   "SessionInfo",
					Payload: json.RawMessage(`null`),
					Source:  f1engine.Snapshot,
				}},
			},
		},
		{name: "ping", record: `{"type":6}`},
		{name: "other target", record: `{"type":1,"target":"other","arguments":[]}`},
		{name: "other completion", record: `{"type":3,"invocationId":"other","result":{}}`},
		{name: "close", record: `{"type":7}`, wantClosed: true},
		{name: "close with reconnect", record: `{"type":7,"allowReconnect":true}`, wantReconnect: true},
		{name: "close with invalid error", record: `{"type":7,"error":123}`, wantErr: "decode"},
		{name: "close with null error", record: `{"type":7,"error":null}`, wantErr: "decode"},
		{name: "subscription error", record: `{"type":3,"invocationId":"0","error":"denied"}`, wantErr: "rejected"},
		{name: "missing completion invocation ID", record: `{"type":3,"result":{}}`, wantErr: "invocation ID"},
		{name: "result and error", record: `{"type":3,"invocationId":"0","result":null,"error":"denied"}`, wantErr: "both result and error"},
		{name: "empty completion error", record: `{"type":3,"invocationId":"0","error":""}`, wantErr: "error is invalid"},
		{name: "duplicate completion result", record: `{"type":3,"invocationId":"0","result":{},"result":null}`, wantErr: "duplicate field"},
		{name: "case-mismatched completion result", record: `{"type":3,"invocationId":"0","Result":{}}`, wantErr: "case-sensitive"},
		{name: "non-object subscription result", record: `{"type":3,"invocationId":"0","result":[]}`, wantErr: "decode"},
		{name: "unrequested snapshot topic", record: `{"type":3,"invocationId":"0","result":{"WeatherData":{}}}`, wantErr: "unrequested"},
		{name: "duplicate snapshot topic", record: `{"type":3,"invocationId":"0","result":{"SessionInfo":{"Key":1},"SessionInfo":{"Key":2}}}`, wantErr: "duplicate"},
		{name: "invalid UTF-8 target", record: "{\"type\":1,\"target\":\"fee\xffd\"}", wantErr: "UTF-8"},
		{name: "invalid UTF-8 feed topic", record: "{\"type\":1,\"target\":\"feed\",\"arguments\":[\"\xff\",{},\"2026-08-21T10:30:00Z\"]}", wantErr: "UTF-8"},
		{name: "invalid feed arguments", record: `{"type":1,"target":"feed","arguments":[]}`, wantErr: "want 3"},
		{name: "missing type", record: `{}`, wantErr: "missing type"},
		{name: "malformed", record: `{`, wantErr: "decode"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			batch, err := decodeHubRecord([]byte(test.record), requestedTopics)
			if test.wantReconnect {
				if !errors.Is(err, errSignalRReconnectAllowed) {
					t.Fatalf("decodeHubRecord() error = %v, want reconnect allowed", err)
				}
				return
			}
			if test.wantClosed {
				if !errors.Is(err, errSignalRClosed) {
					t.Fatalf("decodeHubRecord() error = %v, want connection closed", err)
				}
				return
			}
			if test.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), test.wantErr) {
					t.Fatalf("decodeHubRecord() error = %v, want containing %q", err, test.wantErr)
				}
				if !errors.Is(err, f1engine.ErrInvalidLiveTimingData) {
					t.Errorf("decodeHubRecord() error does not wrap errInvalidLiveTimingData")
				}
				return
			}
			if err != nil {
				t.Fatalf("decodeHubRecord() error = %v", err)
			}
			if !reflect.DeepEqual(batch, test.wantBatch) {
				t.Errorf("decodeHubRecord() batch = %#v, want %#v", batch, test.wantBatch)
			}
		})
	}
}

func TestDecodeSubscriptionCompletionCopiesRequestedTopics(t *testing.T) {
	requestedTopics := []string{"SessionInfo"}
	batch, err := decodeHubRecord(
		[]byte(`{"type":3,"invocationId":"0","result":{}}`),
		requestedTopics,
	)
	if err != nil {
		t.Fatalf("decodeHubRecord() error = %v", err)
	}
	requestedTopics[0] = "changed"
	if got := batch.RequestedTopics[0]; got != "SessionInfo" {
		t.Errorf("batch requested topic = %q, want SessionInfo", got)
	}
}

func TestDecodeSubscriptionCompletionRequiresRequestedTopics(t *testing.T) {
	_, err := decodeHubRecord([]byte(`{"type":3,"invocationId":"0","result":{}}`), nil)
	if err == nil || !strings.Contains(err.Error(), "no requested topics") {
		t.Fatalf("decodeHubRecord() error = %v, want requested-topics error", err)
	}
	if !errors.Is(err, f1engine.ErrInvalidLiveTimingData) {
		t.Errorf("decodeHubRecord() error does not wrap errInvalidLiveTimingData")
	}

	_, err = decodeHubRecord(
		[]byte(`{"type":3,"invocationId":"0","result":{}}`),
		[]string{"SessionInfo", "SessionInfo"},
	)
	if err == nil || !errors.Is(err, f1engine.ErrInvalidLiveTimingData) {
		t.Fatalf("decodeHubRecord() duplicate requested topics error = %v", err)
	}
}

func TestFragmentScanStartsAtCursor(t *testing.T) {
	// A separator planted in the already-scanned prefix is a white-box probe:
	// restarting the search would find it. Production never mutates that prefix.
	// Check both the shared handshake/hub framer and the hub buffer's wiring.
	for _, suffix := range []string{"", "y", "y\x1etail"} {
		t.Run(fmt.Sprintf("suffix=%q", suffix), func(t *testing.T) {
			input := []byte("xxx")
			buffer := hubRecordBuffer{contents: input}
			if record, complete, err := buffer.next(); record != nil || complete || err != nil ||
				!reflect.DeepEqual(buffer, hubRecordBuffer{contents: []byte("xxx"), scanned: 3}) {
				t.Fatalf("initial scan = %q, %v, %v; state = %#v", record, complete, err, buffer)
			}
			buffer.contents[0] = recordSeparator
			buffer.contents = append(buffer.contents, suffix...)
			contents := buffer.contents
			before := bytes.Clone(buffer.contents)
			wantComplete := strings.Contains(suffix, "\x1e")
			var wantRecord []byte
			wantRemaining := before
			want := hubRecordBuffer{contents: before, scanned: len(before)}
			if wantComplete {
				wantRecord = before[:4]
				wantRemaining = []byte("tail")
				want = hubRecordBuffer{contents: wantRemaining, needsCompaction: true}
			}
			record, remaining, complete := splitFirstRecord(buffer.contents, 3)
			if !reflect.DeepEqual(record, wantRecord) || !reflect.DeepEqual(remaining, wantRemaining) || complete != wantComplete {
				t.Fatalf("shared framer rescanned prefix: %q, %q, %v", record, remaining, complete)
			}
			record, complete, err := buffer.next()
			if err != nil || complete != wantComplete || !reflect.DeepEqual(record, wantRecord) || !reflect.DeepEqual(buffer, want) {
				t.Fatalf("buffer scan = %q, %v, %v; state = %#v, want %#v", record, complete, err, buffer, want)
			}
			if !bytes.Equal(contents, before) {
				t.Fatal("unexpected input change")
			}
		})
	}
}

func TestHubRecordBufferTinyFragmentProgress(t *testing.T) {
	// Include a consumed prefix so the first incomplete check must compact.
	input := []byte("previous\x1e")
	buffer := hubRecordBuffer{contents: input}
	record, complete, err := buffer.next()
	if err != nil || !complete || string(record) != "previous" ||
		!reflect.DeepEqual(buffer, hubRecordBuffer{contents: []byte{}, needsCompaction: true}) {
		t.Fatalf("prefix = %q, %v, %v; state = %#v", record, complete, err, buffer)
	}
	for size := 1; size <= 4096; size++ {
		buffer.contents = append(buffer.contents, 'x')
		for check := 0; check < 2; check++ { // Repeated call models an empty fragment.
			record, complete, err = buffer.next()
			want := hubRecordBuffer{contents: bytes.Repeat([]byte("x"), size), scanned: size}
			if err != nil || complete || record != nil || !reflect.DeepEqual(buffer, want) {
				t.Fatalf("byte %d check %d: result %q, %v, %v; cursor %d", size, check, record, complete, err, buffer.scanned)
			}
		}
	}
	buffer.contents = append(buffer.contents, []byte("\x1e\x1ey\x1ez")...)
	for _, test := range []struct {
		record string
		tail   string
	}{
		{strings.Repeat("x", 4096), "\x1ey\x1ez"},
		{"", "y\x1ez"},
		{"y", "z"},
	} {
		record, complete, err = buffer.next()
		want := hubRecordBuffer{contents: []byte(test.tail), needsCompaction: true}
		if err != nil || !complete || string(record) != test.record || !reflect.DeepEqual(buffer, want) {
			t.Fatalf("consumption = length %d, %v, %v; state = %#v", len(record), complete, err, buffer)
		}
	}
	record, complete, err = buffer.next()
	if err != nil || complete || record != nil ||
		!reflect.DeepEqual(buffer, hubRecordBuffer{contents: []byte("z"), scanned: 1}) || string(input) != "previous\x1e" {
		t.Fatalf("tail = %q, %v, %v; state = %#v", record, complete, err, buffer)
	}
}

func TestHubRecordBufferFragmentedSizeBoundary(t *testing.T) {
	for _, extra := range []string{"", "\x1e", "x", "x\x1e"} {
		t.Run(fmt.Sprintf("extra=%q", extra), func(t *testing.T) {
			buffer := hubRecordBuffer{contents: bytes.Repeat([]byte("x"), maxHubRecordSize)}
			record, complete, err := buffer.next()
			if err != nil || complete || record != nil || buffer.scanned != maxHubRecordSize {
				t.Fatalf("exact incomplete bound = length %d, %v, %v; cursor %d", len(record), complete, err, buffer.scanned)
			}
			buffer.contents = append(buffer.contents, extra...)
			contents := buffer.contents
			before := bytes.Clone(buffer.contents)
			storage, capacity := &buffer.contents[0], cap(buffer.contents)
			want := hubRecordBuffer{contents: before, scanned: maxHubRecordSize}
			record, complete, err = buffer.next()
			if strings.HasPrefix(extra, "x") {
				if !errors.Is(err, f1engine.ErrInvalidLiveTimingData) || record != nil || complete ||
					!reflect.DeepEqual(buffer, want) || &buffer.contents[0] != storage || cap(buffer.contents) != capacity {
					t.Fatalf("overflow changed buffer: length %d, %v, %v; cursor %d", len(record), complete, err, buffer.scanned)
				}
			} else if extra == "\x1e" {
				if err != nil || !complete || !bytes.Equal(record, before[:maxHubRecordSize]) || &record[0] != storage ||
					!reflect.DeepEqual(buffer, hubRecordBuffer{contents: []byte{}, needsCompaction: true}) {
					t.Fatalf("exact complete bound = length %d, %v, %v; cursor %d", len(record), complete, err, buffer.scanned)
				}
			} else if err != nil || complete || record != nil || !reflect.DeepEqual(buffer, want) || &buffer.contents[0] != storage {
				t.Fatalf("empty fragment = length %d, %v, %v; cursor %d", len(record), complete, err, buffer.scanned)
			}
			if !bytes.Equal(contents, before) {
				t.Fatal("framing changed input")
			}
		})
	}
}

func TestHandshakeTinyFragments(t *testing.T) {
	// Synthetic JSON padding reaches the exact handshake bound. The hub tail is
	// larger than that bound and must be returned untouched, never scanned here.
	response := "{" + strings.Repeat(" ", maxHandshakeResponseSize-2) + "}"
	tail := strings.Repeat("x", maxHandshakeResponseSize+1) + "\x1e"
	socket := &livenessSocket{reads: make(chan livenessRead, len(response)*2+2)}
	for i := range response {
		socket.reads <- livenessRead{contents: response[i : i+1]}
		socket.reads <- livenessRead{} // Empty successful text fragment.
	}
	socket.reads <- livenessRead{contents: "\x1e" + tail}
	socket.reads <- livenessRead{err: errors.New("unexpected extra read")}
	pending, err := readHandshakeResponse(t.Context(), socket)
	if err != nil || string(pending) != tail || len(socket.reads) != 1 || socket.written() != nil {
		t.Fatalf("handshake = pending length %d, %v; unread messages %d", len(pending), err, len(socket.reads))
	}
}

func TestHandshakeFragmentFailuresDiscardPending(t *testing.T) {
	for _, test := range []struct {
		name   string
		prefix string
		last   livenessRead
		want   string
	}{
		{"incomplete plus one", strings.Repeat(" ", maxHandshakeResponseSize), livenessRead{contents: "x"}, fmt.Sprintf("invalid F1 live timing data: SignalR handshake response exceeds %d bytes", maxHandshakeResponseSize)},
		{"complete plus one", strings.Repeat(" ", maxHandshakeResponseSize), livenessRead{contents: "x\x1e" + incrementalFeedC}, fmt.Sprintf("invalid F1 live timing data: SignalR handshake response exceeds %d bytes", maxHandshakeResponseSize)},
		{"empty record", "", livenessRead{contents: "\x1e" + incrementalFeedC}, "invalid F1 live timing data: decode SignalR handshake response"},
		{"malformed JSON", "{", livenessRead{contents: "x}\x1e" + incrementalFeedC}, "invalid F1 live timing data: decode SignalR handshake response"},
		{"read failure", "{", livenessRead{contents: "}\x1e" + incrementalFeedC, err: errors.New("synthetic-private-reason")}, "read SignalR handshake failed"},
		{"invalid WebSocket read", "{", livenessRead{contents: "}\x1e" + incrementalFeedC, err: websocket.ErrMessageTooBig}, "invalid F1 live timing data: SignalR handshake WebSocket data is invalid"},
	} {
		t.Run(test.name, func(t *testing.T) {
			socket := &livenessSocket{reads: make(chan livenessRead, 4)}
			socket.reads <- livenessRead{contents: test.prefix}
			socket.reads <- livenessRead{}
			socket.reads <- test.last
			socket.reads <- livenessRead{err: errors.New("unexpected extra read")}
			pending, err := readHandshakeResponse(t.Context(), socket)
			wantInvalid := strings.HasPrefix(test.want, "invalid F1 live timing data:")
			if err == nil || err.Error() != test.want || errors.Is(err, f1engine.ErrInvalidLiveTimingData) != wantInvalid ||
				pending != nil || len(socket.reads) != 1 || socket.written() != nil {
				t.Fatalf("handshake = %q, %v; unread messages %d", pending, err, len(socket.reads))
			}
		})
	}
}

func TestIncrementalTinyFragmentsStopAtFailure(t *testing.T) {
	for _, test := range []struct {
		name string
		last livenessRead
		want string
	}{
		{"invalid record", livenessRead{contents: "\x1e" + incrementalFeedC}, "invalid F1 live timing data: decode SignalR hub message"},
		{"failed read completing record", livenessRead{contents: incrementalFeedC[1:], err: errors.New("synthetic-private-reason")}, "read F1 live timing message failed"},
		{"invalid WebSocket read completing record", livenessRead{contents: incrementalFeedC[1:], err: websocket.ErrMessageTooBig}, "invalid F1 live timing data: F1 live timing WebSocket data is invalid"},
	} {
		t.Run(test.name, func(t *testing.T) {
			socket := &livenessSocket{reads: make(chan livenessRead, len(incrementalFeedA)*2+3)}
			for i := range incrementalFeedA {
				socket.reads <- livenessRead{contents: incrementalFeedA[i : i+1]}
				socket.reads <- livenessRead{}
			}
			socket.reads <- livenessRead{contents: "{"}
			socket.reads <- test.last
			socket.reads <- livenessRead{err: errors.New("unexpected extra read")}
			connection := &signalRConnection{conn: socket, requestedTopics: []string{"SessionStatus"}}
			var batches []f1engine.WireBatch
			err := connection.read(t.Context(), func(_ context.Context, batch f1engine.WireBatch) error {
				batches = append(batches, batch)
				return nil
			})
			wantInvalid := strings.HasPrefix(test.want, "invalid F1 live timing data:")
			if err == nil || err.Error() != test.want || errors.Is(err, f1engine.ErrInvalidLiveTimingData) != wantInvalid ||
				!reflect.DeepEqual(batches, []f1engine.WireBatch{incrementalWantFeed("Started", "2026-08-21T10:30:00Z")}) ||
				!reflect.DeepEqual(connection.requestedTopics, []string{"SessionStatus"}) || connection.pending != nil || len(socket.reads) != 1 {
				t.Fatalf("read = %#v, %v; state = %#v; unread messages %d", batches, err, connection, len(socket.reads))
			}
		})
	}
}

// Preallocated storage isolates separator scanning from append growth. Each
// successful fragment contributes one byte to a single incomplete record.
func BenchmarkHubRecordBufferTinyFragments(b *testing.B) {
	for _, size := range []int{16 * 1024, 64 * 1024, 256 * 1024} {
		b.Run(fmt.Sprintf("bytes=%d", size), func(b *testing.B) {
			storage := bytes.Repeat([]byte("x"), size+1)
			storage[size] = recordSeparator
			b.SetBytes(int64(size + 1))
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				buffer := hubRecordBuffer{contents: storage[:0]}
				for end := 1; end <= size; end++ {
					buffer.contents = storage[:end]
					if record, complete, err := buffer.next(); record != nil || complete || err != nil {
						b.Fatal("unexpected incomplete result")
					}
				}
				buffer.contents = storage
				if record, complete, err := buffer.next(); len(record) != size || !complete || err != nil {
					b.Fatal("unexpected complete result")
				}
			}
		})
	}
}

// Synthetic SignalR records exercise transport boundaries, not source semantics.
const incrementalFeedA = `{"type":1,"target":"feed","arguments":["SessionStatus",{"Status":"Started"},"2026-08-21T10:30:00Z"]}` + "\x1e"
const incrementalFeedC = `{"type":1,"target":"feed","arguments":["SessionStatus",{"Status":"Finished"},"2026-08-21T10:31:00Z"]}` + "\x1e"
const incrementalClose = "{\"type\":7}\x1e"

func incrementalWantFeed(status, timestamp string) f1engine.WireBatch {
	return f1engine.WireBatch{
		Source: f1engine.Feed,
		Updates: []f1engine.WireUpdate{{
			Topic: "SessionStatus", Payload: json.RawMessage(`{"Status":"` + status + `"}`),
			Timestamp: timestamp, Source: f1engine.Feed,
		}},
	}
}

func TestIncrementalReadCommitsBeforeInvalidRecord(t *testing.T) {
	for _, test := range []struct {
		name string
		bad  string
		tail bool
	}{
		{name: "malformed JSON", bad: "{\x1e"},
		{name: "malformed envelope", bad: "{\"type\":1,\"target\":\"feed\",\"arguments\":[]}\x1e"},
		{name: "empty record", bad: "\x1e"},
		{name: "oversized complete", bad: strings.Repeat("x", maxHubRecordSize+1) + "\x1e"},
		{name: "oversized incomplete tail", bad: strings.Repeat("x", maxHubRecordSize+1), tail: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			contents := []byte(incrementalFeedA + test.bad)
			if !test.tail {
				contents = append(contents, incrementalFeedC...)
			}
			before := bytes.Clone(contents)
			connection := incrementalTestConnection(t, [][]byte{contents}, false)
			connection.requestedTopics = []string{"SessionStatus"}
			var got []f1engine.WireBatch
			err := connection.read(t.Context(), func(_ context.Context, batch f1engine.WireBatch) error {
				got = append(got, batch)
				return nil
			})
			if !errors.Is(err, f1engine.ErrInvalidLiveTimingData) {
				t.Fatalf("read() error = %v, want invalid data", err)
			}
			want := []f1engine.WireBatch{incrementalWantFeed("Started", "2026-08-21T10:30:00Z")}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("batches = %#v, want %#v", got, want)
			}
			if !bytes.Equal(contents, before) || connection.pending != nil ||
				!reflect.DeepEqual(connection.requestedTopics, []string{"SessionStatus"}) {
				t.Error("input or subscription state changed, or pending data retained")
			}
		})
	}
}

func TestIncrementalReadCancellationBetweenRecords(t *testing.T) {
	for _, alreadyCanceled := range []bool{false, true} {
		t.Run(map[bool]string{false: "after A", true: "before A"}[alreadyCanceled], func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if alreadyCanceled {
				cancel()
			}
			pending := []byte(incrementalFeedA + `{"type":6}` + "\x1e" + incrementalFeedC + incrementalClose)
			before := bytes.Clone(pending)
			connection := &signalRConnection{pending: pending, requestedTopics: []string{"SessionStatus"}}
			var got []f1engine.WireBatch
			err := connection.read(ctx, func(_ context.Context, batch f1engine.WireBatch) error {
				got = append(got, batch)
				cancel()
				return nil
			})
			if !errors.Is(err, context.Canceled) {
				t.Errorf("read() error = %v, want canceled", err)
			}
			var want []f1engine.WireBatch
			if !alreadyCanceled {
				want = []f1engine.WireBatch{incrementalWantFeed("Started", "2026-08-21T10:30:00Z")}
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("batches = %#v, want %#v", got, want)
			}
			if !bytes.Equal(pending, before) || connection.pending != nil ||
				!reflect.DeepEqual(connection.requestedTopics, []string{"SessionStatus"}) {
				t.Error("input or subscription state changed, or pending data retained")
			}
		})
	}
}

func TestIncrementalReadFragmentationAndHandshakePending(t *testing.T) {
	snapshot := `{"type":3,"invocationId":"0","result":{"SessionStatus":{"Status":"Inactive"},"Heartbeat":{"Utc":"now"}}}` + "\x1e"
	want := []f1engine.WireBatch{
		{
			Source:          f1engine.Snapshot,
			RequestedTopics: []string{"SessionStatus", "Heartbeat"},
			PresentTopics:   []string{"Heartbeat", "SessionStatus"},
			Updates: []f1engine.WireUpdate{
				{Topic: "Heartbeat", Payload: json.RawMessage(`{"Utc":"now"}`), Source: f1engine.Snapshot},
				{Topic: "SessionStatus", Payload: json.RawMessage(`{"Status":"Inactive"}`), Source: f1engine.Snapshot},
			},
		},
		incrementalWantFeed("Started", "2026-08-21T10:30:00Z"),
		incrementalWantFeed("Finished", "2026-08-21T10:31:00Z"),
	}
	for _, test := range []struct {
		name      string
		chunks    [][]byte
		handshake bool
	}{
		{name: "one message", chunks: [][]byte{[]byte(snapshot + incrementalFeedA + incrementalFeedC + incrementalClose)}},
		{name: "fragmented messages", chunks: [][]byte{
			[]byte(snapshot[:11]), []byte(snapshot[11:] + incrementalFeedA[:5]),
			{}, []byte(incrementalFeedA[5 : len(incrementalFeedA)-1]),
			[]byte("\x1e" + incrementalFeedC + incrementalClose),
		}},
		{name: "complete handshake pending", handshake: true, chunks: [][]byte{[]byte(snapshot + incrementalFeedA + incrementalFeedC + incrementalClose)}},
		{name: "partial handshake pending", handshake: true, chunks: [][]byte{
			[]byte(snapshot + incrementalFeedA[:5]), []byte(incrementalFeedA[5:] + incrementalFeedC + incrementalClose),
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			connection := incrementalTestConnection(t, test.chunks, test.handshake)
			requested := []string{"SessionStatus", "Heartbeat"}
			connection.requestedTopics = requested
			pendingBefore := bytes.Clone(connection.pending)
			pending := connection.pending
			var got []f1engine.WireBatch
			err := connection.read(t.Context(), func(_ context.Context, batch f1engine.WireBatch) error {
				if connection.requestedTopics != nil {
					t.Error("subscription state not cleared before snapshot callback")
				}
				got = append(got, batch)
				return nil
			})
			if !errors.Is(err, errSignalRClosed) || !reflect.DeepEqual(got, want) {
				t.Errorf("read() = %#v, %v, want %#v and closed", got, err, want)
			}
			if connection.pending != nil || connection.requestedTopics != nil ||
				!bytes.Equal(pending, pendingBefore) || !reflect.DeepEqual(requested, []string{"SessionStatus", "Heartbeat"}) {
				t.Error("unexpected pending, requested topics, or input mutation")
			}
		})
	}
}

func TestIncrementalReadStopsInWireOrder(t *testing.T) {
	snapshot := `{"type":3,"invocationId":"0","result":{}}` + "\x1e"
	for _, test := range []struct {
		name       string
		contents   string
		want       []f1engine.WireBatch
		wantTopics []string
		wantErr    error
	}{
		{
			name: "duplicate completion", contents: snapshot + snapshot + incrementalFeedC,
			want:    []f1engine.WireBatch{{Source: f1engine.Snapshot, RequestedTopics: []string{"SessionStatus"}, PresentTopics: []string{}, Updates: []f1engine.WireUpdate{}}},
			wantErr: f1engine.ErrInvalidLiveTimingData,
		},
		{
			name: "close before oversized record", contents: incrementalFeedA + incrementalClose + strings.Repeat("x", maxHubRecordSize+1) + "\x1e" + incrementalFeedC,
			want:       []f1engine.WireBatch{incrementalWantFeed("Started", "2026-08-21T10:30:00Z")},
			wantTopics: []string{"SessionStatus"}, wantErr: errSignalRClosed,
		},
		{
			name: "reconnect close before invalid record", contents: incrementalFeedA + `{"type":7,"allowReconnect":true}` + "\x1e{\x1e" + incrementalFeedC,
			want:       []f1engine.WireBatch{incrementalWantFeed("Started", "2026-08-21T10:30:00Z")},
			wantTopics: []string{"SessionStatus"}, wantErr: errSignalRReconnectAllowed,
		},
		{
			name: "invalid before close", contents: incrementalFeedA + "{\x1e" + incrementalClose,
			want:       []f1engine.WireBatch{incrementalWantFeed("Started", "2026-08-21T10:30:00Z")},
			wantTopics: []string{"SessionStatus"}, wantErr: f1engine.ErrInvalidLiveTimingData,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			pending := []byte(test.contents)
			connection := &signalRConnection{pending: pending, requestedTopics: []string{"SessionStatus"}}
			var got []f1engine.WireBatch
			err := connection.read(t.Context(), func(_ context.Context, batch f1engine.WireBatch) error {
				got = append(got, batch)
				return nil
			})
			if !errors.Is(err, test.wantErr) || !reflect.DeepEqual(got, test.want) {
				t.Errorf("read() = %#v, %v, want %#v, %v", got, err, test.want, test.wantErr)
			}
			if connection.pending != nil || !reflect.DeepEqual(connection.requestedTopics, test.wantTopics) || string(pending) != test.contents {
				t.Error("unexpected pending, subscription state, or input mutation")
			}
		})
	}
}

func TestIncrementalReadDiscardsErroredWebSocketMessage(t *testing.T) {
	// A complete hub record inside a message that exceeds the WebSocket read
	// limit must never be delivered, even though the transport read returns bytes.
	connection := incrementalTestConnection(t, [][]byte{[]byte(incrementalFeedA + incrementalFeedC)}, false)
	connection.conn.SetReadLimit(int64(len(incrementalFeedA)))
	connection.requestedTopics = []string{"SessionStatus"}
	var got []f1engine.WireBatch
	err := connection.read(t.Context(), func(_ context.Context, batch f1engine.WireBatch) error {
		got = append(got, batch)
		return nil
	})
	if !errors.Is(err, f1engine.ErrInvalidLiveTimingData) || got != nil || connection.pending != nil ||
		!reflect.DeepEqual(connection.requestedTopics, []string{"SessionStatus"}) {
		t.Errorf("read() = %#v, %v, state = %#v", got, err, connection)
	}
}

func TestIncrementalReadNormalizationKeepsSnapshotAtomic(t *testing.T) {
	valid := compressedJSONPayload(t, []byte(`{"Entries":[]}`))
	invalid := compressedJSONPayload(t, []byte(`{`))
	pending := []byte(`{"type":3,"invocationId":"0","result":{"CarData.z":` + string(valid) + `,"Position.z":` + string(invalid) + `}}` + "\x1e" + incrementalFeedC)
	before := bytes.Clone(pending)
	requested := []string{"CarData.z", "Position.z"}
	connection := &signalRConnection{pending: pending, requestedTopics: requested}
	wantWire := f1engine.WireBatch{
		Source:          f1engine.Snapshot,
		RequestedTopics: []string{"CarData.z", "Position.z"}, PresentTopics: []string{"CarData.z", "Position.z"},
		Updates: []f1engine.WireUpdate{
			{Topic: "CarData.z", Payload: bytes.Clone(valid), Source: f1engine.Snapshot},
			{Topic: "Position.z", Payload: bytes.Clone(invalid), Source: f1engine.Snapshot},
		},
	}
	var wire []f1engine.WireBatch
	var normalized []f1engine.Batch
	err := connection.read(t.Context(), func(_ context.Context, batch f1engine.WireBatch) error {
		wire = append(wire, batch)
		result, err := f1engine.NormalizeBatch(batch, time.Date(2026, 8, 21, 10, 30, 0, 0, time.UTC))
		if !reflect.DeepEqual(batch, wantWire) {
			t.Error("normalization mutated wire batch")
		}
		if err != nil {
			if !reflect.DeepEqual(result, f1engine.Batch{}) {
				t.Errorf("failed normalization returned partial batch: %#v", result)
			}
			return err
		}
		normalized = append(normalized, result)
		return nil
	})
	if !errors.Is(err, f1engine.ErrInvalidLiveTimingData) || !strings.Contains(err.Error(), "update 1:") ||
		!reflect.DeepEqual(wire, []f1engine.WireBatch{wantWire}) || normalized != nil {
		t.Errorf("read() wire = %#v, normalized = %#v, error = %v", wire, normalized, err)
	}
	if connection.pending != nil || connection.requestedTopics != nil || !bytes.Equal(pending, before) ||
		!reflect.DeepEqual(requested, []string{"CarData.z", "Position.z"}) {
		t.Error("unexpected pending, subscription state, or input mutation")
	}
}

// All writes are local successful WebSocket messages. The optional handshake
// puts the first chunk in the real handshake's pending buffer.
func incrementalTestConnection(t *testing.T, chunks [][]byte, handshake bool) *signalRConnection {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	t.Cleanup(cancel)
	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Errorf("Accept() error = %v", err)
			return
		}
		defer conn.CloseNow()
		if handshake {
			_, request, err := conn.Read(ctx)
			if err != nil || string(request) != handshakeRequest {
				t.Errorf("handshake = %q, %v", request, err)
				return
			}
		}
		for i, chunk := range chunks {
			if handshake && i == 0 {
				chunk = append([]byte("{}\x1e"), chunk...)
			}
			if err := conn.Write(ctx, websocket.MessageText, chunk); err != nil {
				t.Errorf("Write() error = %v", err)
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatalf("Dial() error = %v", err)
	}
	conn.SetReadLimit(maxWebSocketMessage)
	t.Cleanup(func() {
		_ = conn.CloseNow()
		<-done
	})
	connection := &signalRConnection{conn: conn}
	if handshake {
		connection.pending, err = exchangeHandshake(ctx, conn)
		if err != nil {
			t.Fatalf("exchangeHandshake() error = %v", err)
		}
	}
	return connection
}

// Synthetic nesting probes, not live F1 samples. The malformed scalar at the
// leaf also verifies that depth validation never materializes opaque strings.
func nestedJSONArrays(depth int) string {
	return strings.Repeat("[", depth) + `"\uD800"` + strings.Repeat("]", depth)
}

type rawJSONTestMember struct{ key, value string }

// Shallow grammar/member oracle from the outer Token + per-value Decode pattern
// in protocol.go at b222a3c305a8e3b03ad0eae03b98de5c1b1a978e. Its callers stay
// below nesting limits because mixed Token/Decode depth accounting is not stable
// across Go releases. Production must never use Token to validate a key after
// its lossy conversion.
func shallowJSONMemberOracle(raw []byte) ([]rawJSONTestMember, error) {
	if !utf8.Valid(raw) {
		return nil, f1engine.ErrJSONUTF8
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return nil, f1engine.ErrJSONObject
	}
	var members []rawJSONTestMember
	for decoder.More() {
		start := decoder.InputOffset()
		token, err := decoder.Token()
		if _, ok := token.(string); err != nil || !ok {
			return nil, f1engine.ErrJSONSyntax
		}
		key := bytes.TrimLeft(raw[start:decoder.InputOffset()], " \t\r\n,")
		var value json.RawMessage
		if err := decoder.Decode(&value); err != nil {
			return nil, f1engine.ErrJSONSyntax
		}
		members = append(members, rawJSONTestMember{string(key), string(value)})
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') {
		return nil, f1engine.ErrJSONSyntax
	}
	if err := decoder.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		return nil, f1engine.ErrJSONSyntax
	}
	return members, nil
}

func TestUnicodeControlsDepthHubBoundaries(t *testing.T) {
	for _, kind := range []string{"feed", "snapshot", "opaque extension"} {
		for _, extra := range []int{0, 1} {
			t.Run(fmt.Sprintf("%s/limit+%d", kind, extra), func(t *testing.T) {
				depth := 9999 + extra // arguments array or snapshot result adds one.
				if kind == "opaque extension" {
					depth++ // The extension is itself a hub member value.
				}
				payload := nestedJSONArrays(depth)
				var record string
				var want *f1engine.WireBatch
				requested := []string{"SessionInfo", "Heartbeat"}
				switch kind {
				case "feed":
					record = `{"type":1,"target":"feed","arguments":["SessionInfo",` + payload + `,"2026-08-21T10:30:30Z"]}`
					want = &f1engine.WireBatch{Source: f1engine.Feed, Updates: []f1engine.WireUpdate{{Topic: "SessionInfo", Payload: json.RawMessage(payload), Timestamp: "2026-08-21T10:30:30Z", Source: f1engine.Feed}}}
				case "snapshot":
					record = `{"type":3,"invocationId":"0","result":{"Heartbeat":{},"SessionInfo":` + payload + `}}`
					want = &f1engine.WireBatch{Source: f1engine.Snapshot, RequestedTopics: requested, PresentTopics: []string{"Heartbeat", "SessionInfo"}, Updates: []f1engine.WireUpdate{
						{Topic: "Heartbeat", Payload: json.RawMessage(`{}`), Source: f1engine.Snapshot},
						{Topic: "SessionInfo", Payload: json.RawMessage(payload), Source: f1engine.Snapshot},
					}}
				case "opaque extension":
					record = `{"type":6,"extension":` + payload + `}`
				}
				input := []byte(record)
				if len(input) >= maxHubRecordSize || len(input) >= maxWebSocketMessage {
					t.Fatal("depth probe exceeds wire byte caps")
				}
				got, err := decodeHubRecord(input, requested)
				if extra == 1 {
					if got != nil || !errors.Is(err, f1engine.ErrInvalidLiveTimingData) {
						t.Fatalf("over-depth returned partial batch or wrong error: %v", err)
					}
				} else if err != nil || !reflect.DeepEqual(got, want) {
					t.Fatalf("previously accepted depth %d: error=%v, full batch match=%t", depth, err, reflect.DeepEqual(got, want))
				}
				if string(input) != record {
					t.Error("depth validation changed wire input")
				}
			})
		}
	}
}

func TestUnicodeControlsDepthSnapshotMemberBoundary(t *testing.T) {
	for _, depth := range []int{10000, 10001} {
		payload := nestedJSONArrays(depth)
		result := []byte(`{"Heartbeat":{},"SessionInfo":` + payload + `}`)
		before := bytes.Clone(result)
		if len(result) >= maxHubRecordSize {
			t.Fatal("snapshot probe exceeds record byte cap")
		}
		topics, payloads, err := decodeSubscriptionSnapshot(result, map[string]struct{}{"Heartbeat": {}, "SessionInfo": {}})
		if depth == 10001 {
			if topics != nil || payloads != nil || !errors.Is(err, f1engine.ErrInvalidLiveTimingData) {
				t.Errorf("over-depth snapshot returned partial state: %v", err)
			}
		} else if err != nil || !reflect.DeepEqual(topics, []string{"Heartbeat", "SessionInfo"}) || !reflect.DeepEqual(payloads, map[string]json.RawMessage{"Heartbeat": json.RawMessage(`{}`), "SessionInfo": json.RawMessage(payload)}) {
			t.Errorf("previously accepted snapshot member depth: %v", err)
		}
		if !bytes.Equal(result, before) {
			t.Error("snapshot validation changed input")
		}
	}
}

func TestRawJSONObjectDepthProfiles(t *testing.T) {
	for _, profile := range []struct {
		name       string
		visit      func([]byte, func(json.RawMessage, json.RawMessage) error) error
		valueLimit int
	}{
		{"whole object", f1engine.VisitRawJSONObject, 9999},
		{"member value", f1engine.VisitRawJSONObjectMembers, 10000},
	} {
		for _, depth := range []int{9999, 10000, 10001} {
			t.Run(fmt.Sprintf("%s/value-depth=%d", profile.name, depth), func(t *testing.T) {
				payload := nestedJSONArrays(depth)
				// Two deep values prove that nesting resets independently per value.
				raw := []byte(` {"first":true,"deep":` + payload + `,"de\u0065p":` + payload + `} `)
				before := bytes.Clone(raw)
				var got []rawJSONTestMember
				err := profile.visit(raw, func(key, value json.RawMessage) error {
					got = append(got, rawJSONTestMember{string(key), string(value)})
					return nil
				})
				if depth > profile.valueLimit {
					if err != f1engine.ErrJSONSyntax || got != nil {
						t.Fatalf("over-depth profile: err=%v, callbacks=%d", err, len(got))
					}
				} else {
					want := []rawJSONTestMember{{`"first"`, `true`}, {`"deep"`, payload}, {`"de\u0065p"`, payload}}
					if err != nil || !reflect.DeepEqual(got, want) {
						t.Fatalf("accepted profile: err=%v, complete member match=%t", err, reflect.DeepEqual(got, want))
					}
				}
				if !bytes.Equal(raw, before) {
					t.Error("visitor changed depth probe")
				}
			})
		}
	}
}

func TestUnicodeControlsDepthNegotiationWholeBudget(t *testing.T) {
	for _, depth := range []int{9999, 10000} {
		raw := []byte(`{"connectionId":"id","availableTransports":[{"transport":"WebSockets","transferFormats":["Text"]}],"extension":` + nestedJSONArrays(depth) + `}`)
		before := bytes.Clone(raw)
		if len(raw) >= maxNegotiateResponseSize {
			t.Fatal("negotiation probe exceeds byte cap")
		}
		got, err := parseNegotiateResponse(raw)
		if depth == 9999 {
			if err != nil || got != (negotiation{connectionToken: "id"}) {
				t.Errorf("whole-object boundary: %v", err)
			}
		} else if !errors.Is(err, f1engine.ErrInvalidLiveTimingData) || got != (negotiation{}) {
			t.Errorf("negotiation exceeded whole-object budget: %v", err)
		}
		if !bytes.Equal(raw, before) {
			t.Error("negotiation validation changed input")
		}
	}
}

func TestUnicodeControlsDepthOrderedBatches(t *testing.T) {
	for _, extra := range []int{0, 1} {
		payload := nestedJSONArrays(9999 + extra)
		pending := []byte(incrementalFeedA + `{"type":1,"target":"feed","arguments":["SessionInfo",` + payload + `,"2026-08-21T10:30:30Z"]}` + "\x1e" + incrementalFeedC + incrementalClose)
		before := bytes.Clone(pending)
		if len(pending) >= maxHubRecordSize || len(pending) >= maxWebSocketMessage {
			t.Fatal("ordered depth probe exceeds byte caps")
		}
		connection := &signalRConnection{pending: pending, requestedTopics: []string{"SessionInfo"}}
		observation := time.Date(2026, 8, 21, 10, 32, 0, 0, time.UTC)
		var gotWire []f1engine.WireBatch
		var gotNormalized []f1engine.Batch
		err := connection.read(t.Context(), func(_ context.Context, batch f1engine.WireBatch) error {
			gotWire = append(gotWire, batch)
			normalized, err := f1engine.NormalizeBatch(batch, observation)
			if err == nil {
				gotNormalized = append(gotNormalized, normalized)
			}
			return err
		})
		wantWire := []f1engine.WireBatch{incrementalWantFeed("Started", "2026-08-21T10:30:00Z")}
		wantNormalized := []f1engine.Batch{{Source: f1engine.Feed, RequestedTopics: []string{}, PresentTopics: []string{}, ObservationTime: observation, Updates: []f1engine.Update{{Topic: "SessionStatus", Payload: json.RawMessage(`{"Status":"Started"}`), Timestamp: time.Date(2026, 8, 21, 10, 30, 0, 0, time.UTC), Source: f1engine.Feed}}}}
		wantErr := f1engine.ErrInvalidLiveTimingData
		if extra == 0 {
			wantErr = errSignalRClosed
			wantWire = append(wantWire,
				f1engine.WireBatch{Source: f1engine.Feed, Updates: []f1engine.WireUpdate{{Topic: "SessionInfo", Payload: json.RawMessage(payload), Timestamp: "2026-08-21T10:30:30Z", Source: f1engine.Feed}}},
				incrementalWantFeed("Finished", "2026-08-21T10:31:00Z"))
			wantNormalized = append(wantNormalized,
				f1engine.Batch{Source: f1engine.Feed, RequestedTopics: []string{}, PresentTopics: []string{}, ObservationTime: observation, InvalidUnicodeUpdates: 1, Updates: []f1engine.Update{{Topic: "SessionInfo", Payload: json.RawMessage(payload), Timestamp: time.Date(2026, 8, 21, 10, 30, 30, 0, time.UTC), Source: f1engine.Feed}}},
				f1engine.Batch{Source: f1engine.Feed, RequestedTopics: []string{}, PresentTopics: []string{}, ObservationTime: observation, Updates: []f1engine.Update{{Topic: "SessionStatus", Payload: json.RawMessage(`{"Status":"Finished"}`), Timestamp: time.Date(2026, 8, 21, 10, 31, 0, 0, time.UTC), Source: f1engine.Feed}}})
		}
		if !errors.Is(err, wantErr) || !reflect.DeepEqual(gotWire, wantWire) || !reflect.DeepEqual(gotNormalized, wantNormalized) {
			t.Errorf("limit+%d: error=%v, wire match=%t, normalized match=%t", extra, err, reflect.DeepEqual(gotWire, wantWire), reflect.DeepEqual(gotNormalized, wantNormalized))
		}
		if !bytes.Equal(pending, before) || connection.pending != nil || !reflect.DeepEqual(connection.requestedTopics, []string{"SessionInfo"}) {
			t.Error("ordered processing changed input/subscription state")
		}
	}
}

// Synthetic outer-grammar probes, also used as the fuzz seed corpus. Invalid
// suffixes follow valid first members to catch accidental early callbacks.
func rawJSONObjectGrammarCorpus() []string {
	return []string{
		``, ` `, `{`, `}`, `[]`, `null`, `0`, `true`, `"text"`,
		`{}`, " \t\r\n{ \n}\t", `{"x":null}`, `{"x":[]}`, `{"x":{}}`,
		`{"x":""}`, `{"x":"\"}:[,\\","y":-1.2e+3}`, `{"x":"\\uD800"}`,
		`{"x":true,"\u0078":false,"\uD800":"\uDC00","�":{"\uD800":null}}`,
		`{"x":[null,false,0,"{}[]",{"a":[]}]}`, `{"x":1,"y":2}`, "{\"x\"\t:\r1\n,\t\"y\" : 2}",
		`{,}`, `{"x"}`, `{"x":}`, `{"x":,}`, `{"x" 1}`, `{"x"::1}`,
		`{"x":1,}`, `{"x":1,,"y":2}`, `{"x":1 "y":2}`, `{"x":1,"y" 2}`,
		`{"x":1,`, `{"x":1,"y":`, `{"x":1,"y": `, `{"x":1,"y":}`, `{"x":1,"y":,}`,
		`{"x":1,"y":[]]}`, `{"x":1,"y":{]}`, `{"x":1,"y":[}}`, `{"x":1,"y":[{]}}`,
		`{"x":1,"y":null true}`, `{"x":1,"y":01}`, `{"x":1,"y":1e}`, `{"x":1,"y":tru}`,
		`{"x":1,"y":"unterminated}`, `{"x":1,"y":"\`, `{"x":1,"y":"\u123"}`,
		`{"x":1,"y":"\q"}`, `{"x":1,"\q":2}`, `{"x":1,"y`, `{"x":1,"y\`,
		`{"x":1} null`, `{"x":1}{}`, `{"x":1}}`, `{"x":1},`, `{}[]`, `{}{`,
		`{"x":1,2:3}`, `{"x":1,null:3}`, `{"x":1,[]:3}`, `{"x":1,"y";2}`,
		"\u00a0{}", "{}\u00a0", "{\u00a0\"x\":1}", "{\"x\":1,\v\"y\":2}",
		"{\"x\"\f:1}", "{\"x\":\v1}", "{\"x\":1\x00}", "{\"x\":1,\"y\":\"\n\"}",
		"{\"x\":1,\"y\":\"\xff\"}", "{\"x\":1,\"\xff\":null}", "\xff{}",
	}
}

func TestRawJSONObjectMembersGrammarEquivalence(t *testing.T) {
	for index, raw := range rawJSONObjectGrammarCorpus() {
		t.Run(fmt.Sprintf("corpus-%d", index), func(t *testing.T) {
			checkRawJSONObjectGrammar(t, []byte(raw))
		})
	}
	// Truncate at every byte through escaped quotes, backslashes, UTF-8, and
	// nested delimiters, then corrupt each byte with outer-grammar punctuation.
	raw := []byte(` {"x":"é\\\"","\uD800":[true,{"a":null}],"x":-1.5e+2} `)
	for end := 0; end <= len(raw); end++ {
		checkRawJSONObjectGrammar(t, bytes.Clone(raw[:end]))
	}
	for index := range raw {
		for _, replacement := range []byte{'{', '}', '[', ']', ':', ',', '"', '\\', ' ', '\t', '\n', '\r', 0, 0xff} {
			probe := bytes.Clone(raw)
			probe[index] = replacement
			checkRawJSONObjectGrammar(t, probe)
		}
	}
}

func FuzzRawJSONObjectMembersGrammar(f *testing.F) {
	for _, raw := range rawJSONObjectGrammarCorpus() {
		f.Add([]byte(raw))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		// At this byte bound no JSON object can reach either nesting limit, so
		// json.Valid is an independent acceptance oracle for BOTH profiles.
		if len(raw) > 4096 {
			return
		}
		checkRawJSONObjectGrammar(t, raw)
	})
}

func checkRawJSONObjectGrammar(t *testing.T, raw []byte) {
	t.Helper()
	before := bytes.Clone(raw)
	trimmed := bytes.Trim(raw, " \t\r\n")
	var wantErr error
	switch {
	case !utf8.Valid(raw):
		wantErr = f1engine.ErrJSONUTF8
	case !json.Valid(raw):
		wantErr = f1engine.ErrJSONSyntax
	case len(trimmed) == 0 || trimmed[0] != '{':
		wantErr = f1engine.ErrJSONObject
	}
	want, shallowErr := shallowJSONMemberOracle(raw)
	if (shallowErr == nil) != (wantErr == nil) {
		t.Fatalf("shallow/whole grammar disagreement for %q: %v / %v", raw, shallowErr, wantErr)
	}
	for _, profile := range []struct {
		name  string
		visit func([]byte, func(json.RawMessage, json.RawMessage) error) error
	}{
		{"whole", f1engine.VisitRawJSONObject}, {"members", f1engine.VisitRawJSONObjectMembers},
	} {
		var got []rawJSONTestMember
		cursor := 0
		err := profile.visit(raw, func(key, value json.RawMessage) error {
			got = append(got, rawJSONTestMember{string(key), string(value)})
			keyOffset := bytes.Index(raw[cursor:], key)
			if len(key) == 0 || keyOffset < 0 {
				t.Fatalf("%s: missing original key view", profile.name)
			}
			keyStart := cursor + keyOffset
			cursor = keyStart + len(key)
			valueOffset := bytes.Index(raw[cursor:], value)
			if len(value) == 0 || valueOffset < 0 {
				t.Fatalf("%s: missing original value view", profile.name)
			}
			valueStart := cursor + valueOffset
			if &key[0] != &raw[keyStart] || &value[0] != &raw[valueStart] {
				t.Errorf("%s: callback does not expose raw input views", profile.name)
			}
			cursor = valueStart + len(value)
			return nil
		})
		if err != wantErr || !reflect.DeepEqual(got, want) || !bytes.Equal(raw, before) {
			t.Fatalf("%s input %q: err=%v want=%v; members=%#v want=%#v; preserved=%t", profile.name, raw, err, wantErr, got, want, bytes.Equal(raw, before))
		}
	}
}

func TestRawJSONObjectMembersValidationBeforeCallbacks(t *testing.T) {
	stop := errors.New("caller stop")
	for _, test := range []struct {
		raw   string
		err   error
		calls int
	}{
		{`{"x":1,"y":2}`, stop, 1},
		{`{"x":1,"y":}`, f1engine.ErrJSONSyntax, 0},
		{`{"x":1,"y":2} trailing`, f1engine.ErrJSONSyntax, 0},
		{`{"x":1,"y":` + nestedJSONArrays(10001) + `}`, f1engine.ErrJSONSyntax, 0},
		{`{"\uD800":1,"y":2}`, stop, 1}, // Scalar policy still belongs to the caller.
	} {
		calls := 0
		err := f1engine.VisitRawJSONObjectMembers([]byte(test.raw), func(key, value json.RawMessage) error {
			calls++
			if (string(key) != `"x"` && string(key) != `"\uD800"`) || string(value) != `1` {
				t.Error("visited beyond caller stop")
			}
			return stop
		})
		if err != test.err || calls != test.calls {
			t.Errorf("validation before callbacks: err=%v calls=%d; want %v, %d", err, calls, test.err, test.calls)
		}
	}
}

// Synthetic JSON/SignalR fixtures; these are boundary probes, not live F1 samples.
func TestUnicodeControlsRejectBeforeRouting(t *testing.T) {
	for _, record := range []string{
		`{"type":6,"\uD800":1}`,
		`{"type":6,"�":1,"\uD800":2}`,
		`{"type":6,"target":"\uD800"}`,
		`{"type":3,"invocationId":"\uD800","result":{}}`,
		`{"type":1,"target":"feed","arguments":["\uD800",{},"2026-08-21T10:30:00Z"]}`,
		`{"type":1,"target":"feed","arguments":["SessionInfo",{},"\uD800"]}`,
		`{"type":3,"invocationId":"0","result":{"SessionInfo":{},"\uD800":{}}}`,
	} {
		input := []byte(record)
		batch, err := decodeHubRecord(input, []string{"SessionInfo", "�"})
		if batch != nil || !errors.Is(err, f1engine.ErrInvalidLiveTimingData) || string(input) != record {
			t.Errorf("control probe %q: batch=%#v, err=%v, input preserved=%t", record, batch, err, string(input) == record)
		}
	}
}

func TestUnicodeControlsNegotiationAssignments(t *testing.T) {
	const valid = `"connectionId":"id","connectionToken":"token","negotiateVersion":1,"availableTransports":[{"transport":"WebSockets","transferFormats":["Text"]}]`
	for _, member := range []string{
		`"connectionToken":"\uD800"`, `"connectionId":"\uDFFF"`,
		`"url":"\uD800"`, `"accessToken":"\uD800"`, `"\uD800":null`,
		`"availableTransports":[{"transport":"WebSockets","transferFormats":["Text","\uD800"]}]`,
		`"availableTransports":[{"transport":"WebSockets","transferFormats":["Text"]},{"transport":"\uD800"}]`,
		`"availableTransports":[{"transport":"WebSockets","transferFormats":["Text"],"\uD800":null}]`,
	} {
		input := []byte("{" + valid + "," + member + "}")
		before := bytes.Clone(input)
		got, err := parseNegotiateResponse(input)
		if got != (negotiation{}) || !errors.Is(err, f1engine.ErrInvalidLiveTimingData) || !bytes.Equal(input, before) {
			t.Errorf("assignment probe %s: result=%#v, err=%v", member, got, err)
		}
	}
	if err := parseHandshakeResponse([]byte(`{"\uD800":true}`)); !errors.Is(err, f1engine.ErrInvalidLiveTimingData) {
		t.Errorf("malformed handshake key: %v", err)
	}
}

func TestUnicodeControlsErrorDescriptions(t *testing.T) {
	for _, description := range []string{`"denied"`, `"\uD800"`, `"\uDC00"`, `"�"`} {
		for _, reconnect := range []bool{false, true} {
			flag, wantErr := "false", errSignalRClosed
			if reconnect {
				flag, wantErr = "true", errSignalRReconnectAllowed
			}
			batch, err := decodeHubRecord([]byte(`{"type":7,"allowReconnect":`+flag+`,"error":`+description+`}`), nil)
			if batch != nil || err != wantErr {
				t.Errorf("close description=%s: %#v, %v", description, batch, err)
			}
		}
		for _, parse := range []func([]byte) error{
			parseHandshakeResponse,
			func(raw []byte) error { _, err := parseNegotiateResponse(raw); return err },
			func(raw []byte) error {
				_, err := decodeHubRecord([]byte(`{"type":3,"invocationId":"0",`+string(raw[1:])), []string{"SessionInfo"})
				return err
			},
		} {
			err := parse([]byte(`{"error":` + description + `}`))
			if !errors.Is(err, f1engine.ErrInvalidLiveTimingData) || !strings.Contains(err.Error(), "rejected") || strings.Contains(err.Error(), description) {
				t.Errorf("description changed rejection: %v", err)
			}
		}
	}
}

func TestUnicodeControlsOpaqueExtensions(t *testing.T) {
	const extension = `{"\uD800":"\uDC00","�":"\uD800","nested":["\uD800"]}`
	const payload = `{ "Name" : "\uD800", "extension": ` + extension + ` }`
	record := []byte(`{"type":1,"target":"feed","extension":` + extension + `,"arguments":["SessionInfo",` + payload + `,"2026-08-21T10:30:00Z"]}`)
	before := bytes.Clone(record)
	got, err := decodeHubRecord(record, nil)
	want := &f1engine.WireBatch{Source: f1engine.Feed, Updates: []f1engine.WireUpdate{{
		Topic: "SessionInfo", Payload: json.RawMessage(payload), Timestamp: "2026-08-21T10:30:00Z", Source: f1engine.Feed,
	}}}
	if err != nil || !reflect.DeepEqual(got, want) || !bytes.Equal(record, before) {
		t.Fatalf("opaque payload: %#v, %v", got, err)
	}
	if err := parseHandshakeResponse([]byte(`{"extension":` + extension + `}`)); err != nil {
		t.Errorf("opaque handshake extension: %v", err)
	}
	gotNegotiation, err := parseNegotiateResponse([]byte(`{"connectionId":"id","availableTransports":[{"transport":"WebSockets","transferFormats":["Text"],"extension":` + extension + `}],"extension":` + extension + `}`))
	if err != nil || gotNegotiation != (negotiation{connectionToken: "id"}) {
		t.Errorf("opaque negotiation extension: %#v, %v", gotNegotiation, err)
	}
}

func TestUnicodeControlsValidTokens(t *testing.T) {
	for _, test := range []struct{ token, decoded string }{
		{`"�"`, "�"}, {`"\uFFFD"`, "�"}, {`"\ud83D\uDe80"`, "🚀"},
		{`"\\uD800"`, `\uD800`}, {`"\"\\"`, "\"\\"},
	} {
		// Feed topic grammar is currently nonempty, without an ASCII allowlist.
		record := []byte(`{"ty\u0070e":1,"tar\u0067et":"f\u0065ed","arguments":[` + test.token + `,{},"2026-08-21T10:30:00Z"],` + test.token + `:null}`)
		got, err := decodeHubRecord(record, nil)
		want := &f1engine.WireBatch{Source: f1engine.Feed, Updates: []f1engine.WireUpdate{{Topic: test.decoded, Payload: json.RawMessage(`{}`), Timestamp: "2026-08-21T10:30:00Z", Source: f1engine.Feed}}}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("valid feed %s: %#v, %v", test.token, got, err)
		}
		got, err = decodeHubRecord([]byte(`{"type":3,"invocationId":"\u0030","result":{`+test.token+`:{}}}`), []string{test.decoded})
		want = &f1engine.WireBatch{Source: f1engine.Snapshot, RequestedTopics: []string{test.decoded}, PresentTopics: []string{test.decoded}, Updates: []f1engine.WireUpdate{{Topic: test.decoded, Payload: json.RawMessage(`{}`), Source: f1engine.Snapshot}}}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("valid manifest %s: %#v, %v", test.token, got, err)
		}
		negotiated, err := parseNegotiateResponse([]byte(`{"connectionId":"id","connectionToken":` + test.token + `,"negotiateVersion":1,"availableTransports":[{"transport":"Web\u0053ockets","transferFormats":["T\u0065xt",` + test.token + `]}]}`))
		if err != nil || negotiated != (negotiation{connectionToken: test.decoded}) {
			t.Errorf("valid token %s: %#v, %v", test.token, negotiated, err)
		}
		if err := parseHandshakeResponse([]byte(`{` + test.token + `:null}`)); err != nil {
			t.Errorf("valid handshake key: %v", err)
		}
		// Unicode acceptance is separate from timestamp and base64 grammar.
		if _, err := f1engine.NormalizeLiveTimingTimestamp(f1engine.Feed, test.decoded); err == nil {
			t.Error("Unicode validity bypassed timestamp grammar")
		}
		if got, err := f1engine.DecompressLiveTimingPayload([]byte(test.token)); got != nil || err == nil {
			t.Error("Unicode validity bypassed base64 grammar")
		}
	}
}

func TestUnicodeControlsOwningKeyPolicies(t *testing.T) {
	for _, test := range []struct{ record, reason string }{
		{`{"type":6,"ty\u0070e":6}`, "duplicate field"},
		{`{"type":6,"extension":1,"exten\u0073ion":2}`, "duplicate field"},
		{`{"type":6,"\u0054ype":6}`, "case-sensitive"},
		{`{"type":3,"invocationId":"0","result":{"SessionInfo":{},"Session\u0049nfo":{}}}`, "duplicate topic"},
		{`{"type":6,"�":1,"\uD800":2}`, "message key"},
		{`{"type":3,"invocationId":"0","result":{"�":1,"\uD800":2}}`, "snapshot manifest"},
	} {
		got, err := decodeHubRecord([]byte(test.record), []string{"SessionInfo", "�"})
		if got != nil || !errors.Is(err, f1engine.ErrInvalidLiveTimingData) || !strings.Contains(err.Error(), test.reason) {
			t.Errorf("key policy %s: %#v, %v", test.record, got, err)
		}
	}
	for _, test := range []struct{ record, reason string }{
		{`{"extension":1,"exten\u0073ion":2}`, ""},
		{`{"Error":"\uD800","Type":6}`, ""},                                                  // Handshake keys remain case-sensitive.
		{`{"error":123,"err\u006fr":"\uD800"}`, "SignalR handshake rejected the connection"}, // Last raw value wins.
		{`{"error":"\uD800","error":""}`, "decode SignalR handshake error"},
		{`{"error":null}`, "decode SignalR handshake error"},
		{`{"error":"\uD800","ty\u0070e":null}`, "expected a SignalR handshake response"},
		{`{"�":1,"\uD800":2}`, "decode SignalR handshake response"},
	} {
		err := parseHandshakeResponse([]byte(test.record))
		if test.reason == "" {
			if err != nil {
				t.Errorf("handshake %s: %v", test.record, err)
			}
		} else if !errors.Is(err, f1engine.ErrInvalidLiveTimingData) || err.Error() != "invalid F1 live timing data: "+test.reason {
			t.Errorf("handshake %s: %v", test.record, err)
		}
	}
}

func TestUnicodeControlsHubMessageCompleteResult(t *testing.T) {
	typeValue := 99
	for _, test := range []struct {
		raw  string
		want hubMessage
	}{
		{`{"type":99,"invocationId":"\u0030","target":"f\u0065ed","arguments":["\uD800",{"\uD800":true}],"result":{"\uD800":"\uDC00"},"error":"\uD800","allowReconnect":true,"extension":{"\uD800":null}}`, hubMessage{
			Type: &typeValue, InvocationID: "0", Target: "feed",
			Arguments: []json.RawMessage{json.RawMessage(`"\uD800"`), json.RawMessage(`{"\uD800":true}`)},
			Result:    json.RawMessage(`{"\uD800":"\uDC00"}`), HasError: true, AllowReconnect: true,
		}},
		{`{"type":null,"invocationId":null,"target":null,"arguments":null,"result":null,"error":"","allowReconnect":null}`, hubMessage{Result: json.RawMessage(`null`), HasError: true, ErrorEmpty: true}},
		{`{}`, hubMessage{}},
	} {
		raw := []byte(test.raw)
		got, err := decodeHubMessage(raw)
		if err != nil || !reflect.DeepEqual(got, test.want) || string(raw) != test.raw {
			t.Errorf("message: %#v, %v; want %#v", got, err, test.want)
		}
		// Retained result and argument bytes must survive reuse of the wire buffer.
		clear(raw)
		if !reflect.DeepEqual(got, test.want) {
			t.Error("message retains mutable input storage")
		}
	}
	for _, raw := range []string{
		`{"type":6,"target":"\uD800"}`, `{"type":6,"error":null}`,
		`{"type":6,"type":7}`, `{"type":6,"arguments":false}`, `{"type":6,"allowReconnect":"true"}`,
	} {
		got, err := decodeHubMessage([]byte(raw))
		if !reflect.DeepEqual(got, hubMessage{}) || !errors.Is(err, f1engine.ErrInvalidLiveTimingData) {
			t.Errorf("failed message returns partial state: %#v, %v", got, err)
		}
	}
}

func TestUnicodeControlsNegotiationCompatibility(t *testing.T) {
	// N-CONTROL supersedes only U1's negotiation duplicate/case/null tolerance.
	const capabilities = `"availableTransports":[{"transport":"WebSockets","transferFormats":["Text"]}]`
	for _, test := range []struct{ members, want, reason string }{
		{`"connectionId":"id",` + capabilities, "id", ""},
		{`"connectionId":"first","connection\u0049d":"last",` + capabilities, "", "decode"},
		{`"CONNECTIONID":"id","negotiateVersion":null,` + capabilities, "", "decode"},
		{`"connectionId":"id","connectionId":null,` + capabilities, "", "decode"},
		{`"connectionId":"id","connectionToken":"token","negotiateVersion":1,"negotiateVersion":null,` + capabilities, "", "decode"},
		{`"connectionId":"id","error":"denied","ERROR":"",` + capabilities, "", "decode"},
		{`"connectionId":"id","error":"\uD800","error":null,` + capabilities, "", "decode"},
		{`"connectionId":"id","error":null,"url":null,"accessToken":null,` + capabilities, "", "decode"},
		{`"connectionId":"id",` + capabilities + `,"availableTransports":[{}]`, "", "decode"},
		{`"connectionId":"id",` + capabilities + `,"availableTransports":[null]`, "", "decode"},
		{`"connectionId":"id",` + capabilities + `,"availableTransports":[{"Transport":null,"TRANSFERFORMATS":[null]}]`, "", "decode"},
		{`"connectionId":"id",` + capabilities + `,"availableTransports":null`, "", "decode"},
		{`"connectionId":"id",` + capabilities + `,"availableTransports":[]`, "", "decode"},
		{`"connectionId":"id",` + capabilities + `,"availableTransports":[{"transferFormats":[]}]`, "", "decode"},
		{`"connectionId":123,"connectionId":"id",` + capabilities, "", "decode"},
		{`"connectionId":"\uD800","connectionId":"id",` + capabilities, "", "decode"},
		{`"connectionId":"id","connectionToken":"\uD800",` + capabilities, "", "decode"}, // Even unused v0 token assignments validate.
		{`"connectionId":"id","error":123,"error":"",` + capabilities, "", "decode"},
		{`"connectionId":"id","availableTransports":[{"transport":"\uD800","transport":"WebSockets","transferFormats":["Text"]}]`, "", "decode"},
	} {
		raw := []byte("{" + test.members + "}")
		before := bytes.Clone(raw)
		got, err := parseNegotiateResponse(raw)
		if got != (negotiation{connectionToken: test.want}) || !bytes.Equal(raw, before) {
			t.Errorf("negotiation result=%#v or input changed for %s", got, test.members)
		}
		if test.reason == "" {
			if err != nil {
				t.Errorf("compatibility %s: %v", test.members, err)
			}
		} else if !errors.Is(err, f1engine.ErrInvalidLiveTimingData) || !strings.Contains(err.Error(), test.reason) {
			t.Errorf("compatibility %s: %v, want %s", test.members, err, test.reason)
		}
	}
	for _, test := range []struct{ raw, reason string }{
		{`null`, "SignalR negotiation did not return a connection token"},
		{" \t\r\nnull\n", "SignalR negotiation did not return a connection token"},
		{"\u00a0null", "decode SignalR negotiation response"},
		{`null {}`, "decode SignalR negotiation response"},
	} {
		got, err := parseNegotiateResponse([]byte(test.raw))
		if got != (negotiation{}) || !errors.Is(err, f1engine.ErrInvalidLiveTimingData) || err.Error() != "invalid F1 live timing data: "+test.reason {
			t.Errorf("top-level null policy: %#v, %v", got, err)
		}
	}
}

func TestUnicodeControlsConnectionTokenNeverReachesUpgrade(t *testing.T) {
	// Only synthetic test-token configuration and in-memory HTTP are used.
	cfg := connectionTestConfig(t, "http://synthetic.test")
	// If setup reaches URL construction at all, this deliberately invalid URL
	// would produce a different error before any upgrade request can be sent.
	cfg.Endpoint = ":invalid-websocket-url"
	var requests []string
	client := &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		requests = append(requests, request.Method+" "+request.URL.String())
		switch request.Method {
		case http.MethodOptions:
			return &http.Response{StatusCode: 200, Header: http.Header{"Set-Cookie": {"AWSALBCORS=synthetic-affinity; Path=/"}}, Body: http.NoBody}, nil
		case http.MethodPost:
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"connectionId":"id","connectionToken":"\uD800","negotiateVersion":1,"availableTransports":[{"transport":"WebSockets","transferFormats":["Text"]}]}`))}, nil
		default:
			t.Error("attempted upgrade after malformed token")
			return nil, errors.New("unexpected request")
		}
	})}
	connection, err := connectSignalR(t.Context(), client, cfg)
	wantRequests := []string{"OPTIONS " + cfg.NegotiateEndpoint, "POST " + cfg.NegotiateEndpoint + "?negotiateVersion=1"}
	if connection != nil || !errors.Is(err, f1engine.ErrInvalidLiveTimingData) || err.Error() != "invalid F1 live timing data: decode SignalR negotiation response" || !reflect.DeepEqual(requests, wantRequests) {
		t.Fatalf("setup: connection=%v, err=%v, requests=%v", connection, err, requests)
	}
}

func TestUnicodeControlsOrderedBatches(t *testing.T) {
	const payload = `{ "Name":"\uD800", "extension":{"\uD800":"\uDC00"} }`
	for _, compressed := range []bool{false, true} {
		wirePayload, topic := json.RawMessage(payload), "SessionInfo"
		if compressed {
			wirePayload, topic = compressedJSONPayload(t, []byte(payload)), "CarData.z"
		}
		for _, badControl := range []bool{false, true} {
			wireTopic := `"` + topic + `"`
			if badControl {
				wireTopic = `"\uD800"`
			}
			pending := []byte(incrementalFeedA + `{"type":1,"target":"feed","arguments":[` + wireTopic + `,` + string(wirePayload) + `,"2026-08-21T10:30:30Z"]}` + "\x1e" + incrementalFeedC + incrementalClose)
			before := bytes.Clone(pending)
			connection := &signalRConnection{pending: pending, requestedTopics: []string{"SessionStatus"}}
			observation := time.Date(2026, 8, 21, 10, 32, 0, 0, time.UTC)
			var wire []f1engine.WireBatch
			var normalized []f1engine.Batch
			err := connection.read(t.Context(), func(_ context.Context, batch f1engine.WireBatch) error {
				wire = append(wire, batch)
				result, err := f1engine.NormalizeBatch(batch, observation)
				if err == nil {
					normalized = append(normalized, result)
				}
				return err
			})
			wantWire := []f1engine.WireBatch{incrementalWantFeed("Started", "2026-08-21T10:30:00Z")}
			wantNormalized := []f1engine.Batch{{Source: f1engine.Feed, RequestedTopics: []string{}, PresentTopics: []string{}, ObservationTime: observation, Updates: []f1engine.Update{{Topic: "SessionStatus", Payload: json.RawMessage(`{"Status":"Started"}`), Timestamp: time.Date(2026, 8, 21, 10, 30, 0, 0, time.UTC), Source: f1engine.Feed}}}}
			wantErr := f1engine.ErrInvalidLiveTimingData
			if !badControl {
				wantErr = errSignalRClosed
				wantWire = append(wantWire, f1engine.WireBatch{Source: f1engine.Feed, Updates: []f1engine.WireUpdate{{Topic: topic, Payload: wirePayload, Timestamp: "2026-08-21T10:30:30Z", Source: f1engine.Feed}}}, incrementalWantFeed("Finished", "2026-08-21T10:31:00Z"))
				wantNormalized = append(wantNormalized,
					f1engine.Batch{Source: f1engine.Feed, RequestedTopics: []string{}, PresentTopics: []string{}, ObservationTime: observation, InvalidUnicodeUpdates: 1, Updates: []f1engine.Update{{Topic: strings.TrimSuffix(topic, ".z"), Payload: json.RawMessage(payload), Timestamp: time.Date(2026, 8, 21, 10, 30, 30, 0, time.UTC), Source: f1engine.Feed}}},
					f1engine.Batch{Source: f1engine.Feed, RequestedTopics: []string{}, PresentTopics: []string{}, ObservationTime: observation, Updates: []f1engine.Update{{Topic: "SessionStatus", Payload: json.RawMessage(`{"Status":"Finished"}`), Timestamp: time.Date(2026, 8, 21, 10, 31, 0, 0, time.UTC), Source: f1engine.Feed}}})
			}
			if !errors.Is(err, wantErr) || !reflect.DeepEqual(wire, wantWire) || !reflect.DeepEqual(normalized, wantNormalized) {
				t.Errorf("compressed=%t badControl=%t: wire=%#v, normalized=%#v, err=%v", compressed, badControl, wire, normalized, err)
			}
			if !bytes.Equal(pending, before) || connection.pending != nil || !reflect.DeepEqual(connection.requestedTopics, []string{"SessionStatus"}) {
				t.Error("record processing changed input or subscription state")
			}
		}
	}
}

func TestUnicodeControlsSnapshotAtomicity(t *testing.T) {
	const payload = `{ "Name":"\uD800", "\uDC00": null }`
	compressed := compressedJSONPayload(t, []byte(payload))
	for _, badKey := range []bool{false, true} {
		key := `"SessionInfo"`
		if badKey {
			key = `"\uD800"`
		}
		pending := []byte(`{"type":3,"invocationId":"0","result":{"CarData.z":` + string(compressed) + `,` + key + `:` + payload + `}}` + "\x1e" + incrementalClose)
		before := bytes.Clone(pending)
		requested := []string{"SessionInfo", "CarData.z", "�"}
		connection := &signalRConnection{pending: pending, requestedTopics: append([]string(nil), requested...)}
		observation := time.Date(2026, 8, 21, 10, 30, 0, 0, time.UTC)
		var wire []f1engine.WireBatch
		var normalized []f1engine.Batch
		err := connection.read(t.Context(), func(_ context.Context, batch f1engine.WireBatch) error {
			wire = append(wire, batch)
			result, err := f1engine.NormalizeBatch(batch, observation)
			if err == nil {
				normalized = append(normalized, result)
			}
			return err
		})
		var wantWire []f1engine.WireBatch
		var wantNormalized []f1engine.Batch
		wantTopics, wantErr := requested, f1engine.ErrInvalidLiveTimingData
		if !badKey {
			wantTopics, wantErr = nil, errSignalRClosed
			wantWire = []f1engine.WireBatch{{Source: f1engine.Snapshot, RequestedTopics: requested, PresentTopics: []string{"CarData.z", "SessionInfo"}, Updates: []f1engine.WireUpdate{
				{Topic: "CarData.z", Payload: compressed, Source: f1engine.Snapshot},
				{Topic: "SessionInfo", Payload: json.RawMessage(payload), Source: f1engine.Snapshot},
			}}}
			wantNormalized = []f1engine.Batch{{Source: f1engine.Snapshot, RequestedTopics: []string{"SessionInfo", "CarData", "�"}, PresentTopics: []string{"CarData", "SessionInfo"}, ObservationTime: observation, InvalidUnicodeUpdates: 2, Updates: []f1engine.Update{
				{Topic: "CarData", Payload: json.RawMessage(payload), Source: f1engine.Snapshot},
				{Topic: "SessionInfo", Payload: json.RawMessage(payload), Source: f1engine.Snapshot},
			}}}
		}
		if !errors.Is(err, wantErr) || !reflect.DeepEqual(wire, wantWire) || !reflect.DeepEqual(normalized, wantNormalized) || !reflect.DeepEqual(connection.requestedTopics, wantTopics) || connection.pending != nil || !bytes.Equal(pending, before) {
			t.Errorf("badKey=%t: wire=%#v normalized=%#v err=%v", badKey, wire, normalized, err)
		}
	}
}
