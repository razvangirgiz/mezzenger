package main

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/razvangirgiz/mezzenger/internal/store"
)

func TestRetryMediaRequeuesFailedDownloads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.db")
	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, id := range []string{"m1", "m2"} {
		if _, err = st.QueueDownload(ctx, "c", id, "e2ee", []byte("p"), 0); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = st.FailDownload(ctx, "c", "m1", 1, store.DownloadFailed, "gave up", 0); err != nil {
		t.Fatal(err)
	}
	if _, err = st.FailDownload(ctx, "c", "m2", 1, store.DownloadExpired, "expired", 0); err != nil {
		t.Fatal(err)
	}
	st.Close()

	out := captureStdout(t, func() { retryMediaCmd([]string{"-db", path}) })
	if !strings.Contains(out, "queued again: 1") || !strings.Contains(out, "pending: 1") || !strings.Contains(out, "expired: 1") {
		t.Fatalf("retry-media output:\n%s", out)
	}
	out = captureStdout(t, func() { retryMediaCmd([]string{"-db", path, "-expired"}) })
	if !strings.Contains(out, "queued again: 1") || !strings.Contains(out, "pending: 2") {
		t.Fatalf("retry-media -expired output:\n%s", out)
	}
}

func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = old }()
	fn()
	w.Close()
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
