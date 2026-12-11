package main

import (
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"

	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	"gorm.io/gorm"
)

// Minimal subset of the TeslaMate schema touched by this tool.
const testSchema = `
CREATE TABLE addresses (
	id serial PRIMARY KEY,
	display_name varchar(512),
	latitude numeric(8,6),
	longitude numeric(9,6),
	name varchar(255),
	house_number varchar(255),
	road varchar(255),
	neighbourhood varchar(255),
	city varchar(255),
	county varchar(255),
	postcode varchar(255),
	state varchar(255),
	state_district varchar(255),
	country varchar(255),
	raw jsonb,
	inserted_at timestamp NOT NULL,
	updated_at timestamp NOT NULL,
	osm_id bigint,
	osm_type text
);
CREATE UNIQUE INDEX addresses_osm_id_osm_type_index ON addresses (osm_id, osm_type);
CREATE TABLE positions (
	id bigserial PRIMARY KEY,
	date timestamp NOT NULL DEFAULT now(),
	latitude numeric(8,6) NOT NULL,
	longitude numeric(9,6) NOT NULL
);
CREATE TABLE drives (
	id serial PRIMARY KEY,
	start_date timestamp NOT NULL DEFAULT now(),
	end_date timestamp,
	start_position_id integer REFERENCES positions(id),
	end_position_id integer REFERENCES positions(id),
	start_address_id integer REFERENCES addresses(id),
	end_address_id integer REFERENCES addresses(id)
);
CREATE TABLE charging_processes (
	id serial PRIMARY KEY,
	start_date timestamp NOT NULL DEFAULT now(),
	end_date timestamp,
	position_id integer NOT NULL REFERENCES positions(id),
	address_id integer REFERENCES addresses(id)
);
`

func freePort() (uint32, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return uint32(l.Addr().(*net.TCPAddr).Port), nil
}

var testPGPort string

func TestMain(m *testing.M) {
	if os.Getenv("TEST_LOG") == "" {
		log.SetOutput(io.Discard)
	}
	port, err := freePort()
	if err != nil {
		panic(err)
	}
	dir, err := os.MkdirTemp("", "teslamate-addr-fix-pg")
	if err != nil {
		panic(err)
	}
	pg := embeddedpostgres.NewDatabase(embeddedpostgres.DefaultConfig().
		Port(port).
		Username("teslamate").Password("secret").Database("teslamate").
		RuntimePath(dir).
		Logger(nil))
	if err := pg.Start(); err != nil {
		panic(err)
	}
	testPGPort = strconv.Itoa(int(port))
	if err := initPSql("127.0.0.1", testPGPort, "teslamate", "secret", "teslamate"); err != nil {
		pg.Stop()
		panic(err)
	}
	if err := psql.Exec(testSchema).Error; err != nil {
		pg.Stop()
		panic(err)
	}
	code := m.Run()
	pg.Stop()
	os.RemoveAll(dir)
	os.Exit(code)
}

// geoFake answers every coordinate with a distinct OSM object, unless the
// coordinate is listed in unresolvable.
type geoFake struct {
	mu           sync.Mutex
	ids          map[string]int
	calls        map[string]int
	unresolvable map[string]bool
	broken       map[string]bool // answered with HTTP 500
	status       int             // if set, every request is answered with this status
	onCall       func(k string)  // called before answering, outside the lock
}

func key(lat, lon float64) string { return fmt.Sprintf("%.6f,%.6f", lat, lon) }

