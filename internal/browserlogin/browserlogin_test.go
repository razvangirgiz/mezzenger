package browserlogin

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The test binary doubles as the browser: with MEZZENGER_FAKE_BROWSER set it
// answers on descriptors 3 and 4 the way Chrome does.
func TestMain(m *testing.M) {
	if mode := os.Getenv("MEZZENGER_FAKE_BROWSER"); mode != "" {
		fakeBrowser(mode)
		return
	}
	os.Exit(m.Run())
}

func fakeBrowser(mode string) {
	profile := ""
	for _, arg := range os.Args[1:] {
		if v, ok := strings.CutPrefix(arg, "--user-data-dir="); ok {
			profile = v
		}
	}
	info, err := os.Stat(profile)
	if err != nil || info.Mode().Perm() != 0o700 {
		fmt.Fprintln(os.Stderr, "profile is not private")
		os.Exit(9)
	}
	_ = os.WriteFile(filepath.Join(profile, "Cookies"), []byte("login"), 0o600)
	_ = os.WriteFile(os.Getenv("MEZZENGER_FAKE_LOG"), []byte(strings.Join(os.Args[1:], "\n")), 0o600)
	if mode == "exit" {
		return
	}
	in, out := bufio.NewReader(os.NewFile(3, "in")), os.NewFile(4, "out")
	cookie := func(name, value, domain string) map[string]any {
		return map[string]any{"name": name, "value": value, "domain": domain}
	}
	polls := 0
	for {
		msg, err := in.ReadBytes(0)
		if err != nil {
			return
		}
		var req struct {
			ID     int
			Method string
		}
		if json.Unmarshal(msg[:len(msg)-1], &req) != nil {
			return
		}
		var result any = map[string]any{}
		switch req.Method {
		case "Storage.getCookies":
			polls++
			list := []any{cookie("datr", "d", ".facebook.com"), cookie("xs", "other", ".example.com"), cookie("fr", "unused", ".facebook.com")}
			switch {
			case mode == "never", mode == "close" && polls < 1000:
			case polls >= 3 && polls < 5: // a login still being confirmed
				list = append(list, cookie("c_user", "1000", ".facebook.com"), cookie("xs", fmt.Sprint("early", polls), ".facebook.com"))
			case polls >= 5:
				list = append(list, cookie("c_user", "1000", ".facebook.com"), cookie("xs", "final", ".facebook.com"))
			}
			result = map[string]any{"cookies": list}
		case "Target.getTargets":
			targets := []any{map[string]any{"type": "page"}}
			if (mode == "close" || mode == "login-close") && polls >= 5 {
				targets = []any{map[string]any{"type": "service_worker"}}
			}
			result = map[string]any{"targetInfos": targets}
		}
		fmt.Fprint(out, `{"method":"Target.targetCreated","params":{}}`+"\x00")
		body, _ := json.Marshal(map[string]any{"id": req.ID, "result": result})
		_, _ = out.Write(append(body, 0))
		if req.Method == "Browser.close" {
			return
		}
	}
}

func fakeOptions(t *testing.T, mode string) (Options, func() []string) {
	t.Helper()
	log := filepath.Join(t.TempDir(), "args")
	t.Setenv("MEZZENGER_FAKE_BROWSER", mode)
	t.Setenv("MEZZENGER_FAKE_LOG", log)
	t.Setenv("TMPDIR", t.TempDir())
	return Options{Browser: os.Args[0], poll: 5 * time.Millisecond, settle: 30 * time.Millisecond, retry: 40 * time.Millisecond}, func() []string {
		data, err := os.ReadFile(log)
		if err != nil {
			t.Fatal(err)
		}
		left, err := filepath.Glob(filepath.Join(os.TempDir(), "mezzenger-login-*"))
		if err != nil || len(left) != 0 {
			t.Fatalf("the profile with the login was left behind: %v %v", left, err)
		}
		return strings.Split(string(data), "\n")
	}
}

