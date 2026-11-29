package f1engine

import (
	"encoding/json"
	"errors"
	"strconv"
	"unicode/utf8"
)

const maxDriverRegistryEntries = 32

var errInvalidNormalizedDriverList = errors.New("invalid normalized DriverList payload")

type driverListFieldState uint8

const (
	driverListFieldAbsent driverListFieldState = iota
	driverListFieldValid
	driverListFieldInvalid
)

type driverListIssueSet uint8

const (
	driverListIssueUnicode driverListIssueSet = 1 << iota
	driverListIssueShape
	driverListIssueIdentity
	driverListIssueLimit
	driverListIssueConflict
)

type driverListEntryPatch struct {
	number            int64
	object            bool
	duplicate         bool
	tla               string
	tlaState          driverListFieldState
	racingNumberState driverListFieldState
}

type driverListParseResult struct {
	entries [maxDriverRegistryEntries]driverListEntryPatch
	count   uint8
	object  bool
	issues  driverListIssueSet
}

func parseDriverList(payload json.RawMessage) (driverListParseResult, error) {
	if !utf8.Valid(payload) || !json.Valid(payload) {
		return driverListParseResult{}, errInvalidNormalizedDriverList
	}

	var result driverListParseResult
	seen := make(map[int64]int, maxDriverRegistryEntries+1)
	err := VisitRawJSONObject(payload, func(key, value json.RawMessage) error {
		name, err := DecodeLosslessJSONString(key)
		if errors.Is(err, errJSONScalar) {
			result.issues |= driverListIssueUnicode
			return nil
		}
		if err != nil {
			return err
		}
		number, ok := parseCanonicalDriverNumber(name)
		if !ok {
			return nil
		}

		entry, issues, err := parseDriverListEntry(number, value)
		if err != nil {
			return err
		}
		result.issues |= issues
		if storedIndex, duplicate := seen[number]; duplicate {
			if storedIndex == 0 {
				result.issues |= driverListIssueShape | driverListIssueIdentity
				return nil
			}
			index := storedIndex - 1
			prior := result.entries[index]
			result.entries[index] = driverListEntryPatch{
				number:            number,
				object:            prior.object && entry.object,
				duplicate:         true,
				tlaState:          driverListFieldInvalid,
				racingNumberState: driverListFieldInvalid,
			}
			result.issues |= driverListIssueShape | driverListIssueIdentity
			return nil
		}
		if int(result.count) == len(result.entries) {
			seen[number] = 0
			result.issues |= driverListIssueLimit
			return nil
		}
		result.entries[result.count] = entry
		seen[number] = int(result.count) + 1
		result.count++
		return nil
	})
	if errors.Is(err, ErrJSONObject) {
		result.issues |= driverListIssueShape
		return result, nil
	}
	if err != nil {
		return driverListParseResult{}, errInvalidNormalizedDriverList
	}
	result.object = true
	return result, nil
}

func parseDriverListEntry(
	number int64,
	raw json.RawMessage,
) (driverListEntryPatch, driverListIssueSet, error) {
	entry := driverListEntryPatch{number: number}
	var issues driverListIssueSet
	var tlaCount uint8
	var racingNumberCount uint8
	err := VisitRawJSONObject(raw, func(key, value json.RawMessage) error {
		name, err := DecodeLosslessJSONString(key)
		if errors.Is(err, errJSONScalar) {
			issues |= driverListIssueUnicode
			return nil
		}
		if err != nil {
			return err
		}

		switch name {
		case "Tla":
			tla, state, scalarIssue := parseDriverTLA(value)
			issues |= scalarIssue
			if tlaCount == 0 {
				entry.tla = tla
				entry.tlaState = state
			}
			if tlaCount < 2 {
				tlaCount++
			}
			if tlaCount != 1 {
				entry.tla = ""
				entry.tlaState = driverListFieldInvalid
				issues |= driverListIssueShape | driverListIssueIdentity
			}

		case "RacingNumber":
			state, scalarIssue := parseDriverRacingNumber(value, number)
			issues |= scalarIssue
			if racingNumberCount == 0 {
				entry.racingNumberState = state
			}
			if racingNumberCount < 2 {
				racingNumberCount++
			}
			if racingNumberCount != 1 {
				entry.racingNumberState = driverListFieldInvalid
				issues |= driverListIssueShape | driverListIssueIdentity
			}
		}
		return nil
	})
	if errors.Is(err, ErrJSONObject) {
		entry.tlaState = driverListFieldInvalid
		issues |= driverListIssueShape | driverListIssueIdentity
		return entry, issues, nil
	}
	if err != nil {
		return driverListEntryPatch{}, 0, err
	}
	entry.object = true
	return entry, issues, nil
}

