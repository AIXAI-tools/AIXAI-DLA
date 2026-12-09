//go:build windows

package main

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func stubFetchHLSPlaylist(t *testing.T, fn func(ctx context.Context, raw string, headers map[string]string, limit int64) ([]byte, error)) {
	t.Helper()
	orig := fetchHLSPlaylist
	fetchHLSPlaylist = fn
	t.Cleanup(func() { fetchHLSPlaylist = orig })
}

func TestHLSMasterRefs(t *testing.T) {
	base := "https://cdn.example.com/video/ep1/manifest.m3u8"

	tests := []struct {
		name     string
		playlist string
		want     []string
	}{
		{
			name: "master with STREAM-INF and EXT-X-MEDIA relative and absolute CRLF",
			playlist: "#EXTM3U\r\n" +
				"#EXT-X-VERSION:4\r\n" +
				"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aac\",NAME=\"English\",URI=\"audio-aac-en.m3u8\"\r\n" +
				"#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID=\"subs\",NAME=\"English\",URI=\"https://cdn.example.com/subs/ep1/text-srt-en.m3u8\"\r\n" +
				"#EXT-X-STREAM-INF:BANDWIDTH=1200000,RESOLUTION=544x960,AUDIO=\"aac\",SUBTITLES=\"subs\"\r\n" +
				"avc_544x960.m3u8\r\n" +
				"#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=432x768,AUDIO=\"aac\"\r\n" +
				"https://cdn.example.com/video/ep1/avc_432x768.m3u8?sig=abc\r\n",
			want: []string{
				"https://cdn.example.com/video/ep1/audio-aac-en.m3u8",
				"https://cdn.example.com/subs/ep1/text-srt-en.m3u8",
				"https://cdn.example.com/video/ep1/avc_544x960.m3u8",
				"https://cdn.example.com/video/ep1/avc_432x768.m3u8?sig=abc",
			},
		},
		{
			name: "media playlist returns nil",
			playlist: "#EXTM3U\n" +
				"#EXT-X-VERSION:6\n" +
				"#EXT-X-TARGETDURATION:6\n" +
				"#EXTINF:6.0,\n" +
				"seg_0001.m4s\n" +
				"#EXT-X-ENDLIST\n",
			want: nil,
		},
		{
			name:     "empty playlist returns nil",
			playlist: "",
			want:     nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := hlsMasterRefs(tc.playlist, base)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("hlsMasterRefs() =\n  %#v\nwant:\n  %#v", got, tc.want)
			}
		})
	}
}

const sampleMediaPlaylist = "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXTINF:6.0,\nseg0.m4s\n#EXT-X-ENDLIST\n"

const sampleMasterPlaylist = "#EXTM3U\n" +
	"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aac\",NAME=\"en\",URI=\"audio-aac-en.m3u8\"\n" +
	"#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID=\"subs\",NAME=\"en\",URI=\"text-srt-en.m3u8\"\n" +
	"#EXT-X-STREAM-INF:BANDWIDTH=1200000,RESOLUTION=544x960,AUDIO=\"aac\",SUBTITLES=\"subs\"\n" +
	"avc_544x960.m3u8\n" +
	"#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=432x768,AUDIO=\"aac\",SUBTITLES=\"subs\"\n" +
	"avc_432x768.m3u8\n"

