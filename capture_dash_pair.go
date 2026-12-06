//go:build windows

package main

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	dashFetchChunkSize    = 8 << 20          // 8 MiB per chunk (~10.67 MiB base64 per 64 MiB pipe message)
	dashProbeChunkBytes   = 256 << 10        // first 256 KiB probed with ffprobe to classify video/audio and dimensions
	dashMaxProbeTracks    = 6                // maximum whole-file .m4s tracks probed per capture
	dashChunkTimeout      = 45 * time.Second // per-chunk in-page fetch timeout
	dashChunkMaxTries     = 4                // initial attempt + 3 exponential backoff retries
	dashMaxSingle200Bytes = 16 << 20         // safety cap if a single-file fallback returns HTTP 200 instead of 206
	dashPairScore         = 135              // above settle threshold (125), below HLS (150) and MPD (145)
	dashSinglePageReady   = 15 * time.Second // wait for document readiness on single-file in-page fallback
)

type dashTrackRole int

const (
	dashRoleUnknown dashTrackRole = iota
	dashRoleVideo
	dashRoleAudio
)

// dashTrack describes one whole-file DASH .m4s resource observed via 206 Range responses.
type dashTrack struct {
	URL         string
	ContentType string
	TotalBytes  int64
	RangeCount  int
	PartialSeen bool
	Role        dashTrackRole
	Width       int
	Height      int
	FirstSeen   time.Time
	LastSeen    time.Time
	seenRanges  map[string]bool
}

type byteRange struct {
	Start int64
	End   int64 // inclusive
}

// captureSession holds an active capture tab and captureSem after capture
// finishes so the caller can fetch split tracks from inside the loaded page.
// close is idempotent and nil-safe.
type captureSession struct {
	b       *cdpBrowser
	once    sync.Once
	release func()
}

func (s *captureSession) close() {
	if s == nil {
		return
	}
	s.once.Do(func() {
		if s.b != nil {
			s.b.setHandler(nil)
			if s.b.alive() {
				s.b.navigateBlank()
				if s.b.visible {
					s.b.hide()
				}
			}
		}
		if s.release != nil {
			s.release()
		}
	})
}

var dashContentRangeRE = regexp.MustCompile(`(?i)^bytes\s+(\d+)-(\d+)/(\d+)$`)

// parseContentRange parses "bytes start-end/total" with a known positive total.
func parseContentRange(header string) (start, end, total int64, ok bool) {
	m := dashContentRangeRE.FindStringSubmatch(strings.TrimSpace(header))
	if m == nil {
		return 0, 0, 0, false
	}
	s, err1 := strconv.ParseInt(m[1], 10, 64)
	e, err2 := strconv.ParseInt(m[2], 10, 64)
	t, err3 := strconv.ParseInt(m[3], 10, 64)
	if err1 != nil || err2 != nil || err3 != nil || s < 0 || e < s || t <= 0 || e >= t {
		return 0, 0, 0, false
	}
	return s, e, t, true
}

// isWholeFileDASHTrack reports whether t looks like a whole-file byte-ranged
// DASH track rather than an individual media segment.
func isWholeFileDASHTrack(t dashTrack) bool {
	return t.TotalBytes > 0 && (t.PartialSeen || t.RangeCount >= 2)
}

// classifyDASHTrackMIME reads only explicit video/* or audio/* MIME types.
// It is used solely to decide when to emit a preliminary capture candidate;
// authoritative role and resolution come from probing each track with ffprobe.
func classifyDASHTrackMIME(contentType string) dashTrackRole {
	ct := strings.ToLower(strings.TrimSpace(contentType))
	switch {
	case strings.HasPrefix(ct, "video/"):
		return dashRoleVideo
	case strings.HasPrefix(ct, "audio/"):
		return dashRoleAudio
	default:
		return dashRoleUnknown
	}
}

func trackArea(t dashTrack) int64 {
	if t.Width <= 0 || t.Height <= 0 {
		return 0
	}
	return int64(t.Width) * int64(t.Height)
}

func trackShortSide(t dashTrack) int {
	if t.Width <= 0 || t.Height <= 0 {
		return 0
	}
	if t.Width < t.Height {
		return t.Width
	}
	return t.Height
}