func parseDriverTLA(raw json.RawMessage) (string, driverListFieldState, driverListIssueSet) {
	value, err := DecodeLosslessJSONString(raw)
	if errors.Is(err, errJSONScalar) {
		return "", driverListFieldInvalid, driverListIssueUnicode | driverListIssueIdentity
	}
	if err != nil || !validDriverTLA(value) {
		return "", driverListFieldInvalid, driverListIssueIdentity
	}
	return value, driverListFieldValid, 0
}

func parseDriverRacingNumber(
	raw json.RawMessage,
	entryNumber int64,
) (driverListFieldState, driverListIssueSet) {
	value, err := DecodeLosslessJSONString(raw)
	if errors.Is(err, errJSONScalar) {
		return driverListFieldInvalid, driverListIssueUnicode | driverListIssueIdentity
	}
	if err != nil {
		return driverListFieldInvalid, driverListIssueIdentity
	}
	number, ok := parseCanonicalDriverNumber(value)
	if !ok || number != entryNumber {
		return driverListFieldInvalid, driverListIssueIdentity
	}
	return driverListFieldValid, 0
}

func validDriverTLA(value string) bool {
	if len(value) < 1 || len(value) > 4 {
		return false
	}
	for index := range len(value) {
		if value[index] < 'A' || value[index] > 'Z' {
			return false
		}
	}
	return true
}

func parseCanonicalDriverNumber(value string) (int64, bool) {
	if len(value) == 0 || value[0] < '1' || value[0] > '9' {
		return 0, false
	}
	for index := 1; index < len(value); index++ {
		if value[index] < '0' || value[index] > '9' {
			return 0, false
		}
	}
	number, err := strconv.ParseInt(value, 10, 64)
	return number, err == nil
}

var errInvalidDriverRegistryUpdate = errors.New("invalid DriverList registry update")

type driverRegistryEntry struct {
	number            int64
	tla               string
	tlaState          driverListFieldState
	racingNumberState driverListFieldState
}

type driverRegistryState struct {
	drivers      [maxDriverRegistryEntries]driverRegistryEntry
	count        uint8
	frozen       bool
	synchronized bool
}

type driverRegistryDisposition uint8

const (
	driverRegistryDispositionNoUpdate driverRegistryDisposition = iota
	driverRegistryDispositionStaged
	driverRegistryDispositionFrozen
	driverRegistryDispositionRefreshed
	driverRegistryDispositionUnavailable
	driverRegistryDispositionConflict
)

type driverRegistryReduction struct {
	state       driverRegistryState
	disposition driverRegistryDisposition
	issues      driverListIssueSet
}

func reduceDriverRegistry(
	state driverRegistryState,
	source Source,
	parsed driverListParseResult,
) (driverRegistryReduction, error) {
	switch source {
	case Feed:
		return reduceDriverRegistryFeed(state, parsed), nil
	case Snapshot:
		return reduceDriverRegistrySnapshot(state, parsed), nil
	default:
		return driverRegistryReduction{}, errInvalidDriverRegistryUpdate
	}
}

func reduceDriverRegistryFeed(
	state driverRegistryState,
	parsed driverListParseResult,
) driverRegistryReduction {
	reduction := driverRegistryReduction{state: state, issues: parsed.issues}
	if !parsed.object {
		reduction.state.synchronized = false
		reduction.disposition = driverRegistryDispositionUnavailable
		return reduction
	}
	if !state.frozen && parsed.issues&driverListIssueLimit != 0 {
		return reduction
	}

	if state.frozen {
		conflict := parsed.issues&driverListIssueLimit != 0
		for index := 0; index < int(parsed.count); index++ {
			patch := parsed.entries[index]
			stateIndex, found := driverRegistryEntryIndex(state, patch.number)
			if !found || !patch.object || patch.duplicate {
				conflict = true
				continue
			}
			frozen := state.drivers[stateIndex]
			if patch.tlaState == driverListFieldInvalid ||
				(patch.tlaState == driverListFieldValid && patch.tla != frozen.tla) ||
				patch.racingNumberState == driverListFieldInvalid {
				conflict = true
			}
		}
		if conflict {
			reduction.state.synchronized = false
			reduction.disposition = driverRegistryDispositionConflict
			reduction.issues |= driverListIssueConflict
		}
		return reduction
	}

	changed := false
	for index := 0; index < int(parsed.count); index++ {
		var applied bool
		var limited bool
		reduction.state, applied, limited = applyStagedDriverPatch(reduction.state, parsed.entries[index])
		changed = changed || applied
		if limited {
			reduction.issues |= driverListIssueLimit
		}
	}
	if changed {
		reduction.disposition = driverRegistryDispositionStaged
	}
	return reduction
}

