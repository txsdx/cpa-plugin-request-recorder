# CPA Request Recorder · 请求记录插件

CLIProxyAPI 的原生插件：在模型请求结束后更新完整会话，在 **CPAMC → 插件资源 → 请求记录** 中筛选、检查原文并回放对话。GUI 随动态库内嵌，不需要另行部署前端、Node 服务或数据库服务。

## 已实现

- 普通 JSON 直接保存；Responses 流式优先直接保存 `response.completed.response` 完整结束快照，收到后释放中间事件。缺少完整快照时才使用完整输出项或增量兜底，不落盘 SSE 中间事件。
- 成功、失败、拒绝、取消分别记录。达到大小/内存限制、没有完整响应时明确提示。
- 每个会话只保留一条最新完整历史：文字、可见思考、工具调用 / 返回、原图；后续轮次覆盖旧快照，保留完整对话。原请求和耗时 / 用量元数据对应最新一轮。
- 只依据用户请求与 CPA 给用户的响应还原会话，不读取 CPA 请求日志；已删除“服务商侧结果”、日志扫描 / 补全队列及相关配置。
- 按实际 API key、CPAMC 备注 / key 别名、模型、提供商、会话、思考深度、状态、时间范围、最小耗时筛选；自动读取当前 key 列表，无需输入或管理指纹。
- 查看请求时间、总耗时、宿主 TTFT、首分片耗时、输入/输出/思考/cache read/cache creation token 与缓存比例；缺失指标显示 `—`。
- 对话回放支持 OpenAI Chat Completions / Responses、Claude Messages、Gemini：系统指令、用户消息、模型输出、公开的思考内容/摘要、工具名、调用参数、调用 ID、工具返回值。
- **显示原始图片**：OpenAI `image_url` / `input_image`、Claude base64/url source、Gemini inlineData/fileData、OpenAI 图片生成 `b64_json` / Responses `image_generation_call`。内嵌图片和公网 HTTPS 图片由 CPA 服务端保存到插件图片目录，通过管理鉴权接口展示 WebP 压缩预览，点击下载时才传输原图；浏览器不访问图片源站。原始多模态字段保留在正文和 JSON 导出中。
- **保存上传附件**：请求内嵌文件和公网 HTTPS 文件由服务器归档去重，在对话回放中按原始文件名下载；支持 OpenAI、Claude、Gemini 文件字段。用户、模型与工具步骤显示已采集的 CPA 观察时间。
- 会话详情支持一键导出 Markdown：完整多轮消息、可见思考、工具参数 / 返回与内嵌原图；同时保留 JSON 导出。
- 本地 bbolt 持久化、摘要/时间/trace 索引、分页、历史别名修改、保留期限和条目上限。无需外部数据库。

**重要边界：**纯插件钩子不能承诺记录所有 HTTP 入口。未进入请求拦截器的鉴权失败、路由前错误、非模型接口不在当前采集范围；WebSocket 专用响应事件和 multipart 二进制正文回放尚未实现。模型最终结果来自 CPA 响应回调。详见 [设计与数据边界](docs/design.md)。

## 下载 Release 安装（无需 Go / Node）

