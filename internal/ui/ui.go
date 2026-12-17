// Package ui wires together the tray presence, the player, metadata, MPRIS
// and notifications. The user-facing skin is platform-split, and on every
// platform the tray menu IS the UI: macOS and Windows build it on
// fyne/systray (ui_menu.go); Linux builds the same tree on the hand-rolled
// StatusNotifierItem's dbusmenu (ui_sni_linux.go). This file is the shared
// core: state, chokepoints, handlers and telemetry.
package ui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/color"
	"log"
	"math"
	"os"
	"sync"
	"time"

	"github.com/PLNech/fipindicateur/internal/cast"
	"github.com/PLNech/fipindicateur/internal/config"
	"github.com/PLNech/fipindicateur/internal/events"
	"github.com/PLNech/fipindicateur/internal/histlog"
	"github.com/PLNech/fipindicateur/internal/icon"
	"github.com/PLNech/fipindicateur/internal/metadata"
	"github.com/PLNech/fipindicateur/internal/mpris"
	"github.com/PLNech/fipindicateur/internal/notify"
	"github.com/PLNech/fipindicateur/internal/nowplay"
	"github.com/PLNech/fipindicateur/internal/open"
	"github.com/PLNech/fipindicateur/internal/player"
	"github.com/PLNech/fipindicateur/internal/popover"
	"github.com/PLNech/fipindicateur/internal/prefs"
	"github.com/PLNech/fipindicateur/internal/stations"
	"github.com/PLNech/fipindicateur/internal/stats"
	"github.com/PLNech/fipindicateur/internal/update"
	"github.com/PLNech/fipindicateur/internal/version"
	"github.com/PLNech/fipindicateur/internal/wiki"
)

const (
	repoURL      = "https://github.com/PLNech/fipindicateur"
	fipURL       = "https://www.radiofrance.fr/fip"
	historySlots = 10
	// calendarSlots bounds how many upcoming programmes the tray lists. A single
	// poll returns two to three days ahead, far more than a menu should show.
	calendarSlots = 12
	// castSlots bounds the "Diffuser sur…" device list. Pre-allocated because
	// systray cannot remove items; a home network rarely exceeds a handful of
	// Chromecast endpoints.
	castSlots = 8
	// castScanWindow is how long one mDNS discovery listens for answers.
	castScanWindow = 3 * time.Second
)

// App holds the running application state.
type App struct {
	cfg     config.Config
	player  *player.Fader
	meta    *metadata.Manager
	mpris   *mpris.Instance
	notif   *notify.Notifier
	current stations.Station

	// actions is the surface-neutral registry behind App.fire (actions.go):
	// written once by registerActions before the UI is built, read-only after.
	actions map[string]func(arg string)

	mu       sync.Mutex
	now      metadata.NowPlaying
	history  []metadata.NowPlaying
	upcoming []metadata.Show // upcoming programmes, for the calendar submenu
	zapPeek  zapPeek         // the track the last zap banner named

	// lastShowConcept is the conceptUuid of the programme we last notified for,
	// so a show is announced once at its start and not re-announced for every
	// track it plays. Guarded by a.mu.
	lastShowConcept string
	// metaWaitUntil: until then, the tuned station's metadata is known to be
	// on its way (it has a livemeta id and nothing has landed yet), so the
	// popover draws a skeleton instead of a placeholder that flashes away.
	// Bounded, so a dead API falls back to the station name. Guarded by mu.
	metaWaitUntil time.Time
	metaWaitTimer *time.Timer // fires metaWaitLapsed; guarded by mu

	watchCancel context.CancelFunc

	histPath  string // resolved once; empty if unresolvable
	prefsPath string // resolved once; empty if unresolvable

	// taste is the last verdict given and the track it was given to (guarded
	// by mu): a surface that shows the verdict as a state (the popover's
	// latched glyph) asks tasteFor, and the latch falls off by itself when
	// the track changes. Display only: prefs.jsonl stays the record.
	taste struct{ artist, title, verdict string }
	anim  animator
	wiki  *wiki.Resolver
	rec   *events.Recorder

	// iconMu guards lastIcon, the last bytes handed to systray.SetIcon. The
	// static-icon path (setPlayingUI) and the animator goroutine both set the
	// tray icon; the chokepoint serializes them and skips redundant identical
	// pushes so the SNI is not churned needlessly.
	iconMu   sync.Mutex
	lastIcon []byte

	// cfgMu guards the mutable config fields against the goroutines that do
	// not own them: mpv's event goroutine echoes volume/mute into the config,
	// the animator reads AnimatedIcon every frame, metadata polls read the
	// notification gates, all while tray click goroutines toggle the same
	// fields. Writers hold the write lock around the field swap; readers
	// snapshot under the read lock (or read through helpers). Save snapshots
	// under the read lock too, so a concurrent toggle never tears a marshal.
	cfgMu sync.RWMutex

	// nowThrottle coalesces "now playing" label pushes to the tray so a burst
	// of metadata updates cannot hammer the appindicator extension.
	nowThrottle *throttle

	// volRec coalesces KindVolume records: a slider drag (pavucontrol
	// or the zenity dialog) is a stream of applied values, and the log wants the
	// gesture (first level, then the settled one), not every intermediate
	// step. Built lazily by recordVolume; flushed on exit.
	volRecOnce sync.Once
	volRec     *volCoalescer

	histClearArmed  bool // two-click confirm state for "Effacer l.historique…"
	prefsClearArmed bool // two-click confirm state for "Effacer mes goûts"

	// volSettleUntil bounds the grace window after a playback restart during
	// which observed ao-volume/ao-mute reports are distrusted (see
	// volumeSettleGrace). Guarded by volSettleMu: the reports arrive on the mpv
	// event goroutine, the mark from the restart, the settled re-read from a
	// timer of its own.
	volSettleMu    sync.Mutex
	volSettleUntil time.Time

	// casting ("Diffuser sur…"): the live Chromecast session (nil = playing
	// locally) and the devices from the last mDNS scan. All guarded by a.mu.
	// castName is the active target's friendly name, used only for menu
	// checkmarks: device identity never reaches the events log.
	// castDialing is the name of the device a startCast goroutine is currently
	// dialing ("" = none): the in-flight guard, one dial at a time, and what
	// the UI paints as « Connexion… ». castDialGen is bumped whenever a dial
	// in flight is cancelled (the user picked local playback while an AV
	// receiver was still taking its ten-odd seconds to answer), so the dialing
	// goroutine can tell its result is no longer wanted.
	castSess     *cast.Session
	castName     string
	castDialing  string
	castDialGen  int
	castDevices  []cast.Device
	castScanning bool // one discovery at a time

	// audioDevs is mpv's output-device enumeration, cached once at startup;
	// the menu's "Sortie audio" submenu renders from it.
	audioDevs []player.AudioDevice

	// menu items (menuItem is *systray.MenuItem off Linux; on Linux the
	// nil-safe wrapper over the sni dbusmenu entry).
	mNow           *menuItem
	mShow          *menuItem // current programme (émission) on air; hidden when none
	mVoirWiki      *menuItem
	mVoirLink      *menuItem
	mLike          *menuItem
	mDislike       *menuItem
	mPlay          *menuItem
	stationMI      map[string]*menuItem
	histMI         []*menuItem
	mCalendar      *menuItem   // calendar submenu container; hidden when disabled
	calMI          []*menuItem // pre-allocated calendar slots
	mHiFi          *menuItem
	mNotif         *menuItem
	mShowNotif     *menuItem
	mShowCalendar  *menuItem
	mAuto          *menuItem
	mPlayOnStart   *menuItem
	mHistToggle    *menuItem // the single local-history switch (Réglages)
	mAnim          *menuItem
	audioMI        map[string]*menuItem // audio-output items, keyed by device name ("auto" = automatic)
	mHistClear     *menuItem
	mPrefsClear    *menuItem
	mUpdateStartup *menuItem
	mCastLocal     *menuItem   // "Cet ordinateur", checked when not casting
	mCastNone      *menuItem   // disabled placeholder when no device was found
	mCastScan      *menuItem   // "Rechercher les appareils"
	castMI         []*menuItem // pre-allocated device slots
	mVolume        *menuItem
	mMute          *menuItem
	volMI          map[int]*menuItem
	mCrossfade     *menuItem
	crossfadeMI    map[int]*menuItem // preset checkboxes; nil in zenity-slider mode
	mAmp           *menuItem
	ampMI          map[int]*menuItem // preset checkboxes, one per amplification level

	// dialogOpen guards against launching two zenity dialogs at once (the volume
	// slider and the crossfade slider share it). A click while one is open is
	// ignored. Guarded by a.mu.
	dialogOpen bool
}

// nowLabelMinInterval is the floor between two "now playing" label pushes to
// the tray. livemeta polls are naturally minutes apart, but an ICY burst (or a
// rapid station zap) can arrive faster; coalescing to ~1.5s keeps the SNI calm
// without a human noticing a label lag.
const nowLabelMinInterval = 1500 * time.Millisecond

// New returns an App with loaded config.
func New() *App {
	cfg := config.Load()
	return &App{
		cfg:       cfg,
		meta:      metadata.NewManager(),
		wiki:      wiki.NewResolver(),
		rec:       events.NewRecorder(cfg.History),
		stationMI: map[string]*menuItem{},
	}
}

// OnReady builds everything and starts playing the last station. Called by
// Run at the head of the platform main loop (systray's onReady callback off
// Linux; directly on Linux).
func (a *App) OnReady() {
	readyT0 := time.Now()
	a.current = stations.ByKey(a.cfg.Station)
	// Know what is on air everywhere, so a zap can name its destination's track.
	a.meta.StartPeek(context.Background(), stations.All)

	// Set a valid icon as the very first thing, before building the menu: the
	// StatusNotifierItem is registered by the systray runtime the instant it is
	// ready, and GNOME reads the icon pixmap immediately. Handing it real bytes
	// up front minimises the window where the SNI has a null/empty pixmap (the
	// cogl "data != NULL" assertion). setIcon guarantees the bytes are non-empty.
	a.applyIcon()

	// The tray "now playing" label goes through a dedupe+debounce throttle so a
	// metadata burst cannot churn the SNI. SetTitle and SetTooltip carry the
	// same string, so one throttle drives both.
	a.nowThrottle = newThrottle(nowLabelMinInterval, func(label string) {
		a.mNow.SetTitle(label)
		a.mNow.SetTooltip(label)
		// On Linux the label lives on the SNI itself (title + tooltip); the
		// menu-item calls above are nil-safe no-ops there, and this one is a
		// no-op elsewhere.
		a.setTrayNowLabel(label)
	})

	a.player = &player.Fader{
		// A live station zap crossfades over this duration (0 = hard cut).
		Crossfade: time.Duration(a.cfg.CrossfadeSecs) * time.Second,
		// The loudness preamp level baked into every handle's af chain.
		Amp:          a.cfg.Amp,
		TitleChanged: a.meta.PushTitle,
		// ao-volume/ao-mute observers: external pavucontrol/GNOME changes
		// flow back into the menu and MPRIS.
		VolumeChanged: a.onExternalVolume,
		MuteChanged:   a.onExternalMute,
		// On restart we READ the stream state and sync the UI. PulseAudio
		// owns volume persistence; we never restore a stored level onto it.
		PlaybackRestarted: a.onPlaybackRestart,
		// A stream that dies under us (icecast drop, dead relay) resyncs the
		// UI to paused instead of leaving a frozen glyph and a lying menu.
		// No auto-reconnect: silence is announced, the user decides (a play
		// click rejoins the live edge; a zap moves on).
		StreamEnded: a.onStreamEnded,
	}
	if err := a.player.Initialize(); err != nil {
		log.Fatalf("ui: player init: %v", err)
	}
	// Restore the persisted audio sink. SetAudioDevice maps ""->"auto", so an
	// unconditional call is harmless when no device was ever chosen.
	a.player.SetAudioDevice(a.cfg.AudioDevice)
	// Enumerate the output devices once for the menu submenu. mpv's list is
	// stable for a session; a failed enumeration leaves the slice empty and
	// the menu falls back to a single Automatique.
	if devs, ok := a.player.AudioDeviceList(); ok {
		a.audioDevs = devs
	}

	if ins, err := mpris.Connect(a); err != nil {
		if errors.Is(err, mpris.ErrAlreadyRunning) {
			// Single-instance guard: an activities/menu launch while the app
			// runs must not spawn a second tray icon.
			log.Printf("another instance is already running, exiting")
			a.player.Close()
			os.Exit(0)
		}
		log.Printf("ui: mpris unavailable: %v", err)
	} else {
		a.mpris = ins
	}

	a.notif = notify.New(notify.Actions{
		// The track banner carries J'aime / Pas pour moi buttons (macOS);
		// pressing one is a click like the menu item, so it lands on the
		// same recordTaste path and the click IS the consent.
		Like:    func() { a.recordTaste(prefs.Like) },
		Dislike: func() { a.recordTaste(prefs.Dislike) },
		Open:    func(link string) { open.URL(link) },
		// Denied banners are dropped silently by the system, the one silence
		// the user cannot debug from the menu. Once per run, take them to the
		// only switch that exists (System Settings, Notifications pane). The
		// once matters: denied posts happen on every track change, and opening
		// a settings pane each time would be its own notification flood.
		Denied: sync.OnceFunc(func() {
			log.Printf("notify: notifications denied by the system, opening the settings pane")
			open.URL("x-apple.systempreferences:com.apple.Notifications-Settings.extension")
		}),
	})
	// macOS media keys, Control Center and headphone clicks route through
	// Now Playing, not MPRIS (a no-op there). Same handlers as MPRIS, so a
	// key press is measurable the same way as a menu click. No-op off darwin.
	// Registered before the first station start so the opening playback state
	// (set inside startStation) is published, not dropped.
	nowplay.Start(nowplay.Handler{
		Play:   a.Play,
		Pause:  a.Pause,
		Toggle: a.Toggle,
		// Next/previous on the hardware pair zap the webradio list: a live
		// stream has no track queue. Same setStation path as the Radios
		// submenu, so the transition is recorded like any menu zap.
		Next: func() { a.zapStation(+1) },
		Prev: func() { a.zapStation(-1) },
	})
	a.anim.app = a

	a.registerActions()
	a.buildUI()
	if a.mpris != nil {
		a.mpris.SetVolume(float64(a.cfgSnapshot().Volume) / 100)
	}
	// (icon already set at the top of OnReady, before the menu, to shrink the
	// null-pixmap window at SNI registration.)
	a.rec.Record(events.Event{Kind: events.KindAppStart, Station: a.currentStation().Key})
	// The one-shot default-on notice, after the menu exists: a click opens the
	// report, so it must be reachable by the time the banner shows.
	a.onboardHistory()
	// Autostart is not autoplay: launch tunes the antenna (station selected,
	// icon, metadata polling) but only starts the stream when the user opted in
	// with PlayOnStart. When off, startStation(_, false) leaves playback paused
	// and the tray still indicates what is on air (metadata is API-driven, not
	// stream-driven), so a first press of play resumes promptly.
	a.startStation(a.currentStation(), a.cfgSnapshot().PlayOnStart)

	// One background device scan at startup so "Diffuser sur…" is populated
	// by the time it is first opened. Runs entirely off the tray goroutine:
	// OnReady never waits on the network.
	go a.scanCast()

	// Control socket: lets `fip status`/`play`/`pause`/`station …` drive the
	// running app (and survive the tray dying). Best-effort; the app runs on if
	// it cannot bind. Unix-only (Windows is a no-op).
	a.startControlServer()

	// Opt-in: one quiet update check at launch. Off by default.
	if a.cfg.UpdateStartup {
		go a.runUpdateCheck(true)
	}

	timingf("app: OnReady terminé en %v (tray prêt, station lancée)", time.Since(readyT0))
}

