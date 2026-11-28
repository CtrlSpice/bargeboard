package radiotranscribe

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/CtrlSpice/bargeboard/internal/f1id"
)

func TestDownloadInferCache(t *testing.T) {
	var downloads atomic.Int32
	archive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		downloads.Add(1)
		if r.Method != "GET" || r.URL.Path != "/session/TeamRadio/clip.mp3" || r.Header.Get("Authorization") != "Bearer invented" {
			t.Error("incorrect archive request")
		}
		io.WriteString(w, "synthetic mp3")
	}))
	defer archive.Close()
	cfg := DefaultConfig()
	cfg.CacheDir = t.TempDir()
	whisper := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/audio/transcriptions" || r.Header.Get("Authorization") != "" {
			t.Error("incorrect inference request")
		}
		f, header, err := r.FormFile("file")
		if err != nil {
			t.Error(err)
			return
		}
		defer f.Close()
		b, err := io.ReadAll(f)
		if err != nil || header.Filename != "clip.mp3" || string(b) != "synthetic mp3" || r.FormValue("prompt") != cfg.Prompt || r.FormValue("response_format") != "json" {
			t.Error("incorrect multipart fields")
		}
		io.WriteString(w, `{"text":" Box now. "}`)
	}))
	defer whisper.Close()
	cfg.Endpoint = whisper.URL + "/v1/audio/transcriptions"
	run := func(cfg Config) {
		tr := New(cfg, archive.URL, "session", "invented")
		defer tr.Close()
		text, err := tr.Transcribe(t.Context(), "TeamRadio/clip.mp3")
		if err != nil || text != "Box now." {
			t.Fatalf("transcript = %q, %v", text, err)
		}
	}
	run(cfg)
	cfg.Endpoint = ""
	cfg.ServerBinary = filepath.Join(t.TempDir(), "missing")
	run(cfg)
	if downloads.Load() != 1 {
		t.Fatal("cache hit downloaded clip")
	}
}

// The child process runs the test executable with the whisper-server arguments.
func TestMain(m *testing.M) {
	if os.Getenv("BARGEBOARD_TEST_RADIO_SERVER") == "1" && len(os.Args) > 1 && os.Args[1] == "--host" {
		if len(os.Args) != 7 || os.Args[2] != "127.0.0.1" || os.Args[3] != "--port" || os.Args[5] != "--model" || filepath.Base(os.Args[6]) != "model" {
			os.Exit(2)
		}
		http.HandleFunc("/inference", func(w http.ResponseWriter, r *http.Request) { fmt.Fprintf(w, `{"text":"pid %d"}`, os.Getpid()) })
		http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
		_ = http.ListenAndServe(net.JoinHostPort(os.Args[2], os.Args[4]), nil)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func TestLocalServerLifecycle(t *testing.T) {
	t.Setenv("BARGEBOARD_TEST_RADIO_SERVER", "1")
	archive := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "audio") }))
	defer archive.Close()
	cfg := DefaultConfig()
	cfg.CacheDir = t.TempDir()
	cfg.ModelPath = filepath.Join(t.TempDir(), "model")
	var err error
	cfg.ServerBinary, err = os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	tr := New(cfg, archive.URL, "session", "")
	defer tr.Close()
	if tr.local != nil {
		t.Fatal("server launched before first miss")
	}
	if err := os.WriteFile(cfg.ModelPath, nil, 0600); err != nil {
		t.Fatal(err)
	}
	first, err := tr.Transcribe(t.Context(), "first.mp3")
	if err != nil || !strings.HasPrefix(first, "pid ") {
		t.Fatalf("first clip: %q, %v", first, err)
	}
	second, err := tr.Transcribe(t.Context(), "second.mp3")
	if err != nil || first != second {
		t.Fatalf("warm server: %q, %v", second, err)
	}
	base := tr.local.base
	tr.Close()
	if resp, err := tr.client.Get(base); err == nil {
		resp.Body.Close()
		t.Fatal("server still responding after Close")
	}
}

func TestRadioLimitsAndFailures(t *testing.T) {
	const secret = "invented-sensitive-value"
	cfg := DefaultConfig()
	cfg.Endpoint = "https://" + secret + "@example.invalid"
	if err := cfg.Validate(); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatal("expected sanitized endpoint error")
	}
	for _, tc := range []struct {
		name            string
		audio, response string
		status          int
		want            error
	}{
		{"audio limit", strings.Repeat("x", maxAudio+1), "", 200, f1id.ErrResponseTooLarge},
		{"response limit", "audio", strings.Repeat("x", maxResponse+1), 200, f1id.ErrResponseTooLarge},
		{"forbidden", secret, "", 403, nil},
		{"invalid JSON", "audio", secret, 200, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/inference" {
					if tc.response == "" {
						t.Error("unexpected transcription request")
					}
					io.WriteString(w, tc.response)
				} else {
					w.WriteHeader(tc.status)
					w.(http.Flusher).Flush()
					io.WriteString(w, tc.audio)
				}
			}))
			defer srv.Close()
			cfg.Endpoint = srv.URL + "/inference"
			cfg.CacheDir = t.TempDir()
			tr := New(cfg, srv.URL, "s", secret)
			_, err := tr.Transcribe(t.Context(), "clip")
			if err == nil || strings.Contains(err.Error(), secret) || tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatal("incorrect or unsanitized error")
			}
		})
	}
}
