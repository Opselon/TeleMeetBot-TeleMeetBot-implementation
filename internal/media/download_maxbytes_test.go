package media

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Per-request MaxBytes override (background-switch disk budget): a file
// larger than the manager ceiling downloads when the request budget
// allows it, a smaller override caps below the manager ceiling, the
// disk fence honours the override, and yt-dlp gets --max-filesize from
// the override.
func TestDownloadRequestMaxBytesOverride(t *testing.T) {
	SetAllowLoopbackForTest(true)
	defer SetAllowLoopbackForTest(false)

	body := make([]byte, 8192)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	opts := DefaultOptions(t.TempDir())
	opts.MaxBytes = 1024 // manager ceiling below the body size
	opts.MinFreeBytes = 256 * 1024 * 1024
	opts.Timeout = 30 * time.Second
	m, err := NewManager(opts, noopLogger{})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	// Free space below MinFreeBytes but above the override fence floor:
	// the background budget already accounted for free space.
	m.diskFree = func(string) (int64, bool) { return 100 * 1024 * 1024, true }

	// Without override the manager ceiling rejects the body.
	if _, err := m.Download(context.Background(), DownloadRequest{URL: srv.URL + "/clip.mp4", Kind: "direct", ID: "no-override"}); err == nil {
		t.Fatal("download above manager ceiling without override succeeded")
	}
	// With a larger per-request budget it succeeds.
	res, err := m.Download(context.Background(), DownloadRequest{URL: srv.URL + "/clip.mp4", Kind: "direct", ID: "with-override", MaxBytes: 1024 * 1024})
	if err != nil {
		t.Fatalf("download with MaxBytes override: %v", err)
	}
	if res.Bytes != int64(len(body)) {
		t.Fatalf("bytes = %d, want %d", res.Bytes, len(body))
	}
	// A smaller override caps below the manager ceiling.
	if _, err := m.Download(context.Background(), DownloadRequest{URL: srv.URL + "/clip.mp4", Kind: "direct", ID: "small-override", MaxBytes: 512}); err == nil {
		t.Fatal("download above per-request override succeeded")
	}

	// yt-dlp argv carries the override as --max-filesize.
	args := m.ytdlpArgsMax("https://www.youtube.com/watch?v=abcdefghijk", "vid", "auto", "", "", 42424242)
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--max-filesize 42424242") {
		t.Fatalf("ytdlp args missing override --max-filesize: %v", args)
	}
}
