package f1engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

type sessionInfoFixture struct {
	Name      string          `json:"name"`
	Synthetic bool            `json:"synthetic"`
	Payload   json.RawMessage `json:"payload"`
}

type sessionInfoFixtureExpectation struct {
	season      int64
	meetingKey  int64
	routeKey    int64
	sessionType canonicalSessionType
	sessionName canonicalSessionName
	startUTC    string
	endUTC      string
	utcOffset   time.Duration
}

func TestParseSessionInfoClassifiesSyntheticFixtures(t *testing.T) {
	expectations := map[string]sessionInfoFixtureExpectation{
		"2021_preseason_practice_1": {
			2021, 11, 201, canonicalSessionTypeTesting, canonicalSessionNameTestingDay1,
			"2021-01-11T08:15:00Z", "2021-01-11T11:45:00Z", time.Hour,
		},
		"2022_preseason_practice_2": {
			2022, 12, 202, canonicalSessionTypeTesting, canonicalSessionNameTestingDay2,
			"2022-01-12T08:15:00Z", "2022-01-12T11:45:00Z", time.Hour,
		},
		"2022_preseason_practice_3": {
			2022, 12, 203, canonicalSessionTypeTesting, canonicalSessionNameTestingDay3,
			"2022-01-13T08:15:00Z", "2022-01-13T11:45:00Z", time.Hour,
		},
		"2023_preseason_practice_1": {
			2023, 13, 204, canonicalSessionTypeTesting, canonicalSessionNameTestingDay1,
			"2023-01-11T11:15:00Z", "2023-01-11T14:45:00Z", -2 * time.Hour,
		},
		"2024_preseason_practice_2": {
			2024, 14, 205, canonicalSessionTypeTesting, canonicalSessionNameTestingDay2,
			"2024-01-12T11:15:00Z", "2024-01-12T14:45:00Z", -2 * time.Hour,
		},
		"2024_preseason_practice_3": {
			2024, 14, 206, canonicalSessionTypeTesting, canonicalSessionNameTestingDay3,
			"2024-01-13T11:15:00Z", "2024-01-13T14:45:00Z", -2 * time.Hour,
		},
		"2025_preseason_day_1": {
			2025, 15, 207, canonicalSessionTypeTesting, canonicalSessionNameTestingDay1,
			"2025-01-11T08:45:00Z", "2025-01-11T12:15:00Z", 30 * time.Minute,
		},
		"2026_preseason_day_2": {
			2026, 16, 208, canonicalSessionTypeTesting, canonicalSessionNameTestingDay2,
			"2026-01-12T08:45:00Z", "2026-01-12T12:15:00Z", 30 * time.Minute,
		},
		"2026_preseason_day_3": {
			2026, 16, 209, canonicalSessionTypeTesting, canonicalSessionNameTestingDay3,
			"2026-01-13T08:45:00Z", "2026-01-13T12:15:00Z", 30 * time.Minute,
		},
		"2021_example_practice_1_initial": {
			2021, 21, 101, canonicalSessionTypePractice, canonicalSessionNamePractice1,
			"2021-05-04T08:15:00Z", "2021-05-04T09:45:00Z", 2 * time.Hour,
		},
		"2021_example_practice_1_corrected": {
			2021, 21, 102, canonicalSessionTypePractice, canonicalSessionNamePractice1,
			"2021-05-04T08:15:00Z", "2021-05-04T09:45:00Z", 2 * time.Hour,
		},
		"2021_example_practice_2": {
			2021, 21, 103, canonicalSessionTypePractice, canonicalSessionNamePractice2,
			"2021-05-04T12:10:00Z", "2021-05-04T13:20:00Z", 2 * time.Hour,
		},
		"2021_example_practice_3": {
			2021, 21, 104, canonicalSessionTypePractice, canonicalSessionNamePractice3,
			"2021-05-05T09:20:00Z", "2021-05-05T10:35:00Z", 2 * time.Hour,
		},
		"2020_special_practice": {
			// 1057 is the accepted 2020 classification constant, not incidental fixture data.
			2020, 1057, 301, canonicalSessionTypePractice, canonicalSessionNamePractice1,
			"2020-08-17T10:20:00Z", "2020-08-17T11:40:00Z", -time.Hour,
		},
		"2021_example_qualifying": {
			2021, 21, 105, canonicalSessionTypeQualifying, canonicalSessionNameQualifying,
			"2021-05-05T12:05:00Z", "2021-05-05T13:10:00Z", 2 * time.Hour,
		},
		"2023_example_sprint_shootout": {
			2023, 23, 401, canonicalSessionTypeSprintQualifying, canonicalSessionNameSprintQualifying,
			"2023-05-07T02:40:00Z", "2023-05-07T03:25:00Z", 5*time.Hour + 30*time.Minute,
		},
		"2024_example_sprint_qualifying": {
			2024, 24, 501, canonicalSessionTypeSprintQualifying, canonicalSessionNameSprintQualifying,
			"2024-05-07T11:10:00Z", "2024-05-07T11:55:00Z", -3 * time.Hour,
		},
		"2021_example_sprint_qualifying": {
			2021, 25, 601, canonicalSessionTypeSprint, canonicalSessionNameSprint,
			"2021-05-07T12:10:00Z", "2021-05-07T12:50:00Z", time.Hour,
		},
		"2023_example_sprint": {
			2023, 23, 402, canonicalSessionTypeSprint, canonicalSessionNameSprint,
			"2023-05-07T07:40:00Z", "2023-05-07T08:20:00Z", 5*time.Hour + 30*time.Minute,
		},
		"2021_example_race": {
			2021, 21, 106, canonicalSessionTypeRace, canonicalSessionNameRace,
			"2021-05-06T12:05:00Z", "2021-05-06T14:35:00Z", 2 * time.Hour,
		},
	}

	contents, err := os.ReadFile("testdata/session_info/classification_cases.json")
	if err != nil {
		t.Fatalf("read fixtures: %v", err)
	}
	var fixtures []sessionInfoFixture
	if err := json.Unmarshal(contents, &fixtures); err != nil {
		t.Fatalf("decode fixtures: %v", err)
	}
	if len(fixtures) != len(expectations) {
		t.Fatalf("fixture count = %d, want %d", len(fixtures), len(expectations))
	}

	parsed := make(map[string]sessionInfoParseResult, len(fixtures))
	seenNames := make(map[string]bool, len(fixtures))
	for _, fixture := range fixtures {
		fixture := fixture
		t.Run(fixture.Name, func(t *testing.T) {
			if seenNames[fixture.Name] {
				t.Fatalf("duplicate fixture name %q", fixture.Name)
			}
			seenNames[fixture.Name] = true
			expectation, ok := expectations[fixture.Name]
			if !ok {
				t.Fatalf("fixture has no independent expectation")
			}
			if !fixture.Synthetic {
				t.Fatal("fixture must be marked synthetic")
			}

			before := bytes.Clone(fixture.Payload)
			got, err := parseSessionInfo(fixture.Payload)
			if err != nil {
				t.Fatalf("parseSessionInfo() error = %v", err)
			}
			want := sessionInfoParseResult{
				identity: SessionInfoIdentity{
					Season:      expectation.season,
					meetingKey:  expectation.meetingKey,
					sessionType: expectation.sessionType,
					sessionName: expectation.sessionName,
				},
				identityAvailable: true,
				routeKey:          expectation.routeKey,
				routeAvailable:    true,
				schedule: sessionInfoSchedule{
					startUTC:  mustSessionInfoTime(t, expectation.startUTC),
					endUTC:    mustSessionInfoTime(t, expectation.endUTC),
					utcOffset: expectation.utcOffset,
				},
				scheduleAvailable: true,
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("parseSessionInfo() = %#v, want %#v", got, want)
			}
			if !bytes.Equal(fixture.Payload, before) {
				t.Error("parser mutated fixture payload")
			}
			parsed[fixture.Name] = got
		})
	}
	for name := range expectations {
		if !seenNames[name] {
			t.Errorf("missing fixture %q", name)
		}
	}

	initial := parsed["2021_example_practice_1_initial"]
	corrected := parsed["2021_example_practice_1_corrected"]
	if initial.identity != corrected.identity || initial.schedule != corrected.schedule {
		t.Fatal("correction fixture changed logical identity or schedule")
	}
	if initial.routeKey != 101 || corrected.routeKey != 102 || initial.routeKey == corrected.routeKey {
		t.Fatalf("route correction = %d to %d, want 101 to 102", initial.routeKey, corrected.routeKey)
	}
}

func TestClassifySessionInfoRejectsNearMisses(t *testing.T) {
	tests := []struct {
		name        string
		season      int64
		meetingKey  int64
		meetingName string
		sourceType  string
		sourceName  string
	}{
		{name: "testing year below range", season: 2020, meetingName: "Pre-Season Test", sourceType: "Practice", sourceName: "Practice 1"},
		{name: "new testing name in first era", season: 2022, meetingName: "Pre-Season Testing", sourceType: "Practice", sourceName: "Practice 1"},
		{name: "old testing name in middle era", season: 2023, meetingName: "Pre-Season Test", sourceType: "Practice", sourceName: "Practice 1"},
		{name: "practice name in day era", season: 2025, meetingName: "Pre-Season Testing", sourceType: "Practice", sourceName: "Practice 1"},
		{name: "day name before day era", season: 2024, meetingName: "Pre-Season Testing", sourceType: "Practice", sourceName: "Day 1"},
		{name: "testing year above range", season: 2027, meetingName: "Pre-Season Testing", sourceType: "Practice", sourceName: "Day 1"},
		{name: "testing day zero", season: 2025, meetingName: "Pre-Season Testing", sourceType: "Practice", sourceName: "Day 0"},
		{name: "testing day four", season: 2025, meetingName: "Pre-Season Testing", sourceType: "Practice", sourceName: "Day 4"},
		{name: "testing day leading zero", season: 2025, meetingName: "Pre-Season Testing", sourceType: "Practice", sourceName: "Day 01"},
		{name: "testing meeting wrong case", season: 2025, meetingName: "Pre-season Testing", sourceType: "Practice", sourceName: "Day 1"},
		{name: "testing meeting trailing space", season: 2025, meetingName: "Pre-Season Testing ", sourceType: "Practice", sourceName: "Day 1"},
		{name: "testing source type wrong case", season: 2025, meetingName: "Pre-Season Testing", sourceType: "practice", sourceName: "Day 1"},
		{name: "testing source name wrong case", season: 2025, meetingName: "Pre-Season Testing", sourceType: "Practice", sourceName: "day 1"},
		{name: "grand prix wrong case", season: 2025, meetingName: "Example grand prix", sourceType: "Race", sourceName: "Race"},
		{name: "grand prix trailing space", season: 2025, meetingName: "Example Grand Prix ", sourceType: "Race", sourceName: "Race"},
		{name: "source type wrong case", season: 2025, meetingName: "Example Grand Prix", sourceType: "race", sourceName: "Race"},
		{name: "source name wrong case", season: 2025, meetingName: "Example Grand Prix", sourceType: "Race", sourceName: "race"},
		{name: "source name trailing space", season: 2025, meetingName: "Example Grand Prix", sourceType: "Race", sourceName: "Race "},
		{name: "special practice wrong year", season: 2021, meetingKey: 1057, meetingName: "Example", sourceType: "Practice", sourceName: "Practice"},
		{name: "special practice wrong meeting key", season: 2020, meetingKey: 1058, meetingName: "Example", sourceType: "Practice", sourceName: "Practice"},
		{name: "race-like sprint qualifying before 2021", season: 2020, meetingName: "Example Grand Prix", sourceType: "Race", sourceName: "Sprint Qualifying"},
		{name: "race-like sprint qualifying after 2021", season: 2022, meetingName: "Example Grand Prix", sourceType: "Race", sourceName: "Sprint Qualifying"},
		{name: "unknown broad type", season: 2025, meetingName: "Example Grand Prix", sourceType: "Sprint", sourceName: "Sprint"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, ok := classifySessionInfo(
				test.season,
				test.meetingKey,
				test.meetingName,
				test.sourceType,
				test.sourceName,
			)
			if ok || got != (sessionClassification{}) {
				t.Errorf("classifySessionInfo() = %#v, %t, want unresolved", got, ok)
			}
		})
	}
}

func TestClassifySessionInfoUsesOnlyExactGrandPrixSuffix(t *testing.T) {
	got, ok := classifySessionInfo(9999, 1, " Grand Prix", "Race", "Race")
	want := sessionClassification{canonicalSessionTypeRace, canonicalSessionNameRace}
	if !ok || got != want {
		t.Fatalf("classifySessionInfo() = %#v, %t, want %#v, true", got, ok, want)
	}
}

func TestParsePositiveCanonicalInt64(t *testing.T) {
	tests := []struct {
		name  string
		raw   string
		want  int64
		valid bool
	}{
		{name: "minimum", raw: `1`, want: 1, valid: true},
		{name: "ordinary", raw: `1057`, want: 1057, valid: true},
		{name: "structural whitespace", raw: " \t1057\n", want: 1057, valid: true},
		{name: "maximum", raw: `9223372036854775807`, want: 9223372036854775807, valid: true},
		{name: "empty", raw: ``},
		{name: "zero", raw: `0`},
		{name: "negative", raw: `-1`},
		{name: "leading plus", raw: `+1`},
		{name: "leading zero", raw: `01`},
		{name: "fraction", raw: `1.0`},
		{name: "exponent", raw: `1e3`},
		{name: "quoted", raw: `"1057"`},
		{name: "overflow", raw: `9223372036854775808`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, valid := parsePositiveCanonicalInt64(json.RawMessage(test.raw))
			if got != test.want || valid != test.valid {
				t.Errorf("parsePositiveCanonicalInt64(%q) = %d, %t, want %d, %t", test.raw, got, valid, test.want, test.valid)
			}
		})
	}
}

