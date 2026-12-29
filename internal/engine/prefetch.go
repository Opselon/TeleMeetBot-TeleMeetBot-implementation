package engine

// Background download slot: prefetch + background switch.
//
// While a track plays, the NEXT track must already be downloading — not
// start downloading when the user taps Switch now or when the current
// track ends. This file owns the single pending slot that makes that
// true:
//
//   - Enqueueing during playback background-downloads the next-up item
//     immediately (only that one: current + one pending, never the whole
//     queue, however long it is).
//   - After every advance/switch the new next-up item starts prefetching.
//   - Switch now (jump/next/previous/auto-advance) is instant when the
//     prefetched file is ready; when it is still downloading, the tap
//     marks the pending download switch-when-ready and the switch lands
//     automatically on completion — the download never starts at tap time
//     for an item that was already next-up.
//   - An explicit background switch (StartBackgroundSwitch) downloads in
//     the background and auto-switches on completion.
//   - A newer target supersedes the pending slot: the old download is
//     cancelled and its partial file deleted BEFORE the new download
//     starts, so the current+one invariant holds at every instant.
//   - Cancel, failure, supersede and session stop all remove the partial
//     file and leave the current playback untouched. The previous local
//     file is deleted after a successful switch (the existing applySwitch
//     adoption path), never before.
//   - The size ceiling for a background download is the disk itself:
//     free space + the current file's bytes (deleted after the switch)
//     − a safety margin, replacing the fixed manager ceiling for this
//     path only. Too little room fails fast, before any byte is fetched,
//     with the sizes in the message.
//
// Progress rides the existing card refresh: the pending state is part of
// Snapshot, and no extra Telegram edit loop exists here.

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	mediateam "github.com/Opselon/TeleMeetBot/internal/media"
)

// Pending switch phases, as rendered on the session card.
const (
	PendingDownloading = "downloading"
	PendingReady       = "ready"
	PendingSwitching   = "switching"
	PendingFailed      = "failed"
)

// Disk-budget constants for background downloads.
const (
	// bgDiskSafetyMargin is kept free after the switch completes.
	bgDiskSafetyMargin = 512 * 1024 * 1024
	// bgDiskMinBudget is the smallest budget worth starting a download
	// for; below it the request fails fast with the sizes named.
	bgDiskMinBudget = 64 * 1024 * 1024
)

// PendingSwitch is the card-facing view of the background download slot.
type PendingSwitch struct {
	Active bool
	// Phase is downloading | ready | switching | failed.
	Phase string
	URL   string
	Title string
	// QueueItemID is the queue item being prefetched ("" for an explicit
	// background switch target that is not a queue item).
	QueueItemID string
	Bytes       int64
	Total       int64
	Speed       int64
	// Percent is 0-100 when Total is known, -1 when it is not.
	Percent    int
	ETASeconds int64
	// SwitchWhenReady means the switch lands automatically when the
	// download completes (explicit switch, or Switch now was tapped).
	// A plain prefetch has it false: the file waits for its turn.
	SwitchWhenReady bool
	// Error is the user-facing failure reason when Phase is failed.
	Error string
}

// pendingState is the internal slot occupant. All fields are guarded by
// Session.pendingMu except done/cancel/target/dlID/gen, which are fixed
// at creation.
type pendingState struct {
	gen             uint64
	target          MediaTarget
	queueItemID     string
	switchWhenReady bool
	browserOnly     bool
	phase           string
	bytes           int64
	total           int64
	speed           int64
	percent         int
	etaSeconds      int64
	errText         string
	result          *downloadResult
	adopted         bool
	superseded      bool
	dlID            string
	cancel          context.CancelFunc
	done            chan struct{}
	// switchDone is created when a ready occupant starts switching
	// synchronously from a caller goroutine (Switch now on a ready
	// prefetch); supersede waits for it so cleanup can never delete a
	// file mid-adoption.
	switchDone chan struct{}
}

