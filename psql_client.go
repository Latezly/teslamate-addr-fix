package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var psql *gorm.DB

// dsnQuote quotes a value for a keyword/value connection string, so values
// containing spaces, quotes, backslashes or '=' are passed through intact.
func dsnQuote(v string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(v) + "'"
}

func initPSql(host, port, user, password, db string) error {

	dsn := fmt.Sprintf("host=%s user=%s password=%s dbname=%s port=%s",
		dsnQuote(host), dsnQuote(user), dsnQuote(password), dsnQuote(db), dsnQuote(port))
	var err error
	if psql, err = gorm.Open(postgres.Open(dsn)); err != nil {
		return err
	}
	return nil
}

// readTeslamateLanguage reads the language configured in TeslaMate's
// settings, which TeslaMate passes to OSM when it geocodes addresses itself.
func readTeslamateLanguage() (string, error) {
	var lang sql.NullString
	if err := psql.Raw("SELECT language FROM settings ORDER BY id LIMIT 1").Scan(&lang).Error; err != nil {
		return "", err
	}
	return lang.String, nil
}

// teslamateLanguage returns TeslaMate's language setting, or "" if it cannot
// be read (e.g. an old TeslaMate without it).
func teslamateLanguage() string {
	lang, err := readTeslamateLanguage()
	if err != nil {
		log.Printf("cannot read teslamate language setting, using osm default: %v", err)
		return ""
	}
	return lang
}

// followTeslamateLanguage switches osmLanguage to TeslaMate's current
// language setting, so a language changed in TeslaMate while the daemon runs
// is used for the addresses added from then on. If the setting cannot be
// read, the current language is kept (and nothing is logged, as this runs
// every round).
func followTeslamateLanguage() {
	lang, err := readTeslamateLanguage()
	if err != nil || lang == osmLanguage {
		return
	}
	log.Printf("teslamate language changed from %q to %q, new addresses use it from now on", osmLanguage, lang)
	osmLanguage = lang
}

type Drive struct {
	ID              int64 `gorm:"column:id"`
	StartPositionID int64 `gorm:"column:start_position_id"`
	EndPositionID   int64 `gorm:"column:end_position_id"`
	StartAddressID  int64 `gorm:"column:start_address_id"`
	EndAddressID    int64 `gorm:"column:end_address_id"`
}

type ChargingProcess struct {
	ID         int64 `gorm:"column:id"`
	PositionID int64 `gorm:"column:position_id"`
	AddressID  int64 `gorm:"column:address_id"`
}

type Position struct {
	ID        int64   `gorm:"column:id"`
	Latitude  float64 `gorm:"column:latitude"`
	Longitude float64 `gorm:"column:longitude"`
}

type Address struct {
	ID            int64          `gorm:"column:id"`
	DisplayName   string         `gorm:"column:display_name"`
	Latitude      float64        `gorm:"column:latitude"`
	Longitude     float64        `gorm:"column:longitude"`
	Name          sql.NullString `gorm:"column:name"`
	HouseNumber   sql.NullString `gorm:"column:house_number"`
	Road          sql.NullString `gorm:"column:road"`
	Neighbourhood sql.NullString `gorm:"column:neighbourhood"`
	City          sql.NullString `gorm:"column:city"`
	County        sql.NullString `gorm:"column:county"`
	Postcode      sql.NullString `gorm:"column:postcode"`
	State         sql.NullString `gorm:"column:state"`
	StateDistrict sql.NullString `gorm:"column:state_district"`
	Country       sql.NullString `gorm:"column:country"`
	Raw           []byte         `gorm:"column:raw"`
	InsertedAt    time.Time      `gorm:"column:inserted_at"`
	UpdatedAt     time.Time      `gorm:"column:updated_at"`
	OsmID         int64          `gorm:"column:osm_id"`
	OsmType       string         `gorm:"column:osm_type"`
}

