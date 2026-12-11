//go:build windows

package main

import (
	"slices"
	"strings"
	"testing"
)

func TestBuildArgsConcurrentFragments(t *testing.T) {
	a := &app{appShared: &appShared{binDir: t.TempDir()}}
	out := t.TempDir()
	for _, tc := range []struct {
		name string
		mode int
		cfg  settings
		want []string
	}{
		{name: "video with account safety", want: []string{"--concurrent-fragments", "8"}},
		{name: "video without account safety", cfg: settings{UnsafeMode: true}, want: []string{"--concurrent-fragments", "8"}},
		{name: "audio", mode: 1, want: []string{"--concurrent-fragments", "8"}},
		{name: "playlist", mode: 2, want: []string{"--concurrent-fragments", "8"}},
		{name: "list formats", mode: 3},
		{name: "selected format", mode: 4, want: []string{"--concurrent-fragments", "8"}},
		{name: "720p", mode: 5, want: []string{"--concurrent-fragments", "8"}},
		{name: "subtitles only", cfg: settings{SubtitlesOnly: true}},
		{name: "short separated", cfg: settings{ExtraArgs: "-N 4"}, want: []string{"-N", "4"}},
		{name: "short attached", cfg: settings{ExtraArgs: "-N4"}, want: []string{"-N4"}},
		{name: "short equals", cfg: settings{ExtraArgs: "-N=4"}, want: []string{"-N=4"}},
		{name: "long separated", cfg: settings{ExtraArgs: "--concurrent-fragments 4"}, want: []string{"--concurrent-fragments", "4"}},
		{name: "long equals", cfg: settings{ExtraArgs: "--concurrent-fragments=4"}, want: []string{"--concurrent-fragments=4"}},
		{name: "option before terminator", cfg: settings{ExtraArgs: "-N4 --"}, want: []string{"-N4"}},
		{name: "operands after terminator", cfg: settings{ExtraArgs: "-- -N4 --concurrent-fragments=4"}, want: []string{"--concurrent-fragments", "8"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args, err := a.buildArgs("https://example.com/video", tc.mode, "22", out, tc.cfg)
			if err != nil {
				t.Fatal(err)
			}
			options := args
			if i := slices.Index(args, "--"); i >= 0 {
				options = args[:i]
			}
			var got []string
			for i, arg := range options {
				switch {
				case arg == "--concurrent-fragments" || arg == "-N":
					if i+1 == len(options) {
						t.Fatalf("missing fragment count in %q", args)
					}
					got = append(got, arg, options[i+1])
				case strings.HasPrefix(arg, "--concurrent-fragments=") || strings.HasPrefix(arg, "-N"):
					got = append(got, arg)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("fragment arguments = %q, want %q (all arguments: %q)", got, tc.want, args)
			}
		})
	}
}