// IsPlaylistURL reports whether raw is a playlist-only link (a YouTube
// playlist page, or a list parameter with no video). Such a link has no
// single track to download: callers must say so immediately instead of
// faking progress. A watch link that also carries a list parameter is a
// single video and is not a playlist URL.
func IsPlaylistURL(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	if host != "youtu.be" && !strings.HasSuffix(host, "youtube.com") {
		return false
	}
	if strings.Trim(u.Path, "/") == "playlist" {
		return true
	}
	return u.Query().Get("list") != "" && u.Query().Get("v") == "" && host != "youtu.be"
}

// pendingSnapshot copies the slot state for Snapshot/card rendering.
func (s *Session) pendingSnapshot() PendingSwitch {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	p := s.pending
	if p == nil {
		return PendingSwitch{Percent: -1, ETASeconds: -1}
	}
	return PendingSwitch{
		Active:          true,
		Phase:           p.phase,
		URL:             p.target.URL,
		Title:           itemTitle(p.target.URL),
		QueueItemID:     p.queueItemID,
		Bytes:           p.bytes,
		Total:           p.total,
		Speed:           p.speed,
		Percent:         p.percent,
		ETASeconds:      p.etaSeconds,
		SwitchWhenReady: p.switchWhenReady,
		Error:           p.errText,
	}
}

// StartBackgroundSwitch begins switching to rawURL in the background: in
// Download mode the target downloads immediately while the current track
// keeps playing, progress is visible in Snapshot, and the switch lands
// automatically when the file is ready. In Browser/Auto mode there is
// nothing to download, so the switch runs asynchronously at once.
//
// A playlist or (in Download mode) non-downloadable link is rejected
// immediately with an honest error and no fake progress; the current
// playback is untouched. A newer call supersedes any pending download,
// deleting its partial file before the new fetch starts.
func (s *Session) StartBackgroundSwitch(rawURL string) error {
	if IsPlaylistURL(rawURL) {
		return errors.New("that is a playlist link — playlists cannot be downloaded in the background; send a single video/track link instead. The current track keeps playing")
	}
	target, err := ClassifyMedia(rawURL)
	if err != nil {
		return err
	}
	if s.ctx != nil && s.ctx.Err() != nil {
		return s.ctx.Err()
	}
	if s.mediaTab() == nil && s.switchRun == nil {
		return errors.New("media page is not available")
	}
	downloadable := mediateam.IsDownloadable(string(target.Kind))
	if s.playMode == mediateam.ModeDownload && !IsLocalMediaURL(target.URL) {
		if !downloadable {
			return fmt.Errorf("that link is a %s page, not downloadable media — it cannot be fetched in the background. The current track keeps playing", target.Kind)
		}
		if mgr := s.mediaManager(); (mgr == nil || !mgr.Enabled()) && s.bgDownloadRun == nil {
			return ErrDownloadUnavailable
		}
		return s.startPending(target, "", true)
	}
	// Browser/Auto: no download leg, switch asynchronously right away.
	return s.startPending(target, "", true)
}

// CancelBackgroundSwitch cancels the pending download/switch: the partial
// (or ready prefetched) file is deleted and the current playback is left
// exactly as it was. It reports false when there is nothing cancellable
// (no pending slot, or a switch already navigating the tab).
func (s *Session) CancelBackgroundSwitch() bool {
	s.pendingMu.Lock()
	p := s.pending
	if p == nil || p.phase == PendingSwitching {
		s.pendingMu.Unlock()
		return false
	}
	// Suppress an immediate prefetch restart of the same next-up item:
	// cancelling must mean cancelled until the queue picture changes or
	// the user explicitly switches to it.
	if p.queueItemID != "" && !p.switchWhenReady {
		s.pendingSuppress = p.queueItemID
	}
	s.pending = nil
	p.superseded = true
	s.pendingMu.Unlock()

	if p.cancel != nil {
		p.cancel()
	}
	s.waitPending(p)
	s.cleanupPending(p, "background switch cancelled")
	s.logger().Infof("[PIPELINE:prefetch] session %s: pending download of %q cancelled; current track untouched", s.ID, truncateStr(p.target.URL, 80))
	s.emit(EventState, "background download cancelled")
	return true
}