func TestParseSessionInfoLocalTime(t *testing.T) {
	tests := []struct {
		name  string
		raw   string
		want  string
		valid bool
	}{
		{name: "minimum", raw: `"1000-01-01T00:00:00"`, want: "1000-01-01T00:00:00", valid: true},
		{name: "maximum", raw: `"9999-12-31T23:59:59"`, want: "9999-12-31T23:59:59", valid: true},
		{name: "leap year divisible by four", raw: `"2024-02-29T12:34:56"`, want: "2024-02-29T12:34:56", valid: true},
		{name: "leap year divisible by four hundred", raw: `"2000-02-29T12:34:56"`, want: "2000-02-29T12:34:56", valid: true},
		{name: "year below range", raw: `"0999-12-31T23:59:59"`},
		{name: "year zero", raw: `"0000-01-01T00:00:00"`},
		{name: "five digit year", raw: `"10000-01-01T00:00:00"`},
		{name: "century non-leap year", raw: `"1900-02-29T12:34:56"`},
		{name: "invalid month", raw: `"2025-13-01T00:00:00"`},
		{name: "invalid day", raw: `"2025-04-31T00:00:00"`},
		{name: "invalid hour", raw: `"2025-01-01T24:00:00"`},
		{name: "invalid minute", raw: `"2025-01-01T00:60:00"`},
		{name: "leap second", raw: `"2025-01-01T00:00:60"`},
		{name: "fraction", raw: `"2025-01-01T00:00:00.1"`},
		{name: "Zulu suffix", raw: `"2025-01-01T00:00:00Z"`},
		{name: "numeric offset", raw: `"2025-01-01T00:00:00+01:00"`},
		{name: "leading whitespace", raw: `" 2025-01-01T00:00:00"`},
		{name: "lowercase separator", raw: `"2025-01-01t00:00:00"`},
		{name: "non-string", raw: `20250101`},
		{name: "null", raw: `null`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, valid := parseSessionInfoLocalTime(json.RawMessage(test.raw))
			if valid != test.valid {
				t.Fatalf("parseSessionInfoLocalTime(%q) valid = %t, want %t", test.raw, valid, test.valid)
			}
			if test.valid && got.Format("2006-01-02T15:04:05") != test.want {
				t.Errorf("parseSessionInfoLocalTime(%q) = %s, want %s", test.raw, got, test.want)
			}
			if !test.valid && !got.IsZero() {
				t.Errorf("parseSessionInfoLocalTime(%q) = %s, want zero", test.raw, got)
			}
		})
	}
}

func TestParseSessionInfoGMTOffset(t *testing.T) {
	tests := []struct {
		name  string
		raw   string
		want  time.Duration
		valid bool
	}{
		{name: "zero", raw: `"00:00:00"`, valid: true},
		{name: "positive fractional hour", raw: `"05:45:00"`, want: 5*time.Hour + 45*time.Minute, valid: true},
		{name: "positive maximum", raw: `"14:00:00"`, want: 14 * time.Hour, valid: true},
		{name: "negative fractional hour", raw: `"-00:30:00"`, want: -30 * time.Minute, valid: true},
		{name: "negative maximum", raw: `"-14:00:00"`, want: -14 * time.Hour, valid: true},
		{name: "leading plus", raw: `"+01:00:00"`},
		{name: "negative zero", raw: `"-00:00:00"`},
		{name: "above maximum", raw: `"14:01:00"`},
		{name: "hour overflow", raw: `"15:00:00"`},
		{name: "minute overflow", raw: `"01:60:00"`},
		{name: "nonzero seconds", raw: `"01:00:01"`},
		{name: "one digit hour", raw: `"1:00:00"`},
		{name: "whitespace", raw: `" 01:00:00"`},
		{name: "Zulu", raw: `"Z"`},
		{name: "non-string", raw: `3600`},
		{name: "null", raw: `null`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, valid := parseSessionInfoGMTOffset(json.RawMessage(test.raw))
			if got != test.want || valid != test.valid {
				t.Errorf("parseSessionInfoGMTOffset(%q) = %s, %t, want %s, %t", test.raw, got, valid, test.want, test.valid)
			}
		})
	}
}

func TestParseSessionInfoValidatesBundlesIndependently(t *testing.T) {
	baseline := `{"Meeting":{"Key":21,"Name":"Example Grand Prix"},"Key":101,"Type":"Practice","Name":"Practice 1","StartDate":"2021-05-04T10:15:00","EndDate":"2021-05-04T11:45:00","GmtOffset":"02:00:00"}`
	replace := func(old, replacement string) json.RawMessage {
		t.Helper()
		result := strings.Replace(baseline, old, replacement, 1)
		if result == baseline {
			t.Fatalf("test prerequisite: %q was not present", old)
		}
		return json.RawMessage(result)
	}
	remove := func(value string) json.RawMessage { return replace(value, "") }
	withFields := func(payload json.RawMessage, fields string) json.RawMessage {
		return json.RawMessage(strings.TrimSuffix(string(payload), "}") + "," + fields + "}")
	}
	add := func(fields string) json.RawMessage {
		return withFields(json.RawMessage(baseline), fields)
	}

	baselineResult := sessionInfoParseResult{
		identity: SessionInfoIdentity{
			Season:      2021,
			meetingKey:  21,
			sessionType: canonicalSessionTypePractice,
			sessionName: canonicalSessionNamePractice1,
		},
		identityAvailable: true,
		routeKey:          101,
		routeAvailable:    true,
		schedule: sessionInfoSchedule{
			startUTC:  mustSessionInfoTime(t, "2021-05-04T08:15:00Z"),
			endUTC:    mustSessionInfoTime(t, "2021-05-04T09:45:00Z"),
			utcOffset: 2 * time.Hour,
		},
		scheduleAvailable: true,
	}

	tests := []struct {
		name          string
		payload       json.RawMessage
		identity      bool
		route         bool
		schedule      bool
		issues        sessionInfoIssueSet
		wantRouteKey  int64
		wantSeason    int64
		wantStartUTC  string
		wantEndUTC    string
		wantUTCOffset time.Duration
	}{
		{name: "complete descriptor", payload: json.RawMessage(baseline), identity: true, route: true, schedule: true},
		{name: "valid keyframe metadata", payload: add(`"_kf":true`), identity: true, route: true, schedule: true},
		{name: "invalid keyframe metadata", payload: add(`"_kf":false`), identity: true, route: true, schedule: true, issues: sessionInfoIssueKeyframe},
		{name: "duplicate keyframe metadata", payload: add(`"_kf":true,"_kf":true`), identity: true, route: true, schedule: true, issues: sessionInfoIssueKeyframe},
		{name: "missing route", payload: remove(`,"Key":101`), identity: true, schedule: true, issues: sessionInfoIssueRoute},
		{name: "invalid route", payload: replace(`"Key":101`, `"Key":0`), identity: true, schedule: true, issues: sessionInfoIssueRoute},
		{name: "duplicate route", payload: add(`"Key":102`), identity: true, schedule: true, issues: sessionInfoIssueRoute},
		{name: "missing logical type", payload: remove(`,"Type":"Practice"`), route: true, schedule: true, issues: sessionInfoIssueIdentity},
		{name: "duplicate logical type", payload: add(`"Type":"Practice"`), route: true, schedule: true, issues: sessionInfoIssueIdentity},
		{name: "invalid meeting key", payload: replace(`"Key":21`, `"Key":0`), route: true, schedule: true, issues: sessionInfoIssueIdentity},
		{name: "duplicate meeting key", payload: replace(`"Key":21,"Name"`, `"Key":21,"Key":21,"Name"`), route: true, schedule: true, issues: sessionInfoIssueIdentity},
		{name: "unknown classification", payload: replace(`"Name":"Practice 1"`, `"Name":"Practice 4"`), route: true, schedule: true, issues: sessionInfoIssueClassification},
		{name: "missing end", payload: remove(`,"EndDate":"2021-05-04T11:45:00"`), identity: true, route: true, issues: sessionInfoIssueSchedule},
		{name: "missing offset", payload: remove(`,"GmtOffset":"02:00:00"`), identity: true, route: true, issues: sessionInfoIssueSchedule},
		{name: "invalid offset", payload: replace(`"GmtOffset":"02:00:00"`, `"GmtOffset":"+02:00:00"`), identity: true, route: true, issues: sessionInfoIssueSchedule},
		{name: "duplicate end", payload: add(`"EndDate":"2021-05-04T11:45:00"`), identity: true, route: true, issues: sessionInfoIssueSchedule},
		{name: "equal schedule", payload: replace(`"EndDate":"2021-05-04T11:45:00"`, `"EndDate":"2021-05-04T10:15:00"`), identity: true, route: true, issues: sessionInfoIssueSchedule},
		{name: "reversed schedule", payload: replace(`"EndDate":"2021-05-04T11:45:00"`, `"EndDate":"2021-05-04T09:15:00"`), identity: true, route: true, issues: sessionInfoIssueSchedule},
		{name: "invalid start affects identity and schedule", payload: replace(`"StartDate":"2021-05-04T10:15:00"`, `"StartDate":"2021-02-29T10:15:00"`), route: true, issues: sessionInfoIssueIdentity | sessionInfoIssueSchedule},
		{name: "path cannot repair invalid start", payload: withFields(replace(`"StartDate":"2021-05-04T10:15:00"`, `"StartDate":"2021-02-29T10:15:00"`), `"Path":"2021/2021-05-06_Example_Grand_Prix/2021-05-04_Practice_1/"`), route: true, issues: sessionInfoIssueIdentity | sessionInfoIssueSchedule},
		{name: "number cannot repair unknown classification", payload: withFields(replace(`"Name":"Practice 1"`, `"Name":"Practice 4"`), `"Number":1`), route: true, schedule: true, issues: sessionInfoIssueClassification},
		{name: "meeting number cannot repair invalid meeting key", payload: replace(`"Key":21,"Name"`, `"Key":0,"Number":21,"Name"`), route: true, schedule: true, issues: sessionInfoIssueIdentity},
		{name: "duplicate unknown metadata", payload: add(`"Future":1,"Future":2`), identity: true, route: true, schedule: true},
		{name: "embedded metadata cannot repair identity", payload: json.RawMessage(`{"SessionStatus":"Started","ArchiveStatus":{"Status":"Complete"},"Number":1,"Path":"2021/example/"}`), issues: sessionInfoIssueIdentity | sessionInfoIssueRoute | sessionInfoIssueSchedule},
		{name: "empty object", payload: json.RawMessage(`{}`), issues: sessionInfoIssueIdentity | sessionInfoIssueRoute | sessionInfoIssueSchedule},
		{name: "null root", payload: json.RawMessage(`null`), issues: sessionInfoIssueShape},
		{name: "array root", payload: json.RawMessage(`[]`), issues: sessionInfoIssueShape},
		{name: "large numeric root", payload: json.RawMessage(`1e1000`), issues: sessionInfoIssueShape},
		{
			name:          "season stays local when UTC crosses year",
			payload:       json.RawMessage(`{"Meeting":{"Key":1,"Name":"Example Grand Prix"},"Key":2,"Type":"Race","Name":"Race","StartDate":"2021-01-01T00:30:00","EndDate":"2021-01-01T01:30:00","GmtOffset":"01:00:00"}`),
			identity:      true,
			route:         true,
			schedule:      true,
			wantRouteKey:  2,
			wantSeason:    2021,
			wantStartUTC:  "2020-12-31T23:30:00Z",
			wantEndUTC:    "2021-01-01T00:30:00Z",
			wantUTCOffset: time.Hour,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := parseSessionInfo(test.payload)
			if err != nil {
				t.Fatalf("parseSessionInfo() error = %v", err)
			}
			if got.identityAvailable != test.identity || got.routeAvailable != test.route ||
				got.scheduleAvailable != test.schedule || got.issues != test.issues {
				t.Fatalf("parseSessionInfo() = %#v", got)
			}
			want := baselineResult
			want.issues = test.issues
			if !test.identity {
				want.identity = SessionInfoIdentity{}
				want.identityAvailable = false
			}
			if !test.route {
				want.routeKey = 0
				want.routeAvailable = false
			}
			if !test.schedule {
				want.schedule = sessionInfoSchedule{}
				want.scheduleAvailable = false
			}
			if test.wantStartUTC != "" {
				want = sessionInfoParseResult{
					identity: SessionInfoIdentity{
						Season:      test.wantSeason,
						meetingKey:  1,
						sessionType: canonicalSessionTypeRace,
						sessionName: canonicalSessionNameRace,
					},
					identityAvailable: true,
					routeKey:          test.wantRouteKey,
					routeAvailable:    true,
					schedule: sessionInfoSchedule{
						startUTC:  mustSessionInfoTime(t, test.wantStartUTC),
						endUTC:    mustSessionInfoTime(t, test.wantEndUTC),
						utcOffset: test.wantUTCOffset,
					},
					scheduleAvailable: true,
				}
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("parseSessionInfo() = %#v, want %#v", got, want)
			}
		})
	}
}

