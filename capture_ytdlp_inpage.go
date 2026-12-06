//go:build windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
)

const ytDlpInfoTimeout = 90 * time.Second

var ytDlpInvalidNameRE = regexp.MustCompile(`[<>:"/\\|?*\x00-\x1F]`)

// ytDlpFormatChoice holds one media stream URL and metadata reported by yt-dlp -J.
// HTTPHeaders is kept only for structural completeness and is never forwarded to
// in-page fetch (the browser supplies its own request headers).
type ytDlpFormatChoice struct {
	FormatID    string
	URL         string
	Ext         string
	VCodec      string
	ACodec      string
	Protocol    string
	Width       int
	Height      int
	Filesize    int64
	HTTPHeaders map[string]string
}

// ytDlpInPagePlan describes the stream URL(s) and output filename yt-dlp chose
// for a refused download so the capture browser can fetch them in-page.
type ytDlpInPagePlan struct {
	Video    ytDlpFormatChoice
	Audio    ytDlpFormatChoice
	Combined ytDlpFormatChoice
	Filename string
	Title    string
}

func (p ytDlpInPagePlan) isSplit() bool {
	return p.Video.URL != "" && p.Audio.URL != ""
}

func (p ytDlpInPagePlan) hasCombined() bool {
	return p.Combined.URL != ""
}

var (
	ytDlpInfoStripBoolFlags = map[string]bool{
		"--continue": true, "-c": true,
		"--part": true, "--no-part": true,
		"--write-pages": true,
		"--write-subs":  true, "--write-auto-subs": true, "--write-automatic-subs": true, "--all-subs": true,
		"--write-thumbnail": true, "--write-all-thumbnails": true,
		"--write-info-json": true, "--write-playlist-metafiles": true,
		"--write-description": true, "--write-comments": true, "--write-annotations": true, "--write-link": true,
		"--embed-subs": true, "--embed-thumbnail": true, "--embed-metadata": true, "--embed-chapters": true, "--embed-info-json": true,
		"--keep-video": true, "-k": true,
		"--no-simulate": true, "--force-overwrites": true, "--no-overwrites": true, "-w": true,
		"--newline": true, "--progress": true,
		"--yes-playlist": true, "--no-abort-on-error": true,
		"--dump-json": true, "-j": true, "--dump-single-json": true, "-J": true,
		"--skip-download": true, "--no-download": true,
		"-s": true, "--simulate": true,
		"--quiet": true, "-q": true, "--no-warnings": true,
		"--no-playlist": true, "--no-download-archive": true,
	}
	ytDlpInfoStripValueFlags = map[string]bool{
		"--retries": true, "-R": true,
		"--fragment-retries":     true,
		"--retry-sleep":          true,
		"--http-chunk-size":      true,
		"--concurrent-fragments": true, "-N": true,
		"--limit-rate": true, "-r": true,
		"--sleep-interval": true, "--max-sleep-interval": true,
		"--sleep-requests": true, "--sleep-subtitles": true,
		"--download-archive": true,
		"--print":            true, "-O": true,
		"--exec": true, "--exec-before-download": true,
		"--convert-subs": true, "--convert-thumbnails": true,
	}
	ytDlpInfoStripTwoValueFlags = map[string]bool{
		"--print-to-file": true,
	}
)