func (g *geoFake) handle(w http.ResponseWriter, r *http.Request) {
	lat, _ := strconv.ParseFloat(r.URL.Query().Get("lat"), 64)
	lon, _ := strconv.ParseFloat(r.URL.Query().Get("lon"), 64)
	k := key(lat, lon)
	if g.onCall != nil {
		g.onCall(k)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls[k]++
	if g.status != 0 {
		w.WriteHeader(g.status)
		return
	}
	if g.broken[k] {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if g.unresolvable[k] {
		fmt.Fprint(w, `{"error":"Unable to geocode"}`)
		return
	}
	id, ok := g.ids[k]
	if !ok {
		id = len(g.ids) + 1000
		g.ids[k] = id
	}
	fmt.Fprintf(w, `{"place_id":%d,"osm_type":"way","osm_id":%d,"lat":"%f","lon":"%f","name":"Place %d",`+
		`"display_name":"Place %d, Some Road, Some City","address":{"road":"Some Road","city":"Some City","country":"Testland"}}`,
		id, id, lat, lon, id, id)
}

func (g *geoFake) totalCalls() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, c := range g.calls {
		n += c
	}
	return n
}

// setupDB truncates all tables and installs a fresh fake geocoder without rate limiting.
func setupDB(t *testing.T) *geoFake {
	t.Helper()
	if err := psql.Exec(`TRUNCATE drives, charging_processes, positions, addresses RESTART IDENTITY CASCADE`).Error; err != nil {
		t.Fatal(err)
	}
	g := &geoFake{ids: map[string]int{}, calls: map[string]int{}, unresolvable: map[string]bool{}, broken: map[string]bool{}}
	startFakeNominatim(t, &fakeNominatim{handler: g.handle})
	failedCoords = map[string]time.Time{}
	old := minQueryInterval
	minQueryInterval = 0
	t.Cleanup(func() { minQueryInterval = old })
	return g
}

func mustExec(t *testing.T, sql string, args ...interface{}) {
	t.Helper()
	if err := psql.Exec(sql, args...).Error; err != nil {
		t.Fatal(err)
	}
}

func insertPosition(t *testing.T, lat, lon float64) int64 {
	t.Helper()
	var id int64
	if err := psql.Raw(`INSERT INTO positions (latitude, longitude) VALUES (?, ?) RETURNING id`, lat, lon).Scan(&id).Error; err != nil {
		t.Fatal(err)
	}
	return id
}

// insertDrive creates a finished drive without addresses.
func insertDrive(t *testing.T, startPos, endPos int64) int64 {
	t.Helper()
	var id int64
	if err := psql.Raw(`INSERT INTO drives (start_date, end_date, start_position_id, end_position_id)
		VALUES (now() - interval '1 hour', now(), ?, ?) RETURNING id`, startPos, endPos).Scan(&id).Error; err != nil {
		t.Fatal(err)
	}
	return id
}

func insertCharge(t *testing.T, pos int64) int64 {
	t.Helper()
	var id int64
	if err := psql.Raw(`INSERT INTO charging_processes (start_date, end_date, position_id)
		VALUES (now() - interval '1 hour', now(), ?) RETURNING id`, pos).Scan(&id).Error; err != nil {
		t.Fatal(err)
	}
	return id
}

type driveAddrs struct {
	StartAddressID *int64
	EndAddressID   *int64
}

func getDrive(t *testing.T, id int64) driveAddrs {
	t.Helper()
	var d driveAddrs
	if err := psql.Raw(`SELECT start_address_id, end_address_id FROM drives WHERE id = ?`, id).Scan(&d).Error; err != nil {
		t.Fatal(err)
	}
	return d
}

func getChargeAddr(t *testing.T, id int64) *int64 {
	t.Helper()
	var a *int64
	if err := psql.Raw(`SELECT address_id FROM charging_processes WHERE id = ?`, id).Scan(&a).Error; err != nil {
		t.Fatal(err)
	}
	return a
}

func countAddresses(t *testing.T) int64 {
	t.Helper()
	var n int64
	if err := psql.Raw(`SELECT count(*) FROM addresses`).Scan(&n).Error; err != nil {
		t.Fatal(err)
	}
	return n
}

// runFix runs one full repair round, the same way main does, and expects it
// to succeed.
func runFix(t *testing.T) {
	t.Helper()
	if err := fixBrokenAddresses(); err != nil {
		t.Fatalf("fixBrokenAddresses: %v", err)
	}
	if fillNames {
		if _, err := fillMissingNames(); err != nil {
			t.Fatalf("fillMissingNames: %v", err)
		}
	}
}

func TestFixDrivesAndCharges(t *testing.T) {
	setupDB(t)
	d := insertDrive(t, insertPosition(t, 39.9042, 116.4074), insertPosition(t, 31.2304, 121.4737))
	c := insertCharge(t, insertPosition(t, 22.5431, 114.0579))

	runFix(t)

	got := getDrive(t, d)
	if got.StartAddressID == nil || got.EndAddressID == nil {
		t.Fatalf("drive addresses not fixed: %+v", got)
	}
	if getChargeAddr(t, c) == nil {
		t.Fatal("charge address not fixed")
	}
	if n := countAddresses(t); n != 3 {
		t.Fatalf("want 3 addresses, got %d", n)
	}
	var city, name string
	if err := psql.Raw(`SELECT raw->'address'->>'city', name FROM addresses ORDER BY id LIMIT 1`).Row().Scan(&city, &name); err != nil {
		t.Fatal(err)
	}
	if city != "Some City" || name != "Place 1000" {
		t.Fatalf("address stored wrongly: raw city=%q name=%q", city, name)
	}
}

// Southern / western hemisphere coordinates are negative and must be fixed too.
func TestFixNegativeCoordinates(t *testing.T) {
	setupDB(t)
	cases := [][4]float64{
		{-33.8688, 151.2093, -37.8136, 144.9631}, // Sydney -> Melbourne
		{40.7128, -74.0060, 42.3601, -71.0589},   // New York -> Boston
		{-22.9068, -43.1729, -23.5505, -46.6333}, // Rio -> Sao Paulo
	}
	var drives []int64
	for _, c := range cases {
		drives = append(drives, insertDrive(t, insertPosition(t, c[0], c[1]), insertPosition(t, c[2], c[3])))
	}
	ch := insertCharge(t, insertPosition(t, -33.8688, 151.2093))

	runFix(t)

	for i, id := range drives {
		got := getDrive(t, id)
		if got.StartAddressID == nil || got.EndAddressID == nil {
			t.Errorf("case %d: drive addresses not fixed: %+v", i, got)
		}
	}
	if getChargeAddr(t, ch) == nil {
		t.Error("charge address not fixed")
	}
}

// Each missing coordinate is looked up exactly once per round.
func TestOneRequestPerMissingCoordinate(t *testing.T) {
	g := setupDB(t)
	home := insertPosition(t, 39.9042, 116.4074)
	work := insertPosition(t, 39.9890, 116.3069)
	insertDrive(t, home, work)
	insertDrive(t, work, home) // same coordinates again
	insertCharge(t, home)

	runFix(t)

	if n := g.totalCalls(); n != 2 {
		t.Fatalf("want 2 OSM requests (2 distinct coordinates), got %d: %v", n, g.calls)
	}
}

// When only one end of a drive is missing, only that end is looked up.
func TestOnlyMissingEndIsQueried(t *testing.T) {
	g := setupDB(t)
	start := insertPosition(t, 39.9042, 116.4074)
	end := insertPosition(t, 31.2304, 121.4737)
	d := insertDrive(t, start, end)
	mustExec(t, `INSERT INTO addresses (id, display_name, inserted_at, updated_at, osm_id, osm_type)
		VALUES (500, 'already known', now(), now(), 1, 'node')`)
	mustExec(t, `UPDATE drives SET start_address_id = 500 WHERE id = ?`, d)

	runFix(t)

	if g.calls[key(39.9042, 116.4074)] != 0 {
		t.Errorf("start coordinate was queried although its address is present")
	}
	got := getDrive(t, d)
	if got.StartAddressID == nil || *got.StartAddressID != 500 || got.EndAddressID == nil {
		t.Fatalf("unexpected drive addresses: %+v", got)
	}
}

// A coordinate whose lookup failed is not retried on every daemon round.
func TestFailedCoordinateIsBackedOff(t *testing.T) {
	g := setupDB(t)
	bad := key(10.5, 20.5)
	g.broken[bad] = true
	d := insertDrive(t, insertPosition(t, 10.5, 20.5), insertPosition(t, 31.2304, 121.4737))

	runFix(t)
	runFix(t)
	runFix(t)

	if n := g.calls[bad]; n != 1 {
		t.Fatalf("failing coordinate queried %d times over 3 rounds, want 1", n)
	}
	if got := getDrive(t, d); got.EndAddressID == nil {
		t.Fatalf("end address should still be fixed: %+v", got)
	}
}

// Nominatim answers unresolvable coordinates with HTTP 200 and an "error"
// field. Like TeslaMate, such ends are linked to one shared "Unknown" address
// (osm_type 'unknown', osm_id 0), so they are not asked for again every hour,
// and no empty address is saved.
func TestUnresolvableCoordinateIsLinkedToUnknown(t *testing.T) {
	g := setupDB(t)
	g.unresolvable[key(0.5, -160.5)] = true // middle of the Pacific
	g.unresolvable[key(-60.5, -100.5)] = true
	ocean1 := insertDrive(t, insertPosition(t, 0.5, -160.5), insertPosition(t, 39.9042, 116.4074))
	ocean2 := insertDrive(t, insertPosition(t, -60.5, -100.5), insertPosition(t, 31.2304, 121.4737))
	ch := insertCharge(t, insertPosition(t, 0.5, -160.5))

	runFix(t)

	var unknown []struct {
		ID          int64
		DisplayName string
		Latitude    float64
		Longitude   float64
		Error       string
	}
	err := psql.Raw(`SELECT id, display_name, latitude, longitude, raw->>'error' AS error FROM addresses
		WHERE osm_type = 'unknown' AND osm_id = 0`).Scan(&unknown).Error
	if err != nil {
		t.Fatal(err)
	}
	if len(unknown) != 1 {
		t.Fatalf("want exactly 1 unknown address, got %+v", unknown)
	}
	u := unknown[0]
	if u.DisplayName != "Unknown" || u.Latitude != 0 || u.Longitude != 0 || u.Error != "Unable to geocode" {
		t.Errorf("unknown address not stored like TeslaMate does: %+v", u)
	}
	var junk int64
	if err := psql.Raw(`SELECT count(*) FROM addresses WHERE osm_type = '' OR display_name = ''`).Scan(&junk).Error; err != nil {
		t.Fatal(err)
	}
	if junk != 0 {
		t.Errorf("%d empty addresses were saved", junk)
	}
	for _, id := range []int64{ocean1, ocean2} {
		got := getDrive(t, id)
		if got.StartAddressID == nil || *got.StartAddressID != u.ID {
			t.Errorf("drive %d: start not linked to the unknown address: %+v", id, got)
		}
		if got.EndAddressID == nil || *got.EndAddressID == u.ID {
			t.Errorf("drive %d: end should get a real address: %+v", id, got)
		}
	}
	if a := getChargeAddr(t, ch); a == nil || *a != u.ID {
		t.Errorf("charge not linked to the unknown address: %v", a)
	}
	if len(failedCoords) != 0 {
		t.Errorf("unresolvable coordinates were backed off for a retry: %v", failedCoords)
	}

	calls := g.totalCalls()
	runFix(t)
	if n := g.totalCalls() - calls; n != 0 {
		t.Errorf("next round sent %d more OSM requests, want 0", n)
	}
}

// An existing "Unknown" address (e.g. inserted by TeslaMate) is reused.
func TestUnknownAddressIsReused(t *testing.T) {
	g := setupDB(t)
	g.unresolvable[key(0.5, -160.5)] = true
	mustExec(t, `INSERT INTO addresses (id, display_name, latitude, longitude, raw, inserted_at, updated_at, osm_id, osm_type)
		VALUES (900, 'Unknown', 0, 0, '{}', now(), now(), 0, 'unknown')`)
	ch := insertCharge(t, insertPosition(t, 0.5, -160.5))

	runFix(t)

	if a := getChargeAddr(t, ch); a == nil || *a != 900 {
		t.Fatalf("want charge linked to TeslaMate's unknown address 900, got %v", a)
	}
	if n := countAddresses(t); n != 1 {
		t.Fatalf("want 1 address, got %d", n)
	}
}

// Drives and charges that are still in progress (end_date IS NULL) belong to
// TeslaMate and must not be touched.
func TestInProgressRecordsAreSkipped(t *testing.T) {
	g := setupDB(t)
	var drive, charge int64
	err := psql.Raw(`INSERT INTO drives (start_position_id) VALUES (?) RETURNING id`,
		insertPosition(t, 39.9042, 116.4074)).Scan(&drive).Error
	if err != nil {
		t.Fatal(err)
	}
	err = psql.Raw(`INSERT INTO charging_processes (position_id) VALUES (?) RETURNING id`,
		insertPosition(t, 31.2304, 121.4737)).Scan(&charge).Error
	if err != nil {
		t.Fatal(err)
	}

	runFix(t)

	if n := g.totalCalls(); n != 0 {
		t.Errorf("in-progress records caused %d OSM requests", n)
	}
	if got := getDrive(t, drive); got.StartAddressID != nil {
		t.Errorf("in-progress drive was modified: %+v", got)
	}
	if getChargeAddr(t, charge) != nil {
		t.Error("in-progress charge was modified")
	}
}

// While a round is waiting on OSM, rows already fixed must be committed and
// must not stay locked, otherwise TeslaMate's own writes would block.
func TestFixedRowsAreNotHeldLocked(t *testing.T) {
	g := setupDB(t)
	first := insertDrive(t, insertPosition(t, 39.9042, 116.4074), insertPosition(t, 31.2304, 121.4737))
	insertDrive(t, insertPosition(t, 22.5431, 114.0579), insertPosition(t, 23.1291, 113.2644))

	slow := key(22.5431, 114.0579)
	reached := make(chan struct{})
	release := make(chan struct{})
	g.onCall = func(k string) {
		if k == slow {
			close(reached)
			<-release
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		runFix(t)
	}()
	defer func() { <-done }()
	defer close(release)

	select {
	case <-reached:
	case <-time.After(10 * time.Second):
		t.Fatal("round never reached the second drive")
	}

	// The first drive is fixed; another connection must see it and be able
	// to write to it right away.
	if got := getDrive(t, first); got.StartAddressID == nil || got.EndAddressID == nil {
		t.Errorf("fix of the first drive is not visible to other connections yet: %+v", got)
	}
	err := psql.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`SET LOCAL lock_timeout = '500ms'`).Error; err != nil {
			return err
		}
		return tx.Exec(`UPDATE drives SET end_date = now() WHERE id = ?`, first).Error
	})
	if err != nil {
		t.Errorf("writing the already fixed drive blocked: %v", err)
	}
}

