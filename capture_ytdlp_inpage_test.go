//go:build windows

package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestParseYtDlpInPagePlan(t *testing.T) {
	t.Run("separate video and audio requested_formats", func(t *testing.T) {
		raw := `{
			"id": "VID123_p1",
			"title": "測試影片標題 p01 正片",
			"_type": "video",
			"requested_downloads": [{
				"filename": "C:\\Out\\測試影片標題 p01 正片 [VID123_p1].mp4",
				"_filename": "C:\\Out\\測試影片標題 p01 正片 [VID123_p1].mp4",
				"requested_formats": [
					{
						"format_id": "30080",
						"url": "https://cdn.example/stream-1080.m4s?sig=abc",
						"ext": "mp4",
						"vcodec": "avc1.640028",
						"acodec": "none",
						"protocol": "https",
						"width": 1920,
						"height": 1080,
						"filesize": 52428800,
						"http_headers": {"Referer": "https://site.example/watch/1", "User-Agent": "TestUA"}
					},
					{
						"format_id": "30280",
						"url": "https://cdn.example/stream-audio.m4s?sig=def",
						"ext": "m4a",
						"vcodec": "none",
						"acodec": "mp4a.40.2",
						"protocol": "https",
						"filesize_approx": 6291456.0,
						"http_headers": {"Referer": "https://site.example/watch/1"}
					}
				]
			}],
			"requested_formats": [
				{
					"format_id": "30080",
					"url": "https://cdn.example/stream-1080.m4s?sig=abc",
					"ext": "mp4",
					"vcodec": "avc1.640028",
					"acodec": "none",
					"protocol": "https",
					"width": 1920,
					"height": 1080,
					"filesize": 52428800,
					"http_headers": {"Referer": "https://site.example/watch/1", "User-Agent": "TestUA"}
				},
				{
					"format_id": "30280",
					"url": "https://cdn.example/stream-audio.m4s?sig=def",
					"ext": "m4a",
					"vcodec": "none",
					"acodec": "mp4a.40.2",
					"protocol": "https",
					"filesize_approx": 6291456.0,
					"http_headers": {"Referer": "https://site.example/watch/1"}
				}
			]
		}`
		plan, err := parseYtDlpInPagePlan([]byte(raw))
		if err != nil {
			t.Fatalf("parseYtDlpInPagePlan failed: %v", err)
		}
		if !plan.isSplit() || plan.hasCombined() {
			t.Fatalf("expected split plan, got %+v", plan)
		}
		if plan.Video.FormatID != "30080" || plan.Video.URL != "https://cdn.example/stream-1080.m4s?sig=abc" || plan.Video.Width != 1920 || plan.Video.Height != 1080 || plan.Video.Filesize != 52428800 {
			t.Fatalf("unexpected video choice: %+v", plan.Video)
		}
		if plan.Audio.FormatID != "30280" || plan.Audio.URL != "https://cdn.example/stream-audio.m4s?sig=def" || plan.Audio.Filesize != 6291456 {
			t.Fatalf("unexpected audio choice: %+v", plan.Audio)
		}
		if plan.Filename != `C:\Out\測試影片標題 p01 正片 [VID123_p1].mp4` {
			t.Fatalf("unexpected filename: %q", plan.Filename)
		}
		if plan.Video.HTTPHeaders["Referer"] != "https://site.example/watch/1" {
			t.Fatalf("expected http_headers parsed, got %+v", plan.Video.HTTPHeaders)
		}
	})

	t.Run("reversed audio then video with top-level _filename", func(t *testing.T) {
		raw := `{
			"title": "Reversed",
			"_filename": "Reversed [id1].mkv",
			"requested_formats": [
				{"format_id": "a1", "url": "https://cdn.example/a.m4s", "vcodec": "none", "acodec": "opus"},
				{"format_id": "v1", "url": "https://cdn.example/v.m4s", "vcodec": "vp9", "acodec": "none", "width": 1280, "height": 720}
			]
		}`
		plan, err := parseYtDlpInPagePlan([]byte(raw))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if !plan.isSplit() || plan.Video.FormatID != "v1" || plan.Audio.FormatID != "a1" {
			t.Fatalf("wrong split assignment: %+v", plan)
		}
		if plan.Filename != "Reversed [id1].mkv" {
			t.Fatalf("unexpected _filename: %q", plan.Filename)
		}
	})

	t.Run("single combined format", func(t *testing.T) {
		raw := `{
			"id": "S1",
			"title": "單檔測試",
			"url": "https://cdn.example/combined.mp4?token=1",
			"format_id": "18",
			"ext": "mp4",
			"vcodec": "avc1",
			"acodec": "mp4a",
			"width": 1280,
			"height": 720,
			"requested_downloads": [{
				"url": "https://cdn.example/combined.mp4?token=1",
				"filename": "C:\\Out\\單檔測試 [S1].mp4"
			}]
		}`
		plan, err := parseYtDlpInPagePlan([]byte(raw))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if plan.isSplit() || !plan.hasCombined() {
			t.Fatalf("expected combined plan, got %+v", plan)
		}
		if plan.Combined.URL != "https://cdn.example/combined.mp4?token=1" || plan.Combined.Width != 1280 || plan.Combined.Height != 720 {
			t.Fatalf("unexpected combined format: %+v", plan.Combined)
		}
		if plan.Filename != `C:\Out\單檔測試 [S1].mp4` {
			t.Fatalf("unexpected filename: %q", plan.Filename)
		}
	})

	t.Run("missing urls return error while preserving filename", func(t *testing.T) {
		cases := []struct {
			name     string
			raw      string
			wantFile string
		}{
			{
				name:     "no url at all",
				raw:      `{"title": "無網址", "_filename": "C:\\Out\\無網址 [x1].mp4"}`,
				wantFile: `C:\Out\無網址 [x1].mp4`,
			},
			{
				name: "requested_formats missing audio url",
				raw: `{
					"_filename": "C:\\Out\\缺音訊 [x2].mp4",
					"requested_formats": [
						{"format_id": "v", "url": "https://cdn.example/v.m4s", "vcodec": "avc1", "acodec": "none"},
						{"format_id": "a", "url": "", "vcodec": "none", "acodec": "mp4a"}
					]
				}`,
				wantFile: `C:\Out\缺音訊 [x2].mp4`,
			},
			{
				name: "manifest url rejected for direct chunk fetch",
				raw: `{
					"_filename": "C:\\Out\\串流清單 [x3].mp4",
					"url": "https://cdn.example/master.m3u8",
					"protocol": "m3u8_native"
				}`,
				wantFile: `C:\Out\串流清單 [x3].mp4`,
			},
			{
				name: "two video tracks without audio",
				raw: `{
					"requested_formats": [
						{"format_id": "v1", "url": "https://cdn.example/v1.m4s", "vcodec": "avc1", "acodec": "none"},
						{"format_id": "v2", "url": "https://cdn.example/v2.m4s", "vcodec": "av01", "acodec": "none"}
					]
				}`,
			},
			{
				name: "empty payload",
				raw:  "   ",
			},
			{
				name: "invalid json",
				raw:  "not-json",
			},
		}
		for _, tc := range cases {
			plan, err := parseYtDlpInPagePlan([]byte(tc.raw))
			if err == nil {
				t.Errorf("%s: expected error, got plan %+v", tc.name, plan)
			}
			if tc.wantFile != "" && plan.Filename != tc.wantFile {
				t.Errorf("%s: expected preserved filename %q, got %q", tc.name, tc.wantFile, plan.Filename)
			}
		}
	})
}

