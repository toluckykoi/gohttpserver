# Changelog

本文件记录 gohttpserver 各版本的发布说明。GitHub Actions 在打 tag 发版时会自动读取对应版本段落作为 Release 说明。

## [v1.6.1] - 2026-12-24

### 修复
- 内置更新服务器地址切换为 HTTPS：原明文 `http://` 地址（端口 50003，旧地址已不可达）改为 `https://update.toluckykoi.com/`，更新包与 SHA-256 校验值不再经受篡改风险的明文链路传输

## [v1.6.0] - 2026-12-05

# gohttpserver v1.6.0 🔒

安全加固、访问控制修复与性能优化版本：隐藏目录全链路鉴权、Windows 文件名变体绕过修复、依赖漏洞清零，并改进开机网络等待、FRP 与安装脚本可靠性。

## 🔒 安全

### P0 严重
- **accessTables 隐藏目录全链路生效**：隐藏目录下的文件不再能通过完整路径、`info`、搜索、目录打包、多选打包或解压写入绕过；打包遇到隐藏目录会跳过整棵子树，目录大小/深度合并也不会泄露隐藏名称
- **Windows 文件名变体绕过修复**：`secret.bin.`、`secret.bin%20`、ADS、`VERYSE~1.BIN` 等 8.3 短名会先解析磁盘长名并做 Windows 名称归一化，再匹配访问规则
- **依赖漏洞清零**：Go 升至 `1.26.11`、`golang.org/x/net` 升至 `0.60.0`、YAML 切换到 `gopkg.in/yaml.v3`；`govulncheck` 可达漏洞从 24 个降至 0，前端 `dompurify` 升至 3.5.1、`minimatch` 升至 11.0.10，`npm audit` 为 0

### P1 高危
- **敏感 API 禁止缓存**：`/-/api/*`、`/-/user` 统一返回 `Cache-Control: no-store`，避免登出后从浏览器或共享代理缓存读回旧会话数据
- **FRP 真实客户端 IP 信任链修复**：PROXY protocol 只信任回环与本机接口地址，不再信任同网段任意主机；管理面板新 FRP 配置默认 `v2`，未启用时启动日志会告警，避免限流、访问日志与 localhost-only 接口失真
- **自定义数据库短名保护**：Windows 上会把自定义 `--db` 及其 WAL/SHM 的实际 8.3 短名加入服务器私有文件名单

### P2 一般
- 上传/解压创建的目录权限收敛为 `0755`，避免在宽松 umask 下生成全局可写目录

## ⚡ 性能
- **目录列表**：使用具体响应结构 + 流式 JSON、`slices.SortFunc`、单次 URL 规范化、权限合并计算与请求级会话缓存；1000 文件基准分配从 5104 降到 2084（约 -59%），耗时约从 2.58ms 降到 1.3–1.6ms
- **静态资源**：内嵌前端 gzip 结果按路径缓存（128 项/32MB 上限），缓存命中约从 62µs 降到 3µs；identity 响应也声明 `Vary: Accept-Encoding`
- **文件下载/元数据**：复用 `hIndex` 的 stat 结果，去掉重复访问配置校验与重复日志；APK/IPA 元数据按 size/mtime 缓存，IPA 正则改为包级预编译
- **ZIP/解压**：打包与解压复用 64KiB 缓冲，上传解压按目录缓存权限，进度事件限流到 10 次/秒，批量小文件场景显著降低分配与网络开销

## 🛠 可靠性
- 新增 `--network-wait-timeout`（默认 60s）：开机自启时等待可用网络接口后再监听/启动 FRP，超时继续启动并告警，`0` 可关闭
- FRP 改为本地 HTTP 监听成功后再启动；加密密钥固定到数据库同目录并支持旧密钥迁移；数据库来源的配置不再重复回写，避免不可解密密文被覆盖
- TLS 改用 `http.Server.ServeTLS`，修复证书未加载问题并启用 HTTP/2
- Linux systemd 增加 `network-online.target`、`RestartSec` 与无限重启策略；Windows 计划任务增加 1 分钟延迟，启动脚本改为异常/更新后自动拉起并显式固定数据库路径
- 增加数据库路径、FRP 配置、WebDAV 启用状态/账号数量等启动日志，便于排查重启后状态未加载问题

