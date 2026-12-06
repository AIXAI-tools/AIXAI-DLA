//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	inPageMiB             = 1 << 20
	inPageDefaultParallel = 4
	inPageMaxInFlight     = 6
	inPageMaxChunkMiB     = 12
)

type inPageFetchConfig struct {
	parallel  int
	chunkSize int64
	slots     chan struct{}
}

func newInPageFetchConfig() inPageFetchConfig {
	return inPageFetchConfig{
		parallel:  inPageEnvInt("AIXAI_TEST_INPAGE_PARALLEL", inPageDefaultParallel, inPageMaxInFlight),
		chunkSize: int64(inPageEnvInt("AIXAI_TEST_INPAGE_CHUNK_MIB", dashFetchChunkSize/inPageMiB, inPageMaxChunkMiB)) * inPageMiB,
		slots:     make(chan struct{}, inPageMaxInFlight),
	}
}

func inPageEnvInt(name string, fallback, upper int) int {
	n, err := strconv.Atoi(strings.TrimSpace(os.Getenv(name)))
	if err != nil {
		return fallback
	}
	return min(max(n, 1), upper)
}

func minInPageBytes(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

// waitInPageSettled gives redirects a short window to finish. Pages that keep
// loading can still proceed after the deadline and use the existing retries.
func (a *app) waitInPageSettled(ctx context.Context, b *cdpBrowser) error {
	if a.isDownloadStopped(ctx) {
		return errStopped
	}
	waitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()
	var previous string
	var observedAt time.Time
	for waitCtx.Err() == nil {
		if a.isDownloadStopped(ctx) {
			return errStopped
		}
		if b == nil || !b.alive() {
			return errors.New("瀏覽器已關閉")
		}
		url, err := b.evalPromise(waitCtx, `document.readyState === 'complete' && location.href !== 'about:blank' ? location.href : ''`, 300*time.Millisecond)
		now := time.Now()
		if err != nil || url == "" {
			previous = ""
		} else if previous != url {
			previous, observedAt = url, now
		} else if now.Sub(observedAt) >= 150*time.Millisecond {
			break
		}
		select {
		case <-waitCtx.Done():
		case <-ticker.C:
		}
	}
	if a.isDownloadStopped(ctx) {
		return errStopped
	}
	return nil
}

type inPageTrack struct {
	url           string
	expectedTotal int64
	partPath      string
	label         string
}

type inPageChunkFetcher func(context.Context, int64, int64, int64) (inPageChunkResult, []byte, error)

func (a *app) fetchTrackInPage(ctx context.Context, b *cdpBrowser, rawURL string, expectedTotal int64, partPath, label string) (int64, error) {
	if err := a.waitInPageSettled(ctx, b); err != nil {
		return 0, err
	}
	return a.fetchInPageTrack(ctx, b, newInPageFetchConfig(), inPageTrack{rawURL, expectedTotal, partPath, label})
}

func (a *app) fetchDASHTracksInPage(ctx context.Context, b *cdpBrowser, mode int, video, audio inPageTrack) error {
	if err := a.waitInPageSettled(ctx, b); err != nil {
		return err
	}
	cfg := newInPageFetchConfig()
	if mode == 1 {
		_, err := a.fetchInPageTrack(ctx, b, cfg, audio)
		return err
	}
	tracks := [...]inPageTrack{video, audio}
	err := runInPageWorkers(ctx, len(tracks), func(ctx context.Context, worker int) error {
		_, err := a.fetchInPageTrack(ctx, b, cfg, tracks[worker])
		return err
	})
	if a.isDownloadStopped(ctx) {
		return errStopped
	}
	return err
}

func (a *app) fetchInPageTrack(ctx context.Context, b *cdpBrowser, cfg inPageFetchConfig, track inPageTrack) (int64, error) {
	var useCreds atomic.Bool
	return a.writeInPageTrack(ctx, cfg, track, func(ctx context.Context, start, end, index int64) (inPageChunkResult, []byte, error) {
		return a.fetchChunkWithRetry(ctx, b, track.url, start, end, index, &useCreds)
	})
}

func (cfg inPageFetchConfig) limit(fetch inPageChunkFetcher) inPageChunkFetcher {
	return func(ctx context.Context, start, end, index int64) (inPageChunkResult, []byte, error) {
		select {
		case cfg.slots <- struct{}{}:
			defer func() { <-cfg.slots }()
		case <-ctx.Done():
			return inPageChunkResult{}, nil, errStopped
		}
		if ctx.Err() != nil {
			return inPageChunkResult{}, nil, errStopped
		}
		return fetch(ctx, start, end, index)
	}
}

// The stop flag is also checked while every worker is waiting on a reply.
func (a *app) inPageStopContext(parent context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(50 * time.Millisecond)
		defer ticker.Stop()
		for !a.isDownloadStopped(ctx) {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
		cancel()
	}()
	return ctx, func() {
		cancel()
		<-done
	}
}

func (a *app) writeInPageTrack(ctx context.Context, cfg inPageFetchConfig, track inPageTrack, fetch inPageChunkFetcher) (int64, error) {
	if a.isDownloadStopped(ctx) {
		return 0, errStopped
	}
	ctx, stop := a.inPageStopContext(ctx)
	defer stop()
	fetch = cfg.limit(fetch)
	if err := os.MkdirAll(filepath.Dir(track.partPath), 0755); err != nil {
		return 0, err
	}
	f, err := os.OpenFile(track.partPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		return 0, err
	}
	defer f.Close()

	firstSize := cfg.chunkSize
	if track.expectedTotal > 0 {
		firstSize = minInPageBytes(firstSize, track.expectedTotal)
	}
	startTime := time.Now()
	res, data, err := fetch(ctx, 0, firstSize-1, 1)
	if a.isDownloadStopped(ctx) {
		return 0, errStopped
	}
	if err != nil {
		return 0, err
	}
	total := int64(len(data))
	if res.Status != 200 {
		if crStart, crEnd, crTotal, ok := parseContentRange(res.ContentRange); ok {
			if crStart != 0 || int64(len(data)) != crEnd-crStart+1 {
				return 0, fmt.Errorf("首段範圍不符（%s，實際收到 %d bytes）", res.ContentRange, len(data))
			}
			total = crTotal
		} else if track.expectedTotal > 0 && len(data) > 0 && int64(len(data)) <= track.expectedTotal {
			total = track.expectedTotal
		} else {
			return 0, errors.New("伺服器未回傳檔案總大小（缺少有效的 Content-Range）")
		}
		if track.label != "" {
			a.postLog(fmt.Sprintf("→ 頁面內下載%s（%s）…\r\n", track.label, formatMiB(float64(total))))
		}
	}
	if _, err := f.WriteAt(data, 0); err != nil {
		return 0, err
	}
	firstBytes := int64(len(data))
	if res.Status != 200 {
		progress := a.inPageProgress(startTime, total)
		progress(firstBytes)
		if err := a.writeRemainingInPageChunks(ctx, f, cfg, firstBytes, total, fetch, progress); err != nil {
			return 0, err
		}
	}
	if a.isDownloadStopped(ctx) {
		return 0, errStopped
	}
	if err := f.Close(); err != nil {
		return 0, err
	}
	a.postLog(fmt.Sprintf("[download] 100%% of %s\r\n", formatMiB(float64(total))))
	elapsed := time.Since(startTime).Seconds()
	speed := 0.0
	if elapsed > 0 {
		speed = float64(total) / inPageMiB / elapsed
	}
	a.postLog(fmt.Sprintf("[download] 頁面內下載%s完成（%.2f MiB，%.2f 秒，%.2f MiB/s）\r\n",
		track.label, float64(total)/inPageMiB, elapsed, speed))
	return total, nil
}

func (a *app) writeRemainingInPageChunks(ctx context.Context, dst io.WriterAt, cfg inPageFetchConfig, offset, total int64, fetch inPageChunkFetcher, progress func(int64)) error {
	if offset == total {
		return nil
	}
	var mu sync.Mutex
	next, index := offset, int64(2)
	workers := int(minInPageBytes(int64(cfg.parallel), 1+(total-offset-1)/cfg.chunkSize))
	err := runInPageWorkers(ctx, workers, func(ctx context.Context, _ int) error {
		for !a.isDownloadStopped(ctx) {
			mu.Lock()
			if next == total {
				mu.Unlock()
				return nil
			}
			start, chunkIndex := next, index
			next += minInPageBytes(cfg.chunkSize, total-next)
			end := next - 1
			index++
			mu.Unlock()

			for start <= end && !a.isDownloadStopped(ctx) {
				res, data, err := fetch(ctx, start, end, chunkIndex)
				if err != nil {
					return err
				}
				if a.isDownloadStopped(ctx) {
					return errStopped
				}
				if res.Status != 206 {
					return fmt.Errorf("第 %d 段回傳非分段狀態碼 HTTP %d", chunkIndex, res.Status)
				}
				remaining := end - start + 1
				if crStart, crEnd, crTotal, ok := parseContentRange(res.ContentRange); ok {
					if crStart != start || crTotal != total || int64(len(data)) != crEnd-crStart+1 {
						return fmt.Errorf("第 %d 段範圍不符（%s，實際收到 %d bytes）", chunkIndex, res.ContentRange, len(data))
					}
					// A server may return a shorter range or extend beyond this
					// worker's assigned range. Fill gaps and avoid overlapping writes.
					data = data[:minInPageBytes(int64(len(data)), remaining)]
				} else if int64(len(data)) != remaining {
					return fmt.Errorf("第 %d 段資料不完整（收到 %d/%d bytes）", chunkIndex, len(data), remaining)
				}
				if _, err := dst.WriteAt(data, start); err != nil {
					return err
				}
				start += int64(len(data))
				progress(int64(len(data)))
			}
		}
		return errStopped
	})
	if a.isDownloadStopped(ctx) {
		return errStopped
	}
	return err
}

func runInPageWorkers(ctx context.Context, count int, work func(context.Context, int) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var workers sync.WaitGroup
	for worker := range count {
		workers.Go(func() {
			if err := work(ctx, worker); err != nil {
				cancel(err)
			}
		})
	}
	workers.Wait()
	return context.Cause(ctx)
}

func (a *app) inPageProgress(startTime time.Time, total int64) func(int64) {
	var mu sync.Mutex
	var written int64
	lastLog := startTime
	return func(n int64) {
		mu.Lock()
		defer mu.Unlock()
		written += n
		now := time.Now()
		if now.Sub(lastLog) < time.Second && written < total {
			return
		}
		lastLog = now
		elapsed := now.Sub(startTime).Seconds()
		speed := 0.0
		if elapsed > 0 {
			speed = float64(written) / elapsed
		}
		eta := "--:--"
		if speed > 0 && written < total {
			secs := int64(float64(total-written) / speed)
			eta = fmt.Sprintf("%02d:%02d", secs/60, secs%60)
			if secs >= 3600 {
				eta = fmt.Sprintf("%d:%02d:%02d", secs/3600, secs%3600/60, secs%60)
			}
		}
		a.postLog(fmt.Sprintf("[download] %5.1f%% of %s at %s/s ETA %s\r\n", float64(written)*100/float64(total), formatMiB(float64(total)), formatMiB(speed), eta))
	}
}
