package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/CtrlSpice/bargeboard/internal/cli"
	"go.opentelemetry.io/collector/otelcol"
)

func TestReplayOncePersistsLinkedHistograms(t *testing.T) {
	for _, mode := range []string{"absent", "default", "explicit"} {
		t.Run(mode, func(t *testing.T) { replayOnce(t, mode) })
	}
}

func replayOnce(t *testing.T, mode string) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	var flags []string
	var header string
	if mode != "absent" {
		file := filepath.Join(home, ".config", "bargeboard", "f1tv-token")
		if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
			t.Fatal(err)
		}
		if mode == "explicit" {
			if err := os.WriteFile(file, []byte("different-default"), 0600); err != nil {
				t.Fatal(err)
			}
			file = filepath.Join(home, "explicit")
			flags = []string{"--token-file", file}
		}
		if err := os.WriteFile(file, []byte("invented-replay\n"), 0600); err != nil {
			t.Fatal(err)
		}
		header = "Bearer invented-replay"
	}
	files := map[string]string{
		"/2025/Index.json":                           `{"Meetings":[{"Name":"Invented Grand Prix","Sessions":[{"Type":"Race","Name":"Race","EndDate":"2025-03-01T10:30:00","GmtOffset":"00:00:00","Path":"2025/invented/race/"}]}]}`,
		"/2025/invented/race/SessionInfo.json":       `{"Key":23,"Meeting":{"Key":15,"Name":"Invented Grand Prix"},"Type":"Race","Name":"Race","StartDate":"2025-03-01T10:00:00","EndDate":"2025-03-01T10:30:00","GmtOffset":"00:00:00"}`,
		"/2025/invented/race/DriverList.json":        `{"13":{"RacingNumber":"13","Tla":"SYN"}}`,
		"/2025/invented/race/Heartbeat.jsonStream":   `00:00:00.000{"Utc":"2025-03-01T10:00:00Z"}`,
		"/2025/invented/race/SessionData.jsonStream": "00:00:00.000{\"StatusSeries\":[{\"Utc\":\"2025-03-01T10:00:00Z\",\"SessionStatus\":\"Started\"}]}\n00:00:20.000{\"StatusSeries\":{\"1\":{\"Utc\":\"2025-03-01T10:00:20Z\",\"SessionStatus\":\"Finished\"}}}",
		"/2025/invented/race/CarData.z.jsonStream":   deflateBase64JSONLine(t, "00:00:03.000", `{"Entries":[{"Utc":"2025-03-01T10:00:03Z","Cars":{"13":{"Channels":{"0":10000,"2":200}}}}]}`),
	}
	if mode == "explicit" {
		const clip = "TeamRadio/SYN_13_20250301_100003.mp3"
		files["/2025/invented/race/"+clip] = "synthetic audio"
		files["/2025/invented/race/TimingData.jsonStream"] = `00:00:01.000{"Lines":{"13":{"Position":"1","NumberOfLaps":1,"InPit":false,"NumberOfPitStops":0}}}`
		files["/2025/invented/race/TeamRadio.jsonStream"] = `00:00:02.000{"Captures":{"0":{"Utc":"2025-03-01T10:00:02Z","Path":"TeamRadio/SYN_13_20250301_100002.mp3","RacingNumber":"13"}}}
00:00:04.000{"Captures":{"1":{"Utc":"2025-03-01T10:00:03Z","Path":"` + clip + `","RacingNumber":"13"}}}`
		whisper := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/inference" || r.Header.Get("Authorization") != "" {
				t.Error("unexpected inference request")
			}
			io.WriteString(w, `{"text":"Box this lap"}`)
		}))
		defer whisper.Close()
		flags = append(flags, "--transcribe-radio", "--transcribe-endpoint", whisper.URL)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != header || (header == "" && r.Header.Values("Authorization") != nil) {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if data, ok := files[r.URL.Path]; ok {
			io.WriteString(w, data)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "replay.duckdb")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	var out bytes.Buffer
	err := cli.Run(ctx, otelcol.CollectorSettings{Factories: components, SkipSettingGRPCLogger: true}, append([]string{"replay", "2025/last/race", "--endpoint", srv.URL, "--once", "--no-circuit", "--db", path, "--listen", "127.0.0.1:0"}, flags...), &out)
	if err != nil {
		t.Fatal(err)
	}
	var summary map[string]string
	if err := json.Unmarshal(out.Bytes(), &summary); err != nil || summary["meeting"] != "Invented Grand Prix" || summary["session"] != "Race" || summary["db_path"] != path || len(summary["trace_id_sample"]) != 32 {
		t.Fatal(out.String(), err)
	}
	db, err := sql.Open("duckdb", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var count int
	if mode == "explicit" {
		err = db.QueryRowContext(ctx, `select count(*) from logs t join logs a
			on (a.trace_id,a.span_id,a.timestamp,a.observed_timestamp)=(t.trace_id,t.span_id,t.timestamp,t.observed_timestamp)
			join spans s on (s.trace_id,s.span_id)=(t.trace_id,t.span_id)
			where a.body::varchar='f1.team_radio.available' and t.event_name='f1.team_radio.transcript'
			and t.body::varchar='Box this lap' and s.name='lap 1'
			and t.attributes['f1.event.type']::varchar=t.event_name
			and t.attributes['f1.driver.number']::int=13 and t.attributes['f1.driver.acronym']::varchar='SYN'
			and t.attributes['f1.lap.number']::int=1 and t.attributes['f1.team_radio.index']::int=1
			and t.attributes['f1.team_radio.path']::varchar=a.attributes['f1.team_radio.path']::varchar`).Scan(&count)
		if err != nil || count != 1 {
			t.Fatalf("persisted transcript linked to source and lap: %d, %v", count, err)
		}
	}
	err = db.QueryRowContext(ctx, `select count(distinct m.name) from metric_records m,
	unnest(m.datapoints) p(point), unnest(point.exemplars) e(exemplar), spans s
	where m.name in ('f1.field.speed','f1.field.engine_speed') and point.scale is not null
	and m.aggregation_temporality=1 and exemplar.trace_id=s.trace_id and exemplar.span_id=s.span_id
	and replace(s.trace_id::varchar,'-','')=?`, summary["trace_id_sample"]).Scan(&count)
	if err != nil || count != 2 {
		t.Fatalf("persisted histograms linked to sample driver: %d, %v", count, err)
	}
}
