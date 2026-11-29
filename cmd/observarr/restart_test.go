package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"observarr/internal/alert"
	"observarr/internal/config"
	"observarr/internal/secret"
	"observarr/internal/store"
)

// lockedBuffer is a log destination the test reads while goroutines may still write to it.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.b.String()
}

// A whole restart, store to delivery: an alert that still fires afterwards is not sent again, and keeps its time.
func TestRestartSendsNoAlertAgain(t *testing.T) {
	var received atomic.Int32
	sent := make(chan struct{}, 1)
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		received.Add(1)
		select {
		case sent <- struct{}{}:
		default:
		}
	}))
	defer hook.Close()

	dir := t.TempDir()
	cfg := config.Config{Listen: "127.0.0.1:0", DataDir: dir, SecretKeyFile: filepath.Join(dir, "secret.key")}
	ctx := context.Background()
	seed := func(st *store.Store) {
		box, err := secret.LoadOrCreate(cfg.SecretKeyFile)
		if err != nil {
			t.Fatal(err)
		}
		// An app type Observarr does not know: its checks fail at once, so it is down from the first reading.
		if _, err := st.CreateService(ctx, store.Service{Type: "gone", Name: "Sintel", BaseURL: "http://127.0.0.1:1"},
			func(int64) ([]byte, error) { return nil, nil }); err != nil {
			t.Fatal(err)
		}
		if _, err := st.CreateAlertChannel(ctx, store.AlertChannel{Type: "webhook", Name: "Hook", Settings: []byte("{}"),
			Rules: []string{"down"}, Enabled: true, Tested: true}, func(id int64) ([]byte, error) {
			return alert.SealSecrets(box, id, alert.Secrets{"url": hook.URL})
		}); err != nil {
			t.Fatal(err)
		}
		rules := alert.DefaultRules()
		rules.DownMinutes = 0
		body, _ := json.Marshal(rules)
		if err := st.SetAlertRules(ctx, body); err != nil {
			t.Fatal(err)
		}
	}
	firing := func() []store.AlertState {
		t.Helper()
		var rows []store.AlertState
		withStore(t, filepath.Join(dir, "observarr.db"), func(st *store.Store) {
			var err error
			if rows, err = st.AlertStates(ctx); err != nil {
				t.Fatal(err)
			}
		})
		return rows
	}
	withStore(t, filepath.Join(dir, "observarr.db"), seed)

	logs := &lockedBuffer{}
	stop := startServe(t, cfg, logs)
	select {
	case <-sent:
	case <-time.After(30 * time.Second):
	}
	stop()
	if received.Load() != 1 {
		t.Fatalf("%d messages on the first start, want 1; log:\n%s", received.Load(), logs)
	}
	before := firing()
	if len(before) != 1 {
		t.Fatalf("saved alerts = %+v", before)
	}

	for range 2 {
		stop = startServe(t, cfg, logs)
		// The service is checked and the alerts evaluated within a second or two of a start: a message sent
		// again would go out by then.
		time.Sleep(3 * time.Second)
		stop()
		if n := received.Load(); n != 1 {
			t.Fatalf("%d messages after a restart, want none new; log:\n%s", n-1, logs)
		}
		if after := firing(); len(after) != 1 || !after[0].Since.Equal(before[0].Since) {
			t.Fatalf("saved alerts after a restart = %+v, want since %v kept", after, before[0].Since)
		}
	}
}

// withStore opens the database at path for f, as Observarr is not running.
func withStore(t *testing.T, path string, f func(*store.Store)) {
	t.Helper()
	st, err := store.Open(context.Background(), path, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	f(st)
}

// startServe runs Observarr on cfg and returns a function that stops it and waits until it has.
func startServe(t *testing.T, cfg config.Config, logs io.Writer) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, cancel, cfg, slog.New(slog.NewTextHandler(logs, nil))) }()
	return func() {
		t.Helper()
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("observarr stopped with %v", err)
		}
	}
}
