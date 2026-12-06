//go:build windows

package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestSelectDASHPair(t *testing.T) {
	now := time.Now()
	tracks := []dashTrack{
		{URL: "https://cdn.example/v480.m4s", TotalBytes: 8 << 20, PartialSeen: true, Role: dashRoleVideo, Width: 854, Height: 480, LastSeen: now},
		{URL: "https://cdn.example/v720.m4s", TotalBytes: 16 << 20, PartialSeen: true, Role: dashRoleVideo, Width: 1280, Height: 720, LastSeen: now.Add(time.Second)},
		{URL: "https://cdn.example/v1080.m4s", TotalBytes: 32 << 20, PartialSeen: true, Role: dashRoleVideo, Width: 1920, Height: 1080, LastSeen: now.Add(2 * time.Second)},
		{URL: "https://cdn.example/a64.m4s", TotalBytes: 2 << 20, PartialSeen: true, Role: dashRoleAudio, LastSeen: now},
		{URL: "https://cdn.example/a192.m4s", TotalBytes: 5 << 20, PartialSeen: true, Role: dashRoleAudio, LastSeen: now.Add(time.Second)},
		// Non-whole-file segment must be ignored even if larger.
		{URL: "https://cdn.example/seg.m4s", TotalBytes: 99 << 20, PartialSeen: false, RangeCount: 1, Role: dashRoleVideo, Width: 3840, Height: 2160, LastSeen: now.Add(3 * time.Second)},
	}

	t.Run("best quality mode", func(t *testing.T) {
		v, a, fb, ok := selectDASHPair(tracks, 0)
		if !ok || fb {
			t.Fatalf("expected ok=true fallbackSmallest=false, got ok=%v fb=%v", ok, fb)
		}
		if v.URL != "https://cdn.example/v1080.m4s" || a.URL != "https://cdn.example/a192.m4s" {
			t.Fatalf("picked wrong pair: video=%s audio=%s", v.URL, a.URL)
		}
	})

	t.Run("720p mode chooses highest fitting track", func(t *testing.T) {
		v, a, fb, ok := selectDASHPair(tracks, 720)
		if !ok || fb {
			t.Fatalf("expected ok=true fallbackSmallest=false, got ok=%v fb=%v", ok, fb)
		}
		if v.URL != "https://cdn.example/v720.m4s" || a.URL != "https://cdn.example/a192.m4s" {
			t.Fatalf("picked wrong 720p pair: video=%s audio=%s", v.URL, a.URL)
		}
	})

	t.Run("720p mode falls back to smallest area when all videos exceed 720p", func(t *testing.T) {
		highOnly := []dashTrack{
			{URL: "https://cdn.example/v1440.m4s", TotalBytes: 50 << 20, PartialSeen: true, Role: dashRoleVideo, Width: 2560, Height: 1440, LastSeen: now},
			{URL: "https://cdn.example/v1080.m4s", TotalBytes: 30 << 20, PartialSeen: true, Role: dashRoleVideo, Width: 1920, Height: 1080, LastSeen: now.Add(time.Second)},
			{URL: "https://cdn.example/a192.m4s", TotalBytes: 4 << 20, PartialSeen: true, Role: dashRoleAudio, LastSeen: now},
		}
		v, a, fb, ok := selectDASHPair(highOnly, 720)
		if !ok || !fb {
			t.Fatalf("expected ok=true fallbackSmallest=true, got ok=%v fb=%v", ok, fb)
		}
		if v.URL != "https://cdn.example/v1080.m4s" || a.URL != "https://cdn.example/a192.m4s" {
			t.Fatalf("expected smallest area video 1080p, got video=%s audio=%s", v.URL, a.URL)
		}
	})

	t.Run("720p mode allows vertical 720x1280", func(t *testing.T) {
		vertical := []dashTrack{
			{URL: "https://cdn.example/v720p-vert.m4s", TotalBytes: 15 << 20, PartialSeen: true, Role: dashRoleVideo, Width: 720, Height: 1280, LastSeen: now},
			{URL: "https://cdn.example/v1080p-vert.m4s", TotalBytes: 30 << 20, PartialSeen: true, Role: dashRoleVideo, Width: 1080, Height: 1920, LastSeen: now},
			{URL: "https://cdn.example/a.m4s", TotalBytes: 3 << 20, PartialSeen: true, Role: dashRoleAudio, LastSeen: now},
		}
		v, _, fb, ok := selectDASHPair(vertical, 720)
		if !ok || fb || v.URL != "https://cdn.example/v720p-vert.m4s" {
			t.Fatalf("vertical 720p should match: ok=%v fb=%v video=%s", ok, fb, v.URL)
		}
	})

	t.Run("unknown role tracks are never guessed", func(t *testing.T) {
		allUnknown := []dashTrack{
			{URL: "https://cdn.example/big.m4s", TotalBytes: 30 << 20, PartialSeen: true, Role: dashRoleUnknown},
			{URL: "https://cdn.example/small.m4s", TotalBytes: 3 << 20, PartialSeen: true, Role: dashRoleUnknown},
		}
		if _, _, _, ok := selectDASHPair(allUnknown, 0); ok {
			t.Fatal("all-unknown tracks must not be guessed as a pair")
		}
		videoAndUnknown := []dashTrack{
			{URL: "https://cdn.example/v.m4s", TotalBytes: 30 << 20, PartialSeen: true, Role: dashRoleVideo, Width: 1920, Height: 1080},
			{URL: "https://cdn.example/u.m4s", TotalBytes: 3 << 20, PartialSeen: true, Role: dashRoleUnknown},
		}
		if _, _, _, ok := selectDASHPair(videoAndUnknown, 0); ok {
			t.Fatal("video + unknown must not be guessed as a pair")
		}
		audioAndUnknown := []dashTrack{
			{URL: "https://cdn.example/a.m4s", TotalBytes: 3 << 20, PartialSeen: true, Role: dashRoleAudio},
			{URL: "https://cdn.example/u.m4s", TotalBytes: 30 << 20, PartialSeen: true, Role: dashRoleUnknown},
		}
		if _, _, _, ok := selectDASHPair(audioAndUnknown, 0); ok {
			t.Fatal("audio + unknown must not be guessed as a pair")
		}
	})
}

