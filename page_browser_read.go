//go:build windows

package main

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"
	"time"
)

// Some sites answer a plain page request with a short "checking your
// browser" interstitial: a script sets a cookie and reloads, and only then
// does the real page (with its episode data) arrive. The program does not
// imitate that script. Instead the capture browser, a real browser, opens the
// page the normal way and the program reads the page document it received;
// the episode data then works as it did before (page_episodes.go), so a
// capture never has to guess among the neighbouring episodes a player
// preloads.

const maxBrowserCheckPageBytes = 16 * 1024

// isBrowserCheckPage reports whether body is such an interstitial.
func isBrowserCheckPage(body string) bool {
	if len(body) > maxBrowserCheckPageBytes {
		return false
	}
	low := strings.ToLower(body)
	if strings.Contains(low, "checking your browser") {
		return true
	}
	return strings.Contains(low, "document.cookie") && strings.Contains(low, "location.reload")
}

// browserPageUsable: a page document read in the capture browser that is the
// real page (not the interstitial, not an empty placeholder).
func browserPageUsable(body string) bool {
	if isBrowserCheckPage(body) {
		return false
	}
	return len(pageEpisodeEntries(body)) > 0 || len(body) >= 8*1024
}

type browserPageDoc struct {
	body, url string
}

const browserPageReadTimeout = 30 * time.Second

// readPageWithBrowser opens rawURL in the shared capture browser and returns
// the real page document it received (body and final address).
func (a *app) readPageWithBrowser(ctx context.Context, rawURL string) (string, string, error) {
	select {
	case a.captureSem <- struct{}{}:
	case <-ctx.Done():
		return "", "", ctx.Err()
	}
	defer func() { <-a.captureSem }()
	capture, err := newCDPCapture(a, ctx, rawURL, "")
	if err != nil {
		return "", "", err
	}
	capture.docOnly = true
	capture.docCh = make(chan browserPageDoc, 1)
	if err := capture.preparePage(); err != nil {
		return "", "", err
	}
	defer func() {
		capture.b.setHandler(nil)
		if capture.b.alive() {
			capture.b.navigateBlank()
			if capture.b.visible {
				capture.b.hide()
			}
		}
	}()
	if err := capture.navigate(); err != nil {
		return "", "", err
	}
	timeout := time.NewTimer(browserPageReadTimeout)
	defer timeout.Stop()
	select {
	case <-ctx.Done():
		return "", "", ctx.Err()
	case <-capture.b.readerDone:
		return "", "", errors.New("DevTools 網路監聽中斷（瀏覽器視窗可能被關閉）")
	case doc := <-capture.docCh:
		return doc.body, doc.url, nil
	case <-timeout.C:
		return "", "", errors.New("瀏覽器 30 秒內沒有載入網頁內容")
	}
}

// onPageDocumentFinished reads each page document of the site that finished
// loading (the interstitial first, then the real page).
func (capture *cdpCapture) onPageDocumentFinished(reqID string) {
	capture.stateMu.Lock()
	st := capture.states[reqID]
	ok := st != nil && st.Status == 200 && st.RequestType == "Document" &&
		strings.EqualFold(hostOnly(st.URL), hostOnly(capture.rawURL))
	var docURL string
	if ok {
		docURL = st.URL
	}
	capture.stateMu.Unlock()
	if ok {
		go capture.readPageDocument(reqID, docURL)
	}
}

func (capture *cdpCapture) readPageDocument(requestID, docURL string) {
	reply, err := capture.b.pageCall("Network.getResponseBody", map[string]interface{}{"requestId": requestID})
	if err != nil || reply.Result == nil {
		return
	}
	body := cdpString(reply.Result, "body")
	if encoded, _ := reply.Result["base64Encoded"].(bool); encoded {
		raw, err := base64.StdEncoding.DecodeString(body)
		if err != nil {
			return
		}
		body = string(raw)
	}
	if !browserPageUsable(body) {
		return
	}
	select {
	case capture.docCh <- browserPageDoc{body: body, url: docURL}:
	default:
	}
}
