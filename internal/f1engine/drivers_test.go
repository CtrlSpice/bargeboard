package f1engine

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestParseDriverListCanonicalIdentity(t *testing.T) {
	tests := []struct {
		name    string
		payload string
		want    driverListParseResult
	}{
		{
			name:    "minimal entry",
			payload: `{"44":{"Tla":"AAA"}}`,
			want: driverListParseResult{
				object: true,
				entries: [maxDriverRegistryEntries]driverListEntryPatch{{
					number: 44, object: true, tla: "AAA", tlaState: driverListFieldValid,
				}},
				count: 1,
			},
		},
		{
			name:    "maximum number and four-letter acronym",
			payload: `{"9223372036854775807":{"RacingNumber":"9223372036854775807","Tla":"ABCD"}}`,
			want: driverListParseResult{
				object: true,
				entries: [maxDriverRegistryEntries]driverListEntryPatch{{
					number: 9223372036854775807, object: true, tla: "ABCD",
					tlaState: driverListFieldValid, racingNumberState: driverListFieldValid,
				}},
				count: 1,
			},
		},
		{
			name:    "escaped ASCII identity",
			payload: `{"\u0037":{"RacingNumber":"\u0037","\u0054la":"\u0041BC"}}`,
			want: driverListParseResult{
				object: true,
				entries: [maxDriverRegistryEntries]driverListEntryPatch{{
					number: 7, object: true, tla: "ABC",
					tlaState: driverListFieldValid, racingNumberState: driverListFieldValid,
				}},
				count: 1,
			},
		},
		{
			name:    "non-driver keys ignored",
			payload: `{"0":{"Tla":"AAA"},"01":{"Tla":"AAA"},"+1":{"Tla":"AAA"},"-1":{"Tla":"AAA"},"9223372036854775808":{"Tla":"AAA"},"_kf":true,"Metadata":{}}`,
			want:    driverListParseResult{object: true},
		},
		{
			name:    "unknown values remain opaque",
			payload: `{"7":{"Tla":"ABC","Future":{"\ud800":"\udfff"}}}`,
			want: driverListParseResult{
				object: true,
				entries: [maxDriverRegistryEntries]driverListEntryPatch{{
					number: 7, object: true, tla: "ABC", tlaState: driverListFieldValid,
				}},
				count: 1,
			},
		},
		{
			name:    "malformed unknown entry key is bounded",
			payload: `{"7":{"Tla":"ABC","\ud800":"\udfff"}}`,
			want: driverListParseResult{
				object: true,
				entries: [maxDriverRegistryEntries]driverListEntryPatch{{
					number: 7, object: true, tla: "ABC", tlaState: driverListFieldValid,
				}},
				count:  1,
				issues: driverListIssueUnicode,
			},
		},
		{
			name:    "malformed non-driver key is bounded",
			payload: `{"\ud800":{"Tla":"ABC"},"7":{"Tla":"ABC"}}`,
			want: driverListParseResult{
				object: true,
				entries: [maxDriverRegistryEntries]driverListEntryPatch{{
					number: 7, object: true, tla: "ABC", tlaState: driverListFieldValid,
				}},
				count:  1,
				issues: driverListIssueUnicode,
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			before := []byte(test.payload)
			got, err := parseDriverList(before)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("parseDriverList() =\n%#v\nwant\n%#v", got, test.want)
			}
			if string(before) != test.payload {
				t.Fatal("parseDriverList mutated its input")
			}
		})
	}
}

