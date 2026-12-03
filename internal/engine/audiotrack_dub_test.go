package engine

// Tests for the dubbed-track preference (PR #97 second half, C1): a
// non-dubbed Persian track beats the original, the original beats an
// auto-dubbed Persian track, and the auto-dub is only ever a last resort —
// said out loud in FallbackReason.
//
// Fixtures reuse the mock-player harness from audiotrack_test.go
// (htmlMultiAudioPlayer / servePage / newTestBrowser / ensureAudioTrack).

import (
	"fmt"
	"strings"
	"testing"
)

// dubFixture tracks: an original-language track, an auto-dubbed Persian
// track, and optionally a non-dubbed Persian track. The active track starts
// on the dub, like a real YouTube default.
func dubFixtureScript(tracks string, active int, origIdx int) string {
	return `
const tracks = ` + tracks + `;
window.__active = tracks[` + fmt.Sprintf("%d", active) + `];
const p = document.getElementById("movie_player");
p.getAvailableAudioTracks = () => tracks.map(t => ({
  getId: () => t.id,
  getName: () => t.name,
  Vp: { id: t.id },
  getLanguageInfo: () => ({ id: t.id.split(".")[0], name: t.name, isAutoDubbed: !!t.isAutoDubbed })
}));
p.getAudioTrack = () => ({
  getId: () => window.__active.id,
  getName: () => window.__active.name,
  Vp: { id: window.__active.id },
  getLanguageInfo: () => ({ id: window.__active.id.split(".")[0], name: window.__active.name, isAutoDubbed: !!window.__active.isAutoDubbed })
});
p.setAudioTrack = (track) => {
  const id = track.getId ? track.getId() : (track.Vp && track.Vp.id);
  const found = tracks.find(t => t.id === id);
  if (found) window.__active = found;
};
p.getPlayerResponse = () => ({
  captions: {
    playerCaptionsTracklistRenderer: {
      audioTracks: tracks.map(t => ({ audioTrackId: t.id })),
      defaultAudioTrackIndex: ` + fmt.Sprintf("%d", origIdx) + `
    }
  }
});
`
}