// buildYtDlpInfoArgs derives a single no-download JSON-info invocation from a
// refused download's arguments. Format selection, sorting, cookies, plugins,
// compatibility flags, and output path/template flags are preserved;
// download-only and side-file-writing flags are stripped.
func buildYtDlpInfoArgs(downloadArgs []string) ([]string, error) {
	if len(downloadArgs) == 0 {
		return nil, errors.New("缺少原下載參數")
	}
	rawURL := strings.TrimSpace(downloadArgs[len(downloadArgs)-1])
	if rawURL == "" || strings.HasPrefix(rawURL, "-") {
		return nil, errors.New("原下載參數缺少有效的目標網址")
	}
	opts := downloadArgs[:len(downloadArgs)-1]
	cleaned := make([]string, 0, len(opts)+8)
	for i := 0; i < len(opts); i++ {
		arg := opts[i]
		if arg == "--" {
			// Keep any trailing arguments before the final URL as-is.
			cleaned = append(cleaned, opts[i:]...)
			break
		}
		if ytDlpInfoStripBoolFlags[arg] {
			continue
		}
		if ytDlpInfoStripValueFlags[arg] {
			if i+1 < len(opts) {
				i++
			}
			continue
		}
		if ytDlpInfoStripTwoValueFlags[arg] {
			for skip := 0; skip < 2 && i+1 < len(opts); skip++ {
				i++
			}
			continue
		}
		if eq := strings.IndexByte(arg, '='); eq > 0 {
			flag := arg[:eq]
			if ytDlpInfoStripBoolFlags[flag] || ytDlpInfoStripValueFlags[flag] || ytDlpInfoStripTwoValueFlags[flag] {
				continue
			}
		}
		cleaned = append(cleaned, arg)
	}
	cleaned = append(cleaned, rawURL)
	return insertBeforeLast(
		cleaned,
		"--skip-download",
		"--simulate",
		"--dump-single-json",
		"--no-playlist",
		"--no-warnings",
		"--no-download-archive",
	), nil
}

type ytDlpRawFormat struct {
	FormatID       string                 `json:"format_id"`
	URL            string                 `json:"url"`
	Ext            string                 `json:"ext"`
	VCodec         string                 `json:"vcodec"`
	ACodec         string                 `json:"acodec"`
	VideoExt       string                 `json:"video_ext"`
	AudioExt       string                 `json:"audio_ext"`
	Protocol       string                 `json:"protocol"`
	Width          float64                `json:"width"`
	Height         float64                `json:"height"`
	Filesize       float64                `json:"filesize"`
	FilesizeApprox float64                `json:"filesize_approx"`
	HTTPHeaders    map[string]interface{} `json:"http_headers"`
}

type ytDlpRawDownload struct {
	ytDlpRawFormat
	Filename           string           `json:"filename"`
	UnderscoreFilename string           `json:"_filename"`
	RequestedFormats   []ytDlpRawFormat `json:"requested_formats"`
}

type ytDlpRawInfo struct {
	ytDlpRawDownload
	Type               string             `json:"_type"`
	Title              string             `json:"title"`
	RequestedDownloads []ytDlpRawDownload `json:"requested_downloads"`
	Entries            []ytDlpRawInfo     `json:"entries"`
}

func isPresentCodec(v string) bool {
	s := strings.TrimSpace(v)
	return s != "" && !strings.EqualFold(s, "none")
}

func isDirectHTTPMediaURL(rawURL, protocol string) bool {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return false
	}
	if isManifestURL(rawURL) {
		return false
	}
	p := strings.ToLower(strings.TrimSpace(protocol))
	for _, bad := range []string{"m3u8", "dash_segments", "f4m", "ism", "rtmp", "rtsp", "mms"} {
		if strings.Contains(p, bad) {
			return false
		}
	}
	return true
}

func convertRawFormat(f ytDlpRawFormat) ytDlpFormatChoice {
	size := int64(f.Filesize)
	if size <= 0 {
		size = int64(f.FilesizeApprox)
	}
	var headers map[string]string
	if len(f.HTTPHeaders) > 0 {
		headers = make(map[string]string, len(f.HTTPHeaders))
		for k, v := range f.HTTPHeaders {
			if s, ok := v.(string); ok {
				headers[k] = s
			}
		}
	}
	return ytDlpFormatChoice{
		FormatID:    strings.TrimSpace(f.FormatID),
		URL:         strings.TrimSpace(f.URL),
		Ext:         strings.ToLower(strings.TrimSpace(f.Ext)),
		VCodec:      strings.TrimSpace(f.VCodec),
		ACodec:      strings.TrimSpace(f.ACodec),
		Protocol:    strings.TrimSpace(f.Protocol),
		Width:       int(f.Width),
		Height:      int(f.Height),
		Filesize:    size,
		HTTPHeaders: headers,
	}
}

