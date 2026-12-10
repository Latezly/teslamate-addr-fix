package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// lookupFake serves /lookup and /reverse with names in the requested language.
type lookupFake struct {
	mu       sync.Mutex
	lookups  [][]string // osm ids per /lookup request
	reverses int
	langs    []string
	gone     map[string]bool   // osmKey -> not returned by /lookup
	noName   map[string]bool   // osmKey -> place without name, road or house number
	coordTo  map[string]string // reverse: coordinate key -> osmKey answered
	status   int
}

func newLookupFake() *lookupFake {
	return &lookupFake{gone: map[string]bool{}, coordTo: map[string]string{}, noName: map[string]bool{}}
}

func placeJSON(osmType string, osmID int64, lang string) map[string]interface{} {
	return map[string]interface{}{
		"place_id":     osmID,
		"lat":          "10.5200000",
		"lon":          "20.3600000",
		"osm_type":     osmType,
		"osm_id":       osmID,
		"name":         fmt.Sprintf("%s Place %d", lang, osmID),
		"display_name": fmt.Sprintf("%s Place %d, %s Road, %s City", lang, osmID, lang, lang),
		"address": map[string]string{
			"road": lang + " Road", "city": lang + " City", "country": lang + " Country", "postcode": "999999",
		},
	}
}

// place answers like placeJSON, or like Nominatim for an unnamed object:
// no name, no road, display_name starting at the enclosing area.
func (f *lookupFake) place(osmType string, osmID int64, lang string) map[string]interface{} {
	if !f.noName[osmKey(osmType, osmID)] {
		return placeJSON(osmType, osmID, lang)
	}
	return map[string]interface{}{
		"place_id": osmID, "osm_type": osmType, "osm_id": osmID, "lat": "10.5200000", "lon": "20.3600000",
		"name":         "",
		"display_name": fmt.Sprintf("%s Hamlet %d, %s Town, %s City, %s Country", lang, osmID, lang, lang, lang),
		"address": map[string]string{
			"suburb": fmt.Sprintf("%s Hamlet %d", lang, osmID), "town": lang + " Town", "city": lang + " City", "country": lang + " Country",
		},
	}
}