func TestParseDriverListEntryFailures(t *testing.T) {
	tests := []struct {
		name              string
		payload           string
		wantTLA           string
		wantTLAState      driverListFieldState
		wantRacingState   driverListFieldState
		wantObject        bool
		wantDuplicate     bool
		wantIssues        driverListIssueSet
		wantCanonicalRows uint8
	}{
		{name: "missing acronym is sparse", payload: `{"7":{}}`, wantObject: true, wantCanonicalRows: 1},
		{name: "one-letter acronym", payload: `{"7":{"Tla":"A"}}`, wantTLA: "A", wantTLAState: driverListFieldValid, wantObject: true, wantCanonicalRows: 1},
		{name: "empty acronym", payload: `{"7":{"Tla":""}}`, wantTLAState: driverListFieldInvalid, wantObject: true, wantIssues: driverListIssueIdentity, wantCanonicalRows: 1},
		{name: "five-letter acronym", payload: `{"7":{"Tla":"ABCDE"}}`, wantTLAState: driverListFieldInvalid, wantObject: true, wantIssues: driverListIssueIdentity, wantCanonicalRows: 1},
		{name: "lowercase acronym", payload: `{"7":{"Tla":"AbC"}}`, wantTLAState: driverListFieldInvalid, wantObject: true, wantIssues: driverListIssueIdentity, wantCanonicalRows: 1},
		{name: "non-ASCII acronym", payload: `{"7":{"Tla":"ÀBC"}}`, wantTLAState: driverListFieldInvalid, wantObject: true, wantIssues: driverListIssueIdentity, wantCanonicalRows: 1},
		{name: "literal replacement character", payload: `{"7":{"Tla":"�"}}`, wantTLAState: driverListFieldInvalid, wantObject: true, wantIssues: driverListIssueIdentity, wantCanonicalRows: 1},
		{name: "valid surrogate pair fails only acronym grammar", payload: `{"7":{"Tla":"\uD83D\uDE80"}}`, wantTLAState: driverListFieldInvalid, wantObject: true, wantIssues: driverListIssueIdentity, wantCanonicalRows: 1},
		{name: "malformed acronym scalar", payload: `{"7":{"Tla":"\ud800"}}`, wantTLAState: driverListFieldInvalid, wantObject: true, wantIssues: driverListIssueUnicode | driverListIssueIdentity, wantCanonicalRows: 1},
		{name: "matching racing number", payload: `{"7":{"RacingNumber":"7"}}`, wantRacingState: driverListFieldValid, wantObject: true, wantCanonicalRows: 1},
		{name: "mismatched racing number", payload: `{"7":{"RacingNumber":"8"}}`, wantRacingState: driverListFieldInvalid, wantObject: true, wantIssues: driverListIssueIdentity, wantCanonicalRows: 1},
		{name: "empty racing number", payload: `{"7":{"RacingNumber":""}}`, wantRacingState: driverListFieldInvalid, wantObject: true, wantIssues: driverListIssueIdentity, wantCanonicalRows: 1},
		{name: "signed racing number", payload: `{"7":{"RacingNumber":"+7"}}`, wantRacingState: driverListFieldInvalid, wantObject: true, wantIssues: driverListIssueIdentity, wantCanonicalRows: 1},
		{name: "leading-zero racing number", payload: `{"7":{"RacingNumber":"07"}}`, wantRacingState: driverListFieldInvalid, wantObject: true, wantIssues: driverListIssueIdentity, wantCanonicalRows: 1},
		{name: "overflow racing number", payload: `{"7":{"RacingNumber":"9223372036854775808"}}`, wantRacingState: driverListFieldInvalid, wantObject: true, wantIssues: driverListIssueIdentity, wantCanonicalRows: 1},
		{name: "numeric racing number", payload: `{"7":{"RacingNumber":7}}`, wantRacingState: driverListFieldInvalid, wantObject: true, wantIssues: driverListIssueIdentity, wantCanonicalRows: 1},
		{name: "malformed racing-number scalar", payload: `{"7":{"RacingNumber":"\udfff"}}`, wantRacingState: driverListFieldInvalid, wantObject: true, wantIssues: driverListIssueUnicode | driverListIssueIdentity, wantCanonicalRows: 1},
		{name: "non-object canonical entry", payload: `{"7":null}`, wantTLAState: driverListFieldInvalid, wantIssues: driverListIssueShape | driverListIssueIdentity, wantCanonicalRows: 1},
		{name: "duplicate acronym", payload: `{"7":{"Tla":"ABC","\u0054la":"ABC"}}`, wantTLAState: driverListFieldInvalid, wantObject: true, wantIssues: driverListIssueShape | driverListIssueIdentity, wantCanonicalRows: 1},
		{name: "duplicate racing number", payload: `{"7":{"RacingNumber":"7","\u0052acingNumber":"7"}}`, wantRacingState: driverListFieldInvalid, wantObject: true, wantIssues: driverListIssueShape | driverListIssueIdentity, wantCanonicalRows: 1},
		{name: "duplicate canonical entry", payload: `{"7":{"Tla":"ABC"},"\u0037":{"Tla":"DEF"}}`, wantTLAState: driverListFieldInvalid, wantRacingState: driverListFieldInvalid, wantObject: true, wantDuplicate: true, wantIssues: driverListIssueShape | driverListIssueIdentity, wantCanonicalRows: 1},
		{name: "duplicate still reports Unicode", payload: `{"7":{"Tla":"ABC"},"\u0037":{"Tla":"\ud800"}}`, wantTLAState: driverListFieldInvalid, wantRacingState: driverListFieldInvalid, wantObject: true, wantDuplicate: true, wantIssues: driverListIssueShape | driverListIssueIdentity | driverListIssueUnicode, wantCanonicalRows: 1},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := parseDriverList(json.RawMessage(test.payload))
			if err != nil {
				t.Fatal(err)
			}
			if !got.object || got.count != test.wantCanonicalRows || got.issues != test.wantIssues {
				t.Fatalf("parse result object/count/issues = %t/%d/%b, want true/%d/%b", got.object, got.count, got.issues, test.wantCanonicalRows, test.wantIssues)
			}
			entry := got.entries[0]
			wantEntry := driverListEntryPatch{
				number: 7, object: test.wantObject, duplicate: test.wantDuplicate,
				tla: test.wantTLA, tlaState: test.wantTLAState,
				racingNumberState: test.wantRacingState,
			}
			if entry != wantEntry {
				t.Fatalf("entry = %#v, want %#v", entry, wantEntry)
			}
		})
	}
}