func TestPreferHLSMaster_ReportedCase(t *testing.T) {
	base := "https://cdn.example.com/video/abc123/"
	chosenURL := base + "avc_544x960.m3u8"
	subURL := base + "text-srt-en.m3u8"
	audioURL := base + "audio-aac-en.m3u8"
	lowURL := base + "avc_432x768.m3u8"
	masterURL := base + "manifest.m3u8"

	bodies := map[string]string{
		chosenURL: sampleMediaPlaylist,
		subURL:    sampleMediaPlaylist,
		audioURL:  sampleMediaPlaylist,
		lowURL:    sampleMediaPlaylist,
		masterURL: sampleMasterPlaylist,
	}

	stubFetchHLSPlaylist(t, func(ctx context.Context, raw string, headers map[string]string, limit int64) ([]byte, error) {
		if limit != maxHLSMasterBytes {
			t.Errorf("limit = %d, want %d", limit, maxHLSMasterBytes)
		}
		if _, ok := ctx.Deadline(); !ok {
			t.Errorf("fetch %s missing timeout deadline", raw)
		}
		body, ok := bodies[raw]
		if !ok {
			return nil, errors.New("not found")
		}
		return []byte(body), nil
	})

	a := &app{appShared: &appShared{}, diag: &itemDiag{}}
	subs := []pageSubtitle{{URL: "https://cdn.example.com/sub.vtt", Lang: "en"}}
	chosen := browserMediaCandidate{
		URL:            chosenURL,
		Kind:           "HLS",
		Score:          150,
		PageTitle:      "Episode 1",
		Subtitles:      subs,
		EpisodeMatch:   true,
		RequestHeaders: map[string]string{"Referer": "https://cdn.example.com/watch/1"},
	}
	alts := []browserMediaCandidate{
		{URL: subURL, Kind: "HLS", Score: 150},
		{URL: audioURL, Kind: "HLS", Score: 150},
		{URL: lowURL, Kind: "HLS", Score: 150},
		{
			URL:            masterURL,
			Kind:           "HLS",
			Score:          150,
			ContentType:    "application/vnd.apple.mpegurl",
			ContentLength:  512,
			RequestHeaders: map[string]string{"Referer": "https://cdn.example.com/watch/1", "Authorization": "Bearer tok"},
		},
	}

	gotC, gotAlts := a.preferHLSMaster(context.Background(), chosen, alts)

	if gotC.URL != masterURL {
		t.Fatalf("got URL %q, want %q", gotC.URL, masterURL)
	}
	if gotC.PlayedURL != chosenURL {
		t.Fatalf("got PlayedURL %q, want %q", gotC.PlayedURL, chosenURL)
	}
	if gotC.PageTitle != "Episode 1" {
		t.Fatalf("PageTitle lost: %q", gotC.PageTitle)
	}
	if !reflect.DeepEqual(gotC.Subtitles, subs) {
		t.Fatalf("Subtitles lost: %#v", gotC.Subtitles)
	}
	if !gotC.EpisodeMatch {
		t.Fatalf("EpisodeMatch lost")
	}
	if gotC.ContentType != "application/vnd.apple.mpegurl" || gotC.ContentLength != 512 {
		t.Fatalf("ContentType/ContentLength = %q/%d, want application/vnd.apple.mpegurl/512", gotC.ContentType, gotC.ContentLength)
	}
	if gotC.RequestHeaders["Authorization"] != "Bearer tok" {
		t.Fatalf("RequestHeaders not updated from master: %#v", gotC.RequestHeaders)
	}

	wantAltURLs := []string{chosenURL, subURL, audioURL, lowURL}
	if len(gotAlts) != len(wantAltURLs) {
		t.Fatalf("len(gotAlts) = %d, want %d", len(gotAlts), len(wantAltURLs))
	}
	for i, want := range wantAltURLs {
		if gotAlts[i].URL != want {
			t.Fatalf("gotAlts[%d].URL = %q, want %q", i, gotAlts[i].URL, want)
		}
	}
	if !strings.Contains(a.sessionLogText(), "擷取到的串流只有單一軌，改下載同一部影片的主清單") {
		t.Fatalf("expected user log line, got %q", a.sessionLogText())
	}
	if len(a.diag.Steps) == 0 || !strings.Contains(strings.Join(a.diag.Steps[0].Notes, "\n"), "改用主清單：") {
		t.Fatalf("expected diagNote about master switch, got %#v", a.diag.Steps)
	}
}

