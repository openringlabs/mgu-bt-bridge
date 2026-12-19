package main

import "testing"

func TestResolveEffectiveLogLevel(t *testing.T) {
	cases := []struct {
		flag    string
		verbose bool
		want    LogLevel
		wantErr bool
	}{
		{"", false, LevelInfo, false},
		{"info", false, LevelInfo, false},
		{"INFO", true, LevelDebug, false},
		{"warn", false, LevelWarn, false},
		{"warn", true, LevelDebug, false},
		{"error", false, LevelError, false},
		{"debug", false, LevelDebug, false},
		{"trace", false, LevelTrace, false},
		{"trace", true, LevelTrace, false},
		{"bogus", false, LevelInfo, true},
	}

	for _, tc := range cases {
		got, err := resolveEffectiveLogLevel(tc.flag, tc.verbose)
		if (err != nil) != tc.wantErr {
			t.Fatalf("resolveEffectiveLogLevel(%q, %v) err=%v wantErr=%v", tc.flag, tc.verbose, err, tc.wantErr)
		}
		if err == nil && got != tc.want {
			t.Fatalf("resolveEffectiveLogLevel(%q, %v) = %v, want %v", tc.flag, tc.verbose, got, tc.want)
		}
	}

	prev := getLogLevel()
	defer setLogLevel(prev)
	setLogLevel(LevelWarn)
	if logEnabled(LevelInfo) || !logEnabled(LevelWarn) || !logEnabled(LevelError) {
		t.Fatalf("unexpected logEnabled results at LevelWarn")
	}
}
