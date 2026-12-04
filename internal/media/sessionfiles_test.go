package media

// Tests for the switch media-cleanup round: the session-scoped purge
// (RemoveSessionFiles) and the subtitle manifest tracking fix.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestRemoveSessionFilesKeepsOnlyCurrentMedia proves the purge behind a
// video switch: every managed file of the session is removed except the
// currently-playing entry and its sidecars, untracked residue of the
// session is swept too, and other sessions' files are untouched.
func TestRemoveSessionFilesKeepsOnlyCurrentMedia(t *testing.T) {
	m, dir := testManager(t, time.Hour)
	expires := time.Now().Add(time.Hour)

	write := func(name, body string) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
		return p
	}
	add := func(id, path string) {
		t.Helper()
		if err := m.entries.Add(Entry{
			ID: id, Path: path, URL: "https://example.com/" + id,
			Kind: "video", ContentType: "video/mp4",
			Bytes: 4, FetchedAt: time.Now(), ExpiresAt: expires,
		}); err != nil {
			t.Fatalf("add %s: %v", id, err)
		}
	}

	// Session s1: an old generation (video + subtitle sidecar), the current
	// generation (video + subtitle sidecar), and an untracked residue file.
	oldPath := write("ses-s1-g1.mp4", "old video")
	oldSub := write("ses-s1-g1-sub-en.vtt", "WEBVTT\n\nold captions")
	curPath := write("ses-s1-g2.mp4", "current video")
	curSub := write("ses-s1-g2-sub-en.vtt", "WEBVTT\n\ncurrent captions")
	residue := write("ses-s1-g1.mp4.part", "partial")
	add("ses-s1-g1", oldPath)
	add("ses-s1-g1-sub-en", oldSub)
	add("ses-s1-g2", curPath)
	add("ses-s1-g2-sub-en", curSub)

	// Another session's file must survive the purge.
	otherPath := write("ses-s2-g1.mp4", "other session")
	add("ses-s2-g1", otherPath)

	if n := m.RemoveSessionFiles("ses-s1", "ses-s1-g2"); n != 2 {
		t.Fatalf("removed = %d, want 2 (old video + its subtitle sidecar)", n)
	}
	for _, wantGone := range []string{oldPath, oldSub, residue} {
		if _, err := os.Stat(wantGone); !os.IsNotExist(err) {
			t.Fatalf("%s still exists after purge", wantGone)
		}
	}
	for _, wantKept := range []string{curPath, curSub, otherPath} {
		if _, err := os.Stat(wantKept); err != nil {
			t.Fatalf("%s missing after purge: %v", wantKept, err)
		}
	}
	for _, id := range []string{"ses-s1-g2", "ses-s1-g2-sub-en", "ses-s2-g1"} {
		if _, ok := m.entries.Get(id); !ok {
			t.Fatalf("manifest lost kept entry %s", id)
		}
	}
	for _, id := range []string{"ses-s1-g1", "ses-s1-g1-sub-en"} {
		if _, ok := m.entries.Get(id); ok {
			t.Fatalf("manifest still holds removed entry %s", id)
		}
	}
}

