# teslamate-addr-fix

[English](README.md)

本项目解决因 openstreetmap 被封禁而导致 teslamate 地址丢失的问题

## 注意

**在使用之前必须进行 [备份](https://docs.teslamate.org/docs/maintenance/backup_restore).**


## 前提条件
- 您也遇到了 teslamate [地址丢失的问题](https://github.com/adriankumpf/teslamate/issues/2956)

- 您有 **HTTP 代理** 可访问 openstreetmap.org

## 演示

修复前: (没有 start/destination 信息, 因 openstreetmap 被封禁)
![Before](demo/before.jpg)

修复后:
![After](demo/after.jpg)

## 安装教程 (任选其一)

### 1. Docker Compose 安装 (推荐)

- 确保您的 HTTP 代理已设置成 **"允许来自局域网的连接"**, 然后找到 **局域网 IP:端口**. 例如, 一个代理的局域网 IP 为 `192.168.x.x`. 通常情况下, 局域网 IP **不会是** 本机地址 `127.x.x.x` 或者 docker 内部地址 `172.x.x.x`

- 修改 teslamate 的 docker compose 文件:

	```
	# 在 'database' 部分之后插入下列代码

	teslamate-addr-fix:
      image: waynejz/teslamate-addr-fix
      restart: always
      environment:
        - PROXY=http://192.168.0.100:7890    # 设置你的 HTTP 代理
        - DATABASE_USER=teslamate
        - DATABASE_PASS=123456               # 从 'teslamate' 对应部分复制
        - DATABASE_NAME=teslamate
        - DATABASE_HOST=database
      depends_on:
        - database
	```

	如果你改变了 teslamate 的其他默认值 (例如 DATABASE_HOST), 那你也应该从 'teslamate' 对应部分复制并替换它们.

-  然后执行 `docker-compose up -d` 重建 docker. 本工具会在同一个子网下和 teslamate 一起运行. 几分钟后, 你可以查看 teslamate grafana 的 drive graph 检查是否修复. 


### 2. 二进制程序安装

- 从 [releases page](https://github.com/WayneJz/teslamate-addr-fix/releases) 下载本工具. 确保你下载的工具和你的系统架构/版本一致.

- 将 teslamate postgres 数据库端口暴露给主机. 如果你是用 docker compose 安装的, 直接在 .yml 文件中填充端口即可, 然后执行 `docker-compose up -d` 重建 docker.

	```
	database:
		image: postgres:14
		restart: always
		environment:
		- POSTGRES_USER=teslamate
		- POSTGRES_PASSWORD=xxxxxxxx
		- POSTGRES_DB=teslamate

		# 加入这两行
		ports:
		- 5432:5432 
	```

- 配置并启动 HTTP 代理. 您可以提前配置系统代理, 或者在运行时再指定代理. 系统代理的设置类似这样:

	```
	# Your .bashrc/.zshrc

	export all_proxy=socks5://127.0.0.1:7890
	export http_proxy=http://127.0.0.1:7890
	export https_proxy=http://127.0.0.1:7890
	```

- 执行帮助指令 `./teslamate-addr-fix -h`. 您至少需要指定 teslamate 的 postgres 数据库密码, 否则程序无法连接到 teslamate 的数据库. 其他参数如果和默认值不同的话也需要指定.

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

- 根据指示填充参数然后开始修复. 指定参数执行程序, 比如 `./teslamate-addr-fix -password 123456`, 日志会输出到控制台, 并追加写入 `teslamate-addr-fix.log` (可用 `-logfile` 修改, `-logfile ""` 表示不写文件)

- 当程序执行完成后, 查看 teslamate grafana 的 drive graph 检查是否修复.


### 3. 原生 Docker 安装 (不推荐)

当然你可以使用原生 docker 分开运行本工具, 但因为不是在 docker compose 中安装, 本工具未和 teslamate 加入同一子网, 该方法可能比较困难且不推荐.

- 为了原生 docker 运行本工具, 准备工作包括 **"允许来自局域网的连接"** 和 **"将 teslamate postgres 数据库端口暴露给主机"**, 详情参考上述内容.

- 拉取镜像并使用后台模式运行:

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

	注意: `PROXY` 和 `DATABASE_HOST` 都应该是局域网 IP. 如果遇到了语法错误, 将上述多行合并为一行命令并去掉斜杠后重试.

- 如果运行成功, 等待几分钟后查看 teslamate grafana 的 drive graph 检查是否修复.

## FAQ

- Q: 我的 docker 运行有问题, 有一些额外参数可以调整吗?

	A: 如有必要, 下列额外参数可以调整 (如果运行正常不要设置):

	```
	- OSM_TIMEOUT=5          # openstreetmap 请求超时时间 (默认 5 秒, -retranslate 时 30 秒)
	- DATABASE_PORT=5432     # teslamate postgres 端口 (默认 5432)
	- INTERVAL=5             # 后台模式的检查间隔 (默认 5 分钟)
	- LOG_FILE=/app/fix.log  # 同时把日志写入该文件 (默认只输出到 stdout)
	- OSM_USER_AGENT=...     # 发给 openstreetmap 的 User-Agent (默认标识本工具, 这是 Nominatim 的要求)
	- OSM_LANGUAGE=zh        # 地址语言 (默认跟随 teslamate 中设置的语言, 之后修改也会自动跟随)
	- FILL_NAMES=true        # 给无名地点用所在区域命名 (见 FAQ), 默认关闭
	```

	调整后, 必须重启以生效.

- Q: 该程序没有日志输出, 运行正常吗?

	A: Docker 用 `docker logs teslamate-addr-fix` 查看日志, 二进制程序看控制台或 `teslamate-addr-fix.log`. 启动时会输出一行 `started`, 之后只有修复成功或查询失败时才会输出. 如果没有需要修复的数据, 就不会有更多输出.

- Q: 地址都成功被修复了, 为什么我还是看不到 drive map?

	A: Grafana drive map 是一个前端特性, 所以应确保你的工作电脑 (而不是 NAS 服务器) 能访问 openstreetmap, 如有必要应当通过网络代理.

- Q: 如何在 docker compose 中从源码构建镜像 (例如发布的镜像版本较旧)?

	A: 把 `image:` 换成 `build:` 配置. `pull_policy: build` 可避免 `docker compose pull` 去拉取本地构建的镜像. 如果访问不了 `proxy.golang.org` (例如在中国大陆), 通过 `GOPROXY` 构建参数指定镜像源; Alpine 官方源较慢时, 可通过 `ALPINE_MIRROR` 指定 Alpine 软件包镜像源:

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

- Q: 如何把已有地址切换为另一种语言 (例如中文)?

	A: 执行一次性的重新翻译. 它会用指定语言把所有已有地址重新查询一遍 (像 TeslaMate 切换语言时一样, 每 50 个一批), 并重写文字字段 (完整地址, 名称, 道路, 街区, 城市, 区县, 省份, 国家). 门牌号, 邮编和坐标保持不变. **执行前请先备份.** 先用 `-dry-run` 预览, 再正式执行:

	```
	# docker compose (不影响正在运行的容器)
	docker compose run --rm -e OSM_LANGUAGE=zh teslamate-addr-fix -retranslate -dry-run
	docker compose run --rm -e OSM_LANGUAGE=zh teslamate-addr-fix -retranslate

	# 二进制程序
	./teslamate-addr-fix -password 123456 -lang zh -retranslate
	```

	不指定语言时使用 TeslaMate 中设置的语言. 之后新增的地址使用 `OSM_LANGUAGE` (或 TeslaMate 的设置), 所以要在那里设置相同的语言才能保持一致. 重复执行只会修改有差异的行, 中断后直接再执行一次即可.

	如果 OSM 替换了某个地点 (旧 id 已不存在, 同一坐标查到另一个对象), 该地址会被跳过, 日志显示 `osm object changed (way/1 -> way/2)`. 加上 `-relink` 可把这类地址改为指向新对象: 所有字段按新对象重写, 地址 id 不变, 所以行程和充电记录的关联不受影响; 如果新对象已作为另一条地址存在则跳过. 同样建议先加 `-dry-run` 预览.

- Q: 很多地点在 Grafana 里只显示区名 (例如 "某某区"), 能显示名称吗?

	A: Grafana 按 "名称 (没有则用道路 + 门牌号), 城市" 显示地点. 无名道路和区域两者都没有, 只剩城市; TeslaMate 本身也不给它们存名称. 设置 `FILL_NAMES=true` (`-fill-names`) 后, 这类地址会用完整地址里最具体的一段作为名称, 例如显示 "某某村, 某某区" 而不是 "某某区". 只处理名称, 道路和门牌号都为空的地址, 所以 "道路 门牌号" 的显示不受影响. 后台模式下每轮都会执行, 不请求 OSM, 所以 TeslaMate 之后新增的地址也会被命名. 配合 `-retranslate` 时名称会按新语言重新计算.

	无论是否开启该选项, `-retranslate` 都不会把已有名称改为空: OSM 没有该地点的名称时保留原名称.

## 免责声明

仅当完整创建了备份后才能使用本程序, 本人**不对因使用本程序造成的任何数据丢失或程序错误负责**.

本项目仅供学习交流使用, **不提供任何网络代理及其下载链接**. 如违反当地法律法规使用网络代理的, 造成的后果由使用者负责.

当您下载, 复制, 编译或运行本项目的源代码或二进制程序时, 即代表您同意上述免责声明.