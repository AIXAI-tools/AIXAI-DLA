//go:build windows

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func inPageTestConfig(parallel int, chunkSize int64) inPageFetchConfig {
	return inPageFetchConfig{parallel: parallel, chunkSize: chunkSize, slots: make(chan struct{}, inPageMaxInFlight)}
}

func TestInPageTrackReassemblesOutOfOrder(t *testing.T) {
	a := &app{appShared: &appShared{}}
	a.closing.Store(true)
	data := []byte("abcdefghijklmn")
	path := filepath.Join(t.TempDir(), "track.part")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	lastWritten := make(chan struct{})
	cfg := inPageTestConfig(3, 4)
	total, err := a.writeInPageTrack(ctx, cfg, inPageTrack{expectedTotal: int64(len(data)), partPath: path}, func(ctx context.Context, start, end, index int64) (inPageChunkResult, []byte, error) {
		switch start {
		case 0:
			// An inaccessible Content-Range on the first response uses expectedTotal.
			return inPageChunkResult{Status: 206}, data[:end+1], nil
		case 4:
			// Wait for a higher-offset write, then return a shorter server range.
			ticker := time.NewTicker(time.Millisecond)
			defer ticker.Stop()
			for {
				onDisk, _ := os.ReadFile(path)
				if len(onDisk) == len(data) && bytes.Equal(onDisk[12:], data[12:]) {
					close(lastWritten)
					break
				}
				select {
				case <-ticker.C:
				case <-ctx.Done():
					return inPageChunkResult{}, nil, ctx.Err()
				}
			}
			end = 5
		case 8:
			// An expanded range must not overlap another worker's write.
			end = 12
		}
		return inPageChunkResult{Status: 206, ContentRange: fmt.Sprintf("bytes %d-%d/%d", start, end, len(data))}, data[start : end+1], nil
	})
	if err != nil || total != int64(len(data)) {
		t.Fatalf("writeInPageTrack returned %d, %v", total, err)
	}
	select {
	case <-lastWritten:
	default:
		t.Fatal("higher offset was never written before the earlier chunk completed")
	}
	got, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("track = %q, %v; want %q", got, err, data)
	}
}

func TestInPageTrackFullResponse(t *testing.T) {
	a := &app{appShared: &appShared{}}
	data := []byte("full response")
	path := filepath.Join(t.TempDir(), "track.part")
	calls := 0
	gotSize, err := a.writeInPageTrack(context.Background(), inPageTestConfig(4, 4), inPageTrack{partPath: path, label: "媒體檔"}, func(_ context.Context, start, end, index int64) (inPageChunkResult, []byte, error) {
		calls++
		if start != 0 || end != 3 || index != 1 {
			t.Fatalf("unexpected request: %d-%d, chunk %d", start, end, index)
		}
		return inPageChunkResult{Status: 200}, data, nil
	})
	got, readErr := os.ReadFile(path)
	if err != nil || readErr != nil || calls != 1 || gotSize != int64(len(data)) || !bytes.Equal(got, data) {
		t.Fatalf("full response: %q, size=%d calls=%d writeErr=%v readErr=%v", got, gotSize, calls, err, readErr)
	}
	log := a.sessionLogText()
	if strings.Count(log, "[download] 頁面內下載媒體檔完成") != 1 || !strings.Contains(log, "秒，") || !strings.Contains(log, "MiB/s") || !strings.Contains(log, "[download] 100%") {
		t.Fatalf("unexpected completion log: %q", log)
	}
}