func TestParseSessionInfoIsMemberOrderIndependent(t *testing.T) {
	first := json.RawMessage(`{"Meeting":{"Key":21,"Name":"Example Grand Prix"},"Key":101,"Type":"Practice","Name":"Practice 1","StartDate":"2021-05-04T10:15:00","EndDate":"2021-05-04T11:45:00","GmtOffset":"02:00:00"}`)
	second := json.RawMessage(`{"GmtOffset":"02:00:00","StartDate":"2021-05-04T10:15:00","Name":"Practice 1","Meeting":{"Name":"Example Grand Prix","Key":21},"EndDate":"2021-05-04T11:45:00","Type":"Practice","Key":101}`)
	firstResult, firstErr := parseSessionInfo(first)
	secondResult, secondErr := parseSessionInfo(second)
	if firstErr != nil || secondErr != nil {
		t.Fatalf("parse errors = %v, %v", firstErr, secondErr)
	}
	if !reflect.DeepEqual(firstResult, secondResult) {
		t.Errorf("member order changed result: %#v != %#v", firstResult, secondResult)
	}
}

func TestParseSessionInfoRejectsInvalidNormalizedPayload(t *testing.T) {
	for _, payload := range []json.RawMessage{
		json.RawMessage(`{`),
		json.RawMessage{'{', '"', 0xff, '"', ':', '1', '}'},
	} {
		got, err := parseSessionInfo(payload)
		if !errors.Is(err, errInvalidNormalizedSessionInfo) {
			t.Errorf("parseSessionInfo(%q) error = %v", payload, err)
		}
		if got != (sessionInfoParseResult{}) {
			t.Errorf("parseSessionInfo(%q) result = %#v, want zero", payload, got)
		}
	}
}

func mustSessionInfoTime(t *testing.T, value string) time.Time {
	t.Helper()
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		t.Fatalf("invalid expected time %q: %v", value, err)
	}
	return parsed
}

// Fixtures and mutations are independently authored synthetic boundary probes.
// Their contract and research references are in testdata/session_info/SOURCES.md.
func sessionInfoUnicodeFixture(t *testing.T, name string) json.RawMessage {
	t.Helper()
	raw, err := os.ReadFile("testdata/session_info/classification_cases.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixtures []sessionInfoFixture
	if err := json.Unmarshal(raw, &fixtures); err != nil {
		t.Fatal(err)
	}
	for _, fixture := range fixtures {
		if fixture.Name == name {
			if !fixture.Synthetic {
				t.Fatal("fixture must be marked synthetic")
			}
			return fixture.Payload
		}
	}
	t.Fatalf("missing fixture %s", name)
	return nil
}

func mutateSessionInfoUnicode(t *testing.T, raw json.RawMessage, fields ...string) json.RawMessage {
	t.Helper()
	var object map[string]json.RawMessage
	if err := json.Unmarshal(raw, &object); err != nil {
		t.Fatal(err)
	}
	if len(fields) == 3 {
		object[fields[0]] = mutateSessionInfoUnicode(t, object[fields[0]], fields[1:]...)
	} else {
		object[fields[0]] = json.RawMessage(fields[1])
	}
	result, err := json.Marshal(object)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func TestSessionInfoUnicodeGrandPrixRegression(t *testing.T) {
	raw := sessionInfoUnicodeFixture(t, "2021_example_practice_1_initial")
	raw = mutateSessionInfoUnicode(t, raw, "Meeting", "Name", `"\uD800 Grand Prix"`)
	before := bytes.Clone(raw)
	got, err := parseSessionInfo(raw)
	if err != nil {
		t.Fatal(err)
	}
	want := sessionInfoUnicodeExpected(t, sessionInfoIssueUnicode|sessionInfoIssueIdentity)
	assertSessionInfoUnicodeParse(t, got, want)
	if !bytes.Equal(raw, before) {
		t.Fatal("parser mutated source bytes")
	}
}

func sessionInfoUnicodeExpected(t *testing.T, issues sessionInfoIssueSet) sessionInfoParseResult {
	t.Helper()
	state := expectedSessionInfoBatchReductionA(t).state
	want := sessionInfoParseResult{
		identity: state.Identity, identityAvailable: true,
		routeKey: state.routeKey, routeAvailable: true,
		schedule: state.schedule, scheduleAvailable: true,
		issues: issues,
	}
	if issues&(sessionInfoIssueIdentity|sessionInfoIssueClassification) != 0 {
		want.identity, want.identityAvailable = SessionInfoIdentity{}, false
	}
	if issues&sessionInfoIssueRoute != 0 {
		want.routeKey, want.routeAvailable = 0, false
	}
	if issues&sessionInfoIssueSchedule != 0 {
		want.schedule, want.scheduleAvailable = sessionInfoSchedule{}, false
	}
	return want
}

func assertSessionInfoUnicodeParse(t *testing.T, got, want sessionInfoParseResult) {
	t.Helper()
	if got != want {
		t.Fatalf("parse result = %#v, want %#v", got, want)
	}
}

func TestSessionInfoUnicodeStringsAndIndependentBundles(t *testing.T) {
	fixture := sessionInfoUnicodeFixture(t, "2021_example_practice_1_initial")
	tests := []struct {
		name   string
		fields []string
		issues sessionInfoIssueSet
	}{
		{"meeting", []string{"Meeting", "Name", `"\uD800 Grand Prix"`}, sessionInfoIssueUnicode | sessionInfoIssueIdentity},
		{"type", []string{"Type", `"Prac\udfff tice"`}, sessionInfoIssueUnicode | sessionInfoIssueIdentity},
		{"name", []string{"Name", `"Practice 1\ud800"`}, sessionInfoIssueUnicode | sessionInfoIssueIdentity},
		{"start", []string{"StartDate", `"2021-05-04T10:15:0\ud800"`}, sessionInfoIssueUnicode | sessionInfoIssueIdentity | sessionInfoIssueSchedule},
		{"end", []string{"EndDate", `"2021-05-04T11:45:0\udc00"`}, sessionInfoIssueUnicode | sessionInfoIssueSchedule},
		{"offset", []string{"GmtOffset", `"02:00:0\ud800"`}, sessionInfoIssueUnicode | sessionInfoIssueSchedule},
		{"route remains integer grammar", []string{"Key", `"\ud800"`}, sessionInfoIssueUnicode | sessionInfoIssueRoute},
		{"meeting key remains integer grammar", []string{"Meeting", "Key", `"\ud800"`}, sessionInfoIssueUnicode | sessionInfoIssueIdentity},
		{"keyframe", []string{"_kf", `"\ud800"`}, sessionInfoIssueUnicode | sessionInfoIssueKeyframe},
		{"literal replacement", []string{"Meeting", "Name", `"� Grand Prix"`}, 0},
		{"escaped replacement", []string{"Meeting", "Name", `"\uFFFD Grand Prix"`}, 0},
		{"accented", []string{"Meeting", "Name", `"Exémple Grand Prix"`}, 0},
		{"paired", []string{"Meeting", "Name", `"\uD83D\uDE80 Grand Prix"`}, 0},
		{"literal escape", []string{"Meeting", "Name", `"\\uD800 Grand Prix"`}, 0},
		{"escaped type", []string{"Type", `"\u0050ractice"`}, 0},
		{"escaped name", []string{"Name", `"Practice \u0031"`}, 0},
		{"replacement type is scalar valid", []string{"Type", `"�Practice"`}, sessionInfoIssueClassification},
		{"replacement name is scalar valid", []string{"Name", `"\ufffdPractice 1"`}, sessionInfoIssueClassification},
		{"paired start is not ASCII date", []string{"StartDate", `"2021-05-04T10:15:\ud83d\ude80"`}, sessionInfoIssueIdentity | sessionInfoIssueSchedule},
		{"replacement end is not ASCII date", []string{"EndDate", `"2021-05-04T11:45:�"`}, sessionInfoIssueSchedule},
		{"replacement offset is not ASCII offset", []string{"GmtOffset", `"02:00:\ufffd"`}, sessionInfoIssueSchedule},
		{"escaped route digits remain quoted", []string{"Key", `"\u0031\u0030\u0031"`}, sessionInfoIssueRoute},
		{"route exponent", []string{"Key", `101e0`}, sessionInfoIssueRoute},
		{"unknown path value", []string{"Path", `"\ud800"`}, 0},
		{"unknown nested value", []string{"Meeting", "Location", `{"\ud800":"\udfff"}`}, 0},
		{"unsupported type object stays opaque", []string{"Type", `{"\ud800":"\udfff"}`}, sessionInfoIssueIdentity},
		{"null type", []string{"Type", `null`}, sessionInfoIssueIdentity},
		{"null meeting", []string{"Meeting", `null`}, sessionInfoIssueIdentity},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			raw := mutateSessionInfoUnicode(t, fixture, test.fields...)
			before := bytes.Clone(raw)
			got, err := parseSessionInfo(raw)
			if err != nil {
				t.Fatal(err)
			}
			assertSessionInfoUnicodeParse(t, got, sessionInfoUnicodeExpected(t, test.issues))
			if !bytes.Equal(raw, before) {
				t.Fatal("source bytes changed")
			}
		})
	}
}

func TestSessionInfoUnicodeTestingAndSpecialPracticeCannotBypassValidation(t *testing.T) {
	for _, test := range []struct {
		fixtureName string
		routeKey    int64
		startUTC    string
		endUTC      string
		utcOffset   time.Duration
	}{
		{"2021_preseason_practice_1", 201, "2021-01-11T08:15:00Z", "2021-01-11T11:45:00Z", time.Hour},
		{"2025_preseason_day_1", 207, "2025-01-11T08:45:00Z", "2025-01-11T12:15:00Z", 30 * time.Minute},
		{"2020_special_practice", 301, "2020-08-17T10:20:00Z", "2020-08-17T11:40:00Z", -time.Hour},
	} {
		fixture := sessionInfoUnicodeFixture(t, test.fixtureName)
		for _, fields := range [][]string{
			{"Meeting", "Name", `"\ud800 Grand Prix"`},
			{"Type", `"Practice\ud800"`},
			{"Name", `"Practice\ud800"`},
		} {
			t.Run(test.fixtureName+"/"+strings.Join(fields[:len(fields)-1], "."), func(t *testing.T) {
				got, err := parseSessionInfo(mutateSessionInfoUnicode(t, fixture, fields...))
				if err != nil {
					t.Fatal(err)
				}
				want := sessionInfoParseResult{
					routeKey:       test.routeKey,
					routeAvailable: true,
					schedule: sessionInfoSchedule{
						startUTC:  mustSessionInfoTime(t, test.startUTC),
						endUTC:    mustSessionInfoTime(t, test.endUTC),
						utcOffset: test.utcOffset,
					},
					scheduleAvailable: true,
					issues:            sessionInfoIssueUnicode | sessionInfoIssueIdentity,
				}
				assertSessionInfoUnicodeParse(t, got, want)
			})
		}
	}
}

func TestSessionInfoUnicodeRawKeysAndOccurrenceUnion(t *testing.T) {
	// Raw edits to the synthetic descriptor preserve duplicate/key token spellings
	// that maps would lose.
	base := sessionInfoBatchDescriptorA
	add := func(fields string) string { return base[:len(base)-1] + "," + fields + "}" }
	replace := func(old, next string) string {
		t.Helper()
		if !strings.Contains(base, old) {
			t.Fatalf("missing mutation target %s", old)
		}
		return strings.Replace(base, old, next, 1)
	}
	tests := []struct {
		name, raw string
		issues    sessionInfoIssueSet
	}{
		{"escaped root", replace(`"Type"`, `"\u0054ype"`), 0},
		{"escaped meeting", replace(`"Meeting"`, `"\u004deeting"`), 0},
		{"escaped nested", replace(`"Key":21`, `"\u004bey":21`), 0},
		{"duplicate type", add(`"\u0054ype":"Practice"`), sessionInfoIssueIdentity},
		{"duplicate route", add(`"\u004bey":101`), sessionInfoIssueRoute},
		{"duplicate end", add(`"\u0045ndDate":"2021-05-04T11:45:00"`), sessionInfoIssueSchedule},
		{"duplicate meeting name", replace(`"Name":"Example Grand Prix"`, `"Name":"Example Grand Prix","\u004eame":"Example Grand Prix"`), sessionInfoIssueIdentity},
		{"duplicate bad later scalar", add(`"\u0054ype":"\ud800"`), sessionInfoIssueIdentity | sessionInfoIssueUnicode},
		{"duplicate bad earlier scalar", replace(`"Type":"Practice"`, `"Type":"\ud800","\u0054ype":"Practice"`), sessionInfoIssueIdentity | sessionInfoIssueUnicode},
		{"duplicate meeting still reports", add(`"Meeting":{"Name":"\ud800"}`), sessionInfoIssueIdentity | sessionInfoIssueUnicode},
		{"duplicate earlier meeting still reports", `{"Meeting":{"Name":"\ud800"},` + base[1:], sessionInfoIssueIdentity | sessionInfoIssueUnicode},
		{"unknown scalar keys", add(`"\ud800":1,"\udfff":2,"�":3,"\ufffd":4`), sessionInfoIssueUnicode},
		{"nested unknown scalar key", replace(`"Key":21`, `"\ud800":{"Name":"\udfff"},"Key":21`), sessionInfoIssueUnicode},
		{"required root key absent", replace(`"Type"`, `"\ud800Type"`), sessionInfoIssueUnicode | sessionInfoIssueIdentity},
		{"required nested key absent", replace(`"Name":"Example Grand Prix"`, `"\ud800Name":"Example Grand Prix"`), sessionInfoIssueUnicode | sessionInfoIssueIdentity},
		{"bad unknown key plus bad recognized value", strings.Replace(add(`"\ud800":1`), `"GmtOffset":"02:00:00"`, `"GmtOffset":"\udfff"`, 1), sessionInfoIssueUnicode | sessionInfoIssueSchedule},
		{"unknown duplicate values opaque", add(`"Future":"\ud800","Future":{"\udfff":"\ud800"}`), 0},
		{"delete metadata remains ignored", add(`"_deleted":["\ud800"],"_kf":true`), 0},
		{"keyframe escaped duplicate", add(`"_kf":true,"\u005fkf":true`), sessionInfoIssueKeyframe},
		{"all applicable object issues", `{"\ud800":0,"Key":0,"Meeting":{"Key":21,"Name":"\ud800 Grand Prix"},"_kf":false}`, sessionInfoIssueUnicode | sessionInfoIssueIdentity | sessionInfoIssueRoute | sessionInfoIssueSchedule | sessionInfoIssueKeyframe},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := parseSessionInfo(json.RawMessage(test.raw))
			if err != nil {
				t.Fatal(err)
			}
			assertSessionInfoUnicodeParse(t, got, sessionInfoUnicodeExpected(t, test.issues))
		})
	}
}

