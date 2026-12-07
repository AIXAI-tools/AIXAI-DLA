//go:build windows

package main

import (
	"strings"
	"testing"
)

func TestPageJSONEpisodeForStream(t *testing.T) {
	ep1Body := []byte(`{"data":{"episode_id":75106589,"title_id":214318534,"episode_no":1,"protocol":"mp4","auto_next":true,` +
		`"selected":{"quality":"720p","codec":"h264","protocol":"mp4","url":"https://cdn.example.com/oEP1-720?auth_key=1"},` +
		`"streams":[{"quality":"720p","codec":"h264","protocol":"mp4","url":"https://cdn.example.com/oEP1-720?auth_key=1"},` +
		`{"quality":"1080p","codec":"h264","protocol":"mp4","url":"https://cdn.example.com/oEP1-1080?auth_key=1"}]}}`)
	ep2Body := []byte(`{"data":{"episode_id":75106590,"title_id":214318534,"episode_no":2,"protocol":"mp4",` +
		`"selected":{"quality":"720p","url":"https://cdn.example.com/oEP2-720?auth_key=2"},` +
		`"streams":[{"quality":"720p","url":"https://cdn.example.com/oEP2-720?auth_key=2"}]}}`)
	noEpBody := []byte(`{"data":{"selected":{"url":"https://cdn.example.com/oEP1-720?auth_key=1"}}}`)
	listBody := []byte(`{"episodes":[{"episodeNumber":3,"url":"https://cdn.example.com/oEP3.mp4?k=a"},{"episode":"4","url":"https://cdn.example.com/oEP4.mp4?k=b"}]}`)
	reassignedBody := []byte(`{"data":{"episode_no":5,"selected":{"url":"https://cdn.example.com/oEP1-720?auth_key=new"}}}`)

	cases := []struct {
		name      string
		bodies    [][]byte
		streamURL string
		want      int
	}{
		{
			name:      "episode found in selected",
			bodies:    [][]byte{ep1Body},
			streamURL: "https://cdn.example.com/oEP1-720?auth_key=1",
			want:      1,
		},
		{
			name:      "episode found in streams rendition",
			bodies:    [][]byte{ep1Body},
			streamURL: "https://cdn.example.com/oEP1-1080?auth_key=1",
			want:      1,
		},
		{
			name:      "query differs still matches",
			bodies:    [][]byte{ep1Body},
			streamURL: "https://cdn.example.com/oEP1-720?auth_key=different&br=990",
			want:      1,
		},
		{
			name:      "URL only in another episode body returns that number",
			bodies:    [][]byte{ep1Body, ep2Body},
			streamURL: "https://cdn.example.com/oEP2-720?auth_key=other",
			want:      2,
		},
		{
			name:      "no episode key returns 0",
			bodies:    [][]byte{noEpBody},
			streamURL: "https://cdn.example.com/oEP1-720?auth_key=1",
			want:      0,
		},
		{
			name:      "newest body wins when bodies disagree",
			bodies:    [][]byte{ep1Body, reassignedBody},
			streamURL: "https://cdn.example.com/oEP1-720?auth_key=1",
			want:      5,
		},
		{
			name:      "nested list matches specific episode entry",
			bodies:    [][]byte{listBody},
			streamURL: "https://cdn.example.com/oEP4.mp4?k=z",
			want:      4,
		},
		{
			name:      "malformed and empty bodies ignored",
			bodies:    [][]byte{nil, []byte("not json"), ep1Body},
			streamURL: "https://cdn.example.com/oEP1-720?auth_key=1",
			want:      1,
		},
		{
			name:      "empty stream URL returns 0",
			bodies:    [][]byte{ep1Body},
			streamURL: "",
			want:      0,
		},
		{
			name:      "unknown stream URL returns 0",
			bodies:    [][]byte{ep1Body, ep2Body},
			streamURL: "https://cdn.example.com/oEP9-720?auth_key=9",
			want:      0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := pageJSONEpisodeForStream(tc.bodies, tc.streamURL); got != tc.want {
				t.Fatalf("pageJSONEpisodeForStream() = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestCDPCaptureStaticStreamConfirmedByPlayJSON(t *testing.T) {
	c := captureFixture(t)
	c.sharedAddress = true
	c.rawURL = "https://site.example/film/show-123/watch?ep=1"
	c.pageEpisode = 0
	c.wantEp = 1

	// Deterministically reproduce the timing order where the built-in <video>
	// redirects to episode 1's stream BEFORE the player's own request arrives,
	// marking the shared path as static.
	builtIn := "https://site.example/stream/75106589.mp4"
	ep1Stream := "https://cdn.example.com/oEP1-720?auth_key=1"
	ep1HD := "https://cdn.example.com/oEP1-1080?auth_key=1"
	c.staticKeys[adURLKey(builtIn)] = true
	captureEvent(c, "requestWillBeSent", "builtin", map[string]interface{}{
		"type":    "Media",
		"request": map[string]interface{}{"url": builtIn},
	})
	captureEvent(c, "requestWillBeSent", "builtin", map[string]interface{}{
		"type":             "Media",
		"request":          map[string]interface{}{"url": ep1Stream},
		"redirectResponse": map[string]interface{}{},
	})
	if !c.isStatic(ep1Stream) {
		t.Fatal("redirected built-in stream must be marked static")
	}

	c.pageJSON = [][]byte{[]byte(`{"data":{"episode_no":1,"selected":{"quality":"720p","codec":"h264","url":"` + ep1Stream + `"},` +
		`"streams":[{"quality":"720p","codec":"h264","url":"` + ep1Stream + `"},{"quality":"1080p","codec":"h264","url":"` + ep1HD + `"}]}}`)}

	cand := browserMediaCandidate{URL: "https://cdn.example.com/oEP1-720?auth_key=2", Kind: "MP4", Score: 147}
	if _, err, done := c.onCandidate(cand); done || err != nil {
		t.Fatalf("onCandidate should wait for settle: done=%v err=%v", done, err)
	}
	got, err, done := c.onSettle()
	if !done || err != nil {
		t.Fatalf("confirmed static stream should be accepted on settle: done=%v err=%v", done, err)
	}
	if got.URL != cand.URL {
		t.Fatalf("got URL %q, want %q", got.URL, cand.URL)
	}
	if c.staticNoticed || c.reloaded {
		t.Fatalf("confirmed static stream must not trigger preview wait or reload: staticNoticed=%v reloaded=%v", c.staticNoticed, c.reloaded)
	}
	// Quality upgrade still upgrades episode 1 within its own rendition list.
	best, played, ok := betterVariantFromPageJSON(got.PageJSON, got.URL, 0)
	if !ok || best.URL != ep1HD || played.sizeText() != "720p" {
		t.Fatalf("expected upgrade to ep1 1080p: ok=%v best=%+v played=%+v", ok, best, played)
	}
}

func TestCDPCaptureRejectsWrongEpisodeFromPlayJSON(t *testing.T) {
	ep2JSON := []byte(`{"data":{"episode_no":2,"selected":{"quality":"720p","url":"https://cdn.example.com/oEP2-720?auth_key=2"}}}`)

	t.Run("rejected on candidate when play JSON already present", func(t *testing.T) {
		c := captureFixture(t)
		c.sharedAddress = true
		c.rawURL = "https://site.example/film/show-123/watch?ep=1"
		c.pageEpisode = 0
		c.wantEp = 1
		c.pageJSON = [][]byte{ep2JSON}

		ep2 := browserMediaCandidate{URL: "https://cdn.example.com/oEP2-720?auth_key=fresh", Kind: "MP4", Score: 147}
		if _, err, done := c.onCandidate(ep2); done || err != nil {
			t.Fatalf("wrong episode must be dropped, not returned: done=%v err=%v", done, err)
		}
		if c.best.URL != "" || len(c.seen) != 0 {
			t.Fatalf("wrong episode must not become best or seen: best=%+v seen=%d", c.best, len(c.seen))
		}
		if got := c.a.freshStreamFor([]string{"https://cdn.example.com/oEP2-720?auth_key=old"}); got != ep2.URL {
			t.Fatalf("expected wrong episode stream to be remembered for its own turn, got %q", got)
		}
		_, err := c.onDeadline()
		if err == nil || !strings.Contains(err.Error(), "網頁播放的是第 2 集，不是第 1 集") {
			t.Fatalf("expected wrong-episode deadline error, got %v", err)
		}
	})

	t.Run("rejected on settle when play JSON arrives after candidate", func(t *testing.T) {
		c := captureFixture(t)
		c.sharedAddress = true
		c.rawURL = "https://site.example/film/show-123/watch?ep=1"
		c.pageEpisode = 0
		c.wantEp = 1

		ep2 := browserMediaCandidate{URL: "https://cdn.example.com/oEP2-720?auth_key=2", Kind: "MP4", Score: 147}
		if _, err, done := c.onCandidate(ep2); done || err != nil {
			t.Fatalf("onCandidate unexpected: done=%v err=%v", done, err)
		}
		c.pageJSON = [][]byte{ep2JSON}
		if _, err, done := c.onSettle(); done || err != nil {
			t.Fatalf("onSettle must drop wrong episode and keep waiting: done=%v err=%v", done, err)
		}
		if c.best.URL != "" {
			t.Fatalf("best should be cleared after dropping wrong episode, got %q", c.best.URL)
		}
		_, err := c.onDeadline()
		if err == nil || !strings.Contains(err.Error(), "網頁播放的是第 2 集，不是第 1 集") {
			t.Fatalf("expected wrong-episode deadline error, got %v", err)
		}
	})

	t.Run("static wrong episode rejected on hint and deadline", func(t *testing.T) {
		c := captureFixture(t)
		c.sharedAddress = true
		c.rawURL = "https://site.example/film/show-123/watch?ep=1"
		c.pageEpisode = 0
		c.wantEp = 1
		c.reloaded = true

		ep2 := browserMediaCandidate{URL: "https://cdn.example.com/oEP2-720?auth_key=2", Kind: "MP4", Score: 147}
		c.staticKeys[adURLKey(ep2.URL)] = true
		if _, err, done := c.onCandidate(ep2); done || err != nil {
			t.Fatalf("onCandidate unexpected: done=%v err=%v", done, err)
		}
		c.pageJSON = [][]byte{ep2JSON}
		if _, err, done := c.onHint(); done || err != nil {
			t.Fatalf("onHint must not accept wrong episode: done=%v err=%v", done, err)
		}
		if c.best.URL != "" {
			t.Fatalf("onHint should clear wrong-episode static best, got %q", c.best.URL)
		}
		_, err := c.onDeadline()
		if err == nil || !strings.Contains(err.Error(), "網頁播放的是第 2 集，不是第 1 集") {
			t.Fatalf("expected wrong-episode deadline error, got %v", err)
		}
	})

	t.Run("non-shared-address page is unchanged", func(t *testing.T) {
		c := captureFixture(t)
		c.sharedAddress = false
		c.rawURL = "https://site.example/play/123/1"
		c.pageEpisode = 1
		c.wantEp = 1
		c.pageJSON = [][]byte{ep2JSON}

		ep2 := browserMediaCandidate{URL: "https://cdn.example.com/oEP2-720?auth_key=2", Kind: "MP4", Score: 147}
		if _, err, done := c.onCandidate(ep2); done || err != nil {
			t.Fatalf("onCandidate unexpected: done=%v err=%v", done, err)
		}
		got, err, done := c.onSettle()
		if !done || err != nil || got.URL != ep2.URL {
			t.Fatalf("non-shared-address page must keep old behaviour: done=%v err=%v got=%+v", done, err, got)
		}
	})
}

func TestCDPCaptureStaticWithoutPlayJSONKeepsOldBehaviour(t *testing.T) {
	cases := []struct {
		name     string
		pageJSON [][]byte
	}{
		{name: "no JSON", pageJSON: nil},
		{name: "JSON without episode number", pageJSON: [][]byte{[]byte(`{"data":{"selected":{"url":"https://cdn.example.com/preview.mp4"}}}`)}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := captureFixture(t)
			c.sharedAddress = true
			c.rawURL = "https://site.example/film/show-123/watch?ep=1"
			c.pageEpisode = 0
			c.wantEp = 1
			c.pageJSON = tc.pageJSON

			preview := browserMediaCandidate{URL: "https://cdn.example.com/preview.mp4", Kind: "MP4", Score: 147}
			c.staticKeys[adURLKey(preview.URL)] = true
			if _, err, done := c.onCandidate(preview); done || err != nil {
				t.Fatalf("onCandidate unexpected: done=%v err=%v", done, err)
			}
			if _, err, done := c.onSettle(); done || err != nil {
				t.Fatalf("static preview without episode confirmation must keep waiting: done=%v err=%v", done, err)
			}
			if !c.staticNoticed {
				t.Fatal("expected staticNoticed to be set")
			}
			_, err := c.onDeadline()
			if err == nil || !strings.Contains(err.Error(), "只播放了頁面內建的影片") {
				t.Fatalf("expected old static-only deadline error, got %v", err)
			}
		})
	}
}

func TestErrEpisodeRepeatedMessage(t *testing.T) {
	err := &errEpisodeRepeated{ep: 2, sameAs: 1}
	want := "第 2 集下載到的影片與第 1 集完全相同：其中一集可能抓錯了，已停止以免存下重複的影片"
	if got := err.Error(); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}