## ✅ 测试
- `go build ./...`、`go vet ./...`、Windows/Linux/macOS 交叉构建通过
- 修改包普通测试与 `-race` 通过；新增隐藏目录、Windows 文件名变体、FRP 密钥迁移、网络等待与 API 缓存回归测试
- `govulncheck ./...` 与 `npm audit` 均为 0
- 本地 Windows 仍有 3 个既有测试按 Unix 权限位断言（666/600、666/0600、444/400）失败，属平台语义差异，非本次逻辑回归

## ⚠️ 升级提示
- 隐藏目录现在会同时阻止其所有子项访问；如旧配置依赖“仅隐藏目录项但允许直链子文件”，需要调整 `.ghs.yml`
- 无网络环境下启动最多等待 60 秒；可设 `--network-wait-timeout 0` 关闭
- 通过 FRP 暴露服务时请启用 Proxy Protocol `v2`，并立即修改默认管理员密码；公网/WebDAV 场景建议启用 TLS

## [v1.5.0] - 2026-11-22

# gohttpserver v1.5.0 🔒

全项目代码审计修复版本：指标接口默认仅本机、WebDAV 配额绕过修复、前端依赖全量升级（0 漏洞）、语法高亮与资源元数据修复。

## 🔒 安全

### P0 严重
- **指标接口默认仅本机**：`/metrics`、`/-/metrics` 与 `/-/sysinfo`（版本号）默认仅允许本机（loopback）访问，防止公网部署时的版本指纹与指标侦察；远端抓取需显式添加 `--public-metrics` 或在反向代理层认证
- **WebDAV chunked PUT 配额绕过修复**：无 Content-Length 的分块上传不再能绕过每账号磁盘配额——配额写入限制下沉到文件写入层，超额写入在边界中断并丢弃，目标文件与用量不变
- **前端依赖漏洞清零**：`npm audit` 从 19 个漏洞（8 高危）降至 0；Vite 5→7、vue-i18n 9→11、UnoCSS 0.59→66，并显式固定 esbuild/minimatch 覆盖传递依赖漏洞

### P1 高危
- **语法高亮占位符冲突修复**：文本预览高亮器的占位符与源码数字字面量冲突，导致数字被误替换成无关 token 的 HTML；转义函数同步剥离 NUL 字符
- **登录限流键加固**：登录限流在 `--xheaders` 开启时使用「最右跳」X-Forwarded-For 解析客户端 IP，与访问日志口径一致，反代需正确透传该头

### P2 一般
- **Windows 资源元数据乱码修复**：resource.syso 由 UTF-8 源码被按 ANSI 误读所致，重新以正确代码页编译资源，资源管理器/任务栏中 FileDescription 恢复为「GoHTTPServer - HTTP静态文件服务器」
- `/healthz` 不受限，探活不受影响

## 🛠 工程改进

### 📦 前端依赖升级
- Vite 5.2 → 7.3、@vitejs/plugin-vue 5 → 6、vue-tsc 2 → 3、UnoCSS 0.59 → 66、vue-i18n 9 → 11
- `npm audit fix` 后 0 已知漏洞

### 🧹 代码清理
- 移除 4 处未使用的模板 `ref` 死代码（ImagePreviewModal / TextPreviewModal / UploadModal）
- 语法高亮器扩展各语言关键字集，并新增 12 类 token 着色

## ✅ 测试

- `go vet ./...` 无问题；`go test ./...` 194 个测试全部通过
- 新增 `internal/util/guard_test.go`、`internal/webdav/webdav_quota_round12_test.go`
- `vue-tsc --noEmit` 通过；`vite build` 生产构建成功

## [v1.4.0] - 2026-11-08

# gohttpserver v1.4.0 🚀

应用内自我更新、产物命名规范化、安装脚本优化。

## ✨ 新功能

### 🔄 应用内自我更新（update_core 集成）
- 对接 update_core 分发服务，支持检查更新、断点续传下载、SHA-256 校验、替换自身二进制并优雅重启
- 更新服务器信息（根地址、软件标识、发布渠道、系统包类型、复查间隔）编译进二进制，无需配置文件
- 页脚点击版本号打开「软件更新」对话框；有新版本时版本号旁显示彩色徽标
- 私有软件可通过 `GHS_UPDATE_TOKEN` 环境变量注入 Bearer 令牌，令牌不进日志/URL
- 下载地址同源校验：服务端返回回环地址时自动归一化为公共 BaseURL，兼顾安全与开发机部署
- 下载支持 HTTP Range 断点续传（If-Range 绑定 SHA-256），暂停后自动续传

