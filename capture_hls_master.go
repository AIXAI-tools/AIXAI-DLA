//go:build windows

package main

import (
	"context"
	"fmt"
	"strings"
	"time"
)

const (
	// maxHLSMasterBytes bounds a playlist read while checking for a master manifest.
	maxHLSMasterBytes = 256 << 10
	// hlsMasterFetchTimeout bounds each individual playlist fetch.
	hlsMasterFetchTimeout = 15 * time.Second
	// maxHLSMasterAlternates limits how many HLS alternates are inspected.
	maxHLSMasterAlternates = 6
)

// fetchHLSPlaylist is a package variable so tests can stub playlist fetches
// without performing real network I/O.
var fetchHLSPlaylist = fetchForKey

// hlsMasterRefs parses an HLS master playlist and returns every referenced URI
// resolved against base: each variant URI following #EXT-X-STREAM-INF and each
// URI attribute of #EXT-X-MEDIA. Returns nil when the playlist is not a master
// playlist (no #EXT-X-STREAM-INF).
func hlsMasterRefs(playlist, base string) []string {
	var refs []string
	hasStreamInf := false
	expectURI := false
	for _, raw := range strings.Split(strings.ReplaceAll(playlist, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		switch {
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			hasStreamInf = true
			expectURI = true
		case strings.HasPrefix(line, "#EXT-X-MEDIA:"):
			if uri := strings.TrimSpace(hlsAttrs(line)["URI"]); uri != "" {
				refs = append(refs, resolveHLSURI(base, uri))
			}
		case expectURI && line != "" && !strings.HasPrefix(line, "#"):
			refs = append(refs, resolveHLSURI(base, line))
			expectURI = false
		}
	}
	if !hasStreamInf || len(refs) == 0 {
		return nil
	}
	return refs
}

func hlsRefsContain(refs []string, wantKey string) bool {
	for _, ref := range refs {
		if streamPathKey(ref) == wantKey {
			return true
		}
	}
	return false
}

// preferHLSMaster checks whether the chosen HLS candidate is a single-track
// media playlist while one of the captured alternates is the master playlist
// that references it. If so, it promotes that master playlist so video, audio,
// and subtitle tracks are handled together.
func (a *app) preferHLSMaster(ctx context.Context, chosen browserMediaCandidate, alternates []browserMediaCandidate) (browserMediaCandidate, []browserMediaCandidate) {
	if chosen.Kind != "HLS" || len(alternates) == 0 {
		return chosen, alternates
	}
	hasHLSAlt := false
	for _, alt := range alternates {
		if alt.Kind == "HLS" {
			hasHLSAlt = true
			break
		}
	}
	if !hasHLSAlt || a.stopRequested.Load() || ctx.Err() != nil {
		return chosen, alternates
	}

	fetch := func(c browserMediaCandidate) ([]byte, error) {
		fctx, cancel := context.WithTimeout(ctx, hlsMasterFetchTimeout)
		defer cancel()
		return fetchHLSPlaylist(fctx, c.URL, c.RequestHeaders, maxHLSMasterBytes)
	}

	if body, err := fetch(chosen); err == nil {
		if hlsMasterRefs(string(body), chosen.URL) != nil {
			return chosen, alternates
		}
	}

	chosenKey := streamPathKey(chosen.URL)
	checked, fetchErrs := 0, 0
	for i, alt := range alternates {
		if alt.Kind != "HLS" {
			continue
		}
		if checked >= maxHLSMasterAlternates || a.stopRequested.Load() || ctx.Err() != nil {
			break
		}
		checked++
		body, err := fetch(alt)
		if err != nil {
			fetchErrs++
			continue
		}
		refs := hlsMasterRefs(string(body), alt.URL)
		if refs == nil || !hlsRefsContain(refs, chosenKey) {
			continue
		}

		newC := chosen
		newC.URL = alt.URL
		if len(alt.RequestHeaders) > 0 {
			newC.RequestHeaders = alt.RequestHeaders
		}
		newC.ContentType = alt.ContentType
		newC.ContentLength = alt.ContentLength
		newC.PlayedURL = chosen.URL

		newAlts := make([]browserMediaCandidate, 0, len(alternates))
		newAlts = append(newAlts, chosen)
		newAlts = append(newAlts, alternates[:i]...)
		newAlts = append(newAlts, alternates[i+1:]...)

		a.postLog("✓ 擷取到的串流只有單一軌，改下載同一部影片的主清單（影像、聲音與字幕軌會一起處理）。\r\n")
		a.diagNote("改用主清單：" + describeCaptureCandidate(newC))
		return newC, newAlts
	}

	if fetchErrs > 0 {
		a.diagNote(fmt.Sprintf("主清單檢查：比對 %d 個 HLS 候選未切換（%d 個讀取失敗）", checked, fetchErrs))
	}
	return chosen, alternates
}
