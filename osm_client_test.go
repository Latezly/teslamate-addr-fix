package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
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
	old := osmReverseURL
	osmReverseURL = srv.URL + "/reverse?lat=%.6f&lon=%.6f&format=json"
	t.Cleanup(func() { osmReverseURL = old })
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