仓库已配置 [Build and release](.github/workflows/release.yml)：在 Actions 点击 **Run workflow** 就会测试、编译五个平台并发布 [GitHub Release](https://github.com/txsdx/cpa-plugin-request-recorder/releases)。版本可手填；留空则首版为 `0.1.0`，以后按已有正式版本标签自动递增 patch。推送 `vX.Y.Z` 标签也会发布该版本。仅推送 main 不自动发版。仓库私有时，请用有仓库权限的 GitHub 账号下载，CPA 自身也必须配置读取权限。

| CPA 运行平台 | 选择的附件后缀 | 解压后的库 |
| --- | --- | --- |
| Linux / Docker，Intel 或 AMD 64 位 | `_linux_amd64.zip` | `request-recorder.so` |
| Linux / Docker，ARM64（如树莓派 64 位） | `_linux_arm64.zip` | `request-recorder.so` |
| macOS Intel | `_darwin_amd64.zip` | `request-recorder.dylib` |
| macOS Apple Silicon | `_darwin_arm64.zip` | `request-recorder.dylib` |
| Windows x64 | `_windows_amd64.zip` | `request-recorder.dll` |

Linux 包在 Debian 12 / glibc 环境原生编译，匹配所检查 CPA Dockerfile 的系统基线；Alpine / musl 和 Windows ARM64 不包含在这五种发布目标中。Docker 部署应按 **容器内部** 的 OS / 架构选择，不是按浏览器或宿主桌面系统选择。

以 Linux amd64 `v0.9.1` 为例：

1. 下载 `request-recorder_0.9.1_linux_amd64.zip` 和 `checksums.txt`，放在同一目录。
2. 校验并解压到 CPA 的插件目录：

   ```bash
   sha256sum --ignore-missing --check checksums.txt
   mkdir -p /path/to/CLIProxyAPI/plugins/linux/amd64
   unzip request-recorder_0.9.1_linux_amd64.zip -d /path/to/CLIProxyAPI/plugins/linux/amd64
   ```

3. 合并下面的插件配置，设置数据库持久化，然后重启 CPA。无需配置日志目录。
4. CPAMC 中确认插件 `effective_enabled`，打开“插件资源 → 请求记录”，同源 CPAMC 已保存登录时会自动连接，否则输入 CPA **管理密钥**。
5. 发一条测试模型请求。请求结束后刷新列表，检查“模型最终结果”和会话回放；无需先开启请求日志。

不需要部署独立网站，GUI 已包含在动态库中。不必注册进官方商店：添加本仓库的 `registry.json` 自定义源即可在 CPA 插件商店安装和更新，详见下节。

### Docker / Compose 路径示例

在现有 CPA 服务中追加目录挂载（不要覆盖原有配置、auth 等挂载）：

```yaml
volumes:
  - ./plugins:/CLIProxyAPI/plugins
  - ./recorder-data:/CLIProxyAPI/recorder-data
```

将库放在宿主机 `./plugins/linux/amd64/request-recorder.so`（ARM64 则用 `arm64` 子目录）。插件配置使用容器内路径：

```yaml
request-log: false
usage-statistics-enabled: true
plugins:
  enabled: true
  dir: /CLIProxyAPI/plugins
  configs:
    request-recorder:
      enabled: true
      priority: -1000
      db_path: /CLIProxyAPI/recorder-data/request-recorder.db
```

示例假设 CPA 的工作目录位于 `/CLIProxyAPI`。如果你的镜像使用其他工作目录，按实际路径修改。目录要允许容器内 CPA 用户写入。这里的 `recorder-data` 挂载同时保留数据库和默认图片目录 `/CLIProxyAPI/recorder-data/request-recorder-images/`；重建容器后需要保留整个目录。

### 从 CPA 插件商店自动安装 / 一键更新

在 CPAMC 的插件商店来源中添加这个 **registry 文件 URL**（不是仓库主页）：

```text
https://raw.githubusercontent.com/txsdx/cpa-plugin-request-recorder/main/registry.json
```

或合并到 CPA 配置：

```yaml
plugins:
  enabled: true
  dir: plugins
  store-sources:
    - "https://raw.githubusercontent.com/txsdx/cpa-plugin-request-recorder/main/registry.json"
```

刷新商店，选择 `CPA Request Recorder · 请求记录`，点击安装。以后刷新检查更新，再点击更新即可。CPA 从仓库的**最新正式 Release**解析版本，自动选择 OS / CPU 对应 zip，校验 `checksums.txt`，并写入带版本的库文件（例如 `plugins/linux/amd64/request-recorder-v0.9.1.so`）。不要为了匹配版本再手动重命名 Release 的 zip 或库。

安装源解决的是下载安装和版本更新。仍需按本文配置数据库持久化；GUI 通过 CPAMC 插件资源打开。更新是否热加载或要求重启由 CPA 版本及运行平台决定。预发布版本不会被 GitHub latest 接口当作正式更新推送。

**当前仓库已公开。** 上面的 registry、Release 元数据和安装包均可公开下载，`auth_required` 已设为 `false`；安装和更新无需配置 GitHub token 或 `store-auth`。此前仅用于本仓库的认证规则可以移除。插件记录、原图和管理操作仍由 CPA 管理鉴权保护，公开的是插件代码和安装包。

### 维护者发布新版本

推荐打开 [Build and release](https://github.com/txsdx/cpa-plugin-request-recorder/actions/workflows/release.yml)，点击 **Run workflow**：

- `version` 留空：首版 `0.1.0`；已有 `v0.1.0` 时自动发布 `v0.1.1`。
- 手填 `0.2.0`：发布指定版本；`0.2.0-rc.1` 会标为 prerelease。
- Action 在**实际测试的提交**上创建标签，所有构建、真实 CPA 的无日志完整快照采集及安装器兼容测试完成后才公开 Release；不会用未验证的新 main 提交打包。

也可手动推标签：

```bash
git fetch origin
git tag v0.2.0 origin/main
git push origin v0.2.0
```

每个正式 Release 必须包含：

```text
request-recorder_<version>_linux_amd64.zip
request-recorder_<version>_linux_arm64.zip
request-recorder_<version>_darwin_amd64.zip
request-recorder_<version>_darwin_arm64.zip
request-recorder_<version>_windows_amd64.zip
checksums.txt
registry.json
```

版本不带 `v` 写进附件名，Git 标签带 `v`。ZIP 根目录只有 `request-recorder.so` / `.dylib` / `.dll`，不包含目录、`.h` 文件或其他动态库。发布前会使用固定 CPA 源码中的真实 registry 解析器和安装器校验全部五个平台的实际产物、重复安装、版本判断及校验和拒绝行为。

Release 流程包含五个平台构建与发布。发布后使用不带 GitHub 凭证的 CPA 官方安装器，读取线上公开 registry 和最新 Release，真实下载并校验 Linux amd64 插件；五个平台的 ZIP 和校验和在发布前通过官方安装器验证。

根目录 `registry.json` 省略可选展示版本，长期作为稳定的商店源；Release 附件中的 registry 由同一元数据自动生成，包含该 Release 版本。CPA 以 GitHub 最新正式 Release 为版本真相，因此更新不需要 Action 回写 main。正式发布版本不会被覆盖，失败只留下可重试的 draft；发布使用仓库自带的 `GITHUB_TOKEN`，不需额外 PAT。

## 构建和安装

需要 Go **1.26.10+**、目标平台 C 编译器和 `make`。Go module 校验和及 TLS 验证保持开启。

```bash
go mod download
make test
make build
```

Linux 产物为 `dist/request-recorder.so`。macOS 产物为 `.dylib`；Windows 为 `.dll`，须使用对应平台 C 编译器原生构建或配置交叉编译工具链。Linux amd64 已验证实际装载，其他平台由 Action 原生编译和测试。

将库复制到 CPA 实际插件目录，例如：

```bash
mkdir -p /path/to/CLIProxyAPI/plugins/linux/amd64
cp dist/request-recorder.so /path/to/CLIProxyAPI/plugins/linux/amd64/
```

将 [config.example.yaml](config.example.yaml) 合并进现有 CPA 配置，保持你的上游和管理鉴权配置。**需要宿主支持 ABI v1 / JSON schema ≥ 6**，旧宿主会明确拒绝注册。

```yaml
request-log: false
usage-statistics-enabled: true
plugins:
  enabled: true
  dir: plugins
  configs:
    request-recorder:
      enabled: true
      priority: -1000
      db_path: data/request-recorder.db
```

以上旧式配置键由本轮验证的 CPA v8 兼容加载器支持。如果使用 v8 嵌套配置，请设置 `observability.logs.request-log: false` 和 `observability.usage.usage-statistics-enabled: true`；已有 v8 值优先于旧式值。

插件不读取 CPA 请求日志，`request-log` 可以保持关闭；`logs_dir` 已删除。普通 JSON 直接保存原始响应，Responses 流式优先保存完整结束快照；快照缺少 output 时优先使用 output_item.done 的完整输出项，仅在接口没有完整结果时使用分片兜底。旧配置中可移除 logs_dir。

启动 / 重启 CPA 后，在 CPAMC 插件列表确认 `effective_enabled`，打开资源菜单“请求记录”。直接资源路径为：

```text
/v0/resource/plugins/request-recorder/index.html
```

**后台记录不依赖 WebUI 登录。** 插件启用后持续采集，管理密钥仅用于记录、图片和别名等管理 API 的访问鉴权。

同源 CPAMC 已选择记住登录凭据时，插件自动读取已有凭据，通过 CPA 校验后连接，无需再输入，也不复制保存 CPAMC 密钥。v0.8.3 修复当前 CPAMC `enc::v2::` 的 host 混淆算法，保留旧版 `enc::v1::` 和已知旧存储键的读取。不同域名 / 端口 / 协议、CPAMC 未记住密钥、浏览器禁用存储时，可点击“连接管理 API”手动输入。CPAMC 不提供通用 postMessage 凭据桥接，不能仅凭 iframe / Referer 判定已授权。

手动连接默认不保存密钥；勾选 **“记住密钥，下次自动登录”** 后，仅在鉴权和列表加载成功后保存到当前浏览器、当前站点的独立 `request-recorder:connection:v1` 项，不改写 CPAMC 的登录数据。下次打开先尝试 CPAMC 凭据，再尝试插件保存的密钥；两者均需 CPA 鉴权。取消勾选并连接会移除之前保存的插件密钥，也可在连接窗口点击 **“忘记插件保存的密钥”**；若当前正使用该密钥，立即清空记录并断开。恢复登录遇到 401 / 403 会移除失效的插件密钥，临时网络或服务错误则保留供下次重试。浏览器拒绝保存时仍可手动临时连接。

记住的密钥采用与当前 CPAMC 一致的可逆混淆，**不是加密保护**；同源脚本或有浏览器数据访问权限的人仍可读取，应仅在可信设备上勾选。保存内容包含当前 CPA 来源，跨来源不尝试使用。TLS 传输和 CPA 服务端鉴权保持不变。

静态 GUI 资源公开，所有记录、原图和别名 API 由 CPA 管理鉴权保护。CPAMC 移除保存的登录凭据时，使用 CPAMC 自动登录的插件视图清空并停止读取；插件保存密钥被其他标签页移除或站点存储被清空时，相应自动登录视图也会断开。这些操作不会停止后台采集。

### 自动读取 CPAMC 的 API key 备注

图中“接入与认证 → 客户端 API 密钥”的备注由 CPAMC 存在**当前浏览器、当前来源**的 `api-key-names:v1:<CPA地址>` 中，不在 CPA 的 `access.api-keys` 配置里。插件连接后会自动读取同源备注，使用 CPA 鉴权接口获取当前 key 列表，在浏览器内匹配 CPAMC 的来源指纹，再将 **SHA-256 key 指纹和备注**同步到插件数据库。同步请求不传 key 明文，也不把获取到的 key 列表另存进浏览器或插件数据库。

已同步备注可用于历史记录显示和别名筛选，后台采集不需要 WebUI 持续打开。修改 CPAMC 备注后，下次打开插件会同步；同源浏览器存储事件也会触发更新。插件中手动设置的别名优先；清空手动别名后恢复使用 CPAMC 备注。删除 CPAMC 备注会从后续同步快照中移除自动别名。插件不修改 CPAMC 的存储。

换浏览器、换域名，或外部 CPAMC 连接另一个来源的 CPA 时，浏览器隔离使插件无法读取那边的本地备注，需要先在同源 CPAMC 中配置 / 迁移备注。自定义认证插件若把 API key 改成不等于原 key 的主体 ID，也无法可靠按原 key 指纹匹配，仍需手动绑定。

插件配置热变更会被拒绝并保留旧实例，需重启 CPA 应用；这是为了避免切换数据库时丢失正在进行的采集。

## 每个会话只保留最新完整历史

这里的方向是：**下游客户端（例如 Codex / Cherry Studio）→ CPA → 上游模型服务商**。模型回答从服务商经 CPA 返回客户端。详情中的“模型最终结果”就是这份模型回答在 CPA 回调中的完整结果；插件仅记录 CPA 返回给客户端的结果，不另行采集服务商协议转换前正文。

同一 API key / 调用主体下，优先使用客户端明确传入的会话 / 线程 ID；`previous_response_id` 可关联插件已经记录过的 Responses 历史。v0.8.0 对照 CPA Key Billing 的用量会话字段和客户端源码补齐识别：

- Codex 的 `Session-Id` / `Session_id`、`Thread-Id` / `Thread_id`、`X-Codex-Turn-Metadata`；子线程和命名 Agent 单独保存，不合并到父会话。
- 通用 `X-Session-ID` / `X-Conversation-ID` / `X-Thread-ID`，正文、`metadata`、`extra_body` 中的 session / thread / conversation ID（含常用 camelCase），以及 `conversation.id` / 字符串。
- Claude Code 的会话头、JSON / 旧格式 `metadata.user_id` 内的 session 和 Agent；普通 `user_id` 不代表一个对话。
- Cherry Agent 的 `prompt_cache_key: cherry-agent:<32 位小写十六进制>`：Cherry 明确由真实 Agent 会话 ID 生成，同一会话保持稳定。**普通 `prompt_cache_key` 不用于强制归并**，避免共享缓存 key 串会话。
- CPA 提供、Key Billing 展示的 `codex:` / `claude:` / `header:` / `session:` / `thread:` / `conv:` / `agy:` / `task:` 和上述 Cherry `pck:` 标识，可在原请求缺少标识时接续。无来源语义的 canonical UUID、execution / derived / user / 缓存路由 ID 不用于强制归并。

不需要安装 Key Billing，也不需要开启 CPA request-log；两者使用同一 CPA 提供的会话信息。元数据中的 `client_session_id` 是实际归并标识，`session_id` 保留宿主提供的原值；搜索和“会话 ID”筛选同时支持 Key Billing 中的 `codex:…` / `pck:cherry-agent:…` 及对应客户端原值。不同明确会话 ID 即使消息内容相同也分别保存。

v0.8.1 补齐独立分支历史：参考 Key Billing 展示的 `ParentSessionID`，同时读取 Codex fork / parent 元数据、通用 `parent_session_id` / `forkSource` 与 Agent 父子信息。Codex 的 Thread-Id 仍指向父线程、Session-Id 已变为新分支时，按新分支识别。每个独立分支仍只保留一条最新完整历史；父会话和兄弟分支各自更新，互不覆盖。

- 有已记录的 `previous_response_id` 时，只继承到该响应结束，排除父会话后来的消息；嵌套分支保留明确的直接父会话关系。
- 没有响应锚点时，只继承子请求从开头重发、能逐条核对的公共历史。只有父 ID 不能确定分叉时间，界面只显示关联和本请求可用历史，不拼入父会话当前的全部内容。
- 继承的文字、可见思考、工具和原图引用独立保留；父会话后来重生成或被清理，不会删除已继承的历史与已归档原图。公共正文仍按块压缩去重，原图文件复用。
- 分支耗时 / token 只累计该分支的请求，不重复计入继承的父请求。详情提示继承状态，提供“打开父会话”；Markdown 同时导出父关系及分支完整历史。父条目已被清理时，不能再打开父条目，但仍可查看分支已保存的内容。

没有明确 ID 时，按请求重发的完整上下文和已记录回答精确接续，系统指令与工具配置也参与区分；不会只按 key / 模型或相似提示词合并。新出现的可靠 ID 能通过完整上下文接续此前没有 ID 的记录；已有明确 ID 的其他会话不会被这种接续覆盖。

新一轮原子覆盖同一条会话，旧请求行、旧分支正文和无引用块随之删除；保留当前分支完整消息，旧思考和工具结果即使客户端不重发也尽可能保留。明确会话下的增量输入可直接追加；裁剪后重发的上下文尾部按完整消息精确匹配工具结果 / 已有回答，避免重复追加，并支持从该位置重生成。明确会话内仅含用户消息的输入按增量追加，不能只因重复的“继续”等提示词裁掉历史；仅凭这种输入也无法识别客户端的重生成操作。穿插在工具 / 用户消息间的 developer 消息保持原顺序。带有明确历史上下文的重新生成覆盖对应回答及之后的旧分支。按请求开始时间保护较新的轮次，延迟完成的旧请求不能覆盖新快照。独立会话和不同 API key 分开保存；稳定会话 ID 与最新请求 ID 分别为 `id` / `request_id`。

v0.8.1 可保留现有会话数据库，新请求按上述规则接续；不会自动全库重建已经拆散的历史条目，未观察到的旧消息仍无法补造。

每条会话的列表耗时、token、状态、原请求与原响应对应**最新一次模型请求**。详情的模型名称旁显示**会话总耗时 / 总消耗 token / 最新请求时间**：按插件已记录轮次累计模型请求耗时与宿主 token，包含重生成、重试用量，不计入用户停顿时间；重复保存与当前轮次的 usage 更正不会重复累计。`conversation_turns` 是观察到的更新次数，包含重新生成。旧会话只保存了最后一轮指标，缺失的早期累计统计无法补回，会显示“部分”，悬停可查看已统计轮数。

用量回调可能晚于请求结束或下一轮请求。插件优先使用执行 ID / 已确认的 reporter 归属；同一完整 trace 内使用执行时间、已知调用者和模型别名排除不相符候选。最近 10 分钟的执行标识和 token 计数缓存在内存中，上限 2048 次执行、8192 个 reporter；历史正文仍只保留最新会话快照。旧轮次迟到的 usage 只补会话累计 token，最新一轮的正文和指标仍对应最新请求。缓存淘汰或插件重载后，旧轮次的迟到回调不一定能恢复关联。

仍不能确认归属的用量最多等待到达后的 5 分钟，不按模型请求开始时间提前过期，也不凭相似模型 / 相近时间跨 trace 猜测。超时后 `GET /status` 提供 `discarded_usage`、`last_usage_warning_at`，界面显示近期用量统计提示，5 分钟后自动淡出；真正的采集 / 数据库错误单独保留。已丢弃且没有再次送达的历史用量无法补造。

聊天历史保存在数据库，不另外落一份逐请求历史。没有明确会话标识且上下文被客户端裁剪时，不能保证归并；两个没有 ID 且上下文完全相同的聊天也无法可靠区分，建议客户端传会话 ID。

## 配置

| 字段 | 默认值 | 说明 |
| --- | --- | --- |
| `max_database_bytes` | `1073741824` | 活动数据库文件上限 1 GiB，最小 8 MiB；自动淘汰最旧条目并整理。图片、CPA 日志、整理临时文件另计 |
| `refresh_interval_seconds` | `1` | 列表自动刷新间隔，1–3600 秒；GUI 可修改并持久化覆盖此默认值 |
| `db_path` | `data/request-recorder.db` | 相对 CPA 工作目录；一个数据库只能由一个插件实例写入 |
| `images_dir` | 数据库旁的 `<数据库名>-images/` | 默认 `data/request-recorder-images/`，可用绝对路径指定 |
| `archive_remote_images` | `true` | 后台保存公网 HTTPS 图片；关闭后仍保存内嵌图片 |
| `preview_quality` | `75` | 在线 WebP 预览画质，1–100；原图不改动 |
| `preview_max_dimension` | `1600` | 预览最长边像素，128–4096；保持比例，不放大小图 |
| `max_image_bytes` | `20971520` | 单张图片最大 20 MiB，允许 1 KiB 至 64 MiB |
| `max_image_storage_bytes` | `2147483648` | 图片文件总配额 2 GiB；不包括数据库和 CPA 日志 |
| `max_image_files` | `100000` | 去重后的图片文件数上限，防止大量小图耗尽 inode |
| `max_images_per_record` | `64` | 每个完整会话最多归档的不同图片数，允许 1 至 128；原始图片字段仍保存在会话 / 正文中 |
| `image_workers` | `2` | 图片后台下载并发数，允许 1 至 8 |
| `image_download_timeout_seconds` | `20` | 每张图片总下载超时，允许 1 至 120 秒 |
| `retention_days` | `30` | 记录保留天数；`0` 不按时间删除 |
| `max_records` | `100000` | 会话数量上限，每分钟清理；`0` 不限制 |
| `max_body_bytes` | `67108864` | 每份用户请求 / CPA 响应及会话回放上限 64 MiB；正文采集超限会标记截断，回放超限时继续记录最新一轮，优先保留此前历史并标示省略位置 |
| `max_memory_bytes` | `268435456` | 正在采集正文的总预算 256 MiB；不是 Go 进程总 RSS 上限 |
| `max_inflight` | `256` | 同时采集请求上限，超过时计入 `dropped_requests` |

数据库以 `0600` 权限创建，父目录新建时为 `0700`。正文不进行内容脱敏，可能包含业务敏感数据和原始图片；鉴权头脱敏，key 用 SHA-256 指纹关联，不单独保存 key 明文。保留期限只清理插件数据库，不清理 CPA 自己的日志。bbolt 删除会复用页，不自动缩小数据库文件或擦除旧磁盘页。

### 最终结果存储、容量限制与自动整理

v0.4.0 **只保存完整最终结果**：非流式结果保留完整 JSON；Responses 优先使用最终 `response` 快照，其他支持的流式协议汇总为一份消息快照，包含文字、可见思考、工具调用和原图。SSE 中间事件、重复完成快照和进度事件不会持久化；不读取或复制 CPA 请求日志。失败或截断只保存能恢复的部分，并标记原因，不补造内容。

汇总快照是可检查的**最终结果**，不是逐事件原文或网络抓包。原请求仍完整保留；工具返回值如果在请求上下文中，仍在聊天历史中显示。usage_attempts 保留重试用量和耗时，因此不会因为只保留最终正文而少算消耗。

正文按内容边界分块，用 SHA-256 去重并按块压缩，重复历史 / base64 片段可以跨字段、跨请求共用。读取详情和导出会校验后还原保存的最终正文；修改用量、别名等元数据不重复写入正文。删除记录按引用回收块，不影响其他记录。索引中的提示词 / 响应预览最多 800 个字符，完整内容仍在详情。

`max_database_bytes` 默认 **1 GiB**。后台每秒检查容量，预留页分配和下一次写入的空间；接近容量阈值时淘汰最旧条目，保留较新的记录，再按空闲空间比例整理。单条记录如果也无法容纳，可能被淘汰，GUI 会显示容量淘汰累计数。原图目录和 CPA 自身日志按各自规则清理，不包含在数据库配额里。

整理复制一致快照，使用有界事务和不超过 32 MiB 的写入重放预算；复制期间继续处理正常写入，切换前重放变更并检查数据库结构，再替换工作文件。写入过多会取消本轮并重试，不无限积压内存。最终切换有短暂写入屏障。切换使用临时回滚文件，成功后清理，失败保留可恢复的原库；需要额外磁盘空间。容量阈值是自动维护目标，**正在写入及后台整理之间，活动文件可能短暂超过设置值**；不是文件系统硬配额。若需要绝对磁盘限制，请给持久化目录设置文件系统 / 容器卷配额。

GUI 的 **存储占用** 区分活动文件、空闲页、正文合计、去重压缩后正文、容量淘汰数与整理状态。`GET /status` 提供轻量统计，`GET /storage` 显式遍历清单 / 块头进行详细统计，避免每秒扫描大库。

**v0.5.0 可继续读取 v0.4.0 会话数据库。** 已经只保存了错误占位文本的响应无法从该占位符自行补回；原始请求日志仍在时可离线恢复。更早的旧格式不兼容。

**v0.4.0 会话结构不兼容 v0.3.x 及更早数据库。** 按本次升级约定，请先停止 CPA 并删除或移走旧 `.db`，再启用 v0.4.0；插件不迁移旧库，也不会悄悄把旧库当空库打开。旧图片目录中不再被记录引用的自有图片文件会由常规清理回收。

### 列表与刷新

顶部控制按钮置于左侧下方，避开 CPAMC 右上角浮层；手动刷新保留在“管理 key 别名”所在的列表工具栏。自动刷新默认开启，每秒更新；工具栏可以修改 1–3600 秒的间隔，设置保存在插件数据库。关闭自动刷新时仍可手动刷新。后台采集不受这些 UI 设置影响。

自动刷新旁的 **忽略已拒绝条目** 默认不勾选。勾选后按 `rejected` 状态在服务端分页前过滤，总数与页码同步更新；失败、已中断等其他状态仍可查看。取消勾选恢复显示已拒绝记录。该偏好保存在插件数据库，刷新页面、换浏览器或重启 CPA 后都会恢复。

列表区域宽度为视口的 90%，最后两列为**最新用户提示词**与**模型最新响应**，共用剩余宽度。元数据列使用紧凑宽度，预览最多显示六行；点击条目查看全文。列表为 9 列，包含紧凑的会话长度列，最后两列继续为提示词和回答保留剩余宽度。打开的会话在新轮次到达时随列表刷新。窄屏在列表内部横向滚动。自动刷新跳过正在进行的刷新，不重复创建请求；数据未变化时不重建条目。

会话长度显示当前已还原历史的步数：用户消息、模型回复、每次工具调用和工具结果各计一步；相邻文字 / 思考 / 图片按同一消息分组，系统、开发者指令、提示标记与其他候选不计。新请求结束时保存；旧条目首次打开详情后补到列表，不为填充旧列表而全库解压。

Token 列对应最新一次 API 请求的输入与输出总量，并展开输入 / 输出细分；详情标题保留会话累计。优先使用 CPA 的上报总量；Claude 独立的缓存读写计入输入，Gemini 独立思考按总量计入输出，OpenAI 已含于输入 / 输出的缓存与思考不再叠加。只上报总量时保留总量，不编造细分。

工具结果支持嵌套 JSON 字符串、无 `type` 的 `image_url`、Claude / MCP / Gemini 图片块。回放从工具 JSON 提取图片，通过 CPA 的 WebP 接口显示、放大并下载原图；图片 base64 不再铺到工具文本中。原始请求 / 响应仍完整保存在原文，非图片字段保留。旧记录打开时同样提取，并按需补归档。

会话详情填满当前视口，模型名称与会话累计耗时、token、最新请求时间同行显示，窄屏自动换行。**对话回放** 页签旁提供上一条 / 下一条用户提示词按钮，跳转到对应提问并高亮；同一用户连续的文字、图片和附件块合为一个定位点。按钮随阅读位置更新，切换其他页签后隐藏；会话及图片状态刷新保留当前阅读位置。

### 导出完整会话到 Markdown

打开会话详情，点击标题旁的 **↓ 导出 Markdown**，下载 `conversation-<会话ID>.md`。导出使用数据库中的完整会话快照，包含各轮系统 / 开发者提示、用户提问、模型回答、已公开的思考摘要、工具名 / 调用 ID / 参数和返回值，按消息顺序排列；不是只导出最新一轮。文本保留 Markdown，工具数据使用代码块。

已归档原图或正文中有效的内嵌原图使用 `data:` URI 嵌入同一个文件，重复图片只写入一份，不需要图片服务或管理密钥即可离线查看。Markdown 阅读器需要支持 data URI 图片；GitHub 等会过滤这类图片的渲染器可能不显示，但原始图片字节仍在文件里。原图尚未归档或不可用时，会在对应位置注明原因，导出操作不会访问远程源站。原有 **↓ 导出 JSON** 按钮保留。

下载走 CPA 管理鉴权接口，沿用 CPA 的 TLS。导出文件总大小（含原图 base64）受 `max_body_bytes` 限制，默认 64 MiB；超过限制会提示错误，不下载截断文件。采集时已有的警告和错误会写入文件。

### 对话回放时间

v0.9.0 在用户、模型、工具调用和工具结果标签旁显示已采集的时间。标注的是 **CPA 观察时间**：当前请求末尾的用户 / 工具结果等输入组使用 CPA 收到请求的时间，本次模型输出和工具调用使用 CPA 响应结束时间；不是模型内部执行工具的精确起止时间。悬停可查看时间含义。连续对话和已确认分支保留原消息时间，不用最新请求时间覆盖旧历史；未采集过的历史消息不推测、不补假时间。新时间元数据随会话及 JSON / Markdown 导出保存，不参与上下文身份匹配。

### 用户上传的文件

v0.9.0 在对话回放中显示附件卡片，包括请求提供的文件名、归档状态、MIME、大小和 **下载原文件**。附件不自动下载、不在页面内执行或解析，点击时才向 CPA 的管理接口读取原始字节；浏览器不访问原文件服务。文件本身不转码、不压缩，按内容 SHA-256 去重；不同文件名可引用同一份物理文件。文件名会去掉路径和控制字符，服务器文件路径只由内容哈希生成。

支持 Chat Completions `file.file_data`、Responses `input_file.file_data`、Claude `document.source`、Gemini `inlineData` / `fileData`，包括 base64、data URI、文本 document，以及公网 HTTPS 文件 URL。**只有 CPA 实际收到的原始文件数据或无需额外凭据的可下载链接才能归档**。只有上游 `file_id`、`gs://` / 私有文件引用、本机路径，或客户端已提取出的文本，不能恢复未发送给 CPA 的原文件。只有文件 ID 时显示不可获取；过期链接、非 HTTPS / 内网地址或归档失败会显示原因，可重试。

文件默认保存到数据库旁的 `<数据库名>-files` 目录，例如 `data/request-recorder-files/`；Docker 需要与数据库和图片目录一起持久化。默认单文件 **32 MiB**、目录总容量 **2 GiB**、最多 **100000** 个去重文件、每个完整会话最多 **64** 个附件，默认文件工作线程 **1**、下载超时 **30 秒**。分别用 `max_file_bytes`、`max_file_storage_bytes`、`max_cached_files`、`max_files_per_record`、`file_workers`、`file_download_timeout_seconds` 调整，`files_dir` 自定义目录；`archive_remote_files: false` 只禁止远程下载，仍保存请求内嵌的文件。采集与完整会话仍受 `max_body_bytes` 限制，文件的 base64 传输会增加请求体大小。

文件归档任务可在队列满或重启后继续；旧记录首次打开时按需补归档。分支只继承已确认上下文中的附件，父记录清理不会破坏子分支仍引用的原文件。配额满时保留已归档文件，新文件显示失败；记录删除后，不再被任何记录引用的文件经过至少 5 分钟宽限，由每分钟清理任务删除。文件目录独立于 `max_database_bytes`，存储占用面板显示实际占用和文件容量上限。原始正文保留内嵌文件，聊天接口不传输这些 base64 字段。

远程文件使用与图片相同的公网 HTTPS、证书验证、DNS 固定与重定向检查，不转发调用者或上游凭据。所有文件都通过管理鉴权接口强制以附件下载，不直接提供静态文件 URL。Markdown 导出保留附件名称，原文件在 WebUI 单独下载；JSON 导出仍保留原始文件字段。本次升级沿用 v0.8.3 的会话数据库，无需删除现有数据库。

### 对话、图片、附件和日志存在哪里

默认路径相对于 **CPA 进程工作目录**，不相对于 CPAMC 浏览器或配置文件目录：

| 内容 | 默认存储位置 |
| --- | --- |
| 最新原请求、模型最终结果、完整会话与最新用量元数据、图片索引 | `data/request-recorder.db`（bbolt） |
| 已归档原图 | `data/request-recorder-images/<图片内容 SHA-256>.png` 等 |
| 已归档附件原文件 | `data/request-recorder-files/<文件内容 SHA-256>.bin`；WebUI 下载时还原请求中的文件名 |
| CPA 原始请求日志 | 由 CPA 自身管理，插件不读取 |
| 插件运行错误日志 | CPA 进程日志，由 CPA 的日志配置决定 |

聊天视图读取数据库中唯一的最新完整消息历史，没有额外聊天历史文件。base64 图片仍保留在原始正文中，另外解码为原图文件；远程图片保留原 URL，并把下载成功的原始字节保存为文件。文件扩展名按实际图片字节识别为 `.png` / `.jpg` / `.gif` / `.webp` / `.bmp` / `.avif`，不依赖 URL 后缀或错误的 Content-Type，不转码、不压缩。已有插件目录的 `.img` 自有文件在启动时按内容改名；查看和下载也使用对应类型。内容相同的图片在插件目录内去重。

请求结束后异步归档图片，不等待下载才返回模型响应。任务随正文持久化，内存队列满或重启后继续；旧记录在第一次打开时补归档。已有记录的远程链接若已过期，无法补回；需要额外鉴权的图片也不会擅自复用管理密钥或上游凭证。失败在 GUI 显示原因，可点击“重试服务端保存”，没有浏览器直连源站的回退。

查看时，浏览器仅向同一个 CPA 的管理 API 发送带管理密钥的图片请求，再用临时 Blob URL 展示；详情关闭后释放 Blob URL。列表详情与放大框只读取 WebP 压缩预览（默认质量 75、最长边 1600，保持比例、小图不放大）；只有点击“下载原图”才读取原始文件。预览采用有损压缩，静态展示动画的第一帧，不用于替换归档原图。预览解码上限 3200 万像素，失败时仍可下载原图；不会自动回退传输大原图。聊天详情按需加载：初次打开不传输藏在原文 / 历史字段里的 base64 原图；只有切换原文页签或导出 JSON 时再读取完整正文。服务器预览缓存仅在内存中，LRU 上限 32 MiB / 64 张、编码并发 1，不写入数据库或图片目录；重启后按需重建。图片服务看到的是 **CPA 服务器或其出口代理的 IP**。GUI 的 CSP 只允许 Blob 图片，不加载远程图片。插件不另开图片服务端口，浏览器到插件的传输沿用 CPA 的 TLS 设置。

远程归档仅接受公网 **HTTPS 443**，验证证书；每次 DNS 解析和重定向都拒绝内网、环回、链路本地、云元数据等非公网地址，并把连接固定到已验证的 IP，防止 DNS 重绑定。不会转发调用者的 Authorization、Cookie、Referer 或原请求头。支持继承 HTTP(S) 出口代理，代理必须允许向已验证 IP 建立 CONNECT；不支持的代理或 TLS 错误会使图片归档失败。只保存 PNG/JPEG/GIF/WebP/BMP/AVIF，拒绝 HTML/SVG；有单图、条目数量、总容量、文件数、并发和超时限制。对外 HTTP 图片或内网图床的链接仍保留在原文中，但不会下载。

配额满时保留已归档图片，新图显示失败，不自动驱逐仍有记录引用的图片。记录过期后，未被其他记录引用的图片经过至少 5 分钟宽限，由每分钟运行的清理任务删除。`GET /status` 包含实际 `images_dir`、已用字节、配额和待处理任务数。

数据库、图片、附件与 CPA 日志均为本地明文文件，TLS 只保护传输。备份或迁移时应暂停 CPA，并同时复制 **数据库、图片和附件目录**；CPA 源日志按需另备份。JSON 导出保留原始内嵌数据和远程 URL / 图片索引，不打包远程图片文件。改动 `db_path` 后若要继续使用原图片目录，需要明确设置 `images_dir`。图片目录应由插件独占；目录 `0700`、新文件 `0600`（具体权限语义随操作系统而定）。

未公开思考、插件未观察过的 `previous_response_id` 历史、未返回的工具结果不会被补造。

## API

以下全部需要 `Authorization: Bearer <CPA management key>`，路径前缀为 `/v0/management/plugins/request-recorder`：

| 方法 / 路径 | 作用 |
| --- | --- |
| `GET /records` | 摘要列表、筛选、分页 |
| `GET /record?id=…` | 最新会话原文与完整对话；GUI 初次打开用 `view=chat` 省略大正文，原文页签 / 导出再加载 |
| `GET /export/markdown?id=…` | 下载已保留的会话 Markdown，标注回放省略范围并内嵌可用原图；超出 max_body_bytes 返回 413，图片读取繁忙返回 429 |
| `GET /storage` | 活动文件、空闲页、容量淘汰、压缩去重后正文与整理状态 |
| `POST /settings` | `{"refresh_interval_seconds":1,"ignore_rejected":true}`，可独立更新刷新间隔或忽略已拒绝条目的偏好 |
| `GET /status` | 采集、用量、存储错误，以及图片目录 / 配额 / 待处理数 |
| `GET /files?record_id=…` | 文件归档索引及状态，不重新解压完整会话 |
| `GET /file?record_id=…&id=…` | 带管理鉴权下载原文件，检查会话归属、大小和内容哈希 |
| `POST /files/retry?record_id=…` | 重试失败的附件归档 |
| `GET /images?record_id=…` | 图片归档状态；轮询不重新读取巨大正文 |
| `GET /image?record_id=…&id=…&variant=preview` | 返回该会话原图的 WebP 压缩预览，同样需要管理鉴权 |
| `GET /image?record_id=…&id=…&variant=original` | 下载归档原图，原始字节与实际类型不变；省略 variant 也返回原图，不接受任意 URL |
| `POST /images/retry?record_id=…` | 重试该记录失败的服务端图片保存 |
| `POST /aliases/sync` | 自动备注快照 `{"aliases":{"<SHA-256 key_id>":"CPAMC 备注"}}`；原子替换自动备注，保留手动别名 |
| `POST /aliases` | `{"key_id":"sha256…","alias":"开发机"}` 或 `{"key":"临时提交原 key","alias":"开发机"}`；空别名删除映射 |

列表参数：`q`、`key_id`、`alias`、`model`、`provider`、`outcome`、`session`、`reasoning`、`from` / `to`（RFC3339）、`min_duration`（毫秒）、`ignore_rejected`（true / false，省略时使用已保存偏好）、`offset`、`limit`（默认 50，上限 200）。结果为 `{items,total,offset,limit}`。`q` 搜索摘要字段，不扫描完整正文。

## 性能与内存

v0.8.2 优化默认每秒刷新的列表：总数与“忽略已拒绝”计数随记录事务更新，首屏只读取当前页；未变化的同一筛选复用一份最多 1 MiB 的摘要 JSON。新请求、用量更正、备注变化和清理会立即使缓存失效，不增加更新等待时间。图片进度、设置保存不会使同一摘要页失效。全文搜索或复杂筛选在数据变化后仍需扫描摘要，不扫描完整对话正文。

正文按需加载：回放与图片归档只解压完整会话；查看原文 / 导出仍读取所需原文。解压器复用，正文缓冲区按长度预分配；一次会话匹配中不重复解压相同记录，有明确会话 ID 时按需计算上下文索引。文字、思考、工具与原图保留规则不变。

在同一测试机的合成基准中，1 万条记录的未缓存首屏读取从约 272 ms / 45 MiB 临时分配降到约 1.4 ms / 234 KiB；未变化页的重复刷新约 0.14 ms / 106 KiB。约 2 MiB 会话回放的临时分配从约 55 MiB 降到约 26 MiB。方法、基线和限制见 [性能基准](docs/performance.md)。这些是单次操作的耗时 / 累计分配，不是你的 CPA 常驻内存测量。

`max_memory_bytes` 默认 256 MiB，仅限制正在采集的正文预算，不是整个插件或 CPA 进程 RSS 的硬上限；不会启动就预分配满。长上下文合并、压缩 / JSON 临时对象、Go 运行时、数据库映射页和图片处理另计。WebP 压缩预览缓存上限 32 MiB / 64 项，一次只转换一张预览；图片与附件归档共享 1 个历史读取槽位与 2 个原件处理槽位，每个原件受对应的单图或单文件上限约束。内嵌原件按内容分块存储，回放只保存引用。v0.9.0 的数据库仍可读取，旧历史在更新时转换，无须全库迁移。点击下载的原件也占用临时内存。大图首次解码和长会话结束时仍会出现 CPU / 内存峰值。浏览器关闭或未登录不会停止后台采集；没有请求、清理或图片任务时，后台只做轻量定时维护。

首次打开现有会话数据库会从摘要建立一次计数索引，不读取或迁移正文；无需删除现有数据库。

## 开发与验证

默认使用已有 checkout；每个云任务已有隔离环境，不需要新建 Git worktree。

```bash
make test                         # Go race tests + JS 语法检查
go vet ./...
make package                      # 动态库、单库 zip、checksums.txt
```

有真实 CPA 可执行文件时，可以运行 **真实宿主 + 本地模拟上游**集成测试，不需要上游账号，不产生模型调用费用：

```bash
CPA_BIN=/absolute/path/to/cli-proxy-api python3 scripts/integration.py
```

实际验证 CPA 8.1.17 源码 `b2e9927fc1f8be7e4c801f1bec58a8fe6c2a3f00`：动态库装载、CPAMC 菜单资源、管理鉴权、普通/160 分片流式请求、usage 关联、完整 Responses 结束快照直接保存、请求/响应原图文件落盘与鉴权读取、别名筛选、Cherry / Codex 增量会话归并、父子线程隔离、兄弟分支按响应边界继承原图、独立用量统计与 Billing 会话 ID 筛选均通过。没有连接真实用户的 CPA 实例；线上模型和各版本宿主的行为需要部署后验证。

独立 GUI 开发服务器与插件共用实现，只用于开发，不是生产部署所必需的服务：

```bash
# 安全地在进程环境中设置 RECORDER_MANAGEMENT_KEY，再运行：
go run -tags=nodynamic ./cmd/recorder -listen 127.0.0.1:8787 -db /path/to/development.db
```

浏览器 smoke test 需要 Chromium 和包含集成测试七条记录的数据库（用 `INTEGRATION_DIR=/path/to/fixture` 保留集成测试数据库）。对测试实例设置 `RECORDER_MANAGEMENT_KEY` 后：

```bash
npm ci
CHROMIUM_PATH=/usr/bin/chromium npm run test:browser
CHROMIUM_PATH=/usr/bin/chromium npm run test:detail
CHROMIUM_PATH=/usr/bin/chromium npm run test:sessions
CHROMIUM_PATH=/usr/bin/chromium npm run test:panel
CHROMIUM_PATH=/usr/bin/chromium npm run test:auth
CHROMIUM_PATH=/usr/bin/chromium npm run test:files
```

已验证登录、筛选、详情页签、会话原图的 WebP 预览与原图下载、别名修改、移动宽度及没有 JS 错误；图片读取携带管理鉴权，详情关闭后释放 Blob URL，注入外部图片 URL 后浏览器仍无外部请求。CPAMC 同源存储兼容测试覆盖 v1 / 当前 v2 自动登录、中文备注、历史筛选、动态更新、手动优先、退出清空和跨服务凭据拒绝。手动登录测试覆盖记住 / 不保存、刷新与新浏览器上下文恢复、忘记、错误密钥不保存、鉴权失败与临时故障、存储不可用，以及自动 / 手动登录并发隔离。下载器测试覆盖内网 / 元数据拒绝、混合 DNS、重定向、TLS 验证、CONNECT 出口代理、容量、重启与队列溢出恢复、损坏修复和保留清理。前端运行和插件构建均不需要安装 npm 依赖，npm 仅用于浏览器测试。

## 参考资料

开发前检查了官方 CPA 模板、SDK、CPAMC 资源页面和现有开源插件，具体文件、观察和兼容性取舍见 [references.md](docs/references.md)。
