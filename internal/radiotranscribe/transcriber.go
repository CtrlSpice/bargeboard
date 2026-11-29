// Package radiotranscribe transcribes archived team radio during static replay.
package radiotranscribe

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/CtrlSpice/bargeboard/internal/f1id"
)

const maxAudio = 8 << 20
const maxResponse = 1 << 20

type Config struct {
	Enabled      bool   `mapstructure:"enabled"`
	Endpoint     string `mapstructure:"endpoint"`
	ServerBinary string `mapstructure:"server_binary"`
	ModelPath    string `mapstructure:"model_path"`
	CacheDir     string `mapstructure:"cache_dir"`
	Prompt       string `mapstructure:"prompt"`
}

func DefaultConfig() Config {
	return Config{
		ModelPath: "~/.cache/bargeboard/whisper/ggml-base.en.bin",
		CacheDir:  "~/.cache/bargeboard/transcripts",
		Prompt:    "Formula One team radio: pit lane, box, soft tyre, undercut, strategy, safety car, DRS.",
	}
}

func (c Config) Validate() error {
	if c.Endpoint != "" {
		return f1id.ValidateHTTPSOrLoopbackEndpoint("radio_transcription.endpoint", c.Endpoint)
	}
	return nil
}

func expandHome(s string) (string, error) {
	if !strings.HasPrefix(s, "~/") {
		return s, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", errors.New("cannot resolve home directory")
	}
	return filepath.Join(home, s[2:]), nil
}

// A Transcriber belongs to one sequential replay.
type Transcriber struct {
	cfg                     Config
	archive, session, token string
	client                  *http.Client
	local                   *localServer
}

func New(cfg Config, archive, session, token string) *Transcriber {
	return &Transcriber{cfg: cfg, archive: archive, session: session, token: token, client: f1id.NewRestrictedHTTPClient(30 * time.Second)}
}

func (t *Transcriber) Transcribe(ctx context.Context, clip string) (string, error) {
	cache, err := expandHome(t.cfg.CacheDir)
	if err != nil {
		return "", err
	}
	key := sha256.Sum256([]byte(t.session + "\x00" + clip))
	file := filepath.Join(cache, fmt.Sprintf("%x.json", key))
	f, err := os.Open(file)
	if err == nil {
		defer f.Close()
		// JSON encoding can expand one ASCII character to a six-byte escape.
		b, err := readLimited(f, 6*maxResponse)
		if err != nil {
			return "", err
		}
		return transcript(b)
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", errors.New("cannot open transcript cache")
	}
	audio, err := t.download(ctx, clip)
	if err != nil {
		return "", err
	}
	b, err := t.infer(ctx, clip, audio)
	if err != nil {
		return "", err
	}
	text, err := transcript(b)
	if err != nil {
		return "", err
	}
	data, _ := json.Marshal(struct {
		Text string `json:"text"`
	}{text})
	if writeCache(file, data) != nil {
		return "", errors.New("cannot save transcript cache")
	}
	return text, nil
}

func (t *Transcriber) download(ctx context.Context, clip string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, t.archive+"/"+t.session+"/"+clip, nil)
	if err != nil {
		return nil, errors.New("invalid clip request")
	}
	if t.token != "" {
		req.Header.Set("Authorization", "Bearer "+t.token)
	}
	return t.request(req, maxAudio, "radio download")
}

func (t *Transcriber) infer(ctx context.Context, clip string, audio []byte) ([]byte, error) {
	base := t.cfg.Endpoint
	if base == "" {
		var err error
		base, err = t.start(ctx)
		if err != nil {
			return nil, err
		}
	}
	u, err := url.Parse(base)
	if err != nil {
		return nil, errors.New("invalid transcription endpoint")
	}
	if !strings.HasSuffix(u.Path, "/inference") && !strings.HasSuffix(u.Path, "/transcriptions") {
		base += "/inference"
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	part, err := form.CreateFormFile("file", path.Base(clip))
	if err != nil {
		return nil, err
	}
	// Writes to a bytes.Buffer cannot fail.
	_, _ = part.Write(audio)
	_ = form.WriteField("response_format", "json")
	_ = form.WriteField("prompt", t.cfg.Prompt)
	_ = form.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base, &body)
	if err != nil {
		return nil, errors.New("invalid transcription request")
	}
	req.Header.Set("Content-Type", form.FormDataContentType())
	return t.request(req, maxResponse, "radio transcription")
}

func transcript(b []byte) (string, error) {
	var result struct {
		Text *string `json:"text"`
	}
	if json.Unmarshal(b, &result) != nil || result.Text == nil {
		return "", errors.New("invalid transcript JSON")
	}
	return strings.TrimSpace(*result.Text), nil
}

func readLimited(r io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, errors.New("radio body read failed")
	}
	if int64(len(b)) > limit {
		return nil, f1id.ErrResponseTooLarge
	}
	return b, nil
}

func (t *Transcriber) request(req *http.Request, limit int64, operation string) ([]byte, error) {
	resp, err := t.client.Do(req)
	if err != nil {
		return nil, f1id.SanitizedHTTPError(req.Context(), operation, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s: HTTP %d", operation, resp.StatusCode)
	}
	if resp.ContentLength > limit {
		return nil, f1id.ErrResponseTooLarge
	}
	return readLimited(resp.Body, limit)
}

func writeCache(file string, b []byte) error {
	dir := filepath.Dir(file)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".transcript-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(b)
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), file)
}
