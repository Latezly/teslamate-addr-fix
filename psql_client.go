package main

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var psql *gorm.DB

func initPSql(host, port, user, password, db string) error {

	dsn := fmt.Sprintf("host=%s user=%s password=%s dbname=%s port=%s", host, user, password, db, port)
	var err error
	if psql, err = gorm.Open(postgres.Open(dsn)); err != nil {
		return err
	}
	return nil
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
	Name          string         `gorm:"column:name"`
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
// resolved right now.
func (r *resolver) addressFor(positionID int64) int64 {
	if positionID <= 0 {
		return 0
	}
	pos := &Position{}
	if err := r.db.Table("positions").Where("id = ?", positionID).First(pos).Error; err != nil {
		log.Printf("position not found, id=%v, err=%v", positionID, err)
		return 0
	}
	if !hasCoords(pos) {
		return 0
	}

	k := coordKey(pos)
	if id, ok := r.cache[k]; ok {
		return id
	}
	if until, ok := failedCoords[k]; ok && time.Now().Before(until) {
		return 0
	}

	id, err := r.lookupAndSave(pos)
	if err != nil {
		log.Printf("resolve address failed, lat=%v, lon=%v, retry after %v, err=%v", pos.Latitude, pos.Longitude, failedRetryAfter, err)
		failedCoords[k] = time.Now().Add(failedRetryAfter)
		r.cache[k] = 0
		return 0
	}
	delete(failedCoords, k)
	r.cache[k] = id
	return id
}

// lookupAndSave queries OSM for pos and returns the matching address id,
// inserting the address if TeslaMate does not know it yet.
func (r *resolver) lookupAndSave(pos *Position) (int64, error) {
	osmAddr, err := getAddressByProxy(pos.Latitude, pos.Longitude)
	if err != nil {
		return 0, err
	}

	existing := &Address{}
	find := func() error {
		return r.db.Table("addresses").Where("osm_id = ? AND osm_type = ?", osmAddr.OsmID, osmAddr.OsmType).Limit(1).Find(existing).Error
	}
	if err := find(); err != nil {
		return 0, err
	}
	if existing.ID > 0 {
		return existing.ID, nil
	}

	// TeslaMate may insert the same OSM object concurrently; on a unique
	// conflict keep its row and use that one.
	newAddr := newAddress(osmAddr, pos)
	res := r.db.Table("addresses").Clauses(clause.OnConflict{DoNothing: true}).Create(newAddr)
	if res.Error != nil {
		return 0, res.Error
	}
	if res.RowsAffected == 0 {
		if err := find(); err != nil {
			return 0, err
		}
		if existing.ID == 0 {
			return 0, fmt.Errorf("address insert conflicted but no row found, osm=%v/%v", osmAddr.OsmType, osmAddr.OsmID)
		}
		return existing.ID, nil
	}
	log.Printf("save address success, id=%v, osm=%v/%v, name=%v", newAddr.ID, newAddr.OsmType, newAddr.OsmID, newAddr.DisplayName)
	return newAddr.ID, nil
}

func newAddress(osmAddr *OsmRevAddress, pos *Position) *Address {
	var name string
	if dnames := strings.Split(osmAddr.DisplayName, ","); len(dnames) > 0 {
		name = strings.TrimSpace(dnames[0])
	}
	raw, _ := json.Marshal(osmAddr.Address)
	now := time.Now()
	return &Address{
		DisplayName:   osmAddr.DisplayName,
		Latitude:      pos.Latitude,
		Longitude:     pos.Longitude,
		Name:          name,
		HouseNumber:   getOrNull(osmAddr.Address, "housenumber"),
		Road:          getOrNull(osmAddr.Address, "road"),
		Neighbourhood: getOrNull(osmAddr.Address, "neighbourhood"),
		City:          getOrNull(osmAddr.Address, "city"),
		County:        getOrNull(osmAddr.Address, "county"),
		Postcode:      getOrNull(osmAddr.Address, "postcode"),
		State:         getOrNull(osmAddr.Address, "state"),
		StateDistrict: getOrNull(osmAddr.Address, "state_district"),
		Country:       getOrNull(osmAddr.Address, "country"),
		Raw:           raw,
		InsertedAt:    now,
		UpdatedAt:     now,
		OsmID:         int64(osmAddr.OsmID),
		OsmType:       osmAddr.OsmType,
	}
}

func getOrNull(m map[string]interface{}, key string) sql.NullString {
	v, ok := m[key]
	if !ok {
		return sql.NullString{}
	}
	cv, ok := v.(string)
	if !ok {
		return sql.NullString{}
	}
	return sql.NullString{
		String: cv,
		Valid:  true,
	}
}

// setIfNull sets column to addressID on one row, unless TeslaMate has filled
// it in the meantime. It is a single autocommitted statement, so no row
// stays locked while OSM is being queried.
func setIfNull(table, column string, rowID, addressID int64) {
	res := psql.Table(table).Where("id = ? AND "+column+" IS NULL", rowID).Update(column, addressID)
	if res.Error != nil {
		log.Printf("update %v.%v failed, id=%v, err=%v", table, column, rowID, res.Error)
		return
	}
	if res.RowsAffected > 0 {
		log.Printf("fix address success, %v id=%v, %v=%v", table, rowID, column, addressID)
	}
}

// fixBrokenAddresses fills in missing start/end addresses of finished drives
// and missing addresses of finished charging processes. Only the missing
// fields are looked up, and every distinct coordinate is sent to OSM at most
// once per round. Records still in progress (end_date IS NULL) are left to
// TeslaMate.
//
// No transaction spans the round: OSM requests can take minutes in total,
// and each fix is committed on its own so TeslaMate is never blocked.
func fixBrokenAddresses() error {
	r := &resolver{db: psql, cache: map[string]int64{}}

	var drives []*Drive
	err := psql.Table("drives").
		Where("(start_address_id IS NULL OR end_address_id IS NULL) AND end_date IS NOT NULL").
		Order("id").Find(&drives).Error
	if err != nil {
		return err
	}
	for _, d := range drives {
		if d.StartAddressID == 0 {
			if id := r.addressFor(d.StartPositionID); id > 0 {
				setIfNull("drives", "start_address_id", d.ID, id)
			}
		}
		if d.EndAddressID == 0 {
			if id := r.addressFor(d.EndPositionID); id > 0 {
				setIfNull("drives", "end_address_id", d.ID, id)
			}
		}
	}

	var charges []*ChargingProcess
	err = psql.Table("charging_processes").
		Where("address_id IS NULL AND end_date IS NOT NULL").
		Order("id").Find(&charges).Error
	if err != nil {
		return err
	}
	for _, c := range charges {
		if id := r.addressFor(c.PositionID); id > 0 {
			setIfNull("charging_processes", "address_id", c.ID, id)
		}
	}
	return nil
}