// hasCoords reports whether p holds a real coordinate. Negative values are
// valid (southern / western hemisphere); only an all-zero position, which is
// what an unset or missing position scans into, is treated as absent.
func hasCoords(p *Position) bool {
	return p.Latitude != 0 || p.Longitude != 0
}

func coordKey(p *Position) string {
	return fmt.Sprintf("%.6f,%.6f", p.Latitude, p.Longitude)
}

// failedRetryAfter is how long a coordinate whose lookup failed is skipped
// before it is tried again, so daemon mode does not hammer OSM every round
// with coordinates it cannot resolve.
var failedRetryAfter = time.Hour

// failedCoords remembers coordinates whose lookup failed, keyed by coordKey,
// with the time they may be retried. It persists across daemon rounds.
var failedCoords = map[string]time.Time{}

// resolver turns positions into address ids during one repair round, looking
// up each distinct coordinate at most once.
type resolver struct {
	db    *gorm.DB
	cache map[string]int64 // coordKey -> address id, 0 if unresolved this round
}

// addressFor returns the id of the address for the given position, inserting
// a new address row when needed. It returns 0 when the position cannot be
// resolved right now; such coordinates are backed off for failedRetryAfter.
//
// An error is returned only for problems that are not specific to this
// position (database errors, OSM refusing us); the caller should end the
// round.
func (r *resolver) addressFor(positionID int64) (int64, error) {
	if positionID <= 0 {
		return 0, nil
	}
	pos := &Position{}
	if err := r.db.Table("positions").Where("id = ?", positionID).First(pos).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			log.Printf("position not found, id=%v", positionID)
			return 0, nil
		}
		return 0, err
	}
	if !hasCoords(pos) {
		return 0, nil
	}

	k := coordKey(pos)
	if id, ok := r.cache[k]; ok {
		return id, nil
	}
	if until, ok := failedCoords[k]; ok && time.Now().Before(until) {
		return 0, nil
	}

	var addr *Address
	osmAddr, err := getAddressByProxy(pos.Latitude, pos.Longitude)
	var unknown *unknownPlaceError
	switch {
	case err == nil:
		addr = newAddress(osmAddr, pos)
	case errors.Is(err, errOSMRefused):
		return 0, err
	case errors.As(err, &unknown):
		// Like TeslaMate: link to the shared "Unknown" address instead of
		// asking OSM again and again for a place it does not have.
		log.Printf("no address at lat=%v, lon=%v, linking to the unknown address: %v", pos.Latitude, pos.Longitude, err)
		addr = unknownAddress(unknown.Raw)
	default:
		log.Printf("get address from osm failed, lat=%v, lon=%v, retry after %v, err=%v", pos.Latitude, pos.Longitude, failedRetryAfter, err)
		failedCoords[k] = time.Now().Add(failedRetryAfter)
		r.cache[k] = 0
		return 0, nil
	}
	delete(failedCoords, k)

	id, err := r.saveAddress(addr)
	if err != nil {
		return 0, err
	}
	r.cache[k] = id
	return id, nil
}

// saveAddress returns the id of the stored address for the OSM object of
// newAddr, inserting newAddr if TeslaMate does not know that object yet.
func (r *resolver) saveAddress(newAddr *Address) (int64, error) {
	existing := &Address{}
	find := func() error {
		return r.db.Table("addresses").Where("osm_id = ? AND osm_type = ?", newAddr.OsmID, newAddr.OsmType).Limit(1).Find(existing).Error
	}
	if err := find(); err != nil {
		return 0, err
	}
	if existing.ID > 0 {
		return existing.ID, nil
	}

	// TeslaMate may insert the same OSM object concurrently; on a unique
	// conflict keep its row and use that one.
	res := r.db.Table("addresses").Clauses(clause.OnConflict{DoNothing: true}).Create(newAddr)
	if res.Error != nil {
		return 0, fmt.Errorf("insert address osm=%v/%v: %w", newAddr.OsmType, newAddr.OsmID, res.Error)
	}
	if res.RowsAffected == 0 {
		if err := find(); err != nil {
			return 0, err
		}
		if existing.ID == 0 {
			return 0, fmt.Errorf("address insert conflicted but no row found, osm=%v/%v", newAddr.OsmType, newAddr.OsmID)
		}
		return existing.ID, nil
	}
	log.Printf("save address success, id=%v, osm=%v/%v, name=%v", newAddr.ID, newAddr.OsmType, newAddr.OsmID, newAddr.DisplayName)
	return newAddr.ID, nil
}