func betterVideoTrack(a, b dashTrack) bool {
	areaA, areaB := trackArea(a), trackArea(b)
	if areaA != areaB {
		return areaA > areaB
	}
	if a.TotalBytes != b.TotalBytes {
		return a.TotalBytes > b.TotalBytes
	}
	return a.LastSeen.After(b.LastSeen)
}

func smallerVideoTrack(a, b dashTrack) bool {
	areaA, areaB := trackArea(a), trackArea(b)
	if (areaA > 0) != (areaB > 0) {
		return areaA > 0
	}
	if areaA != areaB {
		return areaA < areaB
	}
	if a.TotalBytes != b.TotalBytes {
		return a.TotalBytes < b.TotalBytes
	}
	return a.LastSeen.After(b.LastSeen)
}

func betterAudioTrack(a, b dashTrack) bool {
	if a.TotalBytes != b.TotalBytes {
		return a.TotalBytes > b.TotalBytes
	}
	return a.LastSeen.After(b.LastSeen)
}

// selectDASHPair chooses the best video and audio tracks from probed whole-file
// tracks. Tracks with unknown role are never guessed; both a confirmed video
// track and a confirmed audio track are required.
// In 720p mode (maxShortSide > 0), when no video track has short side <= maxShortSide,
// it picks the video track with the smallest area and sets fallbackSmallest = true.
func selectDASHPair(tracks []dashTrack, maxShortSide int) (video, audio dashTrack, fallbackSmallest bool, ok bool) {
	var videos, audios []dashTrack
	for _, t := range tracks {
		if !isWholeFileDASHTrack(t) {
			continue
		}
		switch t.Role {
		case dashRoleVideo:
			videos = append(videos, t)
		case dashRoleAudio:
			audios = append(audios, t)
		}
	}
	if len(videos) == 0 || len(audios) == 0 {
		return dashTrack{}, dashTrack{}, false, false
	}
	sort.SliceStable(audios, func(i, j int) bool { return betterAudioTrack(audios[i], audios[j]) })
	audio = audios[0]

	if maxShortSide > 0 {
		var fitting []dashTrack
		for _, v := range videos {
			if ss := trackShortSide(v); ss > 0 && ss <= maxShortSide {
				fitting = append(fitting, v)
			}
		}
		if len(fitting) > 0 {
			sort.SliceStable(fitting, func(i, j int) bool { return betterVideoTrack(fitting[i], fitting[j]) })
			return fitting[0], audio, false, true
		}
		sort.SliceStable(videos, func(i, j int) bool { return smallerVideoTrack(videos[i], videos[j]) })
		return videos[0], audio, true, true
	}

	sort.SliceStable(videos, func(i, j int) bool { return betterVideoTrack(videos[i], videos[j]) })
	return videos[0], audio, false, true
}

// nextChunkRange returns the next inclusive byte range [offset, end] for total.
func nextChunkRange(offset, total, chunkSize int64) (byteRange, error) {
	if total <= 0 {
		return byteRange{}, errors.New("未知的檔案總大小")
	}
	if chunkSize <= 0 {
		return byteRange{}, errors.New("無效的分段大小")
	}
	if offset < 0 || offset >= total {
		return byteRange{}, fmt.Errorf("無效的分段起始位置：%d（總大小 %d）", offset, total)
	}
	end := offset + chunkSize - 1
	if end >= total {
		end = total - 1
	}
	return byteRange{Start: offset, End: end}, nil
}

// dashChunkRanges splits [0, total-1] into fixed-size inclusive byte ranges.
func dashChunkRanges(total, chunkSize int64) ([]byteRange, error) {
	if total <= 0 {
		return nil, errors.New("未知的檔案總大小")
	}
	if chunkSize <= 0 {
		return nil, errors.New("無效的分段大小")
	}
	var out []byteRange
	for off := int64(0); off < total; {
		r, err := nextChunkRange(off, total, chunkSize)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
		off = r.End + 1
	}
	return out, nil
}

// dashMergeFFmpegArgs builds the FFmpeg command arguments for merging a split
// video+audio DASH pair (mode != 1) or converting the audio track to MP3 (mode == 1).
func dashMergeFFmpegArgs(videoPath, audioPath, destPath string, mode int) []string {
	if mode == 1 {
		return []string{"-y", "-i", audioPath, "-vn", "-q:a", "0", destPath}
	}
	return []string{
		"-y", "-i", videoPath, "-i", audioPath,
		"-map", "0:v:0?", "-map", "1:v:0?", "-map", "0:a:0?", "-map", "1:a:0?",
		"-c", "copy", "-movflags", "+faststart", destPath,
	}
}