func TestSessionInfoUnicodeLosslessStringAndWholePayloadDepth(t *testing.T) {
	for _, test := range []struct {
		raw, want string
		valid     bool
	}{
		{`"\ud800"`, "", false}, {`"\udfff"`, "", false},
		{`"�"`, "�", true}, {`"\ufffd"`, "�", true},
		{`"\uD83D\uDE80"`, "🚀", true}, {`"Exémple"`, "Exémple", true},
		{`"\\uD800"`, `\uD800`, true}, {`null`, "", false},
	} {
		got, valid, issues := parseJSONString(json.RawMessage(test.raw))
		var wantIssues sessionInfoIssueSet
		if !test.valid && test.raw != "null" {
			wantIssues = sessionInfoIssueUnicode
		}
		if got != test.want || valid != test.valid || issues != wantIssues {
			t.Fatalf("lossless string result = %q/%t, want %q/%t", got, valid, test.want, test.valid)
		}
	}
	for _, nested := range []bool{false, true} {
		for _, excess := range []int{0, 1} {
			t.Run(fmt.Sprintf("nested=%t/excess=%d", nested, excess), func(t *testing.T) {
				depth := 9999 + excess
				if nested {
					depth--
				}
				value := strings.Repeat("[", depth) + `"\ud800"` + strings.Repeat("]", depth)
				base := sessionInfoBatchDescriptorA
				raw := base[:len(base)-1] + `,"Future":` + value + `}`
				if nested {
					raw = strings.Replace(base, `"Key":21`, `"Future":`+value+`,"Key":21`, 1)
				}
				before := []byte(raw)
				got, err := parseSessionInfo(before)
				if excess == 1 {
					if !errors.Is(err, errInvalidNormalizedSessionInfo) || got != (sessionInfoParseResult{}) {
						t.Fatalf("over-depth result must be zero with invariant error")
					}
				} else {
					if err != nil {
						t.Fatal(err)
					}
					assertSessionInfoUnicodeParse(t, got, sessionInfoUnicodeExpected(t, 0))
				}
				if string(before) != raw {
					t.Fatal("depth probe mutated input")
				}
			})
		}
	}
}

func TestSessionInfoUnicodeResultShapesStayBounded(t *testing.T) {
	// A new result/state field requires an explicit oracle decision. Do not let a
	// new queue, diagnostic history, or output field silently evade these tests.
	for _, test := range []struct {
		value  any
		fields string
	}{
		{sessionInfoParseResult{}, "identity identityAvailable routeKey routeAvailable schedule scheduleAvailable issues"},
		{sessionInfoState{}, "Identity IdentityAvailable Synchronized routeKey routeAvailable schedule scheduleAvailable Generation routeEpoch retired"},
		{SessionInfoIdentity{}, "Season meetingKey sessionType sessionName"},
		{sessionInfoSchedule{}, "startUTC endUTC utcOffset"},
		{sessionInfoRetiredTuples{}, "tuples start count"},
		{sessionInfoLogicalTuple{}, "season meetingKey sessionName"},
		{sessionInfoReduction{}, "state disposition routeTransition issues"},
		{State{}, "SessionInfo drivers series Status track laps clock weather radio timing roots exportedLaps Origin spanIDs idCollision display"},
		{Reduction{}, "RetiredDiagnostics State Effects SessionInfoDisposition sessionInfoAuthoritative sessionInfoRouteTransition sessionInfoIssues sessionScopedUpdatesAllowed"},
	} {
		typeOf := reflect.TypeOf(test.value)
		var names []string
		for i := 0; i < typeOf.NumField(); i++ {
			names = append(names, typeOf.Field(i).Name)
		}
		if strings.Join(names, " ") != test.fields {
			t.Fatalf("review full oracle for %s: %v", typeOf, names)
		}
	}
}

func TestReduceSessionInfoInstallsInitialDescriptor(t *testing.T) {
	identity := reducerTestIdentity(2025, 31, canonicalSessionTypeRace, canonicalSessionNameRace)
	schedule := reducerTestSchedule(1)
	descriptor := reducerTestDescriptor(identity, 401, schedule)

	got := reduceSessionInfo(sessionInfoState{}, descriptor)
	want := sessionInfoReduction{
		state: sessionInfoState{
			Identity:          identity,
			IdentityAvailable: true,
			Synchronized:      true,
			routeKey:          401,
			routeAvailable:    true,
			schedule:          schedule,
			scheduleAvailable: true,
			Generation:        1,
		},
		disposition: SessionInfoDispositionInstalled,
	}
	assertSessionInfoReduction(t, got, want)
}

func TestReduceSessionInfoInstallsWithoutOptionalBundles(t *testing.T) {
	identity := reducerTestIdentity(2025, 31, canonicalSessionTypeRace, canonicalSessionNameRace)
	descriptor := reducerTestDescriptor(identity, 401, reducerTestSchedule(1))
	descriptor.routeKey = 99
	descriptor.routeAvailable = false
	descriptor.schedule = reducerTestSchedule(2)
	descriptor.scheduleAvailable = false
	descriptor.issues = sessionInfoIssueRoute | sessionInfoIssueSchedule

	got := reduceSessionInfo(sessionInfoState{}, descriptor)
	want := sessionInfoReduction{
		state: sessionInfoState{
			Identity:          identity,
			IdentityAvailable: true,
			Synchronized:      true,
			Generation:        1,
		},
		disposition: SessionInfoDispositionInstalled,
		issues:      sessionInfoIssueRoute | sessionInfoIssueSchedule,
	}
	assertSessionInfoReduction(t, got, want)
}

func TestReduceSessionInfoUnresolvedIdentityRetainsRecoveryState(t *testing.T) {
	identityA := reducerTestIdentity(2025, 100, canonicalSessionTypeRace, canonicalSessionNameRace)
	identityB := reducerTestIdentity(2025, 101, canonicalSessionTypeRace, canonicalSessionNameRace)
	state := reduceSessionInfo(
		sessionInfoState{},
		reducerTestDescriptor(identityA, 10, reducerTestSchedule(1)),
	).state
	state = reduceSessionInfo(
		state,
		reducerTestDescriptor(identityB, 20, reducerTestSchedule(2)),
	).state
	state = reduceSessionInfo(
		state,
		reducerTestDescriptor(identityB, 21, reducerTestSchedule(3)),
	).state

	for _, issues := range []sessionInfoIssueSet{
		sessionInfoIssueShape,
		sessionInfoIssueIdentity | sessionInfoIssueRoute | sessionInfoIssueSchedule,
		sessionInfoIssueClassification,
	} {
		t.Run(reducerTestIssueName(issues), func(t *testing.T) {
			descriptor := sessionInfoParseResult{
				routeKey:          99,
				routeAvailable:    true,
				schedule:          reducerTestSchedule(4),
				scheduleAvailable: true,
				issues:            issues,
			}
			got := reduceSessionInfo(state, descriptor)
			wantState := state
			wantState.Synchronized = false
			assertSessionInfoReduction(t, got, sessionInfoReduction{
				state:       wantState,
				disposition: sessionInfoDispositionUnresolved,
				issues:      issues,
			})
			if !state.Synchronized {
				t.Fatal("reduceSessionInfo mutated its input state")
			}

			fresh := reduceSessionInfo(sessionInfoState{}, descriptor)
			assertSessionInfoReduction(t, fresh, sessionInfoReduction{
				disposition: sessionInfoDispositionUnresolved,
				issues:      issues,
			})
		})
	}
}

func TestReduceSessionInfoReplacesCompleteOptionalBundles(t *testing.T) {
	identity := reducerTestIdentity(2021, 21, canonicalSessionTypePractice, canonicalSessionNamePractice1)
	descriptor := reducerTestDescriptor(identity, 101, reducerTestSchedule(1))
	state := reduceSessionInfo(sessionInfoState{}, descriptor).state

	refresh := reducerTestDescriptor(identity, 101, reducerTestSchedule(2))
	got := reduceSessionInfo(state, refresh)
	wantState := state
	wantState.schedule = refresh.schedule
	assertSessionInfoReduction(t, got, sessionInfoReduction{
		state:       wantState,
		disposition: SessionInfoDispositionRefreshed,
	})
	state = got.state

	clear := reducerTestDescriptor(identity, 9999, reducerTestSchedule(3))
	clear.routeAvailable = false
	clear.scheduleAvailable = false
	got = reduceSessionInfo(state, clear)
	wantState = state
	wantState.routeKey = 0
	wantState.routeAvailable = false
	wantState.schedule = sessionInfoSchedule{}
	wantState.scheduleAvailable = false
	wantState.routeEpoch = 1
	assertSessionInfoReduction(t, got, sessionInfoReduction{
		state:           wantState,
		disposition:     SessionInfoDispositionRefreshed,
		routeTransition: true,
	})
	state = got.state

	repeatedClear := clear
	repeatedClear.routeKey = 102
	repeatedClear.schedule = reducerTestSchedule(4)
	got = reduceSessionInfo(state, repeatedClear)
	assertSessionInfoReduction(t, got, sessionInfoReduction{
		state:       state,
		disposition: SessionInfoDispositionRefreshed,
	})
	state = got.state

	restore := reducerTestDescriptor(identity, 102, reducerTestSchedule(1))
	got = reduceSessionInfo(state, restore)
	wantState = state
	wantState.routeKey = 102
	wantState.routeAvailable = true
	wantState.schedule = restore.schedule
	wantState.scheduleAvailable = true
	wantState.routeEpoch = 2
	assertSessionInfoReduction(t, got, sessionInfoReduction{
		state:           wantState,
		disposition:     SessionInfoDispositionRefreshed,
		routeTransition: true,
	})
	state = got.state

	repeat := restore
	repeat.schedule = reducerTestSchedule(2)
	repeat.issues = sessionInfoIssueKeyframe
	got = reduceSessionInfo(state, repeat)
	wantState = state
	wantState.schedule = repeat.schedule
	assertSessionInfoReduction(t, got, sessionInfoReduction{
		state:       wantState,
		disposition: SessionInfoDispositionRefreshed,
		issues:      sessionInfoIssueKeyframe,
	})
	state = got.state

	revert := reducerTestDescriptor(identity, 101, reducerTestSchedule(3))
	got = reduceSessionInfo(state, revert)
	wantState = state
	wantState.routeKey = 101
	wantState.schedule = revert.schedule
	wantState.routeEpoch = 3
	assertSessionInfoReduction(t, got, sessionInfoReduction{
		state:           wantState,
		disposition:     SessionInfoDispositionRefreshed,
		routeTransition: true,
	})
}

func TestReduceSessionInfoScheduleChangesDoNotAdvanceRouteEpoch(t *testing.T) {
	identity := reducerTestIdentity(2025, 100, canonicalSessionTypeRace, canonicalSessionNameRace)
	descriptor := reducerTestDescriptor(identity, 10, reducerTestSchedule(1))
	state := reduceSessionInfo(sessionInfoState{}, descriptor).state

	cleared := descriptor
	cleared.schedule = reducerTestSchedule(3)
	cleared.scheduleAvailable = false
	got := reduceSessionInfo(state, cleared)
	wantState := state
	wantState.schedule = sessionInfoSchedule{}
	wantState.scheduleAvailable = false
	assertSessionInfoReduction(t, got, sessionInfoReduction{
		state:       wantState,
		disposition: SessionInfoDispositionRefreshed,
	})

	restored := descriptor
	restored.schedule = reducerTestSchedule(2)
	got = reduceSessionInfo(got.state, restored)
	wantState.schedule = restored.schedule
	wantState.scheduleAvailable = true
	assertSessionInfoReduction(t, got, sessionInfoReduction{
		state:       wantState,
		disposition: SessionInfoDispositionRefreshed,
	})
}

