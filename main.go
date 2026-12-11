package main

import (
	"flag"
	"io"
	"log"
	"os"
	"strconv"
	"time"
)

var (
	timeout  int
	proxy    string
	ua       string
	host     string
	port     string
	user     string
	db       string
	password string
	interval int
	logFile  string
	lang     string

	retranslate bool
	relink      bool
	dryRun      bool

	// followLanguage is set when no language was given: osmLanguage then
	// tracks TeslaMate's language setting, re-read every round.
	followLanguage bool
)

const defaultLogFile = "teslamate-addr-fix.log"

// UA identifies this tool to Nominatim, as its usage policy requires
// (https://operations.osmfoundation.org/policies/nominatim/). Faking a browser
// User-Agent violates the policy and gets blocked more readily.
const UA = "teslamate-addr-fix (+https://github.com/WayneJz/teslamate-addr-fix)"

func init() {
	flag.StringVar(&proxy, "proxy", "", "http proxy (default use system proxy)")
	flag.IntVar(&timeout, "timeout", 0, "timeout (seconds) of openstreetmap requests (default 5, or 30 with -retranslate)")
	flag.StringVar(&lang, "lang", "", "address language sent to openstreetmap, e.g. en, zh, de (default: follow teslamate's language setting)")
	flag.StringVar(&ua, "useragent", UA, "User-Agent sent to openstreetmap (should identify the application)")

	flag.StringVar(&host, "host", "127.0.0.1", "teslamate psql host")
	flag.StringVar(&port, "port", "5432", "teslamate psql port")
	flag.StringVar(&user, "user", "teslamate", "teslamate psql user")
	flag.StringVar(&db, "db", "teslamate", "teslamate psql database")
	flag.StringVar(&password, "password", "", "teslamate psql password")
	flag.IntVar(&interval, "interval", 0, "interval (minutes) for running in daemon mode")
	flag.StringVar(&logFile, "logfile", defaultLogFile, "also append logs to this file (empty: stdout only)")
	flag.BoolVar(&retranslate, "retranslate", false, "one-off: look up all existing addresses again in the -lang language, rewrite their text, then exit")
	flag.BoolVar(&relink, "relink", false, "with -retranslate: point addresses whose OSM object was replaced at the new object instead of skipping them")
	flag.BoolVar(&fillNames, "fill-names", false, "give addresses without name, road and house number (shown as just the district in Grafana) a name from their area")
	flag.BoolVar(&dryRun, "dry-run", false, "with -retranslate: only log what would change, write nothing")
}

func loadEnvInDocker() {
	if os.Getenv("TESLAMATE_ADDR_FIX_ENV") != "docker" {
		return
	}
	getEnvStr("PROXY", &proxy)
	getEnvStr("OSM_USER_AGENT", &ua)
	getEnvStr("OSM_LANGUAGE", &lang)
	getEnvInt("OSM_TIMEOUT", &timeout)
	getEnvStr("DATABASE_HOST", &host)
	getEnvStr("DATABASE_PORT", &port)
	getEnvStr("DATABASE_USER", &user)
	getEnvStr("DATABASE_NAME", &db)
	getEnvStr("DATABASE_PASS", &password)
	getEnvInt("INTERVAL", &interval)
	getEnvBool("FILL_NAMES", &fillNames)

	// In docker, log to stdout only so `docker logs` shows everything and
	// the docker log driver takes care of rotation.
	logFile = ""
	getEnvStr("LOG_FILE", &logFile)

	// below only for docker
	if interval == 0 {
		interval = 5
	}
}

func main() {
	flag.Parse()
	loadEnvInDocker()

	setupLog()

	if password == "" {
		// Exit non-zero so docker reports the container as failed instead
		// of a clean exit.
		log.Fatal("must specify teslamate database password (-password, or DATABASE_PASS in docker)")
	}

	if err := initPSql(host, port, user, password, db); err != nil {
		log.Fatalf("connect to teslamate database failed: %v", err)
	}
	if err := initProxyCli(proxy, osmTimeout(timeout, retranslate)); err != nil {
		log.Fatalf("invalid proxy %q: %v", proxy, err)
	}
	if lang == "" {
		followLanguage = true
		lang = teslamateLanguage()
	}
	osmLanguage = lang

	if retranslate {
		st, err := retranslateAddresses(dryRun, relink)
		log.Printf("retranslate finished: %v", st)
		if err != nil {
			log.Fatalf("retranslate stopped: %v (rows updated so far are kept; run again to continue)", err)
		}
		return
	}

	log.Printf("started, db=%v@%v:%v/%v, interval=%v min, language=%q (following teslamate: %v), fill_names=%v",
		user, host, port, db, interval, osmLanguage, followLanguage, fillNames)

	runRound()

	if interval > 0 {
		for range time.Tick(time.Minute * time.Duration(interval)) {
			runRound()
		}
	}
}

// setupLog writes logs to stdout and, if logFile is set, appends them to
// that file as well. The file is appended to rather than truncated, so logs
// of earlier runs are kept.
func setupLog() {
	log.SetFlags(log.LstdFlags | log.Lshortfile)
	log.SetOutput(os.Stdout)
	if logFile == "" {
		return
	}
	f, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if err != nil {
		log.Printf("cannot open log file %v, logging to stdout only: %v", logFile, err)
		return
	}
	log.SetOutput(io.MultiWriter(os.Stdout, f))
}

// osmTimeout returns the OSM request timeout in seconds: the configured one
// if set, otherwise 5 for single reverse lookups and 30 for -retranslate,
// whose batched /lookup requests of 50 places take longer (TeslaMate itself
// waits 30 seconds).
func osmTimeout(configured int, retranslate bool) int {
	switch {
	case configured > 0:
		return configured
	case retranslate:
		return 30
	default:
		return 5
	}
}

func runRound() {
	if followLanguage {
		followTeslamateLanguage()
	}
	if err := fixBrokenAddresses(); err != nil {
		log.Printf("repair round stopped early, will retry next round: %v", err)
	}
	if fillNames {
		if _, err := fillMissingNames(); err != nil {
			log.Printf("filling names failed, will retry next round: %v", err)
		}
	}
}

func getEnvStr(env string, str *string) {
	if val := os.Getenv(env); val != "" {
		*str = val
	}
}

func getEnvBool(env string, b *bool) {
	if val := os.Getenv(env); val != "" {
		if v, err := strconv.ParseBool(val); err == nil {
			*b = v
		}
	}
}

func getEnvInt(env string, num *int) {
	if val := os.Getenv(env); val != "" {
		if n, err := strconv.Atoi(val); err == nil {
			*num = n
		}
	}
}
