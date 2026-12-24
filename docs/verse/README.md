# Verse 语音扩展与渠道同步维护指南

本分支在 [New API v1.0.0-rc.53](https://github.com/QuantumNous/new-api/commit/0143253591179419b6a1a374ee8e350018dd6c66) 上加入 OpenRouter 语音估算计费及两个渠道同步按钮。上次对照版本为 [rc.21](https://github.com/QuantumNous/new-api/commit/bde9b2f44887d34ec54799ae191d50f97914359e)。首次修改日期为 2026-12-22。网关版本号由 Git 标签生成，规则见[网关版本号](#网关版本号)。以实际完整提交和制品摘要辨别版本。

## 审查边界

| 文件或目录 | 用途 |
| --- | --- |
| `router/relay-router.go` | 在 SetRelayRouter 中分流语音价格查询、安装查询路由与读体限制、在原生分发后接管 OpenRouter 与 `soullink-direct` 渠道并注册 `/v1/audio/alignments` |
| `controller/option.go` | 在原有管理选项 GET 中声明支持按模型更新，PUT 增加可选的 `verse_prices`。保留原权限和管理审计 |
| `model/verse_prices.go`、`controller/verse_prices_test.go` | 在原生价格事务内合并指定模型的单项改动，复用锁、价格校验与缓存更新。覆盖最后一次读取后外部改价的回归 |
| `web/src/features/channels/index.tsx` | 唯一改动的上游前端文件。导入组件，在 Actions 中渲染一次 |
| `router/verse_speech.go`、`relay/verse/openrouter/` | 新增 OpenRouter 语音路由辅助函数、目录、合成、价格、计费、Generation 归属和 Go 测试 |
| `router/verse_direct.go`、`relay/verse/direct/` | 新增 `soullink-direct/` 自托管语音扩展，支持 `POST /v1/audio/speech` 流式透传、`POST /v1/audio/alignments` 对齐透传与原生按次计费及 Go 测试 |
| `web/src/features/channels/verse/` | 新增组件和测试。复用 Button、useAuthStore、hasPermission、useTranslation、官方 HTTP 客户端和列表查询键 |
| `ops/verse/` | 独立交付的宿主机程序、配置片段和测试 |
| `.github/workflows/verse-checks.yml`、`docs/verse/` | 只读 PR 校验及维护文档 |

保留模块路径、上游语言包、Dockerfile 和工作流。Fork 不增加数据库迁移，不改共享重试、钱包、计费会话或缓存。新版本执行所选上游版本的启动迁移。宿主机程序与网关独立部署，兼容组合为同一提交的网关、React 界面、会话校验服务、两套同步程序及代理片段。混合版本需先在隔离环境验证。

## 公开仓库约定

本仓库公开，代码、测试、文档、提交说明、PR 标题与正文、评论和 CI 日志任何人都能看到。仓库已开启 GitHub 密钥扫描和推送拦截。

* 禁止写入真实 IP 和域名、任何 API Key、token、密码、Cookie、TOTP 或恢复码、私有配置内容、发布回执、线上数据和用户信息。
* 示例使用 `example.invalid`、`127.0.0.1`、文档网段 `203.0.113.0/24` 或 `fixture` 等占位。真实值只放宿主机私有配置或维护者本机的私有目录。
* 提交后、推送前运行 `python3 -B ops/verse/tests/public_guard.py`。它检查官方基线以来新增的行和提交说明，发现公网 IPv4、常见凭据格式或禁用名称时失败，只输出位置和类别，不输出命中的值。
* 禁用名称是不能公开的真实主机和内部标识，每行一个，不区分大小写。本机通过 `VERSE_PUBLIC_DENYLIST_FILE` 指向私有文件，CI 读取仓库 Secret `VERSE_PUBLIC_DENYLIST`。名单本身不得提交。
* `Verse checks` 在每个 PR 上运行同一检查，并检查 PR 标题和正文。修改 PR 正文不会自动重跑，改完后手动重跑或推送新提交。
* 检查失败或推送被拦截时不得绕过，先移除再推送。敏感内容已经推送时按泄露处理：立即轮换相关凭据，再清理分支。

## 运行约定

* 通过 `VERSE_OPENROUTER_CHANNEL_ID` 注入受管标识，须与同步配置一致。校验启用状态、OpenRouter 类型和 `http://caddy:18443/api` 出口。网关只读挂载宿主机的 `tts/catalog` **目录**至 `/tts/catalog`，不要绑定单个文件。热替换按文件身份、大小与修改时间识别。快照整体验证失败时沿用上次有效快照，每次重新检查授权。首次缺失则拒绝。文件异常应检查同步记录。
* `GET /v1/models?output_modalities=speech` 返回价格，`GET /v1/audio/speech/models` 返回音色目录。详情在后者追加模型 ID。供应商能力见 `GET /v1/models/{author}/{slug}/endpoints`。上述接口与 Generation 共用当前令牌、分组、渠道与目录校验，按令牌生成的响应禁止共享缓存。其他模型查询保持上游逻辑。
* `POST /v1/audio/speech` 在解压后、分发前限 25 MiB。非目标仍按上游分发和重试。渠道模型和普通、自动分组必须排除原生重试误选受管渠道的组合，尤其是同名模型。接管后只发一次原始 JSON，禁用连接复用、重定向和回落。出口代理负责认证，语音扩展不传递客户端或渠道凭据。合成响应中的临时链接照原样返回，不记录签名值。
* 仅输入价按 Unicode 字符数，只有输出价按 10 秒，双价按官方输入 Token 估计加 250 个输出 Token，双零免费。多说话人拼接各段 text，忽略附加指令的费用。按单价计算美元，再乘原生额度单位和生效分组倍率，使用原生受检舍入，溢出即拒绝。正价格可能舍入到零。估算额 Q 在请求前固定，实际预扣 H 可为零。供应商账单可高于或低于估算。
* 2xx 首个非空片段在写客户端之前确定收费，包括心跳。结束或中断才结算一次 Q，并分别尝试统计与写消费记录。明确未发出、明确拒绝及正常空响应只通过原生机制退还实际预扣。错误响应须带可辨认的供应商错误结构，代理 502、504、丢失响应等未确认状态只保留 H 并告警。无自动追账。结算异常、消费日志失败、批次失败或崩溃均须人工对照原请求、资金、统计及日志，禁止重发、重复结算或按 Q 推断实际扣款。
* `GET /v1/generation?id=...` 只查询本版本新请求。先在 `model.LOG_DB` 核实全局唯一消费记录及原用户、令牌、渠道、模型、请求路径和估算标记，再查原出口。读取上游费用不会改账。消费日志未写、已清理、标记冲突、令牌失效或额度耗尽均会导致不可查。发布前核对消费日志开关及留存策略。历史消费日志保留。
* `soullink-direct/` 自托管语音渠道为 OpenAI 类型（手工维护，不接同步脚本，不受渠道 1、2 写入保护限制），按需设置可选环境变量 `VERSE_SOULLINK_DIRECT_CHANNEL_IDS`（逗号分隔渠道 ID）钉死渠道范围。渠道须配置 `model_mapping` 去掉 `soullink-direct/` 前缀后再发给上游；缺少映射时直接拒绝。
* 三个 `soullink-direct/*` 模型（语音合成、转写、强制对齐）均在原生模型定价中显式设为按次计价 `ModelPrice = 0`，不依赖 `SelfUseModeEnabled` 或 `AcceptUnsetRatioModel` 放行。转写（`POST /v1/audio/transcriptions`）走原生转写链路（客户端上传 `.wav` 文件且保持 `CountToken=true`）；合成（`POST /v1/audio/speech`）与强制对齐（`POST /v1/audio/alignments`）由 `relay/verse/direct` 接管：合成按上游流式边收边转发并保留 `X-Audio-Sample-Rate`、`X-Audio-Channels`、`X-Audio-Format` 等响应头（入口代理配 `flush_interval -1`）；对齐按原样 JSON 转发至上游 `/align`。每次成功均走原生计费、累计请求次数并写入一条零额度消费日志。

## 网关版本号

仓库中的 `VERSION` 保持为空，不写死版本号。构建前由 [`ops/verse/tests/version.sh`](../../ops/verse/tests/version.sh) 按构建提交生成，脚本中的 `base` 记录当前官方基线。

| 构建 | `VERSION` | 镜像标签 |
| --- | --- | --- |
| 正式发布 `release` | 用 `git describe --tags --exact-match` 读取构建提交上的附注标签 `v1.0.0-rc.53+verse.N`。缺少标签、只有轻量标签、编号不合法、基线不符或同一提交有多个此类标签时，脚本失败并中止构建 | `rc.53-verse.N` |
| CI 与评审 `review` | 有合法标签时同上。没有时为 `v1.0.0-rc.53+verse.dev.<12 位短 SHA>` | `rc.53-verse.dev.<12 位短 SHA>` |

* 同一官方基线每发布一次网关，N 加 1，从 1 开始。当前线上为 `v1.0.0-rc.53+verse.1`，下一次发布为 `v1.0.0-rc.53+verse.2`。标签打在该次发布的构建提交上，推送后不移动、不删除，编号不复用。
* 升级官方基线后 N 从 1 重新开始。同时更新 `version.sh` 的 `base` 与 `baseline.sh` 的 `official`。
* Docker 镜像标签不能含 `+`。去掉 `v1.0.0-` 前缀并把 `+` 换成 `-`，例如 `rc.53-verse.1`。完整版本号写入 `org.opencontainers.image.version` 标记。镜像标签只用于辨认，部署仍按镜像摘要锁定。
* `ops/verse/` 下的宿主机同步程序、触发服务及其配置单独用完整提交 SHA 记录版本，不使用网关版本号。`ops/verse/tests/` 中的 `version.sh` 和 `build-web.sh` 只是网关构建辅助脚本，不随宿主机程序部署。
* 正式标签使用附注标签，先推送到 origin，再拉取到构建机。打标签和推送标签均需另行授权。
* 首个网关版本 `v1.0.0-rc.53+verse.1` 对应 `08b343259a83a9831502d017c434a36445bf52bd`。该提交早于 `version.sh`，补打的标签只用于对照，不按本流程重新构建。

## 从源码构建与验证

使用 Go 1.26.12、Bun 1.4.4 和包含 relaykit、tokenkit、pluginkit 的完整源码。只对新的临时目录写版本号。下列命令在仓库根目录使用，构建前将 HEAD 固定为审核通过的提交。不得将私有文件放入构建上下文。正式发布使用 `mode=release`，CI 和评审构建改为 `mode=review`。

```sh
set -eu
mode=release
sha=$(git rev-parse HEAD)
# 拉取 origin 上的网关标签。本地同名标签指向不同对象时 fetch 失败，须先查明原因
git fetch --no-tags origin 'refs/tags/*:refs/tags/*'
# 在导出前生成版本号，没有合法标签时正式发布在此失败
version=$(sh ops/verse/tests/version.sh "$mode" "$sha")
image_tag=$(printf '%s\n' "$version" | sed 's/^v[0-9][0-9.]*-//; s/+/-/g')
tmp=$(mktemp -d)
git archive "$sha" | tar -xf - -C "$tmp"
printf '%s\n' "$version" > "$tmp/VERSION"
# 在临时上下文生成构建入口，原 Dockerfile 保持原样
sed '/^RUN DISABLE_ESLINT_PLUGIN=/c\
COPY ops/verse/tests/build-web.sh /build/build-web.sh\
RUN sh /build/build-web.sh' "$tmp/Dockerfile" > "$tmp/Dockerfile.verse"
docker build -f "$tmp/Dockerfile.verse" --platform linux/amd64 --label "org.opencontainers.image.revision=$sha" \
  --label "org.opencontainers.image.version=$version" -t "verse-gateway:$image_tag" "$tmp"
git archive -o "$tmp/verse-host-$sha.tar.gz" "$sha" ops/verse docs/verse
bash ops/verse/tests/baseline.sh "$sha"
python3 -B -m unittest discover -s ops/verse/tests -v
(cd web && bun install --frozen-lockfile && bun check -b && bun run test && bun run build)
export GOWORK=off
for module in . relaykit tokenkit pluginkit; do
  (cd "$module" && go vet ./... && go build ./...)
done
make test
go test -race ./relay/verse/openrouter ./relay/verse/direct
go test ./controller -run '^TestVersePrice'
```

版本号只由 `version.sh` 生成，不要手写。rc.53 的前端通过局部变量读取 import.meta.env，仅设置环境变量会让页面 revision 落为 0000。构建脚本沿用官方 Rsbuild 配置，只向客户端提供公开版本与生产模式。读回页面 data-build-rev 及 /api/status 对照验证。可在临时上下文中在 web 下运行 sh ../ops/verse/tests/build-web.sh，再按 Dockerfile 的 GOEXPERIMENT、PGO 与 ldflags 交叉编译 Linux 二进制，将其和三个许可文件放入相同的 Debian 运行阶段。记录工具链、构建命令、基础镜像摘要、对应源码及两个独立制品的摘要。核对实际镜像内无脚本、宿主机配置和 Docker 接口，运行时无宿主机管理权限。

独立的数据库测试仅允许在网络断开的一次性命名空间执行。提供空白的 PostgreSQL 数据库 speechlog 和 MySQL 数据库 speech，并在该隔离环境执行 `VERSE_TEST_ISOLATED_DB=1 go test -count=1 -run '^TestGenerationOwnership$' -v ./relay/verse/openrouter`。它会创建测试日志表并执行 SQLite、PostgreSQL 和 MySQL 三种方言的归属用例。禁止指向生产或业务库。另测独立日志库。

## 宿主机安装映射

以下源路径相对于 `ops/verse/`。停止相关的写入并检查依赖后才可替换。使用 root 管理的文件，私有配置目录模式 0700、文件 0600。分开保管两枚管理令牌、登录及出口凭据。程序、单元和片段中不得存放凭据。

| 仓库源 | 目标与检查 |
| --- | --- |
| `sync/{sync_openrouter_newapi.py,sync_cerebras_prices.py,catalog_guard.py}` 和 `sync/tts/catalog.py` | 按相对目录放入 `/opt/openrouter-gateway/`，保留 `tts/catalog/speech.json` 和私有目录。两个程序共用该目录上的互斥文件锁，保留 Docker 名称、管理 API 和既有 PostgreSQL 写保护 |
| `sync/catalog_guard.sql` | 供对照既有对象定义。已配置的数据库禁止重复加载。确认 approval、guard_models 和渠道触发器启用，禁止直接放开手动写入 |
| `trigger/handler.py` | `/usr/local/lib/verse-ui/handler.py`，仅限 verse-sync-ui 身份和 AF_UNIX。不得获得 Docker、数据库、令牌文件或任意命令执行权限 |
| `systemd/verse-ui.conf` | `/etc/sysusers.d/verse-ui.conf`，核对受限用户与组 |
| `systemd/*.service`、`*.timer`、`*.socket`、`*.path` | `/etc/systemd/system/` 同名文件。核查宿主机 Caddy 卷实际路径及访问权限。校验单元后再重载。保留两个原四小时日历、随机延迟和 Persistent 设置，检查补跑风险 |
| `examples/*.env.example` | 去掉 .example 后放入 `/opt/openrouter-gateway/private/`，填入实际 HTTPS Origin、各自的 Root ID 和各自的令牌。不要覆盖其他私有文件 |
| `caddy/*.caddy` | 将片段以只读方式提供给 Caddy，按下一节嵌入私有配置，显式设置 VERSE_HOST 和 VERSE_RELAY。不得暴露内部端口和套接字 |

脚本沿用管理 API 的 GET 和 PUT。OpenRouter 管理现有模型、价格及语音目录，Cerebras 管理独立前缀，并仅追加已验证价格的模型。两者分别使用 `newapi-sync.env` 和 `cerebras-sync.env`。保留未受管项、分组倍率和渠道密钥，不把未核实的价格当作免费。手动改过的受管价格可被下一次有效同步覆盖。语音目录先成对校验再原子发布。后续渠道写入或读回失败时任务失败，保留已生效的目录，继续按授权交集提供服务。先核实当前任务及分段写入结果，再决定恢复方式。

* 每轮实际同步前后都要将管理接口返回的模型、分组和启用状态与 PostgreSQL 的 `channels`、`abilities` 逐项核对。即使名单未变，路由缺失、多余或状态不符也会报错。原生渠道和路由分两步提交。出现差异时暂停对应任务，查明原写入和一次许可状态，经确认后用原生渠道维护操作重建路由，复核数据库及网关缓存，再恢复任务。禁止盲目重发。
* 两套程序共用文件锁，逐项 PUT 前重读、写后核对。仅靠整表重读会丢失最后一次 GET 后其他人保存的价格，因此另在官方 `controller/option.go` 接入小范围写入。同步脚本仅对六个定价选项提交发生变化的受管模型。请求示例为 `{"key":"CacheRatio","verse_prices":{"vendor/a":0,"vendor/b":null}}`。零为明确倍率，null 移除该模型的覆盖项。禁止同时发送完整 `value`。普通管理界面的原有选项写法不变。
* 新脚本要求先在同版网关确认 `GET /api/option/` 返回顶层 `verse_prices: true`，缺失时停止写入。不要退回旧版整表脚本。先在隔离环境验证网关和脚本组合，切换或回退时暂停两套任务及手动入口并排空。原生事务保护单次价格写入，多个选项与渠道更新分开提交。读回不符时停止后续步骤，逐项核实已保存结果。避免同期人工修改受管模型。
* 仅接受明确的按张单价或完整的图片 Token 价格。缺输出价、混合单位、分档或多端点冲突都跳过，保留老模型的原价，不启用新模型。缓存读写价非法时整款模型跳过并告警，明确零价保留零倍率，未提供则沿用上游缺省规则。
* 语音目录的计数、别名、模态及价格校验失败时保留旧文件。不可无损读写的 JSON 浮点数会导致拒绝，十进制价格字符串保留原文。`updated_speech_catalog` 单列内容变化，并计入 `changed`。只有顶层 `synced_at` 改变时两者不因此置真，文件摘要仍按实际字节计算。

## 代理与授权

1. 公网 HTTPS 站点保留证书、独立路由及访问控制。移除旧语音路由、外层 Basic Auth、管理 Bearer 删除规则、HTML 重写与注入。原全站 25MB 限制由 ingress 片段按路径处理。站点内用 `route` 强制排序，依次导入 `ingress.caddy`、保留原有独立路由和指向网关的普通 `handle /v1/*`、最后导入 `management.caddy`。不得在专用语音路由之前再套一层原全站限制。
2. 在站点外导入 `internal.caddy`。私有 newapi.sock 只接收 sessions 和 self 两个 GET。controls.sock 只承载受限同步。绑定路径受文件系统隔离。代理不要记录 Authorization、Cookie、临时链接或中继凭据。禁止启用明文凭据访问日志，在私有 `Caddyfile` 全局选项中配置 `log` `format filter` 过滤敏感请求头，避免反代异常日志将凭据明文写入容器标准输出（站点内若单独启用 `log` 块也须套用同一过滤规则）：

   ```caddyfile
   {
       log {
           format filter {
               wrap json
               fields {
                   request>headers>Authorization delete
                   request>headers>Cookie delete
                   request>headers>X-Api-Key delete
                   request>headers>X-Relay-Token delete
               }
           }
       }
   }
   ```
3. 保留私有 18443 站点及其网络限制。把原出口地址作为 `VERSE_RELAY`，将原 Host、私有中继头与 transport 设置放在站点外的 `(verse_relay)` 片段中。在 transport 内以 `keepalive {args[0]}` 代替固定值。语音链两段禁用连接复用以获得完整的读超时，其他出口保留原 90 秒。不要在该片段重复设置 flush_interval、Authorization 或代理目标。用 `import egress.caddy` 替换原站点内全局大小限制和单一代理。按实际挂载使用完整导入路径。仅语音 POST 使用 26214400 字节，其他请求仍用 25MB。OpenRouter 出口代理使用默认刷新以传播取消；公网入口 `ingress.caddy` 的 `@verse_speech` 显式启用 `flush_interval -1`，确保二进制 `audio/pcm` 等流式语音按块即时下发（公网入口 310 秒，现有内网 300 秒超时更早生效）。校验完整私有配置并联测流式首段与取消。
4. 设置 `TRUSTED_PROXIES` 为直接代理的稳定地址或最小专用网段，核对容器重建前后的来源、伪造转发头、限流、Secure Cookie 与实际 HTTPS 来源。只允许预期的 Origin，关闭公开注册和密码注册，逐一检查登录页、匿名 API 和价格公开范围。
5. 在封闭入口由每位管理员及 Root 按官方流程启用 TOTP。验证错误码、退出重登和旧会话失效，分开保管四个恢复码。Root 独立签发两枚具名令牌。两枚均需 `channel:read`、`channel:write`、`option:read`、`option:write`，仅 Cerebras 另需 `channel:operate`。记录到期和轮换责任，验证新凭据后撤销旧管理令牌并复验，禁止等待过渡期自然结束。模型 Key 独立。
6. 浏览器只发送同源空体 POST，使用 JSON 媒体类型、会话 Bearer 和 `X-Verse-Sync: 1`。校验 sessions 和 self 两次成功、账号启用、管理角色、渠道 read、operate、write。仅匹配两个固定任务。确认两个定时器已就绪、无补跑或临近执行、两条 path 在等待后，才可手动触发。任务成功后刷新列表。拒绝、超时、状态未知均不得自动重发。服务不可用时仍应能管理原生渠道。

## 发布、回退和清理检查

* 首次升级分别用全新的旧版一致副本验证上游原版和 Fork，隔离 Redis、模拟出口、禁止生产网络。核对额度列、认证表、prefill 索引及锁、配置变化、后台写入、二次启动和恢复。用同一夹具核对两渠道和其他非目标请求。验证体积边界、动态权限、目录刷新、计费与断流、跨令牌拒绝、分库、并发、TOTP、按钮和令牌轮换。
* 正式操作需另行批准。先核对管理员到场、磁盘、inode、备份和恢复时间。阻止新流量及手动、定时入口，排空推理、同步、后台任务、退款及旧订单。最后一笔后至少等待两个实际批量周期，核实用户、令牌、渠道和消费增量。单独等待并核对看板落库，检查错误和空批次。不得依赖退出刷盘。核对旧服务 310 秒退出窗口及新版 SHUTDOWN_TIMEOUT_SECONDS 和容器停止宽限期。
* 确认停写后保存数据库、匹配的缓存方案、镜像、目录、私有入口及程序的一致恢复点。不得清空共享 Redis。一次切到 Fork，保持公网关闭，先检查健康、迁移、数据、认证前只读路径、后台任务和制品，再完成 TOTP 与令牌操作。记录首个安全或业务写入。仅按授权抽验模型、计费和同步，核对手动操作前后定时计划、读回和单次执行。全部通过后才可开放。
* 验收失败立即关闭入口、排空、保护现场。仅当无安全变更、无业务写入、所有差异均已证明可舍弃时，成套恢复旧库、缓存方案、rc.21、旧入口、触发和唯一的旧语音处理方。存在 TOTP、恢复码、令牌或会话变动、消费、同步、其他写入或结果未知时保留最新数据和安全状态，使用已验证兼容制品或封闭入口向前修复。兼容的宿主机制品可单独回退，禁止重新启用重复按钮、重放或回填旧单。
* 通过验收且另获清理授权后逐项核实专属资源、共享挂载及外部依赖。只移除旧语音服务专属资源。用 RESTRICT 先处理旧 jobs 表，确认 schema 已空再处理空 schema，遇到其他对象即停。保留原生日志、账本、语音目录、两套同步、写保护、触发链及四小时定时器。清理后重新验证保留项。禁止级联删除。

## 长期升级与源码交付

选定官方 Release，阅读变更说明，固定 SHA，核对共同祖先。从最新 verse-dev 创建 codex/upgrade-版本 并合并该官方提交，记录冲突和行为变化。更新 baseline.sh 的前后两个 SHA 和 version.sh 的 `base`，新基线的网关编号从 verse.1 开始。分别检查已有文件改动、删除和改名、新文件，以及两个官方版本间的鉴权、读体、分发、重试、可用性、倍率、结算、日志、浏览器刷新与翻译变化。另查管理选项的权限、审计、价格事务与缓存更新。即使入口无冲突也要重跑有关联的行为测试。普通 Merge Commit 合回，禁止强推。复核标签匹配和工作流实际状态，禁用不需要的自动发布，确认前不得推送任何标签。网关发布标签按[网关版本号](#网关版本号)的规则另行授权后再打。

保留 [上游项目](https://github.com/QuantumNous/new-api)、原作者署名和可见链接，随制品附带 [LICENSE](../../LICENSE)、[NOTICE](../../NOTICE) 和 [第三方许可](../../THIRD-PARTY-LICENSES.md)。在原生公告或关于页面显著提供与实际运行提交一致的免费源码下载、修改说明、版本和构建材料，验证匿名用户可取。源码包剔除密钥、业务数据、私有配置及回执。