// TestIntegrationAudioTrackDubPreference drives the three orderings through
// one real Chromium.
func TestIntegrationAudioTrackDubPreference(t *testing.T) {
	if testing.Short() {
		t.Skip("integration test")
	}
	b, closeFn := newTestBrowser(t)
	defer closeFn()

	t.Run("PersianAutoDubLosesToOriginal", func(t *testing.T) {
		// Persian exists ONLY as an auto-dub; the original is French.
		// Requesting "fa" must pick the original, not the dub.
		url := servePage(t, htmlMultiAudioPlayer(dubFixtureScript(`[
  {id: "fr.1", name: "French (original)", isOriginal: true},
  {id: "fa.2", name: "Persian", isAutoDubbed: true}
]`, 1, 0)))
		page := openPage(t, b, url)
		defer func() { _ = page.Close() }()

		rep, err := ensureAudioTrack(page, MediaYouTube, "fa", testLogger{t})
		if err != nil {
			t.Fatalf("ensureAudioTrack(fa): %v", err)
		}
		if rep.Selected == nil || rep.Selected.ID != "fr.1" {
			t.Fatalf("expected the original fr.1 to beat the auto-dubbed Persian track, got %+v", rep.Selected)
		}
		if rep.Active.ID != "fr.1" {
			t.Fatalf("expected active track fr.1, got %+v", rep.Active)
		}
		if rep.Active.IsAutoDubbed {
			t.Fatalf("active track is still auto-dubbed: %+v", rep.Active)
		}
		if !strings.Contains(rep.FallbackReason, "auto-dub") {
			t.Fatalf("fallback reason must say the Persian track was an auto-dub: %q", rep.FallbackReason)
		}
	})

	t.Run("PersianAutoDubOnlyFallback", func(t *testing.T) {
		// No original marker anywhere and the only Persian track is a dub:
		// the dub is the last resort, and the report must say so.
		url := servePage(t, htmlMultiAudioPlayer(`
const tracks = [
  {id: "en.1", name: "English"},
  {id: "fa.2", name: "Persian", isAutoDubbed: true}
];
window.__active = tracks[0];
const p = document.getElementById("movie_player");
p.getAvailableAudioTracks = () => tracks.map(t => ({
  getId: () => t.id,
  getName: () => t.name,
  Vp: { id: t.id },
  getLanguageInfo: () => ({ id: t.id.split(".")[0], name: t.name, isAutoDubbed: !!t.isAutoDubbed })
}));
p.getAudioTrack = () => ({
  getId: () => window.__active.id,
  getName: () => window.__active.name,
  Vp: { id: window.__active.id },
  getLanguageInfo: () => ({ id: window.__active.id.split(".")[0], name: window.__active.name, isAutoDubbed: !!window.__active.isAutoDubbed })
});
p.setAudioTrack = (track) => {
  const id = track.getId ? track.getId() : (track.Vp && track.Vp.id);
  const found = tracks.find(t => t.id === id);
  if (found) window.__active = found;
};
p.getPlayerResponse = () => ({}); // no captions or original markers
`))
		page := openPage(t, b, url)
		defer func() { _ = page.Close() }()

		rep, err := ensureAudioTrack(page, MediaYouTube, "fa", testLogger{t})
		if err != nil {
			t.Fatalf("ensureAudioTrack(fa): %v", err)
		}
		if rep.Selected == nil || rep.Selected.ID != "fa.2" {
			t.Fatalf("expected the auto-dubbed fa.2 as the last resort, got %+v", rep.Selected)
		}
		if !strings.Contains(rep.FallbackReason, "only available as an auto-dubbed track") {
			t.Fatalf("fallback reason must name the auto-dub last resort: %q", rep.FallbackReason)
		}
	})

	t.Run("AutoModePrefersOriginalOverDubbedPersian", func(t *testing.T) {
		// "auto" must not grab a dubbed Persian track when the original exists.
		url := servePage(t, htmlMultiAudioPlayer(dubFixtureScript(`[
  {id: "ja.1", name: "Japanese (original)", isOriginal: true},
  {id: "fa.2", name: "Persian", isAutoDubbed: true}
]`, 1, 0)))
		page := openPage(t, b, url)
		defer func() { _ = page.Close() }()

		rep, err := ensureAudioTrack(page, MediaYouTube, "auto", testLogger{t})
		if err != nil {
			t.Fatalf("ensureAudioTrack(auto): %v", err)
		}
		if rep.Selected == nil || rep.Selected.ID != "ja.1" {
			t.Fatalf("expected auto to pick the original ja.1 over the dubbed Persian track, got %+v", rep.Selected)
		}
	})

	t.Run("NonDubbedPersianStillWins", func(t *testing.T) {
		// A real Persian track still beats the original: the ordering is
		// non-dubbed Persian first, not original first.
		url := servePage(t, htmlMultiAudioPlayer(dubFixtureScript(`[
  {id: "fr.1", name: "French (original)", isOriginal: true},
  {id: "fa.2", name: "Persian", isAutoDubbed: false}
]`, 0, 0)))
		page := openPage(t, b, url)
		defer func() { _ = page.Close() }()

		rep, err := ensureAudioTrack(page, MediaYouTube, "fa", testLogger{t})
		if err != nil {
			t.Fatalf("ensureAudioTrack(fa): %v", err)
		}
		if rep.Selected == nil || rep.Selected.ID != "fa.2" {
			t.Fatalf("expected the non-dubbed Persian fa.2 to win, got %+v", rep.Selected)
		}
		if rep.FallbackReason != "" {
			t.Fatalf("no fallback expected when a real Persian track exists, got %q", rep.FallbackReason)
		}
	})
}