func extractJSONObject(data []byte) []byte {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] == '{' {
		return trimmed
	}
	// If any stray line appeared before the JSON object, pick the last JSON line.
	lines := bytes.Split(trimmed, []byte{'\n'})
	for i := len(lines) - 1; i >= 0; i-- {
		line := bytes.TrimSpace(lines[i])
		if len(line) > 0 && line[0] == '{' {
			return line
		}
	}
	return trimmed
}

// parseYtDlpInPagePlan reads yt-dlp's -J output and extracts the selected
// format URLs (split video+audio or single combined format) and output filename.
// Even when URL validation fails, Filename and Title are populated if present
// so the fallback path can still reuse yt-dlp's output file name.
func parseYtDlpInPagePlan(data []byte) (ytDlpInPagePlan, error) {
	payload := extractJSONObject(data)
	if len(payload) == 0 {
		return ytDlpInPagePlan{}, errors.New("yt-dlp 未回傳格式資訊")
	}
	var raw ytDlpRawInfo
	if err := json.Unmarshal(payload, &raw); err != nil {
		return ytDlpInPagePlan{}, fmt.Errorf("解析 yt-dlp 格式資訊失敗：%w", err)
	}
	if strings.EqualFold(raw.Type, "playlist") && len(raw.RequestedDownloads) == 0 && len(raw.RequestedFormats) == 0 && strings.TrimSpace(raw.URL) == "" {
		if len(raw.Entries) == 1 {
			raw = raw.Entries[0]
		} else {
			return ytDlpInPagePlan{}, errors.New("yt-dlp 回傳播放清單而非單一影片資訊")
		}
	}

	var plan ytDlpInPagePlan
	plan.Title = strings.TrimSpace(raw.Title)

	// Extract filename first (yt-dlp places it in requested_downloads[0] or at top level).
	var firstDL *ytDlpRawDownload
	if len(raw.RequestedDownloads) > 0 {
		firstDL = &raw.RequestedDownloads[0]
	}
	for _, candidate := range []string{
		func() string {
			if firstDL != nil {
				return firstDL.Filename
			}
			return ""
		}(),
		func() string {
			if firstDL != nil {
				return firstDL.UnderscoreFilename
			}
			return ""
		}(),
		raw.Filename,
		raw.UnderscoreFilename,
	} {
		if s := strings.TrimSpace(candidate); s != "" {
			plan.Filename = s
			break
		}
	}

	reqFormats := raw.RequestedFormats
	if len(reqFormats) == 0 && firstDL != nil && len(firstDL.RequestedFormats) > 0 {
		reqFormats = firstDL.RequestedFormats
	}
	if len(reqFormats) > 0 {
		if len(reqFormats) == 1 {
			c := convertRawFormat(reqFormats[0])
			if !isDirectHTTPMediaURL(c.URL, c.Protocol) {
				return plan, errors.New("yt-dlp 選用的格式沒有可用的直接媒體網址")
			}
			plan.Combined = c
			return plan, nil
		}
		for _, rf := range reqFormats {
			c := convertRawFormat(rf)
			if !isDirectHTTPMediaURL(c.URL, c.Protocol) {
				return plan, errors.New("yt-dlp 選用的分離式格式包含非直接媒體網址")
			}
			hasV := isPresentCodec(rf.VCodec) || (strings.TrimSpace(rf.VCodec) == "" && isPresentCodec(rf.VideoExt))
			hasA := isPresentCodec(rf.ACodec) || (strings.TrimSpace(rf.ACodec) == "" && isPresentCodec(rf.AudioExt))
			switch {
			case hasV && !hasA && plan.Video.URL == "":
				plan.Video = c
			case hasA && !hasV && plan.Audio.URL == "":
				plan.Audio = c
			}
		}
		if !plan.isSplit() {
			return plan, errors.New("yt-dlp 選用的分離式格式缺少完整的影像與音訊網址")
		}
		return plan, nil
	}

	// Single combined (or single-track) format.
	single := raw.ytDlpRawFormat
	if strings.TrimSpace(single.URL) == "" && firstDL != nil {
		single = firstDL.ytDlpRawFormat
	}
	c := convertRawFormat(single)
	if !isDirectHTTPMediaURL(c.URL, c.Protocol) {
		return plan, errors.New("yt-dlp 未回傳可用的媒體網址")
	}
	plan.Combined = c
	return plan, nil
}