// TeslaMate may insert the same OSM object while we are waiting on OSM; the
// unique (osm_id, osm_type) conflict must resolve to TeslaMate's row.
func TestConcurrentAddressInsertIsReused(t *testing.T) {
	g := setupDB(t)
	d := insertDrive(t, insertPosition(t, 39.9042, 116.4074), insertPosition(t, 39.9042, 116.4074))
	g.onCall = func(string) {
		// The fake hands out osm_id 1000 to the first coordinate.
		mustExec(t, `INSERT INTO addresses (id, display_name, inserted_at, updated_at, osm_id, osm_type)
			VALUES (700, 'inserted by teslamate', now(), now(), 1000, 'way') ON CONFLICT DO NOTHING`)
	}

	runFix(t)

	got := getDrive(t, d)
	if got.StartAddressID == nil || *got.StartAddressID != 700 || got.EndAddressID == nil || *got.EndAddressID != 700 {
		t.Fatalf("want both ends linked to TeslaMate's address 700, got %+v", got)
	}
	if n := countAddresses(t); n != 1 {
		t.Fatalf("want 1 address, got %d", n)
	}
}

// If TeslaMate fills a field while we are resolving it, its value wins.
func TestDoesNotOverwriteConcurrentFix(t *testing.T) {
	g := setupDB(t)
	d := insertDrive(t, insertPosition(t, 39.9042, 116.4074), insertPosition(t, 31.2304, 121.4737))
	mustExec(t, `INSERT INTO addresses (id, display_name, inserted_at, updated_at, osm_id, osm_type)
		VALUES (800, 'set by teslamate', now(), now(), 1, 'node')`)
	g.onCall = func(k string) {
		if k == key(39.9042, 116.4074) {
			mustExec(t, `UPDATE drives SET start_address_id = 800 WHERE id = ?`, d)
		}
	}

	runFix(t)

	if got := getDrive(t, d); got.StartAddressID == nil || *got.StartAddressID != 800 {
		t.Fatalf("start address overwritten: %+v", got)
	}
}