func TestDASHTrackCollectorObserve(t *testing.T) {
	col := newDASHTrackCollector()

	// Unrelated requests must be ignored.
	ignored := []browserCaptureEvent{
		{URL: "https://cdn.example/seg-1.m4s", Status: 200, ResponseHeaders: map[string]string{"content-type": "application/octet-stream"}},
		{URL: "https://cdn.example/unknown-total.m4s", Status: 206, ResponseHeaders: map[string]string{"content-range": "bytes 0-1023/*"}},
		{URL: "https://cdn.example/full-once.m4s", Status: 206, ResponseHeaders: map[string]string{"content-range": "bytes 0-999/1000"}},
		{URL: "https://cdn.example/ads/preroll.m4s", Status: 206, ResponseHeaders: map[string]string{"content-range": "bytes 0-1023/1048576"}},
		{URL: "https://cdn.example/chunk.ts", Status: 206, ResponseHeaders: map[string]string{"content-range": "bytes 0-1023/1048576"}},
	}
	for _, ev := range ignored {
		if _, ok := col.observe(ev); ok {
			t.Fatalf("event should have been ignored: %+v", ev)
		}
	}
	if snap := col.snapshot(); len(snap) != 0 {
		t.Fatalf("expected 0 whole-file tracks after ignored events, got %d", len(snap))
	}

	// Two octet-stream whole-file .m4s tracks form a preliminary pair.
	evV1 := browserCaptureEvent{
		URL: "https://cdn.example/stream-a.m4s?sig=1", PageURL: "https://site.example/watch",
		Status: 206, RequestType: "Fetch",
		ResponseHeaders: map[string]string{"content-type": "application/octet-stream", "content-range": "bytes 0-2047/13214902"},
	}
	if _, ok := col.observe(evV1); ok {
		t.Fatal("single track must not emit a pair yet")
	}
	evA1 := browserCaptureEvent{
		URL: "https://cdn.example/stream-b.m4s?sig=1", PageURL: "https://site.example/watch",
		Status: 206, RequestType: "Fetch",
		ResponseHeaders: map[string]string{"content-type": "application/octet-stream", "content-range": "bytes 0-1023/3920403"},
	}
	cand, ok := col.observe(evA1)
	if !ok || !cand.isDASHPair() || len(cand.DASHTracks) != 2 {
		t.Fatalf("expected preliminary DASH-Pair with 2 tracks, got ok=%v cand=%+v", ok, cand)
	}

	// Duplicate and additional Range requests to the same two tracks must NOT re-emit.
	for _, cr := range []string{"bytes 0-2047/13214902", "bytes 2048-4095/13214902", "bytes 4096-8191/13214902"} {
		evMore := evV1
		evMore.ResponseHeaders = map[string]string{"content-type": "application/octet-stream", "content-range": cr}
		if _, ok := col.observe(evMore); ok {
			t.Fatalf("extra range %s on existing track must not re-emit", cr)
		}
	}
	for _, tr := range col.snapshot() {
		if tr.URL == evV1.URL && tr.RangeCount != 3 {
			t.Fatalf("expected RangeCount=3 after 1 dup + 2 new ranges, got %d", tr.RangeCount)
		}
	}

	// A 3rd whole-file .m4s track (e.g. quality switch) emits an updated candidate with 3 tracks.
	evV2 := browserCaptureEvent{
		URL: "https://cdn.example/stream-c.m4s?sig=1", PageURL: "https://site.example/watch",
		Status: 206, RequestType: "Fetch",
		ResponseHeaders: map[string]string{"content-type": "application/octet-stream", "content-range": "bytes 0-4095/45000000"},
	}
	cand2, ok := col.observe(evV2)
	if !ok || len(cand2.DASHTracks) != 3 {
		t.Fatalf("expected updated DASH-Pair with 3 tracks, got ok=%v len=%d", ok, len(cand2.DASHTracks))
	}

	// MIME gating: CDNs often label the audio .m4s video/mp4 too (seen on a
	// real page 2026-12-06), so two video/* tracks emit; ffprobe decides roles.
	mimeCol := newDASHTrackCollector()
	vTrack := browserCaptureEvent{
		URL: "https://cdn.example/1-100022.m4s", Status: 206,
		ResponseHeaders: map[string]string{"content-type": "video/mp4", "content-range": "bytes 0-2157/13214902"},
	}
	aAsVideo := browserCaptureEvent{
		URL: "https://cdn.example/1-30216.m4s", Status: 206,
		ResponseHeaders: map[string]string{"content-type": "video/mp4", "content-range": "bytes 0-2016/3920403"},
	}
	if _, ok := mimeCol.observe(vTrack); ok {
		t.Fatal("first track must not emit")
	}
	if c2, ok := mimeCol.observe(aAsVideo); !ok || len(c2.DASHTracks) != 2 {
		t.Fatalf("two video/* tracks should emit a preliminary pair, got ok=%v len=%d", ok, len(c2.DASHTracks))
	}
	// Only audio/* tracks: wait for a companion.
	audioCol := newDASHTrackCollector()
	for _, u := range []string{"https://cdn.example/a64.m4s", "https://cdn.example/a128.m4s"} {
		ev := browserCaptureEvent{
			URL: u, Status: 206,
			ResponseHeaders: map[string]string{"content-type": "audio/mp4", "content-range": "bytes 0-1023/3000000"},
		}
		if _, ok := audioCol.observe(ev); ok {
			t.Fatal("audio/* tracks alone must not emit preliminary pair")
		}
	}
}