// truncatePathUnits trims s on rune boundaries so its UTF-16 length fits limit.
func truncatePathUnits(s string, limit int) string {
	if limit <= 0 || pathUnits(s) <= limit {
		return s
	}
	var b strings.Builder
	used := 0
	for _, r := range s {
		n := len(utf16.Encode([]rune{r}))
		if used+n > limit {
			break
		}
		b.WriteRune(r)
		used += n
	}
	return strings.TrimRight(b.String(), " .")
}

// ytDlpFileBase turns yt-dlp's reported output path into a Windows-safe base
// name (without extension) sized to fit dir under MAX_PATH rules.
func ytDlpFileBase(ytFilename, dir string) string {
	s := strings.TrimSpace(ytFilename)
	if s == "" {
		return ""
	}
	base := filepath.Base(strings.ReplaceAll(s, "/", `\`))
	if base == "" || base == "." || base == `\` || base == ".." {
		return ""
	}
	if ext := filepath.Ext(base); ext != "" {
		base = strings.TrimSuffix(base, ext)
	}
	base = ytDlpInvalidNameRE.ReplaceAllString(base, "_")
	base = strings.Trim(base, " .")
	if base == "" {
		return ""
	}
	if reservedDeviceRE.MatchString(base) {
		base += "_"
	}
	limit := titleBudget(dir, 0) + pathIDReserve
	if pathUnits(base) > limit {
		base = truncatePathUnits(base, limit)
	}
	if base == "" {
		return ""
	}
	if reservedDeviceRE.MatchString(base) {
		base += "_"
	}
	return base
}

// chooseInPageDestPath picks the final destination file path inside dir using:
// 1. customName (user custom name, already conflict-resolved by reserveCustomName),
// 2. yt-dlp's reported filename (with merge/output extension),
// 3. fallbackBase (page title / capturedFileBase).
func chooseInPageDestPath(dir, customName, ytFilename, fallbackBase string, mode int, defaultExt string) string {
	ext := defaultExt
	if mode == 1 {
		ext = ".mp3"
	} else if ext == "" {
		ext = ".mp4"
	}
	base := strings.TrimSpace(customName)
	if base == "" {
		base = ytDlpFileBase(ytFilename, dir)
	}
	if base == "" {
		base = strings.TrimSpace(fallbackBase)
	}
	if base == "" {
		base = "Captured_Video_" + time.Now().Format("20060102_150405")
	}
	return filepath.Join(dir, base+ext)
}

func hasNoOverwritesArg(extra string) bool {
	args, err := splitArgs(extra)
	if err != nil {
		return false
	}
	for _, a := range args {
		if a == "--no-overwrites" || a == "-w" {
			return true
		}
	}
	return false
}

func singleFormatKind(f ytDlpFormatChoice) string {
	if strings.EqualFold(f.Ext, "webm") {
		return "WebM"
	}
	return "MP4"
}

func formatChoiceSummary(f ytDlpFormatChoice) string {
	var parts []string
	if f.FormatID != "" {
		parts = append(parts, "格式 "+f.FormatID)
	}
	if f.Width > 0 && f.Height > 0 {
		parts = append(parts, fmt.Sprintf("%d×%d", f.Width, f.Height))
	}
	if len(parts) == 0 {
		return hostOnly(f.URL)
	}
	return strings.Join(parts, "，")
}

func formatChoiceDiag(f ytDlpFormatChoice) string {
	parts := []string{hostOnly(f.URL)}
	if f.FormatID != "" {
		parts = append(parts, "id="+f.FormatID)
	}
	if f.Width > 0 && f.Height > 0 {
		parts = append(parts, fmt.Sprintf("%d×%d", f.Width, f.Height))
	}
	return strings.Join(parts, " ")
}

// queryYtDlpInPagePlan runs yt-dlp once with --skip-download --dump-single-json
// using the refused download's arguments to read its chosen formats and output name.
func (a *app) queryYtDlpInPagePlan(ctx context.Context, downloadArgs []string) (ytDlpInPagePlan, error) {
	if a.isDownloadStopped(ctx) {
		return ytDlpInPagePlan{}, errStopped
	}
	infoArgs, err := buildYtDlpInfoArgs(downloadArgs)
	if err != nil {
		return ytDlpInPagePlan{}, err
	}
	pctx, cancel := context.WithTimeout(ctx, ytDlpInfoTimeout)
	defer cancel()
	cmd := exec.CommandContext(pctx, a.ytDlpPath, infoArgs...)
	cmd.Dir = a.binDir
	cmd.Env = append(os.Environ(), "PATH="+a.binDir+";"+os.Getenv("PATH"))
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: CREATE_NO_WINDOW | CREATE_NEW_PROCESS_GROUP}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if a.isDownloadStopped(ctx) {
			return ytDlpInPagePlan{}, errStopped
		}
		if msg := firstLine(strings.TrimSpace(stderr.String())); msg != "" {
			return ytDlpInPagePlan{}, fmt.Errorf("yt-dlp 查詢格式失敗：%s", msg)
		}
		return ytDlpInPagePlan{}, fmt.Errorf("yt-dlp 查詢格式失敗：%w", err)
	}
	return parseYtDlpInPagePlan(stdout.Bytes())
}

// downloadYtDlpPlanInPage opens rawURL in the capture browser without waiting
// for the player's own pair, fetches the format URL(s) yt-dlp chose, merges or
// converts as needed, and runs the standard media check.
func (a *app) downloadYtDlpPlanInPage(ctx context.Context, rawURL string, plan ytDlpInPagePlan, mode int, output string, cfg settings) error {
	if a.isDownloadStopped(ctx) {
		return errStopped
	}
	if mode == 3 {
		a.postLog("✓ 此模式僅列出格式，不執行頁面內下載。\r\n")
		return nil
	}
	if mode == 4 {
		return errors.New("瀏覽器嗅探得到的是實際媒體串流，不適用原網站的 yt-dlp 格式 ID；請改用最佳畫質或最高 720p")
	}
	a.resetOutputs()
	a.lastCaptureFile = ""

	if !plan.isSplit() {
		cand := browserMediaCandidate{
			URL:           plan.Combined.URL,
			PageURL:       rawURL,
			PageTitle:     plan.Title,
			Kind:          singleFormatKind(plan.Combined),
			ContentLength: plan.Combined.Filesize,
		}
		dest := chooseInPageDestPath(output, a.cfg.FileName, plan.Filename, a.capturedFileBase(rawURL, cand, output), mode, capturedFileExt(cand))
		if hasNoOverwritesArg(cfg.ExtraArgs) && validFile(dest, 1024) {
			a.postLog("ℹ 儲存位置已有同名檔案，依 --no-overwrites 略過覆蓋：" + filepath.Base(dest) + "\r\n")
			a.lastCaptureFile = dest
			a.noteOutput(dest)
			return nil
		}
		a.postLog(fmt.Sprintf("→ 正在透過瀏覽器頁面內分段下載 yt-dlp 選用的單一格式（%s）。\r\n", formatChoiceSummary(plan.Combined)))
		a.diagNote("yt-dlp 選定單一格式頁面內下載：" + formatChoiceDiag(plan.Combined))
		if err := a.downloadSingleCandidateInPage(ctx, rawURL, cfg.CookieFile, cand, mode, output); err != nil {
			return err
		}
		if !a.stopRequested.Load() {
			return a.finishStep(ctx, mode, cfg, true)
		}
		return nil
	}

	if err := os.MkdirAll(output, 0755); err != nil {
		return err
	}
	fallbackBase := a.capturedFileBase(rawURL, browserMediaCandidate{PageTitle: plan.Title}, output)
	dest := chooseInPageDestPath(output, a.cfg.FileName, plan.Filename, fallbackBase, mode, ".mp4")
	if hasNoOverwritesArg(cfg.ExtraArgs) && validFile(dest, 1024) {
		a.postLog("ℹ 儲存位置已有同名檔案，依 --no-overwrites 略過覆蓋：" + filepath.Base(dest) + "\r\n")
		a.lastCaptureFile = dest
		a.noteOutput(dest)
		return nil
	}

	sess, err := a.openReadyPageSession(ctx, rawURL, cfg.CookieFile)
	if err != nil {
		return err
	}
	defer sess.close()
	b := sess.b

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

	if mode == 1 {
		a.postLog(fmt.Sprintf("→ 正在透過瀏覽器頁面內分段下載 yt-dlp 選用的音訊格式（%s）。\r\n", formatChoiceSummary(plan.Audio)))
		a.diagNote("yt-dlp 選定音訊頁面內下載：" + formatChoiceDiag(plan.Audio))
	} else {
		a.postLog(fmt.Sprintf("→ 正在透過瀏覽器頁面內分段下載 yt-dlp 選用的分離式格式（影像 %s、音訊 %s）。\r\n", formatChoiceSummary(plan.Video), formatChoiceSummary(plan.Audio)))
		a.diagNote("yt-dlp 選定分離式格式頁面內下載：影像 " + formatChoiceDiag(plan.Video) + "、音訊 " + formatChoiceDiag(plan.Audio))
	}
	a.postStatus("狀態：正在透過瀏覽器頁面內分段下載…")

	if err := a.fetchDASHTracksInPage(ctx, b, mode,
		inPageTrack{plan.Video.URL, plan.Video.Filesize, videoPart, "影像軌"},
		inPageTrack{plan.Audio.URL, plan.Audio.Filesize, audioPart, "音訊軌"},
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
	if mode == 1 {
		a.lastCaptureStreams = []string{plan.Audio.URL}
	} else {
		a.lastCaptureStreams = []string{plan.Video.URL, plan.Audio.URL}
	}
	a.noteOutput(dest)
	if !a.stopRequested.Load() {
		return a.finishStep(ctx, mode, cfg, true)
	}
	return nil
}

// runCDNRefusedInPageCapture asks yt-dlp which formats and output file name it
// selected for the refused download, fetches those URLs inside the capture
// browser page, and falls back to sniffing the player's pair on failure.
func (a *app) runCDNRefusedInPageCapture(ctx context.Context, rawURL string, mode int, formatID, output string, cfg settings) error {
	if mode == 3 || mode == 4 {
		return a.runBrowserCaptureFallback(ctx, rawURL, mode, formatID, output, cfg)
	}
	// Capture the refused download's args before any later step can overwrite them.
	downloadArgs := append([]string(nil), a.lastYtAttemptArgs...)
	if len(downloadArgs) == 0 || downloadArgs[len(downloadArgs)-1] != rawURL {
		if built, berr := a.buildArgs(rawURL, mode, formatID, output, cfg); berr == nil {
			downloadArgs = built
		}
	}

	a.ytDlpPreferredName = ""
	defer func() { a.ytDlpPreferredName = "" }()

	a.postStatus("狀態：正在查詢 yt-dlp 選用的格式與檔名…")
	plan, planErr := a.queryYtDlpInPagePlan(ctx, downloadArgs)
	if errors.Is(planErr, errStopped) || a.isDownloadStopped(ctx) {
		return errStopped
	}
	if plan.Filename != "" {
		a.ytDlpPreferredName = plan.Filename
	}
	if planErr == nil {
		pageErr := a.downloadYtDlpPlanInPage(ctx, rawURL, plan, mode, output, cfg)
		if pageErr == nil {
			return nil
		}
		if errors.Is(pageErr, errStopped) || a.isDownloadStopped(ctx) {
			return errStopped
		}
		a.postLog("⚠ 頁面內下載 yt-dlp 選用的格式失敗（" + firstLine(pageErr.Error()) + "），改用瀏覽器監聽播放器載入的串流。\r\n")
		a.diagNote("yt-dlp 選定格式頁面內下載失敗，改用播放器擷取：" + diagErrorText(pageErr))
	} else {
		a.postLog("⚠ 無法取得 yt-dlp 選用的下載格式（" + firstLine(planErr.Error()) + "），改用瀏覽器監聽播放器載入的串流。\r\n")
		a.diagNote("未取得 yt-dlp 選定格式，改用播放器擷取：" + diagErrorText(planErr))
	}
	return a.runBrowserCaptureFallback(ctx, rawURL, mode, formatID, output, cfg)
}