// A database error aborts the round with an error and must not be blamed on
// the coordinate (which would otherwise be skipped for an hour).
func TestDatabaseErrorIsReportedNotBackedOff(t *testing.T) {
	setupDB(t)
	d := insertDrive(t, insertPosition(t, 39.9042, 116.4074), insertPosition(t, 31.2304, 121.4737))
	mustExec(t, `ALTER TABLE addresses ADD CONSTRAINT test_reject CHECK (city <> 'Some City')`)
	dropped := false
	drop := func() {
		if !dropped {
			mustExec(t, `ALTER TABLE addresses DROP CONSTRAINT test_reject`)
			dropped = true
		}
	}
	defer drop()

	if err := fixBrokenAddresses(); err == nil {
		t.Fatal("want an error when the database rejects the insert")
	}
	if len(failedCoords) != 0 {
		t.Fatalf("database error backed off coordinates: %v", failedCoords)
	}

	drop()
	runFix(t)
	if got := getDrive(t, d); got.StartAddressID == nil || got.EndAddressID == nil {
		t.Fatalf("drive should be fixed on the next round: %+v", got)
	}
}

// When OSM throttles (429) or blocks (403) us, stop the round instead of
// sending more requests, and do not back off the coordinates.
func TestRateLimitedStopsRound(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusForbidden} {
		g := setupDB(t)
		g.status = status
		insertDrive(t, insertPosition(t, 39.9042, 116.4074), insertPosition(t, 31.2304, 121.4737))
		insertDrive(t, insertPosition(t, 22.5431, 114.0579), insertPosition(t, 23.1291, 113.2644))

		if err := fixBrokenAddresses(); err == nil {
			t.Errorf("status %d: want an error", status)
		}
		if n := g.totalCalls(); n != 1 {
			t.Errorf("status %d: want the round to stop after 1 request, got %d", status, n)
		}
		if len(failedCoords) != 0 {
			t.Errorf("status %d: coordinates backed off: %v", status, failedCoords)
		}
	}
}

