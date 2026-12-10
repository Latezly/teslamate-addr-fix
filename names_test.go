package main

import (
	"database/sql"
	"strings"
	"testing"
)

func withFillNames(t *testing.T, on bool) {
	t.Helper()
	old := fillNames
	fillNames = on
	t.Cleanup(func() { fillNames = old })
}

func TestFallbackName(t *testing.T) {
	cases := []struct {
		f    addressFields
		want string
	}{
		// first part of display_name: the most specific label Nominatim has
		{addressFields{DisplayName: "示例村, 示例镇, 示例区, 示例市, 示例国", Neighbourhood: nullString("示例村"), City: nullString("示例区")}, "示例村"},
		{addressFields{DisplayName: "测试公路, 测试社区, 测试镇, 测试区, 示例市, 000000, 示例国", Neighbourhood: nullString("测试社区"), City: nullString("测试区")}, "测试公路"},
		{addressFields{DisplayName: "测试镇, 测试区, 示例市, 000000, 示例国", City: nullString("测试区")}, "测试镇"},
		// first part is just the city: fall back to the neighbourhood
		{addressFields{DisplayName: "示例区, 示例市, 示例国", Neighbourhood: nullString("示例社区"), City: nullString("示例区")}, "示例社区"},
		// nothing more specific than the city
		{addressFields{DisplayName: "示例区, 示例市, 示例国", City: nullString("示例区")}, ""},
		{addressFields{DisplayName: "Unknown"}, ""},
	}
	for _, c := range cases {
		if got := fallbackName(c.f); got.String != c.want || got.Valid != (c.want != "") {
			t.Errorf("fallbackName(%q) = %+v, want %q", c.f.DisplayName, got, c.want)
		}
	}
}

func TestChooseName(t *testing.T) {
	unnamed := addressFields{DisplayName: "示例村, 示例镇, 示例区", City: nullString("示例区")}
	onRoad := addressFields{DisplayName: "某路, 示例区", Road: nullString("某路"), City: nullString("示例区")}
	named := addressFields{Name: nullString("示例路"), DisplayName: "示例路, 示例区"}
	old := nullString("Pengzhen")
	none := sql.NullString{}

	cases := []struct {
		fill bool
		old  sql.NullString
		f    addressFields
		want sql.NullString
	}{
		{false, old, named, nullString("示例路")},   // OSM's name wins
		{true, old, named, nullString("示例路")},    // also with fill
		{false, old, unnamed, old},               // never cleared
		{true, old, unnamed, nullString("示例村")},  // fill: fallback in the new language
		{true, old, onRoad, old},                 // has a road: no fallback, still not cleared
		{false, none, unnamed, none},             // was NULL, no fill: stays NULL
		{true, none, unnamed, nullString("示例村")}, // was NULL, fill
		{true, none, onRoad, none},               // Grafana shows the road already
	}
	for i, c := range cases {
		withFillNames(t, c.fill)
		if got := chooseName(c.old, c.f); got != c.want {
			t.Errorf("case %d: chooseName = %+v, want %+v", i, got, c.want)
		}
	}
}

// Without -fill-names, -retranslate keeps an existing name when OSM has none.
func TestRetranslateNeverClearsName(t *testing.T) {
	f := setupRetranslate(t, "zh")
	withFillNames(t, false)
	id := insertAddress(t, "way", 9, 31, 121) // name "en Place 9"
	f.noName[osmKey("way", 9)] = true

	if _, err := retranslateAddresses(false, false); err != nil {
		t.Fatal(err)
	}
	if a := getAddress(t, id); str(a.Name) != "en Place 9" || !strings.HasPrefix(a.DisplayName, "zh Hamlet 9") {
		t.Fatalf("name cleared or row not translated: name=%s display=%q", str(a.Name), a.DisplayName)
	}
}

