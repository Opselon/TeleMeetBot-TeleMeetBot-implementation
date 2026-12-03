package engine

// Audio-leg probe test (PR #97 second half, C2): the loopback publication
// probe must capture tab audio too (audio:true) and report the audio
// outbound-rtp rows — bytes sent, codec and media-source level — so audio
// stops being a blind spot in the publish diagnostics.

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

func TestTabCapturePublishesAudioRows(t *testing.T) {
	browserBin(t)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	defer cancel()
	rep, err := PublishProbe(ctx, BrowserConfig{
		Executable: os.Getenv("TELEMEETBOT_BROWSER"),
		Headless:   true,
		GPU:        GPUModeOff,
		// The ambient SOCKS5 proxy (host.docker.internal:9050) is auto-detected
		// and breaks loopback ICE in this environment; the probe peers are
		// local, so force a direct launch.
		Proxy: "direct",
	}, MeetOptions{PresentMode: "tab", CaptureSource: "TeleMeet Media"}, PublishProbeOptions{Seconds: 4}, testLogger{t})
	if err != nil {
		t.Fatalf("publish probe: %v", err)
	}
	t.Logf("audio: label=%q state=%q bytes/s=%.0f codec=%q level=%.2f", rep.AudioLabel, rep.AudioTrackState, rep.AudioBytesPerSec, rep.AudioCodec, rep.AudioLevel)
	// The captured tab-audio track is labelled "Tab audio" by Chromium
	// (the same label live CDP showed on the real session); the video
	// track carries the web-contents-media-stream:// URL.
	if rep.AudioLabel != "Tab audio" {
		t.Fatalf("captured audio label = %q, want %q", rep.AudioLabel, "Tab audio")
	}
	if rep.AudioTrackState != "live" {
		t.Fatalf("captured audio track state = %q, want live", rep.AudioTrackState)
	}
	if rep.AudioBytesPerSec <= 0 {
		t.Fatalf("audio bytes/s = %.0f, want > 0 (audio must be encoded and sent)", rep.AudioBytesPerSec)
	}
	if !strings.Contains(rep.AudioCodec, "opus") {
		t.Fatalf("audio codec = %q, want opus", rep.AudioCodec)
	}
	if rep.AudioLevel <= 0 {
		t.Fatalf("media-source audio level = %.2f, want > 0 (the fixture oscillator must be audible)", rep.AudioLevel)
	}
}