func TestTeslamateLanguage(t *testing.T) {
	setupDB(t)
	// Older TeslaMate versions or a broken schema: fall back to "".
	if got := teslamateLanguage(); got != "" {
		t.Fatalf("without settings table want \"\", got %q", got)
	}
	mustExec(t, `CREATE TABLE settings (id serial PRIMARY KEY, language text NOT NULL DEFAULT 'en')`)
	t.Cleanup(func() { mustExec(t, `DROP TABLE settings`) })
	mustExec(t, `INSERT INTO settings (language) VALUES ('de')`)
	if got := teslamateLanguage(); got != "de" {
		t.Fatalf("want de, got %q", got)
	}
}

// Credentials with spaces, quotes, backslashes or '=' must survive being put
// into the connection string.
func TestConnectWithSpecialCharacters(t *testing.T) {
	setupDB(t)
	const user = `odd user`
	const pass = `p a's\w=rd`
	mustExec(t, `CREATE ROLE "odd user" LOGIN PASSWORD 'p a''s\w=rd'`)
	t.Cleanup(func() { mustExec(t, `DROP ROLE "odd user"`) })

	main := psql
	t.Cleanup(func() { psql = main })

	if err := initPSql("127.0.0.1", testPGPort, user, pass, "teslamate"); err != nil {
		t.Fatalf("connect: %v", err)
	}
	var got string
	if err := psql.Raw("SELECT current_user").Scan(&got).Error; err != nil {
		t.Fatal(err)
	}
	if got != user {
		t.Fatalf("connected as %q, want %q", got, user)
	}
	if sqlDB, err := psql.DB(); err == nil {
		sqlDB.Close()
	}

	// A wrong password must still be rejected, proving it is checked.
	if err := initPSql("127.0.0.1", testPGPort, user, "wrong", "teslamate"); err == nil {
		t.Fatal("connected with a wrong password; the test server does not check passwords")
	}
}