func TestParseDriverListRootAndNormalizedInvariants(t *testing.T) {
	for _, payload := range []string{`null`, `[]`, `"value"`, `7`} {
		got, err := parseDriverList(json.RawMessage(payload))
		want := driverListParseResult{issues: driverListIssueShape}
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Fatalf("parseDriverList(%s) = %#v, %v; want %#v, nil", payload, got, err, want)
		}
	}

	for _, payload := range [][]byte{
		[]byte(`{"7":`),
		{'{', '"', 0xff, '"', ':', '1', '}'},
		[]byte(strings.Repeat("[", 10001) + strings.Repeat("]", 10001)),
	} {
		got, err := parseDriverList(payload)
		if !errors.Is(err, errInvalidNormalizedDriverList) || got != (driverListParseResult{}) {
			t.Fatalf("invalid normalized payload result = %#v, %v", got, err)
		}
	}
}

func TestParseDriverListIssueOccurrencesStayBounded(t *testing.T) {
	payload := `{"1":{"Tla":"\ud800","RacingNumber":"2"},"2":null,"3":{"Tla":"ABCDE"},"\udfff":{},"4":{"\ud800":0,"Tla":"AB"}}`
	got, err := parseDriverList(json.RawMessage(payload))
	if err != nil {
		t.Fatal(err)
	}
	want := driverListIssueUnicode | driverListIssueShape | driverListIssueIdentity
	if got.issues != want {
		t.Fatalf("issues = %b, want %b", got.issues, want)
	}
}

