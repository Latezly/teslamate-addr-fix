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
)

// lookupBatchSize is how many OSM ids go into one /lookup request; Nominatim
// accepts at most 50, and TeslaMate uses the same chunk size.
const lookupBatchSize = 50

// storedAddress is an address row with the columns retranslation compares.
type storedAddress struct {
	ID            int64          `gorm:"column:id"`
	OsmID         int64          `gorm:"column:osm_id"`
	OsmType       string         `gorm:"column:osm_type"`
	Latitude      float64        `gorm:"column:latitude"`
	Longitude     float64        `gorm:"column:longitude"`
	DisplayName   string         `gorm:"column:display_name"`
	Name          sql.NullString `gorm:"column:name"`
	HouseNumber   sql.NullString `gorm:"column:house_number"`
	Road          sql.NullString `gorm:"column:road"`
	Neighbourhood sql.NullString `gorm:"column:neighbourhood"`
	City          sql.NullString `gorm:"column:city"`
	County        sql.NullString `gorm:"column:county"`
	State         sql.NullString `gorm:"column:state"`
	StateDistrict sql.NullString `gorm:"column:state_district"`
	Country       sql.NullString `gorm:"column:country"`
	Postcode      sql.NullString `gorm:"column:postcode"`
}

// translatedColumns lists the columns rewritten in the new language: the
// fields TeslaMate localizes when its language setting changes, plus name and
// road, which Grafana shows for drives and charges.
func translatedColumns(f addressFields) map[string]interface{} {
	return map[string]interface{}{
		"display_name":   f.DisplayName,
		"name":           f.Name,
		"road":           f.Road,
		"neighbourhood":  f.Neighbourhood,
		"city":           f.City,
		"county":         f.County,
		"state":          f.State,
		"state_district": f.StateDistrict,
		"country":        f.Country,
	}
}

func (a *storedAddress) differsFrom(f addressFields) bool {
	return len(fieldChanges(a, f)) > 0
}

// fieldChanges lists the translated columns whose value differs between the
// stored address and f, as `column "old" -> "new"` (NULL for no value).
func fieldChanges(a *storedAddress, f addressFields) []string {
	var changes []string
	add := func(column string, old, new sql.NullString) {
		if old != new {
			changes = append(changes, fmt.Sprintf("%s %s -> %s", column, showNull(old), showNull(new)))
		}
	}
	add("display_name", nullString(a.DisplayName), nullString(f.DisplayName))
	add("name", a.Name, f.Name)
	add("road", a.Road, f.Road)
	add("neighbourhood", a.Neighbourhood, f.Neighbourhood)
	add("city", a.City, f.City)
	add("county", a.County, f.County)
	add("state", a.State, f.State)
	add("state_district", a.StateDistrict, f.StateDistrict)
	add("country", a.Country, f.Country)
	return changes
}

func showNull(v sql.NullString) string {
	if !v.Valid {
		return "NULL"
	}
	return strconv.Quote(v.String)
}

func osmKey(osmType string, osmID int64) string {
	return fmt.Sprintf("%s/%d", osmType, osmID)
}

// osmLookupID is the id format /lookup expects: N123, W123 or R123.
func osmLookupID(osmType string, osmID int64) string {
	return fmt.Sprintf("%s%d", strings.ToUpper(osmType[:1]), osmID)
}