// isMediaCDNRefused567 reports whether err reflects an HTTP 567 refusal
// from a media server (yt-dlp or FFmpeg output).
func isMediaCDNRefused567(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	for _, needle := range []string{
		"http error 567", "server returned 567", "http 567",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

// isMediaCDNRefused reports whether err reflects an HTTP 567 or 403 refusal
// from a media server (yt-dlp or FFmpeg output).
func isMediaCDNRefused(err error) bool {
	if isMediaCDNRefused567(err) {
		return true
	}
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	for _, needle := range []string{
		"http error 403", "server returned 403", "http 403",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

// shouldCaptureAfterCDNRefusal restricts the post-extraction CDN refusal
// browser-capture trigger to the narrow supported site case where extraction
// succeeded and the media server refused non-browser clients.
func shouldCaptureAfterCDNRefusal(site string, err error, notServed bool) bool {
	if site != "bilibili" || err == nil || notServed {
		return false
	}
	if errors.Is(err, errStopped) || isAuthenticationRequired(err) || isCookieAccessFailure(err) || isUnsupportedURL(err) || isExtractorFailure(err) {
		return false
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "unable to download webpage") || strings.Contains(lower, "unable to download json metadata") {
		return false
	}
	return isMediaCDNRefused(err)
}

// shouldFastCaptureAfterCDN567 reports whether a first-run yt-dlp error is a
// post-extraction HTTP 567 media-server refusal that should skip general
// retries and go directly to browser capture.
func shouldFastCaptureAfterCDN567(site string, err error) bool {
	return shouldCaptureAfterCDNRefusal(site, err, false) && isMediaCDNRefused567(err)
}

// shouldInPageFallbackSingleCandidate reports whether a captured single direct
// media file (non-manifest) failed external download due to CDN refusal and
// should fall back to in-page chunked fetch.
func shouldInPageFallbackSingleCandidate(c browserMediaCandidate, ytErr, ffErr error, lastCmdOutput string) bool {
	if strings.TrimSpace(c.URL) == "" || c.isDASHPair() || isManifestURL(c.URL) {
		return false
	}
	if c.Kind == "HLS" || c.Kind == "DASH" {
		return false
	}
	ct := strings.ToLower(c.ContentType)
	if strings.Contains(ct, "mpegurl") || strings.Contains(ct, "dash") {
		return false
	}
	return isMediaCDNRefused(ytErr) || isMediaCDNRefused(ffErr) || isMediaCDNRefused(errors.New(lastCmdOutput))
}

// ---- CDP DASH .m4s collector ----

type dashTrackCollector struct {
	mu          sync.Mutex
	byKey       map[string]*dashTrack
	lastEmitSig string
}

func newDASHTrackCollector() *dashTrackCollector {
	return &dashTrackCollector{byKey: map[string]*dashTrack{}}
}

func (c *dashTrackCollector) observe(ev browserCaptureEvent) (prelim browserMediaCandidate, changed bool) {
	if ev.Status != 206 || ev.Refused {
		return browserMediaCandidate{}, false
	}
	raw := strings.TrimSpace(ev.URL)
	if raw == "" || isAdMediaURL(raw) {
		return browserMediaCandidate{}, false
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return browserMediaCandidate{}, false
	}
	if !strings.HasSuffix(strings.ToLower(u.Path), ".m4s") {
		return browserMediaCandidate{}, false
	}
	start, end, total, ok := parseContentRange(captureHeader(ev.ResponseHeaders, "content-range"))
	if !ok {
		return browserMediaCandidate{}, false
	}
	ct := strings.ToLower(captureHeader(ev.ResponseHeaders, "content-type"))
	now := time.Now()
	key := candidateKey(raw)
	adKey := adURLKey(raw)
	rangeKey := fmt.Sprintf("%d-%d", start, end)

	c.mu.Lock()
	defer c.mu.Unlock()
	t := c.byKey[key]
	if t == nil {
		// Merge requests that share host+path and total size even if a query parameter changed.
		for k, existing := range c.byKey {
			if existing.TotalBytes == total && adURLKey(existing.URL) == adKey {
				t = existing
				delete(c.byKey, k)
				c.byKey[key] = t
				break
			}
		}
	}
	if t == nil {
		t = &dashTrack{
			URL:        raw,
			TotalBytes: total,
			FirstSeen:  now,
			seenRanges: map[string]bool{},
		}
		c.byKey[key] = t
	}
	t.URL = raw
	t.LastSeen = now
	if ct != "" {
		t.ContentType = ct
	}
	if !t.seenRanges[rangeKey] {
		t.seenRanges[rangeKey] = true
		t.RangeCount++
	}
	if end-start+1 < total {
		t.PartialSeen = true
	}

	whole, keys := c.wholeTracksLocked()
	if len(whole) < 2 {
		return browserMediaCandidate{}, false
	}
	// MIME only gates the preliminary candidate. Audio .m4s files are often
	// served as video/mp4, so video/* never proves a track has no audio role;
	// only a set that is entirely audio/* waits for a companion track.
	allAudio := true
	for _, tr := range whole {
		if classifyDASHTrackMIME(tr.ContentType) != dashRoleAudio {
			allAudio = false
			break
		}
	}
	if allAudio {
		return browserMediaCandidate{}, false
	}
	sig := strings.Join(keys, "\n")
	if sig == c.lastEmitSig {
		return browserMediaCandidate{}, false
	}
	c.lastEmitSig = sig

	// Sort tracks largest-first to pick stable display URLs for the preliminary
	// candidate; final track selection always happens after ffprobe.
	sorted := append([]dashTrack(nil), whole...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].TotalBytes != sorted[j].TotalBytes {
			return sorted[i].TotalBytes > sorted[j].TotalBytes
		}
		return sorted[i].LastSeen.After(sorted[j].LastSeen)
	})
	primary, secondary := sorted[0], sorted[len(sorted)-1]
	for _, tr := range sorted {
		if classifyDASHTrackMIME(tr.ContentType) == dashRoleVideo {
			primary = tr
			break
		}
	}
	for _, tr := range sorted {
		if classifyDASHTrackMIME(tr.ContentType) == dashRoleAudio && tr.URL != primary.URL {
			secondary = tr
			break
		}
	}
	if secondary.URL == primary.URL && len(sorted) > 1 {
		secondary = sorted[1]
	}

	return browserMediaCandidate{
		URL:            primary.URL,
		AudioURL:       secondary.URL,
		PageURL:        strings.TrimSpace(ev.PageURL),
		Title:          strings.TrimSpace(ev.Title),
		Kind:           "DASH-Pair",
		RequestType:    ev.RequestType,
		RequestHeaders: ev.RequestHeaders,
		ContentType:    primary.ContentType,
		ContentLength:  primary.TotalBytes + secondary.TotalBytes,
		AudioLength:    secondary.TotalBytes,
		DASHTracks:     sorted,
		Score:          dashPairScore,
		SeenAt:         now,
	}, true
}

func (c *dashTrackCollector) wholeTracksLocked() ([]dashTrack, []string) {
	var tracks []dashTrack
	var keys []string
	for k, t := range c.byKey {
		if !isWholeFileDASHTrack(*t) {
			continue
		}
		cp := *t
		cp.seenRanges = nil
		tracks = append(tracks, cp)
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return tracks, keys
}

func (c *dashTrackCollector) snapshot() []dashTrack {
	c.mu.Lock()
	defer c.mu.Unlock()
	tracks, _ := c.wholeTracksLocked()
	return tracks
}

func (capture *cdpCapture) dashCollector() *dashTrackCollector {
	capture.dashMu.Lock()
	defer capture.dashMu.Unlock()
	if capture.dash == nil {
		capture.dash = newDASHTrackCollector()
	}
	return capture.dash
}

func (capture *cdpCapture) observeDASHTrack(ev browserCaptureEvent) (browserMediaCandidate, bool) {
	if capture.docOnly || capture.isTikTokDrama || capture.isAd(ev.URL) {
		return browserMediaCandidate{}, false
	}
	c, ok := capture.dashCollector().observe(ev)
	if !ok {
		return browserMediaCandidate{}, false
	}
	c.DASHTracks = capture.dashTracksSnapshot()
	return c, true
}

func (capture *cdpCapture) dashTracksSnapshot() []dashTrack {
	all := capture.dashCollector().snapshot()
	var out []dashTrack
	for _, t := range all {
		if !capture.isAd(t.URL) {
			out = append(out, t)
		}
	}
	return out
}
