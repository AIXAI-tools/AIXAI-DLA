//go:build windows

package main

import (
	"fmt"
	"strings"
	"testing"
)

const checkPageSample = `<!doctype html><html><head><meta charset="utf-8"><title>Loading</title></head>` +
	`<body>Checking your browser...<script>try{document.cookie="ck="+Date.now().toString(36)+";path=/;max-age=7200";` +
	`location.reload();}catch(e){document.body.innerHTML="Please enable cookies.";}</script>` +
	`<noscript>Please enable JavaScript to continue.</noscript></body></html>`

func TestIsBrowserCheckPage(t *testing.T) {
	if !isBrowserCheckPage(checkPageSample) {
		t.Fatal("interstitial not recognised")
	}
	noText := strings.Replace(checkPageSample, "Checking your browser...", "", 1)
	if !isBrowserCheckPage(noText) {
		t.Fatal("cookie+reload interstitial without the text not recognised")
	}
	if isBrowserCheckPage(`<html><body><video src="a.mp4"></video></body></html>`) {
		t.Fatal("ordinary page taken for an interstitial")
	}
	big := checkPageSample + strings.Repeat("<p>text</p>", 3000)
	if isBrowserCheckPage(big) {
		t.Fatal("a full page that merely mentions the words taken for an interstitial")
	}
}

func TestBrowserPageUsable(t *testing.T) {
	if browserPageUsable(checkPageSample) {
		t.Fatal("interstitial accepted")
	}
	if browserPageUsable("abc") {
		t.Fatal("empty placeholder accepted")
	}
	var b strings.Builder
	b.WriteString(`<html><script>self.__data={"episodes":[`)
	for ep := 1; ep <= 5; ep++ {
		if ep > 1 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"episode":%d,"play_url":"https:\/\/cdn.example.test\/v\/%d\/index.m3u8"}`, ep, ep)
	}
	b.WriteString(`]}</script></html>`)
	page := b.String()
	if !browserPageUsable(page) {
		t.Fatal("small page with episode data rejected")
	}
	streams, listed, _ := pageEpisodeStreams(page, 3)
	if !listed || len(streams) != 1 || !strings.Contains(streams[0], "/v/3/") {
		t.Fatalf("episode 3 streams = %v (listed %v)", streams, listed)
	}
	if !browserPageUsable(strings.Repeat("<p>x</p>", 2000)) {
		t.Fatal("full page without episode data rejected")
	}
}