// TestRemoveSessionFilesWithNoKeepRemovesEverything proves the browser-mode
// fallback case: when nothing is playing locally (keepID empty), the whole
// session stem is removed.
func TestRemoveSessionFilesWithNoKeepRemovesEverything(t *testing.T) {
	m, dir := testManager(t, time.Hour)
	expires := time.Now().Add(time.Hour)
	p := filepath.Join(dir, "ses-s9-g1.mp4")
	if err := os.WriteFile(p, []byte("video"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := m.entries.Add(Entry{
		ID: "ses-s9-g1", Path: p, URL: "https://example.com/x",
		Kind: "video", ContentType: "video/mp4",
		Bytes: 5, FetchedAt: time.Now(), ExpiresAt: expires,
	}); err != nil {
		t.Fatalf("add: %v", err)
	}
	if n := m.RemoveSessionFiles("ses-s9", ""); n != 1 {
		t.Fatalf("removed = %d, want 1", n)
	}
	if _, err := os.Stat(p); !os.IsNotExist(err) {
		t.Fatalf("file still exists after purge")
	}
}

// TestReleaseOldEntryKeepsTrackedGeneration is the regression test for the
// sweep guard: freeing the OLD (base-id) file after a switch must not
// delete the NEW generation's file, even though the new file's name
// contains the old id ("ses-<id>-g3" contains "ses-<id>"). Before the
// guard, sweepIDFiles' bare Contains rule deleted the just-adopted file
// out from under the playing video.
func TestReleaseOldEntryKeepsTrackedGeneration(t *testing.T) {
	m, dir := testManager(t, time.Hour)
	expires := time.Now().Add(time.Hour)

	oldPath := filepath.Join(dir, "ses-s1.webm")
	newPath := filepath.Join(dir, "ses-s1-g1.webm")
	for _, p := range []string{oldPath, newPath} {
		if err := os.WriteFile(p, []byte("video"), 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	for _, e := range []Entry{
		{ID: "ses-s1", Path: oldPath, URL: "https://example.com/a", Kind: "video", ContentType: "video/webm", Bytes: 5, FetchedAt: time.Now(), ExpiresAt: expires},
		{ID: "ses-s1-g1", Path: newPath, URL: "https://example.com/b", Kind: "video", ContentType: "video/webm", Bytes: 5, FetchedAt: time.Now(), ExpiresAt: expires},
	} {
		if err := m.entries.Add(e); err != nil {
			t.Fatalf("add %s: %v", e.ID, err)
		}
	}
	if !m.Lease("ses-s1", "owner-s1") {
		t.Fatal("lease of the old entry failed")
	}

	// The switch's free of the old file: ReleaseAndDelete removes only the
	// exact entry, then sweeps by the old (base) id.
	if !m.ReleaseAndDelete("ses-s1", "owner-s1") {
		t.Fatal("ReleaseAndDelete of the old entry reported no removal")
	}
	if _, err := os.Stat(oldPath); !os.IsNotExist(err) {
		t.Fatalf("old file still exists after release")
	}
	if _, err := os.Stat(newPath); err != nil {
		t.Fatalf("new generation file was deleted by the old entry's sweep: %v", err)
	}
	if _, ok := m.entries.Get("ses-s1-g1"); !ok {
		t.Fatal("new generation entry lost from the manifest")
	}
}

// TestPrepareSubtitleTracksManifestEntry proves the subtitle fix: a prepared
// subtitle is recorded in the manifest with the video's expiry, so the
// janitor's orphan sweep cannot delete it mid-playback and a video switch
// removes it with its video (via RemoveSessionFiles' keep rule).
func TestPrepareSubtitleTracksManifestEntry(t *testing.T) {
	dir := t.TempDir()
	opts := DefaultOptions(dir)
	opts.Enabled = true
	m, err := NewManager(opts, &testLog{t: t})
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	expires := time.Now().Add(time.Hour)

	vtt := filepath.Join(dir, "vid.en.vtt")
	if err := os.WriteFile(vtt, []byte("WEBVTT\n\n1\n00:00:01.000 --> 00:00:02.000\nhi\n"), 0o600); err != nil {
		t.Fatalf("write vtt: %v", err)
	}
	sub, err := m.prepareSubtitle("vid", expires)
	if err != nil {
		t.Fatalf("prepareSubtitle: %v", err)
	}
	if sub.Lang != "en" {
		t.Fatalf("subtitle lang = %q, want en", sub.Lang)
	}
	entry, ok := m.entries.Get("vid-sub-en")
	if !ok {
		t.Fatal("subtitle entry missing from the manifest (the untracked-file bug is back)")
	}
	if entry.Path != sub.Path {
		t.Fatalf("manifest path = %q, want %q", entry.Path, sub.Path)
	}
	if !entry.ExpiresAt.Equal(expires) {
		t.Fatalf("manifest expiry = %v, want %v", entry.ExpiresAt, expires)
	}
	if !strings.HasPrefix(entry.URL, "subtitle:") {
		t.Fatalf("manifest URL = %q, want subtitle:<videoID>", entry.URL)
	}
}