func TestParseDriverListReportsDuplicateOverflowEntry(t *testing.T) {
	firstThirtyTwo, err := parseDriverList(json.RawMessage(syntheticDriverList(1, maxDriverRegistryEntries)))
	if err != nil {
		t.Fatal(err)
	}
	thirtyThree := syntheticDriverList(1, maxDriverRegistryEntries+1)
	payload := thirtyThree[:len(thirtyThree)-1] + `,"\u0033\u0033":{"Tla":"ZZZ"}}`
	got, err := parseDriverList(json.RawMessage(payload))
	if err != nil {
		t.Fatal(err)
	}
	want := firstThirtyTwo
	want.issues = driverListIssueLimit | driverListIssueShape | driverListIssueIdentity
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("overflow duplicate result =\n%#v\nwant\n%#v", got, want)
	}
}

func TestReduceDriverRegistryStagesSparseFeedWithoutFreezing(t *testing.T) {
	state := driverRegistryState{}
	steps := []struct {
		name    string
		payload string
		want    driverRegistryState
		issues  driverListIssueSet
	}{
		{
			name:    "acronym starts staging",
			payload: `{"44":{"Tla":"AAA"}}`,
			want: driverRegistryTestState(driverRegistryEntry{
				number: 44, tla: "AAA", tlaState: driverListFieldValid,
			}),
		},
		{
			name:    "matching number enriches staging",
			payload: `{"44":{"RacingNumber":"44"}}`,
			want: driverRegistryTestState(driverRegistryEntry{
				number: 44, tla: "AAA", tlaState: driverListFieldValid,
				racingNumberState: driverListFieldValid,
			}),
		},
		{
			name:    "lower number is stored in canonical order",
			payload: `{"7":{"Tla":"BBB"}}`,
			want: driverRegistryTestState(
				driverRegistryEntry{number: 7, tla: "BBB", tlaState: driverListFieldValid},
				driverRegistryEntry{number: 44, tla: "AAA", tlaState: driverListFieldValid, racingNumberState: driverListFieldValid},
			),
		},
		{
			name:    "invalid present acronym cannot become omission",
			payload: `{"44":{"Tla":"\ud800"}}`,
			want: driverRegistryTestState(
				driverRegistryEntry{number: 7, tla: "BBB", tlaState: driverListFieldValid},
				driverRegistryEntry{number: 44, tlaState: driverListFieldInvalid, racingNumberState: driverListFieldValid},
			),
			issues: driverListIssueUnicode | driverListIssueIdentity,
		},
		{
			name:    "unrelated field does not restore acronym",
			payload: `{"44":{"RacingNumber":"44"}}`,
			want: driverRegistryTestState(
				driverRegistryEntry{number: 7, tla: "BBB", tlaState: driverListFieldValid},
				driverRegistryEntry{number: 44, tlaState: driverListFieldInvalid, racingNumberState: driverListFieldValid},
			),
		},
		{
			name:    "valid replacement restores acronym",
			payload: `{"44":{"Tla":"CCC"}}`,
			want: driverRegistryTestState(
				driverRegistryEntry{number: 7, tla: "BBB", tlaState: driverListFieldValid},
				driverRegistryEntry{number: 44, tla: "CCC", tlaState: driverListFieldValid, racingNumberState: driverListFieldValid},
			),
		},
		{
			name:    "invalid present racing number latches",
			payload: `{"7":{"RacingNumber":"8"}}`,
			want: driverRegistryTestState(
				driverRegistryEntry{number: 7, tla: "BBB", tlaState: driverListFieldValid, racingNumberState: driverListFieldInvalid},
				driverRegistryEntry{number: 44, tla: "CCC", tlaState: driverListFieldValid, racingNumberState: driverListFieldValid},
			),
			issues: driverListIssueIdentity,
		},
		{
			name:    "acronym does not restore racing number",
			payload: `{"7":{"Tla":"DDD"}}`,
			want: driverRegistryTestState(
				driverRegistryEntry{number: 7, tla: "DDD", tlaState: driverListFieldValid, racingNumberState: driverListFieldInvalid},
				driverRegistryEntry{number: 44, tla: "CCC", tlaState: driverListFieldValid, racingNumberState: driverListFieldValid},
			),
		},
		{
			name:    "matching replacement restores racing number",
			payload: `{"7":{"RacingNumber":"7"}}`,
			want: driverRegistryTestState(
				driverRegistryEntry{number: 7, tla: "DDD", tlaState: driverListFieldValid, racingNumberState: driverListFieldValid},
				driverRegistryEntry{number: 44, tla: "CCC", tlaState: driverListFieldValid, racingNumberState: driverListFieldValid},
			),
		},
	}

	for _, step := range steps {
		t.Run(step.name, func(t *testing.T) {
			got := reduceDriverRegistryRaw(t, state, Feed, step.payload)
			wantDisposition := driverRegistryDispositionStaged
			if got.state == state {
				wantDisposition = driverRegistryDispositionNoUpdate
			}
			want := driverRegistryReduction{state: step.want, disposition: wantDisposition, issues: step.issues}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("reduction =\n%#v\nwant\n%#v", got, want)
			}
			if got.state.frozen || got.state.synchronized {
				t.Fatalf("feed froze or synchronized registry: %#v", got.state)
			}
			state = got.state
		})
	}
}