// Address labels per field, in order of preference, exactly as TeslaMate's
// geocoder (elixir/lib/teslamate/locations/geocoder.ex) picks them, so
// addresses written here look the same as the ones TeslaMate writes itself.
var (
	roadLabels          = []string{"road", "pedestrian", "footway", "path", "isolated_dwelling", "farm", "mountain_pass", "square", "locality"}
	neighbourhoodLabels = []string{"neighbourhood", "city_block", "subdivision", "quarter", "suburb", "hamlet", "croft", "borough", "city_district", "ward",
		"residential", "farmyard", "industrial", "commercial", "allotments", "retail"}
	cityLabels   = []string{"city", "town", "village", "township", "subcounty", "municipality", "subdistrict"}
	countyLabels = []string{"county", "district", "department"}
	stateLabels  = []string{"state", "province", "territory"}
)

// addressFields holds the text columns of an address derived from one OSM
// place, mapped the way TeslaMate maps them.
type addressFields struct {
	DisplayName   string
	Name          sql.NullString
	HouseNumber   sql.NullString
	Road          sql.NullString
	Neighbourhood sql.NullString
	City          sql.NullString
	County        sql.NullString
	Postcode      sql.NullString
	State         sql.NullString
	StateDistrict sql.NullString
	Country       sql.NullString
}

func fieldsFromOsm(o *OsmRevAddress) addressFields {
	name := nullString(o.Name)
	if !name.Valid {
		name = getFirst(o.NameDetails, "name", "alt_name")
	}
	return addressFields{
		DisplayName:   o.DisplayName,
		Name:          name,
		HouseNumber:   getFirst(o.Address, "house_number"),
		Road:          getFirst(o.Address, roadLabels...),
		Neighbourhood: getFirst(o.Address, neighbourhoodLabels...),
		City:          getFirst(o.Address, cityLabels...),
		County:        getFirst(o.Address, countyLabels...),
		Postcode:      getFirst(o.Address, "postcode"),
		State:         getFirst(o.Address, stateLabels...),
		StateDistrict: getFirst(o.Address, "state_district"),
		Country:       getFirst(o.Address, "country"),
	}
}

// placeCoords returns the coordinates of the OSM place itself, which
// TeslaMate stores as an address's latitude/longitude (not the car's
// position). ok is false if OSM sent no usable coordinates.
func placeCoords(o *OsmRevAddress) (lat, lon float64, ok bool) {
	lat, errLat := strconv.ParseFloat(o.Lat, 64)
	lon, errLon := strconv.ParseFloat(o.Lon, 64)
	return lat, lon, errLat == nil && errLon == nil
}

// newAddress builds the address TeslaMate would store for osmAddr. pos, the
// position that was looked up, only supplies the coordinates if OSM sent
// none.
func newAddress(osmAddr *OsmRevAddress, pos *Position) *Address {
	f := fieldsFromOsm(osmAddr)
	lat, lon, ok := placeCoords(osmAddr)
	if !ok {
		lat, lon = pos.Latitude, pos.Longitude
	}
	if fillNames && needsFallbackName(f) {
		f.Name = fallbackName(f)
	}
	raw := []byte(osmAddr.Raw)
	if len(raw) == 0 {
		raw, _ = json.Marshal(osmAddr.Address)
	}
	now := time.Now().UTC() // TeslaMate stores naive UTC timestamps
	return &Address{
		DisplayName:   f.DisplayName,
		Latitude:      lat,
		Longitude:     lon,
		Name:          f.Name,
		HouseNumber:   f.HouseNumber,
		Road:          f.Road,
		Neighbourhood: f.Neighbourhood,
		City:          f.City,
		County:        f.County,
		Postcode:      f.Postcode,
		State:         f.State,
		StateDistrict: f.StateDistrict,
		Country:       f.Country,
		Raw:           raw,
		InsertedAt:    now,
		UpdatedAt:     now,
		OsmID:         osmAddr.OsmID,
		OsmType:       osmAddr.OsmType,
	}
}