// OnExit tears everything down.
func (a *App) OnExit() {
	// A live cast ends with the app: record the end of the behaviour (before
	// the recorder flushes) and tell the receiver goodbye, but never let a
	// wedged device hold the exit hostage.
	a.mu.Lock()
	sess := a.castSess
	a.castSess = nil
	a.mu.Unlock()
	if sess != nil {
		a.rec.Record(events.Event{Kind: events.KindCastStop, Station: a.currentStation().Key})
		done := make(chan struct{})
		go func() { sess.Stop(); close(done) }()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			sess.Close() // give up on the goodbye, just drop the connection
		}
	}
	a.flushVolumeRecord() // a drag's settled level must not die with the app
	a.rec.Record(events.Event{Kind: events.KindAppStop, Station: a.currentStation().Key})
	a.rec.Close() // flushes the queued app_stop before we return
	a.stopControlServer()
	a.anim.stop()
	if a.watchCancel != nil {
		a.watchCancel()
	}
	if a.player != nil {
		a.player.Close()
	}
	if a.mpris != nil {
		a.mpris.Close()
	}
	nowplay.Stop()
	if a.notif != nil {
		a.notif.Close()
	}
	a.teardownUI()
}

// startStation switches to a station: stop, load new URL, restart metadata.
// A change of station (from != to) is recorded as the Markov transition edge;
// the initial start (from == to) is not a transition.
func (a *App) startStation(s stations.Station, play bool) {
	defer a.syncPopover() // the popover mirrors this state (no-op without it)
	if a.watchCancel != nil {
		a.watchCancel()
	}
	// A zap is local intent: tune HERE now, and a dial in flight must not land
	// ten seconds later playing the click-time station over the speakers
	// (startCast captured its station at dial time). No-op when already
	// casting: the cast-LOAD branch below re-tunes the device deliberately.
	a.cancelPendingDial()
	prev := a.currentStation()
	if prev.Key != s.Key {
		a.rec.Record(events.Event{Kind: events.KindStationChange, From: prev.Key, To: s.Key})
	}
	a.mu.Lock()
	a.current = s
	a.mu.Unlock()
	if prev.Key != s.Key {
		a.clearNowPlaying(s)
	}
	a.awaitMeta(s)

	url := s.StreamURL(a.quality())
	if sess := a.castSession(); sess != nil {
		// While casting, a zap re-LOADs the stream on the device instead of
		// starting it here: the local player stays paused so the audio never
		// doubles. The LOAD runs off the tray goroutine (a wedged device must
		// not block the menu); a failure surfaces through onCastError.
		play = false
		ctype := a.castContentType()
		go func() {
			if err := sess.Load(url, ctype, castTitle(s)); err != nil {
				a.onCastError(err)
			}
		}()
	}
	if play {
		a.player.Play(url)
	} else {
		a.player.Stop()
	}
	a.setPlayingUI(play)

	ctx, cancel := context.WithCancel(context.Background())
	a.watchCancel = cancel
	updates := a.meta.Watch(ctx, s)
	go func() {
		for np := range updates {
			a.onNowPlaying(s, np)
		}
	}()
}

// clearNowPlaying forgets the outgoing station's track on a zap. Without it
// the label, cover, popover and media center kept the old station's song
// until the new watcher's first poll landed: a poll that may back off for
// minutes on error, and that never comes at all on the stations without a
// livemeta id (their ICY fallback receives no titles, see metadata/icy.go).
// The station name stands in until real metadata arrives; clearing a.now
// also makes that first update register as a change, so it flows through
// the label, history and notification like any new track.
func (a *App) clearNowPlaying(s stations.Station) {
	a.mu.Lock()
	hadShow := a.now.Show != nil || len(a.upcoming) > 0
	a.now = metadata.NowPlaying{}
	a.upcoming = nil
	a.mu.Unlock()

	label := s.Display
	if s.HasLivemeta() {
		label += " · …" // the track is on its way: the text says so
	}
	a.showStandIn(label, s.Display)
	// No track to judge until one lands (onNowPlaying enables them again): a
	// click now would record a like event for a verdict that saves nothing.
	a.mLike.Disable()
	a.mDislike.Disable()
	if a.mpris != nil {
		a.mpris.UpdateMetadata(metadata.NowPlaying{Title: s.Display})
	}
	if hadShow {
		a.refreshShowMenu()
		a.refreshCalendarMenu()
	}
}

// showStandIn puts a stand-in where the track goes when none is known (a
// zap, or an émission without titles): label in the tray, title in the media
// center, no cover and no track link.
func (a *App) showStandIn(label, title string) {
	a.nowThrottle.update(label)
	a.setNowArt(metadata.NowPlaying{}) // no cover: clears the icon
	a.mVoirLink.Disable()
	a.publishNowPlaying(metadata.NowPlaying{Title: title})
}

// metaWaitMax bounds the skeleton: past it, the API is presumed late or
// down and the card shows the station name instead.
const metaWaitMax = 20 * time.Second

// awaitMeta opens the skeleton window when s will deliver metadata and
// nothing is known yet, at startup as after a zap. Any window left by the
// previous station closes first, so a station that never sends metadata
// (no livemeta) never inherits a skeleton that cannot resolve. The window
// closes when metadata lands (endMetaWaitLocked) or at its deadline.
func (a *App) awaitMeta(s stations.Station) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.endMetaWaitLocked()
	if !s.HasLivemeta() || !a.now.Empty() || a.now.Show != nil {
		return
	}
	deadline := time.Now().Add(metaWaitMax)
	a.metaWaitUntil = deadline
	a.metaWaitTimer = time.AfterFunc(metaWaitMax, func() { a.metaWaitLapsed(s.Display, deadline) })
}

// endMetaWaitLocked closes the skeleton window (caller holds a.mu).
func (a *App) endMetaWaitLocked() {
	if a.metaWaitTimer != nil {
		a.metaWaitTimer.Stop()
		a.metaWaitTimer = nil
	}
	a.metaWaitUntil = time.Time{}
}

// metaWaitLapsed ends the wait that set deadline when no metadata answered
// it: the tray label drops its "…" for the bare station name, as the card
// drops its skeleton. A later wait or a landing replaced the deadline, so a
// mismatch means this timer no longer owns the window.
func (a *App) metaWaitLapsed(display string, deadline time.Time) {
	a.mu.Lock()
	lapsed := a.metaWaitUntil.Equal(deadline)
	if lapsed {
		a.metaWaitTimer = nil
		a.metaWaitUntil = time.Time{}
	}
	a.mu.Unlock()
	if lapsed {
		a.nowThrottle.update(display)
		a.syncPopover()
	}
}

// tintDuration is how long a colour identity takes to change, in the tray: the configured audio fondu, floored by minTintDur so a
// hard cut (fondu 0) still eases the eye over a blink. One knob moves the
// sound and the sight together.
func (a *App) tintDuration() time.Duration {
	d := time.Duration(a.cfgSnapshot().CrossfadeSecs) * time.Second
	if d < minTintDur {
		return minTintDur
	}
	return d
}

func (a *App) quality() stations.Quality {
	if a.cfgSnapshot().HiFi {
		return stations.Hifi
	}
	return stations.Midfi
}

// showConcept is the stable identity of a show, or "" for no show.
func showConcept(s *metadata.Show) string {
	if s == nil {
		return ""
	}
	return s.ConceptUUID
}

