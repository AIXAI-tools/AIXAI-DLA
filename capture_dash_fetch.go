//go:build windows

package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"
	"time"
)

// buildInPageFetchExpr builds the async JS expression that fetches one byte
// range inside the page context. Invoke it with a request ID to get the JSON result.
func buildInPageFetchExpr(rawURL string, start, end int64, withCredentials bool) (string, error) {
	u := strings.TrimSpace(rawURL)
	if u == "" {
		return "", errors.New("空的媒體網址")
	}
	if start < 0 || end < start {
		return "", fmt.Errorf("無效的位元組範圍：%d-%d", start, end)
	}
	quotedURL, err := json.Marshal(u)
	if err != nil {
		return "", err
	}
	allowFull := start == 0
	return fmt.Sprintf(`(async (requestID) => {
  const u = %s;
  const opts = { headers: { Range: 'bytes=%d-%d' } };
  if (%t) opts.credentials = 'include';
  const requests = globalThis.__aixaiInPageRequests ??= new Map();
  const controller = new AbortController();
  opts.signal = controller.signal;
  requests.set(requestID, controller);
  const timer = setTimeout(() => controller.abort(), %d);
  try {
    const res = await fetch(u, opts);
    const status = res.status;
    const cr = res.headers.get('content-range') || '';
    const cl = Number(res.headers.get('content-length') || '0') || 0;
    const ct = res.headers.get('content-type') || '';
    const maxBytes = %d;
    if (status !== 206) {
      const allowFull = status === 200 && %t && cl > 0 && cl <= maxBytes;
      if (!allowFull) {
        try { if (res.body && res.body.cancel) await res.body.cancel(); } catch (e) {}
        return JSON.stringify({ status, contentRange: cr, contentLength: cl, contentType: ct });
      }
    }
    if (cl > maxBytes) throw new Error('分段資料超過安全上限');
    const buf = await res.arrayBuffer();
    if (buf.byteLength > maxBytes) throw new Error('分段資料超過安全上限');
    controller.signal.throwIfAborted();
    const dataURL = await new Promise((resolve, reject) => {
      const reader = new FileReader();
      reader.onload = () => resolve(reader.result);
      reader.onerror = () => reject(reader.error);
      reader.onabort = () => reject(controller.signal.reason);
      controller.signal.addEventListener('abort', () => reader.abort(), { once: true });
      reader.readAsDataURL(new Blob([buf]));
    });
    return JSON.stringify({ status, contentRange: cr, contentLength: cl, contentType: ct, size: buf.byteLength, b64: dataURL.slice(dataURL.indexOf(',') + 1) });
  } finally {
    clearTimeout(timer);
    controller.abort();
    requests.delete(requestID);
  }
})`, string(quotedURL), start, end, withCredentials, (dashChunkTimeout - time.Second).Milliseconds(), dashMaxSingle200Bytes, allowFull), nil
}

var inPageRequestID atomic.Uint64

type inPageChunkResult struct {
	Status        int    `json:"status"`
	ContentRange  string `json:"contentRange"`
	ContentLength int64  `json:"contentLength"`
	ContentType   string `json:"contentType"`
	Size          int    `json:"size"`
	B64           string `json:"b64"`
}

func (b *cdpBrowser) evalPromise(ctx context.Context, expr string, timeout time.Duration) (string, error) {
	reply, err := b.pageCallContext(ctx, "Runtime.evaluate", map[string]interface{}{
		"expression":    expr,
		"awaitPromise":  true,
		"returnByValue": true,
	}, timeout)
	if err != nil {
		return "", err
	}
	if exc, ok := reply.Result["exceptionDetails"].(map[string]interface{}); ok {
		msg := cdpString(exc, "text")
		if exObj, ok := exc["exception"].(map[string]interface{}); ok {
			if desc := cdpString(exObj, "description"); desc != "" {
				msg = desc
			}
		}
		if msg == "" {
			msg = "頁面腳本執行失敗"
		}
		return "", errors.New(msg)
	}
	res, _ := reply.Result["result"].(map[string]interface{})
	return cdpString(res, "value"), nil
}