// ensurePrefetchNext starts (or keeps) the background download of the
// next-up queue item. It is called after enqueue, advance and switch, so
// the pipeline stays full. Only the next-up item is ever prefetched,
// however many items are queued behind it.
func (s *Session) ensurePrefetchNext() {
	if s.playMode != mediateam.ModeDownload {
		return
	}
	if mgr := s.mediaManager(); (mgr == nil || !mgr.Enabled()) && s.bgDownloadRun == nil {
		return
	}
	if s.ctx != nil && s.ctx.Err() != nil {
		return
	}
	items, curIdx := s.QueueSnapshot()
	var next *QueueItem
	if curIdx >= 0 && curIdx+1 < len(items) {
		next = &items[curIdx+1]
	}

	s.pendingMu.Lock()
	if s.pendingWaiters > 0 {
		// A newer explicit target is being installed; it will ensure
		// the prefetch for whatever is next-up after it lands. A
		// prefetch started here would steal its generation.
		s.pendingMu.Unlock()
		return
	}
	p := s.pending
	if p != nil && p.switchWhenReady {
		// An explicit switch owns the slot; when it lands it re-runs
		// ensurePrefetchNext for whatever is next-up then.
		s.pendingMu.Unlock()
		return
	}
	if next == nil {
		// Nothing upcoming: a stale prefetch must not hold disk.
		if p != nil {
			s.pendingMu.Unlock()
			s.dropPending(p, "no longer next-up")
			return
		}
		s.pendingMu.Unlock()
		return
	}
	if p != nil && p.queueItemID == next.ID {
		// Already downloading/ready/failed for exactly this item. A
		// failure is not retried here (every enqueue would restart a
		// doomed fetch); Switch now / auto-advance retries explicitly.
		s.pendingMu.Unlock()
		return
	}
	if s.pendingSuppress == next.ID {
		s.pendingMu.Unlock()
		return
	}
	s.pendingSuppress = ""
	s.pendingMu.Unlock()

	if IsPlaylistURL(next.URL) || !mediateam.IsDownloadable(string(next.Kind)) || IsLocalMediaURL(next.URL) {
		// Nothing to prefetch: the switch will navigate the browser.
		// Drop a stale prefetch of a different item so the slot and the
		// disk stay honest.
		if p != nil {
			s.dropPending(p, "next-up is not downloadable")
		}
		return
	}
	target := MediaTarget{URL: next.URL, Kind: next.Kind}
	if err := s.startPending(target, next.ID, false); err != nil {
		s.logger().Warnf("[PIPELINE:prefetch] session %s: prefetch next-up %q: %v", s.ID, truncateStr(next.URL, 80), err)
	}
}

// waitPending waits for an occupant's download goroutine and, when a
// ready occupant is switching synchronously from another goroutine, for
// that switch too. Callers must have detached the occupant first, so no
// new switch can start for it while waiting.
func (s *Session) waitPending(p *pendingState) {
	<-p.done
	s.pendingMu.Lock()
	sd := p.switchDone
	s.pendingMu.Unlock()
	if sd != nil {
		<-sd
	}
}

// dropPending removes a specific pending occupant (supersede/cancel path
// shared by ensurePrefetchNext): cancel, wait for its goroutine, delete
// its partial/ready file.
func (s *Session) dropPending(p *pendingState, why string) {
	s.pendingMu.Lock()
	if s.pending != p {
		s.pendingMu.Unlock()
		return
	}
	s.pending = nil
	p.superseded = true
	s.pendingMu.Unlock()
	if p.cancel != nil {
		p.cancel()
	}
	s.waitPending(p)
	s.cleanupPending(p, why)
}

