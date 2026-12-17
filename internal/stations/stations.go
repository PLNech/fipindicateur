// Package stations lists the FIP webradios and builds their stream URLs.
package stations

import "fmt"

// Quality selects the icecast stream bitrate/codec.
type Quality struct {
	Name string // "midfi" or "hifi"
	Ext  string // "mp3" or "aac"
}

var (
	// Midfi is the default 128k MP3 stream.
	Midfi = Quality{Name: "midfi", Ext: "mp3"}
	// Hifi is the opt-in 192k AAC stream.
	Hifi = Quality{Name: "hifi", Ext: "aac"}
)

// Station is a single FIP webradio.
type Station struct {
	Key     string // stable internal key, persisted in config
	Slug    string // icecast slug, e.g. "fiprock"
	Display string // French display name with accents
	MetaID  int    // livemeta pull id, 0 if unknown (ICY fallback only)
	Color   string // official webradio brand color, hex
}

// StreamURL returns the icecast stream URL for the given quality.
func (s Station) StreamURL(q Quality) string {
	return fmt.Sprintf("https://icecast.radiofrance.fr/%s-%s.%s?id=radiofrance", s.Slug, q.Name, q.Ext)
}

// All is the ordered list of 13 FIP webradios.
// MetaID sources: fip=7, rock=64, jazz=65, groove=66, world=69,
// nouveautes=70, reggae=71, electro=74, metal=77. The four with id 0
// (hiphop, sacrefrancais, pop, cultes) have no known livemeta id and
// rely on the ICY metadata fallback.
// Color sources: radiofrance.fr per-webradio CSS design tokens
// (--webradio-fix-fip-*, fetched 2026-07-10). Hip-Hop and Metal share the
// same official color; Cultes is defined upstream as the CSS keyword "gold".
var All = []Station{
	{Key: "fip", Slug: "fip", Display: "FIP", MetaID: 7, Color: "#e2007a"},
	{Key: "rock", Slug: "fiprock", Display: "Rock", MetaID: 64, Color: "#f93446"},
	{Key: "jazz", Slug: "fipjazz", Display: "Jazz", MetaID: 65, Color: "#13898d"},
	{Key: "groove", Slug: "fipgroove", Display: "Groove", MetaID: 66, Color: "#8664ee"},
	{Key: "world", Slug: "fipworld", Display: "Monde", MetaID: 69, Color: "#efa439"},
	{Key: "nouveautes", Slug: "fipnouveautes", Display: "Nouveautés", MetaID: 70, Color: "#357ded"},
	{Key: "reggae", Slug: "fipreggae", Display: "Reggae", MetaID: 71, Color: "#477442"},
	{Key: "electro", Slug: "fipelectro", Display: "Electro", MetaID: 74, Color: "#00d3ff"},
	{Key: "hiphop", Slug: "fiphiphop", Display: "Hip-Hop", MetaID: 0, Color: "#504274"},
	{Key: "metal", Slug: "fipmetal", Display: "Metal", MetaID: 77, Color: "#504274"},
	{Key: "sacrefrancais", Slug: "fipsacrefrancais", Display: "Sacré français !", MetaID: 0, Color: "#00008f"},
	{Key: "pop", Slug: "fippop", Display: "Pop", MetaID: 0, Color: "#25d362"},
	{Key: "cultes", Slug: "fipcultes", Display: "Cultes", MetaID: 0, Color: "#ffd700"},
}

// wheelOrder is the zap cycle as an editorial circle: genres chained by
// musical affinity in adjacent pairs (guitar, electric beats, Caribbean and
// Africa, black-music roots, current pop, French repertoire), with FIP at
// the seam where the two halves meet. Each adjacency narrates itself:
// Metal-Electro (the loud electric extremes), Hip-Hop-Reggae (sound systems,
// dancehall), Monde-Jazz (planetary improvisation), Groove-Pop (soul inside
// pop), Nouveautes-Sacre francais (today's French scene), Cultes-FIP (the
// house repertoire of film music and standards). All stays the canonical
// catalogue order (MetaIDs, colours, storage); the wheel only shapes
// navigation. Future refinement: re-fit the neighbourhood from observed
// station_change transitions (internal/stats) once enough sessions are logged.
var wheelOrder = []string{
	"fip", "rock", "metal", "electro", "hiphop", "reggae", "world",
	"jazz", "groove", "pop", "nouveautes", "sacrefrancais", "cultes",
}

// Wheel returns the stations in circular zap order (see wheelOrder). The
// result is a fresh slice; callers may iterate and index into it freely.
func Wheel() []Station {
	out := make([]Station, 0, len(wheelOrder))
	for _, k := range wheelOrder {
		out = append(out, ByKey(k))
	}
	return out
}

// HasLivemeta reports whether the station publishes its track on livemeta.
// The ones that do not never deliver a title (see metadata/icy.go).
func (s Station) HasLivemeta() bool { return s.MetaID != 0 }

// ByKey returns the station with the given key, or the default (fip) if not found.
func ByKey(key string) Station {
	for _, s := range All {
		if s.Key == key {
			return s
		}
	}
	return All[0]
}

// Exists reports whether a station with the given key is known. Unlike ByKey
// (which falls back to fip), this distinguishes a valid key from an unknown one,
// so callers can reject an invalid selection instead of silently tuning fip.
func Exists(key string) bool {
	for _, s := range All {
		if s.Key == key {
			return true
		}
	}
	return false
}

// Keys returns the station keys in display order.
func Keys() []string {
	keys := make([]string, len(All))
	for i, s := range All {
		keys[i] = s.Key
	}
	return keys
}