func (b *cdpBrowser) pausePageVideos(ctx context.Context) {
	if b == nil || !b.alive() {
		return
	}
	_, _ = b.evalPromise(ctx, `(() => {
  try {
    document.querySelectorAll('video,audio').forEach(el => {
      try { el.pause(); } catch (e) {}
    });
  } catch (e) {}
  return 'ok';
})()`, 5*time.Second)
}

func (a *app) isDownloadStopped(ctx context.Context) bool {
	return a.stopRequested.Load() || (ctx != nil && ctx.Err() != nil)
}

func (a *app) fetchChunkInPage(ctx context.Context, b *cdpBrowser, rawURL string, start, end int64, withCredentials bool) (inPageChunkResult, []byte, error) {
	if a.isDownloadStopped(ctx) {
		return inPageChunkResult{}, nil, errStopped
	}
	if b == nil || !b.alive() {
		return inPageChunkResult{}, nil, errors.New("瀏覽器已關閉")
	}
	expr, err := buildInPageFetchExpr(rawURL, start, end, withCredentials)
	if err != nil {
		return inPageChunkResult{}, nil, err
	}
	id := fmt.Sprintf("'%d'", inPageRequestID.Add(1))
	raw, err := b.evalPromise(ctx, expr+"("+id+")", dashChunkTimeout)
	if err != nil {
		if a.isDownloadStopped(ctx) {
			// Cancelling the CDP wait alone does not cancel the page's fetch.
			if b.alive() {
				abortCtx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
				defer cancel()
				_, _ = b.pageCallContext(abortCtx, "Runtime.evaluate", map[string]interface{}{
					"expression": "globalThis.__aixaiInPageRequests?.get(" + id + ")?.abort()",
				}, 250*time.Millisecond)
			}
			return inPageChunkResult{}, nil, errStopped
		}
		return inPageChunkResult{}, nil, err
	}
	var res inPageChunkResult
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		return inPageChunkResult{}, nil, fmt.Errorf("解析頁面回應失敗：%w", err)
	}
	if res.B64 == "" {
		return res, nil, nil
	}
	data, err := base64.StdEncoding.DecodeString(res.B64)
	res.B64 = ""
	if err != nil {
		return res, nil, fmt.Errorf("解碼分段資料失敗：%w", err)
	}
	if res.Size > 0 && len(data) != res.Size {
		return res, nil, fmt.Errorf("分段長度不符（收到 %d，預期 %d）", len(data), res.Size)
	}
	return res, data, nil
}

func (a *app) fetchChunkWithRetry(ctx context.Context, b *cdpBrowser, rawURL string, start, end int64, chunkIndex int64, useCreds *atomic.Bool) (inPageChunkResult, []byte, error) {
	var lastErr error
	for try := 0; try < dashChunkMaxTries; try++ {
		if a.isDownloadStopped(ctx) {
			return inPageChunkResult{}, nil, errStopped
		}
		if try > 0 {
			delay := time.Duration(1<<uint(try-1)) * time.Second
			a.postLog(fmt.Sprintf("⚠ 第 %d 段下載失敗（%s），%d 秒後重試（%d/%d）。\r\n", chunkIndex, firstLine(lastErr.Error()), int(delay/time.Second), try+1, dashChunkMaxTries))
			select {
			case <-ctx.Done():
				return inPageChunkResult{}, nil, errStopped
			case <-b.readerDone:
				return inPageChunkResult{}, nil, errors.New("瀏覽器已關閉")
			case <-time.After(delay):
			}
		}
		usedCreds := useCreds.Load()
		res, data, err := a.fetchChunkInPage(ctx, b, rawURL, start, end, usedCreds)
		if err == nil && (res.Status == 401 || res.Status == 403) && !usedCreds {
			res2, data2, err2 := a.fetchChunkInPage(ctx, b, rawURL, start, end, true)
			if err2 == nil && (res2.Status == 206 || res2.Status == 200) {
				useCreds.Store(true)
				res, data, err = res2, data2, nil
			}
		}
		if err != nil {
			if errors.Is(err, errStopped) || !b.alive() {
				return inPageChunkResult{}, nil, err
			}
			// A navigation can replace the execution context while the browser is alive.
			lastErr = err
			continue
		}
		if res.Status == 206 || (res.Status == 200 && start == 0 && len(data) > 0) {
			return res, data, nil
		}
		if res.Status == 200 {
			return res, nil, errors.New("伺服器未支援分段範圍請求（回傳完整 HTTP 200 且超過安全上限）")
		}
		lastErr = fmt.Errorf("HTTP %d", res.Status)
	}
	return inPageChunkResult{}, nil, fmt.Errorf("第 %d 段下載失敗：%w", chunkIndex, lastErr)
}

