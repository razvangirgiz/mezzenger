package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/rs/zerolog"
	zlog "github.com/rs/zerolog/log"
)

func TestLiveAppLoggerWarnsWhileLibrariesStayQuiet(t *testing.T) {
	cases := []struct {
		lib, want zerolog.Level
	}{
		{zerolog.ErrorLevel, zerolog.WarnLevel},
		{zerolog.DebugLevel, zerolog.DebugLevel},
	}
	for _, tc := range cases {
		if got := liveAppLogger(zerolog.Nop().Level(tc.lib)).GetLevel(); got != tc.want {
			t.Errorf("lib %v: app level %v, want %v", tc.lib, got, tc.want)
		}
	}
	t.Setenv("MEZZENGER_DEBUG", "")
	prev := zerolog.GlobalLevel()
	t.Cleanup(func() { zerolog.SetGlobalLevel(prev) })
	if lib := newLiveLogger(); lib.GetLevel() != zerolog.ErrorLevel || zerolog.GlobalLevel() != zerolog.WarnLevel {
		t.Fatalf("lib=%v global=%v", lib.GetLevel(), zerolog.GlobalLevel())
	}
}

// messagix logs Lightspeed payloads through zerolog/log at warn. That logger
// must stay at error by default while mezzenger's own logger warns.
func TestPackageLoggerStaysQuiet(t *testing.T) {
	t.Setenv("MEZZENGER_DEBUG", "")
	prevGlobal, prevLog := zerolog.GlobalLevel(), zlog.Logger
	t.Cleanup(func() { zerolog.SetGlobalLevel(prevGlobal); zlog.Logger = prevLog })
	lib := newLiveLogger()
	var pkg, app bytes.Buffer
	pkgLog := zlog.Logger.Output(&pkg)
	pkgLog.Warn().Str("step_data", "secret text").Msg("payload")
	appLog := liveAppLogger(lib).Output(&app)
	appLog.Warn().Msg("live: something")
	if pkg.Len() != 0 {
		t.Fatalf("package logger leaked: %s", pkg.String())
	}
	if !strings.Contains(app.String(), "live: something") {
		t.Fatalf("app warning missing: %q", app.String())
	}
}