// onNowPlaying handles a metadata update from station s's watcher. The
// station rides along because the watcher's channel can outlive the zap that
// cancelled it: one update already in flight (the channel buffers one) would
// otherwise land after the new watcher started and briefly claim the label,
// the history and a notification for a station we already left.
func (a *App) onNowPlaying(s stations.Station, np metadata.NowPlaying) {
	defer a.syncPopover() // the popover mirrors this state (no-op without it)
	// A trackless update can still carry the programme on air: some émissions
	// (continuous mixes like "Fip Tape") expose no per-song grain in livemeta,
	// and the Radio France streams send no inline ICY titles either, so during
	// such shows the programme IS the whole signal. Only an update with neither
	// a track nor a show carries nothing.
	hasTrack := !np.Empty()
	if !hasTrack && np.Show == nil {
		return
	}
	a.mu.Lock()
	if s.Key != a.current.Key {
		// Stale: a zap cancelled this watcher mid-flight. The new station's
		// watcher owns the label now.
		a.mu.Unlock()
		return
	}
	a.endMetaWaitLocked() // something landed: the skeleton's wait is over
	changed := hasTrack && (np.Artist != a.now.Artist || np.Title != a.now.Title)
	// trackCleared: a show-only update replaced a known track (the programme
	// took over the antenna), so the stale track must leave the label.
	trackCleared := !hasTrack && !a.now.Empty()
	newConcept := showConcept(np.Show)
	showChanged := newConcept != showConcept(a.now.Show)
	// pendingShow: the on-air concept differs from the last one witnessed
	// while listening (lastShowConcept). Unlike showChanged, a single missed
	// tick (a boundary crossed while paused, or racing playback at startup)
	// stays pending and is caught on a later poll, so the show_change event,
	// the notification and the show-start marker are never silently lost.
	pendingShow := newConcept != a.lastShowConcept
	a.now = np
	a.upcoming = np.UpcomingShows
	a.mu.Unlock()

	// Nothing tray-visible changes when neither the track nor the show moved:
	// the watcher re-polls the SAME state many times over its (minutes-long)
	// life, so pushing the label, the "Voir…" state and the MPRIS metadata on
	// every poll churned the SNI for no reason. Gate every push on a change.
	if !changed && !showChanged && !trackCleared && !pendingShow {
		return
	}

	if changed {
		label := np.Title
		if np.Artist != "" {
			label = np.Artist + " · " + np.Title
		}
		log.Printf("now playing [%s]: %s", s.Key, label)

		// Dedupe + debounce the label push (SetTitle + SetTooltip) so a burst
		// cannot hammer the appindicator extension.
		a.nowThrottle.update(label)

		// The track's cover as the now-playing item's icon (artwork on the menu). Platform-split: a no-op where menu
		// items carry no icons; on Linux it fetches off this goroutine, so a
		// slow CDN never blocks a metadata update.
		a.setNowArt(np)

		if np.Link != "" {
			a.mVoirLink.Enable()
		} else {
			a.mVoirLink.Disable()
		}

		// A track is now known: allow an explicit taste verdict on it. Once
		// enabled they stay enabled, so you can always like/dislike what is on air.
		a.mLike.Enable()
		a.mDislike.Enable()

		if a.mpris != nil {
			a.mpris.UpdateMetadata(np)
		}
	} else if !hasTrack && np.Show != nil && (showChanged || trackCleared) {
		// No track is known during this programme: the show title becomes the
		// tray label, better than a stale track from before it started. Same
		// throttle as the track label, so the anti-churn contract holds.
		log.Printf("on air [%s]: %s (émission sans titrage)", s.Key, np.Show.Title)
		a.showStandIn(np.Show.Title, np.Show.Title)
	}

	if showChanged {
		a.refreshShowMenu()
		a.refreshCalendarMenu()
	}
	// Now Playing (macOS media keys, Control Center) wants the current track
	// even when it did not change: the first poll at startup has nothing to
	// differ from, and a key pressed before the next song must still find us.
	// The center replaces its dictionary, so a repeat publish is cheap.
	if hasTrack {
		a.publishNowPlaying(np)
	}

	// A notification, a history-log line and the menu's Historique ring all
	// mean "you heard this". The watcher keeps polling FIP while paused or
	// stopped, so gate all three on actual playback: when nothing is audible
	// you are not listening, so we stay silent and record nothing. The menu
	// still updates above, so resuming shows what is on air. Audibility
	// follows the EAR, not the local process: a cast session with its media
	// playing is listening too, even though the local player is stopped. The
	// ring used to fill before this gate: a paused evening lined the submenu
	// with unheard tracks, contradicting the file log's own contract.
	if !a.audible() {
		return
	}
	if changed {
		a.mu.Lock()
		a.pushHistoryLocked(np)
		a.mu.Unlock()
		a.refreshHistoryMenu()
	}

	// The programme boundary is witnessed against lastShowConcept, the last
	// concept seen while actually listening: a boundary that landed while
	// paused, or that raced playback at startup, is caught here on a later
	// poll instead of being lost with its single transition tick.
	a.mu.Lock()
	fresh := newConcept != a.lastShowConcept
	prevWitnessed := a.lastShowConcept
	a.lastShowConcept = newConcept
	a.mu.Unlock()

	// A programme starting takes precedence over the track banner for this tick:
	// both share the one replace-in-place notification, so firing the track one
	// too would instantly clobber the show announcement.
	// Snapshot the notification gates: this runs on the metadata goroutine,
	// while the Réglages toggles flip the same fields on click goroutines.
	cfg := a.cfgSnapshot()
	notifiedShow := false
	if fresh && newConcept != "" && np.Show != nil && cfg.ShowNotifications {
		a.notifyShow(*np.Show)
		notifiedShow = true
	}
	if changed && cfg.Notifications && !notifiedShow {
		a.notify(np)
	}
	if changed && cfg.History {
		a.appendHistFile(s, np)
	}
	// A trackless programme starting writes one show-start marker line to the
	// histlog: a bare show/show_concept tag with no artist and no title. It
	// carries the show's display name into the report (identity lives in the
	// histlog, never in the events log); the listening time itself is derived
	// from the show_change boundaries, so the marker is identity, not duration.
	if fresh && !hasTrack && np.Show != nil && cfg.History {
		a.appendHistFile(s, np)
	}
	// The programme boundary, recorded like the station-change Markov edge but
	// keyed on the stable conceptUuid. Ambient (FIP drives it, not the user), so
	// it is recorded here at its source while listening; internal/stats crosses
	// these boundaries with the playback segments to accumulate time per show,
	// which is the only measure during émissions without a tracklist.
	if fresh {
		a.rec.Record(events.Event{Kind: events.KindShowChange, Station: s.Key, From: prevWitnessed, To: newConcept})
	}
}

// notifyShow announces a programme starting on the antenna. Best-effort, like
// the track notification, and reusing the same replace-in-place channel.
func (a *App) notifyShow(s metadata.Show) {
	if a.popoverShown() {
		return
	}
	summary := s.Title
	if summary == "" {
		summary = "Nouvelle émission"
	}
	body := "En ce moment sur l'antenne"
	if s.Description != "" {
		body = s.Description
	}
	if a.carton(popover.Carton{Kind: "show", Title: summary, Subtitle: body}) {
		return
	}
	a.notif.Notify(summary, body, "", a.cfgSnapshot().NotifTimeoutMs)
}

// refreshShowMenu updates the "émission en cours" item from the current show.
func (a *App) refreshShowMenu() {
	a.mu.Lock()
	show := a.now.Show
	a.mu.Unlock()
	if show == nil || show.Title == "" {
		a.mShow.Hide()
		return
	}
	a.mShow.SetTitle("Émission : " + show.Title)
	a.mShow.Show()
}

// refreshCalendarMenu fills the calendar slots from the upcoming programmes and
// manages the container's visibility. A no-op when the calendar is disabled.
// The whole submenu hides when nothing is scheduled (e.g. on the webradios), so
// there is never an empty "Calendrier" entry.
func (a *App) refreshCalendarMenu() {
	if !a.cfgSnapshot().ShowCalendar {
		return
	}
	a.mu.Lock()
	up := make([]metadata.Show, len(a.upcoming))
	copy(up, a.upcoming)
	a.mu.Unlock()

	if len(up) == 0 {
		a.mCalendar.Hide()
		return
	}
	a.mCalendar.Show()
	for i, it := range a.calMI {
		if i < len(up) {
			s := up[i]
			label := s.Title
			if !s.Start.IsZero() {
				label = s.Start.Local().Format("15:04") + " · " + s.Title
			}
			it.SetTitle(label)
			it.Show()
		} else {
			it.Hide()
		}
	}
}

// appendHistFile writes the track to the local jsonl log. Best-effort: any
// error is logged once and never affects playback. The station rides in from
// the metadata update: a stale update from the previous zap is dropped before
// this runs, and a.current could already name the new station.
func (a *App) appendHistFile(s stations.Station, np metadata.NowPlaying) {
	if a.histPath == "" {
		p, err := histlog.DefaultPath()
		if err != nil {
			log.Printf("ui: history file path: %v", err)
			return
		}
		a.histPath = p
	}
	entry := histlog.Entry{
		Station: s.Key,
		Artist:  np.Artist,
		Title:   np.Title,
		Album:   np.Album,
		Year:    np.Year,
		Label:   np.Label,
		Link:    np.Link,
		Cover:   np.CoverURL,
	}
	if np.Show != nil {
		entry.Show = np.Show.Title
		entry.ShowConcept = np.Show.ConceptUUID
	}
	err := histlog.Append(a.histPath, entry)
	if err != nil {
		log.Printf("ui: history file append: %v", err)
	}
}

// recordTaste appends an explicit like/dislike verdict for the current track to
// prefs.jsonl. It snapshots the now-playing metadata and current station, then
// writes best-effort (a failed taste write never affects playback). A no-op
// when no track is known (the menu items are disabled until one is, but we
// guard anyway). A subtle notification confirms the verdict when notifications
// are on. The behaviour event (KindLike/KindDislike, station only) is already
// recorded by a.on; this adds the track identity the verdict is about.
func (a *App) recordTaste(verdict string) {
	a.mu.Lock()
	np := a.now
	a.mu.Unlock()
	if np.Empty() {
		return
	}
	if a.prefsPath == "" {
		p, err := prefs.DefaultPath()
		if err != nil {
			log.Printf("ui: prefs path: %v", err)
			return
		}
		a.prefsPath = p
	}
	err := prefs.Append(a.prefsPath, prefs.Entry{
		Verdict: verdict,
		Station: a.currentStation().Key,
		Artist:  np.Artist,
		Title:   np.Title,
		Album:   np.Album,
		Year:    np.Year,
		Label:   np.Label,
		Link:    np.Link,
	})
	if err != nil {
		log.Printf("ui: prefs append: %v", err)
		return
	}
	a.mu.Lock()
	a.taste.artist, a.taste.title, a.taste.verdict = np.Artist, np.Title, verdict
	a.mu.Unlock()
	a.syncPopover()
	// With the card up, the wave that lights is the acknowledgement.
	if a.cfgSnapshot().Notifications && a.notif != nil && !a.popoverShown() {
		summary := "C'est noté"
		if verdict == prefs.Dislike {
			summary = "Noté : pas pour vous"
		}
		body := np.Title
		if np.Artist != "" {
			body = np.Artist + " · " + np.Title
		}
		// Same cover as the track banner: by the time you verdict a track it
		// is already fetched and cached by URL, so this is a disk stat away.
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		iconPath := a.notif.FetchCover(ctx, np.CoverURL)
		kind := "verdict-up"
		if verdict == prefs.Dislike {
			kind = "verdict-down"
		}
		if a.carton(popover.Carton{Kind: kind, Title: summary, Subtitle: np.Title, Detail: np.Artist, Cover: iconPath}) {
			return
		}
		a.notif.Notify(summary, body, iconPath, a.cfgSnapshot().NotifTimeoutMs)
	}
}

// tasteFor is the verdict latched on np: +1 liked, -1 disliked, 0 none (or a
// verdict given to another track).
func (a *App) tasteFor(np metadata.NowPlaying) int {
	a.mu.Lock()
	t := a.taste
	a.mu.Unlock()
	if np.Empty() || t.artist != np.Artist || t.title != np.Title {
		return 0
	}
	switch t.verdict {
	case prefs.Like:
		return 1
	case prefs.Dislike:
		return -1
	}
	return 0
}