func TestReduceDriverRegistryFeedScopesInvalidEntries(t *testing.T) {
	got := reduceDriverRegistryRaw(t, driverRegistryState{}, Feed,
		`{"3":{"Tla":"CCC"},"2":{"Tla":"\ud800"},"1":{"Tla":"AAA"}}`)
	want := driverRegistryReduction{
		state: driverRegistryTestState(
			driverRegistryEntry{number: 1, tla: "AAA", tlaState: driverListFieldValid},
			driverRegistryEntry{number: 2, tlaState: driverListFieldInvalid},
			driverRegistryEntry{number: 3, tla: "CCC", tlaState: driverListFieldValid},
		),
		disposition: driverRegistryDispositionStaged,
		issues:      driverListIssueUnicode | driverListIssueIdentity,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("reduction =\n%#v\nwant\n%#v", got, want)
	}

	malformedRoot := reduceDriverRegistryRaw(t, got.state, Feed, `[]`)
	want.state.synchronized = false
	want.disposition = driverRegistryDispositionUnavailable
	want.issues = driverListIssueShape
	if !reflect.DeepEqual(malformedRoot, want) {
		t.Fatalf("malformed root =\n%#v\nwant\n%#v", malformedRoot, want)
	}
}

func TestReduceDriverRegistryBoundsStagedFeed(t *testing.T) {
	overLimit := reduceDriverRegistryRaw(t, driverRegistryState{}, Feed, syntheticDriverList(1, 33))
	wantOverLimit := driverRegistryReduction{issues: driverListIssueLimit}
	if !reflect.DeepEqual(overLimit, wantOverLimit) {
		t.Fatalf("33-entry feed reduction =\n%#v\nwant\n%#v", overLimit, wantOverLimit)
	}

	staged := driverRegistryTestState(driverRegistryEntry{number: 99, tla: "OLD", tlaState: driverListFieldValid})
	thirtyTwo := syntheticDriverList(1, maxDriverRegistryEntries)
	for _, payload := range []string{
		thirtyTwo[:len(thirtyTwo)-1] + `,"99":{"Tla":"NEW"}}`,
		`{"99":{"Tla":"NEW"},` + thirtyTwo[1:],
	} {
		got := reduceDriverRegistryRaw(t, staged, Feed, payload)
		want := driverRegistryReduction{state: staged, issues: driverListIssueLimit}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("over-limit feed order changed state =\n%#v\nwant\n%#v", got, want)
		}
	}

	full := driverRegistryTestState(syntheticRegistryEntries(100, maxDriverRegistryEntries)...)
	overflow := reduceDriverRegistryRaw(t, full, Feed, `{"999":{"Tla":"ZZZ"}}`)
	want := driverRegistryReduction{
		state:       full,
		disposition: driverRegistryDispositionNoUpdate,
		issues:      driverListIssueLimit,
	}
	if !reflect.DeepEqual(overflow, want) {
		t.Fatalf("full-state overflow =\n%#v\nwant\n%#v", overflow, want)
	}

	updated := full
	updated.drivers[0].tla = "NEW"
	for _, payload := range []string{
		`{"999":{"Tla":"ZZZ"},"100":{"Tla":"NEW"}}`,
		`{"100":{"Tla":"NEW"},"999":{"Tla":"ZZZ"}}`,
	} {
		got := reduceDriverRegistryRaw(t, full, Feed, payload)
		want := driverRegistryReduction{
			state: updated, disposition: driverRegistryDispositionStaged, issues: driverListIssueLimit,
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("bounded feed lost known-driver update =\n%#v\nwant\n%#v", got, want)
		}
	}
}