func TestDASHChunkRangesAndContentRange(t *testing.T) {
	// parseContentRange cases
	if s, e, tot, ok := parseContentRange("bytes 0-1048575/3920403"); !ok || s != 0 || e != 1048575 || tot != 3920403 {
		t.Fatalf("unexpected parseContentRange result: %d %d %d %v", s, e, tot, ok)
	}
	if s, e, tot, ok := parseContentRange("Bytes 100-199/200"); !ok || s != 100 || e != 199 || tot != 200 {
		t.Fatalf("case-insensitive parseContentRange failed: %d %d %d %v", s, e, tot, ok)
	}
	for _, bad := range []string{"", "bytes 0-100/*", "bytes 10-5/100", "bytes 0-100/100", "bytes 0-0/0", "items 0-10/20"} {
		if _, _, _, ok := parseContentRange(bad); ok {
			t.Fatalf("expected parseContentRange(%q) to fail", bad)
		}
	}

	// Exact multiple: 8 MiB / 4 MiB = 2 chunks
	rExact, err := dashChunkRanges(8<<20, 4<<20)
	if err != nil {
		t.Fatal(err)
	}
	wantExact := []byteRange{{0, (4 << 20) - 1}, {4 << 20, (8 << 20) - 1}}
	if !reflect.DeepEqual(rExact, wantExact) {
		t.Fatalf("exact ranges mismatch: got %+v want %+v", rExact, wantExact)
	}

	// Last partial chunk: 10 MiB / 4 MiB = 3 chunks
	rPart, err := dashChunkRanges(10<<20, 4<<20)
	if err != nil {
		t.Fatal(err)
	}
	wantPart := []byteRange{{0, (4 << 20) - 1}, {4 << 20, (8 << 20) - 1}, {8 << 20, (10 << 20) - 1}}
	if !reflect.DeepEqual(rPart, wantPart) {
		t.Fatalf("partial ranges mismatch: got %+v want %+v", rPart, wantPart)
	}

	// Smaller than one chunk
	rSmall, err := dashChunkRanges(1<<20, 4<<20)
	if err != nil || len(rSmall) != 1 || rSmall[0] != (byteRange{0, (1 << 20) - 1}) {
		t.Fatalf("small range mismatch: %+v %v", rSmall, err)
	}

	// Unknown / invalid total or chunk size
	if _, err := dashChunkRanges(0, 4<<20); err == nil {
		t.Fatal("expected error for total == 0")
	}
	if _, err := dashChunkRanges(-10, 4<<20); err == nil {
		t.Fatal("expected error for negative total")
	}
	if _, err := dashChunkRanges(100, 0); err == nil {
		t.Fatal("expected error for chunkSize == 0")
	}

	// Server returned smaller first chunk (e.g. 1 MiB) -> nextChunkRange advances smoothly
	nxt, err := nextChunkRange(1<<20, 5<<20, 4<<20)
	if err != nil || nxt != (byteRange{1 << 20, (5 << 20) - 1}) {
		t.Fatalf("nextChunkRange failed: %+v %v", nxt, err)
	}
	if _, err := nextChunkRange(5<<20, 5<<20, 4<<20); err == nil {
		t.Fatal("expected error when offset == total")
	}
}