func TestBuildYtDlpInfoArgs(t *testing.T) {
	a := &app{appShared: &appShared{binDir: `C:\bin`, denoPath: `C:\bin\deno.exe`}}
	rawURL := "https://example.com/video/123"

	hasArg := func(args []string, want string) bool {
		for _, s := range args {
			if s == want {
				return true
			}
		}
		return false
	}
	hasPair := func(args []string, k, v string) bool {
		for i := 0; i+1 < len(args); i++ {
			if args[i] == k && args[i+1] == v {
				return true
			}
		}
		return false
	}

	t.Run("keeps format/mode/compat/output args and strips download-only flags", func(t *testing.T) {
		cfg := settings{
			NoPlaylist: true,
			ExtraArgs:  `--write-subs --write-thumbnail --download-archive done.txt --limit-rate 5M --print title -f "bv[height<=720]+ba"`,
		}
		dlArgs, err := a.buildArgs(rawURL, 5, "", `C:\Out`, cfg)
		if err != nil {
			t.Fatal(err)
		}
		dlArgs = addSiteCompatibilityArgs(dlArgs, "bilibili")
		dlArgs = insertBeforeLast(dlArgs, "--http-chunk-size", "10M")

		infoArgs, err := buildYtDlpInfoArgs(dlArgs)
		if err != nil {
			t.Fatalf("buildYtDlpInfoArgs failed: %v", err)
		}
		if infoArgs[len(infoArgs)-1] != rawURL {
			t.Fatalf("last arg must remain URL, got %q", infoArgs[len(infoArgs)-1])
		}
		// Must keep user/mode format args, output folder/template, and compat args.
		for _, pair := range [][2]string{
			{"-P", `C:\Out`},
			{"-f", "bv[height<=720]+ba"},
			{"--merge-output-format", "mp4"},
			{"--impersonate", "chrome"},
		} {
			if !hasPair(infoArgs, pair[0], pair[1]) {
				t.Errorf("expected pair %q %q in %v", pair[0], pair[1], infoArgs)
			}
		}
		if !hasArg(infoArgs, "-o") || !hasArg(infoArgs, "--windows-filenames") || !hasArg(infoArgs, "--force-ipv4") {
			t.Errorf("missing expected output/compat flags in %v", infoArgs)
		}
		// Must add skip-download info flags.
		for _, flag := range []string{"--skip-download", "--simulate", "--dump-single-json", "--no-playlist", "--no-warnings", "--no-download-archive"} {
			if !hasArg(infoArgs, flag) {
				t.Errorf("expected info flag %q in %v", flag, infoArgs)
			}
		}
		// Must NOT contain download-only / side-file / stdout-polluting flags.
		for _, forbidden := range []string{
			"--continue", "--part", "--retries", "--fragment-retries", "--retry-sleep",
			"--concurrent-fragments", "8",
			"--http-chunk-size", "10M", "--write-subs", "--write-thumbnail", "--write-pages",
			"--download-archive", "done.txt", "--limit-rate", "5M", "--print", "title", "--newline",
		} {
			if hasArg(infoArgs, forbidden) {
				t.Errorf("download-only arg %q must not appear in %v", forbidden, infoArgs)
			}
		}
	})

	t.Run("keeps default H264 format sort and audio-only mode args", func(t *testing.T) {
		dlBest, err := a.buildArgs(rawURL, 0, "", `C:\Out`, settings{NoPlaylist: true})
		if err != nil {
			t.Fatal(err)
		}
		infoBest, err := buildYtDlpInfoArgs(dlBest)
		if err != nil {
			t.Fatal(err)
		}
		if !hasPair(infoBest, "-S", h264SortFields) || !hasPair(infoBest, "-f", "bv*+ba/b") {
			t.Errorf("best mode format/sort args lost: %v", infoBest)
		}

		dlAudio, err := a.buildArgs(rawURL, 1, "", `C:\Out`, settings{NoPlaylist: true})
		if err != nil {
			t.Fatal(err)
		}
		infoAudio, err := buildYtDlpInfoArgs(dlAudio)
		if err != nil {
			t.Fatal(err)
		}
		if !hasArg(infoAudio, "-x") || !hasPair(infoAudio, "--audio-format", "mp3") || !hasPair(infoAudio, "--audio-quality", "0") {
			t.Errorf("audio-only mode args lost: %v", infoAudio)
		}
	})

	t.Run("invalid args rejected", func(t *testing.T) {
		if _, err := buildYtDlpInfoArgs(nil); err == nil {
			t.Fatal("expected error for empty args")
		}
		if _, err := buildYtDlpInfoArgs([]string{"--no-playlist"}); err == nil {
			t.Fatal("expected error when last arg is a flag")
		}
	})
}