func TestReduceDriverRegistrySnapshotKeepsUnknownUnicodeAtIssueScope(t *testing.T) {
	got := reduceDriverRegistryRaw(t, driverRegistryState{}, Snapshot,
		`{"\ud800":{"Tla":"IGNORED"},"7":{"Tla":"ABC","\udfff":"opaque","Future":"\ud800"}}`)
	wantState := driverRegistryTestState(driverRegistryEntry{
		number: 7, tla: "ABC", tlaState: driverListFieldValid, racingNumberState: driverListFieldValid,
	})
	wantState.frozen = true
	wantState.synchronized = true
	want := driverRegistryReduction{
		state: wantState, disposition: driverRegistryDispositionFrozen, issues: driverListIssueUnicode,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unknown Unicode snapshot =\n%#v\nwant\n%#v", got, want)
	}
}

func TestReduceDriverRegistryFreezesOnlyCoherentSnapshot(t *testing.T) {
	staged := driverRegistryTestState(driverRegistryEntry{number: 99, tla: "OLD", tlaState: driverListFieldValid})
	got := reduceDriverRegistryRaw(t, staged, Snapshot,
		`{"2":{"Tla":"BBB"},"1":{"RacingNumber":"1","Tla":"AAA"},"_kf":true}`)
	wantState := driverRegistryTestState(
		driverRegistryEntry{number: 1, tla: "AAA", tlaState: driverListFieldValid, racingNumberState: driverListFieldValid},
		driverRegistryEntry{number: 2, tla: "BBB", tlaState: driverListFieldValid, racingNumberState: driverListFieldValid},
	)
	wantState.frozen = true
	wantState.synchronized = true
	want := driverRegistryReduction{state: wantState, disposition: driverRegistryDispositionFrozen}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("freeze =\n%#v\nwant\n%#v", got, want)
	}

	tests := []struct {
		name    string
		payload string
		issues  driverListIssueSet
	}{
		{name: "empty", payload: `{}`, issues: driverListIssueIdentity},
		{name: "missing acronym", payload: `{"1":{"RacingNumber":"1"}}`, issues: driverListIssueIdentity},
		{name: "malformed acronym", payload: `{"1":{"Tla":"\ud800"}}`, issues: driverListIssueUnicode | driverListIssueIdentity},
		{name: "non-object entry", payload: `{"1":null}`, issues: driverListIssueShape | driverListIssueIdentity},
		{name: "duplicate entry", payload: `{"1":{"Tla":"AAA"},"\u0031":{"Tla":"AAA"}}`, issues: driverListIssueShape | driverListIssueIdentity},
		{name: "too many", payload: syntheticDriverList(1, 33), issues: driverListIssueLimit},
		{name: "non-object root", payload: `[]`, issues: driverListIssueShape},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			result := reduceDriverRegistryRaw(t, staged, Snapshot, test.payload)
			want := driverRegistryReduction{
				state:       staged,
				disposition: driverRegistryDispositionUnavailable,
				issues:      test.issues,
			}
			if !reflect.DeepEqual(result, want) {
				t.Fatalf("incoherent snapshot =\n%#v\nwant\n%#v", result, want)
			}
		})
	}
}