// probeTrackFirstChunk fetches the leading 256 KiB of one .m4s track inside
// the page and probes it with ffprobe to identify video/audio role and dimensions.
func (a *app) probeTrackFirstChunk(ctx context.Context, b *cdpBrowser, t dashTrack) (dashTrack, error) {
	if a.isDownloadStopped(ctx) {
		return t, errStopped
	}
	probeEnd := int64(dashProbeChunkBytes) - 1
	if t.TotalBytes > 0 && probeEnd >= t.TotalBytes {
		probeEnd = t.TotalBytes - 1
	}
	var useCreds atomic.Bool
	res, data, err := a.fetchChunkWithRetry(ctx, b, t.URL, 0, probeEnd, 1, &useCreds)
	if err != nil {
		return t, err
	}
	if len(data) == 0 {
		return t, fmt.Errorf("首段探測未取得資料（HTTP %d）", res.Status)
	}
	tmp, err := os.CreateTemp("", "aixai-dash-probe-*.m4s")
	if err != nil {
		return t, err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return t, err
	}
	if err := tmp.Close(); err != nil {
		return t, err
	}
	info, err := a.probeMedia(ctx, tmpPath)
	if err != nil {
		return t, err
	}
	t.Role = dashRoleUnknown
	t.Width, t.Height = 0, 0
	switch {
	case info.HasVideo && !info.HasAudio:
		t.Role = dashRoleVideo
		t.Width, t.Height = info.Width, info.Height
	case !info.HasVideo && info.HasAudio:
		t.Role = dashRoleAudio
	}
	return t, nil
}