func TestInPageFileNameChoice(t *testing.T) {
	t.Run("uses yt-dlp filename with .mp4 extension in chosen output folder", func(t *testing.T) {
		got := chooseInPageDestPath(`C:\Chosen`, "", `D:\Other\超級少女 p01 正片 [VID1_p1].webm`, "Page Title_Site", 0, ".mp4")
		want := filepath.Join(`C:\Chosen`, "超級少女 p01 正片 [VID1_p1].mp4")
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("audio-only mode uses .mp3 extension with yt-dlp stem", func(t *testing.T) {
		got := chooseInPageDestPath(`C:\Chosen`, "", `C:\Chosen\音樂測試 [AUD1].m4a`, "Page Title", 1, ".mp4")
		want := filepath.Join(`C:\Chosen`, "音樂測試 [AUD1].mp3")
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("falls back to page title when yt-dlp filename is empty", func(t *testing.T) {
		a := &app{}
		cand := browserMediaCandidate{PageTitle: "網頁標題測試"}
		base := a.capturedFileBase("https://example.com/v/abc", cand, `C:\Chosen`)
		got := chooseInPageDestPath(`C:\Chosen`, a.cfg.FileName, "", base, 0, ".mp4")
		want := filepath.Join(`C:\Chosen`, "網頁標題測試.mp4")
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("fallback path also uses yt-dlp filename via capturedFileBase when present", func(t *testing.T) {
		a := &app{ytDlpPreferredName: `C:\Chosen\正式標題 [ID99].mkv`}
		cand := browserMediaCandidate{PageTitle: "網頁標題_多餘後綴"}
		if got := a.capturedFileBase("https://example.com/v/abc", cand, `C:\Chosen`); got != "正式標題 [ID99]" {
			t.Fatalf("capturedFileBase = %q, want %q", got, "正式標題 [ID99]")
		}
		// Clearing preferred name restores page-title fallback.
		a.ytDlpPreferredName = ""
		if got := a.capturedFileBase("https://example.com/v/abc", cand, `C:\Chosen`); got != "網頁標題_多餘後綴" {
			t.Fatalf("after reset capturedFileBase = %q", got)
		}
	})

	t.Run("custom file name same-name rule takes precedence over yt-dlp filename", func(t *testing.T) {
		a := &app{
			cfg:                settings{FileName: "我的影片 (2)"},
			ytDlpPreferredName: `C:\Chosen\正式標題 [ID99].mp4`,
		}
		cand := browserMediaCandidate{PageTitle: "網頁標題"}
		if got := a.capturedFileBase("https://example.com/v/abc", cand, `C:\Chosen`); got != "我的影片 (2)" {
			t.Fatalf("custom name must win: got %q", got)
		}
		got := chooseInPageDestPath(`C:\Chosen`, a.cfg.FileName, a.ytDlpPreferredName, "fallback", 0, ".mp4")
		want := filepath.Join(`C:\Chosen`, "我的影片 (2).mp4")
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("enforces MAX_PATH budget and sanitizes unsafe or reserved names", func(t *testing.T) {
		dir := `C:\` + strings.Repeat("d", 120)
		longName := strings.Repeat("長", 250) + " [ID1].mp4"
		base := ytDlpFileBase(longName, dir)
		if base == "" {
			t.Fatal("expected non-empty truncated base")
		}
		if pathUnits(dir)+1+pathUnits(base)+pathSuffixReserve > maxPlayablePath {
			t.Fatalf("path exceeds maxPlayablePath: dir=%d base=%d", pathUnits(dir), pathUnits(base))
		}
		if got := ytDlpFileBase(`C:\Out\CON.mp4`, `C:\Out`); got != "CON_" {
			t.Fatalf("reserved device name not sanitized: %q", got)
		}
		if got := ytDlpFileBase(`C:\Out\a:b*c?d.mp4`, `C:\Out`); got != "a_b_c_d" {
			t.Fatalf("invalid chars not sanitized: %q", got)
		}
	})
}