// notify posts the track banner. macOS splits the fields across the banner's
// three lines (title, subtitle, body); Linux folds the artist ahead of the
// body. The station closes the line so a banner is never ambiguous after a
// zap, and the listen link rides along for click-to-open on macOS.
func (a *App) notify(np metadata.NowPlaying) {
	if a.popoverShown() {
		return // the card is up and already shows the track
	}
	if a.zapPeeked(np) {
		return // the zap banner just named it
	}
	timeout := a.cfgSnapshot().NotifTimeoutMs
	body := ""
	if np.Album != "" {
		body = np.Album
		if np.Year > 0 {
			body = fmt.Sprintf("%s (%d)", body, np.Year)
		}
	}
	if np.Label != "" {
		if body != "" {
			body += " · "
		}
		body += np.Label
	}
	if st := a.currentStation().Display; st != "" {
		if body != "" {
			body += " · "
		}
		body += st
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	iconPath := a.notif.FetchCover(ctx, np.CoverURL)
	if a.carton(popover.Carton{Kind: "track", Title: np.Title, Subtitle: np.Artist, Detail: trackDetail(np), Cover: iconPath}) {
		return
	}
	a.notif.NotifyTrack(np.Title, np.Artist, body, iconPath, np.Link, timeout)
}

// trackDetail is the carton's third line: album (year) · label.
func trackDetail(np metadata.NowPlaying) string {
	d := np.Album
	if np.Album != "" && np.Year > 0 {
		d = fmt.Sprintf("%s (%d)", d, np.Year)
	}
	if np.Label != "" {
		if d != "" {
			d += " · "
		}
		d += np.Label
	}
	return d
}

// pushHistoryLocked prepends np to the history ring (caller holds a.mu).
func (a *App) pushHistoryLocked(np metadata.NowPlaying) {
	a.history = append([]metadata.NowPlaying{np}, a.history...)
	if len(a.history) > historySlots {
		a.history = a.history[:historySlots]
	}
}

// refreshHistoryMenu updates the pre-allocated hidden slots.
func (a *App) refreshHistoryMenu() {
	a.mu.Lock()
	hist := make([]metadata.NowPlaying, len(a.history))
	copy(hist, a.history)
	a.mu.Unlock()

	for i, it := range a.histMI {
		if i < len(hist) {
			np := hist[i]
			label := np.Title
			if np.Artist != "" {
				label = np.Artist + " · " + np.Title
			}
			it.SetTitle(label)
			it.Show()
		} else {
			it.Hide()
		}
	}
}

// --- click handlers ---

// on wires a menu item's click to fn and, for a fixed-kind action, records the
// event automatically. This is the "measurable by design" chokepoint: every
// clickable item goes through here, so an action cannot be added without a
// telemetry decision. A kind of "" means the handler records its own event at
// source (state-dependent actions like play/pause, volume, station change).
//
// Invariant (enforced by TestSingleOnClickCallSite): the only onClick loop in
// this package lives below. Add clickable items via a.on, never onClick.
//
// The recording itself lives in recorded (actions.go), shared with App.fire:
// an action another surface can also trigger (the popover) is registered once
// in registerActions and its menu item delegates with a.firing(id).
func (a *App) on(mi *menuItem, kind events.Kind, fn func()) {
	go a.onClick(mi.ClickedCh, a.recorded(kind, fn))
}

// onClick loops over a menu item's click channel, running fn each time. The
// channel is the platform's click surface: systray's ClickedCh off Linux, the
// dbusmenu activation channel on Linux (one post per Event(id, "clicked")).
func (a *App) onClick(ch <-chan struct{}, fn func()) {
	for range ch {
		fn()
	}
}

func (a *App) togglePlay() {
	// While casting, the play button means "bring the music back here": stop
	// the cast and resume locally, never start a second stream on top of the
	// speaker's.
	if a.castSession() != nil {
		a.stopCasting(true)
		return
	}
	a.cancelPendingDial() // play here: a dial in flight must not answer later
	if a.player.IsPlaying() {
		a.player.Stop()
		a.setPlayingUI(false)
	} else {
		a.player.Play(a.currentStation().StreamURL(a.quality()))
		a.setPlayingUI(true)
	}
}

// audible reports whether the station is being heard right now: the local
// stream playing, or a cast session whose media is playing. The listening
// signal (notifications, history log, show boundaries) follows the ear, not
// the local process: while the sound comes out of a cast device the local
// player is stopped, and gating on it made a whole evening on the receiver
// invisible to the history and the statistics.
func (a *App) audible() bool {
	if sess := a.castSession(); sess != nil {
		return sess.MediaPlaying()
	}
	return a.player != nil && a.player.IsPlaying()
}

func (a *App) setPlayingUI(playing bool) {
	defer a.syncPopover() // the popover mirrors this state (no-op without it)
	// The single chokepoint for playback state: menu toggle, MPRIS, media keys
	// and station switches all pass through here, so recording play/pause here
	// captures every source. Redundant same-state events are deduplicated in
	// the stats derivation.
	//
	// EXCEPT while casting: the local player is then stopped by design while
	// the device plays, so the local state is not the listening state. The
	// cast session's own events (cast_start/stop, cast_pause/resume) are
	// recorded at their sources; recording play/pause here too would feed the
	// stats walk phantom pause/play edges around every zap on the device.
	// The UI half follows the same local truth on purpose: « ▶ Play » and a
	// paused glyph while the device plays, because the button's job there is
	// to bring the sound back to this machine. The listening side of the app
	// (notifications, history, stats) follows the ear through audible().
	if a.castSession() == nil {
		// Snapshot the station once: this runs on the mpv event goroutine too
		// (a stream dying resyncs here), and startStation retunes a.current
		// on click goroutines.
		cur := a.currentStation()
		if playing {
			a.rec.Record(events.Event{Kind: events.KindPlay, Station: cur.Key})
		} else {
			a.rec.Record(events.Event{Kind: events.KindPause, Station: cur.Key})
		}
	}
	if playing {
		a.mPlay.SetTitle("⏸ Pause")
	} else {
		a.mPlay.SetTitle("▶ Play")
	}
	if playing {
		// Only paint the static glyph when the animator will not run: when it
		// will, repainting here flashed the neutral mark on every zap before
		// the first tinted frame landed.
		if !a.anim.willRun() {
			a.applyIconState(false)
		}
		a.anim.start()
		// The glyph wears this station's legible brand color for every local
		// playback start, not only a zap: a resume (play button, media key,
		// « Cet ordinateur ») used to dance in neutral gray until the next
		// zap, because only startStation fed the tint. The fade eases from
		// the displayed tint, so re-aiming at the same color is invisible.
		// setPlayingUI is local-only while playing (a cast start calls it
		// with false), so the station snapshot is what is being heard here.
		a.anim.setTintTarget(icon.Legible(a.currentStation().Color, icon.PanelIsDark()), a.tintDuration())
	} else {
		a.anim.stop()
		a.applyIconState(true)
	}
	if a.mpris != nil {
		a.mpris.SetPlaybackStatus(playing)
	}
	nowplay.SetPlaying(playing)
}

// b2i maps a toggle's resulting state to the event Value field (1 on, 0 off).
func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// animatedIconEnabled reads the animated-icon setting for the animator's own
// goroutines. The config carries no lock of its own (see cfgMu): this is the
// one read that happens off the tray goroutines, every animation frame.
func (a *App) animatedIconEnabled() bool {
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	return a.cfg.AnimatedIcon
}

// cfgSnapshot returns a consistent copy of the config for readers that do not
// own it: mpv's event goroutine (volume/mute echoes, stream death), the
// metadata polls (notification gates), a cast dial, the animator. Copying a
// plain struct under the read lock beats locking at every field touch.
func (a *App) cfgSnapshot() config.Config {
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	return a.cfg
}

// currentStation snapshots the tuned station under a.mu. startStation
// retunes it from tray click goroutines; the mpv event goroutine, the media
// keys, the control socket and notification callbacks all read it.
func (a *App) currentStation() stations.Station {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.current
}

func (a *App) toggleAnim() {
	a.cfgMu.Lock()
	a.cfg.AnimatedIcon = !a.cfg.AnimatedIcon
	on, timeout := a.cfg.AnimatedIcon, a.cfg.NotifTimeoutMs
	a.cfgMu.Unlock()
	if on {
		a.mAnim.Check()
		if a.anim.unavailable() {
			// The animator auto-disabled itself earlier this run (astats
			// proved unavailable while audio flowed). Checking the box over a
			// dead animation is a lie; say so instead of pretending.
			log.Printf("ui: icône animée demandée mais indisponible cette session (astats)")
			if a.notif != nil {
				a.notif.Notify("Icône animée", "Indisponible cette session : le niveau audio n'est pas lisible. Elle reviendra au prochain lancement.", "", timeout)
			}
		} else if a.player.IsPlaying() {
			a.anim.start()
		}
	} else {
		a.mAnim.Uncheck()
		if !a.popoverShown() {
			a.anim.stop() // with the card up the loop keeps feeding its meter
		}
		a.applyIconState(!a.player.IsPlaying())
	}
	a.rec.Record(events.Event{Kind: events.KindAnim, Value: b2i(on)})
	a.save()
}

func (a *App) setStation(key string) {
	s := stations.ByKey(key)
	if s.Key == a.currentStation().Key && a.player.IsPlaying() {
		return
	}
	for k, it := range a.stationMI {
		if k == key {
			it.Check()
		} else {
			it.Uncheck()
		}
	}
	a.cfgMu.Lock()
	a.cfg.Station = key
	a.cfgMu.Unlock()
	a.save()
	// A zap confirms itself, whatever drove it (menu, hardware next/previous,
	// `fip station`): from the keys there is no menu checkmark in sight, and
	// the first track banner of the new station only lands after its metadata
	// poll, or never during an émission. The banner rides the same
	// replace-in-place channel, so the arriving track metadata replaces it.
	if a.cfgSnapshot().Notifications && a.notif != nil && !a.popoverShown() {
		go a.zapBanner(s)
	}
	a.startStation(s, true)
}

// zapBanner announces a zap. When the peeker already knows the track on air
// at the destination it names it at once, so the track banner that follows
// the first poll is not needed (zapPeeked mutes it); otherwise it falls back
// to "En écoute".
func (a *App) zapBanner(s stations.Station) {
	timeout := a.cfgSnapshot().NotifTimeoutMs
	np, ok := a.meta.Peeked(s.Key)
	if !ok {
		c := popover.Carton{Kind: "zap", Title: s.Display, Subtitle: "En écoute", Station: s.Display, Color: s.Color}
		if !a.carton(c) {
			a.notif.Notify(s.Display, "En écoute", "", timeout)
		}
		return
	}
	a.mu.Lock()
	a.zapPeek = zapPeek{key: s.Key, artist: np.Artist, title: np.Title, at: time.Now()}
	a.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cover := a.notif.FetchCover(ctx, np.CoverURL)
	c := popover.Carton{Kind: "zap", Title: np.Title, Subtitle: np.Artist, Detail: trackDetail(np), Cover: cover,
		Station: s.Display, Color: s.Color}
	if !a.carton(c) {
		body := np.Title
		if np.Artist != "" {
			body = np.Artist + " · " + np.Title
		}
		a.notif.Notify(s.Display, body, "", timeout)
	}
}

// zapPeek remembers the track a zap banner already named.
type zapPeek struct {
	key, artist, title string
	at                 time.Time
}

// zapPeeked reports whether np is the track the last zap banner already
// announced for the tuned station (within a minute), so it is not announced
// a second time when the watcher's first poll lands.
func (a *App) zapPeeked(np metadata.NowPlaying) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	z := a.zapPeek
	return z.key == a.current.Key && z.artist == np.Artist && z.title == np.Title && time.Since(z.at) < time.Minute
}

// zapStation switches to the next (dir 1) or previous (dir -1) webradio in
// the wheel order (stations.Wheel, the editorial genre circle), wrapping at
// the ends. It backs the hardware next/previous keys (nowplay on macOS): a
// live stream has no track queue, so the pair is repurposed as station zap.
// It rides setStation, the same path as the Radios submenu, so startStation
// records the transition the same way.
func (a *App) zapStation(dir int) {
	wheel := stations.Wheel()
	n := len(wheel)
	cur := a.currentStation()
	for i, s := range wheel {
		if s.Key == cur.Key {
			a.setStation(wheel[(i+dir+n)%n].Key)
			return
		}
	}
}

func (a *App) toggleHiFi() {
	a.cfgMu.Lock()
	a.cfg.HiFi = !a.cfg.HiFi
	on := a.cfg.HiFi
	a.cfgMu.Unlock()
	if on {
		a.mHiFi.Check()
	} else {
		a.mHiFi.Uncheck()
	}
	a.rec.Record(events.Event{Kind: events.KindHiFi, Value: b2i(on)})
	a.save()
	// Reload the stream at the new quality if playing. Stop first so this is a
	// hard cut, not a crossfade: it is the same station at a different bitrate,
	// and fading identical content against itself would phase/echo. Stopping
	// also drops the current URL so the reload starts from a not-playing handle,
	// which the Fader's "only a live zap crossfades" rule relies on.
	if sess := a.castSession(); sess != nil {
		// Casting: re-LOAD at the new quality on the device; local playback
		// stays paused. Same off-goroutine rule as the startStation seam.
		url := a.currentStation().StreamURL(a.quality())
		ctype := a.castContentType()
		title := castTitle(a.current)
		go func() {
			if err := sess.Load(url, ctype, title); err != nil {
				a.onCastError(err)
			}
		}()
	} else if a.player.IsPlaying() {
		a.player.Stop()
		a.player.Play(a.currentStation().StreamURL(a.quality()))
	}
}

func (a *App) toggleNotif() {
	a.cfgMu.Lock()
	a.cfg.Notifications = !a.cfg.Notifications
	on, timeout := a.cfg.Notifications, a.cfg.NotifTimeoutMs
	a.cfgMu.Unlock()
	if on {
		a.mNotif.Check()
		// The toggle confirms itself with a real banner: it exercises the
		// whole path (permission prompt on first use, then delivery) so the
		// user knows at once whether the plumbing works, without waiting for
		// the next track change. Any other toggle in the menu shows state in
		// place; this one is about an output the menu cannot show.
		a.notif.Notify("Notifications activées", "C'est le chemin qu'emprunteront les morceaux, les émissions et les diffusions.", "", timeout)
	} else {
		a.mNotif.Uncheck()
	}
	a.rec.Record(events.Event{Kind: events.KindNotif, Value: b2i(on)})
	a.save()
}

func (a *App) toggleShowNotif() {
	a.cfgMu.Lock()
	a.cfg.ShowNotifications = !a.cfg.ShowNotifications
	on := a.cfg.ShowNotifications
	a.cfgMu.Unlock()
	if on {
		a.mShowNotif.Check()
	} else {
		a.mShowNotif.Uncheck()
	}
	a.rec.Record(events.Event{Kind: events.KindShowNotif, Value: b2i(on)})
	a.save()
}

func (a *App) toggleShowCalendar() {
	a.cfgMu.Lock()
	a.cfg.ShowCalendar = !a.cfg.ShowCalendar
	on := a.cfg.ShowCalendar
	a.cfgMu.Unlock()
	if on {
		a.mShowCalendar.Check()
		a.mCalendar.Show()
		a.refreshCalendarMenu()
	} else {
		a.mShowCalendar.Uncheck()
		a.mCalendar.Hide()
	}
	a.rec.Record(events.Event{Kind: events.KindShowCalendar, Value: b2i(on)})
	a.save()
}