func TestShouldCaptureAfterCDNRefusal(t *testing.T) {
	cases := []struct {
		name      string
		site      string
		err       error
		notServed bool
		want      bool
	}{
		{"bilibili 567", "bilibili", errors.New("ERROR: unable to download video data: HTTP Error 567: Unknown"), false, true},
		{"bilibili 403 after extraction", "bilibili", errors.New("ERROR: unable to download video data: HTTP Error 403: Forbidden"), false, true},
		{"bilibili webpage 403", "bilibili", errors.New("ERROR: Unable to download webpage: HTTP Error 403: Forbidden"), false, false},
		{"bilibili json metadata 403", "bilibili", errors.New("ERROR: Unable to download JSON metadata: HTTP Error 403"), false, false},
		{"bilibili notServed", "bilibili", errors.New("HTTP Error 403: Forbidden"), true, false},
		{"bilibili login required", "bilibili", errors.New("HTTP Error 403: Login required"), false, false},
		{"bilibili unsupported", "bilibili", errors.New("Unsupported URL (HTTP Error 403)"), false, false},
		{"bilibili stopped", "bilibili", errStopped, false, false},
		{"bilibili 404", "bilibili", errors.New("HTTP Error 404: Not Found"), false, false},
		{"bilibili 412", "bilibili", errors.New("HTTP Error 412: Precondition Failed"), false, false},
		{"youtube 403", "youtube", errors.New("HTTP Error 403: Forbidden"), false, false},
		{"vimeo 567", "vimeo", errors.New("HTTP Error 567"), false, false},
		{"tiktok 403", "tiktok", errors.New("HTTP Error 403: Forbidden"), false, false},
		{"generic site 567", "", errors.New("HTTP Error 567"), false, false},
		{"nil error", "bilibili", nil, false, false},
	}
	for _, tc := range cases {
		if got := shouldCaptureAfterCDNRefusal(tc.site, tc.err, tc.notServed); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}

	if !isMediaCDNRefused(errors.New("Server returned 403 Forbidden (access denied)")) {
		t.Error("expected FFmpeg 403 output to match isMediaCDNRefused")
	}
	if !isMediaCDNRefused(errors.New("Server returned 567")) {
		t.Error("expected FFmpeg 567 output to match isMediaCDNRefused")
	}
	if isMediaCDNRefused(errors.New("Connection reset by peer")) {
		t.Error("non-refusal error must not match isMediaCDNRefused")
	}

	// Single direct candidate fallback predicate (Trigger B)
	mp4 := browserMediaCandidate{URL: "https://cdn.example/video.mp4", Kind: "MP4", ContentType: "video/mp4"}
	if !shouldInPageFallbackSingleCandidate(mp4, errors.New("HTTP Error 403"), nil, "") {
		t.Error("direct MP4 refused with 403 should allow single-candidate in-page fallback")
	}
	if !shouldInPageFallbackSingleCandidate(mp4, errors.New("failed"), errors.New("exit 1"), "Server returned 567") {
		t.Error("direct MP4 refused with 567 in FFmpeg output should allow fallback")
	}
	if shouldInPageFallbackSingleCandidate(mp4, errors.New("timeout"), errors.New("exit 1"), "timed out") {
		t.Error("non-403/567 error must not trigger single-candidate in-page fallback")
	}
	hls := browserMediaCandidate{URL: "https://cdn.example/index.m3u8", Kind: "HLS", ContentType: "application/vnd.apple.mpegurl"}
	if shouldInPageFallbackSingleCandidate(hls, errors.New("HTTP Error 403"), nil, "") {
		t.Error("HLS manifest must not trigger single-candidate in-page fallback")
	}
	mpd := browserMediaCandidate{URL: "https://cdn.example/index.mpd", Kind: "DASH", ContentType: "application/dash+xml"}
	if shouldInPageFallbackSingleCandidate(mpd, errors.New("HTTP Error 403"), nil, "") {
		t.Error("DASH manifest must not trigger single-candidate in-page fallback")
	}
	pair := browserMediaCandidate{URL: "https://cdn.example/v.m4s", Kind: "DASH-Pair"}
	if shouldInPageFallbackSingleCandidate(pair, errors.New("HTTP Error 403"), nil, "") {
		t.Error("DASH-Pair must not trigger single-candidate fallback")
	}
}