// startPending installs a new slot occupant, superseding the previous
// one. The previous download is cancelled and its partial file deleted
// BEFORE the new download starts (current+one invariant). The fetch runs
// in its own goroutine; startPending returns as soon as it is launched.
func (s *Session) startPending(target MediaTarget, queueItemID string, switchWhenReady bool) error {
	// Same target already pending: just arm/disarm switch-when-ready.
	s.pendingMu.Lock()
	if p := s.pending; p != nil && p.target.URL == target.URL && p.phase != PendingFailed {
		if switchWhenReady && !p.switchWhenReady {
			p.switchWhenReady = true
			if p.phase == PendingReady {
				// Already downloaded: switch now, instantly.
				s.pendingMu.Unlock()
				s.performPendingSwitch(p)
				return nil
			}
		}
		s.pendingMu.Unlock()
		return nil
	}
	s.pendingReqGen++
	gen := s.pendingReqGen
	s.pendingWaiters++
	old := s.pending
	s.pending = nil
	if old != nil {
		old.superseded = true
	}
	s.pendingMu.Unlock()

	if old != nil {
		if old.cancel != nil {
			old.cancel()
		}
		s.waitPending(old)
		s.cleanupPending(old, "superseded by a newer target")
	}

	browserOnly := s.playMode != mediateam.ModeDownload || !mediateam.IsDownloadable(string(target.Kind)) || IsLocalMediaURL(target.URL)
	ctx, cancel := context.WithCancel(s.sessionLifespanCtx())
	p := &pendingState{
		gen:             gen,
		target:          target,
		queueItemID:     queueItemID,
		switchWhenReady: switchWhenReady,
		browserOnly:     browserOnly,
		phase:           PendingDownloading,
		percent:         -1,
		etaSeconds:      -1,
		// The id must not contain the session download id (or another
		// pending id) as a substring: freeing a file sweeps by substring,
		// and the previous track's cleanup must never delete this file.
		dlID:   fmt.Sprintf("bg-%s-%06d-z", s.ID, gen),
		cancel: cancel,
		done:   make(chan struct{}),
	}
	if browserOnly {
		p.phase = PendingSwitching
	}

	s.pendingMu.Lock()
	s.pendingWaiters--
	if gen != s.pendingReqGen {
		// A newer request arrived while the old download was being
		// cleaned up; it owns the slot now.
		s.pendingMu.Unlock()
		cancel()
		return nil
	}
	s.pending = p
	s.pendingMu.Unlock()

	s.logger().Infof("[PIPELINE:prefetch] session %s: background %s of %q started (switchWhenReady=%v)", s.ID, map[bool]string{true: "switch", false: "download"}[browserOnly], truncateStr(target.URL, 80), switchWhenReady)
	go s.runPending(ctx, p)
	return nil
}

// runPending is the slot goroutine: download (with progress), then either
// wait ready for its turn or switch immediately when armed.
func (s *Session) runPending(ctx context.Context, p *pendingState) {
	defer close(p.done)
	defer func() {
		if r := recover(); r != nil {
			s.logger().Errorf("[PIPELINE:prefetch] session %s: pending goroutine panicked: %v", s.ID, r)
			s.failPending(p, fmt.Errorf("background download failed: %v", r))
		}
	}()

	if p.browserOnly {
		// No download leg: navigate now. SwitchMedia records state/phase
		// and rolls back on failure, keeping the previous track.
		if err := s.SwitchMedia(p.target.URL); err != nil {
			s.failPending(p, err)
			return
		}
		s.finishPendingSwitch(p)
		return
	}

	budget, err := s.bgDiskBudget()
	if err != nil {
		s.failPending(p, err)
		return
	}

	progress := func(pr mediateam.Progress) {
		if pr.ID != p.dlID {
			return
		}
		s.pendingMu.Lock()
		if s.pending == p && p.phase == PendingDownloading {
			p.bytes = pr.Bytes
			p.total = pr.Total
			p.speed = pr.Speed
			p.percent = int(pr.Percent)
			if pr.Total > 0 && pr.Percent < 0 {
				p.percent = int(pr.Bytes * 100 / pr.Total)
			}
			p.etaSeconds = pr.ETA
			if p.etaSeconds == 0 {
				p.etaSeconds = -1
			}
		}
		s.pendingMu.Unlock()
	}

	var res *downloadResult
	if s.bgDownloadRun != nil {
		res, err = s.bgDownloadRun(ctx, p.target, p.dlID, budget, progress)
	} else {
		mgr := s.mediaManager()
		if mgr == nil || !mgr.Enabled() {
			s.failPending(p, ErrDownloadUnavailable)
			return
		}
		unsub := mgr.SubscribeProgress(progress)
		res, err = s.runDownloadWithIDMax(ctx, mgr, p.target, p.dlID, budget)
		unsub()
	}
	if err != nil {
		// Partial cleanup happens for every failure shape; the current
		// playback/state is never touched here.
		s.cleanupPendingFiles(p)
		if ctx.Err() != nil {
			// Cancelled/superseded/stopped: the slot was already
			// detached by whoever cancelled us. Nothing to record.
			return
		}
		s.failPending(p, err)
		return
	}

	// Lease before recording ready so the TTL janitor can never reap the
	// prefetched file while it waits for its turn.
	s.leaseMedia(res)

	s.pendingMu.Lock()
	p.result = res
	p.bytes = res.Bytes
	p.total = res.Bytes
	p.percent = 100
	p.speed = 0
	p.etaSeconds = 0
	if p.superseded || s.pending != p {
		s.pendingMu.Unlock()
		s.cleanupPending(p, "superseded while downloading")
		return
	}
	p.phase = PendingReady
	armed := p.switchWhenReady
	s.pendingMu.Unlock()

	s.logger().Infof("[PIPELINE:prefetch] session %s: background download ready %q (%s, armed=%v)", s.ID, truncateStr(p.target.URL, 80), humanBytesI(res.Bytes), armed)
	s.emit(EventState, "next track downloaded in the background")
	if armed {
		s.performPendingSwitch(p)
	}
}