// --- volume ---

func volumeLabel(pct int) string {
	return fmt.Sprintf("Volume (%d %%)", pct)
}

// recordVolume is the single chokepoint for KindVolume records (menu preset, wheel, MPRIS, pavucontrol echo, cast volume). The change stays
// measurable by design; it is only coalesced per gesture (volCoalescer): a
// slider drag logs its first level immediately and its settled level on the
// trailing edge, not every intermediate step.
func (a *App) recordVolume(pct int) {
	a.volRecOnce.Do(func() {
		a.volRec = &volCoalescer{min: volumeRecordMin, record: a.rec.Record}
	})
	a.volRec.submit(events.Event{Kind: events.KindVolume, Station: a.currentStation().Key, Value: pct})
}

// flushVolumeRecord empties any pending coalesced volume record (exit path,
// before the recorder closes).
func (a *App) flushVolumeRecord() {
	if a.volRec != nil {
		a.volRec.flush()
	}
}

// setActiveVolume routes a user-chosen level to the ACTIVE sink: the cast
// device while casting, the local player otherwise. Every user volume entry
// point (tray presets, MPRIS, the zenity slider) goes
// through here or through scrollVolume, which resolves the same way from a
// delta; the tray wheel needs the sink's current level first, so it branches
// itself. Both branches record KindVolume at their own source with the same
// convention (recordVolume): the events log measures behaviour, and says
// nothing about which sink the sound came out of.
func (a *App) setActiveVolume(pct int) {
	if sess := a.castSession(); sess != nil {
		a.setCastVolume(sess, pct)
		return
	}
	a.setVolume(pct)
}

// activeVolume is the ACTIVE sink's current level in percent: the device's own
// reported level while casting, the local level otherwise. The bool is false
// only while casting to a device that has not reported a level yet, i.e. when
// there is no base to step from: callers that need one (the tray wheel) must
// then do nothing rather than invent a starting point, since on a controlType
// "master" receiver an invented level is the amplifier's master volume.
func (a *App) activeVolume() (int, bool) {
	if sess := a.castSession(); sess != nil {
		v, ok := sess.ReceiverVolume()
		if !ok {
			return 0, false
		}
		return clampPct(int(math.Round(v.Level * 100))), true
	}
	return a.cfgSnapshot().Volume, true
}

// toggleActiveMute is setActiveVolume's sibling for the mute switch: the
// device's own mute while casting (the level is preserved device-side), mpv's
// otherwise. Same KindMute record either way.
func (a *App) toggleActiveMute() {
	if sess := a.castSession(); sess != nil {
		a.toggleCastMuted(sess)
		return
	}
	a.toggleMute()
}

// applyVolumeUI syncs the volume submenu (title, preset checkmarks, mute)
// with the current config.
//
// While casting, the submenu describes the DEVICE, because that is what its
// items now drive (setActiveVolume): the title carries the device's reported
// level and no preset is checked, since the local config level is not what is
// audible. An unreported level shows as « Volume (appareil) », never as an
// invented number.
func (a *App) applyVolumeUI() {
	defer a.syncPopover() // the popover mirrors this state (no-op without it)
	// The darwin inline slider mirrors the ACTIVE sink wherever the volume UI
	// syncs; a no-op seam off darwin (volumeui_other.go). known=false (a cast
	// device that has not reported a level) grays it out instead of
	// displaying an invented number, the same rule the wheel notch follows.
	sv, sknown := a.activeVolume()
	setTraySliderVolume(sv, sknown)
	if a.mVolume != nil {
		if sess := a.castSession(); sess != nil {
			v, ok := sess.ReceiverVolume()
			a.mVolume.SetTitle(castVolumeLabel(v, ok))
			for _, it := range a.volMI {
				it.Uncheck()
			}
			if ok && v.Muted {
				a.mMute.Check()
			} else {
				a.mMute.Uncheck()
			}
			return
		}
		cfg := a.cfgSnapshot()
		a.mVolume.SetTitle(volumeLabel(cfg.Volume))
		for pct, it := range a.volMI {
			if pct == cfg.Volume {
				it.Check()
			} else {
				it.Uncheck()
			}
		}
		if cfg.Mute {
			a.mMute.Check()
		} else {
			a.mMute.Uncheck()
		}
	}
}

// castVolumeLabel titles the volume submenu while casting: the device's own
// level when it has reported one, the bare mention otherwise.
func castVolumeLabel(v cast.VolumeStatus, known bool) string {
	if !known {
		return "Volume (appareil)"
	}
	return fmt.Sprintf("Volume (appareil · %d %%)", clampPct(int(math.Round(v.Level*100))))
}

// setVolume applies a user-chosen level to the LOCAL sink (a menu preset, a
// wheel step). Callers that may be
// casting go through setActiveVolume instead.
func (a *App) setVolume(pct int) { a.setLocalVolume(clampPct(pct), true) }

// setLocalVolume is the ONE place a user action writes the local stream's
// volume (TestLocalSinkWriteChokepoints allows only this and applyVolumeLive,
// the event-less zenity drag tick): every routing decision happens above it, so
// no path can quietly move mpv's volume while the sound comes out of a cast
// device. publish is false when the change CAME from MPRIS: re-publishing the
// value the client just wrote is pointless and invites an echo.
func (a *App) setLocalVolume(pct int, publish bool) {
	a.cfgMu.Lock()
	changed := pct != a.cfg.Volume
	if changed {
		a.cfg.Volume = pct
	}
	a.cfgMu.Unlock()
	if changed {
		a.recordVolume(pct)
		a.save()
		// ao-volume applies only while the AO is open; when it is not (e.g.
		// paused), the persisted value is applied on the next playback
		// restart. Either way the menu reflects the chosen level now.
		a.player.SetVolume(float64(pct))
		if publish && a.mpris != nil {
			a.mpris.SetVolume(float64(pct) / 100)
		}
	}
	a.applyVolumeUI()
}

func (a *App) toggleMute() {
	a.cfgMu.Lock()
	a.cfg.Mute = !a.cfg.Mute
	mute := a.cfg.Mute
	a.cfgMu.Unlock()
	a.rec.Record(events.Event{Kind: events.KindMute, Station: a.currentStation().Key, Value: b2i(mute)})
	a.save()
	a.player.SetMute(mute)
	a.applyVolumeUI()
}

// volumeSettleGrace is how long after a playback restart an observed
// ao-volume/ao-mute report is distrusted. When mpv reopens the audio output
// (play after pause, a zap's crossfade handle), the sink input exists for a
// beat before PulseAudio applies the restored per-app level, and ao-volume
// reads 0 in that window. Trusting the phantom zero wrote 0 over the real
// level (config, MPRIS, `fip status`) on every stream start;
// the events log showed a value-less volume record trailing each play by
// 0.4 to 2.3 seconds. Reports during the window are dropped; one settled
// re-read just past it picks up the true level, whatever it is (including a
// genuine 0: a real mute still wins, it just arrives late).
const volumeSettleGrace = 1500 * time.Millisecond

// volumeSettleReadDelay is when the settled re-read fires: just past the
// window, so it can never race the very gate it is meant to clear.
const volumeSettleReadDelay = volumeSettleGrace + 100*time.Millisecond

// markVolumeSettle opens the grace window (called on every PLAYBACK_RESTART).
func (a *App) markVolumeSettle() {
	a.volSettleMu.Lock()
	a.volSettleUntil = time.Now().Add(volumeSettleGrace)
	a.volSettleMu.Unlock()
}

// volumeSettling reports whether observed stream-state reports are currently
// inside the grace window (see volumeSettleGrace).
func (a *App) volumeSettling() bool {
	a.volSettleMu.Lock()
	defer a.volSettleMu.Unlock()
	return time.Now().Before(a.volSettleUntil)
}

// onPlaybackRestart syncs the stream level with the UI.
//
// On PulseAudio the sink remembers the per-app level (module-stream-restore),
// including a duck made in the mixer during a call, so this only READS. An
// earlier version wrote the cached level here and stomped that duck. The read
// waits out volumeSettleGrace: at PLAYBACK_RESTART the restored level has not
// landed yet and ao-volume reports 0.
//
// On a sink that forgets the level (CoreAudio), the reopened output comes up
// at the driver default of 100, and the settled read then saved that 100 over
// the user's level. There the saved level is written back before the read, so
// the read sees what we just applied. The write lands inside the grace window;
// its observer echo is dropped, and no volume event is recorded (the user did
// not change anything).
func (a *App) onPlaybackRestart() {
	a.markVolumeSettle()
	a.reapplySavedVolume()
	time.AfterFunc(volumeSettleReadDelay, func() {
		// Second write: the audio output can still be closed at the restart
		// event itself, so the first apply may have been a no-op. By the
		// settled read it is open. On a remembering sink this is a no-op.
		a.reapplySavedVolume()
		if v, ok := a.player.Volume(); ok {
			a.onExternalVolume(v)
		}
		if mu, ok := a.player.Mute(); ok {
			a.onExternalMute(mu)
		}
	})
}

// onStreamEnded handles the player admitting silence: the loaded stream died
// under us (eof or error on the current handle, or a crossfade's incoming
// that never started). While casting, the local handle is stopped by design
// and the ear is on the device, so a local stream death there is noise, not
// news. Otherwise the play state MUST resync: this is the path that used to
// leave a frozen glyph, a lying menu and a play button needing two presses.
func (a *App) onStreamEnded() {
	if a.castSession() != nil {
		return
	}
	log.Printf("ui: stream ended, resyncing to paused")
	a.setPlayingUI(false)
}

// reapplySavedVolume writes the cached level back onto the local stream, on
// sinks that do not remember it across an output close. It is a no-op where
// the audio server is the source of truth (player.SinkRestoresVolume). One of
// the two allowed local-sink writers (see TestLocalSinkWriteChokepoints): it
// restores, it does not decide a new level, so it records nothing.
func (a *App) reapplySavedVolume() {
	if a.player == nil || player.SinkRestoresVolume() {
		return
	}
	cfg := a.cfgSnapshot()
	a.player.SetVolume(float64(cfg.Volume))
	a.player.SetMute(cfg.Mute)
}

// onExternalVolume handles an ao-volume observer event: the PulseAudio stream
// volume changed, possibly from pavucontrol/GNOME (or as the echo of our own
// set, which the equal-value guard swallows). Syncs config, menu and MPRIS.
// Reports inside the settle grace window are dropped: they describe the
// stream's opening beat, not a user intent (see volumeSettleGrace).
func (a *App) onExternalVolume(v float64) {
	if a.volumeSettling() {
		return
	}
	pct := clampPct(int(math.Round(v)))
	a.cfgMu.Lock()
	changed := pct != a.cfg.Volume
	if changed {
		a.cfg.Volume = pct
	}
	a.cfgMu.Unlock()
	if !changed {
		return
	}
	a.recordVolume(pct)
	a.save()
	a.applyVolumeUI()
	if a.mpris != nil {
		a.mpris.SetVolume(float64(pct) / 100)
	}
}

// onExternalMute handles an ao-mute observer event (pavucontrol mute button).
// Same settle gate as onExternalVolume: the opening beat's report describes
// the stream, not the user (see volumeSettleGrace).
func (a *App) onExternalMute(mute bool) {
	if a.volumeSettling() {
		return
	}
	a.cfgMu.Lock()
	changed := mute != a.cfg.Mute
	if changed {
		a.cfg.Mute = mute
	}
	a.cfgMu.Unlock()
	if !changed {
		return
	}
	a.rec.Record(events.Event{Kind: events.KindMute, Station: a.currentStation().Key, Value: b2i(mute)})
	a.save()
	a.applyVolumeUI()
}

// SetVolumeFrac implements mpris.Controller: an external client (playerctl,
// GNOME, the desktop's volume slider for this player) wrote the Volume
// property. Reflect it in player, config and menu.
//
// The cast branch comes FIRST, before the equal-value guard: while casting the
// user's intent is the device's level, which has nothing to do with
// a.cfg.Volume, so comparing against the local level could swallow a real
// change. It deliberately does not publish back over MPRIS (the property
// already holds what the client wrote, and re-publishing invites an echo
// loop): MPRIS keeps exposing the local level, the submenu is
// where the device's own level is shown.
func (a *App) SetVolumeFrac(v float64) {
	pct := clampPct(int(math.Round(v * 100)))
	if sess := a.castSession(); sess != nil {
		a.setCastVolume(sess, pct)
		return
	}
	if pct == a.cfgSnapshot().Volume {
		return
	}
	a.setLocalVolume(pct, false) // no publish back: the client already holds this value
}

func clampPct(pct int) int {
	if pct < 0 {
		return 0
	}
	if pct > 100 {
		return 100
	}
	return pct
}

// --- crossfade duration ---