func TestRunHandsOverTheSettledLogin(t *testing.T) {
	opt, args := fakeOptions(t, "login")
	var got []map[string]string
	var waits int
	opt.Waiting = func(error) { waits++ }
	opt.Accept = func(_ context.Context, cookies map[string]string) (bool, error) {
		got = append(got, cookies)
		if len(got) == 1 {
			return false, errors.New("security check")
		}
		return true, nil
	}
	if err := Run(t.Context(), opt); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || waits != 1 {
		t.Fatalf("accept calls %d, waits %d", len(got), waits)
	}
	for _, cookies := range got {
		if len(cookies) != 3 || cookies["xs"] != "final" || cookies["c_user"] != "1000" || cookies["datr"] != "d" {
			t.Fatalf("cookies %v", cookies)
		}
	}
	line := strings.Join(args(), " ")
	if !strings.Contains(line, "--remote-debugging-pipe") || strings.Contains(line, "debugging-port") || !strings.HasSuffix(line, "https://www.facebook.com/") {
		t.Fatalf("browser arguments: %s", line)
	}
}

func TestRunStopsWhenAcceptSaysSo(t *testing.T) {
	opt, args := fakeOptions(t, "login")
	want := errors.New("another account")
	opt.Accept = func(context.Context, map[string]string) (bool, error) { return true, want }
	if err := Run(t.Context(), opt); !errors.Is(err, want) {
		t.Fatal(err)
	}
	args()
}

func TestRunWindowClosed(t *testing.T) {
	for _, tc := range []struct {
		mode    string
		accepts int
		err     error
	}{
		{"exit", 0, ErrClosed},
		{"close", 0, ErrClosed},
		{"login-close", 1, nil}, // closed right after the login: still saved
	} {
		t.Run(tc.mode, func(t *testing.T) {
			opt, args := fakeOptions(t, tc.mode)
			opt.settle = time.Hour
			accepts := 0
			opt.Accept = func(context.Context, map[string]string) (bool, error) { accepts++; return true, nil }
			if err := Run(t.Context(), opt); !errors.Is(err, tc.err) {
				t.Fatalf("err = %v, want %v", err, tc.err)
			}
			if accepts != tc.accepts {
				t.Fatalf("accept calls %d, want %d", accepts, tc.accepts)
			}
			args()
		})
	}
}

func TestRunEndsWithTheContext(t *testing.T) {
	opt, args := fakeOptions(t, "never")
	opt.Accept = func(context.Context, map[string]string) (bool, error) {
		t.Error("accepted without a login")
		return true, nil
	}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if err := Run(ctx, opt); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
	args()
}

func TestRunRejectsAnUnknownSite(t *testing.T) {
	if err := Run(t.Context(), Options{Site: "instagram", Browser: "/nonexistent"}); err == nil || !strings.Contains(err.Error(), "instagram") {
		t.Fatal(err)
	}
}

// With MEZZENGER_TEST_BROWSER set to a real browser, this checks the pipe and
// the clean-up against it. It opens a window but loads nothing from Facebook.
func TestRealBrowserPipe(t *testing.T) {
	binary := os.Getenv("MEZZENGER_TEST_BROWSER")
	if binary == "" {
		t.Skip("MEZZENGER_TEST_BROWSER is not set")
	}
	profile, err := os.MkdirTemp("", "mezzenger-login-")
	if err != nil {
		t.Fatal(err)
	}
	b, err := start(binary, profile, "about:blank")
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		cookies, err := b.cookies(t.Context(), ".facebook.com")
		pages, pageErr := b.pages(t.Context())
		if err == nil && pageErr == nil && pages > 0 {
			if len(cookies) != 0 {
				t.Errorf("a new profile already has cookies: %d", len(cookies))
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no page: %v %v %d", err, pageErr, pages)
		}
		time.Sleep(200 * time.Millisecond)
	}
	b.close()
	if err = removeProfile(profile); err != nil {
		t.Fatal(err)
	}
}
