package main

import "testing"

func TestNormalizeInputURLStripsBilibiliLocale(t *testing.T) {
	cases := map[string]string{
		"https://www.bilibili.com/zh-Hant/video/BV1hpkrzoEVb/?spm_id_from=1&vd_source=x": "https://www.bilibili.com/video/BV1hpkrzoEVb/?spm_id_from=1&vd_source=x",
		"https://www.bilibili.com/en/video/BV1hpkrzoEVb":                                 "https://www.bilibili.com/video/BV1hpkrzoEVb",
		"https://m.bilibili.com/zh-Hans/bangumi/play/ep123":                              "https://m.bilibili.com/bangumi/play/ep123",
		"https://www.bilibili.com/video/BV1hpkrzoEVb":                                    "https://www.bilibili.com/video/BV1hpkrzoEVb",
		"https://www.bilibili.com/zh-Hant/":                                              "https://www.bilibili.com/zh-Hant/",
		"https://example.com/zh-Hant/video/1":                                            "https://example.com/zh-Hant/video/1",
	}
	for in, want := range cases {
		got, err := normalizeInputURL(in)
		if err != nil || got != want {
			t.Errorf("normalizeInputURL(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}