// crossfadeTitle is the label for the "Fondu enchaîné" menu item: it always
// reflects the current value ("(désactivé)" at 0), and appends an ellipsis in
// slider mode to hint that a click opens a dialog.
func crossfadeTitle(secs int, slider bool) string {
	var s string
	if secs == 0 {
		s = "Fondu enchaîné (désactivé)"
	} else {
		s = fmt.Sprintf("Fondu enchaîné (%d s)", secs)
	}
	if slider {
		s += "…"
	}
	return s
}

// crossfadePresetLabel labels a preset checkbox in the zenity-less fallback.
func crossfadePresetLabel(secs int) string {
	if secs == 0 {
		return "Désactivé"
	}
	return fmt.Sprintf("%d s", secs)
}

// applyCrossfadeUI syncs the crossfade item title (and the preset checkmarks in
// fallback mode) with the current config.
func (a *App) applyCrossfadeUI() {
	if a.mCrossfade == nil {
		return
	}
	cfx := a.cfgSnapshot().CrossfadeSecs
	a.mCrossfade.SetTitle(crossfadeTitle(cfx, a.crossfadeMI == nil))
	for secs, it := range a.crossfadeMI {
		if secs == cfx {
			it.Check()
		} else {
			it.Uncheck()
		}
	}
}

// setCrossfade persists a crossfade duration, applies it LIVE to the player
// (takes effect on the next zap), records one KindCrossfade event at source
// (Value = seconds, 0 = off) and refreshes the menu. Clamped to [0,10] to match
// config.Load.
func (a *App) setCrossfade(secs int) {
	if secs < 0 {
		secs = 0
	}
	if secs > 10 {
		secs = 10
	}
	a.cfgMu.Lock()
	a.cfg.CrossfadeSecs = secs
	a.cfgMu.Unlock()
	a.rec.Record(events.Event{Kind: events.KindCrossfade, Station: a.currentStation().Key, Value: secs})
	a.save()
	a.player.SetCrossfade(time.Duration(secs) * time.Second)
	a.applyCrossfadeUI()
}

// --- amplification ---

// ampPresets are the amplification levels offered in the menus. Radio presets,
// no slider: the streams' loudness barely varies (LRA 2.4 LU), there is no knob
// to turn.
var ampPresets = []int{0, 1, 2}

// ampPresetLabel labels an amplification preset checkbox: off, gentle (+4 dB,
// back to streaming loudness) and hot (+8 dB under a limiter).
func ampPresetLabel(level int) string {
	switch level {
	case 1:
		return "Doux (+4 dB)"
	case 2:
		return "Costaud (+8 dB)"
	default:
		return "Désactivée"
	}
}

// applyAmpUI syncs the amplification preset checkmarks with the current config.
func (a *App) applyAmpUI() {
	amp := a.cfgSnapshot().Amp
	for level, it := range a.ampMI {
		if level == amp {
			it.Check()
		} else {
			it.Uncheck()
		}
	}
}

// setAmp persists an amplification level, applies it LIVE to the player (the
// af chain is rewritten, no restart needed), records one KindAmp event at
// source (Value = 0 off, 1 doux, 2 costaud) and refreshes the menu. Clamped
// to [0,2] to match config.Load.
func (a *App) setAmp(level int) {
	if level < 0 || level > 2 {
		level = 0
	}
	a.cfgMu.Lock()
	a.cfg.Amp = level
	a.cfgMu.Unlock()
	a.rec.Record(events.Event{Kind: events.KindAmp, Station: a.currentStation().Key, Value: level})
	a.save()
	a.player.SetAmp(level)
	a.applyAmpUI()
}

// toggleHistory flips the single local-history switch (history.jsonl track
// log + events.jsonl behaviour log) and starts/stops the recorder at runtime.
// The histlog appends are synchronous, gated at their call sites on the same
// config value, so one flip covers both writers. The history_toggle event is
// recorded while recording is still active on the edge that keeps it (on the
// way on: after enabling; on the way off: before disabling), so the toggle
// itself always lands in the log.
func (a *App) toggleHistory() {
	a.cfgMu.Lock()
	a.cfg.History = !a.cfg.History
	on := a.cfg.History
	a.cfgMu.Unlock()
	if on {
		a.mHistToggle.Check()
		a.rec.SetEnabled(true)
		a.rec.Record(events.Event{Kind: events.KindHistoryToggle, Station: a.currentStation().Key, Value: 1})
	} else {
		a.rec.Record(events.Event{Kind: events.KindHistoryToggle, Station: a.currentStation().Key, Value: 0})
		a.mHistToggle.Uncheck()
		a.rec.SetEnabled(false)
	}
	a.save()
}

func (a *App) toggleAutostart() {
	a.cfgMu.Lock()
	a.cfg.Autostart = !a.cfg.Autostart
	on := a.cfg.Autostart
	a.cfgMu.Unlock()
	if on {
		a.mAuto.Check()
	} else {
		a.mAuto.Uncheck()
	}
	if err := config.SetAutostart(on); err != nil {
		log.Printf("ui: autostart: %v", err)
	}
	a.rec.Record(events.Event{Kind: events.KindAutostart, Value: b2i(on)})
	a.save()
}

// togglePlayOnStart flips whether launch also starts the stream. It only
// changes the next launch's behaviour; the current playback state is untouched.
func (a *App) togglePlayOnStart() {
	a.cfgMu.Lock()
	a.cfg.PlayOnStart = !a.cfg.PlayOnStart
	on := a.cfg.PlayOnStart
	a.cfgMu.Unlock()
	if on {
		a.mPlayOnStart.Check()
	} else {
		a.mPlayOnStart.Uncheck()
	}
	a.rec.Record(events.Event{Kind: events.KindPlayOnStart, Value: b2i(on)})
	a.save()
}

// setAudioDevice switches the mpv audio output device. The click event is
// already recorded by a.on (KindAudioDevice), so we do not record again here.
// mpv reinits the audio output live, so no stream reload. "auto" is stored as
// an empty config value (mpv's default).
func (a *App) setAudioDevice(name string) {
	a.cfgMu.Lock()
	if name == "auto" {
		a.cfg.AudioDevice = "" // store auto as empty, matching the config default
	} else {
		a.cfg.AudioDevice = name
	}
	a.cfgMu.Unlock()
	a.save()
	a.player.SetAudioDevice(name)
	// Refresh checkmarks so only the chosen sink is ticked.
	for n, it := range a.audioMI {
		if n == name {
			it.Check()
		} else {
			it.Uncheck()
		}
	}
}

// --- casting (Diffuser sur…) ---

// castSession returns the live cast session, or nil when playing locally.
func (a *App) castSession() *cast.Session {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.castSess
}

// castContentType is the MIME type of the current stream quality, for the
// device's LOAD request.
func (a *App) castContentType() string {
	if a.cfgSnapshot().HiFi {
		return "audio/aacp" // 192k AAC
	}
	return "audio/mpeg" // 128k MP3
}

// castTitle is the label the device UI shows for a station's live stream.
func castTitle(s stations.Station) string {
	return "FIP · " + s.Display
}

// rescanCast is the "Rechercher les appareils" click: a fresh discovery, off
// the tray goroutine.
func (a *App) rescanCast() { go a.scanCast() }

// scanCast runs one mDNS discovery and refreshes the submenu. Blocking for
// the scan window, so it always runs off the tray goroutine; a scan already
// in flight is not doubled.
func (a *App) scanCast() {
	a.mu.Lock()
	if a.castScanning {
		a.mu.Unlock()
		return
	}
	a.castScanning = true
	a.mu.Unlock()

	a.mCastScan.SetTitle("Recherche en cours…")
	devs := cast.Discover(castScanWindow)
	a.mCastScan.SetTitle("Rechercher les appareils")

	a.mu.Lock()
	a.castDevices = devs
	a.castScanning = false
	a.mu.Unlock()
	a.refreshCastMenu()
}

// castPendingSuffix marks the device a dial is in flight on. Dialing an AV
// receiver can take ten to thirty seconds, so the clicked item says so at once
// instead of looking inert; systray gives us a label and a checkmark, and that
// is enough (U+2026, never an em dash: see the house style).
const castPendingSuffix = " · Connexion…"

// refreshCastMenu syncs the device slots, the placeholder and the checkmarks
// with the last scan, the active target and the dial in flight. The three
// states are mutually exclusive by precedence: an established session wins
// over a pending dial on the same device (the last repaint of a successful
// dial happens while castDialing is still set), and everything else is local.
func (a *App) refreshCastMenu() {
	if a.mCastNone == nil {
		// The menu is not built (tests, or a stop arriving before OnReady
		// finished): there is nothing to repaint, and on menu platforms a
		// method call on a nil systray item panics inside the C layer.
		return
	}
	a.mu.Lock()
	devs := make([]cast.Device, len(a.castDevices))
	copy(devs, a.castDevices)
	active := a.castName
	casting := a.castSess != nil
	dialing := a.castDialing
	a.mu.Unlock()

	for i, it := range a.castMI {
		if i < len(devs) {
			pending := dialing != "" && devs[i].Name == dialing && !(casting && devs[i].Name == active)
			if pending {
				it.SetTitle(devs[i].Name + castPendingSuffix)
			} else {
				it.SetTitle(devs[i].Name)
			}
			if pending || (casting && devs[i].Name == active) {
				it.Check()
			} else {
				it.Uncheck()
			}
			it.Show()
		} else {
			it.Uncheck()
			it.Hide()
		}
	}
	if len(devs) == 0 {
		a.mCastNone.Show()
	} else {
		a.mCastNone.Hide()
	}
	// One target marked at a time: a pending dial takes the checkmark off
	// « Cet ordinateur » too, so the submenu never shows two checked outputs.
	// The sound is still local until the dial lands, which is exactly what the
	// « Connexion… » label says; clicking « Cet ordinateur » cancels the dial.
	if casting || dialing != "" {
		a.mCastLocal.Uncheck()
	} else {
		a.mCastLocal.Check()
	}
	// The volume UI describes whichever sink is active, so a cast that starts
	// or ends re-describes it;
	a.applyVolumeUI()
}

// cancelPendingDial kills a cast dial still in flight, and only that: any
// explicit local transport intent (play, pause, zap) calls it before acting.
// A dial is invisible to the play-state checks (castSession stays nil until
// it lands), so without this a receiver answering ten seconds later would
// grab the audio and stomp the very action the user just asked for: play
// here, then the sound jumps to the speaker. No-op when idle or already
// casting.
func (a *App) cancelPendingDial() {
	a.mu.Lock()
	pending := a.castSess == nil && a.castDialing != ""
	a.mu.Unlock()
	if pending {
		a.stopCasting(false) // bumps castDialGen, repaints; records nothing
	}
}

// castToDevice starts casting the current station to the i-th discovered
// device. The handshake and LOAD run off the tray goroutine.
//
// Only one dial at a time: the `already` check sees established sessions, and
// castDialing covers the seconds before one exists. Two launch refusals landed
// in the same second on one receiver (see cast.ErrLaunchRefused); two
// concurrent dials racing is the suspected cause, GNOME's SNI being known to
// fire Activate twice for a single click. Test-and-set happens in one critical
// section because the menu items each run on their own goroutine.
func (a *App) castToDevice(i int) {
	a.mu.Lock()
	if i >= len(a.castDevices) {
		a.mu.Unlock()
		return
	}
	dev := a.castDevices[i]
	already := a.castSess != nil && a.castName == dev.Name
	dialing := a.castDialing
	gen := a.castDialGen
	if !already && dialing == "" {
		a.castDialing = dev.Name
	}
	a.mu.Unlock()
	if already {
		return // clicking the active target changes nothing
	}
	if dialing != "" {
		log.Printf("ui: cast: dial already in flight, ignoring %q (dialing %q)", dev.Name, dialing)
		return
	}
	// Paint « Connexion… » before the dial starts: on this goroutine, so the
	// feedback is on screen by the time the click returns rather than after a
	// receiver has finished thinking about it.
	a.refreshCastMenu()
	go a.startCast(dev, gen)
}

// castDialDone releases the in-flight guard castToDevice set and repaints, so
// the « Connexion… » state clears on every exit path (session up, refusal,
// cancellation). It only releases the guard when the dial still owns it: a
// cancelled dial (stopCasting bumped castDialGen) must not clear the pending
// state of whatever the user asked for since. Idempotent, so callers may
// release early AND keep a deferred call as a backstop.
func (a *App) castDialDone(gen int) {
	a.mu.Lock()
	if a.castDialGen == gen {
		a.castDialing = ""
	}
	a.mu.Unlock()
	a.refreshCastMenu()
}

// castDialSuperseded reports whether the dial that started at generation gen
// has been cancelled meanwhile (see stopCasting). Checked at the gates where
// the dial would otherwise take over the audio, never mid-network: a socket
// read cannot be un-started, it can only be dropped on arrival.
func (a *App) castDialSuperseded(gen int) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.castDialGen != gen
}

