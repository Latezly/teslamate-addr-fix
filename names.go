package main

import (
	"database/sql"
	"fmt"
	"log"
	"strings"
	"time"
)

// fillNames (-fill-names / FILL_NAMES) gives addresses that have no name, road
// or house number a fallback name. Grafana labels places by
// COALESCE(name, road || house_number) plus the city, so without one such
// places (unnamed roads, areas) show up as just the district, e.g. "Some District".
//
// TeslaMate itself stores no name for them; this deliberately departs from
// that for a more useful label.
var fillNames bool

// needsFallbackName reports whether Grafana would show nothing but the city
// for these fields. Addresses with a road keep their "road house_number"
// label, which a fallback name would replace.
func needsFallbackName(f addressFields) bool {
	return !f.Name.Valid && !f.Road.Valid && !f.HouseNumber.Valid
}

// fallbackName picks a label for an unnamed place: the first part of
// display_name, the most specific label Nominatim has for it (a village,
// residential area, unnamed road's area...), else the neighbourhood. Parts
// that only repeat the city or a larger area are not used.
func fallbackName(f addressFields) sql.NullString {
	first := strings.TrimSpace(strings.SplitN(f.DisplayName, ",", 2)[0])
	for _, c := range []string{first, f.Neighbourhood.String} {
		if c == "" || c == "Unknown" {
			continue
		}
		if c == f.City.String || c == f.County.String || c == f.State.String ||
			c == f.StateDistrict.String || c == f.Country.String || c == f.Postcode.String {
			continue
		}
		return nullString(c)
	}
	return sql.NullString{}
}

// chooseName returns the name to store when an address is looked up again
// (-retranslate, -relink): OSM's name if it has one; otherwise, with
// fillNames, a fallback in the new language; otherwise the current name.
// An existing name is never replaced by NULL.
func chooseName(current sql.NullString, f addressFields) sql.NullString {
	if f.Name.Valid {
		return f.Name
	}
	if fillNames && needsFallbackName(f) {
		if fb := fallbackName(f); fb.Valid {
			return fb
		}
	}
	return current
}

func (a *storedAddress) fields() addressFields {
	return addressFields{
		DisplayName:   a.DisplayName,
		Name:          a.Name,
		HouseNumber:   a.HouseNumber,
		Road:          a.Road,
		Neighbourhood: a.Neighbourhood,
		City:          a.City,
		County:        a.County,
		Postcode:      a.Postcode,
		State:         a.State,
		StateDistrict: a.StateDistrict,
		Country:       a.Country,
	}
}

// fillMissingNames gives every stored address that needs one a fallback name,
// including the ones TeslaMate inserts itself. It only reads and writes the
// database, so it is cheap to run every round. It returns how many it filled.
func fillMissingNames() (int, error) {
	var addrs []*storedAddress
	err := psql.Table("addresses").
		Where("name IS NULL AND road IS NULL AND house_number IS NULL AND osm_id > 0 AND osm_type IN ('node', 'way', 'relation')").
		Order("id").Find(&addrs).Error
	if err != nil {
		return 0, fmt.Errorf("list unnamed addresses: %w", err)
	}
	filled := 0
	for _, a := range addrs {
		name := fallbackName(a.fields())
		if !name.Valid {
			continue
		}
		res := psql.Table("addresses").Where("id = ? AND name IS NULL", a.ID).
			Updates(map[string]interface{}{"name": name, "updated_at": time.Now().UTC()})
		if res.Error != nil {
			return filled, fmt.Errorf("fill name of address id=%d: %w", a.ID, res.Error)
		}
		if res.RowsAffected > 0 {
			log.Printf("address id=%d name filled: %q (%s)", a.ID, name.String, a.DisplayName)
			filled++
		}
	}
	return filled, nil
}