func TestReduceSessionInfoRestoresSynchronization(t *testing.T) {
	identity := reducerTestIdentity(2021, 21, canonicalSessionTypePractice, canonicalSessionNamePractice1)
	descriptor := reducerTestDescriptor(identity, 101, reducerTestSchedule(1))
	state := reduceSessionInfo(sessionInfoState{}, descriptor).state

	state = reduceSessionInfo(state, sessionInfoParseResult{issues: sessionInfoIssueIdentity}).state
	if state.Synchronized {
		t.Fatal("unresolved identity remained synchronized")
	}

	got := reduceSessionInfo(state, descriptor)
	wantState := state
	wantState.Synchronized = true
	assertSessionInfoReduction(t, got, sessionInfoReduction{
		state:       wantState,
		disposition: SessionInfoDispositionRefreshed,
	})
	state = got.state

	state = reduceSessionInfo(state, sessionInfoParseResult{issues: sessionInfoIssueIdentity}).state
	corrected := reducerTestDescriptor(identity, 102, reducerTestSchedule(2))
	got = reduceSessionInfo(state, corrected)
	wantState = state
	wantState.Synchronized = true
	wantState.routeKey = 102
	wantState.schedule = corrected.schedule
	wantState.routeEpoch = 1
	assertSessionInfoReduction(t, got, sessionInfoReduction{
		state:           wantState,
		disposition:     SessionInfoDispositionRefreshed,
		routeTransition: true,
	})
}

func TestReduceSessionInfoLogicalTupleSelectsGeneration(t *testing.T) {
	identity := reducerTestIdentity(2025, 100, canonicalSessionTypeRace, canonicalSessionNameRace)
	tests := []struct {
		name     string
		incoming SessionInfoIdentity
		routeKey int64
		route    bool
	}{
		{
			name:     "season",
			incoming: reducerTestIdentity(2026, 100, canonicalSessionTypeRace, canonicalSessionNameRace),
			routeKey: 11,
			route:    true,
		},
		{
			name:     "meeting key with reused route",
			incoming: reducerTestIdentity(2025, 101, canonicalSessionTypeRace, canonicalSessionNameRace),
			routeKey: 10,
			route:    true,
		},
		{
			name:     "canonical session name without route",
			incoming: reducerTestIdentity(2025, 100, canonicalSessionTypePractice, canonicalSessionNamePractice1),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			state := reduceSessionInfo(
				sessionInfoState{},
				reducerTestDescriptor(identity, 10, reducerTestSchedule(1)),
			).state
			corrected := reducerTestDescriptor(identity, 12, reducerTestSchedule(2))
			state = reduceSessionInfo(state, corrected).state
			if state.routeEpoch != 1 {
				t.Fatalf("route epoch before replacement = %d, want 1", state.routeEpoch)
			}

			incoming := reducerTestDescriptor(test.incoming, test.routeKey, reducerTestSchedule(3))
			incoming.routeAvailable = test.route
			got := reduceSessionInfo(state, incoming)
			wantState := sessionInfoState{
				Identity:          test.incoming,
				IdentityAvailable: true,
				Synchronized:      true,
				routeKey:          test.routeKey,
				routeAvailable:    test.route,
				schedule:          incoming.schedule,
				scheduleAvailable: true,
				Generation:        2,
			}
			wantState.retired.tuples[0] = identity.logicalTuple()
			wantState.retired.count = 1
			assertSessionInfoReduction(t, got, sessionInfoReduction{
				state:       wantState,
				disposition: SessionInfoDispositionReplaced,
			})
		})
	}
}

func TestReduceSessionInfoRejectsRetiredTupleAsStale(t *testing.T) {
	identityA := reducerTestIdentity(2025, 100, canonicalSessionTypeRace, canonicalSessionNameRace)
	identityB := reducerTestIdentity(2025, 101, canonicalSessionTypeRace, canonicalSessionNameRace)
	descriptorA := reducerTestDescriptor(identityA, 10, reducerTestSchedule(1))
	descriptorB := reducerTestDescriptor(identityB, 20, reducerTestSchedule(2))
	state := reduceSessionInfo(sessionInfoState{}, descriptorA).state
	state = reduceSessionInfo(state, descriptorB).state

	staleDescriptor := reducerTestDescriptor(identityA, 99, reducerTestSchedule(4))
	got := reduceSessionInfo(state, staleDescriptor)
	wantState := state
	wantState.Synchronized = false
	assertSessionInfoReduction(t, got, sessionInfoReduction{
		state:       wantState,
		disposition: sessionInfoDispositionStale,
	})

	restored := reduceSessionInfo(got.state, descriptorB)
	wantState.Synchronized = true
	assertSessionInfoReduction(t, restored, sessionInfoReduction{
		state:       wantState,
		disposition: SessionInfoDispositionRefreshed,
	})
}

func TestReduceSessionInfoGenerationAdvancesOnlyForUnseenTuples(t *testing.T) {
	identityA := reducerTestIdentity(2025, 100, canonicalSessionTypeRace, canonicalSessionNameRace)
	identityB := reducerTestIdentity(2025, 101, canonicalSessionTypeRace, canonicalSessionNameRace)
	identityC := reducerTestIdentity(2025, 102, canonicalSessionTypeRace, canonicalSessionNameRace)
	descriptorA := reducerTestDescriptor(identityA, 10, reducerTestSchedule(1))
	state := reduceSessionInfo(sessionInfoState{}, descriptorA).state

	state = reduceSessionInfo(state, descriptorA).state
	if state.Generation != 1 {
		t.Fatalf("generation after repetition = %d, want 1", state.Generation)
	}
	state = reduceSessionInfo(state, reducerTestDescriptor(identityA, 11, reducerTestSchedule(2))).state
	if state.Generation != 1 {
		t.Fatalf("generation after route correction = %d, want 1", state.Generation)
	}
	state = reduceSessionInfo(state, sessionInfoParseResult{issues: sessionInfoIssueIdentity}).state
	if state.Generation != 1 {
		t.Fatalf("generation after unresolved identity = %d, want 1", state.Generation)
	}
	state = reduceSessionInfo(state, reducerTestDescriptor(identityB, 10, reducerTestSchedule(3))).state
	if state.Generation != 2 {
		t.Fatalf("generation after replacement = %d, want 2", state.Generation)
	}
	state = reduceSessionInfo(state, descriptorA).state
	if state.Generation != 2 {
		t.Fatalf("generation after stale replay = %d, want 2", state.Generation)
	}
	state = reduceSessionInfo(state, reducerTestDescriptor(identityC, 0, reducerTestSchedule(4))).state
	if state.Generation != 3 {
		t.Fatalf("generation after second replacement = %d, want 3", state.Generation)
	}
}

func TestReduceSessionInfoTokenBoundaries(t *testing.T) {
	identityA := reducerTestIdentity(2025, 100, canonicalSessionTypeRace, canonicalSessionNameRace)
	identityB := reducerTestIdentity(2025, 101, canonicalSessionTypeRace, canonicalSessionNameRace)
	identityC := reducerTestIdentity(2025, 102, canonicalSessionTypeRace, canonicalSessionNameRace)
	descriptorA := reducerTestDescriptor(identityA, 10, reducerTestSchedule(1))
	descriptorB := reducerTestDescriptor(identityB, 20, reducerTestSchedule(2))
	descriptorC := reducerTestDescriptor(identityC, 30, reducerTestSchedule(3))

	t.Run("generation", func(t *testing.T) {
		state := reduceSessionInfo(sessionInfoState{}, descriptorA).state
		state.Generation = ^SessionInfoGeneration(0) - 1
		state.routeEpoch = 7
		before := state

		advanced := reduceSessionInfo(state, descriptorB)
		wantAdvanced := sessionInfoState{
			Identity:          identityB,
			IdentityAvailable: true,
			Synchronized:      true,
			routeKey:          20,
			routeAvailable:    true,
			schedule:          reducerTestSchedule(2),
			scheduleAvailable: true,
			Generation:        ^SessionInfoGeneration(0),
		}
		wantAdvanced.retired.tuples[0] = identityA.logicalTuple()
		wantAdvanced.retired.count = 1
		assertSessionInfoReduction(t, advanced, sessionInfoReduction{
			state:       wantAdvanced,
			disposition: SessionInfoDispositionReplaced,
		})
		if state != before {
			t.Fatal("final legal generation advance mutated input state")
		}

		got := reduceSessionInfo(advanced.state, descriptorC)
		wantExhausted := wantAdvanced
		wantExhausted.Synchronized = false
		assertSessionInfoReduction(t, got, sessionInfoReduction{
			state:       wantExhausted,
			disposition: sessionInfoDispositionTokenExhausted,
		})

		recovered := reduceSessionInfo(got.state, descriptorB)
		assertSessionInfoReduction(t, recovered, sessionInfoReduction{
			state:       wantAdvanced,
			disposition: SessionInfoDispositionRefreshed,
		})
	})

	t.Run("routing epoch", func(t *testing.T) {
		state := reduceSessionInfo(sessionInfoState{}, descriptorA).state
		state.routeEpoch = ^sessionInfoRouteEpoch(0) - 1
		before := state

		corrected := reducerTestDescriptor(identityA, 20, reducerTestSchedule(2))
		advanced := reduceSessionInfo(state, corrected)
		wantAdvanced := sessionInfoState{
			Identity:          identityA,
			IdentityAvailable: true,
			Synchronized:      true,
			routeKey:          20,
			routeAvailable:    true,
			schedule:          reducerTestSchedule(2),
			scheduleAvailable: true,
			Generation:        1,
			routeEpoch:        ^sessionInfoRouteEpoch(0),
		}
		assertSessionInfoReduction(t, advanced, sessionInfoReduction{
			state:           wantAdvanced,
			disposition:     SessionInfoDispositionRefreshed,
			routeTransition: true,
		})
		if state != before {
			t.Fatal("final legal routing-epoch advance mutated input state")
		}

		got := reduceSessionInfo(advanced.state, reducerTestDescriptor(identityA, 30, reducerTestSchedule(3)))
		wantExhausted := wantAdvanced
		wantExhausted.Synchronized = false
		assertSessionInfoReduction(t, got, sessionInfoReduction{
			state:       wantExhausted,
			disposition: sessionInfoDispositionTokenExhausted,
		})

		recovered := reduceSessionInfo(got.state, corrected)
		assertSessionInfoReduction(t, recovered, sessionInfoReduction{
			state:       wantAdvanced,
			disposition: SessionInfoDispositionRefreshed,
		})

		replaced := reduceSessionInfo(got.state, descriptorB)
		wantReplacement := sessionInfoState{
			Identity:          identityB,
			IdentityAvailable: true,
			Synchronized:      true,
			routeKey:          20,
			routeAvailable:    true,
			schedule:          reducerTestSchedule(2),
			scheduleAvailable: true,
			Generation:        2,
		}
		wantReplacement.retired.tuples[0] = identityA.logicalTuple()
		wantReplacement.retired.count = 1
		assertSessionInfoReduction(t, replaced, sessionInfoReduction{
			state:       wantReplacement,
			disposition: SessionInfoDispositionReplaced,
		})
	})
}

func TestReduceSessionInfoRetirementHorizon(t *testing.T) {
	const (
		retirementHorizon = 256
		finalGeneration   = 2*retirementHorizon + 17
	)
	assertStale := func(state sessionInfoState, index int) {
		t.Helper()
		before := state
		got := reduceSessionInfo(state, reducerTestIndexedDescriptor(index))
		wantState := state
		wantState.Synchronized = false
		assertSessionInfoReduction(t, got, sessionInfoReduction{
			state:       wantState,
			disposition: sessionInfoDispositionStale,
		})
		if state != before {
			t.Fatalf("retained tuple %d replay mutated input state", index)
		}
	}

	var state sessionInfoState
	for generation := 1; generation <= finalGeneration; generation++ {
		index := generation - 1
		before := state
		got := reduceSessionInfo(state, reducerTestIndexedDescriptor(index))
		disposition := SessionInfoDispositionReplaced
		if generation == 1 {
			disposition = SessionInfoDispositionInstalled
		}
		firstRetired := index - retirementHorizon
		if firstRetired < 0 {
			firstRetired = 0
		}
		want := sessionInfoReduction{
			state: sessionInfoState{
				Identity:          reducerTestIndexedIdentity(index),
				IdentityAvailable: true,
				Synchronized:      true,
				routeKey:          99,
				routeAvailable:    true,
				schedule:          reducerTestSchedule(1),
				scheduleAvailable: true,
				Generation:        SessionInfoGeneration(generation),
			},
			disposition: disposition,
		}
		assertSessionInfoReductionWithRetiredRange(t, got, want, firstRetired, index-1)
		if state != before {
			t.Fatalf("generation %d mutated input state", generation)
		}
		state = got.state

		switch generation {
		case 257:
			assertStale(state, 0)
		case 258:
			assertStale(state, 256)
		case 513:
			assertStale(state, 511)
		}
	}

	firstRetired := finalGeneration - 1 - retirementHorizon
	for index := firstRetired; index < finalGeneration-1; index++ {
		assertStale(state, index)
	}

	evictedIndex := firstRetired - 1
	before := state
	replayed := reduceSessionInfo(state, reducerTestIndexedDescriptor(evictedIndex))
	wantReplay := sessionInfoReduction{
		state: sessionInfoState{
			Identity:          reducerTestIndexedIdentity(evictedIndex),
			IdentityAvailable: true,
			Synchronized:      true,
			routeKey:          99,
			routeAvailable:    true,
			schedule:          reducerTestSchedule(1),
			scheduleAvailable: true,
			Generation:        finalGeneration + 1,
		},
		disposition: SessionInfoDispositionReplaced,
	}
	assertSessionInfoReductionWithRetiredRange(
		t,
		replayed,
		wantReplay,
		firstRetired+1,
		finalGeneration-1,
	)
	if state != before {
		t.Fatal("evicted tuple replay mutated input state")
	}

	resetIndex := finalGeneration - 2
	fresh := reduceSessionInfo(sessionInfoState{}, reducerTestIndexedDescriptor(resetIndex))
	wantFresh := sessionInfoReduction{
		state: sessionInfoState{
			Identity:          reducerTestIndexedIdentity(resetIndex),
			IdentityAvailable: true,
			Synchronized:      true,
			routeKey:          99,
			routeAvailable:    true,
			schedule:          reducerTestSchedule(1),
			scheduleAvailable: true,
			Generation:        1,
		},
		disposition: SessionInfoDispositionInstalled,
	}
	assertSessionInfoReductionWithRetiredRange(t, fresh, wantFresh, 0, -1)
}

