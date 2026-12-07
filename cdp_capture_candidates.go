//go:build windows

package main

import (
	"fmt"
	"time"
)

func (capture *cdpCapture) isStatic(raw string) bool {
	if !capture.sharedAddress {
		return false
	}
	capture.stateMu.Lock()
	defer capture.stateMu.Unlock()
	k := adURLKey(raw)
	if capture.staticKeys[k] {
		return true
	}
	for _, src := range capture.redirectFrom[k] {
		if capture.staticKeys[src] {
			return true
		}
	}
	return false
}

func (capture *cdpCapture) targetEpisode() int {
	if capture.wantEp > 0 {
		return capture.wantEp
	}
	if capture.pageEpisode > 0 {
		return capture.pageEpisode
	}
	return episodeFromQuery(capture.rawURL)
}

func (capture *cdpCapture) pageJSONEpisode(streamURL string) int {
	if !capture.sharedAddress || streamURL == "" {
		return 0
	}
	capture.pageJSONMu.Lock()
	bodies := append([][]byte(nil), capture.pageJSON...)
	capture.pageJSONMu.Unlock()
	return pageJSONEpisodeForStream(bodies, streamURL)
}

// wrongEpisodeFor returns the episode number M != targetEpisode() when the
// shared-address page's play data names streamURL for another episode, or 0.
func (capture *cdpCapture) wrongEpisodeFor(streamURL string) int {
	want := capture.targetEpisode()
	if !capture.sharedAddress || want <= 0 || streamURL == "" {
		return 0
	}
	if ep := capture.pageJSONEpisode(streamURL); ep > 0 && ep != want {
		return ep
	}
	return 0
}

// staticConfirmedEpisode reports whether a static stream on a shared-address
// page is explicitly named as the wanted episode by the page's play JSON.
func (capture *cdpCapture) staticConfirmedEpisode(streamURL string) bool {
	want := capture.targetEpisode()
	if !capture.sharedAddress || want <= 0 || streamURL == "" {
		return false
	}
	return capture.pageJSONEpisode(streamURL) == want
}

func (capture *cdpCapture) noteWrongEpisode(streamURL string, other int) {
	capture.wrongEpisode = other
	if capture.a.rememberFreshStream(streamURL, other) {
		capture.a.postLog(fmt.Sprintf("ℹ 頁面播放資料標明這支串流屬於第 %d 集（目前要擷取第 %d 集），略過並繼續等待。\r\n", other, capture.targetEpisode()))
	}
}

func (capture *cdpCapture) finish(c browserMediaCandidate) browserMediaCandidate {
	if c.isDASHPair() {
		c.DASHTracks = capture.dashTracksSnapshot()
	}
	c = capture.withPageJSON(c)
	c.Alternates = captureAlternates(capture.seen, c.URL, func(u string) bool {
		return capture.isAd(u) || capture.isStatic(u) || capture.wrongEpisodeFor(u) > 0
	})
	// Read now: the tab goes back to a blank page when the capture ends.
	c.PageTitle = capture.b.pageTitle()
	return c
}

// notStatic returns the best stream seen that is not the page's own
// fallback video (see isStatic) and not named for another episode.
func (capture *cdpCapture) notStatic() (browserMediaCandidate, bool) {
	var out browserMediaCandidate
	for _, c := range capture.seen {
		if !capture.isAd(c.URL) && !capture.isStatic(c.URL) && capture.wrongEpisodeFor(c.URL) == 0 && betterCaptureCandidate(c, out) {
			out = c
		}
	}
	return out, out.URL != ""
}

// bestPlayable returns the best candidate in seen that is not an ad, not named
// for another episode, and either non-static or confirmed as this episode.
func (capture *cdpCapture) bestPlayable() (browserMediaCandidate, bool) {
	if c, ok := capture.notStatic(); ok {
		return c, true
	}
	var out browserMediaCandidate
	for _, c := range capture.seen {
		if !capture.isAd(c.URL) && capture.staticConfirmedEpisode(c.URL) && betterCaptureCandidate(c, out) {
			out = c
		}
	}
	return out, out.URL != ""
}

// staticSources: the HTML addresses a stream came from (itself or the
// addresses that redirected to it).
func (capture *cdpCapture) staticSources(raw string) []string {
	capture.stateMu.Lock()
	defer capture.stateMu.Unlock()
	var out []string
	k := adURLKey(raw)
	for _, s := range append([]string{k}, capture.redirectFrom[k]...) {
		if capture.staticKeys[s] {
			out = append(out, s)
		}
	}
	return out
}

// onlyStatic: the page has played nothing but its built-in video.
func (capture *cdpCapture) onlyStatic() bool {
	if capture.best.URL == "" || !capture.isStatic(capture.best.URL) {
		return false
	}
	_, other := capture.notStatic()
	return !other
}

