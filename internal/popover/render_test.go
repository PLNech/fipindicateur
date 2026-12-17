//go:build darwin && swiftui

package popover

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/PLNech/fipindicateur/internal/popover/fipui"
)

// AppKit draws on the process main thread only: pin it before the test
// runner starts, and run the tests from another goroutine.
func TestMain(m *testing.M) {
	runtime.LockOSThread()
	done := make(chan int, 1)
	go func() { done <- m.Run() }()
	for {
		select {
		case code := <-done:
			os.Exit(code)
		case fn := <-onMain:
			fn()
		}
	}
}

var onMain = make(chan func())

// TestRenderCard draws the card offscreen in both appearances. It is the way
// to look at a layout change without clicking: set FIPUI_RENDER_DIR to keep
// the PNGs, and FIPUI_RENDER_COVER to a picture for the sleeve.
func TestRenderCard(t *testing.T) {
	dir := os.Getenv("FIPUI_RENDER_DIR")
	if dir == "" {
		dir = t.TempDir()
	}
	snap := Snapshot{
		Playing: true, Station: "nouveautes",
		Stations: []Station{
			{"fip", "FIP", "#e2007a"}, {"rock", "Rock", "#b61f24"}, {"jazz", "Jazz", "#0d5c8c"},
			{"groove", "Groove", "#c8102e"}, {"monde", "Monde", "#2e8b57"}, {"nouveautes", "Nouveautés", "#f0a500"},
			{"sacre", "Sacré français", "#1f4e9c"}, {"electro", "Electro", "#5b2a86"}, {"metal", "Metal", "#333333"},
		},
		Title: "Mystery of Love", Artist: "Dorothy Ashby", Album: "Afro-Harping", Year: 1968, Label: "Cadet",
		Show: "Club Jazzafip", Cover: os.Getenv("FIPUI_RENDER_COVER"),
		Start: 1, End: 2, Volume: 62, Verdict: 1,
	}
	snap.Settings = Settings{
		HiFi: true, Crossfade: 4, Amp: 1, AudioDevice: "auto",
		AudioDevices:  []AudioDevice{{"auto", "Automatique"}, {"coreaudio/x", "Haut-parleurs MacBook Pro"}},
		Notifications: true, ShowNotifications: true, AnimatedIcon: true, History: true, Version: "v0.8.0",
	}
	for _, r := range []struct {
		view, name string
		dark       bool
		verdict    int
		state      string // "" a known track; else a metadata-wait state below
	}{
		{"card", "card-nuit.png", true, 0, ""}, {"card", "card-papier.png", false, 0, ""},
		{"card", "card-pasmoi-nuit.png", true, -1, ""},
		{"card", "card-chargement-nuit.png", true, 0, "loading"}, {"card", "card-chargement-papier.png", false, 0, "loading"},
		{"card", "card-pochette-attendue-nuit.png", true, 0, "cover-pending"}, {"card", "card-pochette-attendue-papier.png", false, 0, "cover-pending"},
		{"card", "card-sans-titrage-nuit.png", true, 0, "no-meta"}, {"card", "card-sans-titrage-papier.png", false, 0, "no-meta"},
		{"settings", "reglages-nuit.png", true, 0, ""}, {"settings", "reglages-papier.png", false, 0, ""},
		{"settings-appli", "reglages-appli-nuit.png", true, 0, ""},
		{"carton", "carton-nuit.png", true, 0, ""}, {"carton", "carton-papier.png", false, 0, ""},
		{"carton-zap", "carton-zap-nuit.png", true, 0, ""}, {"carton-up", "carton-up-papier.png", false, 0, ""},
		{"carton-down", "carton-down-nuit.png", true, 0, ""},
	} {
		name, dark, view := r.name, r.dark, r.view
		snap := snap
		if r.verdict != 0 {
			snap.Verdict = r.verdict
		}
		if r.state == "loading" || r.state == "no-meta" { // no track known yet
			snap.Title, snap.Artist, snap.Album, snap.Label, snap.Year = "", "", "", "", 0
			snap.Show, snap.Cover, snap.Start, snap.End = "", "", 0, 0
		}
		switch r.state {
		case "loading": // a zap to a station that will send its track
			snap.Loading, snap.Verdict = true, 0
		case "cover-pending": // the track landed, its cover is downloading
			snap.Cover, snap.CoverPending, snap.Verdict = "", true, 0
		case "no-meta": // a station that never sends metadata: its name stands in
			snap.Station, snap.Verdict = "sacre", 0
		}
		path := filepath.Join(dir, name)
		ok := make(chan bool, 1)
		onMain <- func() { ok <- fipui.DebugRender(view, path, snap.JSON(), dark) }
		if !<-ok {
			t.Fatalf("no render for %s", name)
		}
		if fi, err := os.Stat(path); err != nil || fi.Size() < 2000 {
			t.Fatalf("%s: empty render (%v)", name, err)
		}
	}
}