func reducerTestIdentity(
	season int64,
	meetingKey int64,
	sessionType canonicalSessionType,
	sessionName canonicalSessionName,
) SessionInfoIdentity {
	return SessionInfoIdentity{
		Season:      season,
		meetingKey:  meetingKey,
		sessionType: sessionType,
		sessionName: sessionName,
	}
}

func reducerTestSchedule(day int) sessionInfoSchedule {
	start := time.Date(2025, time.January, day, 12, 0, 0, 0, time.UTC)
	return sessionInfoSchedule{
		startUTC:  start,
		endUTC:    start.Add(time.Hour),
		utcOffset: time.Duration(day) * time.Hour,
	}
}

func reducerTestDescriptor(
	identity SessionInfoIdentity,
	routeKey int64,
	schedule sessionInfoSchedule,
) sessionInfoParseResult {
	return sessionInfoParseResult{
		identity:          identity,
		identityAvailable: true,
		routeKey:          routeKey,
		routeAvailable:    routeKey > 0,
		schedule:          schedule,
		scheduleAvailable: true,
	}
}

func reducerTestIndexedIdentity(index int) SessionInfoIdentity {
	return reducerTestIdentity(2025, int64(index+1), canonicalSessionTypeRace, canonicalSessionNameRace)
}

func reducerTestIndexedDescriptor(index int) sessionInfoParseResult {
	return reducerTestDescriptor(reducerTestIndexedIdentity(index), 99, reducerTestSchedule(1))
}

func reducerTestIssueName(issues sessionInfoIssueSet) string {
	switch issues {
	case sessionInfoIssueShape:
		return "shape"
	case sessionInfoIssueIdentity | sessionInfoIssueRoute | sessionInfoIssueSchedule:
		return "missing bundles"
	case sessionInfoIssueClassification:
		return "classification"
	default:
		return "unknown"
	}
}

func assertSessionInfoReduction(t *testing.T, got, want sessionInfoReduction) {
	t.Helper()
	gotRetired := activeRetiredTuples(got.state.retired)
	wantRetired := activeRetiredTuples(want.state.retired)
	got.state.retired = sessionInfoRetiredTuples{}
	want.state.retired = sessionInfoRetiredTuples{}
	if got != want {
		t.Fatalf("reduction = %#v, want %#v", got, want)
	}
	if !slices.Equal(gotRetired, wantRetired) {
		t.Fatalf("retired tuples = %#v, want %#v", gotRetired, wantRetired)
	}
}

func assertSessionInfoReductionWithRetiredRange(
	t *testing.T,
	got, want sessionInfoReduction,
	firstRetired, lastRetired int,
) {
	t.Helper()
	retired := got.state.retired
	got.state.retired = sessionInfoRetiredTuples{}
	if got != want {
		t.Fatalf("reduction = %#v, want %#v", got, want)
	}
	assertRetiredTupleRange(t, retired, firstRetired, lastRetired)
}

func activeRetiredTuples(retired sessionInfoRetiredTuples) []sessionInfoLogicalTuple {
	tuples := make([]sessionInfoLogicalTuple, retired.count)
	for offset := range tuples {
		index := (int(retired.start) + offset) % len(retired.tuples)
		tuples[offset] = retired.tuples[index]
	}
	return tuples
}

func assertRetiredTupleRange(t *testing.T, retired sessionInfoRetiredTuples, first, last int) {
	t.Helper()
	tuples := activeRetiredTuples(retired)
	if len(tuples) != last-first+1 {
		t.Fatalf("retired tuple count = %d, want %d", len(tuples), last-first+1)
	}
	for offset, tuple := range tuples {
		want := reducerTestIndexedIdentity(first + offset).logicalTuple()
		if tuple != want {
			t.Fatalf("retired tuple %d = %#v, want %#v", offset, tuple, want)
		}
	}
}

const (
	sessionInfoBatchDescriptorA = `{"Meeting":{"Key":21,"Name":"Example Grand Prix"},"Key":101,"Type":"Practice","Name":"Practice 1","StartDate":"2021-05-04T10:15:00","EndDate":"2021-05-04T11:45:00","GmtOffset":"02:00:00"}`
	sessionInfoBatchDescriptorB = `{"Meeting":{"Key":1200,"Name":"Example Grand Prix"},"Key":7000,"Type":"Race","Name":"Race","StartDate":"2022-01-01T12:00:00","EndDate":"2022-01-01T14:00:00","GmtOffset":"00:00:00"}`
)

func TestReduceSessionInfoBatchAppliesFeedDescriptor(t *testing.T) {
	batch := normalizeSessionInfoTestBatch(t, WireBatch{
		Source: Feed,
		Updates: []WireUpdate{{
			Topic:     "SessionInfo",
			Payload:   json.RawMessage(sessionInfoBatchDescriptorA),
			Timestamp: "2021-05-04T08:15:00Z",
			Source:    Feed,
		}},
	})

	got, authoritative, err := reduceSessionInfoBatch(sessionInfoState{}, batch)
	if err != nil {
		t.Fatalf("reduceSessionInfoBatch() error = %v", err)
	}
	if !authoritative {
		t.Fatal("SessionInfo feed was not authoritative")
	}
	assertSessionInfoReduction(t, got, expectedSessionInfoBatchReductionA(t))
}

func TestReduceSessionInfoBatchAppliesCompressedSemanticTopic(t *testing.T) {
	batch := normalizeSessionInfoTestBatch(t, WireBatch{
		Source: Feed,
		Updates: []WireUpdate{{
			Topic:     "SessionInfo.z",
			Payload:   compressedJSONPayload(t, []byte(sessionInfoBatchDescriptorA)),
			Timestamp: "2021-05-04T08:15:00Z",
			Source:    Feed,
		}},
	})

	got, authoritative, err := reduceSessionInfoBatch(sessionInfoState{}, batch)
	if err != nil || !authoritative {
		t.Fatalf("reduceSessionInfoBatch() = authoritative %t, error %v", authoritative, err)
	}
	assertSessionInfoReduction(t, got, expectedSessionInfoBatchReductionA(t))
}

func TestReduceSessionInfoBatchIgnoresNonAuthoritativeBatches(t *testing.T) {
	state := sessionInfoBatchTestState()
	tests := []struct {
		name  string
		batch Batch
	}{
		{
			name: "other feed topic",
			batch: normalizeSessionInfoTestBatch(t, WireBatch{
				Source: Feed,
				Updates: []WireUpdate{{
					Topic:     "TimingData",
					Payload:   json.RawMessage(`{}`),
					Timestamp: "2025-01-01T00:00:00Z",
					Source:    Feed,
				}},
			}),
		},
		{
			name: "snapshot did not request SessionInfo",
			batch: normalizeSessionInfoTestBatch(t, WireBatch{
				Source:          Snapshot,
				RequestedTopics: []string{"Heartbeat", "TimingData"},
				PresentTopics:   []string{"Heartbeat"},
				Updates: []WireUpdate{{
					Topic:   "Heartbeat",
					Payload: json.RawMessage(`"2025-01-01T00:00:00Z"`),
					Source:  Snapshot,
				}},
			}),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, authoritative, err := reduceSessionInfoBatch(state, test.batch)
			if err != nil {
				t.Fatalf("reduceSessionInfoBatch() error = %v", err)
			}
			if authoritative || got != (sessionInfoReduction{}) {
				t.Fatalf("reduceSessionInfoBatch() = %#v, authoritative %t, want no-op", got, authoritative)
			}
		})
	}
}

func TestReduceSessionInfoBatchAppliesRequestedSnapshotOmission(t *testing.T) {
	state := sessionInfoBatchTestState()
	tests := []struct {
		name  string
		batch WireBatch
	}{
		{
			name: "empty completion",
			batch: WireBatch{
				Source:          Snapshot,
				RequestedTopics: []string{"SessionInfo"},
			},
		},
		{
			name: "partial completion",
			batch: WireBatch{
				Source:          Snapshot,
				RequestedTopics: []string{"Heartbeat", "SessionInfo", "TimingData"},
				PresentTopics:   []string{"TimingData"},
				Updates: []WireUpdate{{
					Topic:   "TimingData",
					Payload: json.RawMessage(`{}`),
					Source:  Snapshot,
				}},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, authoritative, err := reduceSessionInfoBatch(state, normalizeSessionInfoTestBatch(t, test.batch))
			if err != nil || !authoritative {
				t.Fatalf("reduceSessionInfoBatch() = authoritative %t, error %v", authoritative, err)
			}
			wantState := state
			wantState.Synchronized = false
			assertSessionInfoReduction(t, got, sessionInfoReduction{
				state:       wantState,
				disposition: sessionInfoDispositionUnresolved,
			})
		})
	}
}

func TestReduceSessionInfoBatchTreatsPresentSemanticFailuresAsAuthoritative(t *testing.T) {
	state := sessionInfoBatchTestState()
	payloads := []struct {
		name    string
		payload json.RawMessage
		issues  sessionInfoIssueSet
	}{
		{name: "null", payload: json.RawMessage(`null`), issues: sessionInfoIssueShape},
		{name: "array", payload: json.RawMessage(`[]`), issues: sessionInfoIssueShape},
		{name: "scalar", payload: json.RawMessage(`42`), issues: sessionInfoIssueShape},
		{name: "empty object", payload: json.RawMessage(`{}`), issues: sessionInfoIssueIdentity | sessionInfoIssueRoute | sessionInfoIssueSchedule},
		{
			name:    "optional bundles without identity",
			payload: json.RawMessage(`{"Key":99,"StartDate":"2025-01-01T12:00:00","EndDate":"2025-01-01T13:00:00","GmtOffset":"00:00:00"}`),
			issues:  sessionInfoIssueIdentity,
		},
	}

	for _, payload := range payloads {
		for _, source := range []Source{Feed, Snapshot} {
			name := payload.name + "/feed"
			batch := WireBatch{
				Source: source,
				Updates: []WireUpdate{{
					Topic:   "SessionInfo",
					Payload: payload.payload,
					Source:  source,
				}},
			}
			if source == Feed {
				batch.Updates[0].Timestamp = "2025-01-01T00:00:00Z"
			} else {
				name = payload.name + "/snapshot"
				batch.RequestedTopics = []string{"SessionInfo"}
				batch.PresentTopics = []string{"SessionInfo"}
			}
			t.Run(name, func(t *testing.T) {
				got, authoritative, err := reduceSessionInfoBatch(state, normalizeSessionInfoTestBatch(t, batch))
				if err != nil || !authoritative {
					t.Fatalf("reduceSessionInfoBatch() = authoritative %t, error %v", authoritative, err)
				}
				wantState := state
				wantState.Synchronized = false
				assertSessionInfoReduction(t, got, sessionInfoReduction{
					state:       wantState,
					disposition: sessionInfoDispositionUnresolved,
					issues:      payload.issues,
				})
			})
		}
	}
}

func TestReduceSessionInfoBatchDoesNotInheritOptionalBundles(t *testing.T) {
	state := sessionInfoBatchTestState()
	payload := json.RawMessage(`{"Meeting":{"Key":21,"Name":"Example Grand Prix"},"Type":"Practice","Name":"Practice 1","StartDate":"2021-05-04T10:15:00"}`)
	batch := normalizeSessionInfoTestBatch(t, WireBatch{
		Source:          Snapshot,
		RequestedTopics: []string{"SessionInfo"},
		PresentTopics:   []string{"SessionInfo"},
		Updates: []WireUpdate{{
			Topic:   "SessionInfo",
			Payload: payload,
			Source:  Snapshot,
		}},
	})

	got, authoritative, err := reduceSessionInfoBatch(state, batch)
	if err != nil || !authoritative {
		t.Fatalf("reduceSessionInfoBatch() = authoritative %t, error %v", authoritative, err)
	}
	wantState := state
	wantState.routeKey = 0
	wantState.routeAvailable = false
	wantState.schedule = sessionInfoSchedule{}
	wantState.scheduleAvailable = false
	wantState.routeEpoch++
	assertSessionInfoReduction(t, got, sessionInfoReduction{
		state:           wantState,
		disposition:     SessionInfoDispositionRefreshed,
		routeTransition: true,
		issues:          sessionInfoIssueRoute | sessionInfoIssueSchedule,
	})
}