## 🛠 工程改进

### 📦 构建与发布
- 产物命名规范化为 `软件名-版本号-系统-架构`（如 `gohttpserver-1.3.0-windows-x64.exe`）
- 三端安装脚本（Linux / PowerShell / CMD）适配新产物命名
- 安装脚本移除发布通道选择，仅下载最新稳定版

### 🔧 安装脚本优化
- Linux / Windows 安装脚本全面重构：TUI 交互（whiptail/dialog）、功能选项选择、systemd/计划任务注册
- 新增 Windows CMD 一键安装脚本，覆盖 PowerShell 场景
- 安装/升级流程自动检测二进制支持的参数，避免无效启动参数
- 升级前自动备份旧版本，失败自动恢复

## 🐛 修复

- 修复下载地址与更新服务不同源导致无法更新（update_core 返回回环地址场景）
- 修复安装脚本在无 systemd 环境下无法使用的回退处理

---

## [v1.2.0] - 2026-08-10

# gohttpserver v1.2.0 🚀

Proxy Protocol 支持、文件排序持久化、项目结构优化。

## ✨ 新功能

### 🌐 Proxy Protocol 支持
- 集成 Proxy Protocol v1/v2，支持通过 FRP 等反向代理获取真实客户端 IP
- 管理界面新增 Proxy Protocol 版本选择下拉框
- 日志自动区分访问来源：`[LOCAL]` 标记内网访问，`[FRP]` 标记公网代理访问
- 输入验证确保只允许空字符串、`v1` 或 `v2`

### 📊 文件排序持久化
- 点击表头排序后，排序偏好自动保存到浏览器 localStorage
- 刷新页面或重新访问时，自动恢复上次的排序方式
- 默认排序改为按名称 A-Z 升序（原为修改时间降序）
- 切换目录时保持排序状态

## 🛠 工程改进

### 项目结构重组
- 优化 Docker 配置，提升容器化部署体验
- 代码组织更加清晰

## 📖 文档

- 更新相关文档以反映新功能

---

## [v1.1.3] - 2026-08-05

# gohttpserver v1.1.3 🔒

安全加固与运维增强版本：集成 FRP 内网穿透、新增 Windows 一键安装脚本、全面修复安全漏洞并提升代码质量。

## ✨ 新功能

### 🌐 FRP 内网穿透
- 集成 FRP 内网穿透功能，支持通过管理面板可视化配置
- 配置持久化到 SQLite 数据库，重启后自动恢复
- 支持自定义 FRP 服务器地址、端口、令牌及远程端口映射

### 📦 Windows 一键安装脚本
- 新增 PowerShell 版与 CMD 版一键安装脚本
- 支持自动注册系统服务、配置防火墙规则

### 🗑️ 卸载改进
- 卸载时支持删除登录数据库
- 不保留数据时自动清空安装目录

## 🔒 安全加固

### P0 严重
- **CSP 策略收紧**：移除 Content-Security-Policy 中的 `unsafe-eval`，消除潜在 XSS 攻击面
- **HTTP 安全响应头**：新增 `X-Content-Type-Options=nosniff`、`X-Frame-Options=DENY`、`Referrer-Policy=strict-origin-when-cross-origin`、`Permissions-Policy`（禁用摄像头/麦克风/地理位置）；TLS 启用时自动添加 `Strict-Transport-Security`
- **上传大小限制**：限制单文件上传不超过 10 GiB，防止磁盘耗尽 DoS
- **Zip 炸弹防护**：zip 解压强制 100:1 最大压缩比检查，超出即拒绝
- **日志注入防护**：新增 `sanitizeLogInput` 函数，所有用户可控输入（路径、URL、IP）写入日志前进行清洗

### P1 高危
- **密码哈希升级**：密码存储从 SHA-256 迁移到 bcrypt，自动检测并迁移旧哈希
- **登录限流**：每个 IP 15 分钟内最多 5 次登录失败，超出后拒绝请求
- **默认凭据提醒**：使用默认 `admin/admin` 登录后提示修改密码

## 🐛 Bug 修复

