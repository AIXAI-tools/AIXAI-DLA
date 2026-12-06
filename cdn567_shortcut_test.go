//go:build windows

package main

import (
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestIsMediaCDNRefused567AndFastCapture(t *testing.T) {
	if !isMediaCDNRefused567(errors.New("ERROR: [download] Got error: HTTP Error 567: Unknown Status. Giving up after 3 retries")) {
		t.Error("expected HTTP Error 567 to match isMediaCDNRefused567")
	}
	if !isMediaCDNRefused567(errors.New("Server returned 567")) {
		t.Error("expected Server returned 567 to match isMediaCDNRefused567")
	}
	if !isMediaCDNRefused567(errors.New("HTTP 567")) {
		t.Error("expected HTTP 567 to match isMediaCDNRefused567")
	}
	if isMediaCDNRefused567(errors.New("ERROR: unable to download video data: HTTP Error 403: Forbidden")) {
		t.Error("HTTP 403 alone must not match isMediaCDNRefused567")
	}
	if isMediaCDNRefused567(nil) {
		t.Error("nil error must not match isMediaCDNRefused567")
	}

	mixed567And403 := errors.New("ERROR: [download] Got error: HTTP Error 567: Unknown Status. Giving up after 3 retries\nERROR: unable to download video data: HTTP Error 403: Forbidden")
	cases := []struct {
		name string
		site string
		err  error
		want bool
	}{
		{"supported site 567", "bilibili", errors.New("ERROR: [download] Got error: HTTP Error 567: Unknown Status"), true},
		{"supported site 567 with trailing 403", "bilibili", mixed567And403, true},
		{"supported site 403 only", "bilibili", errors.New("ERROR: unable to download video data: HTTP Error 403: Forbidden"), false},
		{"supported site webpage 567", "bilibili", errors.New("ERROR: Unable to download webpage: HTTP Error 567"), false},
		{"supported site metadata 567", "bilibili", errors.New("ERROR: Unable to download JSON metadata: HTTP Error 567"), false},
		{"supported site auth required with 567", "bilibili", errors.New("HTTP Error 567: Login required"), false},
		{"supported site cookie failure with 567", "bilibili", errors.New("HTTP Error 567: could not decrypt browser cookies"), false},
		{"supported site extractor failure with 567", "bilibili", errors.New("HTTP Error 567: unable to extract"), false},
		{"supported site unsupported url with 567", "bilibili", errors.New("Unsupported URL (HTTP Error 567)"), false},
		{"supported site stopped", "bilibili", errStopped, false},
		{"supported site transfer drop", "bilibili", errors.New("Got error: Connection reset by peer. Giving up after 10 retries"), false},
		{"other site 1 with 567", "youtube", errors.New("HTTP Error 567"), false},
		{"other site 2 with 567", "vimeo", errors.New("HTTP Error 567"), false},
		{"other site 3 with 567", "tiktok", errors.New("HTTP Error 567"), false},
		{"generic site with 567", "", errors.New("HTTP Error 567"), false},
		{"nil error", "bilibili", nil, false},
	}
	for _, tc := range cases {
		if got := shouldFastCaptureAfterCDN567(tc.site, tc.err); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func newTestAppForRecovery(t *testing.T) *app {
	t.Helper()
	return &app{appShared: &appShared{binDir: t.TempDir()}}
}

func recordAllRecoverySteps(called *[]string) *recoveryStepFuncs {
	return &recoveryStepFuncs{
		envRefresh: func(err error) (error, bool) {
			*called = append(*called, "envRefresh")
			return err, false
		},
		authRetry: func(err error) error {
			*called = append(*called, "authRetry")
			return err
		},
		backup: func(err error) error {
			*called = append(*called, "backup")
			return err
		},
		siteCompat: func(err error) error {
			*called = append(*called, "siteCompat")
			return err
		},
		antiBot: func(err error) error {
			*called = append(*called, "antiBot")
			return err
		},
		tiktok: func(err error) error {
			*called = append(*called, "tiktok")
			return err
		},
		captureLogin: func(err error) error {
			*called = append(*called, "captureLogin")
			return err
		},
		pageTimeout: func(err error) error {
			*called = append(*called, "pageTimeout")
			return err
		},
		cdnCapture: func(err error) error {
			*called = append(*called, "cdnCapture")
			return err
		},
	}
}

func joinedSessionLogs(a *app) string {
	a.sessionMu.Lock()
	defer a.sessionMu.Unlock()
	return strings.Join(a.sessionLog, "")
}

func TestRunRecoveryStepsCDN567Shortcut(t *testing.T) {
	fullOrder := []string{"envRefresh", "authRetry", "backup", "siteCompat", "antiBot", "tiktok", "captureLogin", "pageTimeout", "cdnCapture"}
	shortcutOrder := []string{"backup", "cdnCapture"}
	shortcutLog := "媒體伺服器拒絕一般下載連線，略過一般重試，直接改用瀏覽器頁面內下載。"
	err567 := errors.New("ERROR: [download] Got error: HTTP Error 567: Unknown Status. Giving up after 3 retries")
	err567And403 := errors.New("ERROR: [download] Got error: HTTP Error 567: Unknown Status. Giving up after 3 retries\nERROR: unable to download video data: HTTP Error 403: Forbidden")
	err403 := errors.New("ERROR: unable to download video data: HTTP Error 403: Forbidden")

	t.Run("567 takes shortcut and leaves envRefreshed untouched", func(t *testing.T) {
		a := newTestAppForRecovery(t)
		var called []string
		r := &urlRun{a: a, site: "bilibili", steps: recordAllRecoverySteps(&called)}
		_, done := r.runRecoverySteps(err567)
		if done {
			t.Fatal("expected done=false")
		}
		if !reflect.DeepEqual(called, shortcutOrder) {
			t.Fatalf("called steps = %v, want %v", called, shortcutOrder)
		}
		if r.envRefreshed {
			t.Fatal("envRefreshed must remain false after 567 shortcut")
		}
		if !strings.Contains(joinedSessionLogs(a), shortcutLog) {
			t.Fatalf("expected shortcut log line, got %q", joinedSessionLogs(a))
		}
	})

	t.Run("567 with trailing 403 still takes shortcut with backup first", func(t *testing.T) {
		a := newTestAppForRecovery(t)
		var called []string
		r := &urlRun{a: a, site: "bilibili", steps: recordAllRecoverySteps(&called)}
		_, done := r.runRecoverySteps(err567And403)
		if done {
			t.Fatal("expected done=false")
		}
		if !reflect.DeepEqual(called, shortcutOrder) {
			t.Fatalf("called steps = %v, want %v", called, shortcutOrder)
		}
	})

	t.Run("403 keeps full chain", func(t *testing.T) {
		a := newTestAppForRecovery(t)
		var called []string
		r := &urlRun{a: a, site: "bilibili", steps: recordAllRecoverySteps(&called)}
		_, done := r.runRecoverySteps(err403)
		if done {
			t.Fatal("expected done=false")
		}
		if !reflect.DeepEqual(called, fullOrder) {
			t.Fatalf("called steps = %v, want %v", called, fullOrder)
		}
		if strings.Contains(joinedSessionLogs(a), shortcutLog) {
			t.Fatalf("403 must not emit 567 shortcut log: %q", joinedSessionLogs(a))
		}
	})

	t.Run("backup success stops before capture and emits no shortcut log", func(t *testing.T) {
		a := newTestAppForRecovery(t)
		var called []string
		steps := recordAllRecoverySteps(&called)
		steps.backup = func(err error) error {
			called = append(called, "backup")
			return nil
		}
		steps.cdnCapture = nil // use real stepCDNRefusedCapture(nil), which is a no-op
		r := &urlRun{a: a, site: "bilibili", steps: steps}
		gotErr, done := r.runRecoverySteps(err567And403)
		if done || gotErr != nil {
			t.Fatalf("expected nil error and done=false, got err=%v done=%v", gotErr, done)
		}
		if !reflect.DeepEqual(called, []string{"backup"}) {
			t.Fatalf("called steps = %v, want [backup]", called)
		}
		if strings.Contains(joinedSessionLogs(a), shortcutLog) {
			t.Fatalf("backup success must not emit shortcut log: %q", joinedSessionLogs(a))
		}
	})

	t.Run("backup notServed stops without browser capture", func(t *testing.T) {
		a := newTestAppForRecovery(t)
		var called []string
		notServedErr := &commandRunError{Cause: err567And403, Summary: errBackupNotServed.Error()}
		r := &urlRun{a: a, site: "bilibili"}
		steps := recordAllRecoverySteps(&called)
		steps.backup = func(err error) error {
			called = append(called, "backup")
			r.notServed = true
			return notServedErr
		}
		// Keep real stepCDNRefusedCapture so shouldCaptureAfterCDNRefusal(..., notServed=true) is exercised.
		steps.cdnCapture = nil
		r.steps = steps
		gotErr, done := r.runRecoverySteps(err567And403)
		if done {
			t.Fatal("expected done=false")
		}
		if gotErr != notServedErr {
			t.Fatalf("expected notServedErr to pass through untouched, got %v", gotErr)
		}
		if !reflect.DeepEqual(called, []string{"backup"}) {
			t.Fatalf("called steps = %v, want [backup]", called)
		}
		if strings.Contains(joinedSessionLogs(a), shortcutLog) {
			t.Fatalf("notServed must not emit shortcut log: %q", joinedSessionLogs(a))
		}
	})

	t.Run("subtitles-only mode stays on full chain", func(t *testing.T) {
		a := newTestAppForRecovery(t)
		var called []string
		r := &urlRun{a: a, site: "bilibili", cfg: settings{SubtitlesOnly: true}, steps: recordAllRecoverySteps(&called)}
		_, done := r.runRecoverySteps(err567)
		if done {
			t.Fatal("expected done=false")
		}
		if !reflect.DeepEqual(called, fullOrder) {
			t.Fatalf("called steps = %v, want %v", called, fullOrder)
		}
	})

	t.Run("stopRequested honours cancellation", func(t *testing.T) {
		a := newTestAppForRecovery(t)
		a.stopRequested.Store(true)
		r := &urlRun{a: a, site: "bilibili"}
		if r.shouldUseCDN567Shortcut(err567) {
			t.Fatal("stopRequested must disable 567 shortcut")
		}
		gotErr, done := r.runRecoverySteps(err567)
		if done || gotErr != err567 {
			t.Fatalf("expected original err and done=false when stopped, got err=%v done=%v", gotErr, done)
		}
		if strings.Contains(joinedSessionLogs(a), shortcutLog) {
			t.Fatalf("stopped run must not emit shortcut log: %q", joinedSessionLogs(a))
		}
	})

	t.Run("auth extractor transfer-drop and other sites keep full chain", func(t *testing.T) {
		cases := []struct {
			name string
			site string
			err  error
		}{
			{"auth required", "bilibili", errors.New("ERROR: Login required (HTTP Error 567)")},
			{"extractor failure", "bilibili", errors.New("ERROR: unable to extract video data (HTTP Error 567)")},
			{"transfer drop", "bilibili", errors.New("Got error: Connection reset by peer. Giving up after 10 retries")},
			{"other site vimeo 567", "vimeo", err567},
			{"other site youtube 567", "youtube", err567},
			{"generic site 567", "", err567},
		}
		for _, tc := range cases {
			a := newTestAppForRecovery(t)
			var called []string
			r := &urlRun{a: a, site: tc.site, steps: recordAllRecoverySteps(&called)}
			_, done := r.runRecoverySteps(tc.err)
			if done {
				t.Fatalf("%s: expected done=false", tc.name)
			}
			if !reflect.DeepEqual(called, fullOrder) {
				t.Errorf("%s: called steps = %v, want %v", tc.name, called, fullOrder)
			}
		}
	})

	t.Run("later batch item still gets envRefresh after earlier 567 shortcut", func(t *testing.T) {
		a := newTestAppForRecovery(t)
		r := &urlRun{a: a}

		// Item 1: 567 shortcut
		var called1 []string
		r.site = "bilibili"
		r.steps = recordAllRecoverySteps(&called1)
		r.runRecoverySteps(err567)
		if !reflect.DeepEqual(called1, shortcutOrder) {
			t.Fatalf("item 1 steps = %v, want %v", called1, shortcutOrder)
		}
		if r.envRefreshed {
			t.Fatal("item 1 shortcut must not mark envRefreshed")
		}

		// Item 2: non-567 error on another item should still see envRefreshed == false
		var called2 []string
		sawEnvRefreshed := true
		steps2 := recordAllRecoverySteps(&called2)
		steps2.envRefresh = func(err error) (error, bool) {
			sawEnvRefreshed = r.envRefreshed
			r.envRefreshed = true
			called2 = append(called2, "envRefresh")
			return err, false
		}
		r.site = "vimeo"
		r.steps = steps2
		r.runRecoverySteps(err403)
		if sawEnvRefreshed {
			t.Fatal("item 2 expected envRefreshed=false before running envRefresh")
		}
		if !reflect.DeepEqual(called2, fullOrder) {
			t.Fatalf("item 2 steps = %v, want %v", called2, fullOrder)
		}
	})
}

func TestBuildArgsRetryDefaultsAndUserOverride(t *testing.T) {
	a := &app{appShared: &appShared{binDir: t.TempDir()}}
	out := t.TempDir()

	firstFlagValue := func(args []string, flag string) string {
		for i := 0; i < len(args)-1; i++ {
			if args[i] == flag {
				return args[i+1]
			}
		}
		return ""
	}
	allFlagValues := func(args []string, flag string) []string {
		var vals []string
		for i := 0; i < len(args)-1; i++ {
			if args[i] == flag {
				vals = append(vals, args[i+1])
			}
		}
		return vals
	}

	t.Run("supported site uses shorter default retries and http sleep", func(t *testing.T) {
		for _, u := range []string{
			"https://www.bilibili.com/video/BV1hpkrzoEVb/",
			"https://b23.tv/abcdef",
			"https://www.bilibili.tv/en/video/123456",
		} {
			args, err := a.buildArgs(u, 0, "", out, settings{})
			if err != nil {
				t.Fatalf("%s: buildArgs error: %v", u, err)
			}
			if got := firstFlagValue(args, "--retries"); got != "3" {
				t.Errorf("%s: --retries = %q, want 3", u, got)
			}
			if got := firstFlagValue(args, "--fragment-retries"); got != "20" {
				t.Errorf("%s: --fragment-retries = %q, want 20", u, got)
			}
			sleeps := allFlagValues(args, "--retry-sleep")
			wantSleeps := []string{"http:exp=1:2", "fragment:exp=1:20"}
			if !reflect.DeepEqual(sleeps, wantSleeps) {
				t.Errorf("%s: --retry-sleep = %v, want %v", u, sleeps, wantSleeps)
			}
		}
	})

	t.Run("user retries or retry-sleep are never overridden", func(t *testing.T) {
		u := "https://www.bilibili.com/video/BV1hpkrzoEVb/"
		cases := []struct {
			name        string
			extra       string
			wantRetries string
			wantHTTP    string
		}{
			{"user --retries space", "--retries 8", "10", "http:exp=1:2"},
			{"user --retries equals", "--retries=8", "10", "http:exp=1:2"},
			{"user -R space", "-R 5", "10", "http:exp=1:2"},
			{"user -R compact", "-R5", "10", "http:exp=1:2"},
			{"user --retry-sleep space", "--retry-sleep http:5", "3", "http:exp=1:20"},
			{"user --retry-sleep equals", "--retry-sleep=http:5", "3", "http:exp=1:20"},
			{"user sets both", "--retries 7 --retry-sleep http:4", "10", "http:exp=1:20"},
		}
		for _, tc := range cases {
			args, err := a.buildArgs(u, 0, "", out, settings{ExtraArgs: tc.extra})
			if err != nil {
				t.Fatalf("%s: buildArgs error: %v", tc.name, err)
			}
			if got := firstFlagValue(args, "--retries"); got != tc.wantRetries {
				t.Errorf("%s: default --retries = %q, want %q (args=%v)", tc.name, got, tc.wantRetries, args)
			}
			sleeps := allFlagValues(args, "--retry-sleep")
			if len(sleeps) < 2 || sleeps[0] != tc.wantHTTP || sleeps[1] != "fragment:exp=1:20" {
				t.Errorf("%s: default --retry-sleep = %v, want first=%q second=fragment:exp=1:20", tc.name, sleeps, tc.wantHTTP)
			}
			// Verify the user's extra tokens are still appended unchanged.
			joined := strings.Join(args, " ")
			if !strings.Contains(joined, tc.extra) {
				t.Errorf("%s: user extra %q missing from args %q", tc.name, tc.extra, joined)
			}
		}
	})

	t.Run("other sites keep default retries and sleep unchanged", func(t *testing.T) {
		for _, u := range []string{
			"https://www.youtube.com/watch?v=dQw4w9WgXcQ",
			"https://vimeo.com/123456789",
			"https://www.tiktok.com/@user/video/1234567890",
			"https://example.com/watch/1",
		} {
			args, err := a.buildArgs(u, 0, "", out, settings{})
			if err != nil {
				t.Fatalf("%s: buildArgs error: %v", u, err)
			}
			if got := firstFlagValue(args, "--retries"); got != "10" {
				t.Errorf("%s: --retries = %q, want 10", u, got)
			}
			if got := firstFlagValue(args, "--fragment-retries"); got != "20" {
				t.Errorf("%s: --fragment-retries = %q, want 20", u, got)
			}
			sleeps := allFlagValues(args, "--retry-sleep")
			wantSleeps := []string{"http:exp=1:20", "fragment:exp=1:20"}
			if !reflect.DeepEqual(sleeps, wantSleeps) {
				t.Errorf("%s: --retry-sleep = %v, want %v", u, sleeps, wantSleeps)
			}
		}
	})

	t.Run("double dash ends option scanning", func(t *testing.T) {
		if userSetRetries([]string{"--", "-R", "5"}) {
			t.Error("expected tokens after -- not to count as -R")
		}
		if userSetRetrySleep([]string{"--", "--retry-sleep", "http:5"}) {
			t.Error("expected tokens after -- not to count as --retry-sleep")
		}
	})
}
