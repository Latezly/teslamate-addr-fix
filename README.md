# teslamate-addr-fix
To fix teslamate broken addresses caused by openstreetmap unavailability

[中文说明](README_CN.md)

## Notice

**Must create a [backup](https://docs.teslamate.org/docs/maintenance/backup_restore) before doing this.**


## Pre-requisite
- You have teslamate [broken address issue](https://github.com/adriankumpf/teslamate/issues/2956)

- You have access to openstreetmap.org **via your HTTP proxy**


## Demo

Before: (no start/destination info since OSM blocked)
![Before](demo/before.jpg)

After fixed:
![After](demo/after.jpg)

## Install Guide (Choose one only)

### 1. Docker Compose (Recommended)

- Ensure your HTTP proxy is set to **"allow LAN use"**, and find the **LAN IP:Port**. For example, a proxy LAN IP is set to `192.168.x.x`. Commonly **SHOULD NOT** be the localhost `127.x.x.x` or docker host `172.x.x.x`

- Modify teslamate docker compose file:

	```
	# Insert below 'database' section

	teslamate-addr-fix:
      image: waynejz/teslamate-addr-fix
      restart: always
      environment:
        - PROXY=http://192.168.0.100:7890    # Set your HTTP proxy
        - DATABASE_USER=teslamate
        - DATABASE_PASS=123456               # Copy from 'teslamate' section
        - DATABASE_NAME=teslamate
        - DATABASE_HOST=database
      depends_on:
        - database
	```

	If you have modified the other default values (such as DATABASE_HOST), then you should copy and replace them from 'teslamate' section as well.

- Then execute `docker-compose up -d` to recreate docker. This tool will run with teslamate in the same subnetwork. After serveral minutes, check your teslamate grafana drive graph if anything correct.

### 2. Binary Installation 

- Download this tool from [releases page](https://github.com/WayneJz/teslamate-addr-fix/releases). Ensure you download the right binary for your OS arch/version.

- Expose your teslamate postgres port to your host. If you are using docker compose, just simply add port in the .yml file, then execute `docker-compose up -d` to recreate docker.

	```
	database:
		image: postgres:14
		restart: always
		environment:
		- POSTGRES_USER=teslamate
		- POSTGRES_PASSWORD=xxxxxxxx
		- POSTGRES_DB=teslamate

		# add this
		ports:
		- 5432:5432 
	```

- Configure and turn your HTTP proxy on. You can either set the system proxy beforehand or set the proxy at runtime. System proxy setting is like:

	```
	# Your .bashrc/.zshrc

	export all_proxy=socks5://127.0.0.1:7890
	export http_proxy=http://127.0.0.1:7890
	export https_proxy=http://127.0.0.1:7890
	```

- Run the help command by `./teslamate-addr-fix -h`. At least you should specify your teslamate psql password, otherwise it cannot connect to teslamate database. The other arguments should be specified if not same as default.

	```
	Usage of ./teslamate-addr-fix:
	-db string
			teslamate psql database (default "teslamate")
	-dry-run
			with -retranslate: only log what would change, write nothing
	-fill-names
			give addresses without name, road and house number (shown as just the district in Grafana) a name from their area
	-host string
			teslamate psql host (default "127.0.0.1")
	-interval int
			interval (minutes) for running in daemon mode
	-lang string
			address language sent to openstreetmap, e.g. en, zh, de (default: follow teslamate's language setting)
	-logfile string
			also append logs to this file (empty: stdout only) (default "teslamate-addr-fix.log")
	-password string
			teslamate psql password
	-port string
			teslamate psql port (default "5432")
	-proxy string
			http proxy (default use system proxy)
	-relink
			with -retranslate: point addresses whose OSM object was replaced at the new object instead of skipping them
	-retranslate
			one-off: look up all existing addresses again in the -lang language, rewrite their text, then exit
	-timeout int
			timeout (seconds) of openstreetmap requests (default 5, or 30 with -retranslate)
	-user string
			teslamate psql user (default "teslamate")
	-useragent string
			User-Agent sent to openstreetmap (should identify the application) (default "teslamate-addr-fix (+https://github.com/WayneJz/teslamate-addr-fix)")
	```

- Follow the instruction and start fixing. Run the program with arguments such as `./teslamate-addr-fix -password 123456` , and the log will be printed to the console and appended to `teslamate-addr-fix.log` (change with `-logfile`, or `-logfile ""` to disable the file)

- After the program finished, check your teslamate grafana drive graph if anything correct.


### 3. Native Docker (Not recommended)

Of course you can use docker separately to run this tool, but since the tool has not join your teslamate subnetwork without docker compose, it could be hard and not recommended.

- To run as native docker, the preparation includes **"allow LAN use"** AND **"exposing teslamate postgres port to your host"**, see content above for details

- Pull the image and run in daemon mode:

	```
	docker pull waynejz/teslamate-addr-fix:latest

	docker run --name 'teslamate-addr-fix' \
	-e PROXY='http://192.168.0.100:7890' \ 
	-e DATABASE_USER='teslamate' \
	-e DATABASE_PASS='123456' \
	-e DATABASE_NAME='teslamate' \
	-e DATABASE_HOST='192.168.0.100' \
	-e DATABASE_PORT='5432' \
	-d waynejz/teslamate-addr-fix
	```

	Note both the `PROXY` and `DATABASE_HOST` should be LAN IPs. If encountered with syntax error, merge into one line and remove slashes and try again. 

- If run successfully, check your teslamate grafana drive graph if anything correct after serveral minutes.

## FAQ

- Q: My docker has problems when running, does the docker has other parameters to adjust?

	A: Extra parameters below can be set if necessary (DO NOT set if run properly):

	```
	- OSM_TIMEOUT=5          # timeout of openstreetmap requests (default 5 seconds, 30 with -retranslate)
	- DATABASE_PORT=5432     # port of teslamate postgres (default 5432)
	- INTERVAL=5             # interval for running in daemon mode (default 5 minutes)
	- LOG_FILE=/app/fix.log  # also write logs to this file (default: stdout only)
	- OSM_USER_AGENT=...     # User-Agent sent to openstreetmap (default identifies this tool, as Nominatim requires)
	- OSM_LANGUAGE=en        # address language (default: follow the language set in teslamate, also when changed later)
	- FILL_NAMES=true        # name unnamed places after their area (see FAQ), default off
	```

	After adjust, a restart is required to take effect.

- Q: This program has no log output, is it running correctly?

	A: Check the logs with `docker logs teslamate-addr-fix` (docker) or the console / `teslamate-addr-fix.log` (binary). A `started` line is printed on startup; after that, lines are only printed when an address is fixed or a lookup fails. If there is nothing to fix, nothing more is printed.

- Q: The addresses have been fixed, why I still cannot see the drive map?

	A: Drive map in Grafana is a frontend feature, so ensure your working computer (not NAS server) has access to openstreetmap, through web proxy if necessary.

- Q: How do I build the image from source in docker compose (e.g. when the published image is outdated)?

	A: Replace `image:` with a `build:` section. `pull_policy: build` keeps `docker compose pull` from trying to pull the locally built image. If `proxy.golang.org` is unreachable (e.g. in mainland China), set the `GOPROXY` build arg to a mirror, and `ALPINE_MIRROR` to an Alpine package mirror if the Alpine CDN is slow:

	```
	teslamate-addr-fix:
	  build:
	    context: https://github.com/Latezly/teslamate-addr-fix.git#main
	    dockerfile: dockerfile
	    args:
	      - GOPROXY=https://goproxy.cn,direct
	      - ALPINE_MIRROR=https://mirrors.aliyun.com/alpine
	  image: teslamate-addr-fix:local
	  pull_policy: build
	  ...
	```

- Q: How do I switch existing addresses to another language (e.g. Chinese)?

	A: Run a one-off retranslation. It looks up every stored address again in the given language (in batches of 50, like TeslaMate does when its language setting changes) and rewrites the text columns (display name, name, road, neighbourhood, city, county, state, country). House numbers, postcodes and coordinates are kept. **Back up first.** Preview with `-dry-run`, then run it for real:

	```
	# docker compose (the running container is not affected)
	docker compose run --rm -e OSM_LANGUAGE=zh teslamate-addr-fix -retranslate -dry-run
	docker compose run --rm -e OSM_LANGUAGE=zh teslamate-addr-fix -retranslate

	# binary
	./teslamate-addr-fix -password 123456 -lang zh -retranslate
	```

	Without a language it uses TeslaMate's language setting. Addresses added later use `OSM_LANGUAGE` (or TeslaMate's setting), so set the same language there to keep them consistent. Running it again only changes rows that differ, so an interrupted run can simply be repeated.

	If OSM has replaced a place (its old id is gone and the same coordinates now give a different object), that address is skipped and the log says `osm object changed (way/1 -> way/2)`. Add `-relink` to point such addresses at the new object instead: all columns are rewritten from it, the address keeps its id so drives and charges stay linked, and it is skipped if the new object is already stored as another address. Preview with `-dry-run` too.

- Q: Many places show up in Grafana as just the district (e.g. "Some District"). Can they get a name?

	A: Grafana labels a place as "name (or road + house number), city". Unnamed roads and areas have neither, so only the city is left; TeslaMate itself stores no name for them. With `FILL_NAMES=true` (`-fill-names`) such addresses get the most specific part of their display name as name, e.g. "Some Village, Some District" instead of "Some District". Only addresses without name, road and house number are touched, so "road number" labels stay as they are. In daemon mode this runs every round without any OSM request, so addresses TeslaMate adds later are named too. With `-retranslate` the name is recomputed in the new language.

	`-retranslate` never replaces an existing name with nothing, with or without this option: if OSM has no name for a place, the current one is kept.

## Disclaimer

Only use this program after properly created backups, I am **not** responsible for any data loss or software failure related to this.

This project is only for study purpose, and **no web proxy (or its download link) provided**. If the network proxy is used in violation of local laws and regulations, the user is responsible for the consequences.

When you download, copy, compile or execute the source code or binary program of this project, it means that you have accepted the disclaimer as mentioned.