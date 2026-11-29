package radiotranscribe

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"time"
)

var errSetup = errors.New("install whisper-server (brew install whisper-cpp) and supply a readable model with --whisper-model")

func serverBinary(explicit string) (string, error) {
	if explicit != "" {
		return filepath.Abs(explicit)
	}
	name := "whisper-server"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if exe, err := os.Executable(); err == nil {
		if sibling, err := exec.LookPath(filepath.Join(filepath.Dir(exe), name)); err == nil {
			return sibling, nil
		}
	}
	return exec.LookPath(name)
}

type localServer struct {
	base   string
	cancel context.CancelFunc
	done   chan struct{}
}

func (t *Transcriber) Close() {
	if t.local != nil {
		t.local.cancel()
		<-t.local.done
		t.local = nil
	}
}

func (t *Transcriber) start(ctx context.Context) (string, error) {
	if t.local != nil {
		return t.local.base, nil
	}
	binary, err := serverBinary(t.cfg.ServerBinary)
	if err != nil {
		return "", errSetup
	}
	model, err := expandHome(t.cfg.ModelPath)
	if err != nil {
		return "", err
	}
	if info, err := os.Stat(model); err != nil || !info.Mode().IsRegular() {
		return "", errSetup
	}
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return "", errors.New("cannot allocate loopback port")
	}
	port := strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
	if err := l.Close(); err != nil {
		return "", err
	}
	run, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(run, binary, "--host", "127.0.0.1", "--port", port, "--model", model)
	if err := cmd.Start(); err != nil {
		cancel()
		return "", errSetup
	}
	s := &localServer{base: "http://127.0.0.1:" + port, cancel: cancel, done: make(chan struct{})}
	t.local = s
	go func() { _ = cmd.Wait(); close(s.done) }()
	ready, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		req, _ := http.NewRequestWithContext(ready, http.MethodGet, s.base+"/", nil)
		resp, err := t.client.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return s.base, nil
			}
		}
		select {
		case <-s.done:
			t.Close()
			return "", errSetup
		case <-ready.Done():
			t.Close()
			return "", ready.Err()
		case <-tick.C:
		}
	}
}
