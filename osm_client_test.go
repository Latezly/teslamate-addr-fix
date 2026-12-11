package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeNominatim records request arrival times and serves a fixed reply.
type fakeNominatim struct {
	mu       sync.Mutex
	arrivals []time.Time
	delay    func(n int) time.Duration // delay before answering the n-th request (0-based)
	handler  func(w http.ResponseWriter, r *http.Request)
}

func (f *fakeNominatim) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	n := len(f.arrivals)
	f.arrivals = append(f.arrivals, time.Now())
	f.mu.Unlock()
	if f.delay != nil {
		time.Sleep(f.delay(n))
	}
	if f.handler != nil {
		f.handler(w, r)
		return
	}
	fmt.Fprint(w, `{"place_id":1,"osm_type":"node","osm_id":1,"display_name":"A, B","address":{}}`)
}

func startFakeNominatim(t *testing.T, f *fakeNominatim) {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	old := osmBaseURL
	osmBaseURL = srv.URL
	t.Cleanup(func() { osmBaseURL = old })
	if err := initProxyCli("", 5); err != nil {
		t.Fatal(err)
	}
}

// Requests must stay at least one second apart, even after one slow request.
func TestRateLimitAfterSlowRequest(t *testing.T) {
	f := &fakeNominatim{delay: func(n int) time.Duration {
		if n == 0 {
			return 1200 * time.Millisecond
		}
		return 0
	}}
	startFakeNominatim(t, f)

	for i := 0; i < 4; i++ {
		if _, err := getAddressByProxy(1, 1); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i < len(f.arrivals); i++ {
		gap := f.arrivals[i].Sub(f.arrivals[i-1])
		if gap < 990*time.Millisecond {
			t.Errorf("request %d arrived %v after the previous one, want >= 1s", i, gap)
		}
	}
}

// Nominatim's usage policy requires a User-Agent identifying the application.
func TestDefaultUserAgentIdentifiesApp(t *testing.T) {
	var got string
	startFakeNominatim(t, &fakeNominatim{handler: func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("User-Agent")
		fmt.Fprint(w, `{"place_id":1,"osm_type":"node","osm_id":1,"display_name":"A","address":{}}`)
	}})
	old := minQueryInterval
	minQueryInterval = 0
	t.Cleanup(func() { minQueryInterval = old })

	if _, err := getAddressByProxy(1, 1); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "teslamate-addr-fix") || strings.Contains(got, "Mozilla") {
		t.Fatalf("User-Agent %q does not identify the application", got)
	}
}

func TestAcceptLanguage(t *testing.T) {
	var got []string
	startFakeNominatim(t, &fakeNominatim{handler: func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.URL.Query().Get("accept-language"))
		fmt.Fprint(w, `{"place_id":1,"osm_type":"node","osm_id":1,"display_name":"A","address":{}}`)
	}})
	oldInterval, oldLang := minQueryInterval, osmLanguage
	minQueryInterval = 0
	t.Cleanup(func() { minQueryInterval, osmLanguage = oldInterval, oldLang })

	for _, lang := range []string{"", "zh", "de"} {
		osmLanguage = lang
		if _, err := getAddressByProxy(1, 1); err != nil {
			t.Fatal(err)
		}
	}
	if fmt.Sprint(got) != fmt.Sprint([]string{"", "zh", "de"}) {
		t.Fatalf("accept-language sent: %q", got)
	}
}