// refineDASHPairWithProbe probes every observed whole-file .m4s track (up to
// dashMaxProbeTracks) using its first 256 KiB and ffprobe, then picks the
// final video and audio pair without URL heuristics or size-based guessing.
func (a *app) refineDASHPairWithProbe(ctx context.Context, b *cdpBrowser, tracks []dashTrack, maxShortSide int) (video, audio dashTrack, fallbackSmallest bool, err error) {
	var list []dashTrack
	for _, t := range tracks {
		if isWholeFileDASHTrack(t) {
			t.Role = dashRoleUnknown
			t.Width, t.Height = 0, 0
			list = append(list, t)
		}
	}
	if len(list) == 0 {
		return dashTrack{}, dashTrack{}, false, errors.New("沒有可供探測的整檔分離式媒體軌")
	}
	sort.SliceStable(list, func(i, j int) bool {
		if !list[i].LastSeen.Equal(list[j].LastSeen) {
			return list[i].LastSeen.After(list[j].LastSeen)
		}
		return list[i].TotalBytes > list[j].TotalBytes
	})
	if len(list) > dashMaxProbeTracks {
		list = list[:dashMaxProbeTracks]
	}

	probed := make([]dashTrack, 0, len(list))
	var videoCount, audioCount int
	if err := a.waitInPageSettled(ctx, b); err != nil {
		return dashTrack{}, dashTrack{}, false, err
	}
	for _, t := range list {
		if a.isDownloadStopped(ctx) {
			return dashTrack{}, dashTrack{}, false, errStopped
		}
		pt, perr := a.probeTrackFirstChunk(ctx, b, t)
		if errors.Is(perr, errStopped) {
			return dashTrack{}, dashTrack{}, false, errStopped
		}
		if errors.Is(perr, errProbeUnavailable) {
			return dashTrack{}, dashTrack{}, false, errors.New("無法執行 ffprobe，無法辨識分離式媒體的影像與音訊軌")
		}
		if perr != nil {
			a.diagNote("探測分離式軌失敗：" + hostOnly(t.URL) + " — " + diagErrorText(perr))
			continue
		}
		if pt.Role == dashRoleVideo {
			videoCount++
		} else if pt.Role == dashRoleAudio {
			audioCount++
		}
		probed = append(probed, pt)
	}
	video, audio, fallbackSmallest, ok := selectDASHPair(probed, maxShortSide)
	if !ok {
		switch {
		case videoCount == 0 && audioCount == 0:
			return dashTrack{}, dashTrack{}, false, fmt.Errorf("探測 %d 條分離式媒體軌後，無法辨識出任何影像軌或音訊軌", len(list))
		case videoCount == 0:
			return dashTrack{}, dashTrack{}, false, fmt.Errorf("探測 %d 條分離式媒體軌後，只找到 %d 條音訊軌、缺少影像軌", len(list), audioCount)
		default:
			return dashTrack{}, dashTrack{}, false, fmt.Errorf("探測 %d 條分離式媒體軌後，只找到 %d 條影像軌、缺少音訊軌", len(list), videoCount)
		}
	}
	return video, audio, fallbackSmallest, nil
}

// mergeDASHFiles merges videoPath and audioPath with FFmpeg (-c copy) or
// converts audioPath to MP3 when mode == 1.
func (a *app) mergeDASHFiles(ctx context.Context, videoPath, audioPath, destPath string, mode int) error {
	if a.isDownloadStopped(ctx) {
		return errStopped
	}
	removeYtDlpLeftovers(destPath)
	args := dashMergeFFmpegArgs(videoPath, audioPath, destPath, mode)
	if err := a.runExternalCommand(ctx, a.ffmpegPath, args, "FFmpeg"); err != nil {
		return err
	}
	if !validFile(destPath, 1024) {
		return errors.New("FFmpeg 合併完成但沒有產生有效媒體檔")
	}
	return nil
}