func TestInPageTrackCancelsWorkers(t *testing.T) {
	failure := errors.New("chunk failed")
	for _, tc := range []struct {
		name      string
		failChunk bool
		stopFlag  bool
		want      error
	}{
		{name: "chunk failure", failChunk: true, want: failure},
		{name: "caller cancellation", want: errStopped},
		{name: "stop requested", stopFlag: true, want: errStopped},
	} {
		t.Run(tc.name, func(t *testing.T) {
			baseline := runtime.NumGoroutine()
			for range 3 {
				a := &app{appShared: &appShared{}}
				a.closing.Store(true)
				path := filepath.Join(t.TempDir(), "track.part")
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				started := make(chan struct{}, 3)
				failNow := make(chan struct{})
				done := make(chan error, 1)
				var active, cancelled atomic.Int32
				go func() {
					_, err := a.writeInPageTrack(ctx, inPageTestConfig(3, 4), inPageTrack{expectedTotal: 20, partPath: path}, func(ctx context.Context, start, end, _ int64) (inPageChunkResult, []byte, error) {
						if start == 0 {
							return inPageChunkResult{Status: 206}, make([]byte, end+1), nil
						}
						active.Add(1)
						defer active.Add(-1)
						started <- struct{}{}
						if tc.failChunk && start == 4 {
							select {
							case <-failNow:
								return inPageChunkResult{}, nil, failure
							case <-ctx.Done():
							}
						}
						<-ctx.Done()
						cancelled.Add(1)
						return inPageChunkResult{}, nil, ctx.Err()
					})
					done <- err
				}()
				for range 3 {
					select {
					case <-started:
					case <-ctx.Done():
						t.Fatal("workers did not start before the deadline")
					}
				}
				switch {
				case tc.failChunk:
					close(failNow)
				case tc.stopFlag:
					a.stopRequested.Store(true)
				default:
					cancel()
				}
				select {
				case err := <-done:
					if !errors.Is(err, tc.want) {
						t.Fatalf("writeInPageTrack returned %v; want %v", err, tc.want)
					}
				case <-time.After(time.Second):
					t.Fatal("workers did not return promptly")
				}
				wantCancelled := int32(3)
				if tc.failChunk {
					wantCancelled--
				}
				if active.Load() != 0 || cancelled.Load() != wantCancelled {
					t.Fatalf("active=%d cancelled=%d, want 0 and %d", active.Load(), cancelled.Load(), wantCancelled)
				}
				cancel()
			}
			if now := runtime.NumGoroutine(); now > baseline+1 {
				t.Fatalf("goroutines increased from %d to %d", baseline, now)
			}
		})
	}
}

func TestInPageTracksShareRequestLimit(t *testing.T) {
	a := &app{appShared: &appShared{}}
	a.closing.Store(true)
	cfg := inPageTestConfig(4, 4)
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var totalActive, peak atomic.Int32
	var trackActive [2]atomic.Int32
	var releaseOnce sync.Once
	release := make(chan struct{})
	err := runInPageWorkers(ctx, 2, func(ctx context.Context, track int) error {
		path := filepath.Join(dir, fmt.Sprintf("%d.part", track))
		_, err := a.writeInPageTrack(ctx, cfg, inPageTrack{expectedTotal: 24, partPath: path}, func(ctx context.Context, start, end, _ int64) (inPageChunkResult, []byte, error) {
			if start != 0 {
				trackCount := trackActive[track].Add(1)
				defer trackActive[track].Add(-1)
				active := totalActive.Add(1)
				defer totalActive.Add(-1)
				for k := peak.Load(); active > k && !peak.CompareAndSwap(k, active); k = peak.Load() {
				}
				if trackCount > 4 || active > inPageMaxInFlight {
					return inPageChunkResult{}, nil, fmt.Errorf("parallel limit exceeded: track=%d total=%d", trackCount, active)
				}
				if active == inPageMaxInFlight {
					releaseOnce.Do(func() { close(release) })
				}
				select {
				case <-ctx.Done():
					return inPageChunkResult{}, nil, ctx.Err()
				case <-release:
				}
			}
			return inPageChunkResult{Status: 206}, make([]byte, end-start+1), nil
		})
		return err
	})
	if err != nil || peak.Load() != inPageMaxInFlight {
		t.Fatalf("pair returned %v, peak=%d; want %d", err, peak.Load(), inPageMaxInFlight)
	}
}

func TestInPageFetchEnvironment(t *testing.T) {
	for _, tc := range []struct {
		name, parallel, chunk string
		wantParallel, wantMiB int
	}{
		{"default", "", "", 4, 8},
		{"invalid", "many", "2.5", 4, 8},
		{"override", " 2 ", "5", 2, 5},
		{"minimum", "0", "-20", 1, 1},
		{"maximum", "100", "40", 6, 12},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AIXAI_TEST_INPAGE_PARALLEL", tc.parallel)
			t.Setenv("AIXAI_TEST_INPAGE_CHUNK_MIB", tc.chunk)
			cfg := newInPageFetchConfig()
			if cfg.parallel != tc.wantParallel || cfg.chunkSize != int64(tc.wantMiB)*inPageMiB || cap(cfg.slots) != 6 {
				t.Fatalf("parallel=%d chunkBytes=%d slots=%d", cfg.parallel, cfg.chunkSize, cap(cfg.slots))
			}
		})
	}
}