func TestDASHMergeFFmpegArgs(t *testing.T) {
	vArgs := dashMergeFFmpegArgs("v.m4s", "a.m4s", "out.mp4", 0)
	wantV := []string{"-y", "-i", "v.m4s", "-i", "a.m4s", "-map", "0:v:0?", "-map", "1:v:0?", "-map", "0:a:0?", "-map", "1:a:0?", "-c", "copy", "-movflags", "+faststart", "out.mp4"}
	if !reflect.DeepEqual(vArgs, wantV) {
		t.Fatalf("video merge args mismatch:\ngot:  %v\nwant: %v", vArgs, wantV)
	}
	for _, m := range []int{2, 5} {
		if !reflect.DeepEqual(dashMergeFFmpegArgs("v.m4s", "a.m4s", "out.mp4", m), wantV) {
			t.Fatalf("mode %d should use video merge args", m)
		}
	}
	aArgs := dashMergeFFmpegArgs("v.m4s", "a.m4s", "out.mp3", 1)
	wantA := []string{"-y", "-i", "a.m4s", "-vn", "-q:a", "0", "out.mp3"}
	if !reflect.DeepEqual(aArgs, wantA) {
		t.Fatalf("audio merge args mismatch:\ngot:  %v\nwant: %v", aArgs, wantA)
	}
}