// castLaunchRetries bounds retries of a LAUNCH_ERROR-refused Dial (see
// cast.ErrLaunchRefused). A Pioneer VSX-933 refused twice in the same second,
// which the in-flight guard above should now prevent; the retry stays as a
// backstop in case a receiver refuses for its own reasons. Other Dial failures
// (unreachable, timeout) are not retried: nothing says they are transient.
const castLaunchRetries = 2

// castLaunchRetryDelay is the backoff between retries: a refusal comes back
// immediately, so this is the whole pause the user waits through, and three
// attempts stay within a few seconds.
const castLaunchRetryDelay = 2 * time.Second

// startCast dials the device, LOADs the current stream and, on success,
// pauses local playback and flips the menu state. Any failure surfaces as a
// notification and the menu resets to local: casting never crashes or blocks
// the tray. Runs off the tray goroutine (see castToDevice). gen is the dial
// generation at click time: if it goes stale the user cancelled meanwhile and
// this dial drops its result instead of grabbing the audio late.
func (a *App) startCast(dev cast.Device, gen int) {
	defer a.castDialDone(gen) // one dial at a time, whichever way this returns
	// Snapshot the station off the tray goroutine: a zap retunes a.current
	// concurrently, and this dial must LOAD what was clicked, not what is
	// tuned by the time the receiver answers.
	station := a.currentStation()
	url := station.StreamURL(a.quality())
	ctype := a.castContentType()

	sess, err := a.dialCast(dev)
	if err != nil {
		// Clear the pending state BEFORE the notification: Notify goes over
		// D-Bus and can take a beat, and « Diffusion impossible » next to a
		// chip still reading « Connexion… » is a contradiction on screen.
		a.castDialDone(gen)
		a.castFailed(dev, err)
		return
	}
	if a.castDialSuperseded(gen) {
		// « Cet ordinateur » was clicked while this dial was in flight: quit
		// the receiver app (Stop, not Close: the launch already happened, and
		// a bare Close would leave the device playing FIP) and record nothing.
		log.Printf("ui: cast: %s: dial cancelled before it landed", dev.Name)
		go sess.Stop()
		return
	}
	if err := sess.Load(url, ctype, castTitle(station)); err != nil {
		sess.Close()
		a.castDialDone(gen)
		a.castFailed(dev, err)
		return
	}

	a.mu.Lock()
	if a.castDialGen != gen {
		// Cancelled during the LOAD: same treatment, checked under the lock
		// that publishes the session so the two cannot interleave.
		a.mu.Unlock()
		log.Printf("ui: cast: %s: dial cancelled during the load", dev.Name)
		go sess.Stop()
		return
	}
	old := a.castSess
	a.castSess = sess
	a.castName = dev.Name
	a.mu.Unlock()
	if old != nil {
		// Device switch: quit the receiver on the previous target. Its
		// deliberate Stop never triggers onCastError.
		go old.Stop()
	}

	if old == nil {
		// Local playback pauses so the audio does not double; setPlayingUI
		// records that pause. The cast itself is the cast_start event,
		// recorded at source, behaviour only: no device name or address
		// ever reaches the events log.
		a.player.Stop()
		a.setPlayingUI(false)
		a.rec.Record(events.Event{Kind: events.KindCastStart, Station: station.Key})
	}
	a.refreshCastMenu()
	if a.cfg.Notifications && a.notif != nil {
		a.notif.Notify("Diffusion en cours", "La station joue sur « "+dev.Name+" ».", "", a.cfgSnapshot().NotifTimeoutMs)
	}
}

// dialCast attempts cast.Dial, retrying only cast.ErrLaunchRefused (see
// castLaunchRetries) with a fixed backoff. Any other error returns
// immediately: it is not the transient case a retry helps with.
func (a *App) dialCast(dev cast.Device) (*cast.Session, error) {
	var err error
	for attempt := 0; ; attempt++ {
		var sess *cast.Session
		sess, err = cast.Dial(dev, a.onCastError, a.onCastStatus)
		if err == nil {
			return sess, nil
		}
		if !errors.Is(err, cast.ErrLaunchRefused) || attempt >= castLaunchRetries {
			return nil, err
		}
		log.Printf("ui: cast: %s (%s:%d): refused, retrying in %s (attempt %d/%d)",
			dev.Name, dev.Addr, dev.Port, castLaunchRetryDelay, attempt+1, castLaunchRetries)
		time.Sleep(castLaunchRetryDelay)
	}
}

// stopCasting ends the cast; when resume is true ("Cet ordinateur", the play
// button, an external play), playback comes back to the local player. No-op
// when not casting. Records cast_stop at source (behaviour only).
//
// It also cancels a dial still in flight (bumping castDialGen): "play here"
// must not be undone ten seconds later by a receiver that finally answered.
// A cancelled dial records nothing at all: no cast_start ever happened, and
// this path records cast_stop only when a session was actually live.
func (a *App) stopCasting(resume bool) {
	a.mu.Lock()
	sess := a.castSess
	a.castSess = nil
	a.castName = ""
	if a.castDialing != "" {
		a.castDialing = ""
		a.castDialGen++
	}
	a.mu.Unlock()
	if sess == nil {
		// Nothing was playing on a device: local playback never stopped (it
		// stops only once a dial lands), so there is nothing to resume. The
		// repaint clears any « Connexion… » and re-checks « Cet ordinateur ».
		a.refreshCastMenu()
		return
	}
	go sess.Stop() // the network goodbye is best-effort, off the tray goroutine
	a.rec.Record(events.Event{Kind: events.KindCastStop, Station: a.currentStation().Key})
	a.refreshCastMenu()
	if resume {
		a.player.Play(a.currentStation().StreamURL(a.quality()))
		a.setPlayingUI(true)
	}
}

// castFailed reports a cast that could not start. The audio never left this
// machine, so a repaint is the whole reset (the caller has already released the
// « Connexion… » guard, see castDialDone). The device is logged
// alongside the error (name + address, no credentials) so a LAUNCH_ERROR
// from a specific receiver can be told apart from a network-level failure.
func (a *App) castFailed(dev cast.Device, err error) {
	log.Printf("ui: cast: %s (%s:%d): %v", dev.Name, dev.Addr, dev.Port, err)
	a.refreshCastMenu()
	if a.notif != nil {
		a.notif.Notify("Diffusion impossible", "Impossible de diffuser sur cet appareil. L'appareil a peut-être besoin de quelques secondes : réessayez.", "", a.cfgSnapshot().NotifTimeoutMs)
	}
}

// onCastError handles a live session dying unexpectedly (device rebooted,
// network drop, LOAD refused mid-session). The menu resets to local but
// playback stays paused: silently resuming sound here could blast at an
// unexpected moment. The casting behaviour did end, so cast_stop is recorded.
func (a *App) onCastError(err error) {
	a.mu.Lock()
	sess := a.castSess
	a.castSess = nil
	a.castName = ""
	a.mu.Unlock()
	if sess == nil {
		return // a deliberate stop raced the failure; already reset
	}
	log.Printf("ui: cast session lost: %v", err)
	sess.Close()
	a.rec.Record(events.Event{Kind: events.KindCastStop, Station: a.currentStation().Key})
	// Nothing is audible anywhere now (the device died, local stayed paused):
	// record the pause so the stats walk closes the session instead of
	// believing the cast is still going, and paint the paused state.
	a.setPlayingUI(false)
	a.refreshCastMenu()
	if a.notif != nil {
		a.notif.Notify("Diffusion interrompue", "La connexion avec l'appareil a été perdue.", "", a.cfgSnapshot().NotifTimeoutMs)
	}
}

// timingsOn gates the FIP_TIMINGS=1 instrumentation logs (prefix "timing:",
// greppable).
var timingsOn = os.Getenv("FIP_TIMINGS") == "1"

func timingf(format string, args ...any) {
	if !timingsOn {
		return
	}
	log.Printf("timing: "+format, args...)
}

// scrollVolume is the tray icon's Scroll: a vertical wheel notch steps the
// ACTIVE sink's volume (the cast device while casting, mpv otherwise), like
// a slider. On GNOME a wheel-up arrives as a negative vertical
// delta; only the sign is trusted (hosts scale deltas differently). The
// resulting change is recorded at its usual source (setVolume /
// setCastVolume), and an equal-value step (already at 0 or 100) records
// nothing. A step needs a base level, so a device that has not reported one
// yet is left alone (activeVolume's false): a wheel notch must not become an
// invented level on an amplifier's master volume.
func (a *App) scrollVolume(delta int, orientation string) {
	if orientation != "vertical" || delta == 0 {
		return
	}
	step := scrollVolumeStep
	if delta > 0 {
		step = -scrollVolumeStep
	}
	cur, known := a.activeVolume()
	if !known {
		return
	}
	a.setActiveVolume(clampPct(cur + step))
}

// scrollVolumeStep is the volume change (percent) per wheel notch on the tray
// icon.
const scrollVolumeStep = 5

// onCastStatus mirrors a device-side status update (its volume knob turned, its
// media paused) into the UI: applyVolumeUI re-describes the active sink for the
// tray submenu. Called from the session's read goroutine, like the rest of the
// cast callbacks.
func (a *App) onCastStatus() { a.applyVolumeUI() }

// setCastVolume drives the DEVICE's volume (quantized to its stepInterval by
// the session; on a "master" device this is the amplifier's master volume, so
// only user-chosen levels are ever sent). Recorded at source with the same
// kind and Value convention as local volume changes; the device identity
// never reaches the log. The device's RECEIVER_STATUS answer refreshes the
// menu via onCastStatus.
func (a *App) setCastVolume(sess *cast.Session, pct int) {
	pct = clampPct(pct)
	// Equal-value skip: a live slider drag repeats values (throttled page-side
	// to ~8/s, but still); when the device already reports this level there is
	// nothing to send, record or refresh. The comparison uses the last known
	// RECEIVER_STATUS, so a stale status errs on the side of sending.
	if v, ok := sess.ReceiverVolume(); ok && clampPct(int(math.Round(v.Level*100))) == pct {
		return
	}
	if err := sess.SetVolume(float64(pct) / 100); err != nil {
		log.Printf("ui: cast volume: %v", err)
		return
	}
	a.recordVolume(pct)
}

// toggleCastMuted flips the device-side mute (the level is preserved
// device-side). Same event convention as the local mute toggle.
func (a *App) toggleCastMuted(sess *cast.Session) {
	v, _ := sess.ReceiverVolume()
	muted := !v.Muted
	if err := sess.SetMuted(muted); err != nil {
		log.Printf("ui: cast mute: %v", err)
		return
	}
	a.rec.Record(events.Event{Kind: events.KindMute, Station: a.currentStation().Key, Value: b2i(muted)})
}

// --- statistics (local listening analytics, one switch in Réglages) ---

// viewStats builds the local report and opens it in the browser. It runs in a
// goroutine so the tray never blocks on report generation or the short-lived
// HTTP server. Works whether or not recording is currently enabled, as long as
// a log exists (you can view, then delete).
func (a *App) viewStats() { a.viewStatsAt("") }

// viewStatsAt is viewStats, opened on an anchor: the onboarding banner lands
// the reader straight on the privacy section (fin) that names the files.
func (a *App) viewStatsAt(fragment string) {
	go func() {
		html, _, err := stats.Generate(time.Now())
		if err != nil {
			log.Printf("ui: stats generate: %v", err)
			return
		}
		if err := stats.ServeAndOpen(html, fragment); err != nil {
			log.Printf("ui: stats serve: %v", err)
		}
	}()
}

// onboardHistory shows the one-shot default-on notice. History is on for
// every install since the single-switch flip; the banner names what is
// logged, where it lives and how to turn it off, and clicking it opens the
// report straight on the privacy section. Shown exactly once per install
// (HistoryOnboarded is set and saved when the banner is posted, not when it
// is clicked). The banner itself is ambient: no event is recorded for
// showing it; the click is a KindStatsView like any report opening.
func (a *App) onboardHistory() {
	if a.cfgSnapshot().HistoryOnboarded {
		return
	}
	a.cfgMu.Lock()
	a.cfg.HistoryOnboarded = true
	a.cfgMu.Unlock()
	a.save()
	if a.notif == nil {
		return
	}
	cfg := a.cfgSnapshot()
	a.notif.NotifyAction(
		"Historique d'écoute activé",
		"Titres joués et actions sont notés localement (history.jsonl, events.jsonl). Rien ne quitte la machine. Pour tout effacer ou désactiver : Réglages · Historique d'écoute.",
		"", cfg.NotifTimeoutMs,
		"Voir le rapport",
		func() {
			a.rec.Record(events.Event{Kind: events.KindStatsView, Station: a.currentStation().Key})
			a.viewStatsAt("fin")
		},
	)
}