// unknownAddress is the address TeslaMate stores for coordinates OSM has no
// place for: one shared row with osm_type "unknown" and osm_id 0, which all
// such drives and charges point at. raw is OSM's answer.
func unknownAddress(raw json.RawMessage) *Address {
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	now := time.Now().UTC()
	return &Address{
		DisplayName: "Unknown",
		OsmType:     "unknown",
		OsmID:       0,
		Raw:         []byte(raw),
		InsertedAt:  now,
		UpdatedAt:   now,
	}
}

func nullString(s string) sql.NullString {
	return sql.NullString{String: s, Valid: s != ""}
}

// getFirst returns the first of keys that m holds as a non-empty string.
func getFirst(m map[string]interface{}, keys ...string) sql.NullString {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && v != "" {
			return nullString(v)
		}
	}
	return sql.NullString{}
}

// setIfNull sets column to addressID on one row, unless TeslaMate has filled
// it in the meantime. It is a single autocommitted statement, so no row
// stays locked while OSM is being queried.
func setIfNull(table, column string, rowID, addressID int64) error {
	res := psql.Table(table).Where("id = ? AND "+column+" IS NULL", rowID).Update(column, addressID)
	if res.Error != nil {
		return fmt.Errorf("update %v.%v id=%v: %w", table, column, rowID, res.Error)
	}
	if res.RowsAffected > 0 {
		log.Printf("fix address success, %v id=%v, %v=%v", table, rowID, column, addressID)
	}
	return nil
}

// fix resolves positionID and stores the address id in table.column of row
// rowID.
func (r *resolver) fix(table, column string, rowID, positionID int64) error {
	id, err := r.addressFor(positionID)
	if err != nil || id == 0 {
		return err
	}
	return setIfNull(table, column, rowID, id)
}

// fixBrokenAddresses fills in missing start/end addresses of finished drives
// and missing addresses of finished charging processes. Only the missing
// fields are looked up, and every distinct coordinate is sent to OSM at most
// once per round. Records still in progress (end_date IS NULL) are left to
// TeslaMate.
//
// No transaction spans the round: OSM requests can take minutes in total,
// and each fix is committed on its own so TeslaMate is never blocked.
//
// The round stops at the first database error or when OSM refuses requests;
// fixes made up to that point are kept.
func fixBrokenAddresses() error {
	r := &resolver{db: psql, cache: map[string]int64{}}

	var drives []*Drive
	err := psql.Table("drives").
		Where("(start_address_id IS NULL OR end_address_id IS NULL) AND end_date IS NOT NULL").
		Order("id").Find(&drives).Error
	if err != nil {
		return fmt.Errorf("list drives: %w", err)
	}
	for _, d := range drives {
		if d.StartAddressID == 0 {
			if err := r.fix("drives", "start_address_id", d.ID, d.StartPositionID); err != nil {
				return err
			}
		}
		if d.EndAddressID == 0 {
			if err := r.fix("drives", "end_address_id", d.ID, d.EndPositionID); err != nil {
				return err
			}
		}
	}

	var charges []*ChargingProcess
	err = psql.Table("charging_processes").
		Where("address_id IS NULL AND end_date IS NOT NULL").
		Order("id").Find(&charges).Error
	if err != nil {
		return fmt.Errorf("list charging processes: %w", err)
	}
	for _, c := range charges {
		if err := r.fix("charging_processes", "address_id", c.ID, c.PositionID); err != nil {
			return err
		}
	}
	return nil
}