// lookupPlaces fetches the given addresses by OSM id in one request and
// returns the places found, keyed by osmKey. Places OSM no longer knows are
// simply missing from the result.
func lookupPlaces(addrs []*storedAddress) (map[string]*OsmRevAddress, error) {
	ids := make([]string, 0, len(addrs))
	for _, a := range addrs {
		ids = append(ids, osmLookupID(a.OsmType, a.OsmID))
	}
	q := osmDetailParams()
	q.Set("osm_ids", strings.Join(ids, ","))

	b, err := osmGet("/lookup", q)
	if err != nil {
		return nil, err
	}
	var items []json.RawMessage
	if err := json.Unmarshal(b, &items); err != nil {
		var e struct {
			Error interface{} `json:"error"`
		}
		if json.Unmarshal(b, &e) == nil && e.Error != nil {
			return nil, fmt.Errorf("osm lookup failed: %v", e.Error)
		}
		return nil, fmt.Errorf("osm lookup returned unexpected body: %w", err)
	}
	places := make(map[string]*OsmRevAddress, len(items))
	for _, item := range items {
		p, err := parseOsmPlace(item)
		if err != nil {
			return nil, err
		}
		places[osmKey(p.OsmType, p.OsmID)] = p
	}
	return places, nil
}

type retranslateStats struct {
	Total, Updated, Unchanged, Skipped, Failed int
	Relinked                                   int // part of Updated
}

func (s retranslateStats) String() string {
	return fmt.Sprintf("total=%d updated=%d (relinked=%d) unchanged=%d skipped=%d failed=%d",
		s.Total, s.Updated, s.Relinked, s.Unchanged, s.Skipped, s.Failed)
}

// retranslateAddresses looks up every stored address again in osmLanguage and
// rewrites its text columns, the way TeslaMate does when its language setting
// changes. With dryRun it only logs what would change.
//
// Addresses are fetched by OSM id in batches; one that the lookup does not
// return is reverse-geocoded at its coordinates and only updated if that
// still yields the same OSM object. If it yields a different object (OSM
// replaced the old one), the address is skipped, or with relink pointed at
// the new object, see relinkAddress. Each row is updated on its own, so an
// interrupted run keeps what it has done and can simply be run again.
//
// It stops with an error when OSM refuses requests or on a database error.
func retranslateAddresses(dryRun, relink bool) (retranslateStats, error) {
	var st retranslateStats
	if osmLanguage == "" {
		return st, errors.New("no language to translate to: set -lang / OSM_LANGUAGE, or a language in TeslaMate's settings")
	}

	var addrs []*storedAddress
	err := psql.Table("addresses").
		Where("osm_id > 0 AND osm_type IN ('node', 'way', 'relation')").
		Order("id").Find(&addrs).Error
	if err != nil {
		return st, fmt.Errorf("list addresses: %w", err)
	}
	var all int64
	if err := psql.Table("addresses").Count(&all).Error; err != nil {
		return st, fmt.Errorf("count addresses: %w", err)
	}
	st.Total = int(all)
	st.Skipped = int(all) - len(addrs) // unknown places, nothing to look up

	mode := "updating"
	if dryRun {
		mode = "dry run, nothing is written"
	}
	log.Printf("retranslating %d addresses into %q (%s)", len(addrs), osmLanguage, mode)

	for start := 0; start < len(addrs); start += lookupBatchSize {
		end := start + lookupBatchSize
		if end > len(addrs) {
			end = len(addrs)
		}
		batch := addrs[start:end]

		places, err := lookupPlaces(batch)
		if errors.Is(err, errOSMRefused) {
			return st, err
		}
		if err != nil {
			log.Printf("lookup of addresses %d-%d failed, skipping them: %v", batch[0].ID, batch[len(batch)-1].ID, err)
			st.Failed += len(batch)
			continue
		}

		for _, a := range batch {
			place := places[osmKey(a.OsmType, a.OsmID)]
			if place == nil {
				// Not returned by the lookup: try the coordinates, like TeslaMate.
				place, err = getAddressByProxy(a.Latitude, a.Longitude)
				if errors.Is(err, errOSMRefused) {
					return st, err
				}
				if err != nil {
					log.Printf("address id=%d: lookup failed, skipping: %v", a.ID, err)
					st.Failed++
					continue
				}
				if place.OsmID != a.OsmID || place.OsmType != a.OsmType {
					if !relink {
						log.Printf("address id=%d: osm object changed (%s -> %s), skipping (-relink would point it at the new object)",
							a.ID, osmKey(a.OsmType, a.OsmID), osmKey(place.OsmType, place.OsmID))
						st.Skipped++
						continue
					}
					done, err := relinkAddress(a, place, dryRun)
					if err != nil {
						return st, err
					}
					if done {
						st.Updated++
						st.Relinked++
					} else {
						st.Skipped++
					}
					continue
				}
			}

			f := fieldsFromOsm(place)
			f.Name = chooseName(a.Name, f)
			if !a.differsFrom(f) {
				st.Unchanged++
				continue
			}
			if dryRun {
				log.Printf("address id=%d would change: %s", a.ID, strings.Join(fieldChanges(a, f), ", "))
				st.Updated++
				continue
			}
			cols := translatedColumns(f)
			cols["updated_at"] = time.Now().UTC() // TeslaMate stores naive UTC timestamps
			if err := psql.Table("addresses").Where("id = ?", a.ID).Updates(cols).Error; err != nil {
				return st, fmt.Errorf("update address id=%d: %w", a.ID, err)
			}
			log.Printf("address id=%d translated: %s", a.ID, strings.Join(fieldChanges(a, f), ", "))
			st.Updated++
		}
	}
	return st, nil
}