// performPendingSwitch lands a ready pending download: adopt the file
// (no re-download), free the previous track after the switch, move the
// queue cursor when the target is a queue item, then prefetch the new
// next-up item.
func (s *Session) performPendingSwitch(p *pendingState) {
	s.pendingMu.Lock()
	if s.pending != p || p.result == nil {
		s.pendingMu.Unlock()
		return
	}
	p.phase = PendingSwitching
	p.switchDone = make(chan struct{})
	switchDone := p.switchDone
	res := p.result
	s.pendingMu.Unlock()
	defer close(switchDone)

	err := s.switchWithPreDownloaded(p.target, res)
	if err != nil {
		if errors.Is(err, errSwitchSuperseded) {
			s.cleanupPending(p, "switch superseded")
			s.clearPendingIf(p)
			return
		}
		// Rollback inside the switch kept the previous track playing.
		// The prefetched file is deleted; the failure stays on the card.
		s.cleanupPending(p, "background switch failed")
		s.failPending(p, err)
		return
	}

	s.pendingMu.Lock()
	p.adopted = true
	s.pendingMu.Unlock()
	s.finishPendingSwitch(p)
}

// finishPendingSwitch records a landed pending switch: clear the slot,
// move the queue cursor to the item (when it is one), and prefetch the
// new next-up item.
func (s *Session) finishPendingSwitch(p *pendingState) {
	s.clearPendingIf(p)
	if p.queueItemID != "" {
		s.queueMu.Lock()
		for i, it := range s.queue {
			if it.ID == p.queueItemID {
				s.queueIdx = i
				s.applyItemQualityLocked(it)
				s.applyItemCaptionLocked(it)
				break
			}
		}
		s.queueMu.Unlock()
		s.promoteQueueLease(p.target.URL)
	}
	s.ensurePrefetchNext()
}

// failPending records a failure on the card. The current playback and
// state are untouched; the failed occupant stays visible until a newer
// target supersedes it or the user retries via Switch now.
func (s *Session) failPending(p *pendingState, err error) {
	s.pendingMu.Lock()
	if s.pending != p {
		s.pendingMu.Unlock()
		return
	}
	p.phase = PendingFailed
	p.speed = 0
	if isDiskBudgetError(err) {
		p.errText = err.Error()
	} else {
		p.errText = mediateam.FriendlyUserMessage(err)
	}
	s.pendingMu.Unlock()
	s.logger().Warnf("[PIPELINE:prefetch] session %s: background download of %q failed: %v (current track keeps playing)", s.ID, truncateStr(p.target.URL, 80), err)
	s.emit(EventState, "background download failed; current track keeps playing")
}