// Without an explicit language the daemon follows TeslaMate's setting, also
// when it is changed while running, and keeps the current one if the setting
// cannot be read.
func TestFollowTeslamateLanguage(t *testing.T) {
	setupDB(t)
	old := osmLanguage
	t.Cleanup(func() { osmLanguage = old })

	osmLanguage = "en"
	followTeslamateLanguage() // no settings table
	if osmLanguage != "en" {
		t.Fatalf("unreadable setting changed the language to %q", osmLanguage)
	}

	mustExec(t, `CREATE TABLE settings (id serial PRIMARY KEY, language text NOT NULL DEFAULT 'en')`)
	t.Cleanup(func() { mustExec(t, `DROP TABLE settings`) })
	mustExec(t, `INSERT INTO settings (language) VALUES ('en')`)
	followTeslamateLanguage()
	if osmLanguage != "en" {
		t.Fatalf("want en, got %q", osmLanguage)
	}

	mustExec(t, `UPDATE settings SET language = 'zh'`)
	followTeslamateLanguage()
	if osmLanguage != "zh" {
		t.Fatalf("language change not followed: got %q", osmLanguage)
	}
}

// Like TeslaMate, an address stores the coordinates of the OSM place, not of
// the car's position that was looked up.
func TestAddressStoresPlaceCoordinates(t *testing.T) {
	setupDB(t)
	startFakeNominatim(t, &fakeNominatim{handler: func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"place_id":1,"osm_type":"way","osm_id":42,"lat":"39.9100000","lon":"116.4000000",`+
			`"display_name":"Some Road, Some City","address":{"road":"Some Road","city":"Some City"}}`)
	}})
	c := insertCharge(t, insertPosition(t, 39.9042, 116.4074))

	runFix(t)

	var lat, lon float64
	if err := psql.Raw(`SELECT latitude, longitude FROM addresses WHERE id = ?`, getChargeAddr(t, c)).Row().Scan(&lat, &lon); err != nil {
		t.Fatal(err)
	}
	if lat != 39.91 || lon != 116.4 {
		t.Fatalf("stored %v,%v, want the place's 39.91,116.4", lat, lon)
	}
}

// Without coordinates from OSM, the looked-up position is stored instead.
func TestNewAddressWithoutPlaceCoordinates(t *testing.T) {
	o, err := parseOsmPlace([]byte(`{"osm_type":"node","osm_id":1,"display_name":"A","address":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	a := newAddress(o, &Position{Latitude: -33.8688, Longitude: 151.2093})
	if a.Latitude != -33.8688 || a.Longitude != 151.2093 {
		t.Fatalf("got %v,%v, want the position", a.Latitude, a.Longitude)
	}
}