func TestInPageFetchExpressionUsesNativeBase64(t *testing.T) {
	expr, err := buildInPageFetchExpr("https://media.example/track", 32, 63, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, token := range []string{"Range: 'bytes=32-63'", "opts.credentials = 'include'", "AbortController", "readAsDataURL(new Blob([buf]))", "JSON.stringify({ status, contentRange: cr, contentLength: cl, contentType: ct, size:", "b64: dataURL.slice", "buf.byteLength > maxBytes"} {
		if !strings.Contains(expr, token) {
			t.Errorf("expression missing %q", token)
		}
	}
	for _, token := range []string{"btoa(", "String.fromCharCode"} {
		if strings.Contains(expr, token) {
			t.Errorf("expression still contains %q", token)
		}
	}
}

func stubInPageCDP(t *testing.T, reply func(string) *cdpWireMessage) *cdpBrowser {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	b := &cdpBrowser{conn: &cdpPipe{w: w}, readerDone: make(chan struct{}), pending: make(map[int]chan cdpWireMessage)}
	go func() {
		defer close(b.readerDone)
		reader := bufio.NewReader(r)
		for {
			wire, err := reader.ReadBytes(0)
			if err != nil {
				return
			}
			var cmd cdpWireMessage
			if err := json.Unmarshal(wire[:len(wire)-1], &cmd); err != nil {
				t.Error(err)
				return
			}
			if cmd.Method != "Runtime.evaluate" {
				t.Errorf("received unexpected command %q", cmd.Method)
			}
			if response := reply(cdpString(cmd.Params, "expression")); response != nil {
				b.idMu.Lock()
				ch := b.pending[cmd.ID]
				delete(b.pending, cmd.ID)
				b.idMu.Unlock()
				if ch != nil {
					ch <- *response
				}
			}
		}
	}()
	t.Cleanup(func() {
		_ = w.Close()
		<-b.readerDone
		_ = r.Close()
	})
	return b
}

func TestInPageChunkRetriesNavigationAndKeepsCredentials(t *testing.T) {
	a := &app{appShared: &appShared{}}
	a.closing.Store(true)
	var calls atomic.Int32
	b := stubInPageCDP(t, func(expr string) *cdpWireMessage {
		call := calls.Add(1)
		if got := strings.Contains(expr, "if (true) opts.credentials"); got != (call >= 3) {
			t.Errorf("credentials flag on request %d = %t", call, got)
		}
		value := `{"status":206,"size":1,"b64":"YQ=="}`
		switch call {
		case 1:
			return &cdpWireMessage{Error: map[string]interface{}{"message": "Inspected target navigated or closed"}}
		case 2:
			value = `{"status":403}`
		}
		return &cdpWireMessage{Result: map[string]interface{}{"result": map[string]interface{}{"value": value}}}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	var useCreds atomic.Bool
	for i := int64(0); i < 2; i++ {
		_, data, err := a.fetchChunkWithRetry(ctx, b, "https://media.example/track", i, i, i+1, &useCreds)
		if err != nil || string(data) != "a" {
			t.Fatalf("chunk %d = %q, %v", i, data, err)
		}
	}
	if calls.Load() != 4 || !useCreds.Load() {
		t.Fatalf("calls=%d useCreds=%t", calls.Load(), useCreds.Load())
	}
}

func TestInPageChunkCancelsPageFetch(t *testing.T) {
	a := &app{appShared: &appShared{}}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var requestID string
	var abortSent atomic.Bool
	b := stubInPageCDP(t, func(expr string) *cdpWireMessage {
		if requestID == "" {
			_, suffix, ok := strings.Cut(expr, "})(")
			if !ok || !strings.HasSuffix(suffix, ")") {
				t.Error("missing request ID in page expression")
			}
			requestID = strings.TrimSuffix(suffix, ")")
			cancel()
			return nil
		}
		abortSent.Store(expr == "globalThis.__aixaiInPageRequests?.get("+requestID+")?.abort()")
		return &cdpWireMessage{}
	})
	_, _, err := a.fetchChunkInPage(ctx, b, "https://media.example/track", 0, 3, false)
	b.idMu.Lock()
	pending := len(b.pending)
	b.idMu.Unlock()
	if !errors.Is(err, errStopped) || !abortSent.Load() || pending != 0 {
		t.Fatalf("error=%v browser abort=%t pending CDP commands=%d", err, abortSent.Load(), pending)
	}
}