// With -fill-names the fallback is computed from the new language.
func TestRetranslateFillsName(t *testing.T) {
	f := setupRetranslate(t, "zh")
	withFillNames(t, true)
	named := insertAddress(t, "way", 9, 31, 121)
	unnamedNull := insertAddress(t, "way", 10, 31, 121)
	mustExec(t, `UPDATE addresses SET name = NULL, road = NULL, house_number = NULL WHERE id = ?`, unnamedNull)
	f.noName[osmKey("way", 9)] = true
	f.noName[osmKey("way", 10)] = true

	if _, err := retranslateAddresses(false, false); err != nil {
		t.Fatal(err)
	}
	if a := getAddress(t, named); str(a.Name) != "zh Hamlet 9" {
		t.Errorf("named row: name=%s", str(a.Name))
	}
	if a := getAddress(t, unnamedNull); str(a.Name) != "zh Hamlet 10" {
		t.Errorf("NULL row: name=%s", str(a.Name))
	}
}

// The daemon fills names of addresses TeslaMate stored without one.
func TestFillMissingNames(t *testing.T) {
	setupDB(t)
	withFillNames(t, true)
	ins := func(display string, name, road, house, neighbourhood, city interface{}, osmType string, osmID int64) int64 {
		var id int64
		err := psql.Raw(`INSERT INTO addresses (display_name, latitude, longitude, name, road, house_number, neighbourhood, city,
				raw, inserted_at, updated_at, osm_id, osm_type)
			VALUES (?, 31, 121, ?, ?, ?, ?, ?, '{}', now(), now(), ?, ?) RETURNING id`,
			display, name, road, house, neighbourhood, city, osmID, osmType).Scan(&id).Error
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	home := ins("示例村, 示例镇, 示例区, 示例市, 示例国", nil, nil, nil, "示例村", "示例区", "way", 1)
	onRoad := ins("样例路, 样例区, 样例市", nil, "样例路", nil, nil, "样例区", "way", 2)
	named := ins("示例路, 示例区", "示例路", "示例路", nil, nil, "示例区", "way", 3)
	cityOnly := ins("示例区, 示例市, 示例国", nil, nil, nil, nil, "示例区", "way", 4)
	unknown := ins("Unknown", nil, nil, nil, nil, nil, "unknown", 0)

	n, err := fillMissingNames()
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("filled %d names, want 1", n)
	}
	want := map[int64]string{home: "示例村", onRoad: "<nil>", named: "示例路", cityOnly: "<nil>", unknown: "<nil>"}
	for id, w := range want {
		if got := str(getAddress(t, id).Name); got != w {
			t.Errorf("address %d: name=%s, want %s", id, got, w)
		}
	}
	if n, _ := fillMissingNames(); n != 0 {
		t.Errorf("second run filled %d", n)
	}
}

// Off by default: nothing is filled.
func TestFillMissingNamesOff(t *testing.T) {
	setupDB(t)
	withFillNames(t, false)
	mustExec(t, `INSERT INTO addresses (display_name, latitude, longitude, raw, inserted_at, updated_at, osm_id, osm_type)
		VALUES ('示例村, 示例区', 31, 121, '{}', now(), now(), 1, 'way')`)
	runFix(t)
	var named int64
	psql.Raw(`SELECT count(*) FROM addresses WHERE name IS NOT NULL`).Scan(&named)
	if named != 0 {
		t.Fatal("names filled although -fill-names is off")
	}
}

// Addresses this tool inserts get the fallback right away.
func TestNewAddressGetsFallbackName(t *testing.T) {
	withFillNames(t, true)
	o, _ := parseOsmPlace([]byte(`{"osm_type":"way","osm_id":1,"name":"","display_name":"示例村, 示例镇, 示例区, 示例市, 示例国",
		"address":{"suburb":"示例村","town":"示例镇","city":"示例区"}}`))
	if a := newAddress(o, &Position{Latitude: 31, Longitude: 121}); a.Name.String != "示例村" {
		t.Fatalf("name = %+v", a.Name)
	}
	withFillNames(t, false)
	if a := newAddress(o, &Position{Latitude: 31, Longitude: 121}); a.Name.Valid {
		t.Fatalf("filled without -fill-names: %+v", a.Name)
	}
}