func (s *Session) clearPendingIf(p *pendingState) {
	s.pendingMu.Lock()
	if s.pending == p {
		s.pending = nil
	}
	s.pendingMu.Unlock()
}

// cleanupPending deletes the occupant's file (ready result or partial)
// unless it was adopted as the playing track.
func (s *Session) cleanupPending(p *pendingState, why string) {
	s.pendingMu.Lock()
	adopted := p.adopted
	res := p.result
	p.result = nil
	s.pendingMu.Unlock()
	if adopted {
		return
	}
	if res != nil {
		s.freeLocalMediaEntry(&localMedia{id: res.ID, path: res.Path}, why)
	}
	s.cleanupPendingFiles(p)
}

// cleanupPendingFiles sweeps partial artifacts for the pending download
// id. It never touches an adopted file.
func (s *Session) cleanupPendingFiles(p *pendingState) {
	s.pendingMu.Lock()
	adopted := p.adopted
	s.pendingMu.Unlock()
	if adopted || p.dlID == "" {
		return
	}
	if mgr := s.mediaManager(); mgr != nil && mgr.Enabled() {
		_ = mgr.Remove(p.dlID)
	}
}

// cancelPendingForStop cancels the slot without waiting (Stop path; the
// lifespan cancellation reaches the download through its context).
func (s *Session) cancelPendingForStop() {
	s.pendingMu.Lock()
	p := s.pending
	s.pending = nil
	if p != nil {
		p.superseded = true
	}
	s.pendingMu.Unlock()
	if p != nil && p.cancel != nil {
		p.cancel()
	}
}

// cancelPendingAndWait cancels the slot and waits (bounded) for its
// goroutine, then deletes its partial/ready file. Session teardown path.
func (s *Session) cancelPendingAndWait() {
	s.pendingMu.Lock()
	p := s.pending
	s.pending = nil
	if p != nil {
		p.superseded = true
	}
	s.pendingMu.Unlock()
	if p == nil {
		return
	}
	if p.cancel != nil {
		p.cancel()
	}
	waited := make(chan struct{})
	go func() { s.waitPending(p); close(waited) }()
	select {
	case <-waited:
	case <-time.After(5 * time.Second):
		s.logger().Warnf("[PIPELINE:prefetch] session %s: pending download did not unwind within 5s on stop", s.ID)
	}
	s.cleanupPending(p, "session stop or close")
}

// ---- disk budget -----------------------------------------------------------

type diskBudgetError struct{ msg string }

func (e *diskBudgetError) Error() string { return e.msg }

func isDiskBudgetError(err error) bool {
	var de *diskBudgetError
	return errors.As(err, &de)
}

// bgDiskBudget computes the background-download size ceiling: free disk
// + the current local file's bytes (deleted after the switch) − safety
// margin. Below the minimum it fails fast with every size named, before
// any byte is fetched. Unknown free space returns 0 (manager default
// ceiling) rather than guessing.
func (s *Session) bgDiskBudget() (int64, error) {
	var free int64
	var ok bool
	if s.bgFreeBytes != nil {
		free, ok = s.bgFreeBytes()
	} else if mgr := s.mediaManager(); mgr != nil {
		free, ok = mgr.FreeBytes()
	}
	if !ok {
		return 0, nil
	}
	s.mu.RLock()
	var current int64
	if s.localFile != nil {
		current = s.localFile.bytes
	}
	s.mu.RUnlock()
	budget := free + current - bgDiskSafetyMargin
	if budget < bgDiskMinBudget {
		return 0, &diskBudgetError{msg: fmt.Sprintf(
			"not enough disk space to download the next track in the background: %s free, current track %s (freed after the switch), safety margin %s — only %s available, need at least %s. The current track keeps playing",
			humanBytesI(free), humanBytesI(current), humanBytesI(bgDiskSafetyMargin), humanBytesI(max(budget, 0)), humanBytesI(bgDiskMinBudget))}
	}
	return budget, nil
}

// ---- queue-item switching --------------------------------------------------