// relinkAddress points address a, whose OSM object OSM has replaced, at the
// new object place: every column is rewritten the way TeslaMate would store
// place as a new address, but the row keeps its id, so the drives and
// charges referencing it are unaffected. It reports whether it relinked.
//
// If place is already stored as another address, relinking would create a
// second row for the same OSM object, so a is left alone. The update only
// applies while the row still holds the old object, so reruns are harmless.
func relinkAddress(a *storedAddress, place *OsmRevAddress, dryRun bool) (bool, error) {
	from, to := osmKey(a.OsmType, a.OsmID), osmKey(place.OsmType, place.OsmID)

	var existing int64
	err := psql.Table("addresses").Select("id").
		Where("osm_type = ? AND osm_id = ?", place.OsmType, place.OsmID).Limit(1).Scan(&existing).Error
	if err != nil {
		return false, fmt.Errorf("check address for %s: %w", to, err)
	}
	if existing > 0 {
		log.Printf("address id=%d: osm object changed (%s -> %s), but %s is already address id=%d, skipping",
			a.ID, from, to, to, existing)
		return false, nil
	}

	f := fieldsFromOsm(place)
	f.Name = chooseName(a.Name, f)
	if dryRun {
		log.Printf("address id=%d would be relinked %s -> %s: %s", a.ID, from, to, strings.Join(fieldChanges(a, f), ", "))
		return true, nil
	}

	cols := translatedColumns(f)
	cols["osm_type"] = place.OsmType
	cols["osm_id"] = place.OsmID
	cols["house_number"] = f.HouseNumber
	cols["postcode"] = f.Postcode
	if lat, err := strconv.ParseFloat(place.Lat, 64); err == nil {
		cols["latitude"] = lat
	}
	if lon, err := strconv.ParseFloat(place.Lon, 64); err == nil {
		cols["longitude"] = lon
	}
	if len(place.Raw) > 0 {
		cols["raw"] = []byte(place.Raw)
	}
	cols["updated_at"] = time.Now().UTC()

	res := psql.Table("addresses").
		Where("id = ? AND osm_type = ? AND osm_id = ?", a.ID, a.OsmType, a.OsmID).
		Updates(cols)
	if res.Error != nil {
		return false, fmt.Errorf("relink address id=%d: %w", a.ID, res.Error)
	}
	if res.RowsAffected == 0 {
		log.Printf("address id=%d changed meanwhile, not relinked", a.ID)
		return false, nil
	}
	log.Printf("address id=%d relinked %s -> %s: %s", a.ID, from, to, strings.Join(fieldChanges(a, f), ", "))
	return true, nil
}