// A jsonv2 answer shaped like the ones TeslaMate stores in addresses.raw,
// mapped the way TeslaMate maps it.
func TestFieldsFromOsmMatchesTeslaMate(t *testing.T) {
	body := `{"place_id":1001,"osm_type":"way","osm_id":2002,"lat":"10.1234567","lon":"20.7654321",
		"category":"highway","type":"secondary","name":"Example Road",
		"display_name":"Example Road, Sample Town, Demo District, Shanghai, 000000, China",
		"address":{"road":"Example Road","town":"Sample Town","city":"Demo District","state":"Test Province","postcode":"000000","country":"Testland","country_code":"cn"},
		"namedetails":{"name":"示例路","name:en":"Example Road"},"extratags":{"oneway":"yes"}}`
	o, err := parseOsmPlace([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	f := fieldsFromOsm(o)
	want := map[string]string{
		"name": "Example Road", "road": "Example Road", "city": "Demo District", "state": "Test Province",
		"postcode": "000000", "country": "Testland", "neighbourhood": "", "house_number": "", "county": "",
	}
	got := map[string]string{
		"name": f.Name.String, "road": f.Road.String, "city": f.City.String, "state": f.State.String,
		"postcode": f.Postcode.String, "country": f.Country.String, "neighbourhood": f.Neighbourhood.String,
		"house_number": f.HouseNumber.String, "county": f.County.String,
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %q, want %q", k, got[k], v)
		}
	}
	if string(o.Raw) != body {
		t.Error("raw does not hold the complete response")
	}

	// Fallback labels: town for city, suburb for neighbourhood, house_number,
	// name from namedetails, a missing name stays NULL.
	o, _ = parseOsmPlace([]byte(`{"osm_type":"node","osm_id":1,"display_name":"x",
		"address":{"house_number":"12","footway":"Lane 5","suburb":"示例社区","town":"示例镇","province":"Test Province"},
		"namedetails":{"alt_name":"Alt"}}`))
	f = fieldsFromOsm(o)
	if f.HouseNumber.String != "12" || f.Road.String != "Lane 5" || f.Neighbourhood.String != "示例社区" ||
		f.City.String != "示例镇" || f.State.String != "Test Province" || f.Name.String != "Alt" {
		t.Errorf("fallback labels mapped wrongly: %+v", f)
	}
	o, _ = parseOsmPlace([]byte(`{"osm_type":"node","osm_id":1,"display_name":"x","address":{}}`))
	if f := fieldsFromOsm(o); f.Name.Valid {
		t.Errorf("missing name must be NULL, got %q", f.Name.String)
	}
}

// Requests carry the same parameters TeslaMate sends.
func TestReverseRequestParams(t *testing.T) {
	var q url.Values
	var path string
	startFakeNominatim(t, &fakeNominatim{handler: func(w http.ResponseWriter, r *http.Request) {
		q, path = r.URL.Query(), r.URL.Path
		fmt.Fprint(w, `{"place_id":1,"osm_type":"node","osm_id":1,"display_name":"A","address":{}}`)
	}})
	old := minQueryInterval
	minQueryInterval = 0
	t.Cleanup(func() { minQueryInterval = old })

	if _, err := getAddressByProxy(-33.8688, 151.2093); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"format": "jsonv2", "addressdetails": "1", "extratags": "1", "namedetails": "1",
		"zoom": "19", "lat": "-33.868800", "lon": "151.209300"}
	if path != "/reverse" {
		t.Errorf("path = %q", path)
	}
	for k, v := range want {
		if q.Get(k) != v {
			t.Errorf("%s = %q, want %q", k, q.Get(k), v)
		}
	}
}

// Answers without a place are reported as unknownPlaceError carrying the
// response, which TeslaMate keeps as raw of its "Unknown" address. Other
// failures are not.
func TestReverseUnknownPlace(t *testing.T) {
	old := minQueryInterval
	minQueryInterval = 0
	t.Cleanup(func() { minQueryInterval = old })

	for body, unknown := range map[string]bool{
		`{"error":"Unable to geocode"}`:                            true,
		`{"place_id":1,"display_name":"no osm object"}`:            true,
		`{"place_id":1,"osm_type":null,"osm_id":null}`:             true,
		`{"place_id":1,"osm_type":"node","osm_id":1,"address":{}}`: false,
	} {
		startFakeNominatim(t, &fakeNominatim{handler: func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, body)
		}})
		_, err := getAddressByProxy(1, 2)
		var u *unknownPlaceError
		if got := errors.As(err, &u); got != unknown {
			t.Errorf("%s: unknown place = %v (err %v), want %v", body, got, err, unknown)
			continue
		}
		if unknown && string(u.Raw) != body {
			t.Errorf("%s: raw = %s", body, u.Raw)
		}
	}

	startFakeNominatim(t, &fakeNominatim{handler: func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}})
	var u *unknownPlaceError
	if _, err := getAddressByProxy(1, 2); err == nil || errors.As(err, &u) {
		t.Errorf("HTTP 500 must be a plain error, got %v", err)
	}
}