// switchToQueueItem switches playback to a queue item, honouring the
// background slot: ready prefetch switches instantly with no download;
// a download already in flight is armed to switch on completion
// (deferred=true, progress on the card); otherwise the background
// download starts now and switches when ready. Browser mode and
// non-downloadable items switch synchronously as before.
func (s *Session) switchToQueueItem(item QueueItem) (deferred bool, err error) {
	target := MediaTarget{URL: item.URL, Kind: item.Kind}
	if s.playMode != mediateam.ModeDownload || !mediateam.IsDownloadable(string(item.Kind)) || IsPlaylistURL(item.URL) || IsLocalMediaURL(item.URL) {
		if err := s.SwitchMedia(item.URL); err != nil {
			// Pinned semantics: the cursor points at the attempted
			// item after a failed switch, so the failure is visible
			// and a retry targets the same item.
			s.moveQueueCursor(item.ID)
			return false, err
		}
		s.moveQueueCursor(item.ID)
		s.promoteQueueLease(item.URL)
		s.ensurePrefetchNext()
		return false, nil
	}
	if mgr := s.mediaManager(); (mgr == nil || !mgr.Enabled()) && s.bgDownloadRun == nil {
		// Download unavailable: the synchronous path falls back to
		// browser navigation, exactly as before.
		if err := s.SwitchMedia(item.URL); err != nil {
			s.moveQueueCursor(item.ID)
			return false, err
		}
		s.moveQueueCursor(item.ID)
		s.promoteQueueLease(item.URL)
		return false, nil
	}

	s.pendingMu.Lock()
	p := s.pending
	if p != nil && p.queueItemID == item.ID && p.phase == PendingReady && p.result != nil {
		p.switchWhenReady = true
		s.pendingMu.Unlock()
		// Instant: adopt the prefetched file, no download at tap time.
		s.performPendingSwitch(p)
		s.pendingMu.Lock()
		failed := s.pending == p && p.phase == PendingFailed
		errText := p.errText
		s.pendingMu.Unlock()
		if failed {
			s.moveQueueCursor(item.ID)
			return false, errors.New(errText)
		}
		return false, nil
	}
	s.pendingMu.Unlock()

	// Downloading (arm it), failed (retry), or not started (start now,
	// superseding any other prefetch): the switch lands automatically
	// when the file is ready and progress shows on the card meanwhile.
	s.pendingMu.Lock()
	s.pendingSuppress = ""
	s.pendingMu.Unlock()
	if err := s.startPending(target, item.ID, true); err != nil {
		return false, err
	}
	return true, nil
}

// moveQueueCursor points the queue cursor at an item after a synchronous
// switch landed.
func (s *Session) moveQueueCursor(itemID string) {
	s.queueMu.Lock()
	defer s.queueMu.Unlock()
	for i, it := range s.queue {
		if it.ID == itemID {
			s.queueIdx = i
			s.applyItemQualityLocked(it)
			s.applyItemCaptionLocked(it)
			return
		}
	}
}

// SetBackgroundDownloadForTesting installs the background-download test
// seam: run stands in for the media-manager fetch (it must honour ctx
// cancellation, may report progress, and returns the downloaded file
// path and size), and freeBytes stands in for the disk lookup (nil
// keeps the real lookup / unknown-free behaviour).
func (s *Session) SetBackgroundDownloadForTesting(run func(ctx context.Context, target MediaTarget, dlID string, maxBytes int64, progress func(mediateam.Progress)) (string, int64, error), freeBytes func() (int64, bool)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if run == nil {
		s.bgDownloadRun = nil
	} else {
		s.bgDownloadRun = func(ctx context.Context, target MediaTarget, dlID string, maxBytes int64, progress func(mediateam.Progress)) (*downloadResult, error) {
			path, n, err := run(ctx, target, dlID, maxBytes, progress)
			if err != nil {
				return nil, err
			}
			return &downloadResult{ID: dlID, LocalURL: "http://127.0.0.1/media/" + dlID, Path: path, Bytes: n, Via: "test"}, nil
		}
	}
	s.bgFreeBytes = freeBytes
}