func TestReduceDriverRegistryFrozenAgreementAndConflict(t *testing.T) {
	frozen := driverRegistryTestState(
		driverRegistryEntry{number: 1, tla: "AAA", tlaState: driverListFieldValid, racingNumberState: driverListFieldValid},
		driverRegistryEntry{number: 2, tla: "BBB", tlaState: driverListFieldValid, racingNumberState: driverListFieldValid},
	)
	frozen.frozen = true
	frozen.synchronized = false

	agreeing := reduceDriverRegistryRaw(t, frozen, Snapshot,
		`{"2":{"RacingNumber":"2","Tla":"BBB"},"1":{"Tla":"AAA"}}`)
	wantAgreed := frozen
	wantAgreed.synchronized = true
	if want := (driverRegistryReduction{state: wantAgreed, disposition: driverRegistryDispositionRefreshed}); !reflect.DeepEqual(agreeing, want) {
		t.Fatalf("agreement =\n%#v\nwant\n%#v", agreeing, want)
	}

	tests := []struct {
		name    string
		payload string
		issues  driverListIssueSet
	}{
		{name: "missing frozen driver", payload: `{"1":{"Tla":"AAA"}}`, issues: driverListIssueConflict},
		{name: "new driver", payload: `{"1":{"Tla":"AAA"},"2":{"Tla":"BBB"},"3":{"Tla":"CCC"}}`, issues: driverListIssueConflict},
		{name: "acronym conflict", payload: `{"1":{"Tla":"AAA"},"2":{"Tla":"CCC"}}`, issues: driverListIssueConflict},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := reduceDriverRegistryRaw(t, wantAgreed, Snapshot, test.payload)
			wantState := wantAgreed
			wantState.synchronized = false
			want := driverRegistryReduction{state: wantState, disposition: driverRegistryDispositionConflict, issues: test.issues}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("conflict =\n%#v\nwant\n%#v", got, want)
			}
		})
	}

	malformed := reduceDriverRegistryRaw(t, wantAgreed, Snapshot,
		`{"1":{"Tla":"AAA"},"2":{"RacingNumber":"3","Tla":"BBB"}}`)
	wantUnavailable := wantAgreed
	wantUnavailable.synchronized = false
	if want := (driverRegistryReduction{
		state: wantUnavailable, disposition: driverRegistryDispositionUnavailable, issues: driverListIssueIdentity,
	}); !reflect.DeepEqual(malformed, want) {
		t.Fatalf("malformed frozen snapshot =\n%#v\nwant\n%#v", malformed, want)
	}
}

func TestReduceDriverRegistryFrozenFeedCannotRewriteOrResynchronize(t *testing.T) {
	frozen := driverRegistryTestState(
		driverRegistryEntry{number: 1, tla: "AAA", tlaState: driverListFieldValid, racingNumberState: driverListFieldValid},
		driverRegistryEntry{number: 2, tla: "BBB", tlaState: driverListFieldValid, racingNumberState: driverListFieldValid},
	)
	frozen.frozen = true
	frozen.synchronized = true

	tests := []struct {
		name    string
		payload string
		issues  driverListIssueSet
	}{
		{name: "new roster member", payload: `{"3":{"Tla":"CCC"}}`, issues: driverListIssueConflict},
		{name: "acronym conflict", payload: `{"2":{"Tla":"CCC"}}`, issues: driverListIssueConflict},
		{name: "racing-number conflict", payload: `{"2":{"RacingNumber":"3"}}`, issues: driverListIssueIdentity | driverListIssueConflict},
		{name: "malformed entry", payload: `{"2":null}`, issues: driverListIssueShape | driverListIssueIdentity | driverListIssueConflict},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got := reduceDriverRegistryRaw(t, frozen, Feed, test.payload)
			wantState := frozen
			wantState.synchronized = false
			want := driverRegistryReduction{state: wantState, disposition: driverRegistryDispositionConflict, issues: test.issues}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("feed conflict =\n%#v\nwant\n%#v", got, want)
			}
		})
	}

	matching := reduceDriverRegistryRaw(t, frozen, Feed,
		`{"2":{"RacingNumber":"2","Tla":"BBB","Future":"\ud800"}}`)
	if want := (driverRegistryReduction{state: frozen}); !reflect.DeepEqual(matching, want) {
		t.Fatalf("matching feed =\n%#v\nwant\n%#v", matching, want)
	}

	unsynchronized := frozen
	unsynchronized.synchronized = false
	stillUnsynchronized := reduceDriverRegistryRaw(t, unsynchronized, Feed,
		`{"1":{"Tla":"AAA"},"2":{"Tla":"BBB"}}`)
	if want := (driverRegistryReduction{state: unsynchronized}); !reflect.DeepEqual(stillUnsynchronized, want) {
		t.Fatalf("feed resynchronization =\n%#v\nwant\n%#v", stillUnsynchronized, want)
	}
}