func (a *app) downloadDASHPairInPage(ctx context.Context, sess *captureSession, rawURL string, c browserMediaCandidate, mode int, output string) error {
	if mode == 3 {
		a.postLog(fmt.Sprintf("✓ 瀏覽器嗅探到 %s 媒體來源（主機：%s）。此模式無法可靠列出原網站的 yt-dlp 格式 ID。\r\n", c.Kind, hostOnly(c.URL)))
		return nil
	}
	if mode == 4 {
		return errors.New("瀏覽器嗅探得到的是實際媒體串流，不適用原網站的 yt-dlp 格式 ID；請改用最佳畫質或最高 720p")
	}
	if sess == nil || sess.b == nil || !sess.b.alive() {
		return errors.New("瀏覽器分頁已關閉，無法於頁面內下載分離式媒體")
	}
	if err := os.MkdirAll(output, 0755); err != nil {
		return err
	}

	b := sess.b
	b.pausePageVideos(ctx)

	tracks := c.DASHTracks
	if len(tracks) == 0 && c.URL != "" && c.AudioURL != "" {
		tracks = []dashTrack{
			{URL: c.URL, TotalBytes: c.ContentLength - c.AudioLength, PartialSeen: true},
			{URL: c.AudioURL, TotalBytes: c.AudioLength, PartialSeen: true},
		}
	}
	a.postStatus("狀態：正在辨識頁面的分離式影音軌…")
	video, audio, fallbackSmallest, err := a.refineDASHPairWithProbe(ctx, b, tracks, maxShortSideFor(mode))
	if err != nil {
		return err
	}
	if fallbackSmallest {
		if video.Width > 0 && video.Height > 0 {
			a.postLog(fmt.Sprintf("ℹ 720p 模式：頁面載入的影像軌短邊皆高於 %dp，改選面積最小的影像軌（%d×%d）。\r\n", maxShortSideFor(mode), video.Width, video.Height))
		} else {
			a.postLog(fmt.Sprintf("ℹ 720p 模式：頁面載入的影像軌短邊皆高於 %dp，改選面積最小的影像軌。\r\n", maxShortSideFor(mode)))
		}
	}

	base := a.capturedFileBase(rawURL, c, output)
	ext := ".mp4"
	if mode == 1 {
		ext = ".mp3"
	}
	dest := filepath.Join(output, base+ext)
	videoPart := dest + ".dash-video.part"
	audioPart := dest + ".dash-audio.part"
	videoTmp := dest + ".dash-video.m4s"
	audioTmp := dest + ".dash-audio.m4s"
	defer func() {
		_ = os.Remove(videoPart)
		_ = os.Remove(audioPart)
		_ = os.Remove(videoTmp)
		_ = os.Remove(audioTmp)
	}()

	a.postLog(fmt.Sprintf("→ 正在透過瀏覽器頁面內分段下載分離式影音串流（影像 %s、音訊 %s）。\r\n", formatMiB(float64(video.TotalBytes)), formatMiB(float64(audio.TotalBytes))))
	a.postStatus("狀態：正在透過瀏覽器頁面內分段下載…")
	a.diagNote(fmt.Sprintf("頁面內分離式下載：影像 %s（%d×%d，%s）、音訊 %s（%s）",
		hostOnly(video.URL), video.Width, video.Height, formatMiB(float64(video.TotalBytes)),
		hostOnly(audio.URL), formatMiB(float64(audio.TotalBytes))))

	if err := a.fetchDASHTracksInPage(ctx, b, mode,
		inPageTrack{video.URL, video.TotalBytes, videoPart, "影像軌"},
		inPageTrack{audio.URL, audio.TotalBytes, audioPart, "音訊軌"},
	); err != nil {
		return err
	}
	if mode != 1 {
		if err := os.Rename(videoPart, videoTmp); err != nil {
			return fmt.Errorf("暫存影像軌改名失敗：%w", err)
		}
	}
	if err := os.Rename(audioPart, audioTmp); err != nil {
		return fmt.Errorf("暫存音訊軌改名失敗：%w", err)
	}

	// Release the shared browser tab and semaphore before launching FFmpeg.
	sess.close()

	if mode == 1 {
		a.postLog("→ 正在使用 FFmpeg 轉出音訊檔…\r\n")
		a.postStatus("狀態：正在使用 FFmpeg 轉出音訊檔…")
	} else {
		a.postLog("→ 正在使用 FFmpeg 合併影像與音訊軌…\r\n")
		a.postStatus("狀態：正在使用 FFmpeg 合併影像與音訊軌…")
	}
	if err := a.mergeDASHFiles(ctx, videoTmp, audioTmp, dest, mode); err != nil {
		return err
	}
	a.postLog("✓ 頁面內分段下載並合併完成：" + dest + "\r\n")
	a.lastCaptureFile = dest
	a.lastCaptureStreams = []string{video.URL, audio.URL}
	a.noteOutput(dest)
	return nil
}