func TestCDPCaptureDASHPairAndPageCallCancel(t *testing.T) {
	t.Run("CDP events emit DASH-Pair once and finish populates tracks", func(t *testing.T) {
		c := captureFixture(t)
		captureEvent(c, "requestWillBeSent", "v1", map[string]interface{}{
			"type": "Fetch", "request": map[string]interface{}{"url": "https://cdn.example/t1.m4s?token=1"},
		})
		captureEvent(c, "responseReceived", "v1", map[string]interface{}{
			"response": map[string]interface{}{
				"status": float64(206), "mimeType": "application/octet-stream",
				"headers": map[string]interface{}{"Content-Range": "bytes 0-4095/13214902"},
			},
		})
		if len(c.candidates) != 0 {
			t.Fatal("single .m4s must not emit candidate")
		}
		captureEvent(c, "requestWillBeSent", "a1", map[string]interface{}{
			"type": "Fetch", "request": map[string]interface{}{"url": "https://cdn.example/t2.m4s?token=1"},
		})
		captureEvent(c, "responseReceived", "a1", map[string]interface{}{
			"response": map[string]interface{}{
				"status": float64(206), "mimeType": "application/octet-stream",
				"headers": map[string]interface{}{"Content-Range": "bytes 0-2047/3920403"},
			},
		})
		got := <-c.candidates
		if !got.isDASHPair() || got.Score != dashPairScore {
			t.Fatalf("expected DASH-Pair candidate, got %+v", got)
		}
		// Another range on the same track must not emit a duplicate candidate.
		captureEvent(c, "requestWillBeSent", "v2", map[string]interface{}{
			"type": "Fetch", "request": map[string]interface{}{"url": "https://cdn.example/t1.m4s?token=1"},
		})
		captureEvent(c, "responseReceived", "v2", map[string]interface{}{
			"response": map[string]interface{}{
				"status": float64(206), "mimeType": "application/octet-stream",
				"headers": map[string]interface{}{"Content-Range": "bytes 4096-8191/13214902"},
			},
		})
		if len(c.candidates) != 0 {
			t.Fatal("subsequent range on same track must not re-emit candidate")
		}
		finished := c.finish(got)
		if len(finished.DASHTracks) != 2 {
			t.Fatalf("expected 2 DASHTracks after finish, got %d", len(finished.DASHTracks))
		}
	})

	t.Run("pageCallContext cancels promptly and clears pending map", func(t *testing.T) {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = r.Close()
			_ = w.Close()
		})
		b := &cdpBrowser{
			conn:       &cdpPipe{w: w},
			readerDone: make(chan struct{}),
			nextID:     1,
			pending:    map[int]chan cdpWireMessage{},
			sessionID:  "sess-1",
		}
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(40*time.Millisecond, cancel)
		_, callErr := b.pageCallContext(ctx, "Runtime.evaluate", map[string]interface{}{"expression": "1"}, 5*time.Second)
		if !errors.Is(callErr, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", callErr)
		}
		b.idMu.Lock()
		remaining := len(b.pending)
		b.idMu.Unlock()
		if remaining != 0 {
			t.Fatalf("expected pending map to be cleared on cancel, got %d entries", remaining)
		}
	})

	t.Run("captureSession close is idempotent", func(t *testing.T) {
		released := 0
		s := &captureSession{release: func() { released++ }}
		s.close()
		s.close()
		if released != 1 {
			t.Fatalf("expected release once, got %d", released)
		}
		var nilSess *captureSession
		nilSess.close() // must not panic
	})
}