func TestReduceSessionInfoBatchSnapshotOrderIsIrrelevant(t *testing.T) {
	batches := []WireBatch{
		{
			Source:          Snapshot,
			RequestedTopics: []string{"SessionInfo", "Heartbeat", "TimingData"},
			PresentTopics:   []string{"SessionInfo", "TimingData", "Heartbeat"},
			Updates: []WireUpdate{
				{Topic: "SessionInfo", Payload: json.RawMessage(sessionInfoBatchDescriptorA), Source: Snapshot},
				{Topic: "TimingData", Payload: json.RawMessage(`{}`), Source: Snapshot},
				{Topic: "Heartbeat", Payload: json.RawMessage(`true`), Source: Snapshot},
			},
		},
		{
			Source:          Snapshot,
			RequestedTopics: []string{"TimingData", "Heartbeat", "SessionInfo"},
			PresentTopics:   []string{"Heartbeat", "SessionInfo", "TimingData"},
			Updates: []WireUpdate{
				{Topic: "Heartbeat", Payload: json.RawMessage(`true`), Source: Snapshot},
				{Topic: "SessionInfo", Payload: json.RawMessage(sessionInfoBatchDescriptorA), Source: Snapshot},
				{Topic: "TimingData", Payload: json.RawMessage(`{}`), Source: Snapshot},
			},
		},
		{
			Source:          Snapshot,
			RequestedTopics: []string{"Heartbeat", "SessionInfo", "TimingData"},
			PresentTopics:   []string{"Heartbeat", "TimingData", "SessionInfo"},
			Updates: []WireUpdate{
				{Topic: "Heartbeat", Payload: json.RawMessage(`true`), Source: Snapshot},
				{Topic: "TimingData", Payload: json.RawMessage(`{}`), Source: Snapshot},
				{Topic: "SessionInfo", Payload: json.RawMessage(sessionInfoBatchDescriptorA), Source: Snapshot},
			},
		},
	}

	for index, batch := range batches {
		got, authoritative, err := reduceSessionInfoBatch(
			sessionInfoState{},
			normalizeSessionInfoTestBatch(t, batch),
		)
		if err != nil || !authoritative {
			t.Fatalf("batch %d reduction = authoritative %t, error %v", index, authoritative, err)
		}
		assertSessionInfoReduction(t, got, expectedSessionInfoBatchReductionA(t))
	}
}

func TestReduceSessionInfoBatchKeepsFeedWireOrder(t *testing.T) {
	feedA := normalizeSessionInfoTestFeed(t, sessionInfoBatchDescriptorA, "2022-01-01T00:00:02Z")
	feedB := normalizeSessionInfoTestFeed(t, sessionInfoBatchDescriptorB, "2022-01-01T00:00:01Z")

	wantA := expectedSessionInfoBatchReductionA(t)
	installedA := reduceAuthoritativeSessionInfoTestBatch(t, sessionInfoState{}, feedA)
	assertSessionInfoReduction(t, installedA, wantA)

	wantB := sessionInfoReduction{
		state: sessionInfoState{
			Identity: SessionInfoIdentity{
				Season:      2022,
				meetingKey:  1200,
				sessionType: canonicalSessionTypeRace,
				sessionName: canonicalSessionNameRace,
			},
			IdentityAvailable: true,
			Synchronized:      true,
			routeKey:          7000,
			routeAvailable:    true,
			schedule: sessionInfoSchedule{
				startUTC: mustSessionInfoTime(t, "2022-01-01T12:00:00Z"),
				endUTC:   mustSessionInfoTime(t, "2022-01-01T14:00:00Z"),
			},
			scheduleAvailable: true,
			Generation:        1,
		},
		disposition: SessionInfoDispositionInstalled,
	}
	installedB := reduceAuthoritativeSessionInfoTestBatch(t, sessionInfoState{}, feedB)
	assertSessionInfoReduction(t, installedB, wantB)

	wantAB := wantB
	wantAB.state.Generation = 2
	wantAB.state.retired.tuples[0] = sessionInfoLogicalTuple{
		season:      2021,
		meetingKey:  21,
		sessionName: canonicalSessionNamePractice1,
	}
	wantAB.state.retired.count = 1
	wantAB.disposition = SessionInfoDispositionReplaced
	gotAB := reduceAuthoritativeSessionInfoTestBatch(t, installedA.state, feedB)
	assertSessionInfoReduction(t, gotAB, wantAB)

	wantBA := wantA
	wantBA.state.Generation = 2
	wantBA.state.retired.tuples[0] = sessionInfoLogicalTuple{
		season:      2022,
		meetingKey:  1200,
		sessionName: canonicalSessionNameRace,
	}
	wantBA.state.retired.count = 1
	wantBA.disposition = SessionInfoDispositionReplaced
	gotBA := reduceAuthoritativeSessionInfoTestBatch(t, installedB.state, feedA)
	assertSessionInfoReduction(t, gotBA, wantBA)
}

func TestReduceSessionInfoBatchRejectsInvalidNormalizedShape(t *testing.T) {
	feedUpdate := Update{Topic: "SessionInfo", Payload: json.RawMessage(sessionInfoBatchDescriptorA), Source: Feed}
	snapshotUpdate := Update{Topic: "SessionInfo", Payload: json.RawMessage(sessionInfoBatchDescriptorA), Source: Snapshot}
	tests := []struct {
		name  string
		batch Batch
	}{
		{name: "unknown source", batch: Batch{}},
		{name: "feed without update", batch: Batch{Source: Feed}},
		{name: "feed with multiple updates", batch: Batch{Source: Feed, Updates: []Update{feedUpdate, feedUpdate}}},
		{name: "feed with requested manifest", batch: Batch{Source: Feed, RequestedTopics: []string{"SessionInfo"}, Updates: []Update{feedUpdate}}},
		{name: "feed with present manifest", batch: Batch{Source: Feed, PresentTopics: []string{"SessionInfo"}, Updates: []Update{feedUpdate}}},
		{name: "feed with empty topic", batch: Batch{Source: Feed, Updates: []Update{{Source: Feed}}}},
		{name: "feed source mismatch", batch: Batch{Source: Feed, Updates: []Update{snapshotUpdate}}},
		{name: "snapshot without requested manifest", batch: Batch{Source: Snapshot}},
		{name: "snapshot manifest length mismatch", batch: Batch{Source: Snapshot, RequestedTopics: []string{"SessionInfo"}, PresentTopics: []string{"SessionInfo"}}},
		{name: "snapshot duplicate requested topic", batch: Batch{Source: Snapshot, RequestedTopics: []string{"SessionInfo", "SessionInfo"}}},
		{name: "snapshot empty requested topic", batch: Batch{Source: Snapshot, RequestedTopics: []string{""}}},
		{name: "snapshot duplicate present topic", batch: Batch{Source: Snapshot, RequestedTopics: []string{"SessionInfo"}, PresentTopics: []string{"SessionInfo", "SessionInfo"}, Updates: []Update{snapshotUpdate, snapshotUpdate}}},
		{name: "snapshot empty present topic", batch: Batch{Source: Snapshot, RequestedTopics: []string{"SessionInfo"}, PresentTopics: []string{""}, Updates: []Update{{Source: Snapshot}}}},
		{name: "snapshot present topic was not requested", batch: Batch{Source: Snapshot, RequestedTopics: []string{"Heartbeat"}, PresentTopics: []string{"SessionInfo"}, Updates: []Update{snapshotUpdate}}},
		{name: "snapshot update topic mismatch", batch: Batch{Source: Snapshot, RequestedTopics: []string{"SessionInfo"}, PresentTopics: []string{"SessionInfo"}, Updates: []Update{{Topic: "Heartbeat", Source: Snapshot}}}},
		{name: "snapshot update source mismatch", batch: Batch{Source: Snapshot, RequestedTopics: []string{"SessionInfo"}, PresentTopics: []string{"SessionInfo"}, Updates: []Update{feedUpdate}}},
	}

	state := sessionInfoBatchTestState()
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, authoritative, err := reduceSessionInfoBatch(state, test.batch)
			if !errors.Is(err, errInvalidNormalizedSessionInfoBatch) {
				t.Fatalf("reduceSessionInfoBatch() error = %v", err)
			}
			if err.Error() != errInvalidNormalizedSessionInfoBatch.Error() {
				t.Errorf("error = %q, want fixed sentinel", err)
			}
			if authoritative || got != (sessionInfoReduction{}) {
				t.Fatalf("invalid batch reduction = %#v, authoritative %t", got, authoritative)
			}
		})
	}
}

func TestReduceSessionInfoBatchRejectsInvalidSelectedPayload(t *testing.T) {
	tests := []struct {
		name    string
		payload json.RawMessage
	}{
		{name: "invalid JSON", payload: json.RawMessage(`{`)},
		{name: "invalid UTF-8", payload: json.RawMessage{'{', '"', 0xff, '"', ':', '1', '}'}},
	}
	state := sessionInfoBatchTestState()
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			batch := Batch{
				Source: Feed,
				Updates: []Update{{
					Topic:   "SessionInfo",
					Payload: test.payload,
					Source:  Feed,
				}},
			}
			got, authoritative, err := reduceSessionInfoBatch(state, batch)
			if !errors.Is(err, errInvalidNormalizedSessionInfo) {
				t.Fatalf("reduceSessionInfoBatch() error = %v", err)
			}
			if errors.Is(err, errInvalidNormalizedSessionInfoBatch) {
				t.Fatal("selected payload error was classified as a batch shape error")
			}
			if authoritative || got != (sessionInfoReduction{}) {
				t.Fatalf("invalid payload reduction = %#v, authoritative %t", got, authoritative)
			}
		})
	}
}

func normalizeSessionInfoTestBatch(t *testing.T, batch WireBatch) Batch {
	t.Helper()
	observationTime := time.Date(2026, time.September, 6, 12, 0, 0, 0, time.UTC)
	normalized, err := NormalizeBatch(batch, observationTime)
	if err != nil {
		t.Fatalf("normalizeLiveTimingBatch() error = %v", err)
	}
	return normalized
}

func normalizeSessionInfoTestFeed(t *testing.T, payload, timestamp string) Batch {
	t.Helper()
	return normalizeSessionInfoTestBatch(t, WireBatch{
		Source: Feed,
		Updates: []WireUpdate{{
			Topic:     "SessionInfo",
			Payload:   json.RawMessage(payload),
			Timestamp: timestamp,
			Source:    Feed,
		}},
	})
}

func reduceAuthoritativeSessionInfoTestBatch(
	t *testing.T,
	state sessionInfoState,
	batch Batch,
) sessionInfoReduction {
	t.Helper()
	reduction, authoritative, err := reduceSessionInfoBatch(state, batch)
	if err != nil || !authoritative {
		t.Fatalf("reduceSessionInfoBatch() = authoritative %t, error %v", authoritative, err)
	}
	return reduction
}

func sessionInfoBatchTestState() sessionInfoState {
	identity := reducerTestIdentity(2021, 21, canonicalSessionTypePractice, canonicalSessionNamePractice1)
	return reduceSessionInfo(
		sessionInfoState{},
		reducerTestDescriptor(identity, 101, reducerTestSchedule(1)),
	).state
}

func expectedSessionInfoBatchReductionA(t *testing.T) sessionInfoReduction {
	t.Helper()
	return sessionInfoReduction{
		state: sessionInfoState{
			Identity: SessionInfoIdentity{
				Season:      2021,
				meetingKey:  21,
				sessionType: canonicalSessionTypePractice,
				sessionName: canonicalSessionNamePractice1,
			},
			IdentityAvailable: true,
			Synchronized:      true,
			routeKey:          101,
			routeAvailable:    true,
			schedule: sessionInfoSchedule{
				startUTC:  mustSessionInfoTime(t, "2021-05-04T08:15:00Z"),
				endUTC:    mustSessionInfoTime(t, "2021-05-04T09:45:00Z"),
				utcOffset: 2 * time.Hour,
			},
			scheduleAvailable: true,
			Generation:        1,
		},
		disposition: SessionInfoDispositionInstalled,
	}
}

func sessionInfoUnicodeFeed(topic, payload string) Batch {
	return Batch{
		Source: Feed, ObservationTime: identityGateTestState().Origin,
		Updates: []Update{{
			Topic: topic, Payload: json.RawMessage(payload), Source: Feed,
		}},
	}
}

func sessionInfoUnicodeRecoveryState() State {
	state := identityGateTestState()
	state.SessionInfo.Generation = 37
	state.SessionInfo.routeEpoch = 8
	state.SessionInfo.retired.start = 255
	state.SessionInfo.retired.count = 2
	state.SessionInfo.retired.tuples[255] = sessionInfoLogicalTuple{2020, 1057, canonicalSessionNamePractice1}
	state.SessionInfo.retired.tuples[0] = sessionInfoLogicalTuple{2021, 21, canonicalSessionNamePractice2}
	return state
}