- **systemd 服务**：`WorkingDirectory` 由数据文件夹改为程序安装目录，修复服务启动路径问题
- **login.go 崩溃**：修复 `db` 为 nil 时调用 `db.QueryRow()` 导致的 panic
- **build.sh 脚本**：添加 `set -euo pipefail` 确保错误时退出，版本获取逻辑优化为 if-elif-else 结构

## 🛠 代码质量

- 错误消息首字母统一大写
- `log.Printf` 无格式化参数的调用替换为 `log.Println`
- 清理注释掉的代码块
- 修复语法错误（如 `contains` 改为 `contain`）

## 📖 文档

- README 增加 Linux 一键安装脚本命令

## [v1.1.2] - 2026-07-19

# gohttpserver v1.1.2 🚀

新增内置登录系统、管理面板和 WebDAV 服务器。

## ✨ 新功能

### 🔐 内置登录认证
- 新增 `--login` 标志启用用户名/密码登录拦截，独立于现有 `--auth-type`
- 基于 gorilla/sessions 的会话管理，支持 `login`/`openid`/`oauth2-proxy` 多种认证方式
- 默认凭据 `admin/admin`（仅内存，修改密码后持久化到 `auth-state.json`）
- 登录中间件：浏览器导航重定向到登录页，API 请求返回 401
- 白名单机制：静态资源、登录接口、WebDAV 路径无需认证
- 启用 `--login` 时自动开启 `--upload`、`--delete`、`--edit`

### 📋 管理面板
- 全屏管理界面，左侧导航 + 右侧内容，响应式适配移动端
- **个人中心**：查看用户名、认证方式、服务器版本；修改用户名和密码
- **参数设置**：WebDAV 服务总开关、WebDAV URL 展示、账号管理入口

### 📂 WebDAV 服务器
- 基于 `golang.org/x/net/webdav` 扩展，挂载在 `/dav/` 路径
- HTTP Basic Auth 独立认证，兼容 Windows 资源管理器、macOS Finder、Linux 文件管理器
- 每账号 chroot：限制访问范围到指定子目录
- 只读模式：拒绝所有写操作
- 系统文件保护：拒绝写入 `auth-state.json`、`webdav-accounts.json`、`.ghs.yml` 等敏感文件
- 配额系统：每账号字节级配额限制，PROPFIND 返回 RFC 4331 磁盘容量信息
- 账号管理：创建（自动生成随机密码）、编辑、删除、重置密码、使用量重算
- 用户名同步：登录用户改名后自动更新所有绑定的 WebDAV 账号

## 🔒 安全改进

- **Session key 随机化**：优先使用 `GHS_SESSION_KEY` 环境变量，否则生成随机 key，避免源码泄露导致会话伪造
- **Cookie 加固**：`HttpOnly=true`（防 XSS）、`SameSite=Lax`（防 CSRF）
- **开放重定向防护**：`safeNextURL()` 验证 `next` 参数，仅允许同源或相对 URL
- **Scheme 正确性**：`requestScheme()` 优先使用 `r.URL.Scheme`，修复 HTTPS 部署时 OpenID 回调验证失败
- 敏感数据（`auth-state.json`、`webdav-accounts.json`）存储在工作目录而非 `--root`，避免被 HTTP 暴露

## 📖 文档

- README 新增登录认证、管理面板、WebDAV 服务器使用说明
- 新增 Windows 映射网络驱动器注册表配置、Linux 文件管理器连接说明、curl 使用示例

## ✅ 测试

- 新增 `admin_api_test.go`、`login_test.go`、`webdav_quota_test.go` 测试文件
- 全部测试通过

## [v1.0.2] - 2026-07-16

# gohttpserver v1.0.2 🐛

前端代码审计修复版本：修复暗色主题样式失效、事件监听器泄漏、视频播放器逻辑缺陷，并优化文件列表行高。

## 🐛 Bug 修复

