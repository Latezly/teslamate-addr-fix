package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"
)

// osmBaseURL is a variable so tests can point it at a local server.
var osmBaseURL = "https://nominatim.openstreetmap.org"

// osmLanguage is sent as accept-language so addresses come back in the same
// language TeslaMate itself would use. Empty means OSM's default (local names).
var osmLanguage string

var cli *http.Client

func initProxyCli(proxy string, timeoutSec int) error {

	timeout := time.Duration(timeoutSec) * time.Second
	proxyfunc := http.ProxyFromEnvironment
	if proxy != "" {
		u, err := url.Parse(proxy)
		if err != nil {
			return err
		}
		proxyfunc = http.ProxyURL(u)
	}
	cli = &http.Client{
		Transport: &http.Transport{
			Proxy: proxyfunc,
		},
		Timeout: timeout,
	}
	return nil
}

// OsmRevAddress is one place as returned by Nominatim's jsonv2 format, the
// same format TeslaMate requests.
type OsmRevAddress struct {
	PlaceID     int64                  `json:"place_id"`
	OsmType     string                 `json:"osm_type"`
	OsmID       int64                  `json:"osm_id"`
	Lat         string                 `json:"lat"`
	Lon         string                 `json:"lon"`
	Name        string                 `json:"name"`
	DisplayName string                 `json:"display_name"`
	Address     map[string]interface{} `json:"address"`
	NameDetails map[string]interface{} `json:"namedetails"`
	Error       string                 `json:"error"`

	// Raw is the complete JSON object, stored in addresses.raw like
	// TeslaMate does.
	Raw json.RawMessage `json:"-"`
}

func parseOsmPlace(b []byte) (*OsmRevAddress, error) {
	a := &OsmRevAddress{}
	if err := json.Unmarshal(b, a); err != nil {
		return nil, err
	}
	a.Raw = append(json.RawMessage(nil), b...)
	return a, nil
}

// errOSMRefused means OSM throttled (429) or blocked (403) us. The current
// round should stop: further requests would only make it worse.
var errOSMRefused = errors.New("osm refused the request (rate limited or blocked)")

// Nominatim usage policy allows at most 1 request per second; going faster
// gets answered with HTTP 429.
var minQueryInterval = time.Second

var (
	rateMu    sync.Mutex
	lastQuery time.Time
)

// waitRateLimit blocks until at least minQueryInterval has passed since the
// previous request started, then records the start of the next one.
func waitRateLimit() {
	rateMu.Lock()
	defer rateMu.Unlock()
	if wait := minQueryInterval - time.Since(lastQuery); wait > 0 {
		time.Sleep(wait)
	}
	lastQuery = time.Now()
}

// osmDetailParams are the parameters TeslaMate sends with every lookup, so
// the results carry the same fields as the addresses TeslaMate stores.
func osmDetailParams() url.Values {
	q := url.Values{}
	q.Set("format", "jsonv2")
	q.Set("addressdetails", "1")
	q.Set("extratags", "1")
	q.Set("namedetails", "1")
	q.Set("zoom", "19")
	if osmLanguage != "" {
		q.Set("accept-language", osmLanguage)
	}
	return q
}

// osmGet performs one rate-limited GET against Nominatim and returns the body.
func osmGet(path string, q url.Values) ([]byte, error) {
	waitRateLimit()

	reqURL := osmBaseURL + path + "?" + q.Encode()
	req, err := http.NewRequest(http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", "application/json")

	rsp, err := cli.Do(req)
	if err != nil {
		return nil, err
	}
	defer rsp.Body.Close()

	if rsp.StatusCode == http.StatusTooManyRequests || rsp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("%w, status=%d, url=%s", errOSMRefused, rsp.StatusCode, reqURL)
	}
	if rsp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("osm returns error status, status=%d, url=%s", rsp.StatusCode, reqURL)
	}
	return io.ReadAll(rsp.Body)
}

// getAddressByProxy reverse-geocodes a coordinate.
func getAddressByProxy(latitude, longitude float64) (*OsmRevAddress, error) {
	q := osmDetailParams()
	q.Set("lat", strconv.FormatFloat(latitude, 'f', 6, 64))
	q.Set("lon", strconv.FormatFloat(longitude, 'f', 6, 64))

	b, err := osmGet("/reverse", q)
	if err != nil {
		return nil, err
	}
	address, err := parseOsmPlace(b)
	if err != nil {
		return nil, err
	}
	// Nominatim reports coordinates it cannot geocode (sea, remote areas)
	// with HTTP 200 and an "error" field instead of an address.
	if address.Error != "" {
		return nil, &unknownPlaceError{Raw: address.Raw, Reason: fmt.Sprintf("osm cannot geocode, lat=%.6f, lon=%.6f, error=%s", latitude, longitude, address.Error)}
	}
	if address.OsmID == 0 || address.OsmType == "" {
		return nil, &unknownPlaceError{Raw: address.Raw, Reason: fmt.Sprintf("osm returned no osm object, lat=%.6f, lon=%.6f, body=%s", latitude, longitude, b)}
	}
	return address, nil
}

// unknownPlaceError means OSM answered, but with no place for the
// coordinate. TeslaMate stores such places as its "Unknown" address; Raw is
// the response, which it keeps in addresses.raw.
type unknownPlaceError struct {
	Raw    json.RawMessage
	Reason string
}

func (e *unknownPlaceError) Error() string { return e.Reason }