func reduceDriverRegistrySnapshot(
	state driverRegistryState,
	parsed driverListParseResult,
) driverRegistryReduction {
	reduction := driverRegistryReduction{state: state, issues: parsed.issues}
	if !coherentDriverListSnapshot(parsed) {
		if parsed.object && parsed.issues&driverListIssueLimit == 0 {
			if parsed.count == 0 {
				reduction.issues |= driverListIssueIdentity
			}
			for index := 0; index < int(parsed.count); index++ {
				entry := parsed.entries[index]
				if !entry.object || entry.duplicate || entry.tlaState != driverListFieldValid ||
					entry.racingNumberState == driverListFieldInvalid {
					reduction.issues |= driverListIssueIdentity
				}
			}
		}
		reduction.state.synchronized = false
		reduction.disposition = driverRegistryDispositionUnavailable
		return reduction
	}

	candidate := frozenDriverRegistry(parsed)
	if !state.frozen {
		reduction.state = candidate
		reduction.disposition = driverRegistryDispositionFrozen
		return reduction
	}
	if sameFrozenDriverRegistry(state, candidate) {
		reduction.state.synchronized = true
		reduction.disposition = driverRegistryDispositionRefreshed
		return reduction
	}
	reduction.state.synchronized = false
	reduction.disposition = driverRegistryDispositionConflict
	reduction.issues |= driverListIssueConflict
	return reduction
}

func applyStagedDriverPatch(
	state driverRegistryState,
	patch driverListEntryPatch,
) (driverRegistryState, bool, bool) {
	index, found := driverRegistryEntryIndex(state, patch.number)
	if !found {
		if int(state.count) == len(state.drivers) {
			return state, false, true
		}
		copy(state.drivers[index+1:int(state.count)+1], state.drivers[index:int(state.count)])
		state.drivers[index] = driverRegistryEntry{number: patch.number}
		state.count++
	}

	before := state.drivers[index]
	entry := before
	if patch.duplicate {
		entry.tla = ""
		entry.tlaState = driverListFieldInvalid
		entry.racingNumberState = driverListFieldInvalid
	} else if !patch.object {
		entry.tla = ""
		entry.tlaState = driverListFieldInvalid
	} else {
		if patch.tlaState != driverListFieldAbsent {
			entry.tla = patch.tla
			entry.tlaState = patch.tlaState
		}
		if patch.racingNumberState != driverListFieldAbsent {
			entry.racingNumberState = patch.racingNumberState
		}
	}
	state.drivers[index] = entry
	return state, !found || entry != before, false
}

func coherentDriverListSnapshot(parsed driverListParseResult) bool {
	if !parsed.object || parsed.count == 0 || parsed.issues&driverListIssueLimit != 0 {
		return false
	}
	for index := 0; index < int(parsed.count); index++ {
		entry := parsed.entries[index]
		if !entry.object || entry.duplicate || entry.tlaState != driverListFieldValid ||
			entry.racingNumberState == driverListFieldInvalid {
			return false
		}
	}
	return true
}

func frozenDriverRegistry(parsed driverListParseResult) driverRegistryState {
	state := driverRegistryState{
		frozen:       true,
		synchronized: true,
	}
	for index := 0; index < int(parsed.count); index++ {
		patch := parsed.entries[index]
		insert, _ := driverRegistryEntryIndex(state, patch.number)
		copy(state.drivers[insert+1:int(state.count)+1], state.drivers[insert:int(state.count)])
		state.drivers[insert] = driverRegistryEntry{
			number:            patch.number,
			tla:               patch.tla,
			tlaState:          driverListFieldValid,
			racingNumberState: driverListFieldValid,
		}
		state.count++
	}
	return state
}

func sameFrozenDriverRegistry(left, right driverRegistryState) bool {
	if left.count != right.count {
		return false
	}
	for index := 0; index < int(left.count); index++ {
		if left.drivers[index].number != right.drivers[index].number ||
			left.drivers[index].tla != right.drivers[index].tla {
			return false
		}
	}
	return true
}

func driverRegistryEntryIndex(state driverRegistryState, number int64) (int, bool) {
	for index := 0; index < int(state.count); index++ {
		if state.drivers[index].number == number {
			return index, true
		}
		if state.drivers[index].number > number {
			return index, false
		}
	}
	return int(state.count), false
}