### P0 严重
- **修复暗色主题样式失效**：`App.vue` 与 `TextPreviewModal.vue` 中误用 `.theme-black`/`.theme-green` 类选择器，而主题实际通过 `data-theme` 属性应用，导致暗色主题下 GitHub 图标不可见、代码语法高亮颜色不切换。改为 `:global([data-theme="black"])`/`:global([data-theme="green"])` 属性选择器
- **修复 popstate 事件监听器泄漏**：`App.vue` 中 popstate 监听器使用匿名箭头函数注册，`onBeforeUnmount` 未移除，HMR 下监听器累积导致每次导航触发多次 `loadFiles`。提取为具名函数 `handlePopState` 并在卸载时正确移除
- **修复视频播放器 watch 逻辑缺陷**：`VideoPlayer.vue` 中 `videoRef.value` 判空检查在 `await nextTick()` 之前执行，由于 dialog 设置了 `destroy-on-close`，watch 回调在组件重渲染前同步执行时 `videoRef.value` 为 null，导致 `video.load()`/`video.focus()` 永不执行。将判空检查移到 `nextTick` 之后

## 🎨 UI 优化

- **文件列表行高调整**：桌面端表格行高从 35.33px 增加到 41px（内容区 line-height 18.33px → 24px），改善 Actions 操作按钮的显示，避免控件被挤压
- **操作按钮高度同步**：Actions 列按钮高度从 22px 调整为 24px，适配新的行高

## ✅ 测试

- `vue-tsc` 类型检查通过
- `vite build` 构建成功（1793 个模块）

## [v1.0.1] - 2026-07-12

# gohttpserver v1.0.1 🔒

代码审计修复版本：修复 IPA 图标失效、模板缓存数据竞争，并消除多处服务器绝对路径泄露。

## 🔒 安全修复

### P0 严重
- **修复 IPA 图标 URL 404**：注册 `/-/unzip/{zip_path}/-/{path}` 路由，此前 `hUnzip` 处理函数从未注册路由，导致 iOS 安装清单中的图标 URL 全部失效
- **修复模板缓存数据竞争**：`_tmpls` 由裸 map 改为 `sync.Map`，消除 `-race` 下的并发读写竞争

### P1 高危
- **错误信息脱敏**：`hJSONList`/`hUploadOrMkdir`/`hEdit`/`hFetch`/`hPlist`/`hIpaLink` 等 handler 不再向客户端返回包含服务器绝对路径的错误消息
- **响应字段脱敏**：上传/编辑/下载 JSON 响应的 `destination` 字段改为相对路径，避免泄露服务器目录结构
- **Slowloris 防护**：`http.Server` 添加 `ReadHeaderTimeout` 和 `IdleTimeout`

## 🛠 代码质量

### P2
- **修复 zip 解压文件句柄累积**：`unzipFile` 循环内的 `defer rc.Close()` 抽取为 `extractZipEntry` 函数，每次迭代即时释放句柄
- **修复 IPv6 地址解析**：`getRealIP` 改用 `net.SplitHostPort`，此前 IPv6 地址 `[::1]:8080` 被错误解析为 `[`

### P3
- 清理死代码 `hFileOrDirectory`
- 清理 `hUploadOrMkdir` 中大文件 rename 方案的注释代码块

## ✅ 测试

- 新增 `getRealIP` IPv6 测试用例
- 全部测试通过 `go test -race`

## [v1.0.0] - 2026-07-11

# gohttpserver v1.0.0 🎉

构建最好用的 HTTP 文件服务器。

## ✨ 本次更新

### 🎨 前端重构
- 使用 Vue 3 + Element Plus + Vite 全面重写
- 完整移动端适配，浅色/深色主题切换

### 🚀 新功能
- 📁 文件夹上传（保留目录结构）
- ✏️ 在线文件编辑（支持 curl PUT）
- 🔐 MD5 / SHA 计算
- 📥 URL 下载
- ☑️ 批量多选操作
- 📊 按大小/时间排序
- 📦 上传 zip 自动解压
- 🗂️ 文件夹大小显示
- ➕ 创建文件夹
- ⚡ Alt 跳过删除确认
- 🔍 全局文件搜索

### 🛠 工程
- Go 1.26，代码现代化

## 📥 下载

| 平台 | 文件 |
| --- | --- |
| Linux amd64 | `gohttpserver-linux-amd64` |
| Linux arm64 | `gohttpserver-linux-arm64` |
| macOS amd64 | `gohttpserver-mac-amd64` |
| macOS arm64 | `gohttpserver-mac-arm64` |
| Windows amd64 | `gohttpserver-win-amd64.exe` |
| Windows arm64 | `gohttpserver-win-arm64.exe` |