func (f *lookupFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	lang := q.Get("accept-language")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.langs = append(f.langs, lang)
	if f.status != 0 {
		w.WriteHeader(f.status)
		return
	}
	switch r.URL.Path {
	case "/lookup":
		ids := strings.Split(q.Get("osm_ids"), ",")
		f.lookups = append(f.lookups, ids)
		out := []interface{}{}
		for _, id := range ids {
			osmType := map[byte]string{'N': "node", 'W': "way", 'R': "relation"}[id[0]]
			n, _ := strconv.ParseInt(id[1:], 10, 64)
			if f.gone[osmKey(osmType, n)] {
				continue
			}
			out = append(out, f.place(osmType, n, lang))
		}
		json.NewEncoder(w).Encode(out)
	case "/reverse":
		f.reverses++
		lat, _ := strconv.ParseFloat(q.Get("lat"), 64)
		lon, _ := strconv.ParseFloat(q.Get("lon"), 64)
		target, ok := f.coordTo[key(lat, lon)]
		if !ok {
			fmt.Fprint(w, `{"error":"Unable to geocode"}`)
			return
		}
		parts := strings.SplitN(target, "/", 2)
		n, _ := strconv.ParseInt(parts[1], 10, 64)
		json.NewEncoder(w).Encode(f.place(parts[0], n, lang))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func setupRetranslate(t *testing.T, lang string) *lookupFake {
	t.Helper()
	setupDB(t)
	f := newLookupFake()
	startFakeNominatim(t, &fakeNominatim{handler: f.ServeHTTP})
	old := osmLanguage
	osmLanguage = lang
	t.Cleanup(func() { osmLanguage = old })
	return f
}

// insertAddress stores an English address as TeslaMate would have.
func insertAddress(t *testing.T, osmType string, osmID int64, lat, lon float64) int64 {
	t.Helper()
	var id int64
	err := psql.Raw(`INSERT INTO addresses (display_name, latitude, longitude, name, road, city, house_number, postcode,
			raw, inserted_at, updated_at, osm_id, osm_type)
		VALUES (?, ?, ?, ?, 'en Road', 'en City', '7', '000000', '{"keep":"me"}', '2020-01-01', '2020-01-01', ?, ?) RETURNING id`,
		fmt.Sprintf("en Place %d, en Road, en City", osmID), lat, lon, fmt.Sprintf("en Place %d", osmID), osmID, osmType).
		Scan(&id).Error
	if err != nil {
		t.Fatal(err)
	}
	return id
}

type addrRow struct {
	DisplayName string
	Name        *string
	Road        *string
	City        *string
	Country     *string
	HouseNumber *string
	Postcode    *string
	Raw         string
	UpdatedAt   time.Time
}

func getAddress(t *testing.T, id int64) addrRow {
	t.Helper()
	var a addrRow
	err := psql.Raw(`SELECT display_name, name, road, city, country, house_number, postcode, raw::text AS raw, updated_at
		FROM addresses WHERE id = ?`, id).Scan(&a).Error
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func str(p *string) string {
	if p == nil {
		return "<nil>"
	}
	return *p
}

func TestRetranslateUpdatesInBatches(t *testing.T) {
	f := setupRetranslate(t, "zh")
	types := []string{"node", "way", "relation"}
	var ids []int64
	for i := 0; i < 120; i++ {
		ids = append(ids, insertAddress(t, types[i%3], int64(1000+i), 31, 121))
	}
	// TeslaMate's placeholder for places it could not geocode: nothing to look up.
	mustExec(t, `INSERT INTO addresses (display_name, latitude, longitude, raw, inserted_at, updated_at, osm_id, osm_type)
		VALUES ('Unknown', 0, 0, '{}', now(), now(), 0, 'unknown')`)

	st, err := retranslateAddresses(false, false)
	if err != nil {
		t.Fatal(err)
	}
	if st.Total != 121 || st.Updated != 120 || st.Skipped != 1 || st.Failed != 0 {
		t.Fatalf("stats: %v", st)
	}
	if len(f.lookups) != 3 || len(f.lookups[0]) != 50 || len(f.lookups[1]) != 50 || len(f.lookups[2]) != 20 {
		t.Fatalf("want lookups of 50/50/20 ids, got %d requests", len(f.lookups))
	}
	if f.lookups[0][0] != "N1000" || f.lookups[0][1] != "W1001" || f.lookups[0][2] != "R1002" {
		t.Errorf("osm ids sent as %v", f.lookups[0][:3])
	}
	for _, l := range f.langs {
		if l != "zh" {
			t.Fatalf("request sent with accept-language %q", l)
		}
	}

	a := getAddress(t, ids[1])
	if a.DisplayName != "zh Place 1001, zh Road, zh City" || str(a.Name) != "zh Place 1001" ||
		str(a.Road) != "zh Road" || str(a.City) != "zh City" || str(a.Country) != "zh Country" {
		t.Errorf("not translated: %+v / name=%s road=%s city=%s", a, str(a.Name), str(a.Road), str(a.City))
	}
	// Language-neutral columns and raw are left as they were.
	if str(a.HouseNumber) != "7" || str(a.Postcode) != "000000" || !strings.Contains(a.Raw, `"keep"`) {
		t.Errorf("untranslated columns changed: house=%s postcode=%s raw=%s", str(a.HouseNumber), str(a.Postcode), a.Raw)
	}
	if a.UpdatedAt.Year() == 2020 {
		t.Error("updated_at not bumped")
	}
}

func TestRetranslateDryRunWritesNothing(t *testing.T) {
	setupRetranslate(t, "zh")
	id := insertAddress(t, "way", 1, 31, 121)
	before := getAddress(t, id)

	st, err := retranslateAddresses(true, false)
	if err != nil {
		t.Fatal(err)
	}
	if st.Updated != 1 {
		t.Fatalf("dry run should report 1 change, got %v", st)
	}
	if after := getAddress(t, id); !reflect.DeepEqual(after, before) {
		t.Fatalf("dry run changed the row:\n%+v\n%+v", before, after)
	}
}

// A second run in the same language finds nothing to change.
func TestRetranslateTwiceIsNoop(t *testing.T) {
	setupRetranslate(t, "zh")
	id := insertAddress(t, "way", 1, 31, 121)
	if _, err := retranslateAddresses(false, false); err != nil {
		t.Fatal(err)
	}
	first := getAddress(t, id)

	st, err := retranslateAddresses(false, false)
	if err != nil {
		t.Fatal(err)
	}
	if st.Updated != 0 || st.Unchanged != 1 {
		t.Fatalf("second run: %v", st)
	}
	if again := getAddress(t, id); !again.UpdatedAt.Equal(first.UpdatedAt) {
		t.Error("unchanged row was written again")
	}
}

// An address missing from /lookup is reverse-geocoded and only updated when
// that still yields the same OSM object.
func TestRetranslateFallsBackToReverse(t *testing.T) {
	f := setupRetranslate(t, "zh")
	same := insertAddress(t, "way", 1, 31.1, 121.1)
	moved := insertAddress(t, "node", 2, 31.2, 121.2)
	f.gone[osmKey("way", 1)] = true
	f.gone[osmKey("node", 2)] = true
	f.coordTo[key(31.1, 121.1)] = osmKey("way", 1)
	f.coordTo[key(31.2, 121.2)] = osmKey("way", 77) // now a different object

	st, err := retranslateAddresses(false, false)
	if err != nil {
		t.Fatal(err)
	}
	if st.Updated != 1 || st.Skipped != 1 || f.reverses != 2 {
		t.Fatalf("stats %v, reverses %d", st, f.reverses)
	}
	if a := getAddress(t, same); !strings.HasPrefix(a.DisplayName, "zh ") {
		t.Errorf("same object not translated: %q", a.DisplayName)
	}
	if a := getAddress(t, moved); !strings.HasPrefix(a.DisplayName, "en ") {
		t.Errorf("changed object was overwritten: %q", a.DisplayName)
	}
}

func TestRetranslateStopsWhenRefused(t *testing.T) {
	f := setupRetranslate(t, "zh")
	for i := 0; i < 60; i++ {
		insertAddress(t, "way", int64(i+1), 31, 121)
	}
	f.status = http.StatusTooManyRequests

	_, err := retranslateAddresses(false, false)
	if !errors.Is(err, errOSMRefused) {
		t.Fatalf("want errOSMRefused, got %v", err)
	}
	if len(f.langs) != 1 {
		t.Fatalf("want 1 request before stopping, got %d", len(f.langs))
	}
}

func TestRetranslateNeedsLanguage(t *testing.T) {
	f := setupRetranslate(t, "")
	insertAddress(t, "way", 1, 31, 121)
	if _, err := retranslateAddresses(false, false); err == nil {
		t.Fatal("want an error without a language")
	}
	if len(f.langs) != 0 {
		t.Fatal("requests were sent without a language")
	}
}

type osmRow struct {
	OsmType   string
	OsmID     int64
	Latitude  float64
	Longitude float64
}

func getOsm(t *testing.T, id int64) osmRow {
	t.Helper()
	var r osmRow
	if err := psql.Raw(`SELECT osm_type, osm_id, latitude, longitude FROM addresses WHERE id = ?`, id).Scan(&r).Error; err != nil {
		t.Fatal(err)
	}
	return r
}

// With relink, an address whose OSM object was replaced is pointed at the
// new object; drives keep referencing the same address row.
func TestRetranslateRelink(t *testing.T) {
	f := setupRetranslate(t, "zh")
	keep := insertAddress(t, "way", 1, 31.1, 121.1)
	moved := insertAddress(t, "way", 2, 31.2, 121.2)
	f.gone[osmKey("way", 2)] = true
	f.coordTo[key(31.2, 121.2)] = osmKey("way", 77)
	drive := insertDrive(t, insertPosition(t, 31.2, 121.2), insertPosition(t, 31.1, 121.1))
	mustExec(t, `UPDATE drives SET start_address_id = ?, end_address_id = ? WHERE id = ?`, moved, keep, drive)

	st, err := retranslateAddresses(false, true)
	if err != nil {
		t.Fatal(err)
	}
	// keep is translated, moved is relinked
	if st.Relinked != 1 || st.Updated != 2 || st.Skipped != 0 {
		t.Fatalf("stats: %v", st)
	}
	if o := getOsm(t, moved); o.OsmType != "way" || o.OsmID != 77 || o.Latitude != 10.52 || o.Longitude != 20.36 {
		t.Fatalf("not relinked: %+v", o)
	}
	a := getAddress(t, moved)
	if a.DisplayName != "zh Place 77, zh Road, zh City" || str(a.Name) != "zh Place 77" || str(a.Postcode) != "999999" ||
		!strings.Contains(a.Raw, `"osm_id": 77`) {
		t.Errorf("fields not rewritten from the new object: %+v name=%s postcode=%s", a, str(a.Name), str(a.Postcode))
	}
	if got := getDrive(t, drive); got.StartAddressID == nil || *got.StartAddressID != moved {
		t.Errorf("drive no longer points at the same address row: %+v", got)
	}

	// Rerun: the row now is the new object and is simply unchanged.
	st, err = retranslateAddresses(false, true)
	if err != nil {
		t.Fatal(err)
	}
	if st.Relinked != 0 || st.Updated != 0 || st.Unchanged != 2 {
		t.Fatalf("second run: %v", st)
	}
}

// If the new object is already stored as another address, relinking would
// create a second row for it, so the address is skipped.
func TestRetranslateRelinkSkipsKnownObject(t *testing.T) {
	f := setupRetranslate(t, "zh")
	moved := insertAddress(t, "way", 2, 31.2, 121.2)
	insertAddress(t, "way", 77, 10.52, 20.36)
	f.gone[osmKey("way", 2)] = true
	f.coordTo[key(31.2, 121.2)] = osmKey("way", 77)
	before := getAddress(t, moved)

	st, err := retranslateAddresses(false, true)
	if err != nil {
		t.Fatal(err)
	}
	if st.Relinked != 0 || st.Skipped != 1 {
		t.Fatalf("stats: %v", st)
	}
	if o := getOsm(t, moved); o.OsmID != 2 {
		t.Fatalf("relinked onto an object that already has an address: %+v", o)
	}
	if after := getAddress(t, moved); !reflect.DeepEqual(after, before) {
		t.Fatal("skipped row was modified")
	}
}

func TestRetranslateRelinkDryRun(t *testing.T) {
	f := setupRetranslate(t, "zh")
	moved := insertAddress(t, "way", 2, 31.2, 121.2)
	f.gone[osmKey("way", 2)] = true
	f.coordTo[key(31.2, 121.2)] = osmKey("way", 77)

	st, err := retranslateAddresses(true, true)
	if err != nil {
		t.Fatal(err)
	}
	if st.Relinked != 1 {
		t.Fatalf("dry run should report the relink: %v", st)
	}
	if o := getOsm(t, moved); o.OsmID != 2 {
		t.Fatalf("dry run wrote the relink: %+v", o)
	}
}

func TestFieldChanges(t *testing.T) {
	a := &storedAddress{
		DisplayName: "示例路, 示例镇, 示例区, 示例市, 000000, 示例国",
		Name:        nullString("Example Road"),
		Road:        nullString("Example Road"),
		City:        nullString("示例区"),
		County:      nullString("old county"),
	}
	f := addressFields{
		DisplayName: a.DisplayName,
		Name:        nullString("示例路"),
		Road:        nullString("示例路"),
		City:        nullString("示例区"),
	}
	got := fieldChanges(a, f)
	want := []string{`name "Example Road" -> "示例路"`, `road "Example Road" -> "示例路"`, `county "old county" -> NULL`}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %q\nwant %q", got, want)
	}
	if !a.differsFrom(f) {
		t.Error("differsFrom must agree with fieldChanges")
	}
	f.Name, f.Road, f.County = a.Name, a.Road, a.County
	if c := fieldChanges(a, f); len(c) != 0 || a.differsFrom(f) {
		t.Errorf("identical fields reported as changes: %q", c)
	}
}

// The log names the fields that change, so a row whose display_name is
// already translated but whose name/road is not does not look like a no-op.
func TestRetranslateLogsChangedFields(t *testing.T) {
	setupRetranslate(t, "zh")
	id := insertAddress(t, "way", 5, 31, 121)
	// display_name already as OSM answers in zh, name/road still English
	mustExec(t, `UPDATE addresses SET display_name = 'zh Place 5, zh Road, zh City', city = 'zh City', country = 'zh Country' WHERE id = ?`, id)

	var buf strings.Builder
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(io.Discard) })

	if _, err := retranslateAddresses(true, false); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if !strings.Contains(out, fmt.Sprintf(`address id=%d would change: name "en Place 5" -> "zh Place 5", road "en Road" -> "zh Road"`, id)) {
		t.Fatalf("log does not list the changed fields:\n%s", out)
	}
	if strings.Contains(out, "display_name") {
		t.Errorf("unchanged display_name reported:\n%s", out)
	}
}

func TestOSMTimeoutDefaults(t *testing.T) {
	cases := []struct {
		configured  int
		retranslate bool
		want        int
	}{
		{0, false, 5},   // daemon default
		{0, true, 30},   // batched lookups need longer, like TeslaMate's 30s
		{12, true, 12},  // explicit -timeout / OSM_TIMEOUT wins
		{12, false, 12}, // in both modes
	}
	for _, c := range cases {
		if got := osmTimeout(c.configured, c.retranslate); got != c.want {
			t.Errorf("osmTimeout(%d, %v) = %d, want %d", c.configured, c.retranslate, got, c.want)
		}
	}
}