func TestRealFFmpegDASHMergeAndProbe(t *testing.T) {
	localAppData := os.Getenv("LOCALAPPDATA")
	if localAppData == "" {
		t.Skip("LOCALAPPDATA is not set")
	}
	binDir := filepath.Join(localAppData, "AIXAI-YTDLP-OneClick", "bin")
	ffmpegPath := filepath.Join(binDir, "ffmpeg.exe")
	ffprobePath := filepath.Join(binDir, "ffprobe.exe")
	if !validFile(ffmpegPath, 1<<20) || !validFile(ffprobePath, 1<<20) {
		t.Skip("ffmpeg.exe / ffprobe.exe not present in standard bin directory")
	}

	tmpDir := t.TempDir()
	videoM4S := filepath.Join(tmpDir, "video.m4s")
	audioM4S := filepath.Join(tmpDir, "audio.m4s")
	mergedMP4 := filepath.Join(tmpDir, "merged.mp4")
	outMP3 := filepath.Join(tmpDir, "audio.mp3")

	// Generate 3s video-only fragmented MP4 (.m4s)
	vCmd := exec.Command(ffmpegPath,
		"-y", "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=25",
		"-t", "3", "-c:v", "libx264", "-pix_fmt", "yuv420p",
		"-movflags", "frag_keyframe+empty_moov", "-f", "mp4", videoM4S,
	)
	if out, err := vCmd.CombinedOutput(); err != nil {
		t.Fatalf("create video.m4s failed: %v\n%s", err, string(out))
	}

	// Generate 3s audio-only fragmented MP4 (.m4s)
	aCmd := exec.Command(ffmpegPath,
		"-y", "-f", "lavfi", "-i", "sine=frequency=440:duration=3",
		"-c:a", "aac", "-movflags", "frag_keyframe+empty_moov", "-f", "mp4", audioM4S,
	)
	if out, err := aCmd.CombinedOutput(); err != nil {
		t.Fatalf("create audio.m4s failed: %v\n%s", err, string(out))
	}

	a := &app{
		appShared: &appShared{
			binDir:      binDir,
			ffmpegPath:  ffmpegPath,
			ffprobePath: ffprobePath,
		},
	}
	a.closing.Store(true)
	ctx := context.Background()

	// Verify leading 256 KiB probe distinguishes video-only (320x240) and audio-only tracks.
	writePrefix := func(src, dst string) {
		raw, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) > dashProbeChunkBytes {
			raw = raw[:dashProbeChunkBytes]
		}
		if err := os.WriteFile(dst, raw, 0644); err != nil {
			t.Fatal(err)
		}
	}
	vPrefix := filepath.Join(tmpDir, "video-prefix.m4s")
	aPrefix := filepath.Join(tmpDir, "audio-prefix.m4s")
	writePrefix(videoM4S, vPrefix)
	writePrefix(audioM4S, aPrefix)

	vInfo, err := a.probeMedia(ctx, vPrefix)
	if err != nil {
		t.Fatalf("probe video prefix failed: %v", err)
	}
	if !vInfo.HasVideo || vInfo.HasAudio || vInfo.Width != 320 || vInfo.Height != 240 {
		t.Fatalf("unexpected video prefix probe: %+v", vInfo)
	}
	aInfo, err := a.probeMedia(ctx, aPrefix)
	if err != nil {
		t.Fatalf("probe audio prefix failed: %v", err)
	}
	if aInfo.HasVideo || !aInfo.HasAudio {
		t.Fatalf("unexpected audio prefix probe: %+v", aInfo)
	}

	// Merge video + audio via mergeDASHFiles and probe merged MP4.
	if err := a.mergeDASHFiles(ctx, videoM4S, audioM4S, mergedMP4, 0); err != nil {
		t.Fatalf("mergeDASHFiles video+audio failed: %v", err)
	}
	mInfo, err := a.probeMedia(ctx, mergedMP4)
	if err != nil {
		t.Fatalf("probe merged.mp4 failed: %v", err)
	}
	if !mInfo.HasVideo || !mInfo.HasAudio || mInfo.Width != 320 || mInfo.Height != 240 {
		t.Fatalf("merged.mp4 stream info mismatch: %+v", mInfo)
	}
	if mInfo.Duration < 2.5 || mInfo.Duration > 3.5 {
		t.Fatalf("merged.mp4 duration out of expected range (~3s): %.2fs", mInfo.Duration)
	}
	t.Logf("merged.mp4 probe: %s (duration=%.2fs)", mInfo.summary(), mInfo.Duration)

	// Audio-only mode (mode == 1) converts audio.m4s -> audio.mp3.
	if err := a.mergeDASHFiles(ctx, "", audioM4S, outMP3, 1); err != nil {
		t.Fatalf("mergeDASHFiles audio-only failed: %v", err)
	}
	mp3Info, err := a.probeMedia(ctx, outMP3)
	if err != nil {
		t.Fatalf("probe audio.mp3 failed: %v", err)
	}
	if mp3Info.HasVideo || !mp3Info.HasAudio || mp3Info.Duration < 2.5 || mp3Info.Duration > 3.5 {
		t.Fatalf("audio.mp3 probe mismatch: %+v", mp3Info)
	}
	t.Logf("audio.mp3 probe: %s (duration=%.2fs)", mp3Info.summary(), mp3Info.Duration)

	// Also verify buildInPageFetchExpr does not contain Runtime.enable or raw unescaped quotes.
	expr, err := buildInPageFetchExpr(`https://cdn.example/a"b.m4s?x=1`, 0, 1023, false)
	if err != nil || strings.Contains(expr, "Runtime.enable") || !strings.Contains(expr, `\"`) {
		t.Fatalf("unexpected buildInPageFetchExpr result: err=%v expr=%s", err, expr)
	}
}