// openDataDir opens the data folder (events.jsonl, history.jsonl) in the file
// manager. file:// on a directory is handled by xdg-open (nautilus etc.).
func (a *App) openDataDir() {
	dir, err := events.DataDir()
	if err != nil {
		log.Printf("ui: data dir: %v", err)
		return
	}
	open.URL("file://" + dir)
}

// clearHistoryConfirm deletes the local listening logs with a two-click
// confirmation (a tray menu has no dialog). First click arms and relabels; a
// second click within a short window deletes. One entry covers both files:
// history.jsonl and events.jsonl share the single History setting, so they
// share the erase. Nothing is recorded afterwards: a toggle event right after
// the wipe would resurrect events.jsonl behind a "cleared" notice.
func (a *App) clearHistoryConfirm() {
	a.mu.Lock()
	armed := a.histClearArmed
	a.histClearArmed = !armed // arm on first click, disarm on the confirming click
	a.mu.Unlock()

	if !armed {
		a.mHistClear.SetTitle("Confirmer l'effacement ?")
		go func() {
			time.Sleep(5 * time.Second)
			a.mu.Lock()
			still := a.histClearArmed
			a.histClearArmed = false
			a.mu.Unlock()
			if still {
				a.mHistClear.SetTitle("Effacer l'historique…")
			}
		}()
		return
	}

	a.mHistClear.SetTitle("Effacer l'historique…")
	a.clearHistoryData()
}

// clearHistoryData is the CONFIRMED "Effacer l'historique" action: it deletes
// both listening logs, events.jsonl and history.jsonl (prefs.jsonl keeps its
// own entry and its own consent). Called by the menu's two-click confirm.
func (a *App) clearHistoryData() {
	if err := a.rec.Clear(); err != nil {
		log.Printf("ui: history clear: %v", err)
		return
	}
	if err := histlog.Clear(a.historyPath()); err != nil {
		log.Printf("ui: history clear: %v", err)
		return
	}
	if a.notif != nil {
		a.notif.Notify("Historique effacé", "Les journaux history.jsonl et events.jsonl ont été supprimés.", "", a.cfgSnapshot().NotifTimeoutMs)
	}
}

// historyPath resolves the histlog path once (best-effort), mirroring
// appendHistFile. On failure it returns the plain default so a clear attempt
// still tries the standard location.
func (a *App) historyPath() string {
	if a.histPath == "" {
		p, err := histlog.DefaultPath()
		if err != nil {
			log.Printf("ui: history file path: %v", err)
			return ""
		}
		a.histPath = p
	}
	return a.histPath
}

// clearPrefsConfirm deletes prefs.jsonl (the taste verdicts) with the same
// two-click confirmation as clearHistoryConfirm: first click arms and relabels, a
// second click within a short window deletes. It removes only prefs.jsonl,
// never events.jsonl or history.jsonl. The KindPrefsClear behaviour event is
// recorded at source on the confirming click only (not on the arming click, so
// a click the user backs out of logs nothing); it lands in events.jsonl, a
// different file, so it never resurrects the taste log we just deleted.
func (a *App) clearPrefsConfirm() {
	a.mu.Lock()
	armed := a.prefsClearArmed
	a.prefsClearArmed = !armed // arm on first click, disarm on the confirming click
	a.mu.Unlock()

	if !armed {
		a.mPrefsClear.SetTitle("Confirmer l'effacement ?")
		go func() {
			time.Sleep(5 * time.Second)
			a.mu.Lock()
			still := a.prefsClearArmed
			a.prefsClearArmed = false
			a.mu.Unlock()
			if still {
				a.mPrefsClear.SetTitle("Effacer mes goûts…")
			}
		}()
		return
	}

	a.mPrefsClear.SetTitle("Effacer mes goûts…")
	a.clearPrefsData()
}

// clearPrefsData is the CONFIRMED "Effacer mes goûts" action: it deletes only
// prefs.jsonl, never events.jsonl or history.jsonl, and records the single
// KindPrefsClear behaviour event at source (into events.jsonl, a different
// file, so it never resurrects the taste log just deleted). Called by the
// menu's two-click confirm.
func (a *App) clearPrefsData() {
	if a.prefsPath == "" {
		p, err := prefs.DefaultPath()
		if err != nil {
			log.Printf("ui: prefs path: %v", err)
			return
		}
		a.prefsPath = p
	}
	if err := prefs.Clear(a.prefsPath); err != nil {
		log.Printf("ui: prefs clear: %v", err)
		return
	}
	a.rec.Record(events.Event{Kind: events.KindPrefsClear, Station: a.currentStation().Key})
	// The like/dislike menu items carry no cached verdict state (they only toggle
	// enabled once a track is known), so there is nothing on them to reset after
	// a delete. They stay enabled: you can still record a fresh verdict.
	if a.cfgSnapshot().Notifications && a.notif != nil {
		a.notif.Notify("Goûts effacés", "Le journal prefs.jsonl a été supprimé.", "", a.cfgSnapshot().NotifTimeoutMs)
	}
}

// --- restart & updates ---

// restart relaunches the app so a freshly installed binary takes over. It
// starts a detached helper that waits for this instance to exit (freeing the
// MPRIS single-instance name and mpv) then execs the current executable path,
// picking up whatever `make install` last wrote there.
func (a *App) restart() {
	exe, err := os.Executable()
	if err != nil {
		log.Printf("ui: restart: cannot resolve executable: %v", err)
		return
	}
	cmd := relaunchCmd(exe)
	cmd.Env = os.Environ()
	if err := cmd.Start(); err != nil {
		log.Printf("ui: restart: relaunch failed: %v", err)
		return
	}
	quitApp() // clean teardown: records app_stop, closes mpv and D-Bus
}

// checkUpdates runs an on-demand update check off the UI goroutine.
func (a *App) checkUpdates() { go a.runUpdateCheck(false) }

// runUpdateCheck queries GitHub Releases and notifies the result. On an
// explicit check it always reports (and opens the release page when newer); on
// the startup check it stays quiet unless a newer release actually exists, and
// never steals focus with a browser tab.
func (a *App) runUpdateCheck(startup bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	res, err := update.Check(ctx, version.String())
	if err != nil {
		log.Printf("ui: update check: %v", err)
		if !startup {
			a.notifyUpdate("Vérification impossible", "Impossible de contacter GitHub pour le moment.")
		}
		return
	}
	switch {
	case res.Newer:
		a.notifyUpdate("Mise à jour disponible", fmt.Sprintf("%s est disponible (vous avez %s).", res.Latest, res.Current))
		if !startup {
			open.URL(res.URL)
		}
	case res.Dev:
		if !startup {
			a.notifyUpdate("Build de développement", fmt.Sprintf("Version %s. Dernière release : %s. Mettez à jour avec git pull puis make install.", res.Current, res.Latest))
			open.URL(res.URL)
		}
	default:
		if !startup {
			a.notifyUpdate("À jour", fmt.Sprintf("Vous utilisez la dernière version (%s).", res.Current))
		}
	}
}

func (a *App) notifyUpdate(summary, body string) {
	if a.notif != nil {
		a.notif.Notify(summary, body, "", a.cfgSnapshot().NotifTimeoutMs)
		return
	}
	log.Printf("ui: update: %s - %s", summary, body)
}

func (a *App) toggleUpdateStartup() {
	a.cfgMu.Lock()
	a.cfg.UpdateStartup = !a.cfg.UpdateStartup
	on := a.cfg.UpdateStartup
	a.cfgMu.Unlock()
	if on {
		a.mUpdateStartup.Check()
	} else {
		a.mUpdateStartup.Uncheck()
	}
	a.rec.Record(events.Event{Kind: events.KindUpdateStartup, Value: b2i(on)})
	a.save()
}

func (a *App) openNow() {
	a.mu.Lock()
	np := a.now
	a.mu.Unlock()
	a.openTrack(np)
}

func (a *App) openHistory(i int) {
	a.mu.Lock()
	var np metadata.NowPlaying
	if i < len(a.history) {
		np = a.history[i]
	}
	a.mu.Unlock()
	a.openTrack(np)
}

// openTrack opens the primary link for a track: the artist's Wikipedia
// article, resolved via opensearch on fr.wp then en.wp, falling back to the
// fr.wp search page (never a dead end). Resolution uses the cleaned primary
// artist (highlightedArtists or the credit cut at the first separator) and
// runs in a goroutine so the menu never blocks on the network. DuckDuckGo is
// the fallback when no artist is known at all. The metadata Link (often Apple
// Music) stays available as the secondary "Voir…" item.
func (a *App) openTrack(np metadata.NowPlaying) {
	if np.Empty() {
		return
	}
	artist := np.PrimaryArtist
	if artist == "" {
		artist = np.Artist
	}
	if artist == "" {
		open.URL(open.Search(np.Title))
		return
	}
	go func() {
		open.URL(a.wiki.ArtistURL(context.Background(), artist))
	}()
}

// openNowLink opens the current track's Radio France music link, if any.
func (a *App) openNowLink() {
	a.mu.Lock()
	link := a.now.Link
	a.mu.Unlock()
	open.URL(link)
}

func (a *App) applyIcon() { a.setIcon(icon.Rest(false, color.NRGBA{})) }

// applyIconState paints the frozen bars glyph. While playing it carries the
// current station's legible brand tint, so the FIP colors stay on the tray
// even when the animated icon is off; paused/stopped falls back to neutral
// theme ink (color only while music plays, matching the animator's fade-out).
func (a *App) applyIconState(paused bool) {
	var tint color.NRGBA
	if !paused {
		tint = icon.Legible(a.currentStation().Color, icon.PanelIsDark())
	}
	a.setIcon(icon.Rest(paused, tint))
}

// repaintIconState re-paints the tray glyph after a change that alters its
// pixels without touching playback: the panel flipping dark or light (the
// Auto appearance). The animator gets a repaint nudge while playing (the
// (heights, tint) tuple alone can no longer tell whether the halo is
// current); the static glyph re-inks in place otherwise.
func (a *App) repaintIconState() {
	if a.anim.willRun() && a.player.IsPlaying() {
		a.anim.repaint()
		return
	}
	a.applyIconState(!a.player.IsPlaying())
}

// setIcon is the single chokepoint for the tray icon. It (1) refuses empty
// bytes, which would register a null pixmap on the StatusNotifierItem and trip
// GNOME's cogl "data != NULL" assertion, and (2) skips a push when the bytes
// are identical to the last set, so the static-icon path and the animator (two
// goroutines) never churn the SNI with a redundant redraw. The icon library
// never returns nil in practice; the guard is defence against a future
// regression handing us an empty asset.
func (a *App) setIcon(b []byte) {
	if len(b) == 0 {
		log.Printf("ui: refusing to set an empty tray icon (would register a null pixmap)")
		return
	}
	a.iconMu.Lock()
	if bytes.Equal(b, a.lastIcon) {
		a.iconMu.Unlock()
		return
	}
	// Copy so a caller reusing its buffer cannot mutate our dedupe baseline.
	a.lastIcon = append(a.lastIcon[:0:0], b...)
	a.iconMu.Unlock()
	setTrayIcon(b)
}

func (a *App) save() {
	// Snapshot under cfgMu: Save marshals the whole struct, and a toggle
	// flipping a field mid-marshal would tear the JSON.
	a.cfgMu.RLock()
	err := a.cfg.Save()
	a.cfgMu.RUnlock()
	if err != nil {
		log.Printf("ui: save config: %v", err)
	}
}

// publishNowPlaying pushes the current track to the OS media surface (Now
// Playing on macOS; a no-op elsewhere, where MPRIS is that surface). Called
// from the metadata chokepoint, so every source of a track change lands here.
func (a *App) publishNowPlaying(np metadata.NowPlaying) {
	nowplay.SetTrack(nowplay.Info{
		Title:  np.Title,
		Artist: np.Artist,
		Album:  np.Album,
	})
}

// --- mpris.Controller ---

// Play resumes playback (rejoins live). While casting, an external play
// (media key, playerctl, `fip play`) brings the music back to this machine,
// like the menu's play button: local audio must never double the speaker's.
func (a *App) Play() {
	if a.castSession() != nil {
		a.stopCasting(true)
		return
	}
	a.cancelPendingDial() // play here: a dial in flight must not answer later
	a.player.Play(a.currentStation().StreamURL(a.quality()))
	a.setPlayingUI(true)
}

// Pause stops playback (full stop for live radio). A dial in flight is
// cancelled too: silence requested now must not be undone by a receiver
// answering ten seconds later.
func (a *App) Pause() {
	a.cancelPendingDial()
	a.player.Stop()
	a.setPlayingUI(false)
}

// Toggle flips play/pause.
func (a *App) Toggle() { a.togglePlay() }