func TestSessionInfoUnicodeGateIndependentBundlesAndRecovery(t *testing.T) {
	state := sessionInfoUnicodeRecoveryState()
	for _, test := range []struct {
		name, old, replacement string
		issues                 sessionInfoIssueSet
	}{
		{"identity", `Example Grand Prix`, `\ud800 Grand Prix`, sessionInfoIssueUnicode | sessionInfoIssueIdentity},
		{"start", `2021-05-04T10:15:00`, `\ud800`, sessionInfoIssueUnicode | sessionInfoIssueIdentity | sessionInfoIssueSchedule},
		{"end", `2021-05-04T11:45:00`, `\ud800`, sessionInfoIssueUnicode | sessionInfoIssueSchedule},
		{"offset", `02:00:00`, `\ud800`, sessionInfoIssueUnicode | sessionInfoIssueSchedule},
		{"route", `"Key":101`, `"Key":"\ud800"`, sessionInfoIssueUnicode | sessionInfoIssueRoute},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw := strings.Replace(sessionInfoBatchDescriptorA, test.old, test.replacement, 1)
			if test.issues&sessionInfoIssueIdentity != 0 {
				raw = strings.Replace(raw, `"Key":101`, `"Key":102`, 1)
				raw = strings.Replace(raw, "2021-05-04T11:45:00", "2021-05-04T12:45:00", 1)
			}
			wantState := state
			want := Reduction{
				sessionInfoAuthoritative:    true,
				SessionInfoDisposition:      SessionInfoDispositionRefreshed,
				sessionInfoIssues:           test.issues,
				sessionScopedUpdatesAllowed: true,
			}
			if test.issues&sessionInfoIssueIdentity != 0 {
				wantState = suspendedTestState(wantState)
				wantState.SessionInfo.Synchronized = false
				want.SessionInfoDisposition = sessionInfoDispositionUnresolved
				want.sessionScopedUpdatesAllowed = false
			} else {
				if test.issues&sessionInfoIssueSchedule != 0 {
					wantState.SessionInfo.schedule = sessionInfoSchedule{}
					wantState.SessionInfo.scheduleAvailable = false
				}
				if test.issues&sessionInfoIssueRoute != 0 {
					wantState.SessionInfo.routeKey = 0
					wantState.SessionInfo.routeAvailable = false
					wantState.SessionInfo.routeEpoch++
					want.sessionInfoRouteTransition = true
				}
			}
			want.State = wantState
			batch := sessionInfoUnicodeFeed("SessionInfo", raw)
			got, err := ReduceBatch(state, batch)
			if err != nil {
				t.Fatal(err)
			}
			assertLiveTimingReduction(t, got, want)
			if !reflect.DeepEqual(state, sessionInfoUnicodeRecoveryState()) {
				t.Fatal("mutated input state")
			}
			if !reflect.DeepEqual(batch, sessionInfoUnicodeFeed("SessionInfo", raw)) {
				t.Fatal("mutated batch")
			}

			// Repeating a bad descriptor retains its occurrence issues, but cannot
			// advance counters again or apply independently valid stale metadata.
			repeated, err := ReduceBatch(got.State, batch)
			if err != nil {
				t.Fatal(err)
			}
			want.sessionInfoRouteTransition = false
			assertLiveTimingReduction(t, repeated, want)
			unrelated, err := ReduceBatch(repeated.State, sessionInfoUnicodeFeed("Heartbeat", `{"marker":"unbound"}`))
			if err != nil {
				t.Fatal(err)
			}
			assertLiveTimingReduction(t, unrelated, Reduction{
				State: wantState, sessionScopedUpdatesAllowed: want.sessionScopedUpdatesAllowed,
			})

			recovered, err := ReduceBatch(unrelated.State, sessionInfoUnicodeFeed("SessionInfo", sessionInfoBatchDescriptorA))
			if err != nil {
				t.Fatal(err)
			}
			wantRecovered := Reduction{
				State: state, SessionInfoDisposition: SessionInfoDispositionRefreshed,
				sessionInfoAuthoritative: true, sessionScopedUpdatesAllowed: true,
			}
			if test.issues&sessionInfoIssueIdentity != 0 {
				wantRecovered.State = suspendedTestState(state)
			}
			if test.issues == sessionInfoIssueUnicode|sessionInfoIssueRoute {
				wantRecovered.State.SessionInfo.routeEpoch += 2
				wantRecovered.sessionInfoRouteTransition = true
			}
			assertLiveTimingReduction(t, recovered, wantRecovered)
		})
	}
}

func TestSessionInfoUnicodeSnapshotAtomicGateAndOwnership(t *testing.T) {
	state := sessionInfoUnicodeRecoveryState()
	bad := strings.Replace(sessionInfoBatchDescriptorA, "Example", `\ud800`, 1)
	for _, order := range [][]string{{"SessionInfo", "Heartbeat"}, {"Heartbeat", "SessionInfo"}} {
		makeBatch := func(payload string) Batch {
			batch := Batch{
				Source:          Snapshot,
				RequestedTopics: []string{"Heartbeat", "SessionInfo", "DriverList"},
				PresentTopics:   append([]string(nil), order...),
			}
			for _, topic := range order {
				raw := `{"opaque":"\ud800"}`
				if topic == "SessionInfo" {
					raw = payload
				}
				batch.Updates = append(batch.Updates, Update{Topic: topic, Payload: json.RawMessage(raw), Source: Snapshot})
			}
			return batch
		}
		batch := makeBatch(bad)
		want := Reduction{
			State: state, sessionInfoAuthoritative: true,
			SessionInfoDisposition: sessionInfoDispositionUnresolved,
			sessionInfoIssues:      sessionInfoIssueUnicode | sessionInfoIssueIdentity,
		}
		want.State = suspendedTestState(want.State)
		want.State.SessionInfo.Synchronized = false
		got, err := ReduceBatch(state, batch)
		if err != nil {
			t.Fatal(err)
		}
		assertLiveTimingReduction(t, got, want)
		if !reflect.DeepEqual(batch, makeBatch(bad)) {
			t.Fatal("snapshot bytes or manifests changed")
		}
		// The normalized adapter must expose the same complete outcome directly.
		descriptor, authoritative, err := reduceSessionInfoBatch(state.SessionInfo, batch)
		if err != nil || !authoritative {
			t.Fatalf("adapter authority/error = %t/%v", authoritative, err)
		}
		if descriptor != (sessionInfoReduction{state: want.State.SessionInfo, disposition: sessionInfoDispositionUnresolved, issues: want.sessionInfoIssues}) {
			t.Fatal("adapter lost issues or recovery state")
		}
		restored, err := ReduceBatch(got.State, makeBatch(sessionInfoBatchDescriptorA))
		if err != nil {
			t.Fatal(err)
		}
		assertLiveTimingReduction(t, restored, Reduction{
			State: suspendedTestState(state), sessionInfoAuthoritative: true,
			SessionInfoDisposition:      SessionInfoDispositionRefreshed,
			sessionScopedUpdatesAllowed: true,
		})
		// Corrupt normalized invariants remain all-or-nothing, even with Unicode
		// findings in an otherwise usable earlier descriptor.
		invalid := makeBatch(bad)
		invalid.Updates[1].Source = Feed
		failed, err := ReduceBatch(state, invalid)
		if !errors.Is(err, errInvalidNormalizedSessionInfoBatch) || !reflect.DeepEqual(failed, Reduction{}) {
			t.Fatal("invalid manifest exposed a partial reduction")
		}
	}
}

func TestSessionInfoUnicodeFeedOrderIssueUnionIsNotLastState(t *testing.T) {
	state := sessionInfoUnicodeRecoveryState()
	allIssues := sessionInfoIssueShape | sessionInfoIssueIdentity | sessionInfoIssueClassification |
		sessionInfoIssueRoute | sessionInfoIssueSchedule | sessionInfoIssueKeyframe | sessionInfoIssueUnicode
	bad := `{"Key":0,"Meeting":{"Key":21,"Name":"\ud800 Grand Prix"},"_kf":false}`
	unknownClass := strings.Replace(sessionInfoBatchDescriptorA, `"Practice 1"`, `"Practice 4"`, 1)
	for _, reverse := range []bool{false, true} {
		payloads := []string{bad, "null", unknownClass}
		if reverse {
			payloads[0], payloads[2] = payloads[2], payloads[0]
		}
		current := state
		var occurrences sessionInfoIssueSet
		for _, raw := range payloads {
			got, err := ReduceBatch(current, sessionInfoUnicodeFeed("SessionInfo", raw))
			if err != nil {
				t.Fatal(err)
			}
			occurrences |= got.sessionInfoIssues
			current = got.State
			wantState := state
			wantState = suspendedTestState(wantState)
			wantState.SessionInfo.Synchronized = false
			wantIssues := sessionInfoIssueClassification
			switch raw {
			case bad:
				wantIssues = sessionInfoIssueUnicode | sessionInfoIssueIdentity | sessionInfoIssueRoute | sessionInfoIssueSchedule | sessionInfoIssueKeyframe
			case "null":
				wantIssues = sessionInfoIssueShape
			}
			assertLiveTimingReduction(t, got, Reduction{
				State: wantState, sessionInfoAuthoritative: true,
				SessionInfoDisposition: sessionInfoDispositionUnresolved, sessionInfoIssues: wantIssues,
			})
			blocked, err := ReduceBatch(current, sessionInfoUnicodeFeed("Heartbeat", `{"marker":"never replay"}`))
			if err != nil {
				t.Fatal(err)
			}
			assertLiveTimingReduction(t, blocked, Reduction{State: wantState})
		}
		lastSessionInfo, err := ReduceBatch(current, sessionInfoUnicodeFeed("SessionInfo", sessionInfoBatchDescriptorA))
		if err != nil {
			t.Fatal(err)
		}
		occurrences |= lastSessionInfo.sessionInfoIssues
		assertLiveTimingReduction(t, lastSessionInfo, Reduction{
			State: suspendedTestState(state), sessionInfoAuthoritative: true,
			SessionInfoDisposition: SessionInfoDispositionRefreshed, sessionScopedUpdatesAllowed: true,
		})
		if occurrences != allIssues {
			t.Fatalf("occurrence union = %x, want %x", occurrences, allIssues)
		}
	}
}

func TestSessionInfoUnicodeRetiredAndExhaustedOutcomesKeepIssues(t *testing.T) {
	state := sessionInfoUnicodeRecoveryState()
	stale := strings.Replace(sessionInfoBatchDescriptorA, `"Practice 1"`, `"Practice 2"`, 1)
	stale = strings.Replace(stale, "02:00:00", `\ud800`, 1)
	for _, test := range []struct {
		name        string
		state       State
		raw         string
		disposition sessionInfoDisposition
	}{
		{"retired", state, stale, sessionInfoDispositionStale},
		{"generation exhausted", func() State { s := state; s.SessionInfo.Generation = ^SessionInfoGeneration(0); return s }(), strings.Replace(sessionInfoBatchDescriptorB, "00:00:00", `\ud800`, 1), sessionInfoDispositionTokenExhausted},
		{"route exhausted", func() State { s := state; s.SessionInfo.routeEpoch = ^sessionInfoRouteEpoch(0); return s }(), strings.Replace(identityGateDescriptorACorrected, "02:00:00", `\ud800`, 1), sessionInfoDispositionTokenExhausted},
	} {
		t.Run(test.name, func(t *testing.T) {
			got, err := ReduceBatch(test.state, sessionInfoUnicodeFeed("SessionInfo", test.raw))
			if err != nil {
				t.Fatal(err)
			}
			want := Reduction{
				State: test.state, sessionInfoAuthoritative: true, SessionInfoDisposition: test.disposition,
				sessionInfoIssues: sessionInfoIssueUnicode | sessionInfoIssueSchedule,
			}
			want.State = suspendedTestState(want.State)
			want.State.SessionInfo.Synchronized = false
			assertLiveTimingReduction(t, got, want)
		})
	}
}

func TestSessionInfoUnicodeInstallAndReplaceKeepIssues(t *testing.T) {
	raw := sessionInfoBatchDescriptorA[:len(sessionInfoBatchDescriptorA)-1] + `,"\ud800":null}`
	for _, replace := range []bool{false, true} {
		var state State
		wantState := identityGateTestState()
		disposition := SessionInfoDispositionInstalled
		if replace {
			state = sessionInfoUnicodeRecoveryState()
			state.SessionInfo.Identity.meetingKey = 1200
			wantState.SessionInfo.Generation = state.SessionInfo.Generation + 1
			wantState.SessionInfo.retired = state.SessionInfo.retired
			wantState.SessionInfo.retired.tuples[1] = sessionInfoLogicalTuple{2021, 1200, canonicalSessionNamePractice1}
			wantState.SessionInfo.retired.count++
			disposition = SessionInfoDispositionReplaced
		}
		got, err := ReduceBatch(state, sessionInfoUnicodeFeed("SessionInfo", raw))
		if err != nil {
			t.Fatal(err)
		}
		assertLiveTimingReduction(t, got, Reduction{
			State: wantState, SessionInfoDisposition: disposition,
			sessionInfoAuthoritative: true, sessionScopedUpdatesAllowed: true,
			sessionInfoIssues: sessionInfoIssueUnicode,
		})
	}
}