// openReadyPageSession acquires the shared capture browser, opens rawURL
// without enabling Runtime, waits until the document is ready, pauses page
// media elements, and transfers tab + semaphore ownership to captureSession.
func (a *app) openReadyPageSession(ctx context.Context, rawURL, cookieFile string) (*captureSession, error) {
	if a.isDownloadStopped(ctx) {
		return nil, errStopped
	}
	select {
	case a.captureSem <- struct{}{}:
	case <-ctx.Done():
		return nil, errStopped
	}
	released := false
	releaseSem := func() {
		if !released {
			released = true
			<-a.captureSem
		}
	}
	defer releaseSem()

	capture, err := newCDPCapture(a, ctx, rawURL, cookieFile)
	if err != nil {
		return nil, err
	}
	capture.docOnly = true
	if err := capture.preparePage(); err != nil {
		return nil, err
	}
	keepTab := false
	defer func() {
		if !keepTab {
			capture.b.setHandler(nil)
			if capture.b.alive() {
				capture.b.navigateBlank()
				if capture.b.visible {
					capture.b.hide()
				}
			}
		}
	}()

	if err := capture.navigate(); err != nil {
		return nil, err
	}
	ready := false
	deadline := time.Now().Add(dashSinglePageReady)
	for time.Now().Before(deadline) {
		if a.isDownloadStopped(ctx) {
			return nil, errStopped
		}
		if !capture.b.alive() {
			return nil, errors.New("瀏覽器已關閉")
		}
		state, evalErr := capture.b.evalPromise(ctx, `(location.href !== 'about:blank' && (document.readyState === 'interactive' || document.readyState === 'complete')) ? 'ready' : ''`, 3*time.Second)
		if evalErr == nil && state == "ready" {
			ready = true
			break
		}
		select {
		case <-ctx.Done():
			return nil, errStopped
		case <-time.After(300 * time.Millisecond):
		}
	}
	if !ready {
		if a.isDownloadStopped(ctx) {
			return nil, errStopped
		}
		if !capture.b.alive() {
			return nil, errors.New("瀏覽器已關閉")
		}
		navigated, evalErr := capture.b.evalPromise(ctx, `location.href !== 'about:blank' ? 'ok' : ''`, 3*time.Second)
		if evalErr != nil || navigated != "ok" {
			return nil, errors.New("瀏覽器未在時間內載入目標頁面")
		}
	}
	capture.b.pausePageVideos(ctx)
	keepTab = true
	released = true
	return &captureSession{
		b:       capture.b,
		release: func() { <-a.captureSem },
	}, nil
}

// downloadSingleCandidateInPage reopens rawURL in the shared capture browser
// (without enabling Runtime) and fetches a single direct media file in chunks.
func (a *app) downloadSingleCandidateInPage(ctx context.Context, rawURL, cookieFile string, c browserMediaCandidate, mode int, output string) error {
	if a.isDownloadStopped(ctx) {
		return errStopped
	}
	if err := os.MkdirAll(output, 0755); err != nil {
		return err
	}
	sess, err := a.openReadyPageSession(ctx, rawURL, cookieFile)
	if err != nil {
		return err
	}
	defer sess.close()

	base := a.capturedFileBase(rawURL, c, output)
	ext := capturedFileExt(c)
	if mode == 1 {
		ext = ".mp3"
	}
	dest := filepath.Join(output, base+ext)
	partPath := dest + ".inpage.part"
	defer os.Remove(partPath)

	a.postStatus("狀態：正在透過瀏覽器頁面內分段下載…")
	if _, err := a.fetchTrackInPage(ctx, sess.b, c.URL, c.ContentLength, partPath, "媒體檔"); err != nil {
		return err
	}
	sess.close()

	removeYtDlpLeftovers(dest)
	if mode == 1 {
		if err := a.mergeDASHFiles(ctx, "", partPath, dest, mode); err != nil {
			return err
		}
	} else {
		if err := os.Rename(partPath, dest); err != nil {
			return fmt.Errorf("完成檔案改名失敗：%w", err)
		}
		if !validFile(dest, 1024) {
			return errors.New("頁面內下載完成但檔案大小異常")
		}
	}
	a.postLog("✓ 頁面內分段下載完成：" + dest + "\r\n")
	a.lastCaptureFile = dest
	a.lastCaptureStreams = []string{c.URL, c.PlayedURL}
	a.noteOutput(dest)
	return nil
}