func (capture *cdpCapture) onCandidate(c browserMediaCandidate) (browserMediaCandidate, error, bool) {
	if capture.isAd(c.URL) {
		return browserMediaCandidate{}, nil, false
	}
	// Episode-matched TikTok API streams are authoritative: return at once
	// instead of risking a preloaded neighbouring episode.
	if c.Score >= 200 {
		capture.a.postLog(fmt.Sprintf("✓ 已從頁面資料取得第 %d 集影片（%s；%s）。\r\n", capture.tiktokEpisode, hostOnly(c.URL), c.Kind))
		return c, nil, true
	}
	// For episode pages that require sign-in only the episode-matched stream is
	// trusted. Generic media requests on that page are preloaded
	// recommendations or other clips, never reliably the episode.
	if capture.isTikTokDrama {
		capture.tikDiag.media()
		return browserMediaCandidate{}, nil, false
	}
	c.EpisodeMatch = streamHasEpisode(c.URL, capture.pageEpisode) || capture.listed.matches(c.URL)
	if other := capture.listed.otherEpisode(c.URL); !c.EpisodeMatch && other > 0 {
		// The page data lists this stream for another episode: a
		// preloaded neighbour, never this one. Keep it for that
		// episode's turn, as its signature is current.
		if capture.a.rememberFreshStream(c.URL, other) {
			capture.a.postLog(fmt.Sprintf("ℹ 頁面預先載入了第 %d 集的串流，先記下來，輪到該集時直接使用。\r\n", other))
		}
		return browserMediaCandidate{}, nil, false
	}
	if other := capture.wrongEpisodeFor(c.URL); other > 0 {
		capture.noteWrongEpisode(c.URL, other)
		return browserMediaCandidate{}, nil, false
	}
	c.UsedByEpisode = capture.a.episodeGuard.streamUsedBy(c.URL)
	if c.isDASHPair() {
		updated := false
		for i := range capture.seen {
			if capture.seen[i].isDASHPair() {
				capture.seen[i] = c
				updated = true
				break
			}
		}
		if !updated && len(capture.seen) < 40 {
			capture.seen = append(capture.seen, c)
		}
	} else if key := candidateKey(c.URL); !capture.seenKeys[key] && len(capture.seen) < 40 {
		capture.seenKeys[key] = true
		capture.seen = append(capture.seen, c)
	}
	// The page's own fallback video ranks below any other stream.
	better := betterCaptureCandidate(c, capture.best) || (c.isDASHPair() && capture.best.isDASHPair() && len(c.DASHTracks) > len(capture.best.DASHTracks))
	if (better && (!capture.isStatic(c.URL) || capture.best.URL == "" || capture.isStatic(capture.best.URL))) ||
		(capture.best.URL != "" && capture.isStatic(capture.best.URL) && !capture.isStatic(c.URL)) {
		capture.best = c
		if capture.best.Score >= 125 {
			wait := 3500 * time.Millisecond
			if capture.pageEpisode > 0 && !capture.best.EpisodeMatch && (streamHasNumberSegment(capture.best.URL) || capture.hasListed || capture.best.UsedByEpisode > 0) {
				// The stream is numbered, but not with this page's
				// episode: likely a preloaded neighbouring episode, so
				// give the page's own episode stream time to show up.
				wait = 12 * time.Second
			}
			if capture.settle == nil {
				capture.settle = time.NewTimer(wait)
				capture.settleC = capture.settle.C
			} else {
				if !capture.settle.Stop() {
					select {
					case <-capture.settle.C:
					default:
					}
				}
				capture.settle.Reset(wait)
			}
		}
	}
	return browserMediaCandidate{}, nil, false
}

func (capture *cdpCapture) onSettle() (browserMediaCandidate, error, bool) {
	if capture.best.URL != "" && !capture.isTikTokDrama {
		// Ad <video> elements are checked on a timer; check once more
		// right before accepting, so an ad clip is never returned.
		capture.checkAdVideos()
		if capture.isAd(capture.best.URL) {
			capture.best = browserMediaCandidate{}
			return browserMediaCandidate{}, nil, false
		}
	}
	staticConfirmed := false
	if capture.best.URL != "" && capture.sharedAddress {
		capture.waitReads(2 * time.Second)
		if other := capture.wrongEpisodeFor(capture.best.URL); other > 0 {
			capture.noteWrongEpisode(capture.best.URL, other)
			if c, ok := capture.bestPlayable(); ok {
				capture.best = c
				staticConfirmed = capture.isStatic(c.URL)
			} else {
				capture.best = browserMediaCandidate{}
				return browserMediaCandidate{}, nil, false
			}
		} else if capture.isStatic(capture.best.URL) {
			if capture.staticConfirmedEpisode(capture.best.URL) {
				staticConfirmed = true
			} else if c, ok := capture.notStatic(); ok {
				capture.best = c
			} else {
				if !capture.staticNoticed {
					capture.staticNoticed = true
					capture.a.postLog(fmt.Sprintf("ℹ 網頁先播放了頁面內建的影片（常是每一集都相同的預覽），先等待播放器載入第 %d 集。\r\n", capture.targetEpisode()))
				}
				return browserMediaCandidate{}, nil, false
			}
		}
	}
	if capture.best.URL != "" {
		if staticConfirmed {
			capture.a.postLog(fmt.Sprintf("✓ 頁面播放資料標明這支串流就是第 %d 集（網頁內建的影片就是這一集）。\r\n", capture.targetEpisode()))
		}
		capture.a.postLog(fmt.Sprintf("✓ DevTools 捕捉到 %s 媒體（%s）。\r\n", capture.best.Kind, hostOnly(capture.best.URL)))
		if capture.pageEpisode > 0 && capture.best.EpisodeMatch {
			capture.a.postLog(fmt.Sprintf("✓ 串流網址與第 %d 集相符。\r\n", capture.pageEpisode))
		} else if capture.best.UsedByEpisode > 0 {
			capture.a.postLog(fmt.Sprintf("⚠ 頁面只載入了第 %d 集已下載過的串流，仍先下載並比對內容。\r\n", capture.best.UsedByEpisode))
		} else if capture.pageEpisode > 0 && (streamHasNumberSegment(capture.best.URL) || capture.hasListed) {
			capture.a.postLog(fmt.Sprintf("⚠ 沒有找到確定屬於第 %d 集的串流，改用目前播放的串流。\r\n", capture.pageEpisode))
		}
		capture.awaitSubtitles()
		capture.awaitHLSKey()
		return capture.finish(capture.best), nil, true
	}
	return browserMediaCandidate{}, nil, false
}
