package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"
)

// osmReverseURL is a variable so tests can point it at a local server.
var osmReverseURL = "https://nominatim.openstreetmap.org/reverse?lat=%.6f&lon=%.6f&format=json"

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

type OsmRevAddress struct {
	PlaceID     int                    `json:"place_id"`
	Licence     string                 `json:"licence"`
	OsmType     string                 `json:"osm_type"`
	OsmID       int                    `json:"osm_id"`
	Lat         string                 `json:"lat"`
	Lon         string                 `json:"lon"`
	DisplayName string                 `json:"display_name"`
	Address     map[string]interface{} `json:"address"`
	Boundingbox []string               `json:"boundingbox"`
	Error       string                 `json:"error"`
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

func getAddressByProxy(latitude, longitude float64) (*OsmRevAddress, error) {

	waitRateLimit()

	reqURL := fmt.Sprintf(osmReverseURL, latitude, longitude)
	if osmLanguage != "" {
		reqURL += "&accept-language=" + url.QueryEscape(osmLanguage)
	}

	req, err := http.NewRequest(http.MethodGet, reqURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", "*/*")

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
	b, err := io.ReadAll(rsp.Body)
	if err != nil {
		return nil, err
	}

	address := &OsmRevAddress{}
	err = json.Unmarshal(b, address)
	if err != nil {
		return nil, err
	}
	// Nominatim reports coordinates it cannot geocode (sea, remote areas)
	// with HTTP 200 and an "error" field instead of an address.
	if address.Error != "" {
		return nil, fmt.Errorf("osm cannot geocode, lat=%.6f, lon=%.6f, error=%s", latitude, longitude, address.Error)
	}
	if address.OsmID == 0 || address.OsmType == "" {
		return nil, fmt.Errorf("osm returned no osm object, lat=%.6f, lon=%.6f, body=%s", latitude, longitude, b)
	}
	return address, nil
}