func TestReduceDriverRegistryRejectsUnknownSourceWithoutStateLoss(t *testing.T) {
	state := driverRegistryTestState(driverRegistryEntry{number: 7, tla: "ABC", tlaState: driverListFieldValid})
	parsed, err := parseDriverList(json.RawMessage(`{"8":{"Tla":"DEF"}}`))
	if err != nil {
		t.Fatal(err)
	}
	got, err := reduceDriverRegistry(state, 0, parsed)
	if !errors.Is(err, errInvalidDriverRegistryUpdate) || got != (driverRegistryReduction{}) {
		t.Fatalf("unknown source result = %#v, %v", got, err)
	}
}

func TestDriverRegistryResultShapesStayBounded(t *testing.T) {
	for _, test := range []struct {
		value  any
		fields string
	}{
		{driverListEntryPatch{}, "number object duplicate tla tlaState racingNumberState"},
		{driverListParseResult{}, "entries count object issues"},
		{driverRegistryEntry{}, "number tla tlaState racingNumberState"},
		{driverRegistryState{}, "drivers count frozen synchronized"},
		{driverRegistryReduction{}, "state disposition issues"},
	} {
		typeOf := reflect.TypeOf(test.value)
		var names []string
		for index := 0; index < typeOf.NumField(); index++ {
			names = append(names, typeOf.Field(index).Name)
		}
		if got := strings.Join(names, " "); got != test.fields {
			t.Fatalf("review full oracle for %s: %s, want %s", typeOf, got, test.fields)
		}
	}
}

func reduceDriverRegistryRaw(
	t *testing.T,
	state driverRegistryState,
	source Source,
	payload string,
) driverRegistryReduction {
	t.Helper()
	parsed, err := parseDriverList(json.RawMessage(payload))
	if err != nil {
		t.Fatal(err)
	}
	got, err := reduceDriverRegistry(state, source, parsed)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func driverRegistryTestState(entries ...driverRegistryEntry) driverRegistryState {
	var state driverRegistryState
	copy(state.drivers[:], entries)
	state.count = uint8(len(entries))
	return state
}

func syntheticRegistryEntries(start, count int) []driverRegistryEntry {
	entries := make([]driverRegistryEntry, count)
	for index := range entries {
		entries[index] = driverRegistryEntry{
			number: int64(start + index), tla: syntheticDriverTLA(index),
			tlaState: driverListFieldValid,
		}
	}
	return entries
}

func syntheticDriverList(start, count int) string {
	var result strings.Builder
	result.WriteByte('{')
	for index := 0; index < count; index++ {
		if index != 0 {
			result.WriteByte(',')
		}
		number := start + index
		fmt.Fprintf(&result, "%q:{\"RacingNumber\":%q,\"Tla\":%q}",
			fmt.Sprint(number), fmt.Sprint(number), syntheticDriverTLA(index))
	}
	result.WriteByte('}')
	return result.String()
}

func syntheticDriverTLA(index int) string {
	return string([]byte{
		'A' + byte(index/(26*26)%26),
		'A' + byte(index/26%26),
		'A' + byte(index%26),
	})
}
