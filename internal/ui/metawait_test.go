package ui

import (
	"testing"
	"time"

	"github.com/PLNech/fipindicateur/internal/stations"
)

// skeleton is what the card reads: the metadata wait window is open.
func skeleton(a *App) bool { return time.Now().Before(a.metaWaitUntil) }

// The skeleton is a promise that metadata is coming: only a station with a
// livemeta id can keep it. Zapping from one (window open) to one without
// (Cultes) must close the window, not inherit it.
func TestSkeletonOnlyForStationsThatSendMetadata(t *testing.T) {
	jazz, cultes := stations.ByKey("jazz"), stations.ByKey("cultes")
	if jazz.Key != "jazz" || cultes.Key != "cultes" || !jazz.HasLivemeta() || cultes.HasLivemeta() {
		t.Fatal("fixture drifted: want jazz with livemeta, cultes without")
	}
	a := &App{}

	a.awaitMeta(jazz)
	if !skeleton(a) {
		t.Fatal("jazz, nothing known yet: want the skeleton")
	}

	a.awaitMeta(cultes)
	if skeleton(a) {
		t.Fatal("cultes never sends metadata: want the station name, not a skeleton")
	}
}

// A wait that gets no answer must not leave the tray promising a track: once
// it lapses, the label drops "…" for the bare station name. A timer whose
// wait was replaced (a later zap, or metadata landing) must stay silent.
func TestMetaWaitLapseRestoresStationLabel(t *testing.T) {
	jazz := stations.ByKey("jazz")
	var pushed []string
	a := &App{}
	a.nowThrottle = newThrottle(0, func(v string) { pushed = append(pushed, v) })

	a.awaitMeta(jazz)
	stale := a.metaWaitUntil
	a.awaitMeta(jazz) // a second zap here replaces the window
	a.metaWaitLapsed(jazz.Display, stale)
	if len(pushed) != 0 || !skeleton(a) {
		t.Fatalf("replaced timer acted: pushed %q, skeleton %v", pushed, skeleton(a))
	}

	a.metaWaitLapsed(jazz.Display, a.metaWaitUntil)
	if len(pushed) != 1 || pushed[0] != jazz.Display || skeleton(a) {
		t.Fatalf("lapsed wait pushed %q (skeleton %v), want [%q] and no skeleton", pushed, skeleton(a), jazz.Display)
	}
	a.mu.Lock()
	a.endMetaWaitLocked() // stop the live timer before the test ends
	a.mu.Unlock()
}