func TestPreferHLSMaster_Cases(t *testing.T) {
	base := "https://cdn.example.com/video/ep1/"

	t.Run("chosen already master leaves unchanged and does not fetch alternates", func(t *testing.T) {
		var fetched []string
		stubFetchHLSPlaylist(t, func(_ context.Context, raw string, _ map[string]string, _ int64) ([]byte, error) {
			fetched = append(fetched, raw)
			return []byte(sampleMasterPlaylist), nil
		})
		a := &app{appShared: &appShared{}}
		chosen := browserMediaCandidate{URL: base + "manifest.m3u8", Kind: "HLS"}
		alts := []browserMediaCandidate{{URL: base + "avc_544x960.m3u8", Kind: "HLS"}}

		gotC, gotAlts := a.preferHLSMaster(context.Background(), chosen, alts)
		if gotC.URL != chosen.URL || gotC.PlayedURL != "" || len(gotAlts) != 1 || gotAlts[0].URL != alts[0].URL {
			t.Fatalf("unexpected change: %+v %+v", gotC, gotAlts)
		}
		if len(fetched) != 1 || fetched[0] != chosen.URL {
			t.Fatalf("expected only chosen to be fetched, got %v", fetched)
		}
	})

	t.Run("master listing different path leaves unchanged", func(t *testing.T) {
		otherMaster := "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1200000\nhttps://cdn.example.com/video/ep2/avc_544x960.m3u8\n"
		stubFetchHLSPlaylist(t, func(_ context.Context, raw string, _ map[string]string, _ int64) ([]byte, error) {
			if strings.HasSuffix(raw, "manifest.m3u8") {
				return []byte(otherMaster), nil
			}
			return []byte(sampleMediaPlaylist), nil
		})
		a := &app{appShared: &appShared{}}
		chosen := browserMediaCandidate{URL: base + "avc_544x960.m3u8", Kind: "HLS"}
		alts := []browserMediaCandidate{{URL: "https://cdn.example.com/video/ep2/manifest.m3u8", Kind: "HLS"}}

		gotC, gotAlts := a.preferHLSMaster(context.Background(), chosen, alts)
		if gotC.URL != chosen.URL || gotC.PlayedURL != "" || len(gotAlts) != 1 {
			t.Fatalf("other episode master should not match: %+v", gotC)
		}
	})

	t.Run("fetch error on every URL leaves unchanged", func(t *testing.T) {
		stubFetchHLSPlaylist(t, func(_ context.Context, _ string, _ map[string]string, _ int64) ([]byte, error) {
			return nil, errors.New("HTTP 503")
		})
		a := &app{appShared: &appShared{}, diag: &itemDiag{}}
		chosen := browserMediaCandidate{URL: base + "avc_544x960.m3u8", Kind: "HLS"}
		alts := []browserMediaCandidate{
			{URL: base + "audio-aac-en.m3u8", Kind: "HLS"},
			{URL: base + "manifest.m3u8", Kind: "HLS"},
		}

		gotC, gotAlts := a.preferHLSMaster(context.Background(), chosen, alts)
		if gotC.URL != chosen.URL || gotC.PlayedURL != "" || len(gotAlts) != 2 {
			t.Fatalf("fetch errors should leave unchanged: %+v", gotC)
		}
		if a.sessionLogText() != "" {
			t.Fatalf("expected no user-facing warning on fetch errors, got %q", a.sessionLogText())
		}
	})

	t.Run("query string differs between master ref and chosen URL still matches", func(t *testing.T) {
		masterWithQuery := "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1200000\navc_544x960.m3u8?token=from_master&exp=200\n"
		stubFetchHLSPlaylist(t, func(_ context.Context, raw string, _ map[string]string, _ int64) ([]byte, error) {
			if strings.Contains(raw, "manifest.m3u8") {
				return []byte(masterWithQuery), nil
			}
			return []byte(sampleMediaPlaylist), nil
		})
		a := &app{appShared: &appShared{}}
		chosen := browserMediaCandidate{
			URL:            base + "avc_544x960.m3u8?token=from_browser&exp=100",
			Kind:           "HLS",
			RequestHeaders: map[string]string{"Referer": "https://cdn.example.com/"},
		}
		alts := []browserMediaCandidate{
			{URL: base + "manifest.m3u8?token=master_tok", Kind: "HLS"},
		}

		gotC, gotAlts := a.preferHLSMaster(context.Background(), chosen, alts)
		if gotC.URL != alts[0].URL {
			t.Fatalf("got URL %q, want %q", gotC.URL, alts[0].URL)
		}
		if gotC.PlayedURL != chosen.URL {
			t.Fatalf("got PlayedURL %q, want %q", gotC.PlayedURL, chosen.URL)
		}
		// Master had empty RequestHeaders, so chosen's headers should be preserved.
		if gotC.RequestHeaders["Referer"] != "https://cdn.example.com/" {
			t.Fatalf("expected chosen RequestHeaders preserved when master has none, got %#v", gotC.RequestHeaders)
		}
		if len(gotAlts) != 1 || gotAlts[0].URL != chosen.URL {
			t.Fatalf("unexpected alternates: %+v", gotAlts)
		}
	})

	t.Run("non-HLS chosen never calls fetch stub", func(t *testing.T) {
		calls := 0
		stubFetchHLSPlaylist(t, func(_ context.Context, _ string, _ map[string]string, _ int64) ([]byte, error) {
			calls++
			return nil, errors.New("should not be called")
		})
		a := &app{appShared: &appShared{}}
		alts := []browserMediaCandidate{{URL: base + "manifest.m3u8", Kind: "HLS"}}
		for _, kind := range []string{"MP4", "DASH", "DASH-Pair", "Video"} {
			chosen := browserMediaCandidate{URL: base + "video.mp4", Kind: kind}
			gotC, gotAlts := a.preferHLSMaster(context.Background(), chosen, alts)
			if gotC.URL != chosen.URL || len(gotAlts) != 1 {
				t.Fatalf("kind %s modified unexpectedly", kind)
			}
		}
		if calls != 0 {
			t.Fatalf("fetchHLSPlaylist called %d times for non-HLS candidates, want 0", calls)
		}
	})

	t.Run("more than 6 HLS alternates performs at most 6 plus 1 fetches", func(t *testing.T) {
		calls := 0
		stubFetchHLSPlaylist(t, func(_ context.Context, _ string, _ map[string]string, _ int64) ([]byte, error) {
			calls++
			return []byte(sampleMediaPlaylist), nil
		})
		a := &app{appShared: &appShared{}}
		chosen := browserMediaCandidate{URL: base + "chosen.m3u8", Kind: "HLS"}
		var alts []browserMediaCandidate
		for i := 0; i < 10; i++ {
			alts = append(alts, browserMediaCandidate{
				URL:  fmt.Sprintf("%salt_%d.m3u8", base, i),
				Kind: "HLS",
			})
		}

		gotC, gotAlts := a.preferHLSMaster(context.Background(), chosen, alts)
		if gotC.URL != chosen.URL || len(gotAlts) != 10 {
			t.Fatalf("unexpected change: %+v len=%d", gotC, len(gotAlts))
		}
		if calls != maxHLSMasterAlternates+1 {
			t.Fatalf("fetch count = %d, want %d", calls, maxHLSMasterAlternates+1)
		}
	})

	t.Run("cancelled context or stopRequested skips fetches", func(t *testing.T) {
		calls := 0
		stubFetchHLSPlaylist(t, func(_ context.Context, _ string, _ map[string]string, _ int64) ([]byte, error) {
			calls++
			return []byte(sampleMasterPlaylist), nil
		})
		chosen := browserMediaCandidate{URL: base + "avc_544x960.m3u8", Kind: "HLS"}
		alts := []browserMediaCandidate{{URL: base + "manifest.m3u8", Kind: "HLS"}}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		a := &app{appShared: &appShared{}}
		gotC, _ := a.preferHLSMaster(ctx, chosen, alts)
		if gotC.URL != chosen.URL || calls != 0 {
			t.Fatalf("cancelled ctx should not fetch: url=%q calls=%d", gotC.URL, calls)
		}

		a2 := &app{appShared: &appShared{}}
		a2.stopRequested.Store(true)
		gotC2, _ := a2.preferHLSMaster(context.Background(), chosen, alts)
		if gotC2.URL != chosen.URL || calls != 0 {
			t.Fatalf("stopRequested should not fetch: url=%q calls=%d", gotC2.URL, calls)
		}
	})
}
